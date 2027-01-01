package cgi

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/rv/rvtest"
	"github.com/sgnd/serv/internal/state"
)

// withStep is testdata/step twice: a package whose server takes any data, and
// one whose server wants the shape 2 and whose step brings the data into it.
func withStep(t *testing.T) (older, newer []byte) {
	t.Helper()
	program := built(t, "./testdata/step")
	pack := func(s Start) []byte {
		s.Args = []string{"/app"}
		code, err := Pack(program, map[string][]byte{StartName: StartFile(s)})
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	return pack(Start{}), pack(Start{Env: []string{"WANT=2"}, Migrate: []string{"/app", "migrate"}})
}

// Code and data change together or not at all: a step that fails leaves the
// code before with its data, also when it changed something first, and also
// when it is on the log already. Once it works, every node has the same state,
// and a rollback does not run a step again.
func TestAStepIsAllOrNothing(t *testing.T) {
	older, newer := withStep(t)
	ctx, ledger := t.Context(), &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}
	n := node.New(ledger, chain.AppID{6}, chain.Address{1}, &Runner{})
	n.SetCheck(Check)
	write := func(entry []byte) {
		t.Helper()
		if _, err := n.Write(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	says := func(n *node.Node) string {
		t.Helper()
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /\n"), nil, 1_700_000_000) })
		if err != nil {
			t.Fatal(err)
		}
		_, body, _ := strings.Cut(string(out), "\n")
		return body
	}
	if _, err := n.Deploy(ctx, older); err != nil {
		t.Fatal(err)
	}
	write(state.EncodeKVSet(filePrefix+"shape", []byte("1")))
	write(state.EncodeKVSet(filePrefix+"fail", []byte("x")))

	before := n.Status()
	if _, err := n.Deploy(ctx, newer); err == nil || !strings.Contains(err.Error(), "ended with code 4: the step gives up") || n.Status() != before {
		t.Errorf("a step that fails when it is tried: %v; something was written: %v", err, n.Status() != before)
	}
	was, _ := n.AppHash()
	entries := state.EncodeApp(newer) // by a node that did not try it, or before the data changed
	for i, e := range entries {
		_, err := n.Write(ctx, e)
		if last := i == len(entries)-1; last && !errors.Is(err, state.ErrMigration) || !last && err != nil {
			t.Fatalf("entry %d of %d: %v", i+1, len(entries), err)
		}
	}
	if now, _ := n.AppHash(); now != was {
		t.Error("code whose step failed is the app")
	}
	if got := says(n); got != `wants "", has "1"` {
		t.Errorf("after a step that failed on the log: %s", got)
	}

	write(state.EncodeKVDel(filePrefix + "fail"))
	if _, err := n.Deploy(ctx, newer); err != nil {
		t.Fatal(err)
	}
	if got := says(n); got != `wants "2", has "2"` {
		t.Errorf("after the step: %s", got)
	}
	write(state.EncodeKVSet(filePrefix+"shape", []byte("3")))
	if err := n.Rollback(ctx, was, ""); err != nil {
		t.Fatal(err)
	}
	if got := says(n); got != `wants "", has "3"` {
		t.Errorf("after the rollback: %s", got)
	}
	late := node.New(ledger, chain.AppID{6}, chain.Address{2}, &Runner{})
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if late.Status() != n.Status() {
		t.Errorf("a node that replays the log: %+v, the first %+v", late.Status(), n.Status())
	}
}

// A step ends within the steps it may take, or has failed. Those are its own:
// not those of a request.
func TestAStepHasALimitOfItsOwn(t *testing.T) {
	older, newer := withStep(t)
	r := &Runner{Limit: 1000, StepLimit: 50_000_000}
	store := memory{}
	if err := r.Migrate([32]byte{}, older, 0, store); err != nil || len(store) != 0 {
		t.Errorf("code without a step: %v, %d values", err, len(store))
	}
	if err := r.Migrate([32]byte{}, newer, 0, store); err != nil || string(store[filePrefix+"shape"]) != "2" {
		t.Errorf("a step: %v, the shape is %q", err, store[filePrefix+"shape"])
	}
	store[filePrefix+"forever"] = []byte("x")
	if err := r.Migrate([32]byte{}, newer, 0, store); err == nil || !strings.Contains(err.Error(), "did not end in 50000000 steps") {
		t.Errorf("a step that does not end: %v", err)
	}
	if r.Picture().(*Runner).StepLimit != r.StepLimit {
		t.Error("a trial has another limit")
	}
}

// What the file about the start says of a step is read as it was written, and
// a step nobody could run is refused before a deploy.
func TestTheStepOfAPackage(t *testing.T) {
	program := rvtest.Program(rvtest.RISCV, "")
	pack := func(files map[string][]byte, all ...Start) ([]byte, error) {
		packed := map[string][]byte{StartName: StartFile(all...)}
		for name, data := range files {
			packed[name] = data
		}
		return Pack(program, packed)
	}
	step := []string{"/app", "to\nthe next", "2"}
	code, err := pack(nil, Start{Args: []string{"/app"}, Migrate: step})
	if err != nil {
		t.Fatal(err)
	}
	if starts, _, err := About(code); err != nil || len(starts) != 1 || !slices.Equal(starts[0].Migrate, step) || !HasStep(code) || HasStep(program) {
		t.Errorf("the step is read as %+v, %v", starts, err)
	}
	if err := Check(code); err != nil {
		t.Errorf("a step that can run: %v", err)
	}
	for name, c := range map[string]struct {
		files map[string][]byte
		all   []Start
		says  string
	}{
		"a program that is not there": {nil, []Start{{Args: []string{"/app"}, Migrate: []string{"/none"}}}, `"/none" is no program`},
		"a step without a name":       {nil, []Start{{Args: []string{"/app"}, Migrate: []string{""}}}, "names no program"},
		"one of two containers": {map[string][]byte{"a/x": program, "b/x": program},
			[]Start{{Container: "a", Args: []string{"/x"}, Migrate: []string{"/x"}}, {Container: "b", Args: []string{"/x"}}}, "only a package of one"},
	} {
		if _, err := pack(c.files, c.all...); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v; want %q", name, err, c.says)
		}
	}
	other, err := pack(map[string][]byte{"other": rvtest.Program(62, "")}, Start{Args: []string{"/app"}, Migrate: []string{"/other"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := Check(other); err == nil || !strings.Contains(err.Error(), "the migration step") {
		t.Errorf("a step for another processor: %v", err)
	}
}
