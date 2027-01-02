package cgi

import (
	"fmt"
	"slices"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// What a server prints while it starts and for each request is told, in the
// order it was written, also for a request that it does not answer. Of a
// program that is started for every request it is standard error alone: the
// answer to a visitor is not output. And a node where somebody listens has the
// same state as one where nobody does.
func TestWhatAProgramPrints(t *testing.T) {
	program := built(t, "./testdata/prints")
	once, err := Pack(program, map[string][]byte{StartName: StartFile(Start{Args: []string{"/app", "once"}})})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		code  []byte
		paths []string // the last one fails when it is /end
		want  []string
	}{
		{"a server", program, []string{"/a", "/end"}, []string{
			"start stdout listens soon",
			"request stdout /a", "request stderr asked",
			"request stdout /end", "request stderr asked",
		}},
		// It is started once when it becomes the app, to see which kind it is.
		{"once", once, []string{"/a"}, []string{
			"start stderr once", "start stdout Content-Type: text/plain", "start stdout ", "start stdout the answer",
			"request stderr once",
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []string
			heard := &state.Machine{Runner: &Runner{}, Output: func(p state.Printed) {
				for _, l := range p.Lines {
					got = append(got, fmt.Sprintf("%s %s %s", p.Run, l.Stream, l.Text))
				}
			}}
			alone := &state.Machine{Runner: &Runner{}}
			entries := state.EncodeApp(tc.code)
			for _, path := range tc.paths {
				entries = append(entries, state.EncodeCall([]byte("POST "+path+"\n"), nil))
			}
			for i, data := range entries {
				e := chain.Entry{Seq: uint64(i), Time: 1_700_000_000, Data: data}
				_, errA := heard.Apply(e)
				_, errB := alone.Apply(e)
				fails := i == len(entries)-1 && tc.paths[len(tc.paths)-1] == "/end"
				if (errA != nil) != fails || (errB != nil) != fails {
					t.Fatalf("entry %d: %v, and with nobody who listens %v", i, errA, errB)
				}
				if heard.Root() != alone.Root() {
					t.Fatalf("entry %d: the state is another one when somebody listens", i)
				}
			}
			if !slices.Equal(got, tc.want) {
				t.Errorf("printed %q, want %q", got, tc.want)
			}
		})
	}
}
