package node

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// silent is a chain that does not answer while gate is closed.
type silent struct {
	chain.Chain
	mu   sync.Mutex
	gate chan struct{} // nil: it answers
}

func (s *silent) set(gate chan struct{}) { s.mu.Lock(); s.gate = gate; s.mu.Unlock() }

func (s *silent) wait(ctx context.Context) error {
	s.mu.Lock()
	gate := s.gate
	s.mu.Unlock()
	if gate == nil {
		return nil
	}
	select {
	case <-gate:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *silent) Append(ctx context.Context, app chain.AppID, from chain.Address, data []byte) (chain.Entry, error) {
	if err := s.wait(ctx); err != nil {
		return chain.Entry{}, err
	}
	return s.Chain.Append(ctx, app, from, data)
}

func (s *silent) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if err := s.wait(ctx); err != nil {
		return nil, err
	}
	return s.Chain.Read(ctx, app, from, limit)
}

// within fails the test when f takes longer than a read may.
func within(t *testing.T, what string, f func()) {
	t.Helper()
	done := make(chan struct{})
	go func() { defer close(done); f() }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		t.Fatalf("%s waits", what)
	}
}

func TestReadsGoOnWhileTheChainDoesNotAnswer(t *testing.T) {
	c := &silent{Chain: &chain.Mem{}}
	n := New(c, chain.AppID{1}, chain.Address{1}, nil)
	ctx := t.Context()
	if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte("1"))); err != nil {
		t.Fatal(err)
	}
	gate := make(chan struct{})
	c.set(gate)
	done := make(chan error, 2)
	go func() { _, err := n.Write(ctx, state.EncodeKVSet("a", []byte("2"))); done <- err }()
	go func() { done <- n.Sync(ctx) }()
	time.Sleep(50 * time.Millisecond) // until both stand before the chain; sooner only makes the test easier
	get := func() string {
		w := httptest.NewRecorder()
		n.Services().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_serv/kv/a", nil))
		return w.Body.String()
	}
	within(t, "a read", func() {
		if v := get(); v != "1" {
			t.Errorf("read %q while the chain is away, want 1", v)
		}
		n.Status()
	})
	close(gate)
	for range 2 {
		if err := <-done; err != nil {
			t.Error(err)
		}
	}
	if v := get(); v != "2" {
		t.Errorf("read %q after the write was answered, want 2", v)
	}
}

// slow is an app that takes its time for what it is told, not for what it is asked.
type slow struct{ busy, finish chan struct{} }

func (s slow) Run(_ [32]byte, _ []byte, req state.Request, store state.Store) ([]byte, error) {
	if !req.Query {
		s.busy <- struct{}{}
		<-s.finish
		return nil, store.Set("a", []byte("new"))
	}
	v, _ := store.Get("a")
	return append([]byte("200 text/plain\n"), v...), nil
}

func TestReadsGoOnWhileTheAppWorks(t *testing.T) {
	app := slow{make(chan struct{}), make(chan struct{})}
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, app)
	n.SetCheck(anyCode)
	ctx := t.Context()
	if _, err := n.Deploy(ctx, []byte("code")); err != nil {
		t.Fatal(err)
	}
	ask := func() string {
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return w.Body.String()
	}
	done := make(chan error, 1)
	go func() { _, err := n.Write(ctx, state.EncodeCall([]byte("POST /\n"), nil)); done <- err }()
	<-app.busy
	within(t, "a question", func() {
		if v := ask(); v != "" {
			t.Errorf("a question sees %q of a request that is not finished", v)
		}
	})
	close(app.finish)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if v := ask(); v != "new" {
		t.Errorf("after the request the question answers %q", v)
	}
}

// Every writer must be told what its own entry gave back, whoever applied it.
func TestWritersAtTheSameTimeGetTheirOwnAnswers(t *testing.T) {
	c := &chain.Mem{}
	n, other := New(c, chain.AppID{1}, chain.Address{1}, nil), New(c, chain.AppID{1}, chain.Address{2}, nil)
	ctx := t.Context()
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			name := fmt.Sprint("q", i)
			at := n
			if i%4 == 0 {
				at = other
			}
			for k := range 10 {
				msg := fmt.Sprint(i, "/", k)
				if _, err := at.Write(ctx, state.EncodeQueuePush(name, []byte(msg))); err != nil {
					t.Error(err)
				}
				res, err := at.Write(ctx, state.EncodeQueuePop(name))
				if err != nil || string(res.Value) != msg {
					t.Errorf("popped %q (%v), want %q", res.Value, err, msg)
				}
				// It does nothing for what the state holds: it is sent, and is bad.
				if _, err := at.Write(ctx, state.EncodeSitePut("f", "text/plain", [][32]byte{{1}})); !errors.Is(err, state.ErrBadEntry) {
					t.Errorf("a bad entry gave %v", err)
				}
			}
		})
	}
	wg.Wait()
	if err := errors.Join(n.Sync(ctx), other.Sync(ctx)); err != nil {
		t.Fatal(err)
	}
	if a, b := n.Status(), other.Status(); a != b || a.Applied != 1200 {
		t.Errorf("the nodes are at %+v and %+v", a, b)
	}
	if len(n.writers) != 0 {
		t.Error("writers are left over")
	}
}

