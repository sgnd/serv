package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/rv/rvtest"
	"github.com/sgnd/serv/internal/wasm"
)

// accountKey is the first account of every anvil chain, published by it.
const accountKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

// fakeChain is the address of a node of a chain on which every app belongs to
// owner and the newest block is 100, and that fails every call other than
// those it must answer to be dialled and asked for an owner. Nothing can be
// sent to it.
func fakeChain(t *testing.T, owner chain.Address) string {
	t.Helper()
	url, _ := askedChain(t, owner)
	return url
}

// askedChain is fakeChain, and tells the methods it was called with, in order.
func askedChain(t *testing.T, owner chain.Address) (url string, asked func() []string) {
	t.Helper()
	var mu sync.Mutex
	var methods []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		methods = append(methods, call.Method)
		mu.Unlock()
		answer := `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"not answered by this test"}}`
		switch call.Method {
		case "eth_chainId":
			answer = `{"jsonrpc":"2.0","id":1,"result":"0x1"}`
		case "eth_blockNumber":
			answer = `{"jsonrpc":"2.0","id":1,"result":"0x64"}`
		case "eth_call": // apps(): the owner, the count and the head
			word := append(make([]byte, 12), owner[:]...)
			answer = `{"jsonrpc":"2.0","id":1,"result":"0x` + hex.EncodeToString(append(word, make([]byte, 64)...)) + `"}`
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return srv.URL, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(methods)
	}
}

// An app that the host would refuse is refused before its runtime is made:
// the runtime is the heaviest part of opening an app, and an app that is
// refused is tried again and again.
func TestAnAppOfSomebodyElseBuildsNoRuntime(t *testing.T) {
	ctx := context.Background()
	client, err := evm.Dial(ctx, fakeChain(t, chain.Address{2}), accountKey, chain.Address{9})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		app  node.App
	}{
		{"not named", node.App{Name: "api"}},
		{"named wrongly", node.App{Name: "api", Owner: chain.Address{3}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			built := 0
			_, _, err := openHosted(ctx, client, c.app, "", func(context.Context) (*wasm.Runtime, error) {
				built++
				return nil, errors.New("no runtime in this test")
			})
			if err == nil || !strings.Contains(err.Error(), "belongs to") {
				t.Errorf("the app is not refused for its owner: %v", err)
			}
			if built != 0 {
				t.Errorf("%d runtimes were made for an app that is refused", built)
			}
		})
	}
}

// The address of the chain may name several of its nodes, separated by
// commas; none of them is empty.
func TestSeveralNodesOfTheChain(t *testing.T) {
	t.Setenv("SERV_KEY", accountKey)
	ctx := t.Context()
	contract := chain.Address{9}.String()
	if _, err := dialEVM(ctx, fakeChain(t, chain.Address{2})+",", contract, evm.Reading{}, io.Discard); err == nil {
		t.Error("an empty address was taken")
	}
	both := fakeChain(t, chain.Address{2}) + ", " + fakeChain(t, chain.Address{2})
	if _, err := dialEVM(ctx, both, contract, evm.Reading{}, io.Discard); err != nil {
		t.Error(err)
	}
}

// The confirmations reach the client from the flags of serv node and from the
// file of serv up: with them the first question about an app is which block is
// the newest. Without them, it is who owns the app.
func TestConfirmationsReachTheChain(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	contract := chain.Address{9}.String()
	for _, c := range []struct {
		name string
		args func(t *testing.T, url string) []string
		want string
	}{
		{"node", func(_ *testing.T, url string) []string {
			return []string{"node", "-rpc", url, "-contract", contract, "-confirmations", "5"}
		}, "eth_blockNumber"},
		{"node without", func(_ *testing.T, url string) []string {
			return []string{"node", "-rpc", url, "-contract", contract}
		}, "eth_call"},
		{"up", func(t *testing.T, url string) []string {
			file := filepath.Join(t.TempDir(), "serv.yaml")
			yaml := fmt.Sprintf("chain:\n  rpc: %s\n  contract: %q\n  confirmations: 5\napps:\n  a:\n    listen: 127.0.0.1:0\n", url, contract)
			if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			return []string{"up", "-f", file}
		}, "eth_blockNumber"},
	} {
		t.Run(c.name, func(t *testing.T) {
			url, asked := askedChain(t, chain.Address{2}) // the app of somebody else: the command ends
			if err := run(t.Context(), c.args(t, url), io.Discard, io.Discard); err == nil {
				t.Fatal("the command did not end with an error")
			}
			if got := asked(); len(got) < 2 || got[0] != "eth_chainId" || got[1] != c.want {
				t.Errorf("asked %v, want eth_chainId and then %s", got, c.want)
			}
		})
	}
}

