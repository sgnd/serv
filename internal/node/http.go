package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// Handler serves the app over HTTP.
//
// Every path outside /_serv/ belongs to the app. A GET is answered from the
// static site when a file matches, else by the app's code as a question.
// Every other method goes to the log as a request for the app's code. Under
// /_serv/ there is the status of the node and nothing else: see Services.
func (n *Node) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_serv/status", n.status)
	mux.HandleFunc("/_serv/", http.NotFound)
	mux.HandleFunc("/", n.serveApp)
	return Guard(n.gate(mux, func(*http.Request) bool { return false }))
}

// Services serves the services of the app over HTTP:
//
//	GET  /_serv/status
//	GET  /_serv/kv/{key}       PUT /_serv/kv/{key}       DELETE /_serv/kv/{key}
//	GET  /_serv/cache/{key}    PUT /_serv/cache/{key}?ttl=<seconds>
//	GET  /_serv/queue/{name}   POST /_serv/queue/{name}  POST /_serv/queue/{name}/pop
//	POST /_serv/blob           GET /_serv/blob/{sha256 hex}; a large one goes over several entries
//	/_serv/s3/{bucket}/{key}   the S3 API (see s3.go)
//	POST /_serv/deploy         the app's code; answers with its hash. With ?check=<path>
//	                           the code has to answer a GET for that path first
//
// The handler has no sign-in: whoever reaches it reads and changes all of the
// app, and writes with the node's account. It is for a local address only,
// as the port of a database is; visitors get Handler.
//
// When the app is stopped because its rent ran out, what only reads is still
// answered here: the owner can take the data out.
//
// A page of another site in a browser on this computer gets nothing from it
// either, not even whether something is there.
func (n *Node) Services() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_serv/status", n.status)
	mux.HandleFunc("GET /_serv/kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		var v []byte
		var ok bool
		n.View(func(m *state.Machine) { v, ok = m.KV(r.PathValue("key")) })
		reply(w, v, ok)
	})
	mux.HandleFunc("PUT /_serv/kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func(body []byte) []byte { return state.EncodeKVSet(r.PathValue("key"), body) }, plain)
	})
	mux.HandleFunc("DELETE /_serv/kv/{key}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func([]byte) []byte { return state.EncodeKVDel(r.PathValue("key")) }, plain)
	})
	mux.HandleFunc("GET /_serv/cache/{key}", func(w http.ResponseWriter, r *http.Request) {
		var v []byte
		var ok bool
		now := n.Now()
		n.View(func(m *state.Machine) { v, ok = m.Cache(r.PathValue("key"), now) })
		reply(w, v, ok)
	})
	mux.HandleFunc("PUT /_serv/cache/{key}", func(w http.ResponseWriter, r *http.Request) {
		ttl, err := strconv.ParseUint(r.URL.Query().Get("ttl"), 10, 64)
		if err != nil || ttl == 0 {
			http.Error(w, "ttl must be a number of seconds above 0", http.StatusBadRequest)
			return
		}
		n.write(w, r, func(body []byte) []byte { return state.EncodeCacheSet(r.PathValue("key"), body, ttl) }, plain)
	})
	mux.HandleFunc("GET /_serv/queue/{name}", func(w http.ResponseWriter, r *http.Request) {
		var l uint64
		now := n.Now()
		n.View(func(m *state.Machine) { l = m.QueueLen(r.PathValue("name"), now) })
		_, _ = io.WriteString(w, strconv.FormatUint(l, 10))
	})
	mux.HandleFunc("POST /_serv/queue/{name}", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func(body []byte) []byte { return state.EncodeQueuePush(r.PathValue("name"), body) }, plain)
	})
	mux.HandleFunc("POST /_serv/queue/{name}/pop", func(w http.ResponseWriter, r *http.Request) {
		n.write(w, r, func([]byte) []byte { return state.EncodeQueuePop(r.PathValue("name")) }, plain)
	})
	mux.HandleFunc("POST /_serv/blob", n.takeBlob)
	mux.HandleFunc("GET /_serv/blob/{sum}", func(w http.ResponseWriter, r *http.Request) {
		raw, err := hex.DecodeString(r.PathValue("sum"))
		if err != nil || len(raw) != 32 {
			http.Error(w, "blob address must be 64 hex characters", http.StatusBadRequest)
			return
		}
		var v []byte
		var ok bool
		n.View(func(m *state.Machine) { v, ok = m.Blob([32]byte(raw)) })
		reply(w, v, ok)
	})
	// SQL: the body is {"sql":"...","args":[...]}. A write goes to the log;
	// a query is answered from this node's copy and cannot change anything.
	mux.HandleFunc("POST /_serv/sql", func(w http.ResponseWriter, r *http.Request) {
		if req, ok := readSQL(w, r); ok {
			n.commit(w, r, state.EncodeSQL(req.SQL, req.Args), jsonAnswer)
		}
	})
	mux.HandleFunc("POST /_serv/sql/query", func(w http.ResponseWriter, r *http.Request) {
		req, ok := readSQL(w, r)
		if !ok {
			return
		}
		var err error
		var out []byte
		if busy := n.Ask(r.Context(), func(m *state.Machine) {
			out, err = m.SQLQuery(req.SQL, req.Args, n.Now())
		}); busy != nil {
			http.Error(w, busy.Error(), http.StatusServiceUnavailable)
			return
		}
		if err != nil {
			appError(w, err)
			return
		}
		jsonAnswer(w, out)
	})
	mux.HandleFunc("POST /_serv/deploy", func(w http.ResponseWriter, r *http.Request) {
		code, err := io.ReadAll(http.MaxBytesReader(w, r.Body, state.MaxApp))
		if err != nil {
			http.Error(w, "app code is larger than "+strconv.Itoa(state.MaxApp)+" bytes", http.StatusRequestEntityTooLarge)
			return
		}
		answer := unhurried(w)
		sum, err := n.deployAsked(r.Context(), code, r.URL.Query().Get("check"))
		answer()
		if refused := (codeRefused{}); errors.As(err, &refused) {
			http.Error(w, refused.Error(), http.StatusUnprocessableEntity)
			return
		}
		if errors.Is(err, state.ErrMigration) { // it did not when it was tried: the data changed since
			http.Error(w, err.Error(), http.StatusUnprocessableEntity)
			return
		}
		for _, conflict := range []error{state.ErrOtherDeploy, errOtherCheck} {
			if errors.Is(err, conflict) {
				http.Error(w, conflict.Error(), http.StatusConflict)
				return
			}
		}
		if err != nil {
			http.Error(w, "the deploy stopped; the node's log has the reason. Give the same code again: it goes on from there", http.StatusBadGateway) // the error may hold the RPC address
			return
		}
		_, _ = io.WriteString(w, hex.EncodeToString(sum[:]))
	})
	mux.HandleFunc(strings.TrimSuffix(s3Root, "/"), n.serveS3) // the list of buckets, without the slash
	mux.HandleFunc(s3Root, n.serveS3)
	inner := n.gate(mux, onlyReads)
	return Guard(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if site := r.Header.Get("Sec-Fetch-Site"); site == "cross-site" || site == "same-site" {
			http.Error(w, "another site gets nothing here", http.StatusForbidden)
			return
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		inner.ServeHTTP(w, r)
	}))
}

