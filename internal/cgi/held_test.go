package cgi

import (
	"encoding/binary"
	"fmt"
	"runtime"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// What a connection to Postgres says it holds is near to what it holds,
// however the client writes its statements.
func TestAConnectionCountsWhatItHolds(t *testing.T) {
	s := services(state.Scratch(sqldb.Engine{}, 1))
	message := func(kind byte, body string) string {
		return string(binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4))) + body
	}
	var talk rv.Talk
	say := func(sent string) string {
		t.Helper()
		out, used, _, last := s.Answer(postgresPort, talk, []byte(sent))
		if used != len(sent) || last || strings.Contains(string(out), "ERROR") {
			t.Fatalf("%d of %d are read, the last: %v, answer %.200q", used, len(sent), last, out)
		}
		return string(out)
	}
	heap := func() uint64 {
		runtime.GC()
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return m.HeapAlloc
	}
	dial := func() {
		talk = s.Dial(postgresPort)
		say("\x00\x00\x00\x09\x00\x03\x00\x00\x00")
	}
	dial()
	say(message('Q', "CREATE TABLE w (a)\x00"))
	for i := range 10 {
		say(message('Q', fmt.Sprintf("ALTER TABLE w ADD COLUMN \"%s%d\"\x00", strings.Repeat("n", 47000), i)))
	}
	for _, way := range []struct {
		name string
		fill func()
	}{
		{"statements with space", func() {
			for i := range 200 {
				say(message('P', fmt.Sprintf("s%d\x00%sSELECT 1\x00\x00\x00", i, strings.Repeat(" ", 48000))))
			}
		}},
		{"savepoints with a comment", func() {
			say(message('Q', "BEGIN\x00"))
			for i := range 200 {
				say(message('Q', fmt.Sprintf("SAVEPOINT s%d /*%s*/\x00", i, strings.Repeat(" ", 46000))))
			}
		}},
		{"a Describe that waits", func() {
			say(message('P', "\x00INSERT INTO w(a) VALUES(1) RETURNING *,*,*,*\x00\x00\x00"))
			say(message('B', "\x00\x00\x00\x00\x00\x00\x00\x00"))
			if said := say(message('D', "P\x00")); said != "" {
				t.Errorf("it is answered at once: %.50q", said)
			}
		}},
	} {
		dial()
		before := heap()
		way.fill()
		held, says := int64(heap()-before), int64(talk.Size())
		if held > 2*says+1<<20 {
			t.Errorf("%s: holds %d KiB, says %d KiB", way.name, held>>10, says>>10)
		}
		runtime.KeepAlive(talk)
	}
	// The one that waited, when it is answered, is not held any longer.
	if say(message('S', "")); talk.Size() > 64<<10 {
		t.Errorf("after its answer it says %d KiB", talk.Size()>>10)
	}
}

// The rows of an answer over HTTP have their price.
func TestRowsOverHTTPHaveTheirPrice(t *testing.T) {
	s := services(state.Scratch(sqldb.Engine{}, 1))
	cost := func(sql string) uint64 {
		body := fmt.Sprintf(`{"sql":%q}`, sql)
		_, _, cost, _ := s.http([]byte(fmt.Sprintf("POST /_serv/sql/query HTTP/1.1\r\nContent-Length: %d\r\n\r\n%s", len(body), body)))
		return cost
	}
	little := cost("SELECT 1")
	if n := cost("SELECT printf('%.*c',4000000,'x')"); n < little+16_000_000 {
		t.Errorf("4 MB of text cost %d steps, one number %d", n, little)
	}
	if n := cost("SELECT printf('%.*c',4190000,'x') UNION ALL SELECT zeroblob(16000000)"); n < little+3_000_000 {
		t.Errorf("an answer that is too large costs %d steps, one number %d", n, little)
	}
}
