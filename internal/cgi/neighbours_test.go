package cgi

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// neighbours is a package of a front that asks a second container, which
// has this environment, as more after it have.
func neighbours(t *testing.T, web []string, others ...[]string) []byte {
	t.Helper()
	program := built(t, "./testdata/neighbours")
	starts := []Start{{Container: "web", Front: 80, Args: []string{"/app"}, Env: append(web, "DO=web")}}
	files := map[string][]byte{"web/app": program}
	for i, env := range others {
		name := "c" + itoa(i)
		starts = append(starts, Start{Container: name, Args: []string{"/app"}, Env: env})
		files[name+"/app"] = program
	}
	files[StartName] = StartFile(starts...)
	code, err := Pack(program, files)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// What the trial accepts is also a server on a node, and answers.
func TestContainersWithMuchMemory(t *testing.T) {
	code := neighbours(t, []string{"HOLD=80"}, []string{"HOLD=80"})
	if _, listens, end, err := Compiled(context.Background(), code, sqldb.Engine{}); !listens || err != nil {
		t.Fatal(end, err)
	}
	_, ask := deployed(t, code)
	for _, method := range []string{"GET", "POST", "GET"} {
		if got, err := ask(method); got != "hello[]" || err != nil {
			t.Errorf("%s: %q, %v", method, got, err)
		}
	}
}

func TestTheTrialSeesWhatANodeWould(t *testing.T) {
	slow := neighbours(t, []string{"COUNT=200"})
	if _, listens, end, err := Compiled(context.Background(), slow, sqldb.Engine{}); !listens || err != nil {
		t.Fatal(end, err)
	}
	if Starts(slow, sqldb.Engine{}) {
		t.Error("a node starts what needs more steps than it gives")
	}
	if !Starts(neighbours(t, nil, nil), sqldb.Engine{}) {
		t.Error("a node does not start an ordinary app")
	}
	_, listens, end, err := Compiled(context.Background(), neighbours(t, nil, []string{"DO=fail"}), sqldb.Engine{})
	if listens || err != nil || !strings.Contains(end, "c0 ended with code 1: no such table") {
		t.Errorf("%v, %q, %v", listens, end, err)
	}
}

func TestContainersDoNotKillEachOther(t *testing.T) {
	_, ask := deployed(t, neighbours(t, nil, []string{"DO=kill"}))
	// Its own number is 2; the front has 1, which means itself here.
	want := "hello[<nil> <nil> no such process no such process no such process]"
	if got, err := ask("GET"); err != nil || got != want {
		t.Errorf("%q, %v", got, err)
	}
}

// A server that has said its answer is whole hears at once that the client
// is gone, whatever else goes on in the app.
func TestAServerThatWaitsForTheEnd(t *testing.T) {
	program := built(t, "./testdata/neighbours")
	code, err := Pack(program, map[string][]byte{"web/app": program, StartName: StartFile(Start{Container: "web", Front: 80, Args: []string{"/app"}, Env: []string{"DO=last"}})})
	if err != nil {
		t.Fatal(err)
	}
	_, ask := deployed(t, code)
	for _, method := range []string{"GET", "POST", "GET"} {
		if got, err := ask(method); got != "last" || err != nil {
			t.Errorf("%s: %q, %v", method, got, err)
		}
	}
}

// Many containers with one large program are refused before all are read.
func TestManyLargeContainers(t *testing.T) {
	others := make([][]string, 30)
	for i := range others {
		others[i] = []string{"HOLD=30"}
	}
	if Starts(neighbours(t, nil, others...), sqldb.Engine{}) {
		t.Error("900 MiB are held")
	}
}

// A connection from outside reaches the Postgres of the app in whatever
// container it is, as from its own computer. An entry of the log changes it
// on every node; a question, and one it did not answer to the end, do not.
func TestAConnectionToTheDatabase(t *testing.T) {
	code := neighbours(t, nil, nil, []string{"DO=pg"})
	node := func() (*Runner, *state.Machine) {
		r := &Runner{}
		m := &state.Machine{Runner: Either{Program: r}, SQL: sqldb.Engine{}}
		for _, e := range state.EncodeApp(code) {
			if _, err := m.Apply(chain.Entry{Time: 1700000000, Data: e}); err != nil {
				t.Fatal(err)
			}
		}
		return r, m
	}
	r, m := node()
	ask := func(m *state.Machine, said string) (string, error) {
		out, err := m.AskDatabase("", []byte(said), 1700000000)
		return string(out[min(5, len(out)):]), err
	}
	write := func(m *state.Machine, said string) (string, error) {
		res, err := m.Apply(chain.Entry{Time: 1700000000, Data: state.EncodeDatabase("", []byte(said))})
		return string(res.Value[min(5, len(res.Value)):]), err
	}
	for i, c := range []struct {
		do   func(*state.Machine, string) (string, error)
		want string
	}{{ask, "1"}, {ask, "1"}, {write, "1"}, {write, "2"}, {ask, "3"}} {
		if got, err := c.do(m, "hi"); got != c.want+" 127.0.0.1:1 hi" || err != nil {
			t.Errorf("%d: %q, %v, want number %s", i, got, err, c.want)
		}
	}
	before := m.Root()
	if got, err := write(m, "half"); err == nil || !strings.Contains(err.Error(), "did not answer to the end") {
		t.Errorf("half an answer: %q, %v", got, err)
	}
	if m.Root() != before {
		t.Error("half an answer changed the app")
	}
	if out, err := m.Query([]byte("GET /\n"), nil, 1700000000); err != nil || !strings.HasSuffix(string(out), "hello[]") {
		t.Errorf("a request over HTTP after that: %q, %v", out, err)
	}

	other, n := node()
	for range 2 {
		if _, err := write(n, "hi"); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(other.Process(), r.Process()) || n.Root() != m.Root() {
		t.Error("another node that reads the same entries has another app")
	}
}

// Of two databases a connection reaches the one it names, whichever comes
// first; one that names none is refused, on every node alike.
func TestAConnectionNamesItsDatabase(t *testing.T) {
	m := state.Machine{Runner: Either{Program: &Runner{}}, SQL: sqldb.Engine{}}
	for _, e := range state.EncodeApp(neighbours(t, nil, nil, []string{"DO=pg", "NAME= one"}, []string{"DO=pg", "NAME= two"})) {
		if _, err := m.Apply(chain.Entry{Time: 1700000000, Data: e}); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range []struct{ container, want, wrong string }{
		{"c2", "1 127.0.0.1:1 hi two", ""},
		{"c1", "1 127.0.0.1:1 hi one", ""},
		{"c2", "2 127.0.0.1:1 hi two", ""},
		{"", "", "2 containers of the app listen on port 5432"},
		{"c0", "", `nobody listens on port 5432 in the container "c0"`},
		{"c9", "", `no container "c9"`},
	} {
		before := m.Root()
		res, err := m.Apply(chain.Entry{Time: 1700000000, Data: state.EncodeDatabase(c.container, []byte("hi"))})
		if c.wrong != "" {
			if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), c.wrong) || m.Root() != before {
				t.Errorf("%q: %v, want %q and no change", c.container, err, c.wrong)
			}
			continue
		}
		if got := string(res.Value[min(5, len(res.Value)):]); got != c.want || err != nil {
			t.Errorf("%q: %q, %v, want %q", c.container, got, err, c.want)
		}
	}
}

func TestAnAppWithoutADatabase(t *testing.T) {
	m := state.Machine{Runner: Either{Program: &Runner{}}, SQL: sqldb.Engine{}}
	if _, err := m.AskDatabase("", nil, 1); !errors.Is(err, state.ErrNoApp) {
		t.Errorf("no app: %v", err)
	}
	for _, e := range state.EncodeApp(neighbours(t, nil, nil)) {
		if _, err := m.Apply(chain.Entry{Time: 1700000000, Data: e}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.AskDatabase("", nil, 1700000000); !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), "brought no Postgres") {
		t.Errorf("nobody listens: %v", err)
	}
	for _, e := range state.EncodeApp([]byte("no program")) {
		if _, err := m.Apply(chain.Entry{Time: 1700000000, Data: e}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := m.AskDatabase("", nil, 1700000000); !errors.Is(err, state.ErrAppFailed) {
		t.Errorf("an app that is no Linux program: %v", err)
	}
}