// takeBlob keeps the body of a request as a blob and answers with its hash.
func (n *Node) takeBlob(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, state.MaxBlob))
	if err != nil {
		http.Error(w, "body is larger than "+strconv.Itoa(state.MaxBlob)+" bytes", http.StatusRequestEntityTooLarge)
		return
	}
	address := func(w http.ResponseWriter, sum []byte) { _, _ = io.WriteString(w, hex.EncodeToString(sum)) }
	if len(data) <= state.MaxValue {
		n.commit(w, r, state.EncodeBlobPut(data), address)
		return
	}
	answer := unhurried(w)
	sum, err := n.PutBlob(r.Context(), data)
	answer()
	switch {
	case errors.Is(err, state.ErrOtherUpload):
		http.Error(w, state.ErrOtherUpload.Error(), http.StatusConflict)
	case err != nil:
		slog.Error("a blob in parts stopped", "err", err)
		http.Error(w, "the upload stopped; the node's log has the reason. Give the same blob again: it goes on from there", http.StatusBadGateway) // the error may hold the RPC address
	default:
		address(w, sum[:])
	}
}

// answerTime is how long a client may take to read the answer to a write.
const answerTime = 2 * time.Minute

// unhurried takes the time limit of the server off an answer until the
// function it gives is called. The limit counts from the request on, and a
// write takes as long as the chain does: with many confirmations longer than
// any fixed limit. The write ends by itself when the chain stands still.
func unhurried(w http.ResponseWriter) (answer func()) {
	c := http.NewResponseController(w)
	_ = c.SetWriteDeadline(time.Time{}) // an answer that knows no limits has none to take off
	return func() { _ = c.SetWriteDeadline(time.Now().Add(answerTime)) }
}

