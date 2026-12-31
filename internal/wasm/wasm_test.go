package wasm_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

// buildGuestbook compiles examples/guestbook to WebAssembly.
func buildGuestbook(t *testing.T) []byte { return build(t, "guestbook") }

func build(t *testing.T, example string) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), example+".wasm")
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", out, "../../examples/"+example)
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building %s: %v\n%s", example, err, msg)
	}
	code, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func newRuntime(t *testing.T) *wasm.Runtime {
	t.Helper()
	rt, err := wasm.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) }) // nothing to do about a failed close in a test
	return rt
}

func newNode(t *testing.T, c chain.Chain, sender chain.Address) *node.Node {
	t.Helper()
	n := node.New(c, chain.AppID{9}, sender, newRuntime(t))
	n.SetCheck(wasm.Check)
	return n
}

func query(t *testing.T, n *node.Node, payload string) string {
	t.Helper()
	var out []byte
	var err error
	n.View(func(m *state.Machine) { out, err = m.Query([]byte(payload), nil, 0) })
	if err != nil {
		t.Fatalf("query %q: %v", payload, err)
	}
	_, body, _ := strings.Cut(string(out), "\n") // drop the status line
	return body
}

// An app deployed through the log runs on the node that deployed it and,
// with the same result, on a node that only read the chain.
func TestAppRunsFromTheLog(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{Now: func() uint64 { return 1700000000 }}
	a := newNode(t, c, chain.Address{0xaa})

	if _, err := a.Write(ctx, state.EncodeCall([]byte("GET /count\n"), nil)); !errors.Is(err, state.ErrNoApp) {
		t.Fatalf("call before deploy: error = %v, want ErrNoApp", err)
	}
	if _, err := a.Deploy(ctx, buildGuestbook(t)); err != nil {
		t.Fatal(err)
	}
	for i, msg := range []string{"halo dari Jakarta", "second"} {
		res, err := a.Write(ctx, state.EncodeCall([]byte("POST /sign\n"+msg), nil))
		if err != nil || string(res.Value) != "200 text/plain; charset=utf-8\n"+string(rune('1'+i)) {
			t.Fatalf("sign %d = %q, %v", i+1, res.Value, err)
		}
	}

	// A failing call must leave nothing behind, although it wrote before it failed.
	before := a.Status().Root
	if _, err := a.Write(ctx, state.EncodeCall([]byte("POST /crash\n"), nil)); !errors.Is(err, state.ErrAppFailed) {
		t.Fatalf("crash: error = %v, want ErrAppFailed", err)
	}
	if a.Status().Root != before {
		t.Fatal("a failed call changed the state")
	}

	// A query may write, but its writes are dropped.
	if got := query(t, a, "POST /sign\nnot kept"); got != "3" {
		t.Fatalf("sign as a query answered %q, want 3", got)
	}
	if got := query(t, a, "GET /count\n"); got != "2" {
		t.Fatalf("count = %q, want 2", got)
	}
	want := "1700000000 aa00000000000000000000000000000000000000 halo dari Jakarta\n" +
		"1700000000 aa00000000000000000000000000000000000000 second\n"
	if got := query(t, a, "GET /list\n"); got != want {
		t.Fatalf("list =\n%s\nwant\n%s", got, want)
	}

	b := newNode(t, c, chain.Address{0xbb})
	if err := b.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if b.Status() != a.Status() {
		t.Fatalf("fresh node = %+v, first node = %+v", b.Status(), a.Status())
	}
	if got := query(t, b, "GET /list\n"); got != want {
		t.Fatalf("list on the fresh node =\n%s", got)
	}
}

