package cgi

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// A server that keeps its data in SQL: it reaches the app's SQL service at
// a local address, what it writes is in the state every node has, and a
// client outside reads the same rows.
func TestAServerUsesTheSQLServiceOfItsApp(t *testing.T) {
	code := program(t, "notes-server")
	ctx := context.Background()
	ledger, app := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, chain.AppID{9}
	first := node.New(ledger, app, chain.Address{1}, &Runner{})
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
		if answer, used, _, _ := s.Answer(InsidePort, []byte(part)); used != 0 || answer != nil {
			t.Errorf("a part of a request was answered: %q", answer)
		}
	}
	// Two requests sent together are answered one at a time.
	both := whole + post("/_serv/sql/query", `{"sql":"SELECT 1"}`)
	answer, used, cost, last := s.Answer(InsidePort, []byte(both))
	if last || used != len(whole) || !strings.HasSuffix(string(answer), "\r\n\r\n{\"changes\":1}") || cost != sqlSteps+100 {
		t.Errorf("the first of two: used %d of %d, cost %d, %q", used, len(whole), cost, answer)
	}
	answer, used, _, _ = s.Answer(InsidePort, []byte(both[used:]))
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
		answer, used, _, _ := s.Answer(InsidePort, []byte(c.request))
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
		answer, _, _, last := s.Answer(InsidePort, []byte(request))
		if last != want || strings.Contains(string(answer), "Connection: close") != want || !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") {
			t.Errorf("ends the connection: %v, want %v: %q", last, want, answer)
		}
	}
	// An answer that does not fit a connection is told as such.
	large := &inside{store: &sqlStub{rows: strings.Repeat("x", maxInsideAnswer+1)}}
	if answer, _, _, _ := large.Answer(InsidePort, []byte(post("/_serv/sql/query", `{"sql":"SELECT 1"}`))); !strings.HasPrefix(string(answer), "HTTP/1.1 413 ") {
		t.Errorf("a large answer: %.80q", answer)
	}
	// A program that starts has no request to write for.
	starting := &inside{store: &sqlStub{}, starting: true}
	if answer, _, _, _ := starting.Answer(InsidePort, []byte(whole)); !strings.HasPrefix(string(answer), "HTTP/1.1 403 ") {
		t.Errorf("a write while starting: %q", answer)
	}
	if answer, _, _, _ := starting.Answer(InsidePort, []byte(post("/_serv/sql/query", `{"sql":"SELECT 1"}`))); !strings.HasPrefix(string(answer), "HTTP/1.1 200 ") {
		t.Errorf("a read while starting: %q", answer)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func FuzzTheServiceInside(f *testing.F) {
	f.Add([]byte("POST /_serv/sql HTTP/1.1\r\nContent-Length: 16\r\n\r\n{\"sql\":\"INSERT\"}"))
	f.Add([]byte("POST /_serv/sql/query HTTP/1.0\r\nConnection: close\r\nContent-Length: 0\r\n\r\n"))
	f.Fuzz(func(t *testing.T, sent []byte) {
		s := &inside{store: &sqlStub{}}
		answer, used, _, _ := s.Answer(InsidePort, sent)
		if used < 0 || used > len(sent) || (used == 0) != (answer == nil) {
			t.Fatalf("used %d of %d, answer %q", used, len(sent), answer)
		}
	})
}