// writeAsked is Write for a request over HTTP.
func (n *Node) writeAsked(w http.ResponseWriter, r *http.Request, entry []byte) (state.Result, error) {
	defer unhurried(w)()
	return n.Write(r.Context(), entry)
}

// deployRun is a deploy that was asked for over HTTP.
type deployRun struct {
	done chan struct{} // closed when it ended
	path string        // what the code has to answer first
	sum  [32]byte
	err  error
}

// errOtherCheck is for who asks for a deploy that is in work, with another
// path to answer: its outcome would say nothing about that path.
var errOtherCheck = errors.New("a deploy of this code is in work that has another path to answer, or none: ask again when it is done")

// deployAsked is Deploy for a request over HTTP. The deploy goes on when who
// asked for it goes away: a part of it is of no use, and is paid for. Who asks
// for the same code again gets the outcome of that deploy, also after it
// ended, unless somebody was told before or the app is other code by now.
//
// path is what the code has to answer first: see DeployIf.
func (n *Node) deployAsked(ctx context.Context, code []byte, path string) ([32]byte, error) {
	key := sha256.Sum256(code)
	n.mu.Lock()
	current, _ := n.AppHash()
	for k, r := range n.deploys {
		select {
		case <-r.done:
			if r.err != nil || k != current || k == key && r.path != path { // it says nothing of the app as it is, or of path
				delete(n.deploys, k)
			}
		default:
		}
	}
	run := n.deploys[key]
	if run != nil && run.path != path {
		n.mu.Unlock()
		return [32]byte{}, errOtherCheck
	}
	if run == nil {
		run = &deployRun{done: make(chan struct{}), path: path}
		if n.deploys == nil {
			n.deploys = map[[32]byte]*deployRun{}
		}
		n.deploys[key] = run
		// It ends when the chain has answered, or with the process.
		go func() {
			defer close(run.done)
			if run.sum, run.err = n.DeployIf(context.WithoutCancel(ctx), code, path); run.err != nil {
				slog.Error("a deploy stopped", "err", run.err)
				return
			}
			slog.Info("code deployed", "hash", hex.EncodeToString(run.sum[:]))
		}()
	}
	n.mu.Unlock()
	select {
	case <-run.done:
	case <-ctx.Done():
	}
	if err := ctx.Err(); err != nil {
		return [32]byte{}, fmt.Errorf("nobody waits for the deploy any more; it goes on: %w", err)
	}
	n.mu.Lock()
	if n.deploys[key] == run {
		delete(n.deploys, key)
	}
	n.mu.Unlock()
	return run.sum, run.err
}

// status tells where the node stands: nothing about what the app holds.
func (n *Node) status(w http.ResponseWriter, _ *http.Request) {
	s := n.Status()
	w.Header().Set("Content-Type", "application/json")
	status := map[string]any{
		"checks_deploys": true, // it knows ?check= of a deploy, which an older node passes over without a word
		"applied":        s.Applied,
		"head":           hex.EncodeToString(s.Head[:]),
		"root":           hex.EncodeToString(s.Root[:]),
	}
	n.rentStatus(status)
	if n.diverged.Load() {
		status["diverged"] = true
	}
	_ = json.NewEncoder(w).Encode(status) // a failed write to the client has no one to report to
}

