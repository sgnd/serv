package state

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// shaped is a runner that keeps the app running. Its code starts only with the
// data it is for: the stored value "shape" is its first byte. A start writes
// the code under "started", and a request is answered with the code.
type shaped struct {
	hash [32]byte
	up   bool
}

func (s *shaped) Start(hash [32]byte, code []byte, _ uint64, store Store) bool {
	shape, _ := store.Get("shape")
	s.hash, s.up = hash, string(shape) == string(code[:1])
	return s.up && store.Set("started", code) == nil
}

func (s *shaped) Unready([32]byte, []byte) error {
	if !s.up {
		return errors.New("the data has another shape")
	}
	return nil
}

func (s *shaped) Picture() Runner { c := *s; return &c }

func (s *shaped) Run(hash [32]byte, code []byte, _ Request, _ Store) ([]byte, error) {
	if !s.up || s.hash != hash {
		return nil, errors.New("it does not run")
	}
	return append([]byte("200 text/plain\n"), code...), nil
}

// deployed applies the entries of a deploy of code, which must be taken.
func deployed(t *testing.T, m *Machine, code string) {
	t.Helper()
	for _, e := range EncodeApp([]byte(code)) {
		apply(t, m, 1, e)
	}
}

// answers is what the app answers a question.
func answers(m *Machine) string {
	out, err := m.Query([]byte("GET /\n"), nil, 1)
	if err != nil {
		return err.Error()
	}
	return strings.TrimPrefix(string(out), "200 text/plain\n")
}

// A trial tells how code would do with the data that is there, and leaves
// the machine and the program that runs as they were.
func TestATrialChangesNothing(t *testing.T) {
	m := &Machine{Runner: &shaped{}}
	apply(t, m, 1, EncodeKVSet("shape", []byte("a")))
	deployed(t, m, "a1")
	root := m.Root()
	if _, err := m.Try([]byte("b1"), nil, 1); err == nil || !strings.Contains(err.Error(), "the data has another shape") {
		t.Errorf("code for other data: %v", err)
	}
	if out, err := m.Try([]byte("a2"), nil, 1); err != nil || out != nil {
		t.Errorf("code for this data: %q, %v", out, err)
	}
	if out, err := m.Try([]byte("a2"), []byte("GET /\n"), 1); err != nil || string(out) != "200 text/plain\na2" {
		t.Errorf("code for this data, asked: %q, %v", out, err)
	}
	if hash, _ := m.AppHash(); m.Root() != root || hash != sha256.Sum256([]byte("a1")) || answers(m) != "a1" {
		t.Errorf("after the trials the app answers %q, and the state is another: %v", answers(m), m.Root() != root)
	}
	if _, err := (&Machine{}).Try([]byte("a"), []byte("GET /\n"), 1); err == nil {
		t.Error("a machine that runs nothing says that code answers")
	}
}

// A rollback makes the code before the app again, by its hash, on every
// machine that reads the log; what the newer code wrote stays. The other code
// can be brought back in the same way.
func TestTheCodeBeforeComesBack(t *testing.T) {
	a, b := sha256.Sum256([]byte("a1")), sha256.Sum256([]byte("a2"))
	log := [][]byte{EncodeKVSet("shape", []byte("a"))}
	log = append(log, EncodeApp([]byte("a1"))...)
	log = append(log, EncodeApp([]byte("a2"))...)
	log = append(log, EncodeKVSet("by the newer", []byte("x")))
	m, replay := &Machine{Runner: &shaped{}}, &Machine{Runner: &shaped{}}
	for _, e := range log {
		apply(t, m, 1, e)
	}
	if hash, size, ok := m.Before(); !ok || hash != a || size != 2 {
		t.Fatalf("before it ran %x of %d bytes (%v), want %x", hash, size, ok, a)
	}
	for _, c := range []struct {
		to     [32]byte
		answer string
		before [32]byte
	}{{a, "a1", b}, {b, "a2", a}} {
		for _, e := range EncodeApp(BackTo(c.to)) {
			log = append(log, e)
			apply(t, m, 1, e)
		}
		if hash, ok := m.AppHash(); !ok || hash != c.to || answers(m) != c.answer {
			t.Errorf("the app is %x and answers %q, want %q", hash, answers(m), c.answer)
		}
		if hash, _, _ := m.Before(); hash != c.before {
			t.Errorf("the code before is %x, want the one that was replaced", hash)
		}
	}
	if v, _ := m.KV("by the newer"); string(v) != "x" {
		t.Errorf("what the newer code wrote is %q", v)
	}
	for _, e := range log {
		apply(t, replay, 1, e)
	}
	if replay.Root() != m.Root() || answers(replay) != answers(m) {
		t.Error("a machine that replays the log comes to another state")
	}
}

