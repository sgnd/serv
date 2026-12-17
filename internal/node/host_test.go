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
		if _, err := New(c, id(name), chain.Address{1}, nil).Write(ctx, state.EncodeKVSet("who", []byte(name))); err != nil {
			t.Fatal(err)
		}
	}
	var mu sync.Mutex
	open := map[string]int{}
	var refused atomic.Int32
	h := &Host{Follow: time.Millisecond, Retry: time.Millisecond, Open: func(ctx context.Context, name string) (*Node, func(), error) {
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

	h.Set(ctx, []string{"a", "b", "broken", "late"})
	until(t, "a, b and late serve", func() bool { s := h.Apps(); return s["a"] && s["b"] && s["late"] })
	for host, want := range map[string]string{"a.localhost:7378": "a", "B.example.com": "b", "a": "a"} {
		if code, body := askHost(h, host, "/_serv/kv/who"); code != 200 || body != want {
			t.Errorf("%s: %d %q", host, code, body)
		}
	}
	if code, _ := askHost(h, "broken.localhost", "/"); code != http.StatusServiceUnavailable {
		t.Errorf("an app that does not start: %d", code)
	}
	for _, host := range []string{"c.localhost", "localhost", "", "a-b.localhost"} {
		if code, _ := askHost(h, host, "/_serv/kv/who"); code != http.StatusNotFound {
			t.Errorf("%q: %d", host, code)
		}
	}

	// What another node writes is seen here.
	if _, err := New(c, id("b"), chain.Address{1}, nil).Write(ctx, state.EncodeKVSet("who", []byte("b2"))); err != nil {
		t.Fatal(err)
	}
	until(t, "b follows its log", func() bool { _, body := askHost(h, "b.x", "/_serv/kv/who"); return body == "b2" })

	h.Set(ctx, []string{"b", "c"})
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
	if n := count("b") + count("c") + len(h.Apps()); n != 0 {
		t.Errorf("%d copies are left", n)
	}
}

// A copy is freed only after the requests it works on.
func TestHostLetsRequestsFinish(t *testing.T) {
	app := asked{make(chan struct{}), make(chan struct{})}
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, app)
	if _, err := n.Deploy(t.Context(), []byte("code")); err != nil {
		t.Fatal(err)
	}
	var freed atomic.Bool
	h := &Host{Follow: time.Hour, Open: func(context.Context, string) (*Node, func(), error) {
		return n, func() { freed.Store(true) }, nil
	}}
	h.Set(t.Context(), []string{"a"})
	until(t, "a serves", func() bool { return h.Apps()["a"] })
	answer, stopped := make(chan string), make(chan struct{})
	go func() { _, body := askHost(h, "a", "/"); answer <- body }()
	<-app.busy
	go func() { h.Set(t.Context(), nil); close(stopped) }()
	until(t, "a is not asked for any more", func() bool { h.mu.Lock(); defer h.mu.Unlock(); return len(h.copies) == 0 })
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
}

type asked struct{ busy, finish chan struct{} }

func (a asked) Run([32]byte, []byte, state.Request, state.Store) ([]byte, error) {
	a.busy <- struct{}{}
	<-a.finish
	return []byte("200 text/plain\ndone"), nil
}

func TestReadApps(t *testing.T) {
	got, err := ReadApps("# shops\nshop\r\n\n  blog-2\nshop\n")
	if err != nil || !slices.Equal(got, []string{"shop", "blog-2"}) {
		t.Errorf("%q, %v", got, err)
	}
	for _, bad := range []string{"Shop", "a.b", "-a", "a b", "a/b", strings.Repeat("a", 64)} {
		if _, err := ReadApps("ok\n" + bad); err == nil || !strings.Contains(err.Error(), "line 2") {
			t.Errorf("%q: %v", bad, err)
		}
	}
}
