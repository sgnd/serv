package cgi

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// A server that keeps its data in SQL: it reaches the app's SQL service at
// a local address, what it writes is in the state every node has, and a
// client outside reads the same rows.
func TestAServerUsesTheSQLServiceOfItsApp(t *testing.T) {
	code := program(t, "notes-server")
	ctx := context.Background()
	ledger, app := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, chain.AppID{9}
	first := node.New(ledger, app, chain.Address{1}, &Runner{})
	first.SetCheck(Check)
	if _, err := first.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	for _, note := range []string{"first", "second; it's quoted"} {
		out, err := first.Write(ctx, state.EncodeCall([]byte("POST /notes\n"+note), nil))
		if err != nil || !strings.HasPrefix(string(out.Value), "201") {
			t.Fatalf("writing %q: %q, %v", note, out.Value, err)
		}
	}
	ask := func(n *node.Node, payload string) string {
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte(payload), nil, 1_700_000_000) })
		if err != nil {
			t.Fatal(err)
		}
		_, body, full := strings.Cut(string(out), "\n\n")
		if !full { // the short form: a line, then the body
			_, body, _ = strings.Cut(string(out), "\n")
		}
		return strings.TrimSpace(body)
	}
	const want = `[[1,"first"],[2,"second; it's quoted"]]`
	if got := ask(first, "GET /notes"); got != want {
		t.Errorf("the notes: %s, want %s", got, want)
	}
	// A request that is only asked writes nothing, whatever the program does.
	if got := ask(first, "POST /notes\nnot kept"); got != "3" {
		t.Errorf("a write that is only asked answers %q", got)
	}
	if got := ask(first, "GET /notes"); got != want {
		t.Errorf("after a write that was only asked: %s", got)
	}
	// The SQL service outside sees what the program wrote.
	var rows []byte
	var err error
	first.View(func(m *state.Machine) { rows, err = m.SQLQuery("SELECT count(*), max(at) FROM notes", nil, 0) })
	if err != nil || !strings.Contains(string(rows), "[[2,1700000000]]") {
		t.Errorf("from outside: %s, %v", rows, err)
	}
	// A node that replays the log has the same database and the same server.
	late := node.New(ledger, app, chain.Address{2}, &Runner{})
	late.SetCheck(Check)
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if first.Status().Root != late.Status().Root {
		t.Error("the node that replayed the log has another state root")
	}
	if got := ask(late, "GET /notes"); got != want {
		t.Errorf("the late node: %s", got)
	}
}

type sqlStub struct {
	memory
	asked []string
	size  int
	rows  string // what a query answers with, when set
}

func (s *sqlStub) SQLQuery(sql string, _ []byte) ([]byte, error) {
	s.asked = append(s.asked, "query "+sql)
	if s.rows != "" {
		return []byte(s.rows), nil
	}
	return []byte(`{"rows":[]}`), nil
}

func (s *sqlStub) SQLExec(sql string, _ []byte) ([]byte, error) {
	s.asked = append(s.asked, "exec "+sql)
	if sql == "bad" {
		return nil, errors.New("near bad: syntax error")
	}
	return []byte(`{"changes":1}`), nil
}

func (s *sqlStub) SQLSize() int { return s.size }

func (s *sqlStub) SQLWork() uint64 { return 0 }

