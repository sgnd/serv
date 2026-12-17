package cgi

import (
	"fmt"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/rv"
)

// BenchmarkPrice tells what a step of the work behind a program's files and
// services takes, in ns/step, as the one of internal/rv does for system
// calls. Compare it with "instructions" there.
func BenchmarkPrice(b *testing.B) {
	files := map[string][]byte{}
	for i := range 8000 {
		files[fmt.Sprintf("many/%05d%s/x", i, strings.Repeat("n", 90))] = nil
	}
	code, err := Pack(elf, files)
	if err != nil {
		b.Fatal(err)
	}
	p, err := unpack(code)
	if err != nil {
		b.Fatal(err)
	}
	p.links["l"] = "l"
	p.links["up"] = "up/a"
	f := &tree{store: shelf{}, pack: p}
	in := services(sqlShelf{}, false)
	if in == nil {
		b.Fatal("no service")
	}
	head := "GET /none HTTP/1.1\r\n" + strings.Repeat("a: b\r\n", 2000)
	answer := func(sent string) func() uint64 {
		return func() uint64 {
			_, _, cost, _ := in.Answer(7378, []byte(sent))
			return cost + 1000 + min(uint64(len(sent)), 16<<10) + uint64(len(sent))/16 // what rv adds
		}
	}
	made := &tree{store: shelf{}, pack: p, listed: true}
	for i := range 200_000 {
		made.names = append(made.names, fmt.Sprintf("z%06d", i))
	}
	for name, work := range map[string]func() uint64{
		"make and remove a file": func() uint64 {
			if made.Write("a", nil) != nil || !made.Remove("a") {
				b.Fatal("not made or not removed")
			}
			return made.Work()
		},
		"a link to itself":      func() uint64 { f.Follow("l/" + strings.Repeat("a/", 90)); return f.Work() },
		"a link that grows":     func() uint64 { f.Follow("up"); return f.Work() },
		"list a large folder":   func() uint64 { _, _, n := f.List("many"); return n },
		"a head not at its end": answer(head),
		"a request for nothing": answer("GET /none HTTP/1.1\r\n\r\n"),
		"read a package": func() uint64 {
			if _, err := unpack(code); err != nil {
				b.Fatal(err)
			}
			return rv.MaxIO // not charged: a deploy does it once
		},
	} {
		b.Run(strings.ReplaceAll(name, " ", "_"), func(b *testing.B) {
			var steps uint64
			for b.Loop() {
				steps += work()
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(steps), "ns/step")
		})
	}
}

// sqlShelf is a store with a database that answers nothing.
type sqlShelf struct{ shelf }

func (sqlShelf) SQLQuery(string, []byte) ([]byte, error) { return nil, nil }
func (sqlShelf) SQLExec(string, []byte) ([]byte, error)  { return nil, nil }
func (sqlShelf) SQLSize() int                            { return 0 }
