package cgi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// A program reaches the services of its app the way a client outside
// does: over HTTP, at a local address. Inside the machine nothing is
// behind that address but the node itself: what the program sends is
// answered at once from what is stored, the same on every node, and what it
// writes is kept only when its request counts and succeeds.
//
// InsideURL is that address, given to the program as SERV_URL. It is the
// address a node on a developer's machine listens on, so the same program
// runs outside serv against a local node.
const (
	InsidePort = 7378
	InsideURL  = "http://127.0.0.1:7378"

	// What one statement costs a request, in steps: the work of opening
	// the database is in its size.
	sqlSteps     = 200_000
	sqlImageStep = 16 // bytes of the database for a step

	maxInsideHead = 8 << 10
	maxInsideBody = state.MaxValue - 64 // as the node takes from a client outside
	// An answer and its head fit what a connection holds, with room for a
	// second answer the program has not read yet.
	maxInsideAnswer = rv.MaxIO/2 - 512
)

// inside is the rv.Service of a program: the SQL service of its app.
type inside struct {
	store    state.SQLStore
	starting bool // a program that starts has no request: it reads only
}

// services returns what a program can connect to with store.
func services(store state.Store, starting bool) *inside {
	if s, ok := store.(state.SQLStore); ok {
		return &inside{store: s, starting: starting}
	}
	return nil
}

func (s *inside) Listens(port uint64) bool { return s != nil && port == InsidePort }

// Answer reads one HTTP request with a body of a known length and answers
// it. A request it cannot read is answered with an error, takes all that
// was sent with it and ends the connection. Every text it answers with is
// its own or that of the SQL service: never one that differs between
// versions of Go.
func (s *inside) Answer(_ uint64, sent []byte) (answer []byte, used int, cost uint64, last bool) {
	refuse := func(status int, text string) ([]byte, int, uint64, bool) {
		return reply(status, text, true), len(sent), 0, true
	}
	end := bytes.Index(sent, []byte("\r\n\r\n"))
	if end > maxInsideHead || end < 0 && len(sent) > maxInsideHead {
		return refuse(431, "the head of the request is larger than "+strconv.Itoa(maxInsideHead)+" bytes")
	}
	if end < 0 {
		return nil, 0, 0, false
	}
	lines := strings.Split(string(sent[:end]), "\r\n")
	length, known, closes, stays := 0, false, false, false
	old := strings.HasSuffix(lines[0], " HTTP/1.0")
	if !old && !strings.HasSuffix(lines[0], " HTTP/1.1") {
		return refuse(400, "a request is HTTP/1.1 or HTTP/1.0")
	}
	for _, line := range lines[1:] {
		name, value, colon := strings.Cut(line, ":")
		if !colon || name == "" || strings.ContainsAny(name, " \t") {
			return refuse(400, "a header is a name, a colon and a value")
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(name) {
		case "content-length":
			n, err := strconv.ParseUint(value, 10, 31) // the same on a node of any word size
			if err != nil || known || strings.Trim(value, "0123456789") != "" {
				return refuse(400, "a request has one Content-Length, a whole number")
			}
			length, known = int(n), true
		case "transfer-encoding":
			return refuse(411, "send the body with a Content-Length")
		case "connection":
			for token := range strings.SplitSeq(value, ",") {
				switch strings.ToLower(strings.TrimSpace(token)) {
				case "close":
					closes = true
				case "keep-alive":
					stays = true
				}
			}
		}
	}
	last = closes || old && !stays // HTTP/1.0 ends a connection unless it is asked to stay
	if length > maxInsideBody {
		return refuse(413, "the body is larger than "+strconv.Itoa(maxInsideBody)+" bytes")
	}
	used = end + 4 + length
	if used > len(sent) {
		return nil, 0, 0, false
	}
	var req struct {
		SQL  string          `json:"sql"`
		Args json.RawMessage `json:"args"`
	}
	write := false
	switch lines[0][:len(lines[0])-len(" HTTP/1.1")] {
	case "POST /_serv/sql":
		write = true
	case "POST /_serv/sql/query":
	default:
		return reply(404, "inside an app there is POST /_serv/sql and POST /_serv/sql/query", last), used, 0, last
	}
	if write && s.starting {
		return reply(403, "a program that starts cannot write: it has no request to write for", last), used, 0, last
	}
	if json.Unmarshal(sent[end+4:used], &req) != nil || req.SQL == "" {
		return reply(400, `send JSON like {"sql":"SELECT ...","args":[]}`, last), used, 0, last
	}
	var out []byte
	var err error
	if write {
		out, err = s.store.SQLExec(req.SQL, req.Args)
	} else {
		out, err = s.store.SQLQuery(req.SQL, req.Args)
	}
	cost = sqlSteps + uint64(s.store.SQLSize())/sqlImageStep
	switch {
	case err != nil:
		return reply(400, err.Error(), last), used, cost, last
	case len(out) > maxInsideAnswer:
		return reply(413, "the answer is larger than "+strconv.Itoa(maxInsideAnswer)+" bytes: ask for fewer rows", last), used, cost, last
	}
	return respond(200, "application/json", out, last), used, cost, last
}

func reply(status int, text string, closes bool) []byte {
	return respond(status, "text/plain; charset=utf-8", []byte(text+"\n"), closes)
}

func respond(status int, kind string, body []byte, closes bool) []byte {
	var out bytes.Buffer
	fmt.Fprintf(&out, "HTTP/1.1 %d %s\r\nContent-Type: %s\r\nContent-Length: %d\r\n", status, statusText(status), kind, len(body))
	if closes {
		out.WriteString("Connection: close\r\n")
	}
	out.WriteString("\r\n")
	out.Write(body)
	return out.Bytes()
}

func statusText(status int) string {
	switch status {
	case 200:
		return "OK"
	case 400:
		return "Bad Request"
	case 403:
		return "Forbidden"
	case 404:
		return "Not Found"
	case 411:
		return "Length Required"
	case 413:
		return "Content Too Large"
	default:
		return "Request Header Fields Too Large"
	}
}