// Changes that nobody could read are not kept in silence.
func TestChangesWithoutAnAddress(t *testing.T) {
	file := filepath.Join(t.TempDir(), "serv.yaml")
	if err := os.WriteFile(file, []byte("apps:\n  a:\n    listen: 127.0.0.1:0\n    sql_changes: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"up", "-f", file}, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), `"sql_changes" needs "services"`) {
		t.Errorf("serv up: %v", err)
	}
}

// A first block that the chain has not reached is refused at the start, by
// the name of the setting; one it has reached is where the log is read from.
func TestAFirstBlockThatIsNotThere(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	contract := chain.Address{9}.String()
	url := fakeChain(t, chain.Address{2})
	file := filepath.Join(t.TempDir(), "serv.yaml")
	yaml := fmt.Sprintf("chain:\n  rpc: %s\n  contract: %q\n  from_block: 101\napps:\n  a:\n    listen: 127.0.0.1:0\n", url, contract)
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{
		{"node", "-rpc", url, "-contract", contract, "-from-block", "101"},
		{"up", "-f", file},
	} {
		err := run(t.Context(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "from_block (-from-block) is 101") || !strings.Contains(err.Error(), "is 100") {
			t.Errorf("serv %s: %v; want an error that names from_block and both blocks", args[0], err)
		}
	}
	client, err := dialEVM(t.Context(), url, contract, evm.Reading{FromBlock: 100}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	if got := client.FromBlock(); got != 100 {
		t.Errorf("the log is read from block %d, want 100", got)
	}
}

// A first block after the first entry of the app ends the start too, since
// that entry is not found, and the error names the setting.
func TestAFirstBlockAfterTheFirstEntry(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	const account = "f39fd6e51aad88f6f4ce6ab8827279cfffb92266" // of accountKey
	word := func(tail string) string { return strings.Repeat("0", 64-len(tail)) + tail }
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		result := map[string]any{
			"eth_chainId":          "0x1",
			"eth_blockNumber":      "0x64",
			"eth_getBlockByNumber": map[string]any{"number": "0x64", "hash": "0x" + word("64")},
			"eth_call":             "0x" + word(account) + word("1") + word("abc"), // one entry
			"eth_getLogs":          []any{},                                        // in an older block than it is asked for
		}[call.Method]
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(srv.Close)
	err := run(t.Context(), []string{"node", "-public", "-rpc", srv.URL, "-contract", chain.Address{9}.String(), "-from-block", "50"}, io.Discard, io.Discard)
	if !errors.Is(err, node.ErrBehind) || !strings.Contains(err.Error(), "from_block (-from-block) is 50") {
		t.Errorf("%v; want an error that names from_block", err)
	}
}

// leb is n in the unsigned LEB128 of WebAssembly.
func leb(n int) []byte {
	var b []byte
	for {
		c := byte(n & 0x7f)
		if n >>= 7; n == 0 {
			return append(b, c)
		}
		b = append(b, c|0x80)
	}
}

// section is a section of a module: its id, its size and its content.
func section(id byte, content ...byte) []byte {
	return append(append([]byte{id}, leb(len(content))...), content...)
}

// app is a WebAssembly module with one function, exported as serv_call, whose
// body is code.
func app(code ...byte) []byte {
	return appOf(append(append([]byte{0}, code...), 0x0b)) // no locals; end
}

// loopsThatRead is an app of loops loops in each other; the innermost reads
// each of its locals i64 locals. wazero's compiler would make more joins for
// it than the limit lets code of its size make.
func loopsThatRead(loops, locals int) []byte {
	body := append(append([]byte{1}, leb(locals)...), 0x7e)
	body = append(body, bytes.Repeat([]byte{0x03, 0x40}, loops)...)
	for i := range locals {
		body = append(append(append(body, 0x20), leb(i)...), 0x1a) // local.get i; drop
	}
	return appOf(append(body, bytes.Repeat([]byte{0x0b}, loops+1)...))
}

// appOf is app with the body given whole: its locals, its code and its end.
func appOf(body []byte) []byte {
	export := append(append([]byte{1, 9}, "serv_call"...), 0, 0)
	m := []byte("\x00asm\x01\x00\x00\x00")
	m = append(m, section(1, 1, 0x60, 0, 0)...) // one type: no parameters, no results
	m = append(m, section(3, 1, 0)...)          // one function of it
	m = append(m, section(7, export...)...)
	return append(m, section(10, append(append([]byte{1}, leb(len(body))...), body...)...)...)
}

// refusedCode is code that no node runs, and what the refusal names.
var refusedCode = []struct {
	name, reason string
	code         []byte
}{
	{"SIMD", "SIMD", app(append(append([]byte{0xfd, 0x0c}, make([]byte, 16)...), 0x1a)...)}, // v128.const 0; drop
	{"over a limit", "1025 function types", func() []byte {
		types := leb(1025)
		for range 1025 {
			types = append(types, 0x60, 0, 0)
		}
		return append([]byte("\x00asm\x01\x00\x00\x00"), section(1, types...)...)
	}()},
	{"not WebAssembly", "not a valid WebAssembly module", []byte("an app, honestly")},
	{"types that are wrong", "not a valid WebAssembly module", app(0x6a)}, // i32.add of nothing
	{"a compile that would take too long", "would take too long to compile", loopsThatRead(200, 200)},
	{"an ELF file the machine cannot load", "an executable for 64-bit RISC-V", []byte("\x7fELF and then not a program")},
}

// linuxCode is a Linux program for 64-bit RISC-V that the machine loads.
var linuxCode = rvtest.Program(rvtest.RISCV, "")

// serv up checks the code of every app before it sends anything to the chain:
// code no node can run would be there for good, and fail at every call. App a
// is fine; it is not written either, since b is refused.
func TestServUpChecksTheCodeFirst(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			url, asked := askedChain(t, chain.Address{}) // nobody has the apps yet: serv would create them
			dir := t.TempDir()
			for name, code := range map[string][]byte{"good.wasm": app(), "bad.wasm": c.code} {
				if err := os.WriteFile(filepath.Join(dir, name), code, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			file := filepath.Join(dir, "serv.yaml")
			yaml := fmt.Sprintf("chain:\n  rpc: %s\n  contract: \"0x0900000000000000000000000000000000000000\"\napps:\n"+
				"  a:\n    listen: 127.0.0.1:0\n    code: good.wasm\n  b:\n    listen: localhost:0\n    code: bad.wasm\n", url)
			if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			var said bytes.Buffer
			err := run(t.Context(), []string{"up", "-f", file}, &said, &said)
			if err == nil || !strings.Contains(err.Error(), "b: bad.wasm: ") || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("serv up does not refuse the code of b for %q: %v", c.reason, err)
			}
			for _, m := range asked() {
				if m != "eth_chainId" && m != "eth_call" {
					t.Errorf("serv up went on to %s before it refused the code: %v", m, asked())
					break
				}
			}
		})
	}
}

// An address that is taken stops serv up before it asks the chain for
// anything, and what it took of the others is free again.
func TestServUpTakesItsAddressesFirst(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close() //nolint:errcheck // the test ends here
	free, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	web := free.Addr().String()
	_ = free.Close()
	url, asked := askedChain(t, chain.Address{})
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.wasm"), app(), 0o600); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "serv.yaml")
	yaml := fmt.Sprintf("chain:\n  rpc: %s\n  contract: \"0x0900000000000000000000000000000000000000\"\napps:\n"+
		"  a:\n    listen: %s\n    database: db@%s\n    code: a.wasm\n", url, web, taken.Addr())
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	var said bytes.Buffer
	err = run(t.Context(), []string{"up", "-f", file}, &said, &said)
	if err == nil || !strings.Contains(err.Error(), "a: listening on "+taken.Addr().String()) {
		t.Errorf("serv up with an address that is taken: %v", err)
	}
	if got := asked(); len(got) != 0 {
		t.Errorf("it asked the chain first: %v", got)
	}
	again, err := net.Listen("tcp", web)
	if err != nil {
		t.Fatalf("it holds on to the address it took: %v", err)
	}
	_ = again.Close()
}

// Code serv up takes is written as it was given: each node rewrites a module
// to count its steps when it compiles it, and that rewrite never goes on the
// chain. A Linux program is no WebAssembly and is not looked at as one.
func TestServUpWritesTheCodeAsGiven(t *testing.T) {
	alone(t)
	dir := t.TempDir()
	codes := map[string][]byte{"module.wasm": app(), "program": linuxCode}
	for name, code := range codes {
		if err := os.WriteFile(filepath.Join(dir, name), code, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(dir, "serv.yaml")
	yaml := "apps:\n  a:\n    listen: 127.0.0.1:0\n    code: module.wasm\n  b:\n    listen: localhost:0\n    code: program\n"
	if err := os.WriteFile(file, []byte(yaml), 0o600); err != nil {
		t.Fatal(err)
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	said := &lockedBuffer{}
	done := make(chan error, 1)
	go func() { done <- run(ctx, []string{"up", "-f", file}, said, said) }()
	want := map[string]string{}
	for app, name := range map[string]string{"a": "module.wasm", "b": "program"} {
		want[app] = fmt.Sprintf("serv: %s: code deployed, %d bytes, hash %x\n", app, len(codes[name]), sha256.Sum256(codes[name]))
	}
	for end := time.Now().Add(time.Minute); !strings.Contains(said.String(), want["a"]) || !strings.Contains(said.String(), want["b"]); time.Sleep(10 * time.Millisecond) {
		select {
		case err := <-done:
			t.Fatalf("serv up ended: %v\n%s", err, said.String())
		default:
		}
		if time.Now().After(end) {
			t.Fatalf("serv up did not write the code as given; it said:\n%s", said.String())
		}
	}
	stop()
	<-done
}

// lockedBuffer is a buffer that one goroutine writes and another reads.
type lockedBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *lockedBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *lockedBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

// serv deploy checks the code before it gives it to the node, which would
// write it to the chain at once; and code it takes reaches the node as given.
func TestServDeployChecksTheCodeFirst(t *testing.T) {
	var mu sync.Mutex
	var got [][]byte
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, body)
		mu.Unlock()
		sum := sha256.Sum256(body)
		_, _ = io.WriteString(w, hex.EncodeToString(sum[:]))
	}))
	t.Cleanup(node.Close)
	deploy := func(t *testing.T, code []byte) ([][]byte, error) {
		t.Helper()
		mu.Lock()
		got = nil
		mu.Unlock()
		file := filepath.Join(t.TempDir(), "code")
		if err := os.WriteFile(file, code, 0o600); err != nil {
			t.Fatal(err)
		}
		err := run(t.Context(), []string{"deploy", "-node", node.URL, file}, io.Discard, io.Discard)
		mu.Lock()
		defer mu.Unlock()
		return got, err
	}
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			sent, err := deploy(t, c.code)
			if err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("serv deploy does not refuse the code for %q: %v", c.reason, err)
			}
			if len(sent) != 0 {
				t.Errorf("serv deploy gave the node code it refused, %d times", len(sent))
			}
		})
	}
	for name, code := range map[string][]byte{"a module": app(), "a Linux program": linuxCode} {
		t.Run(name, func(t *testing.T) {
			sent, err := deploy(t, code)
			if err != nil || len(sent) != 1 || !bytes.Equal(sent[0], code) {
				t.Errorf("serv deploy gave the node %d codes, not the one given: %v", len(sent), err)
			}
		})
	}
}

// Every node serv makes checks code as serv up does, so that its own
// services deploy only code that serv up would deploy.
func TestServNodesCheckTheCode(t *testing.T) {
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			n := newNode(&chain.Mem{}, appID("a"), chain.Address{}, nil)
			if _, err := n.Deploy(t.Context(), c.code); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("the node does not refuse the code for %q: %v", c.reason, err)
			}
		})
	}
	for name, code := range map[string][]byte{"a module": app(), "a Linux program": linuxCode} {
		t.Run(name, func(t *testing.T) {
			n := newNode(&chain.Mem{}, appID("a"), chain.Address{}, nil)
			if sum, err := n.Deploy(t.Context(), code); err != nil || sum != sha256.Sum256(code) {
				t.Errorf("the node does not deploy the code given: %x, %v", sum, err)
			}
		})
	}
}
