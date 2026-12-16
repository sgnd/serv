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
	"strconv"
	"strings"
	"sync"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// IsProgram reports whether code is a Linux program (an ELF file).
func IsProgram(code []byte) bool { return bytes.HasPrefix(code, []byte("\x7fELF")) }

// filePrefix is where a program's files are in the app's stored values.
const filePrefix = "file/"

// Runner is a state.Runner for apps that are Linux programs.
type Runner struct {
	// Limit is the most steps one request may take; 0 is DefaultLimit.
	Limit uint64
	// Pages is the most memory a server may hold, in pages of 4 KiB; 0 is
	// DefaultPages.
	Pages int

	mu      sync.Mutex
	hash    [32]byte    // the code that was started
	started bool        // whether any was
	server  *rv.Machine // the program while it waits for a request; nil: it is started for every request
	sum     []byte      // the hash of server
}

// DefaultLimit is the most steps one request may take: about five seconds
// of this machine. Bytes that system calls move count as steps.
const DefaultLimit = 50_000_000

// A file of a program is one stored value: the two limits must be the same.
const (
	_ = uint(state.MaxAppValue - rv.MaxIO)
	_ = uint(rv.MaxIO - state.MaxAppValue)
)

// files puts a program's files in the app's stored values.
type files struct{ store state.Store }

func (f files) Read(name string) ([]byte, bool) { return f.store.Get(filePrefix + name) }
func (f files) Write(name string, data []byte) error {
	return f.store.Set(filePrefix+name, data)
}
func (f files) Remove(name string) bool {
	if _, ok := f.store.Get(filePrefix + name); !ok {
		return false
	}
	return f.store.Del(filePrefix+name) == nil
}

// Run starts the program for one request and returns its answer in the form
// the node serves: "status content-type\n" and the body.
func (r *Runner) Run(hash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !r.started || r.hash != hash {
		// Starting it now, with what is stored now, could give another
		// program than the one the other nodes started.
		return nil, errors.New("this code was not started when it became the app")
	}
	line, body, _ := bytes.Cut(req.Payload, []byte("\n"))
	method, target, _ := strings.Cut(string(line), " ")
	path, query, _ := strings.Cut(target, "?")
	if method == "" || target == "" || strings.ContainsFunc(method+target, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return nil, errors.New("the request line is not a method and a target")
	}
	if r.server != nil {
		return r.serve(method, target, body, req, store)
	}
	env := []string{
		"GATEWAY_INTERFACE=CGI/1.1",
		"SERVER_PROTOCOL=HTTP/1.1",
		"SERVER_SOFTWARE=serv",
		"SERVER_NAME=app",
		"SERVER_PORT=80",
		"HTTP_HOST=app",
		"REMOTE_ADDR=0.0.0.0",
		"SCRIPT_NAME=",
		"REQUEST_METHOD=" + method,
		"REQUEST_URI=" + target,
		"PATH_INFO=" + path,
		"QUERY_STRING=" + query,
		"CONTENT_LENGTH=" + strconv.Itoa(len(body)),
		"SERV_TIME=" + strconv.FormatUint(req.Time, 10),
		"SERV_SENDER=" + hex.EncodeToString(req.Sender[:]),
	}
	m, err := rv.LoadELF(code, []string{"app"}, env, body)
	if err != nil {
		return nil, err
	}
	m.Files = files{store}
	limit := r.Limit
	if limit == 0 {
		limit = DefaultLimit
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
		return nil, fmt.Errorf("the program stopped with fault %d at %#x", m.Halt, m.PC)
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
		}
	}
	return form(status, kind, out)
}

// form is an answer the way the node serves it.
func form(status int, kind string, body []byte) ([]byte, error) {
	if strings.ContainsFunc(kind, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return nil, errors.New("the program wrote a content type with a control character")
	}
	if kind == "" {
		kind = "application/octet-stream"
	}
	return append([]byte(strconv.Itoa(status)+" "+kind+"\n"), body...), nil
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
func (e Either) Start(hash [32]byte, code []byte, store state.Store) {
	if s, ok := e.Program.(state.Starter); ok && IsProgram(code) {
		s.Start(hash, code, store)
	}
}

func (e Either) Run(hash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	if IsProgram(code) {
		return e.Program.Run(hash, code, req, store)
	}
	return e.Other.Run(hash, code, req, store)
}
