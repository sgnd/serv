package cgi

import (
	"context"
	"crypto/sha256"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// other is a runner of other code, that notes what it was told to let go of.
type other struct {
	state.Runner
	dropped [][32]byte
}

func (o *other) Drop(code [32]byte) { o.dropped = append(o.dropped, code) }

// A program that stays in memory goes with the copy of a node that lets go of
// its app. When the app is paid for again the program is started anew by the
// log, and is where it was: what it counted in memory is there.
func TestAProgramComesBackWithItsMemory(t *testing.T) {
	ctx, rest := t.Context(), &other{}
	n := node.New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, Either{Program: &Runner{}, Other: rest})
	n.SetCheck(Check)
	code := program(t, "counter-server")
	if _, err := n.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	hit := func(want string) {
		t.Helper()
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/hit?name=n", nil))
		if w.Code != http.StatusOK || w.Body.String() != want {
			t.Errorf("a hit: %d %q, want %q", w.Code, w.Body, want)
		}
	}
	hit("1\n")
	hit("2\n")
	before := n.Status()

	var until atomic.Uint64
	until.Store(uint64(time.Now().Unix()) - 34*86_400)
	if err := n.SetRent(ctx, func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n.Status().Applied != 0 {
		t.Fatal("the copy is still there")
	}
	if len(rest.dropped) != 1 || rest.dropped[0] != sha256.Sum256(code) {
		t.Errorf("the other runner was told to let go of %x", rest.dropped)
	}

	until.Store(uint64(time.Now().Unix()) + 3600)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if after := n.Status(); after != before {
		t.Errorf("after the app is back: %+v, before %+v", after, before)
	}
	hit("3\n")
}
