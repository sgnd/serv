package state

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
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