// Guard keeps other web pages away from a handler on the user's machine. A page in the operator's
// browser can send requests to a local address; without this it could deploy
// code and spend gas with the node's account.
//
//   - A node on a loopback address answers only to a loopback host name, so a
//     foreign name pointed at 127.0.0.1 (DNS rebinding) is refused. A name that
//     ends in .localhost is this computer too, and nobody can own one.
//   - A request that changes something must come from the node's own pages:
//     an Origin that is not this host, or a browser saying "cross-site", is refused.
func Guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host := r.Host
		if h, _, err := net.SplitHostPort(r.Host); err == nil {
			host = h
		}
		host = strings.ToLower(host)
		if local, ok := r.Context().Value(http.LocalAddrContextKey).(*net.TCPAddr); ok && local.IP.IsLoopback() {
			if ip := net.ParseIP(host); host != "localhost" && !strings.HasSuffix(host, ".localhost") && (ip == nil || !ip.IsLoopback()) {
				http.Error(w, "this node listens on a local address and answers only to localhost", http.StatusForbidden)
				return
			}
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			origin := r.Header.Get("Origin")
			if u, err := url.Parse(origin); origin != "" && (err != nil || u.Host != r.Host) || r.Header.Get("Sec-Fetch-Site") == "cross-site" {
				http.Error(w, "writes from another site are refused", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// serveApp answers a request for the app: from the site, or from its code.
type sqlBody struct {
	SQL  string          `json:"sql"`
	Args json.RawMessage `json:"args"`
}

// readSQL reads the JSON body of a SQL request, or answers 400.
func readSQL(w http.ResponseWriter, r *http.Request) (sqlBody, bool) {
	var req sqlBody
	// The SQL and its arguments must fit one log entry with room for framing.
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, state.MaxValue-64)).Decode(&req)
	if err != nil || req.SQL == "" {
		http.Error(w, `send JSON like {"sql":"SELECT ...","args":[]}, below `+strconv.Itoa(state.MaxValue-64)+" bytes", http.StatusBadRequest)
		return req, false
	}
	return req, true
}

func jsonAnswer(w http.ResponseWriter, v []byte) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(v) // nothing to do when the client went away
}

func (n *Node) serveApp(w http.ResponseWriter, r *http.Request) {
	target := r.URL.RequestURI()
	headers, fits := requestHeaders(r)
	tooLarge := func() {
		http.Error(w, "the headers of the request are larger than "+strconv.Itoa(state.MaxHeaders)+" bytes", http.StatusRequestHeaderFieldsTooLarge)
	}
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		if !fits {
			tooLarge()
			return
		}
		n.write(w, r, func(body []byte) []byte {
			payload := append([]byte(r.Method+" "+target+"\n"), body...)
			if len(payload) > state.MaxValue {
				return nil
			}
			return state.EncodeCall(payload, headers)
		}, appAnswer)
		return
	}
	path := strings.TrimPrefix(r.URL.Path, "/")
	var parts [][]byte
	var out []byte
	var ctype string
	var found bool
	var err error
	n.View(func(m *state.Machine) {
		candidates := []string{"index.html"}
		if strings.HasPrefix(path, ObjectPrefix) {
			candidates = nil // an object is asked for through the S3 API, never as a page of the site
		} else if path != "" {
			candidates = []string{path, strings.TrimSuffix(path, "/") + "/index.html"}
		}
		for _, p := range candidates {
			if parts, ctype, found = m.SiteData(p); found {
				return
			}
		}
	})
	if !found && fits { // a file of the site is served whatever the headers; only the app is given them
		if busy := n.Ask(r.Context(), func(m *state.Machine) {
			out, err = m.Query([]byte(http.MethodGet+" "+target+"\n"), headers, n.Now())
		}); busy != nil {
			http.Error(w, busy.Error(), http.StatusServiceUnavailable)
			return
		}
	}
	switch {
	case !found && !fits:
		tooLarge()
	case found:
		w.Header().Set("Content-Type", ctype)
		w.Header().Set("X-Content-Type-Options", "nosniff")
		for _, part := range parts {
			if _, err := w.Write(part); err != nil {
				return // the client went
			}
		}
	case errors.Is(err, state.ErrNoApp):
		http.NotFound(w, r)
	case err != nil:
		appError(w, err)
	default:
		appAnswer(w, out)
	}
}

