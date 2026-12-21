package cgi

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
)

// Questions are answered at the same time as requests that count, and
// leave no trace in the server.
func TestQuestionsBesideRequests(t *testing.T) {
	c := &chain.Mem{}
	n := node.New(c, chain.AppID{1}, chain.Address{1}, &Runner{})
	n.SetCheck(Check)
	ctx := t.Context()
	if _, err := n.Deploy(ctx, program(t, "counter-server")); err != nil {
		t.Fatal(err)
	}
	h := n.Handler()
	do := func(method, target string) string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(method, target, nil))
		if w.Code != http.StatusOK {
			t.Errorf("%s %s: %d %s", method, target, w.Code, w.Body)
		}
		return w.Body.String()
	}
	var wg sync.WaitGroup
	const hits = 12
	done := make(chan struct{})
	wg.Go(func() {
		defer close(done)
		for i := range hits {
			if got := do(http.MethodPost, fmt.Sprint("/hit?name=n", i)); got != fmt.Sprintln(i+1) {
				t.Errorf("hit %d: %q", i+1, got)
			}
		}
	})
	for range 4 {
		wg.Go(func() {
			last := 0
			for {
				var seen int
				got := do(http.MethodGet, "/hits")
				_, _ = fmt.Sscan(got, &seen)
				if names := strings.Count(got, "n"); seen < last || names != seen {
					t.Errorf("after %d hits a question sees %q", last, got)
				}
				last = seen
				select {
				case <-done:
					return
				default:
				}
			}
		})
	}
	wg.Wait()
	again := node.New(c, chain.AppID{1}, chain.Address{2}, &Runner{})
	again.SetCheck(Check)
	if err := again.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if again.Status() != n.Status() {
		t.Error("a node that was asked questions differs from one that was not")
	}
}
