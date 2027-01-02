package cgi

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// StartLimit is the most steps a program may take until it listens. Every
// node takes them again whenever it reads the log from its beginning.
const StartLimit = 500_000_000

// DefaultPages is the most memory a server may hold: 128 MiB. Every request
// copies it, and every request that counts hashes it.
const DefaultPages = 32 << 10

// pageSteps is what a page of the server's memory costs a request, in
// steps: the copy and the hash are work like any other.
const pageSteps = 512

// sharedSteps is what a page costs that another process of the server has
// too: it is copied and hashed once, but both lists of pages are.
const sharedSteps = 100

// Start starts the program that became the app, to see which kind it is. It
// reports whether it is a server: what that wrote while it started is kept.
func (r *Runner) Start(hash [32]byte, code []byte, now uint64, store state.Store) bool {
	k := r.start(hash, code, now, store)
	r.keep(k)
	return k.server != nil
}

// start runs the program, without a request, until it listens and has
// nothing more to do: then it is a server and is kept. A program that ends, fails or takes too long is started for
// every request.
func (r *Runner) start(hash [32]byte, code []byte, now uint64, store state.Store) kept {
	k := kept{hash: hash, started: true, broken: errors.New("the code could not be read")}
	r.keep(k) // stays so when reading it panics
	if k.pack, k.broken = unpack(code); k.broken != nil {
		return k
	}
	k.unready = errors.New("starting the program broke the runner")
	r.keep(k) // and so does this when starting it does
	files := &tree{store: store, pack: k.pack, starts: true}
	m, err := k.pack.load(files, r.pages())
	if err != nil {
		k.unready = err
		return k
	}
	if s := services(store); s != nil {
		m.Service = s
	}
	if k.broken = files.fill(); k.broken != nil {
		return k
	}
	m.Printed = state.PrintsTo(store)
	m.SetTime(now)
	m.RunUntil(k.pack.startLimit())
	m.KeepFiles()
	if k.unready = unready(m, k.pack.startLimit()); k.unready == nil && m.Halt == rv.Waiting {
		m.Files, m.Service, m.Printed = nil, nil, nil
		sum := m.Hash()
		k.server = &server{m: m, sum: sum[:]}
	}
	return k
}

// unready says why a machine that was started without a request is no server,
// nil when it is one or its one program ended well. limit is the most steps it had.
func unready(m *rv.Machine, limit uint64) error {
	switch {
	case m.FilesLost > 0:
		return fmt.Errorf("%d files of the program could not be kept", m.FilesLost)
	case m.Halt == rv.Waiting && used(m) > m.Room:
		return fmt.Errorf("the program holds more than %d MiB of memory", m.Room*rv.PageSize>>20)
	case m.Halt == rv.Waiting:
		return nil
	case m.Halt == rv.Running:
		return fmt.Errorf("the program did not come to listen in %d steps", limit)
	case m.Halt != rv.Exited:
		return stopped(m)
	case m.Exit != 0:
		return fmt.Errorf("the program ended with code %d: %s", m.Exit, tail(m.LinuxErrors()))
	}
	return nil
}

// Unready implements state.Reporter.
func (r *Runner) Unready(hash [32]byte, _ []byte) error {
	k, err := r.of(hash)
	if err != nil {
		return err
	}
	return k.unready
}

// used is the memory of a server in pages, with what the machine holds for it.
func used(m *rv.Machine) int { return m.Pages() + int(m.OpenSize()/rv.PageSize) }

func (r *Runner) pages() int {
	if r.Pages > 0 {
		return r.Pages
	}
	return DefaultPages
}

// Process is the hash of the server as its last request that counted left it.
func (r *Runner) Process() []byte {
	if s := r.keeps().server; s != nil {
		return s.sum
	}
	return nil
}

