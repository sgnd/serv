package cgi

import (
	"context"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/sqldb"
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
