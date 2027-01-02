package cgi

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"strconv"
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
	asks := whole.Dial(redisPort)
	say := func(port uint64, sent string) func() uint64 {
		return func() uint64 {
			with := talk
			if port == redisPort {
				with = asks
			}
			_, used, cost, _ := whole.Answer(port, with, []byte(sent))
			if used == 0 {
				b.Fatal("not answered")
			}
			return cost + 1000 + min(uint64(len(sent)), 16<<10) + uint64(len(sent))/16
		}
	}
	redis := func(sent string) func() uint64 { return say(redisPort, sent) }
	inside := func(sent string) func() uint64 { return say(InsidePort, sent) }
	post := func(path, body string) string {
		return fmt.Sprintf("POST %s HTTP/1.1\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)
	}
	large := strings.Repeat("b", maxInsideBlob)
	address := fmt.Sprintf("%x", sha256.Sum256([]byte(large)))
	inside(post("/_serv/blob", large))()
	sql := func(text string) func() uint64 {
		return say(postgresPort, string(binary.BigEndian.AppendUint32([]byte("Q"), uint32(len(text)+5)))+text+"\x00")
	}
	say(postgresPort, "\x00\x00\x00\x09\x00\x03\x00\x00\x00")()
	sql("CREATE TABLE many (n INTEGER)")()
	sql("INSERT INTO many WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 20000) SELECT x FROM c")()
	redis("*3\r\n$3\r\nSET\r\n$1\r\na\r\n$1\r\na\r\n")()
	redis("*3\r\n$3\r\nSET\r\n$1\r\nb\r\n$40000\r\n" + strings.Repeat("b", 40000) + "\r\n")()
	words := func(all ...string) string {
		b := fmt.Sprintf("*%d\r\n", len(all))
		for _, w := range all {
			b += fmt.Sprintf("$%d\r\n%s\r\n", len(w), w)
		}
		return b
	}
	for i := range 40 { // two sets, a sorted set and a list of 40,000
		set, scores, list := []string{"SADD", "set"}, []string{"ZADD", "scores"}, []string{"RPUSH", "list"}
		for j := range 500 {
			name := fmt.Sprintf("m%07d", (i*500+j)*7919%1_000_003)
			set, list = append(set, name), append(list, name)
			scores = append(scores, strconv.Itoa(j*31%97), name)
		}
		for _, all := range [][]string{set, scores, list} {
			redis(words(all...))()
		}
		redis(words(append([]string{"SADD", "other"}, set[2:]...)...))()
	}
	long := strings.Repeat("a", 20_000)
	redis(words("SADD", "long", long))()
	many := []string{"SADD", "small"}
	for i := range 1000 {
		many = append(many, strconv.Itoa(i))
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
		"keep a blob": func() uint64 { // for a request of its own: one may write 64 MiB
			sent := post("/_serv/blob", large)
			_, _, cost, _ := services(state.Scratch(sqldb.Engine{}, 1)).Answer(InsidePort, nil, []byte(sent))
			return cost + 1000 + 16<<10 + uint64(len(sent))/16
		},
		"a link to itself":      func() uint64 { f.Follow("l/" + strings.Repeat("a/", 90)); return f.Work() },
		"a link that grows":     func() uint64 { f.Follow("up"); return f.Work() },
		"list a large folder":   func() uint64 { _, _, n := f.List("many"); return n },
		"a head not at its end": answer(head),
		"a value of the cache":  redis("*2\r\n$3\r\nGET\r\n$1\r\na\r\n"),
		"many large values":     redis("*41\r\n$4\r\nMGET\r\n" + strings.Repeat("$1\r\nb\r\n", 40)),
		"set a large value":     redis("*3\r\n$3\r\nSET\r\n$1\r\nb\r\n$40000\r\n" + strings.Repeat("b", 40000) + "\r\n"),
		"count":                 redis(words("INCR", "n")),
		"add to a large set":    redis(words("SADD", "set", "new")),
		"remove and add": func() uint64 {
			return redis(words("SREM", "set", "m0000000"))() + redis(words("SADD", "set", "m0000000"))()
		},
		"two large sets":        redis(words("SINTERSTORE", "into", "set", "other")),
		"a rank":                redis(words("ZRANK", "scores", "m0000000")),
		"a part by score":       redis(words("ZRANGEBYSCORE", "scores", "5", "6")),
		"cut scores":            redis(words("ZCOUNT", "scores", "5", "6")),
		"a list in part":        redis(words("LRANGE", "list", "0", "9999")),
		"search a list":         redis(words("LREM", "list", "0", "none")),
		"a pattern":             redis(words("SSCAN", "long", "0", "MATCH", strings.Repeat("a*", 500)+"b")),
		"a pattern of sets":     redis(words("ZSCAN", "scores", "0", "MATCH", "["+strings.Repeat("b", 40000)+"]*")),
		"a pattern of ranges":   redis(words("SSCAN", "long", "0", "MATCH", "*["+strings.Repeat("\x00-\xff", 13000)+"]x")),
		"a pattern of stars":    redis(words("ZSCAN", "scores", "0", "MATCH", "?"+strings.Repeat("*", 40000)+"b")),
		"trim nothing":          redis(words("LTRIM", "list", "0", "-1")),
		"all names":             redis(words("KEYS", "*")),
		"pick many":             redis(words("SRANDMEMBER", "set", "2000")),
		"many words":            func() uint64 { return redis(words(many...))() + redis(words("DEL", "small"))() },
		"a small query":         sql("SELECT 1"),
		"read many rows":        sql("SELECT n, n, n FROM many"),
		"work of the database":  sql("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<400000) SELECT max(x) FROM c"),
		"search a long text":    sql("WITH RECURSIVE s(v) AS MATERIALIZED (SELECT printf('%.*c',1000000,'x')), c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4000) SELECT sum(instr(v,'xxxxxxxxxxxy')) FROM c,s"),
		"words without SQL":     sql(strings.Repeat("SET a;", 8000)),
		"savepoints":            sql("BEGIN;" + strings.Repeat("SAVEPOINT b;", 200) + strings.Repeat("SAVEPOINT a;RELEASE a;", 2000) + "ROLLBACK"),
		"a transaction":         sql("BEGIN; INSERT INTO many VALUES (1); ROLLBACK"),
		"read a blob":           inside("GET /_serv/blob/" + address + " HTTP/1.1\r\n\r\n"),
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
