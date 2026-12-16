package wasm_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

// buildGuestbook compiles examples/guestbook to WebAssembly.
func buildGuestbook(t *testing.T) []byte {
	t.Helper()
	out := filepath.Join(t.TempDir(), "guestbook.wasm")
	cmd := exec.Command("go", "build", "-buildmode=c-shared", "-o", out, "../../examples/guestbook")
	cmd.Env = append(os.Environ(), "GOOS=wasip1", "GOARCH=wasm")
	if msg, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the guestbook: %v\n%s", err, msg)
	}
	code, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

func newNode(t *testing.T, c chain.Chain, sender chain.Address) *node.Node {
	t.Helper()
	rt, err := wasm.New(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rt.Close(context.Background()) }) // nothing to do about a failed close in a test
	return node.New(c, chain.AppID{9}, sender, rt)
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

func TestCodeThatDoesNotMatchItsHashIsRefused(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, &chain.Mem{}, chain.Address{})
	if _, err := n.Write(ctx, state.EncodeAppChunk([]byte("not the code"))); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Write(ctx, state.EncodeAppCommit([32]byte{1})); !errors.Is(err, state.ErrBadApp) {
		t.Fatalf("commit error = %v, want ErrBadApp", err)
	}
	if _, err := n.Write(ctx, state.EncodeCall([]byte("GET /count\n"), nil)); !errors.Is(err, state.ErrNoApp) {
		t.Fatalf("call error = %v, want ErrNoApp", err)
	}
}

func TestCodeThatIsNotWebAssemblyFailsTheCall(t *testing.T) {
	ctx := context.Background()
	n := newNode(t, &chain.Mem{}, chain.Address{})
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