func TestTheServiceInsideReadsRequests(t *testing.T) {
	post := func(path, body string) string {
		return "POST " + path + " HTTP/1.1\r\nHost: 127.0.0.1:7378\r\nContent-Length: " + itoa(len(body)) + "\r\n\r\n" + body
	}
	stub := &sqlStub{size: 1600}
	s := &inside{store: stub}
	if !s.Listens(InsidePort) || s.Listens(5432) || (*inside)(nil).Listens(InsidePort) {
		t.Error("it listens on its one port, and only with a SQL service")
	}
	whole := post("/_serv/sql", `{"sql":"INSERT"}`)
	// A request that is not all there yet waits.
	for _, part := range []string{"POST /_serv", whole[:len(whole)-1]} {
		if answer, used, _, _ := s.Answer(InsidePort, nil, []byte(part)); used != 0 || answer != nil {
			t.Errorf("a part of a request was answered: %q", answer)
		}
	}
	// Two requests sent together are answered one at a time.
	both := whole + post("/_serv/sql/query", `{"sql":"SELECT 1"}`)
	answer, used, cost, last := s.Answer(InsidePort, nil, []byte(both))
	if last || used != len(whole) || !strings.HasSuffix(string(answer), "\r\n\r\n{\"changes\":1}") || cost != 200_000+100+4*13 {
		t.Errorf("the first of two: used %d of %d, cost %d, %q", used, len(whole), cost, answer)
	}
	answer, used, _, _ = s.Answer(InsidePort, nil, []byte(both[used:]))
	if used != len(both)-len(whole) || !strings.HasPrefix(string(answer), "HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: 11\r\n\r\n") {
		t.Errorf("the second of two: %q", answer)
	}
	if got := strings.Join(stub.asked, ", "); got != "exec INSERT, query SELECT 1" {
		t.Errorf("the SQL service was asked: %s", got)
	}
	for name, c := range map[string]struct{ request, want string }{
		"an error of the SQL":      {post("/_serv/sql", `{"sql":"bad"}`), "HTTP/1.1 400 Bad Request\r\n"},
		"no statement":             {post("/_serv/sql", `{}`), "HTTP/1.1 400 "},
		"not JSON":                 {post("/_serv/sql/query", `SELECT 1`), "HTTP/1.1 400 "},
		"another path":             {post("/_serv/kv/a", `x`), "HTTP/1.1 404 "},
		"another method":           {"GET /_serv/sql HTTP/1.1\r\n\r\n", "HTTP/1.1 404 "},
		"a body in chunks":         {"POST /_serv/sql HTTP/1.1\r\nTransfer-Encoding: chunked\r\n\r\n", "HTTP/1.1 411 "},
		"two lengths":              {"POST /_serv/sql HTTP/1.1\r\nContent-Length: 2\r\nContent-Length: 3\r\n\r\n{}", "HTTP/1.1 400 "},
		"a length below zero":      {"POST /_serv/sql HTTP/1.1\r\nContent-Length: -1\r\n\r\n", "HTTP/1.1 400 "},
		"a body that is large":     {"POST /_serv/sql HTTP/1.1\r\nContent-Length: 99999999\r\n\r\n", "HTTP/1.1 413 "},
		"a space before the colon": {"POST /_serv/sql HTTP/1.1\r\nContent-Length : 2\r\n\r\n{}", "HTTP/1.1 400 "},
		"another version of HTTP":  {"POST /_serv/sql HTTP/1.9\r\n\r\n", "HTTP/1.1 400 "},
		"a length above an int32":  {"POST /_serv/sql HTTP/1.1\r\nContent-Length: 3000000000\r\n\r\n", "HTTP/1.1 400 "},
		"a line without a colon":   {"POST /_serv/sql HTTP/1.1\r\nnonsense\r\n\r\n", "HTTP/1.1 400 "},
		"a length with a sign":     {"POST /_serv/sql HTTP/1.1\r\nContent-Length: +2\r\n\r\n{}", "HTTP/1.1 400 "},
		"a head that is large":     {"POST /_serv/sql HTTP/1.1\r\nX: " + strings.Repeat("x", maxInsideHead) + "\r\nContent-Length: 9\r\n\r\n", "HTTP/1.1 431 "},
		"a head without an end":    {"POST /_serv/sql HTTP/1.1\r\nX: " + strings.Repeat("x", maxInsideHead), "HTTP/1.1 431 "},
	} {
		answer, used, _, _ := s.Answer(InsidePort, nil, []byte(c.request))
		if used != len(c.request) || !strings.HasPrefix(string(answer), c.want) {
			t.Errorf("%s: used %d of %d, %q", name, used, len(c.request), answer)
		}
	}
	// The service ends the connection when the client asks, and for HTTP/1.0.
	for request, want := range map[string]bool{
		post("/_serv/sql/query", `{"sql":"SELECT 1"}`):                                                                                      false,
		strings.Replace(post("/_serv/sql/query", `{"sql":"SELECT 1"}`), "Host:", "Connection: close\r\nHost:", 1):                           true,
		strings.Replace(post("/_serv/sql/query", `{"sql":"SELECT 1"}`), "Host:", "Connection: TE, Close\r\nHost:", 1):                       true,
		strings.Replace(post("/_serv/sql/query", `{"sql":"SELECT 1"}`), "Host:", "Connection: close\r\nConnection: keep-alive\r\nHost:", 1): true,
		strings.Replace(post("/_serv/sql/query", `{"sql":"SELECT 1"}`), "HTTP/1.1", "HTTP/1.0", 1):                                          true,
		strings.Replace(post("/_serv/sql/query", `{"sql":"SELECT 1"}`), "HTTP/1.1\r\n", "HTTP/1.0\r\nConnection: keep-alive\r\n", 1):        false,
	} {
		answer, _, _, last := s.Answer(InsidePort, nil, []byte(request))
		if last != want || strings.Contains(string(answer), "Connection: close") != want || !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") {
			t.Errorf("ends the connection: %v, want %v: %q", last, want, answer)
		}
	}
	// An answer that does not fit a connection is told as such.
	large := &inside{store: &sqlStub{rows: strings.Repeat("x", maxInsideAnswer+1)}}
	if answer, _, _, _ := large.Answer(InsidePort, nil, []byte(post("/_serv/sql/query", `{"sql":"SELECT 1"}`))); !strings.HasPrefix(string(answer), "HTTP/1.1 413 ") {
		t.Errorf("a large answer: %.80q", answer)
	}
}

