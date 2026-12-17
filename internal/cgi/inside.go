package cgi

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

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
// it. A request it cannot read is answered with an error and takes all
// that was sent with it.
func (s *inside) Answer(_ uint64, sent []byte) (answer []byte, used int, cost uint64) {
	end := bytes.Index(sent, []byte("\r\n\r\n"))
	if end < 0 {
		if len(sent) > maxInsideHead {
			return reply(431, "the head of the request is larger than "+strconv.Itoa(maxInsideHead)+" bytes", true), len(sent), 0
		}
		return nil, 0, 0
	}
	lines := strings.Split(string(sent[:end]), "\r\n")
	length, known, closes := 0, false, false
	for _, line := range lines[1:] {
		name, value, _ := strings.Cut(line, ":")
		value = strings.TrimSpace(value)
		switch strings.ToLower(name) {
		case "content-length":
			n, err := strconv.Atoi(value)
			if err != nil || n < 0 || known {
				return reply(400, "a request has one Content-Length, a whole number", true), len(sent), 0
			}
			length, known = n, true
		case "transfer-encoding":
			return reply(411, "send the body with a Content-Length", true), len(sent), 0
		case "connection":
			closes = strings.EqualFold(value, "close")
		}
	}
	if length > maxInsideBody {
		return reply(413, "the body is larger than "+strconv.Itoa(maxInsideBody)+" bytes", true), len(sent), 0
	}
	used = end + 4 + length
	if used > len(sent) {
		return nil, 0, 0
	}
	body := sent[end+4 : used]
	var req struct {
		SQL  string          `json:"sql"`
		Args json.RawMessage `json:"args"`
	}
	var out []byte
	var err error
	switch lines[0] {
	case "POST /_serv/sql HTTP/1.1", "POST /_serv/sql HTTP/1.0":
		if s.starting {
			return reply(403, "a program that starts cannot write: it has no request to write for", closes), used, 0
		}
		if err = json.Unmarshal(body, &req); err == nil && req.SQL != "" {
			out, err = s.store.SQLExec(req.SQL, req.Args)
		}
	case "POST /_serv/sql/query HTTP/1.1", "POST /_serv/sql/query HTTP/1.0":
		if err = json.Unmarshal(body, &req); err == nil && req.SQL != "" {
			out, err = s.store.SQLQuery(req.SQL, req.Args)
		}
	default:
		return reply(404, "inside an app there is POST /_serv/sql and POST /_serv/sql/query", closes), used, 0
	}
	cost = sqlSteps + uint64(s.store.SQLSize())/sqlImageStep
	switch {
	case err != nil:
		return reply(400, err.Error(), closes), used, cost
	case req.SQL == "":
		return reply(400, `send JSON like {"sql":"SELECT ...","args":[]}`, closes), used, cost
	}
	return respond(200, "application/json", out, closes), used, cost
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
