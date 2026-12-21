package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// until waits for what comes about by itself.
func until(t *testing.T, what string, is func() bool) {
	t.Helper()
	for end := time.Now().Add(20 * time.Second); !is(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not within 20 s: %s", what)
		}
	}
}

// page is a site of one page that says text.
func page(text string) map[string]File {
	return map[string]File{"who": {ContentType: "text/plain", Data: []byte(text)}}
}

func askHost(h http.Handler, host, path string) (int, string) {
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodGet, path, nil)
	r.Host = host
	h.ServeHTTP(w, r)
	return w.Code, w.Body.String()
}

func TestHostRunsWhatItIsTold(t *testing.T) {
	c := &chain.Mem{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	id := func(name string) chain.AppID { return chain.AppID([]byte(fmt.Sprintf("%-32s", name))) }
	for _, name := range []string{"a", "b", "c"} {
		if _, err := New(c, id(name), chain.Address{1}, nil).DeploySite(ctx, page(name)); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	open := map[string]int{}
	var refused atomic.Int32
	h := &Host{Follow: time.Millisecond, Retry: time.Millisecond, Open: func(ctx context.Context, app App) (*Node, func(), error) {
		name := app.Name
		if name == "broken" || name == "late" && refused.Add(1) < 4 {
			return nil, nil, errors.New("not yet")
		}
		n := New(c, id(name), chain.Address{2}, nil)
		if err := n.Sync(ctx); err != nil {
			return nil, nil, err
		}
		mu.Lock()
		defer mu.Unlock()
		open[name]++
		return n, func() { mu.Lock(); defer mu.Unlock(); open[name]-- }, nil
	}}
	count := func(name string) int { mu.Lock(); defer mu.Unlock(); return open[name] }

	h.Set(ctx, apps("a", "b", "broken", "late"))
	until(t, "a, b and late serve", func() bool { s := h.Apps(); return s["a"] && s["b"] && s["late"] })
	for host, want := range map[string]string{"a.localhost:7378": "a", "B.example.com": "b", "a": "a"} {
		if code, body := askHost(h, host, "/who"); code != 200 || body != want {
			t.Errorf("%s: %d %q", host, code, body)
		}
	}
	if code, _ := askHost(h, "broken.localhost", "/"); code != http.StatusServiceUnavailable {
		t.Errorf("an app that does not start: %d", code)
	}
	for _, host := range []string{"c.localhost", "localhost", "", "a-b.localhost"} {
		if code, _ := askHost(h, host, "/who"); code != http.StatusNotFound {
			t.Errorf("%q: %d", host, code)
		}
	}

	// What another node writes is seen here.
	if _, err := New(c, id("b"), chain.Address{1}, nil).DeploySite(ctx, page("b2")); err != nil {
		t.Fatal(err)
	}
	until(t, "b follows its log", func() bool { _, body := askHost(h, "b.x", "/who"); return body == "b2" })

	h.Set(ctx, apps("b", "c"))
	gone(t, h)
	if count("a") != 0 || count("late") != 0 {
		t.Error("a copy that was stopped is not freed")
	}
	if code, _ := askHost(h, "a.localhost", "/"); code != http.StatusNotFound {
		t.Errorf("a stopped app: %d", code)
	}
	until(t, "c serves", func() bool { return h.Apps()["c"] })
	if count("b") != 1 {
		t.Error("b was started again")
	}
	h.Set(ctx, nil)
	gone(t, h)
	if n := count("b") + count("c") + len(h.Apps()); n != 0 {
		t.Errorf("%d copies are left", n)
	}
}

// A copy is freed only after the requests it works on.
func TestHostLetsRequestsFinish(t *testing.T) {
	app := asked{make(chan struct{}), make(chan struct{})}
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, app)
	n.SetCheck(anyCode)
	if _, err := n.Deploy(t.Context(), []byte("code")); err != nil {
		t.Fatal(err)
	}
	var freed atomic.Bool
	h := &Host{Follow: time.Hour, Open: func(context.Context, App) (*Node, func(), error) {
		return n, func() { freed.Store(true) }, nil
	}}
	h.Set(t.Context(), apps("a"))
	until(t, "a serves", func() bool { return h.Apps()["a"] })
	answer, stopped := make(chan string), make(chan struct{})
	go func() { _, body := askHost(h, "a", "/"); answer <- body }()
	<-app.busy
	h.Set(t.Context(), nil)
	go func() { gone(t, h); close(stopped) }()
	if code, _ := askHost(h, "a", "/"); code != http.StatusNotFound {
		t.Errorf("an app that stops: %d", code)
	}
	h.Set(t.Context(), apps("a")) // it comes back only when the old copy is gone
	soon, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if err := h.Wait(soon); !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "app a") {
		t.Errorf("waiting for a copy that stays: %v", err)
	}
	if h.Apps()["a"] {
		t.Error("two copies of an app at the same time")
	}
	if freed.Load() {
		t.Error("freed while a request is in work")
	}
	close(app.finish)
	if body := <-answer; body != "done" {
		t.Errorf("the request ends with %q", body)
	}
	<-stopped
	if !freed.Load() {
		t.Error("not freed")
	}
	until(t, "a is back", func() bool { return h.Apps()["a"] })
}