// priceEngine answers every statement the same way, so that what a program
// pays for one follows from the numbers here: a database of 3200 bytes after
// a statement that writes, and a work and an answer for each kind.
type priceEngine struct{}

func (priceEngine) Exec(image []byte, now uint64, sql string, args []byte) (newImage, answer []byte, work uint64, err error) {
	return make([]byte, 3200), []byte(strings.Repeat("e", 24)), 3, nil
}

func (priceEngine) Query(image []byte, now uint64, sql string, args []byte) (answer []byte, work uint64, err error) {
	return []byte(strings.Repeat("q", 40)), 2, nil
}

func (priceEngine) Columns(image []byte, now uint64, sql string) (columns []string, reads bool, work uint64, err error) {
	return []string{"c"}, true, 5, nil
}

// A program pays the same for a statement of SQL on every way it can reach
// the database. The numbers are written out: 200,000 for a statement, one for
// 16 bytes of the database, 1500 for a thousand turns of its loops, 4 for a
// byte of the answer, and 300 for a look at the database.
func TestAProgramPaysForItsSQL(t *testing.T) {
	fresh := func() state.SQLStore {
		store := state.Scratch(priceEngine{}, 1)
		store.(wire.Database).SetSQLImage(make([]byte, 1615)) // 100 steps, the rest cut off
		return store
	}
	image := make([]byte, 1615)
	for _, c := range []struct {
		name string
		run  func(c *counted)
		want uint64
	}{
		{"a query", func(c *counted) { c.SQLQueryOn(image, "q", nil) }, 200_000 + 100 + 2*1500 + 4*40},
		{"a statement that writes", func(c *counted) { c.SQLExecOn(image, "e", nil) }, 200_000 + 100 + 3*1500 + 4*24},
		{"the columns of a statement", func(c *counted) { c.SQLColumnsOn(image, "s") }, 200_000 + 100 + 5*1500},
		{"a query that looks at the database first", func(c *counted) { c.SQLQuery("q", nil) }, 300 + 25 + 200_000 + 100 + 2*1500 + 4*40},
		// The entry is 4 bytes: 4*300 for its look at a value and one more for them.
		{"an entry of the log for SQL", func(c *counted) { c.Write(context.Background(), state.EncodeSQL("e", nil)) }, 4*300 + 1 + 300 + 25 + 200_000 + 100 + 3*1500 + 4*24},
		// The entry is 14 bytes, and the machine refuses it: only the look at a value is paid.
		{"an entry that is not SQL", func(c *counted) { c.Write(context.Background(), state.EncodeKVSet("k", make([]byte, 10))) }, 4*300 + 14/4},
	} {
		t.Run(c.name, func(t *testing.T) {
			db := &counted{Database: fresh().(wire.Database)}
			c.run(db)
			if db.cost != c.want {
				t.Errorf("cost %d, want %d", db.cost, c.want)
			}
		})
	}
	// Over HTTP the database is as large as the statement left it: a query
	// leaves 1615 bytes, a statement that writes 3200.
	post := func(path string) uint64 {
		body := `{"sql":"s"}`
		sent := "POST " + path + " HTTP/1.1\r\nContent-Length: " + itoa(len(body)) + "\r\n\r\n" + body
		answer, used, cost, _ := (&inside{store: fresh()}).Answer(InsidePort, nil, []byte(sent))
		if used != len(sent) || !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") {
			t.Fatalf("%s: used %d of %d, %.40q", path, used, len(sent), answer)
		}
		return cost
	}
	if got, want := post("/_serv/sql/query"), uint64(200_000+100+2*1500+4*40); got != want {
		t.Errorf("a query over HTTP: cost %d, want %d", got, want)
	}
	if got, want := post("/_serv/sql"), uint64(200_000+200+3*1500+4*24); got != want {
		t.Errorf("a statement that writes over HTTP: cost %d, want %d", got, want)
	}
}

