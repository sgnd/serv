package cgi

import (
	"context"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// A program that listens on a port is started once and keeps what it has
// in memory from one request to the next.
func TestAServerStaysRunning(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, store)
	if r.server == nil {
		t.Fatal("the program was not taken for a server")
	}
	t.Logf("listening after %d steps, %d pages", r.server.Cycles, r.server.Pages())
	ask := func(r *Runner, store memory, query bool, payload string) string {
		t.Helper()
		out, err := r.Run(hash, code, state.Request{Time: 1_700_000_000, Payload: []byte(payload), Query: query}, store)
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		return string(out)
	}
	for i, want := range []string{"1\n", "2\n", "3\n"} {
		if got := ask(r, store, false, "POST /hit?name=n"+string(rune('a'+i))+"\n"); got != "200 text/plain; charset=utf-8\n"+want {
			t.Errorf("hit %d: %q", i+1, got)
		}
	}
	// A question sees what the server remembers, with the time of the request.
	want := "200 text/plain; charset=utf-8\n3 hits [na nb nc] at 2023-11-14T22:13:20Z\n"
	if got := ask(r, store, true, "GET /hits"); got != want {
		t.Errorf("hits: %q", got)
	}
	// A question changes nothing, however it is asked.
	before := r.server.Hash()
	ask(r, store, true, "POST /hit\n")
	if r.server.Hash() != before {
		t.Error("a question changed the server")
	}
	if got := ask(r, store, true, "GET /hits"); got != want {
		t.Errorf("after a question, hits: %q", got)
	}
	// A handler that sleeps is answered: the clock jumps.
	if got := ask(r, store, true, "GET /slow"); !strings.HasSuffix(got, "\ndone\n") {
		t.Errorf("slow: %q", got)
	}
	// What is not there is the server's own 404.
	if got := ask(r, store, true, "GET /none"); !strings.HasPrefix(got, "404 ") {
		t.Errorf("none: %q", got)
	}

	// A second node that sees the same requests has the same server.
	r2, store2 := &Runner{}, memory{}
	r2.Start(hash, code, store2)
	for i := range 3 {
		ask(r2, store2, false, "POST /hit?name=n"+string(rune('a'+i))+"\n")
	}
	if r.server.Hash() != r2.server.Hash() {
		t.Error("two nodes with the same requests have different servers")
	}
	if string(store[processKey]) != string(store2[processKey]) || len(store[processKey]) != 32 {
		t.Error("the stored hash of the process differs or is missing")
	}
	// And one that was asked questions in between, too.
	ask(r2, store2, true, "GET /slow")
	ask(r, store, false, "POST /hit\n")
	ask(r2, store2, false, "POST /hit\n")
	if r.server.Hash() != r2.server.Hash() {
		t.Error("questions made two nodes differ")
	}
}

// A request that takes too long fails and leaves the server as it was.
func TestAServerSurvivesARequestThatFails(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, store)
	if r.server == nil {
		t.Fatal("the program was not taken for a server")
	}
	before := r.server.Hash()
	r.Limit = 1000
	if out, err := r.Run(hash, code, state.Request{Payload: []byte("POST /hit\n")}, store); err == nil {
		t.Fatalf("a request of 1000 steps was answered: %q", out)
	}
	if r.server.Hash() != before {
		t.Error("a failed request changed the server")
	}
	r.Limit = 0
	if out, err := r.Run(hash, code, state.Request{Payload: []byte("POST /hit\n")}, store); err != nil || !strings.HasSuffix(string(out), "\n1\n") {
		t.Errorf("after the failure: %q, %v", out, err)
	}
}

// A program that ends is still started for every request.
func TestAProgramThatEndsIsNotAServer(t *testing.T) {
	code := guestbook(t)
	r := &Runner{}
	r.Start([32]byte{2}, code, memory{})
	if r.server != nil {
		t.Error("a program that ends was taken for a server")
	}
}

// A node that starts later and reads the log from its beginning has the
// same server as the node that was there all along.
func TestANodeThatReplaysTheLogHasTheSameServer(t *testing.T) {
	code := program(t, "counter-server")
	ctx := context.Background()
	ledger, app := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, chain.AppID{7}
	first := node.New(ledger, app, chain.Address{1}, &Runner{})
	if _, err := first.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := first.Write(ctx, state.EncodeCall([]byte("POST /hit\n"))); err != nil {
			t.Fatal(err)
		}
	}
	hits := func(n *node.Node) string {
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /hits"), 1_700_000_000) })
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	asked := hits(first) // a question on one node only

	late := node.New(ledger, app, chain.Address{2}, &Runner{})
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if first.Status().Root != late.Status().Root {
		t.Error("the node that replayed the log has another state root")
	}
	if got := hits(late); got != asked || !strings.Contains(got, "3 hits") {
		t.Errorf("the late node answers %q, the first %q", got, asked)
	}
	// A new deploy starts the program anew, on both.
	if _, err := late.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	if err := first.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := hits(first); !strings.Contains(got, "0 hits") || first.Status().Root != late.Status().Root {
		t.Errorf("after a deploy: %q, roots equal: %v", got, first.Status().Root == late.Status().Root)
	}
}