// An app works on so many questions at a time; one more waits, and stops
// waiting when its client does.
func TestQuestionsWaitForTheirTurn(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	in, out := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for range perApp {
		wg.Go(func() {
			if err := n.Ask(t.Context(), func(*state.Machine) { in <- struct{}{}; <-out }); err != nil {
				t.Error(err)
			}
		})
	}
	for range perApp {
		<-in
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	err := n.Ask(ctx, func(*state.Machine) { t.Error("one question too many is worked on") })
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "waiting") {
		t.Errorf("the one that waits ends with %v", err)
	}
	close(out)
	wg.Wait()
	if err := n.Ask(t.Context(), func(*state.Machine) {}); err != nil {
		t.Error(err)
	}
}

// endless is a chain to which somebody writes whenever it is read.
type endless struct {
	chain.Chain
	away  bool // after the second read nothing can be read: the first is before the write
	reads int
}

func (e *endless) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if e.away && e.reads == 2 {
		return nil, errors.New("the chain is away")
	}
	e.reads++
	entries, err := e.Chain.Read(ctx, app, from, limit)
	if err == nil && !e.away {
		_, err = e.Chain.Append(ctx, app, chain.Address{9}, state.EncodeKVSet("b", nil))
	}
	return entries, err
}

func (e *endless) Head(ctx context.Context, app chain.AppID) (uint64, chain.Hash, error) {
	if e.away && e.reads == 2 {
		return 0, chain.Hash{}, errors.New("the chain is away")
	}
	return e.Chain.Head(ctx, app)
}

// A write is answered after its own entry, however much others write and
// also when the chain goes away right after it.
func TestAWriteEndsWithItsEntry(t *testing.T) {
	for _, away := range []bool{false, true} {
		n := New(&endless{Chain: &chain.Mem{}, away: away}, chain.AppID{1}, chain.Address{1}, nil)
		within(t, "a write", func() {
			if _, err := n.Write(t.Context(), state.EncodeKVSet("a", []byte("1"))); err != nil {
				t.Errorf("away %v: %v", away, err)
			}
		})
	}
}

// counting counts the databases that are open at the same time.
type counting struct {
	state.SQLEngine
	mu       sync.Mutex
	in, most int
}

func (c *counting) Columns(image []byte, now uint64, sql string) ([]string, bool, uint64, error) {
	c.mu.Lock()
	c.in++
	c.most = max(c.most, c.in)
	c.mu.Unlock()
	defer func() { c.mu.Lock(); c.in--; c.mu.Unlock() }()
	time.Sleep(20 * time.Millisecond)
	return c.SQLEngine.Columns(image, now, sql)
}

func TestPreparingWaitsForItsTurn(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	engine := &counting{SQLEngine: n.machine.SQL}
	n.machine.SQL = engine
	if _, err := n.Write(t.Context(), state.EncodeSQL("CREATE TABLE t(a)", nil)); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 4 * perApp {
		wg.Go(func() {
			if columns, _, err := (served{n, t.Context(), t.Context()}).SQLColumns("SELECT a FROM t"); err != nil || len(columns) != 1 {
				t.Error(columns, err)
			}
		})
	}
	wg.Wait()
	if engine.most != perApp {
		t.Errorf("%d databases open at the same time, want %d", engine.most, perApp)
	}
}

// The turn that is free for the first question of an app goes to one of its
// questions that wait, not only to a new one.
func TestAWaitingQuestionBecomesTheFirst(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	n.shared, n.host = make(chan struct{}, 1), make(chan struct{}, 2)
	n.shared <- struct{}{} // another app has it, for good
	n.host <- struct{}{}
	in, out := make(chan struct{}), make(chan struct{})
	var wg sync.WaitGroup
	for range perApp {
		wg.Go(func() {
			if err := n.Ask(t.Context(), func(*state.Machine) { in <- struct{}{}; <-out }); err != nil {
				t.Error(err)
			}
		})
	}
	within(t, "one question after the other", func() {
		for range perApp {
			<-in
			out <- struct{}{}
		}
	})
	wg.Wait()
}

// Who has the answer to a write reads what it did, also while others
// follow the same log.
func TestAReadAfterAWriteSeesIt(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	ctx, stop := context.WithCancel(t.Context())
	var wg sync.WaitGroup
	for range 2 {
		wg.Go(func() {
			for ctx.Err() == nil {
				_ = n.Sync(ctx)
			}
		})
	}
	for i := range 3000 {
		want := fmt.Sprint(i)
		if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte(want))); err != nil {
			t.Fatal(err)
		}
		n.View(func(m *state.Machine) {
			if v, _ := m.KV("a"); string(v) != want {
				t.Errorf("read %q after %q was written", v, want)
			}
		})
	}
	stop()
	wg.Wait()
}
