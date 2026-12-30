package wasm_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

// send is an entry that calls the app of n; it gives the answer without its
// status line.
func send(t *testing.T, n *node.Node, payload string) string {
	t.Helper()
	res, err := n.Write(context.Background(), state.EncodeCall([]byte(payload), nil))
	if err != nil {
		t.Fatalf("%.40q: %v", payload, err)
	}
	_, body, _ := strings.Cut(string(res.Value), "\n")
	return body
}

// ask is a question to the app of n at the second now, answered in full.
func ask(t *testing.T, n *node.Node, now uint64, payload string) string {
	t.Helper()
	var out []byte
	var err error
	n.View(func(m *state.Machine) { out, err = m.Query([]byte(payload), nil, now) })
	if err != nil {
		t.Fatalf("question %q: %v", payload, err)
	}
	return string(out)
}

// The example app files uses the services through the SDK. What it writes is
// the same on a node that reads the log later, and an app beside it on the
// same chain, of the same code, sees nothing of it.
func TestAnAppUsesTheServices(t *testing.T) {
	ctx := context.Background()
	ledger := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}
	code := build(t, "files")
	n := newNode(t, ledger, chain.Address{1})
	if _, err := n.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	for i := range 101 {
		send(t, n, fmt.Sprintf("POST /files/%03d\ncontent %d", i, i))
	}
	page := query(t, n, "GET /files\n")
	if names := strings.Fields(page); len(names) != 100 || names[0] != "000" || names[99] != "099" {
		t.Errorf("the first page: %q", page)
	}
	if got := query(t, n, "GET /files?after=099\n"); got != "100\n" {
		t.Errorf("the page after it: %q", got)
	}
	if got := query(t, n, "GET /files/007\n"); got != "content 7" {
		t.Errorf("a file: %q", got)
	}

	const text = " text/plain; charset=utf-8\n"
	if got := ask(t, n, 1_700_000_059, "GET /latest\n"); got != "200"+text+"100\n" {
		t.Errorf("the latest file within a minute: %q", got)
	}
	if got := ask(t, n, 1_700_000_060, "GET /latest\n"); got != "404"+text+"no file in the last minute\n" {
		t.Errorf("the latest file after a minute: %q", got)
	}
	if got := query(t, n, "POST /next\n"); got != "000\n" {
		t.Errorf("the next new file, only asked: %q", got)
	}
	for _, want := range []string{"000\n", "001\n"} {
		if got := send(t, n, "POST /next\n"); got != want {
			t.Errorf("the next new file: %q, want %q", got, want)
		}
	}

	late := newNode(t, ledger, chain.Address{2})
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if late.Status() != n.Status() {
		t.Errorf("the node that replayed the log: %+v, the first %+v", late.Status(), n.Status())
	}

	other := node.New(ledger, chain.AppID{8}, chain.Address{1}, newRuntime(t))
	other.SetCheck(wasm.Check)
	if _, err := other.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	if got := query(t, other, "GET /files\n"); got != "" {
		t.Errorf("another app lists %q", got)
	}
	if got := send(t, other, "POST /next\n"); got != "no new file\n" {
		t.Errorf("another app takes %q", got)
	}
}