// Only the code that ran right before comes back. Another hash, the code of
// now, or a rollback when there is nothing before, change nothing.
func TestARollbackToOtherCode(t *testing.T) {
	m := &Machine{}
	refused := func(what string, code []byte) {
		t.Helper()
		root := m.Root()
		entries := EncodeApp(BackTo(sha256.Sum256(code)))
		apply(t, m, 1, entries[0])
		if _, err := m.Apply(chain.Entry{Time: 1, Data: entries[1]}); !errors.Is(err, ErrNotBefore) {
			t.Errorf("%s: %v, want ErrNotBefore", what, err)
		}
		if m.Root() != root {
			t.Errorf("%s: the state changed", what)
		}
	}
	refused("no code at all", []byte("a"))
	deployed(t, m, "a")
	refused("the code of now, and none before", []byte("a"))
	deployed(t, m, "b")
	deployed(t, m, "b") // the same again: the one before is still a
	refused("the code of now", []byte("b"))
	refused("code that never ran", []byte("c"))
	if hash, _, ok := m.Before(); !ok || hash != sha256.Sum256([]byte("a")) {
		t.Errorf("the code before is %x (%v)", hash, ok)
	}
	// Text that is not exactly that of a rollback is code like any other.
	text := string(BackTo(sha256.Sum256([]byte("a"))))
	for _, code := range []string{text + "\n", strings.ToUpper(text), strings.Replace(text, "1\n", "2\n", 1), text[:len(text)-1] + " "} {
		deployed(t, m, code)
		if hash, _ := m.AppHash(); hash != sha256.Sum256([]byte(code)) {
			t.Errorf("%q was taken for a rollback", code)
		}
	}
}

// The code before is not in the root: a log that was written when there was no
// rollback keeps the root it had.
func TestTheCodeBeforeIsNotInTheRoot(t *testing.T) {
	one, two := &Machine{}, &Machine{}
	deployed(t, one, "b")
	deployed(t, two, "a")
	deployed(t, two, "b")
	if one.Root() != two.Root() {
		t.Error("what ran before changes the root")
	}
}

// stepping is shaped with a step: code that holds "+" brings the data into its
// shape first, and code that holds "!" does so and then fails.
type stepping struct{ *shaped }

func (s stepping) Picture() Runner { c := *s.shaped; return stepping{&c} }

func (s stepping) Migrate(_ [32]byte, code []byte, _ uint64, store Store) error {
	text := string(code)
	if strings.ContainsAny(text, "+!") {
		if err := store.Set("shape", code[:1]); err != nil {
			return err
		}
	}
	switch {
	case strings.Contains(text, "!!"):
		panic("index out of range")
	case strings.Contains(text, "!"):
		return errors.New("half way")
	}
	return nil
}

// The step runs before the code starts, and what it wrote is kept with the
// code or not at all. A trial runs it too, and keeps nothing.
func TestCodeAndDataChangeTogether(t *testing.T) {
	m := &Machine{Runner: stepping{&shaped{}}}
	apply(t, m, 1, EncodeKVSet("shape", []byte("a")))
	deployed(t, m, "a1")
	root := m.Root()
	for _, code := range []string{"b!", "b!!"} {
		if _, err := m.Try([]byte(code), nil, 1); !errors.Is(err, ErrMigration) {
			t.Errorf("a trial of %q: %v, want ErrMigration", code, err)
		}
		entries := EncodeApp([]byte(code))
		apply(t, m, 1, entries[0])
		if _, err := m.Apply(chain.Entry{Time: 1, Data: entries[1]}); !errors.Is(err, ErrMigration) {
			t.Errorf("a deploy of %q: %v, want ErrMigration", code, err)
		}
		if _, _, ok := m.Before(); ok || m.Root() != root || answers(m) != "a1" {
			t.Errorf("after %q the app answers %q, and the state is another: %v", code, answers(m), m.Root() != root)
		}
	}
	if _, err := m.Try([]byte("b+"), nil, 1); err != nil || m.Root() != root {
		t.Errorf("a trial of code whose step works: %v; the state is another: %v", err, m.Root() != root)
	}
	deployed(t, m, "b+")
	if shape, _ := m.KV("shape"); string(shape) != "b" || answers(m) != "b+" {
		t.Errorf("after the step the shape is %q and the app answers %q", shape, answers(m))
	}
}