// serve hands the server one request and returns its answer. The server
// works on a copy of itself; the copy takes its place when the request is
// one that counts and was answered.
func (r *Runner) serve(k kept, method, target string, headers [][2]string, body []byte, req state.Request, store state.Store) ([]byte, error) {
	var text bytes.Buffer
	// What the node says comes first, and a request cannot say it again:
	// state.ValidRequestHeaders lets no "serv-" name, no length and no
	// second name through, and no line end.
	fmt.Fprintf(&text, "%s %s HTTP/1.0\r\nContent-Length: %d\r\nServ-Time: %d\r\nServ-Sender: %x\r\n", method, target, len(body), req.Time, req.Sender[:])
	if !slices.ContainsFunc(headers, func(h [2]string) bool { return h[0] == "host" }) {
		text.WriteString("Host: app\r\n")
	}
	for _, h := range headers {
		text.WriteString(h[0] + ": " + h[1] + "\r\n")
	}
	text.WriteString("\r\n")
	text.Write(body)
	m, err := r.ask(k, store, func(m *rv.Machine) error {
		if !m.Deliver(text.Bytes(), req.Time) {
			return errors.New("the request is too large for the program")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	status, kind, extra, answer, err := parseAnswer(m.Response())
	if err != nil {
		return nil, err
	}
	out, err := form(status, kind, extra, answer)
	if err == nil && !req.Query {
		r.goesOn(k, m)
	}
	return out, err
}

// ask has a copy of the server answer the connection deliver hands it, and
// returns the copy once that waits again.
func (r *Runner) ask(k kept, store state.Store, deliver func(*rv.Machine) error) (*rv.Machine, error) {
	limit := r.Limit
	if limit == 0 {
		limit = state.MaxRequestSteps
	}
	m, work := k.server.copy()
	if work >= limit {
		return nil, fmt.Errorf("the program holds too much memory to answer in %d steps", limit)
	}
	limit -= work
	m.Files = &tree{store: store, pack: k.pack}
	if s := services(store); s != nil {
		m.Service = s
	}
	m.Printed = state.PrintsTo(store)
	lost := m.FilesLost
	if err := deliver(m); err != nil {
		return nil, err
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
	case m.Halt == rv.FaultRoom:
		return nil, fmt.Errorf("the program took more than %d KiB of memory", m.Room*rv.PageSize>>10)
	case m.Halt != rv.Waiting:
		return nil, stopped(m)
	}
	if used(m) > m.Room {
		return nil, fmt.Errorf("the program holds more than %d MiB of memory", m.Room*rv.PageSize>>20)
	}
	return m, nil
}

// goesOn puts the copy that answered in the place of the server.
func (r *Runner) goesOn(k kept, m *rv.Machine) {
	sum := m.Hash()
	m.Files, m.Service, m.Printed = nil, nil, nil
	k.server = &server{m: m, sum: sum[:]}
	r.keep(k)
}

// databasePort is where the Postgres an app brought is looked for. It is not
// the one of serv's own SQL service, which listens there for programs only.
const databasePort = postgresPort

var errNoDatabase = fmt.Errorf("no program of the app listens on port %d: it brought no Postgres", databasePort)

// databaseIn is the place of the container of this name among those where
// somebody listens; without a name it is the only one of them. A connection
// never goes to another database than the one that was meant.
func databaseIn(runs []run, listening []uint64, container string) (place uint64, err error) {
	switch {
	case container != "":
		i := slices.IndexFunc(runs, func(r run) bool { return r.Container == container })
		if i < 0 {
			return 0, fmt.Errorf("the app has no container %q", container)
		}
		if len(runs) > 1 { // else it has no place of its own
			place = uint64(i) + 1
		}
		if !slices.Contains(listening, place) {
			return 0, fmt.Errorf("nobody listens on port %d in the container %q", databasePort, container)
		}
		return place, nil
	case len(listening) == 0:
		return 0, errNoDatabase
	case len(listening) > 1:
		return 0, fmt.Errorf("%d containers of the app listen on port %d: name the one that is meant", len(listening), databasePort)
	}
	return listening[0], nil
}

// Connect implements state.Connector: one connection to the Postgres of the
// app, with all that the client says at once. What it changed counts when
// the database answered to the end: one that was cut off may have done a
// part, and nobody was told.
func (r *Runner) Connect(hash [32]byte, _ []byte, req state.Request, store state.Store) ([]byte, error) {
	k, err := r.of(hash)
	if err != nil {
		return nil, err
	}
	if k.server == nil {
		return nil, errNoDatabase
	}
	m, err := r.ask(k, store, func(m *rv.Machine) error {
		place, err := databaseIn(k.pack.runs, m.Listening(databasePort), req.Container)
		if err != nil {
			return err
		}
		if !m.DeliverTo(place, databasePort, req.Payload, req.Time) {
			return errors.New("the message is too large for the database")
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	out := m.Response()
	if !wire.AnsweredWhole(out) {
		return nil, fmt.Errorf("the database did not answer to the end; an answer can be %d bytes", rv.MaxIO)
	}
	if !req.Query {
		r.goesOn(k, m)
	}
	return out, nil
}

// copy is the server for one request, and what its memory costs that
// request in steps.
func (s *server) copy() (m *rv.Machine, work uint64) {
	s.mu.Lock()
	defer s.mu.Unlock()
	work = uint64(s.m.Pages())*pageSteps + uint64(s.m.Mapped())*sharedSteps + s.m.OpenSize()/16
	return s.m.Clone(), work
}

// parseAnswer reads what a server wrote to its connection: a status line,
// header lines, an empty line and the body, each line ended by CR LF. The
// request is HTTP/1.0, so the body is what Content-Length says, or all that
// follows. It is read here by rules of our own: whether an answer is
// accepted decides whether a request counts, so every node must decide the
// same, whatever version of Go it was built with.
func parseAnswer(raw []byte) (status int, kind string, extra [][2]string, body []byte, err error) {
	head, body, found := bytes.Cut(raw, []byte("\r\n\r\n"))
	if !found || len(head) > 64<<10 {
		return 0, "", nil, nil, errors.New("the program's answer has no header lines followed by an empty line")
	}
	lines := strings.Split(string(head), "\r\n")
	first := lines[0]
	if len(first) < 12 || first[:7] != "HTTP/1." || first[7] != '0' && first[7] != '1' || first[8] != ' ' || len(first) > 12 && first[12] != ' ' {
		return 0, "", nil, nil, errors.New("the program's answer does not start with an HTTP status line")
	}
	status, err = strconv.Atoi(first[9:12])
	if err != nil || status < 200 || status > 599 {
		return 0, "", nil, nil, fmt.Errorf("the program answered with status %q", first[9:12])
	}
	length, seen := -1, map[string]bool{}
	for _, line := range lines {
		if strings.ContainsFunc(line, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
			return 0, "", nil, nil, errors.New("the program's answer has a control character in its header")
		}
	}
	for _, line := range lines[1:] {
		name, value, ok := strings.Cut(line, ":")
		if !ok || name == "" || strings.ContainsAny(name, " \t") {
			return 0, "", nil, nil, fmt.Errorf("the program wrote a header line without a name and a colon: %q", line)
		}
		name, value = strings.ToLower(name), strings.Trim(value, " \t")
		switch name {
		case "transfer-encoding":
			return 0, "", nil, nil, errors.New("the program answered in pieces (Transfer-Encoding), which HTTP/1.0 does not have")
		case "content-length", "content-type":
			if seen[name] {
				return 0, "", nil, nil, fmt.Errorf("the program wrote %s twice", name)
			}
			seen[name] = true
		}
		switch name {
		case "content-type":
			kind = value
		case "content-length":
			if value == "" || len(value) > 8 || strings.Trim(value, "0123456789") != "" {
				return 0, "", nil, nil, fmt.Errorf("the program wrote the length %q", value)
			}
			length, _ = strconv.Atoi(value)
		case "date", "connection": // of the connection, which is not the client's
		default:
			extra = append(extra, [2]string{name, value})
		}
	}
	if length >= 0 && length != len(body) {
		return 0, "", nil, nil, fmt.Errorf("the program said its answer is %d bytes and wrote %d", length, len(body))
	}
	return status, kind, extra, body, nil
}
