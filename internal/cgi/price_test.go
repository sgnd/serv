package cgi

import (
	"encoding/binary"
	"fmt"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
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
	in := services(sqlShelf{})
	if in == nil {
		b.Fatal("no service")
	}
	head := "GET /none HTTP/1.1\r\n" + strings.Repeat("a: b\r\n", 2000)
	answer := func(sent string) func() uint64 {
		return func() uint64 {
			_, _, cost, _ := in.Answer(7378, nil, []byte(sent))
			return cost + 1000 + min(uint64(len(sent)), 16<<10) + uint64(len(sent))/16 // what rv adds
		}
	}
	whole := services(state.Scratch(sqldb.Engine{}, 1))
	talk := whole.Dial(postgresPort)
	say := func(port uint64, sent string) func() uint64 {
		return func() uint64 {
			_, used, cost, _ := whole.Answer(port, talk, []byte(sent))
			if used == 0 {
				b.Fatal("not answered")
			}
			return cost + 1000 + min(uint64(len(sent)), 16<<10) + uint64(len(sent))/16
		}
	}
	redis := func(sent string) func() uint64 { return say(redisPort, sent) }
	sql := func(text string) func() uint64 {
		return say(postgresPort, string(binary.BigEndian.AppendUint32([]byte("Q"), uint32(len(text)+5)))+text+"\x00")
	}
	say(postgresPort, "\x00\x00\x00\x09\x00\x03\x00\x00\x00")()
	sql("CREATE TABLE many (n INTEGER)")()
	sql("INSERT INTO many WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 20000) SELECT x FROM c")()
	redis("*3\r\n$3\r\nSET\r\n$1\r\na\r\n$1\r\na\r\n")()
	redis("*3\r\n$3\r\nSET\r\n$1\r\nb\r\n$40000\r\n" + strings.Repeat("b", 40000) + "\r\n")()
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
		"a value of the cache":  redis("*2\r\n$3\r\nGET\r\n$1\r\na\r\n"),
		"many large values":     redis("*41\r\n$4\r\nMGET\r\n" + strings.Repeat("$1\r\nb\r\n", 40)),
		"set a large value":     redis("*3\r\n$3\r\nSET\r\n$1\r\nb\r\n$40000\r\n" + strings.Repeat("b", 40000) + "\r\n"),
		"a small query":         sql("SELECT 1"),
		"read many rows":        sql("SELECT n, n, n FROM many"),
		"work of the database":  sql("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<400000) SELECT max(x) FROM c"),
		"search a long text":    sql("WITH RECURSIVE s(v) AS MATERIALIZED (SELECT printf('%.*c',1000000,'x')), c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4000) SELECT sum(instr(v,'xxxxxxxxxxxy')) FROM c,s"),
		"words without SQL":     sql(strings.Repeat("SET a;", 8000)),
		"savepoints":            sql("BEGIN;" + strings.Repeat("SAVEPOINT b;", 200) + strings.Repeat("SAVEPOINT a;RELEASE a;", 2000) + "ROLLBACK"),
		"a transaction":         sql("BEGIN; INSERT INTO many VALUES (1); ROLLBACK"),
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
func (sqlShelf) SQLWork() uint64                         { return 0 }