// spender writes a value, then loops for ever:
//
//	(import "serv" "kv_set" (func (param i32 i32 i32 i32)))
//	(memory (export "memory") 1) (data (i32.const 0) "k")
//	(func (export "serv_call") (call 0 (i32.const 0) (i32.const 1) (i32.const 0) (i32.const 1)) (loop (br 0)))
var spender = []byte("\x00asm\x01\x00\x00\x00" +
	"\x01\x0b\x02\x60\x04\x7f\x7f\x7f\x7f\x00\x60\x00\x00" +
	"\x02\x0f\x01\x04serv\x06kv_set\x00\x00" +
	"\x03\x02\x01\x01" +
	"\x05\x03\x01\x00\x01" +
	"\x07\x16\x02\x06memory\x02\x00\x09serv_call\x00\x01" +
	"\x0a\x13\x01\x11\x00\x41\x00\x41\x01\x41\x00\x41\x01\x10\x00\x03\x40\x0c\x00\x0b\x0b" +
	"\x0b\x07\x01\x00\x41\x00\x0b\x01k")

// endsWithin runs f and gives its error. The limit only ends a test that
// would hang: code that does not end cannot be stopped, so it runs on until
// the test binary ends.
func endsWithin(t *testing.T, f func() error) error {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- f() }()
	select {
	case err := <-done:
		return err
	case <-time.After(3 * time.Minute):
		t.Fatal("the app did not end")
		return nil
	}
}

const outOfSteps = "the app did not finish in 500000000 steps"

// An entry that would run for ever fails at the step limit, the same way on
// every node: the entry stays in the log, and what it wrote is dropped.
func TestAnEntryEndsAtTheStepLimit(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, &chain.Mem{}, chain.Address{1})
	if _, err := n.Deploy(ctx, spender); err != nil {
		t.Fatal(err)
	}
	before := n.Status()
	start := time.Now()
	err := endsWithin(t, func() error {
		_, err := n.Write(ctx, state.EncodeCall([]byte("POST /\n"), nil))
		return err
	})
	t.Logf("ended in %v", time.Since(start))
	if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), outOfSteps) {
		t.Errorf("ended with %v, want %q", err, outOfSteps)
	}
	after := n.Status()
	if after.Root != before.Root || after.Applied != before.Applied+1 {
		t.Errorf("after the entry %+v, before it %+v: want the same state, and the entry applied", after, before)
	}
}

// A question ends at the same limit, and by no clock.
func TestAQuestionEndsAtTheStepLimit(t *testing.T) {
	n := newNode(t, &chain.Mem{}, chain.Address{1})
	if _, err := n.Deploy(context.Background(), spender); err != nil {
		t.Fatal(err)
	}
	err := endsWithin(t, func() (err error) {
		n.View(func(m *state.Machine) { _, err = m.Query([]byte("GET /\n"), nil, 0) })
		return err
	})
	if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), outOfSteps) {
		t.Errorf("ended with %v, want %q", err, outOfSteps)
	}
}

func TestCodeThatDoesNotMatchItsHashIsRefused(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, &chain.Mem{}, chain.Address{})
	part := []byte("not the code")
	if _, err := n.Write(ctx, state.EncodeAppChunk([32]byte{1}, 0, part)); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Write(ctx, state.EncodeAppCommit([32]byte{1}, uint64(len(part)))); !errors.Is(err, state.ErrBadApp) {
		t.Fatalf("commit error = %v, want ErrBadApp", err)
	}
	if _, err := n.Write(ctx, state.EncodeCall([]byte("GET /count\n"), nil)); !errors.Is(err, state.ErrNoApp) {
		t.Fatalf("call error = %v, want ErrNoApp", err)
	}
}

func TestCodeThatIsNotWebAssemblyFailsTheCall(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, &chain.Mem{}, chain.Address{})
	n.SetCheck(func([]byte) error { return nil }) // as code a node of another check wrote
	if _, err := n.Deploy(ctx, []byte("plain text")); err != nil {
		t.Fatal(err)
	}
	_, err := n.Write(ctx, state.EncodeCall([]byte("GET /count\n"), nil))
	if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), "not a valid WebAssembly module") {
		t.Fatalf("call error = %v, want ErrAppFailed naming the module", err)
	}
}