type asked struct{ busy, finish chan struct{} }

func (a asked) Run([32]byte, []byte, state.Request, state.Store) ([]byte, error) {
	a.busy <- struct{}{}
	<-a.finish
	return []byte("200 text/plain\ndone"), nil
}

// An app that is asked for with another owner is opened again for that
// owner, once the copy for the one before is gone.
func TestHostOpensAnAppAgainForAnotherOwner(t *testing.T) {
	var mu sync.Mutex
	var opened []chain.Address
	h := &Host{Follow: time.Hour, Open: func(_ context.Context, app App) (*Node, func(), error) {
		mu.Lock()
		defer mu.Unlock()
		opened = append(opened, app.Owner)
		return New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil), func() {}, nil
	}}
	owners := func() []chain.Address { mu.Lock(); defer mu.Unlock(); return slices.Clone(opened) }
	h.Set(t.Context(), []App{{Name: "a"}})
	until(t, "a serves", func() bool { return h.Apps()["a"] })
	h.Set(t.Context(), []App{{Name: "a"}})
	h.Set(t.Context(), []App{{Name: "a", Owner: chain.Address{2}}})
	until(t, "a is opened for its new owner", func() bool { return len(owners()) == 2 && h.Apps()["a"] })
	gone(t, h)
	if got := owners(); !slices.Equal(got, []chain.Address{{}, {2}}) {
		t.Errorf("opened for %v", got)
	}
	h.Set(t.Context(), nil)
	gone(t, h)
}

// gone waits for the copies that were stopped.
func gone(t *testing.T, h *Host) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := h.Wait(ctx); err != nil {
		t.Error(err)
	}
}

func hostOf(open func(name string) *Node) *Host {
	return &Host{Follow: time.Hour, Open: func(_ context.Context, app App) (*Node, func(), error) {
		return open(app.Name), func() {}, nil
	}}
}

// apps are the apps of these names, of the account of the node.
func apps(names ...string) []App {
	list := make([]App, len(names))
	for i, name := range names {
		list[i] = App{Name: name}
	}
	return list
}

// A write that waits for the chain ends when its app is stopped.
func TestHostStopsWhileTheChainDoesNotAnswer(t *testing.T) {
	c := &silent{Chain: &chain.Mem{}}
	h := hostOf(func(string) *Node { return New(c, chain.AppID{1}, chain.Address{1}, nil) })
	h.Set(t.Context(), apps("a"))
	until(t, "a serves", func() bool { return h.Apps()["a"] })
	gate := make(chan struct{})
	defer close(gate)
	c.set(gate)
	code := make(chan int)
	go func() {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPut, "/x", strings.NewReader("1"))
		r.Host = "a"
		h.ServeHTTP(w, r)
		code <- w.Code
	}()
	time.Sleep(50 * time.Millisecond) // until it stands before the chain; sooner only makes the test easier
	h.Set(t.Context(), nil)
	gone(t, h)
	select {
	case got := <-code:
		if got < 500 && got != http.StatusNotFound {
			t.Errorf("a write that was not kept: %d", got)
		}
	case <-time.After(20 * time.Second):
		t.Error("the write still waits for the chain")
	}
}

// Apps whose questions do not end leave turns for an app that has none.
func TestAppsLeaveTurnsToOthers(t *testing.T) {
	app := asked{make(chan struct{}, 1000), make(chan struct{})}
	h := hostOf(func(name string) *Node {
		var r state.Runner = app
		if name == "good" {
			r = slow{}
		}
		n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, r)
		n.SetCheck(anyCode)
		if _, err := n.Deploy(t.Context(), []byte("code")); err != nil {
			t.Error(err)
		}
		return n
	})
	h.Set(t.Context(), apps("good", "bad0", "bad1", "bad2"))
	until(t, "all serve", func() bool {
		s := h.Apps()
		return s["good"] && s["bad0"] && s["bad1"] && s["bad2"]
	})
	var wg sync.WaitGroup
	for i := range 3 {
		for range perApp {
			wg.Go(func() { askHost(h, fmt.Sprint("bad", i), "/") })
		}
	}
	half := cap(h.slots) / 2
	most := min(3*perApp, 3+half)
	until(t, "the bad apps have all they can get", func() bool { return len(h.slots) == most })
	time.Sleep(50 * time.Millisecond)
	if n := len(h.slots); n != most {
		t.Errorf("%d questions of three apps are worked on, want %d", n, most)
	}
	within(t, "a question to an app that has none", func() {
		if code, _ := askHost(h, "good", "/"); code != http.StatusOK {
			t.Errorf("answered %d", code)
		}
	})
	close(app.finish)
	wg.Wait()
	if len(h.slots)+len(h.shared) != 0 {
		t.Error("turns are not given back")
	}
}
