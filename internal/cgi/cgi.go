// Package cgi runs an app that is an ordinary Linux program, in serv's own
// machine. There are two kinds, and the program shows which it is when it
// is started for the first time:
//
//   - A server: it listens on a TCP port. It is started once, when it
//     becomes the app, and stays in memory; every request is one connection
//     to it, with the request in HTTP (see server.go).
//   - A program that ends: it is started once for every request, the way a
//     web server starts a CGI program (RFC 3875): the request is in the
//     environment and on standard input, the answer on standard output.
//
// The files the program reads and writes are the app's stored data, so
// they live on the chain.
package cgi

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// filePrefix is where a program's files are in the app's stored values.
const filePrefix = "file/"

// blockPrefix is where those are that are above the size of one value: under
// the name the size, and under the name, a zero and a number the blocks.
const blockPrefix = "blocks/"

// Runner is a state.Runner for apps that are Linux programs.
type Runner struct {
	// Limit is the most steps one request may take; 0 is state.MaxRequestSteps.
	Limit uint64
	// Pages is the most memory a server may hold, in pages of 4 KiB; 0 is
	// DefaultPages.
	Pages int
	// StepLimit is the most steps a migration step may take; 0 is
	// state.MigrateSteps.
	StepLimit uint64

	mu  sync.Mutex // for now only: not held while a program runs
	now kept
}

// kept is what a Runner keeps between calls. Nothing in it changes: what
// follows takes its place.
type kept struct {
	hash    [32]byte // the code that was started
	started bool     // whether any was
	pack    *pack    // the code that was started, read
	broken  error    // why it could not be read
	server  *server  // the program while it waits for a request; nil: it is started for every request
	unready error    // why there is no server, unless the program ended well
}

// server is a program that waits for a request.
type server struct {
	mu  sync.Mutex // making a copy of a machine writes to it too
	m   *rv.Machine
	sum []byte // the hash of m
}

// Picture implements state.Pictured.
func (r *Runner) Picture() state.Runner {
	r.mu.Lock()
	defer r.mu.Unlock()
	return &Runner{Limit: r.Limit, Pages: r.Pages, StepLimit: r.StepLimit, now: r.now}
}

func (r *Runner) keep(k kept) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.now = k
}

func (r *Runner) keeps() kept {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.now
}

// A file of a program is one stored value: the two limits must be the same.
const (
	_ = uint(state.MaxAppValue - rv.MaxIO)
	_ = uint(rv.MaxIO - state.MaxAppValue)
)

// of is what is kept of the code with this hash.
func (r *Runner) of(hash [32]byte) (kept, error) {
	k := r.keeps()
	if !k.started || k.hash != hash {
		// Starting it now, with what is stored now, could give another
		// program than the one the other nodes started.
		return k, errors.New("this code was not started when it became the app")
	}
	return k, k.broken
}

// Run starts the program for one request and returns its answer in the form
// the node serves: "status content-type\n" and the body.
func (r *Runner) Run(hash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	k, err := r.of(hash)
	if err != nil {
		return nil, err
	}
	line, body, _ := bytes.Cut(req.Payload, []byte("\n"))
	method, target, _ := strings.Cut(string(line), " ")
	path, query, _ := strings.Cut(target, "?")
	if method == "" || target == "" || strings.ContainsFunc(method+target, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, errors.New("the request line is not a method and a target")
	}
	headers := headerLines(req.Headers)
	if k.server != nil {
		return r.serve(k, method, target, headers, body, req, store)
	}
	var env []string
	if !slices.ContainsFunc(headers, func(h [2]string) bool { return h[0] == "host" }) {
		env = append(env, "HTTP_HOST=app") // a program takes the first of two with one name: there must be one
	}
	for _, h := range headers { // no name comes twice (state.ValidRequestHeaders)
		name := "HTTP_" + strings.ToUpper(strings.ReplaceAll(h[0], "-", "_"))
		if h[0] == "content-type" {
			name = "CONTENT_TYPE"
		}
		env = append(env, name+"="+h[1])
	}
	env = append(env,
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_PROTOCOL=HTTP/1.1",
		"SERVER_SOFTWARE=serv",
		"SERVER_NAME=app",
		"SERVER_PORT=80",
		"REMOTE_ADDR=0.0.0.0",
		"SCRIPT_NAME=",
		"REQUEST_METHOD="+method,
		"REQUEST_URI="+target,
		"PATH_INFO="+path,
		"QUERY_STRING="+query,
		"CONTENT_LENGTH="+strconv.Itoa(len(body)),
		"SERV_TIME="+strconv.FormatUint(req.Time, 10),
		"SERV_SENDER="+hex.EncodeToString(req.Sender[:]),
		"SERV_URL="+InsideURL,
	)
	files := &tree{store: store, pack: k.pack}
	if len(k.pack.runs) > 1 {
		return nil, errors.New("the containers did not all start: none listened on the port requests go to")
	}
	p := k.pack.runs[0]
	m, err := rv.LoadELF(p.program, p.args, p.environment(env), body, files, k.pack.room(r.pages()))
	if err != nil {
		return nil, err
	}
	m.Folder = p.folder
	if s := services(store); s != nil {
		m.Service = s
	}
	if say := state.PrintsTo(store); say != nil {
		m.Printed = func(toErrors bool, text []byte) {
			if toErrors { // standard output is the answer
				say(true, text)
			}
		}
	}
	limit := r.Limit
	if limit == 0 {
		limit = state.MaxRequestSteps
	}
	m.RunUntil(limit)
	switch {
	case m.FilesLost > 0:
		return nil, fmt.Errorf("%d files of the program could not be kept", m.FilesLost)
	case m.Halt == rv.Running:
		return nil, fmt.Errorf("the program did not finish in %d steps", limit)
	case m.Halt == rv.Waiting:
		return nil, errors.New("the program listens on a port, but could not be kept as a server (see the limits of a server)")
	case m.Halt != rv.Exited:
		return nil, stopped(m)
	case m.Exit != 0:
		return nil, fmt.Errorf("the program exited with code %d: %s", m.Exit, tail(m.LinuxErrors()))
	}
	return answer(m.LinuxOutput())
}