// An app in WebAssembly is given the headers of the request and sets its own.
func TestAnAppSeesHeadersAndSetsThem(t *testing.T) {
	n := newNode(t, &chain.Mem{}, chain.Address{1})
	if _, err := n.Deploy(context.Background(), buildGuestbook(t)); err != nil {
		t.Fatal(err)
	}
	visit := func(headers string) string {
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /visit"), []byte(headers), 0) })
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := visit(""); got != "200\ncontent-type: text/plain; charset=utf-8\nset-cookie: seen=1; Path=/\n\nwelcome\n" {
		t.Errorf("the first visit: %q", got)
	}
	if got := visit("host: example.org\ncookie: seen=1\n"); got != "200 text/plain; charset=utf-8\nwelcome back\n" {
		t.Errorf("the second visit: %q", got)
	}
}

// An app keeps its data in the SQL service: what a call writes is in the
// state of every node, and a call that is only asked writes nothing.
func TestAnAppUsesTheSQLService(t *testing.T) {
	ctx := context.Background()
	ledger := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}
	n := newNode(t, ledger, chain.Address{1})
	if _, err := n.Deploy(ctx, build(t, "notes")); err != nil {
		t.Fatal(err)
	}
	for i, note := range []string{"first", "it's the second"} {
		out, err := n.Write(ctx, state.EncodeCall([]byte("POST /notes\n"+note), nil))
		if want := fmt.Sprintf("201 application/json\n{\"changes\":1,\"last_insert_rowid\":%d}", i+1); err != nil || string(out.Value) != want {
			t.Fatalf("writing %q: %q, %v", note, out.Value, err)
		}
	}
	const want = `{"columns":["id","body"],"rows":[[1,"first"],[2,"it's the second"]]}`
	if got := query(t, n, "GET /notes"); got != want {
		t.Errorf("the notes: %s", got)
	}
	if got := query(t, n, "POST /notes\nonly asked"); !strings.Contains(got, `"last_insert_rowid":3`) {
		t.Errorf("a write that is only asked: %s", got)
	}
	if got := query(t, n, "GET /notes"); got != want {
		t.Errorf("after a write that was only asked: %s", got)
	}
	// An error of the SQL reaches the app as an error, and the call's other writes stay its own.
	if out, err := n.Write(ctx, state.EncodeCall([]byte("POST /notes\n"+strings.Repeat("x", 5000)), nil)); err != nil || !strings.HasPrefix(string(out.Value), "400") {
		t.Errorf("a note that is too long: %q, %v", out.Value, err)
	}
	late := newNode(t, ledger, chain.Address{2})
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := query(t, late, "GET /notes"); got != want || late.Status().Root != n.Status().Root {
		t.Errorf("the node that replayed the log: %s, same root: %v", got, late.Status().Root == n.Status().Root)
	}
}

// Two apps of a host that start together make two runtimes at once, and the
// race detector reports nothing. What it once reported is a variable of the
// library under the runtime, which its first runtime in a process sets: so the
// test needs a process that has made none, and runs itself again in one. With
// two runtimes in one such process the detector missed the race in 2 of 11
// runs: so there are more of both.
func TestTwoRuntimesAtOnce(t *testing.T) {
	const child = "SERV_TEST_TWO_RUNTIMES"
	if os.Getenv(child) == "" {
		for range 5 {
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTwoRuntimesAtOnce$", "-test.count=1")
			cmd.Env = append(os.Environ(), child+"=1")
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("runtimes made at once: %v\n%s", err, out)
			}
		}
		return
	}
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Go(func() {
			<-start
			rt, err := wasm.New(context.Background())
			if err != nil {
				t.Error(err)
				return
			}
			if err := rt.Close(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	close(start)
	wg.Wait()
}
