package cgi

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// StartLimit is the most steps a program may take until it listens.
const StartLimit = 400_000_000

// processKey is the stored value that holds the hash of the running
// program after its last request, so that nodes whose programs differ in
// memory differ in what they store, and are found out.
const processKey = "process"

// readOnly are a program's files while it starts: it can read what is
// stored, and nothing it writes is kept.
type readOnly struct{ store state.Store }

func (f readOnly) Read(name string) ([]byte, bool) { return f.store.Get(filePrefix + name) }
func (f readOnly) Write(string, []byte) error {
	return errors.New("no writes while the program starts")
}
func (f readOnly) Remove(string) bool { return false }

// Start starts the program that became the app, to see which kind it is.
func (r *Runner) Start(hash [32]byte, code []byte, store state.Store) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.start(hash, code, store)
}

// start runs the program, without a request, until it listens and has
// nothing more to do: then it is a server and is kept. A program that ends,
// fails, writes a file or takes too long is started for every request.
func (r *Runner) start(hash [32]byte, code []byte, store state.Store) {
	r.hash, r.started, r.server = hash, true, nil
	m, err := rv.LoadELF(code, []string{"app"}, []string{"PORT=8080", "SERVER_SOFTWARE=serv"}, nil)
	if err != nil {
		return
	}
	m.Files = readOnly{store}
	m.RunUntil(StartLimit)
	if m.Halt == rv.Waiting && m.FilesLost == 0 {
		m.Files = nil
		r.server = m
	}
}

// serve hands the server one request and returns its answer. The server
// works on a copy of itself; the copy takes its place when the request is
// one that counts and was answered.
func (r *Runner) serve(method, target string, body []byte, req state.Request, store state.Store) ([]byte, error) {
	limit := r.Limit
	if limit == 0 {
		limit = DefaultLimit
	}
	m := r.server.Clone()
	m.Files = files{store}
	lost := m.FilesLost
	var text bytes.Buffer
	fmt.Fprintf(&text, "%s %s HTTP/1.1\r\nHost: app\r\nConnection: close\r\nContent-Length: %d\r\nServ-Time: %d\r\nServ-Sender: %x\r\n\r\n",
		method, target, len(body), req.Time, req.Sender[:])
	text.Write(body)
	if !m.Deliver(text.Bytes(), req.Time) {
		return nil, errors.New("the request is too large for the program")
	}
	m.RunUntil(m.Cycles + limit)
	m.KeepFiles()
	switch {
	case m.FilesLost > lost:
		return nil, fmt.Errorf("%d files of the program could not be kept", m.FilesLost-lost)
	case m.Halt == rv.Running:
		return nil, fmt.Errorf("the program did not answer in %d steps", limit)
	case m.Halt == rv.Exited:
		return nil, fmt.Errorf("the program ended with code %d instead of answering: %s", m.Exit, tail(m.LinuxErrors()))
	case m.Halt != rv.Waiting:
		return nil, fmt.Errorf("the program stopped with fault %d at %#x", m.Halt, m.PC)
	}
	res, err := http.ReadResponse(bufio.NewReader(bytes.NewReader(m.Response())), &http.Request{Method: method})
	if err != nil {
		return nil, fmt.Errorf("the program's answer is not HTTP: %v", err)
	}
	defer res.Body.Close() //nolint:errcheck // a reader of bytes in memory
	answer, err := io.ReadAll(io.LimitReader(res.Body, rv.MaxIO))
	if err != nil {
		return nil, fmt.Errorf("the program's answer ends early: %v", err)
	}
	if res.StatusCode < 200 || res.StatusCode > 599 {
		return nil, fmt.Errorf("the program answered with status %d", res.StatusCode)
	}
	out, err := form(res.StatusCode, res.Header.Get("Content-Type"), answer)
	if err != nil || req.Query {
		return out, err
	}
	sum := m.Hash()
	if err := store.Set(processKey, sum[:]); err != nil {
		return nil, err
	}
	m.Files = nil
	r.server = m
	return out, nil
}
