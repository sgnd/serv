package state

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// talking is a runner that prints. A request prints its payload to standard
// output, and fails when that has "fail" in it.
type talking struct{}

func say(store Store, toErrors bool, text string) {
	if to := PrintsTo(store); to != nil {
		to(toErrors, []byte(text))
	}
}

func (talking) Start(_ [32]byte, _ []byte, _ uint64, store Store) bool {
	say(store, true, "up")
	return false
}

func (talking) Migrate(_ [32]byte, _ []byte, _ uint64, store Store) error {
	say(store, false, "step\n")
	return nil
}

func (talking) Run(_ [32]byte, _ []byte, req Request, store Store) ([]byte, error) {
	say(store, false, string(req.Payload))
	if bytes.Contains(req.Payload, []byte("fail")) {
		return nil, errors.New("it fails")
	}
	return []byte("200 text/plain\nok"), store.Set("asked", req.Payload)
}

// What an app prints is told with what it was printed for, also when the
// request fails, and the state is the same whether somebody wants it or not.
func TestWhatAnAppPrintsIsTold(t *testing.T) {
	var told []string
	heard := &Machine{Runner: talking{}, Output: func(p Printed) {
		line := fmt.Sprintf("%s at %d", p.Run, p.Time)
		if p.Entry {
			line += fmt.Sprintf(" for entry %d", p.Seq)
		}
		if p.Trial {
			line += " tried"
		}
		for _, l := range p.Lines {
			line += fmt.Sprintf(", %s %q", l.Stream, l.Text)
		}
		told = append(told, line)
	}}
	alone := &Machine{Runner: talking{}}
	entries := append(EncodeApp([]byte("code")), EncodeCall([]byte("one\n\ntwo"), nil), EncodeCall([]byte("fail\n"), nil), EncodeCall(nil, nil))
	for i, data := range entries {
		e := chain.Entry{Seq: uint64(i), Time: 100 + uint64(i), Data: data}
		_, errA := heard.Apply(e)
		_, errB := alone.Apply(e)
		if fails := i == 3; (errA != nil) != fails || (errB != nil) != fails {
			t.Fatalf("entry %d: %v, and with nobody who listens %v", i, errA, errB)
		}
	}
	if _, err := heard.Query([]byte("what\n"), nil, 200); err != nil {
		t.Fatal(err)
	}
	if _, err := heard.Try([]byte("newer"), []byte("asks\n"), 300); err != nil {
		t.Fatal(err)
	}
	want := []string{
		`migrate at 101 for entry 1, stdout "step"`,
		`start at 101 for entry 1, stderr "up"`,
		`request at 102 for entry 2, stdout "one", stdout "", stdout "two"`,
		`request at 103 for entry 3, stdout "fail"`,
		`question at 200, stdout "what"`,
		`migrate at 300 tried, stdout "step"`,
		`start at 300 tried, stderr "up"`,
		`question at 300 tried, stdout "asks"`,
	}
	if !slices.Equal(told, want) {
		t.Errorf("told:\n%s\nwant:\n%s", strings.Join(told, "\n"), strings.Join(want, "\n"))
	}
	if heard.Root() != alone.Root() {
		t.Error("the state is another one when somebody listens")
	}
}

// runs is a runner whose every request prints what the function does.
type runs func(print func(toErrors bool, text []byte))

func (r runs) Run(_ [32]byte, _ []byte, _ Request, store Store) ([]byte, error) {
	r(PrintsTo(store))
	return nil, nil
}

// However much a run prints, little of it is kept: the newest, and how many
// lines were dropped. A long line is cut, and what comes after the first MiB is
// not looked at.
func TestWhatIsKeptOfOneRun(t *testing.T) {
	const note = "of what one run prints, the first 1048576 bytes are looked at; what came after them is not here"
	for _, tc := range []struct {
		name    string
		prints  runs
		lines   int
		dropped uint64
		last    PrintedLine
	}{
		{"pieces of lines", func(print func(bool, []byte)) {
			for _, piece := range []string{"a", "b\nc", "d"} {
				print(false, []byte(piece))
				print(true, []byte("-"))
			}
		}, 3, 0, PrintedLine{Stream: "stderr", Text: "---"}},
		// A line of one byte counts as 65 bytes, and 1008 of them fit in 64 KiB.
		{"many lines", func(print func(bool, []byte)) { print(false, bytes.Repeat([]byte("x\n"), 3000)) },
			1008, 1992, PrintedLine{Stream: "stdout", Text: "x"}},
		{"a long line", func(print func(bool, []byte)) { print(false, bytes.Repeat([]byte("x"), 5000)) },
			1, 0, PrintedLine{Stream: "stdout", Text: strings.Repeat("x", 4096), Cut: 904}},
		{"without an end", func(print func(bool, []byte)) {
			for range 4 {
				print(false, make([]byte, 1<<20))
			}
		}, 2, 0, PrintedLine{Stream: "serv", Text: note}},
		{"all that is looked at, and no more", func(print func(bool, []byte)) { print(false, bytes.Repeat([]byte("x"), 1<<20)) },
			1, 0, PrintedLine{Stream: "stdout", Text: strings.Repeat("x", 4096), Cut: 1<<20 - 4096}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got []Printed
			m := &Machine{Runner: tc.prints, Output: func(p Printed) { got = append(got, p) }}
			for i, data := range append(EncodeApp([]byte("code")), EncodeCall(nil, nil)) {
				if _, err := m.Apply(chain.Entry{Seq: uint64(i), Data: data}); err != nil {
					t.Fatal(err)
				}
			}
			if len(got) != 1 {
				t.Fatalf("told %d times, want once", len(got))
			}
			p := got[0]
			if len(p.Lines) != tc.lines || p.Dropped != tc.dropped {
				t.Fatalf("%d lines and %d dropped, want %d and %d", len(p.Lines), p.Dropped, tc.lines, tc.dropped)
			}
			if last := p.Lines[len(p.Lines)-1]; last != tc.last {
				t.Errorf("the last line is %+v, want %+v", last, tc.last)
			}
		})
	}
}