// onlyReads reports whether a request to the services changes nothing,
// whatever is in it. What is not known to be so changes something.
func onlyReads(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		return true
	case http.MethodPost:
		return r.URL.Path == "/_serv/sql/query"
	}
	return false
}

// gate serves the app while the node may: see refused; takesOut says which
// requests are the owner's who takes the data out. The status of the node is
// always served: it is how one sees why the app is not.
func (n *Node) gate(next http.Handler, takesOut func(*http.Request) bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if why, code := n.refused(takesOut(r)); why != "" && r.URL.Path != "/_serv/status" {
			http.Error(w, why, code)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// refused says why the node does not serve its app now, and the HTTP status
// that says so; nothing while it serves. It does not when what it read does
// not hash to the head of the chain, when the rent was never paid or its
// grace is over, and while it reads an app anew that it had let go of.
//
// takesOut is served after the grace too, until the node lets go of its copy.
// It is a question that only reads, at a local address of the node, and never
// one of a visitor.
func (n *Node) refused(takesOut bool) (why string, code int) {
	if n.diverged.Load() {
		return "the log this node read is not the one on the chain; it serves this app again when it is started anew", http.StatusServiceUnavailable
	}
	if until, stage, asked := n.rentNow(); asked && !stage.served() && !(takesOut && stage.readable()) {
		return unpaid(until), http.StatusPaymentRequired
	}
	if n.released.Load() || n.returning.Load() {
		return "the rent of this app is paid again; this node reads the app from the chain, and serves it when it is done", http.StatusServiceUnavailable
	}
	return "", 0
}

// unpaid says that the rent ran out, for whoever asked.
func unpaid(until uint64) string {
	if until == 0 {
		return "the rent of this app was never paid; its owner pays it with: serv rent pay"
	}
	return "the rent of this app ran out at " + inUTC(until) + "; its owner pays it with: serv rent pay"
}

// passedOn are the headers of a request an app is given. The list is short
// on purpose: a request that changes something is written to the log with
// its headers, for every reader of the app and for good.
var passedOn = []string{"Accept", "Authorization", "Content-Type", "Cookie", "If-None-Match", "Origin", "X-Csrf-Token", "X-Requested-With"}

// requestHeaders returns the headers the app is given, in the form of
// state.ValidHeaders: lower-case names in a fixed order, a header sent
// more than once joined into one line. It reports false when they are too
// many bytes.
func requestHeaders(r *http.Request) ([]byte, bool) {
	var b []byte
	add := func(name, value string) {
		if value == "" || strings.ContainsFunc(value, func(c rune) bool { return c < ' ' || c == 0x7f }) {
			return
		}
		b = append(b, strings.ToLower(name)+": "+value+"\n"...)
	}
	add("host", r.Host)
	for _, name := range passedOn {
		separator := ", "
		if name == "Cookie" {
			separator = "; "
		}
		add(name, strings.Join(r.Header.Values(name), separator))
	}
	return b, len(b) <= state.MaxHeaders
}

// notFromApp are headers an app cannot set: they describe the connection,
// which is the node's, or they bind the browser for the whole address of
// the node and for longer than this answer. The time of a file in serv is
// made of its content (internal/rv): a browser that is told it as
// Last-Modified would keep the file for a tenth of an age that means nothing.
var notFromApp = map[string]bool{
	"alt-svc": true, "clear-site-data": true, "service-worker-allowed": true, "strict-transport-security": true,
	"connection": true, "content-length": true, "date": true, "keep-alive": true, "proxy-authenticate": true,
	"proxy-authorization": true, "te": true, "trailer": true, "transfer-encoding": true, "upgrade": true,
	"x-content-type-options": true, "last-modified": true,
}

// appAnswer writes what the app answered. There are two forms. The short
// one starts with a line "<status> <content type>". The full one starts
// with a line "<status>", then header lines "name: value", then an empty
// line. The body follows. Anything else is sent as it is.
func appAnswer(w http.ResponseWriter, out []byte) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	head, body, ok := bytes.Cut(out, []byte("\n"))
	status, err := strconv.Atoi(string(head[:min(3, len(head))]))
	switch {
	case !ok || len(head) < 3 || err != nil || status < 200 || status > 599:
	case len(head) > 4 && head[3] == ' ':
		w.Header().Set("Content-Type", string(head[4:]))
		w.WriteHeader(status)
		_, _ = w.Write(body)
		return
	case len(head) == 3:
		lines, rest, found := bytes.Cut(body, []byte("\n\n"))
		if bytes.HasPrefix(body, []byte("\n")) { // no header lines at all
			lines, rest, found = nil, body[1:], true
		}
		if !found || len(lines) > 0 && !state.ValidHeaders(append(bytes.Clone(lines), '\n')) {
			break // not the full form after all: bytes that happen to start with a number are sent as they are
		}
		for line := range bytes.SplitSeq(lines, []byte("\n")) {
			name, value, ok := strings.Cut(string(line), ": ")
			switch {
			case !ok || notFromApp[name]:
			case name == "content-type":
				w.Header().Set(name, value) // one, the last
			case name == "set-cookie" && strings.Contains(strings.ToLower(value), "domain="):
				// a cookie for other addresses than this one is not the app's to set
			default:
				w.Header().Add(name, value)
			}
		}
		if w.Header().Get("Content-Type") == "" {
			w.Header().Set("Content-Type", "application/octet-stream")
		}
		w.WriteHeader(status)
		_, _ = w.Write(rest)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(out)
}

// answeredWith is the status a client gets for what an app answered.
func answeredWith(out []byte) int {
	w := &statusOnly{header: http.Header{}}
	appAnswer(w, out)
	return w.status
}

// statusOnly is an http.ResponseWriter that keeps the status alone.
type statusOnly struct {
	header http.Header
	status int
}

func (w *statusOnly) Header() http.Header { return w.header }

func (w *statusOnly) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *statusOnly) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK) // when none was given before
	return len(b), nil
}

