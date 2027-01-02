package cgi

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// A program reaches the services of its app the way a client outside
// does, at a local address: over HTTP, and with the clients and drivers of
// Redis and Postgres at the ports those have. Inside the machine nothing is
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

	redisPort    = 6379
	postgresPort = 5432
	// What a program finds in DATABASE_URL and REDIS_URL, the names most
	// frameworks and hosts of apps use, unless its package says otherwise.
	databaseURL = "postgres://serv@127.0.0.1:5432/serv?sslmode=disable"
	redisURL    = "redis://127.0.0.1:6379"
	// The names of these services that are in /etc/hosts, unless the package
	// has that file: those people give them in docker-compose.yml.
	hosts = "127.0.0.1 localhost serv db database postgres postgresql pg redis cache queue\n"

	maxInsideHead = 8 << 10
	maxInsideBody = state.MaxValue - 64 // as the node takes from a client outside
	// An answer and its head fit what a connection holds, with room for a
	// second answer the program has not read yet.
	maxInsideAnswer = rv.MaxIO/2 - 512
	// A program can read back in one answer each blob it kept.
	maxInsideBlob = maxInsideAnswer
)

// inside is the rv.Service of a program: the services of its app.
type inside struct {
	store state.SQLStore
	whole wire.Database // the same, when it has all of them; else nil
}

// services returns what a program can connect to with store.
func services(store state.Store) *inside {
	if s, ok := store.(state.SQLStore); ok {
		whole, _ := store.(wire.Database)
		return &inside{store: s, whole: whole}
	}
	return nil
}

func (s *inside) Listens(port uint64) bool {
	return s != nil && (port == InsidePort || s.whole != nil && (port == redisPort || port == postgresPort))
}

// postgres is a connection of a Postgres client as an rv.Talk.
type postgres struct{ *wire.Postgres }

func (p postgres) Clone() rv.Talk { return postgres{p.Postgres.Clone()} }

// redis is the same of a Redis client.
type redis struct{ *wire.Redis }

func (r redis) Clone() rv.Talk { return redis{r.Redis.Clone()} }

// Dial implements rv.Service.
func (s *inside) Dial(port uint64) rv.Talk {
	switch port {
	case postgresPort:
		return postgres{wire.NewPostgres()}
	case redisPort:
		return redis{&wire.Redis{Inside: true}}
	}
	return nil
}

// Answer implements rv.Service.
func (s *inside) Answer(port uint64, talk rv.Talk, sent []byte) (answer []byte, used int, cost uint64, last bool) {
	switch port {
	case InsidePort:
		return s.http(sent)
	case redisPort:
		return s.redis(talk, sent)
	}
	p, ok := talk.(postgres)
	if !ok || s.whole == nil {
		return nil, len(sent), 0, true
	}
	var out bytes.Buffer
	db := &counted{Database: s.whole}
	used, work, last := p.Answer(context.Background(), db, &out, sent)
	if used == 0 {
		return nil, 0, 0, false
	}
	return out.Bytes(), used, db.cost + work + uint64(out.Len())/4 + p.Size()/64, last
}

// redis answers one command.
func (s *inside) redis(talk rv.Talk, sent []byte) (answer []byte, used int, cost uint64, last bool) {
	r, ok := talk.(redis)
	if !ok || s.whole == nil {
		return nil, len(sent), 0, true
	}
	var out bytes.Buffer
	w := bufio.NewWriter(&out)
	from := bytes.NewReader(sent)
	in := bufio.NewReader(from)
	args, err := wire.ReadRedis(in)
	switch {
	case errors.Is(err, wire.ErrRedis):
		return []byte("-ERR " + err.Error() + "\r\n"), len(sent), 0, true
	case err != nil:
		return nil, 0, 0, false // not all of it is there yet
	}
	used = len(sent) - from.Len() - in.Buffered()
	db := &counted{Database: s.whole}
	last = r.Answer(context.Background(), db, w, args)
	_ = w.Flush() // to memory: it cannot fail
	return out.Bytes(), used, db.cost + uint64(used+out.Len())/4 + r.Size()/64, last
}

// counted is the services of an app, and what their work costs in steps.
type counted struct {
	wire.Database
	cost uint64
	told int // bytes of rows
}

const (
	// messageSteps is where the statements of one message end: what they
	// cost is taken off the steps of the program after the message.
	messageSteps = 100_000_000
	// maxMessageRows is the most bytes of rows one message is answered with.
	maxMessageRows = 4 << 20
)

var errMessage = errors.New("one message asks for too much: send fewer statements at a time")

// spent says whether the message may go on.
func (c *counted) spent() error {
	if c.cost > messageSteps || c.told > maxMessageRows {
		return errMessage
	}
	return nil
}

// ran charges a statement that ran on a database of size bytes, with what it
// took and the answer it gave. The answer is read, held and written again.
func (c *counted) ran(size int, answer []byte) {
	c.cost += state.SQLPrice(uint64(size), c.SQLWork(), uint64(len(answer)))
	c.told += len(answer)
}

func (c *counted) Redis(ctx context.Context, commands [][][]byte) ([]byte, uint64, error) {
	reply, work, err := c.Database.Redis(ctx, commands)
	c.cost += work
	return reply, work, err
}