func tail(b []byte) string {
	const most = 400
	if len(b) > most {
		b = b[len(b)-most:]
	}
	return strings.TrimSpace(string(b))
}

// answer turns what a CGI program wrote (header lines, an empty line, the
// body) into the node's form. A line ends with a line feed; a carriage
// return before it is dropped.
func answer(out []byte) ([]byte, error) {
	status, kind := 200, ""
	var extra [][2]string
	for {
		line, rest, found := bytes.Cut(out, []byte("\n"))
		if !found {
			return nil, errors.New("the program wrote no header lines followed by an empty line")
		}
		out = rest
		l := strings.TrimSuffix(string(line), "\r")
		if l == "" {
			break
		}
		name, value, ok := strings.Cut(l, ":")
		if !ok {
			return nil, fmt.Errorf("the program wrote a header line without a colon: %q", l)
		}
		value = strings.TrimSpace(value)
		switch strings.ToLower(strings.TrimSpace(name)) {
		case "status":
			code, _, _ := strings.Cut(value, " ")
			n, err := strconv.Atoi(code)
			if err != nil || n < 200 || n > 599 {
				return nil, fmt.Errorf("the program wrote status %q", value)
			}
			status = n
		case "content-type":
			kind = value
		default:
			extra = append(extra, [2]string{strings.ToLower(strings.TrimSpace(name)), value})
		}
	}
	return form(status, kind, extra, out)
}

// headerLines takes apart the headers of a request ("name: value" lines).
func headerLines(headers []byte) [][2]string {
	var out [][2]string
	for line := range strings.SplitSeq(string(headers), "\n") {
		if name, value, ok := strings.Cut(line, ": "); ok {
			out = append(out, [2]string{name, value})
		}
	}
	return out
}

// form is an answer the way the node serves it: the short form when the
// program set nothing but a status and a content type, the full form with
// its other headers (a cookie, a place to go to) otherwise.
func form(status int, kind string, extra [][2]string, body []byte) ([]byte, error) {
	if strings.ContainsFunc(kind, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("the program wrote a content type with a control character")
	}
	if kind == "" {
		kind = "application/octet-stream"
	}
	if len(extra) == 0 {
		return append([]byte(strconv.Itoa(status)+" "+kind+"\n"), body...), nil
	}
	out := []byte(strconv.Itoa(status) + "\ncontent-type: " + kind + "\n")
	for _, h := range extra {
		line := []byte(h[0] + ": " + h[1] + "\n")
		if !state.ValidHeaders(line) || bytes.Count(line, []byte("\n")) != 1 { // one header, not two in the clothes of one
			return nil, fmt.Errorf("the program wrote a header the node cannot pass on: %q", h[0])
		}
		out = append(out, line...)
	}
	if len(out) > state.MaxHeaders {
		return nil, fmt.Errorf("the program wrote more than %d bytes of headers", state.MaxHeaders)
	}
	return append(append(out, '\n'), body...), nil
}

// Either runs a Linux program with Program and any other code with Other.
type Either struct {
	Program, Other state.Runner
}

// Process is the hash of what Program keeps running.
func (e Either) Process() []byte {
	if k, ok := e.Program.(state.Keeper); ok {
		return k.Process()
	}
	return nil
}

// Start tells Program of code that is a Linux program.
func (e Either) Start(hash [32]byte, code []byte, now uint64, store state.Store) bool {
	s, ok := e.Program.(state.Starter)
	return ok && IsProgram(code) && s.Start(hash, code, now, store)
}

// Unready implements state.Reporter for a Linux program: other code is not
// started before its first request.
func (e Either) Unready(hash [32]byte, code []byte) error {
	if r, ok := e.Program.(state.Reporter); ok && IsProgram(code) {
		return r.Unready(hash, code)
	}
	return nil
}

// Picture implements state.Pictured.
func (e Either) Picture() state.Runner {
	if p, ok := e.Program.(state.Pictured); ok {
		e.Program = p.Picture()
	}
	return e
}

// Drop has Other let go of what it made of the code of hash, when it keeps
// such things. What Program keeps goes with the Runner.
func (e Either) Drop(hash [32]byte) {
	if d, ok := e.Other.(interface{ Drop([32]byte) }); ok {
		d.Drop(hash)
	}
}

func (e Either) Run(hash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	if IsProgram(code) {
		return e.Program.Run(hash, code, req, store)
	}
	return e.Other.Run(hash, code, req, store)
}

// Connect implements state.Connector for a Linux program.
func (e Either) Connect(hash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	if c, ok := e.Program.(state.Connector); ok && IsProgram(code) {
		return c.Connect(hash, code, req, store)
	}
	return nil, errNoDatabase
}