// A program keeps blobs larger than an entry and reads them back, each up to
// what one answer holds. The prices are written out: a write is 1200 and one
// for 4 bytes, with the 32 of the hash, and the hash one more for 4 bytes; a
// read is 300 and one for 4 bytes.
func TestTheServiceInsideKeepsBlobs(t *testing.T) {
	s := services(state.Scratch(priceEngine{}, 1))
	call := func(line, body string) (status, content string, cost uint64) {
		t.Helper()
		sent := line + " HTTP/1.1\r\nContent-Length: " + itoa(len(body)) + "\r\n\r\n" + body
		answer, used, cost, _ := s.Answer(InsidePort, nil, []byte(sent))
		if used != len(sent) {
			t.Fatalf("%s: used %d of %d", line, used, len(sent))
		}
		head, content, _ := strings.Cut(string(answer), "\r\n\r\n")
		return strings.Fields(head)[1], content, cost
	}
	large := strings.Repeat("b", 200_000)
	const address = "/_serv/blob/31731ec46c3318e622490d1102d6a5f2d0b33995b35ede8cdbbb76252ee6d87b"
	if status, _, _ := call("GET "+address, ""); status != "404" {
		t.Errorf("a blob nobody kept: %s", status)
	}
	if status, said, cost := call("POST /_serv/blob", large); status != "200" || "/_serv/blob/"+said != address || cost != 1200+200_032/4+200_000/4 {
		t.Errorf("keeping it: %s %.80q for %d steps", status, said, cost)
	}
	if status, said, cost := call("GET "+address, ""); status != "200" || said != large || cost != 300+200_000/4 {
		t.Errorf("reading it: %s, %d bytes for %d steps", status, len(said), cost)
	}
	if status, _, _ := call("GET /_serv/blob/zz", ""); status != "400" {
		t.Errorf("an address that is none: %s", status)
	}
	most := strings.Repeat("m", maxInsideBlob)
	_, said, _ := call("POST /_serv/blob", most)
	if status, back, _ := call("GET /_serv/blob/"+said, ""); status != "200" || back != most {
		t.Errorf("the largest: %s, %d bytes", status, len(back))
	}
	if status, _, _ := call("POST /_serv/blob", most+"m"); status != "413" {
		t.Errorf("one byte more: %s", status)
	}
	// One that came from outside can be larger than an answer.
	sum, err := s.store.(state.Services).BlobPut([]byte(most + "m"))
	if err != nil {
		t.Fatal(err)
	}
	answer, _, _, _ := s.Answer(InsidePort, nil, fmt.Appendf(nil, "GET /_serv/blob/%x HTTP/1.1\r\n\r\n", sum))
	if !strings.HasPrefix(string(answer), "HTTP/1.1 413 ") {
		t.Errorf("reading a larger one: %.40q", answer)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func FuzzTheServiceInside(f *testing.F) {
	f.Add([]byte("POST /_serv/sql HTTP/1.1\r\nContent-Length: 16\r\n\r\n{\"sql\":\"INSERT\"}"))
	f.Add([]byte("POST /_serv/sql/query HTTP/1.0\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, sent []byte) {
		s := &inside{store: &sqlStub{}}
		answer, used, _, _ := s.Answer(InsidePort, nil, sent)
		if used < 0 || used > len(sent) || (used == 0) != (answer == nil) {
			t.Fatalf("used %d of %d, answer %q", used, len(sent), answer)
		}
	})
}