func (c *counted) Write(ctx context.Context, entry []byte) (state.Result, error) {
	c.cost += state.WriteSteps(uint64(len(entry)))
	if len(entry) > 0 && entry[0] == state.OpSQL {
		if err := c.spent(); err != nil {
			return state.Result{}, err
		}
		image := c.SQLImage()
		res, err := c.Database.Write(ctx, entry)
		c.ran(len(image), res.Value)
		return res, err
	}
	return c.Database.Write(ctx, entry)
}

func (c *counted) SQLQuery(sql string, args []byte) ([]byte, error) {
	return c.SQLQueryOn(c.SQLImage(), sql, args)
}

func (c *counted) SQLColumns(sql string) ([]string, bool, error) {
	return c.SQLColumnsOn(c.SQLImage(), sql)
}

func (c *counted) SQLImage() []byte {
	image := c.Database.SQLImage()
	c.cost += state.ValueSteps + uint64(len(image))/64 // it may be compared
	return image
}

func (c *counted) SQLQueryOn(image []byte, sql string, args []byte) ([]byte, error) {
	if err := c.spent(); err != nil {
		return nil, err
	}
	answer, err := c.Database.SQLQueryOn(image, sql, args)
	c.ran(len(image), answer)
	if len(answer) > maxInsideAnswer {
		return nil, errors.New("the answer is larger than " + strconv.Itoa(maxInsideAnswer) + " bytes: ask for fewer rows")
	}
	return answer, err
}

func (c *counted) SQLColumnsOn(image []byte, sql string) ([]string, bool, error) {
	if err := c.spent(); err != nil {
		return nil, false, err
	}
	columns, reads, err := c.Database.SQLColumnsOn(image, sql)
	c.ran(len(image), nil)
	return columns, reads, err
}

func (c *counted) SQLExecOn(image []byte, sql string, args []byte) ([]byte, []byte, error) {
	if err := c.spent(); err != nil {
		return nil, nil, err
	}
	newImage, answer, err := c.Database.SQLExecOn(image, sql, args)
	c.ran(len(image), answer)
	return newImage, answer, err
}

// http reads one HTTP request with a body of a known length and answers
// it. A request it cannot read is answered with an error, takes all that
// was sent with it and ends the connection. Every text it answers with is
// its own or that of the SQL service: never one that differs between
// versions of Go.
func (s *inside) http(sent []byte) (answer []byte, used int, cost uint64, last bool) {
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
	call, most := lines[0][:len(lines[0])-len(" HTTP/1.1")], maxInsideBody
	if call == putBlob {
		most = maxInsideBlob
	}
	if length > most {
		return refuse(413, "the body is larger than "+strconv.Itoa(most)+" bytes")
	}
	used = end + 4 + length
	if used > len(sent) {
		return nil, 0, 0, false
	}
	if blobs, ok := s.store.(state.Services); ok {
		if answer, cost, ok := blob(blobs, call, sent[end+4:used], last); ok {
			return answer, used, cost, last
		}
	}
	var req struct {
		SQL  string          `json:"sql"`
		Args json.RawMessage `json:"args"`
	}
	write := false
	switch call {
	case "POST /_serv/sql":
		write = true
	case "POST /_serv/sql/query":
	default:
		return reply(404, "inside an app there is POST /_serv/sql, POST /_serv/sql/query, POST /_serv/blob and GET /_serv/blob/ with a hash", last), used, 0, last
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
	cost = state.SQLPrice(uint64(s.store.SQLSize()), s.store.SQLWork(), uint64(len(out)))
	switch {
	case err != nil:
		return reply(400, err.Error(), last), used, cost, last
	case len(out) > maxInsideAnswer:
		return reply(413, "the answer is larger than "+strconv.Itoa(maxInsideAnswer)+" bytes: ask for fewer rows", last), used, cost, last
	}
	return respond(200, "application/json", out, last), used, cost, last
}

const (
	putBlob = "POST /_serv/blob"
	getBlob = "GET /_serv/blob/"
)

// blob answers a call for a blob; ok is false for any other call. What a
// program keeps is a part of its request, so it is in no entry of its own. A
// blob costs what it costs an app of WebAssembly, and a byte of an answer what
// it costs in one of Redis: it is read, held and written again.
func blob(blobs state.Services, call string, body []byte, last bool) (answer []byte, cost uint64, ok bool) {
	if call == putBlob {
		size := uint64(len(body))
		cost = state.WriteSteps(sha256.Size+size) + state.HashSteps(size)
		sum, err := blobs.BlobPut(body)
		if err != nil {
			return reply(413, err.Error(), last), cost, true
		}
		return respond(200, "text/plain; charset=utf-8", []byte(hex.EncodeToString(sum[:])), last), cost, true
	}
	address, ok := strings.CutPrefix(call, getBlob)
	if !ok {
		return nil, 0, false
	}
	sum, err := hex.DecodeString(address)
	if err != nil || len(sum) != sha256.Size {
		return reply(400, "blob address must be 64 hex characters", last), 0, true
	}
	data, there := blobs.BlobGet([32]byte(sum))
	switch {
	case !there:
		return reply(404, "not found", last), state.ValueSteps, true
	case len(data) > maxInsideBlob:
		return reply(413, "the blob is larger than "+strconv.Itoa(maxInsideBlob)+" bytes", last), state.ValueSteps, true
	}
	return respond(200, "application/octet-stream", data, last), state.ValueSteps + uint64(len(data))/4, true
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