// unknownOutcome is what a client is told of a write whose outcome is not known. The
// error itself may hold the address of the chain's node: it goes to the log.
const unknownOutcome = "the write was sent to the chain and may still count: look for what it does before you send it again"

func plain(w http.ResponseWriter, v []byte) { _, _ = w.Write(v) }

func appError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, state.ErrNoApp):
		http.Error(w, "no app is deployed", http.StatusNotFound)
	case errors.Is(err, state.ErrAppFailed):
		slog.Warn("app failed", "err", err)
		http.Error(w, "the app failed; nothing was changed", http.StatusUnprocessableEntity)
	default:
		http.Error(w, err.Error(), http.StatusBadRequest)
	}
}

func reply(w http.ResponseWriter, v []byte, ok bool) {
	if !ok {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	_, _ = w.Write(v)
}

// write reads the request body, sends the entry encode builds from it, and
// hands what the entry gave back to answer.
func (n *Node) write(w http.ResponseWriter, r *http.Request, encode func(body []byte) []byte, answer func(http.ResponseWriter, []byte)) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, state.MaxValue))
	if err != nil {
		http.Error(w, "body is larger than "+strconv.Itoa(state.MaxValue)+" bytes", http.StatusRequestEntityTooLarge)
		return
	}
	entry := encode(body)
	if entry == nil {
		http.Error(w, "request is larger than "+strconv.Itoa(state.MaxValue)+" bytes", http.StatusRequestEntityTooLarge)
		return
	}
	n.commit(w, r, entry, answer)
}

// commit writes one entry to the log and answers with what it gave back.
func (n *Node) commit(w http.ResponseWriter, r *http.Request, entry []byte, answer func(http.ResponseWriter, []byte)) {
	res, err := n.writeAsked(w, r, entry)
	switch {
	case errors.Is(err, state.ErrBadEntry), errors.Is(err, state.ErrNoApp), errors.Is(err, state.ErrAppFailed), errors.Is(err, state.ErrSQL):
		appError(w, err)
	case errors.Is(err, chain.ErrSent):
		slog.Error("the outcome of a write is not known", "err", err)
		http.Error(w, unknownOutcome, http.StatusGatewayTimeout)
	case err != nil:
		slog.Error("write failed", "err", err)
		http.Error(w, "write failed", http.StatusBadGateway)
	case !res.Found:
		w.WriteHeader(http.StatusNoContent) // pop on an empty queue
	default:
		answer(w, res.Value)
	}
}
