package cgi

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// A program that listens on a port is started once and keeps what it has
// in memory from one request to the next.
func TestAServerStaysRunning(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, 1700000000, store)
	if r.now.server == nil {
		t.Fatal("the program was not taken for a server")
	}
	t.Logf("listening after %d steps, %d pages", r.now.server.m.Cycles, r.now.server.m.Pages())
	ask := func(r *Runner, store memory, query bool, payload string) string {
		t.Helper()
		out, err := r.Run(hash, code, state.Request{Time: 1_700_000_000, Payload: []byte(payload), Query: query}, store)
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		return string(out)
	}
	for i, want := range []string{"1\n", "2\n", "3\n"} {
		if got := ask(r, store, false, "POST /hit?name=n"+string(rune('a'+i))+"\n"); got != "200 text/plain; charset=utf-8\n"+want {
			t.Errorf("hit %d: %q", i+1, got)
		}
	}
	// A question sees what the server remembers, with the time of the request.
	want := "200 text/plain; charset=utf-8\n3 hits [na nb nc] at 2023-11-14T22:13:20Z\n"
	if got := ask(r, store, true, "GET /hits"); got != want {
		t.Errorf("hits: %q", got)
	}
	// A question changes nothing, however it is asked.
	before := r.now.server.m.Hash()
	ask(r, store, true, "POST /hit\n")
	if r.now.server.m.Hash() != before {
		t.Error("a question changed the server")
	}
	if got := ask(r, store, true, "GET /hits"); got != want {
		t.Errorf("after a question, hits: %q", got)
	}
	// A handler that sleeps is answered: the clock jumps.
	if got := ask(r, store, true, "GET /slow"); !strings.HasSuffix(got, "\ndone\n") {
		t.Errorf("slow: %q", got)
	}
	// What is not there is the server's own 404.
	if got := ask(r, store, true, "GET /none"); !strings.HasPrefix(got, "404") {
		t.Errorf("none: %q", got)
	}

	// A second node that sees the same requests has the same server.
	r2, store2 := &Runner{}, memory{}
	r2.Start(hash, code, 1700000000, store2)
	for i := range 3 {
		ask(r2, store2, false, "POST /hit?name=n"+string(rune('a'+i))+"\n")
	}
	if r.now.server.m.Hash() != r2.now.server.m.Hash() {
		t.Error("two nodes with the same requests have different servers")
	}
	if string(r.Process()) != string(r2.Process()) || len(r.Process()) != 32 {
		t.Error("the hash of the process differs or is missing")
	}
	// And one that was asked questions in between, too.
	ask(r2, store2, true, "GET /slow")
	ask(r, store, false, "POST /hit\n")
	ask(r2, store2, false, "POST /hit\n")
	if r.now.server.m.Hash() != r2.now.server.m.Hash() {
		t.Error("questions made two nodes differ")
	}
}

// A request that takes too long fails and leaves the server as it was.
func TestAServerSurvivesARequestThatFails(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, 1700000000, store)
	if r.now.server == nil {
		t.Fatal("the program was not taken for a server")
	}
	before := r.now.server.m.Hash()
	r.Limit = 1000
	if out, err := r.Run(hash, code, state.Request{Payload: []byte("POST /hit\n")}, store); err == nil {
		t.Fatalf("a request of 1000 steps was answered: %q", out)
	}
	if r.now.server.m.Hash() != before {
		t.Error("a failed request changed the server")
	}
	r.Limit = 0
	if out, err := r.Run(hash, code, state.Request{Payload: []byte("POST /hit\n")}, store); err != nil || !strings.HasSuffix(string(out), "\n1\n") {
		t.Errorf("after the failure: %q, %v", out, err)
	}
	// A request that fails after it changed what the server remembers.
	before = r.now.server.m.Hash()
	if out, err := r.Run(hash, code, state.Request{Payload: []byte("POST /stuck\n")}, store); err == nil {
		t.Fatalf("a request that never ends was answered: %q", out)
	}
	if r.now.server.m.Hash() != before || string(r.Process()) != string(before[:]) {
		t.Error("a request that failed after counting changed the server")
	}
	if out, _ := r.Run(hash, code, state.Request{Payload: []byte("GET /hits"), Query: true}, store); !strings.Contains(string(out), "1 hits") {
		t.Errorf("after the stuck request: %q", out)
	}
}

// A file a server writes is kept with a request that counts. The store here
// keeps every write; that a question's writes are dropped is the state's job.
func TestAServerWritesFiles(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, 1700000000, store)
	if len(store) != 0 {
		t.Fatalf("starting wrote %d values", len(store))
	}
	for _, payload := range []string{"POST /hit\n", "POST /hit\n", "POST /save\n"} {
		if _, err := r.Run(hash, code, state.Request{Payload: []byte(payload)}, store); err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
	}
	if got := string(store["file/hits.txt"]); got != "2\n" {
		t.Errorf("the file holds %q", got)
	}
}

// What a server writes before it listens is data of the app; what a
// program writes that ends instead is not.
func TestAServerWritesWhileItStarts(t *testing.T) {
	code := built(t, "./testdata/setup")
	m := state.Machine{Runner: &Runner{}}
	seq := uint64(0)
	apply := func(data []byte) (state.Result, error) {
		seq++
		return m.Apply(chain.Entry{Seq: seq, Time: 1700000000, Data: data})
	}
	deploy := func() {
		t.Helper()
		for _, e := range state.EncodeApp(code) {
			if _, err := apply(e); err != nil {
				t.Fatal(err)
			}
		}
	}
	deploy()
	deploy()
	if got, _ := m.KV(filePrefix + "data/starts"); string(got) != "2023\n2023\n" {
		t.Errorf("after two starts: %q", got)
	}
	if got, _ := m.KV(filePrefix + "data/open"); string(got) != "written" {
		t.Errorf("a file left open: %q", got)
	}
	if out, err := m.Query([]byte("GET /\n"), nil, 1700000000); err != nil || !strings.HasSuffix(string(out), "2023\n2023\n") {
		t.Errorf("the server reads %q, %v", out, err)
	}
	if _, err := apply(state.EncodeKVSet(filePrefix+"broken", []byte("x"))); err != nil {
		t.Fatal(err)
	}
	deploy()
	if got, _ := m.KV(filePrefix + "data/starts"); string(got) != "2023\n2023\n" {
		t.Errorf("after a start that failed: %q", got)
	}
}

// A server that starts without data and not with the data the app has is
// refused by a deploy, and the one before it goes on. A program that is
// started for every request ends with an error when there is none, and is
// deployed all the same.
func TestADeployTriesTheProgramOnTheData(t *testing.T) {
	ctx, ledger := t.Context(), &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}
	n := node.New(ledger, chain.AppID{5}, chain.Address{1}, &Runner{})
	n.SetCheck(Check)
	setup := built(t, "./testdata/setup")
	if _, err := n.Deploy(ctx, setup); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Write(ctx, state.EncodeKVSet(filePrefix+"broken", []byte("x"))); err != nil {
		t.Fatal(err)
	}
	before := n.Status()
	if _, err := n.Deploy(ctx, setup); err == nil || !strings.Contains(err.Error(), "ended with code 3") {
		t.Errorf("a program that ends with this data: %v", err)
	}
	if n.Status() != before {
		t.Error("the deploy that was refused wrote something")
	}
	var out []byte
	var err error
	n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /\n"), nil, 1_700_000_000) })
	if err != nil || !strings.HasSuffix(string(out), "2023\n") {
		t.Errorf("the program before answers %q, %v", out, err)
	}
	if _, err := n.Deploy(ctx, guestbook(t)); err != nil {
		t.Errorf("a program that is started for every request: %v", err)
	}
}

// A server may hold only so much memory.
func TestAServerHasAMemoryLimit(t *testing.T) {
	code := program(t, "counter-server")
	r := &Runner{Pages: 100}
	r.Start([32]byte{1}, code, 1700000000, memory{})
	if r.now.server != nil || r.Process() != nil {
		t.Error("a program above the limit was kept as a server")
	}
	if out, err := r.Run([32]byte{1}, code, state.Request{Payload: []byte("GET /hits")}, memory{}); err == nil || !strings.Contains(err.Error(), "needs more than 400 KiB") {
		t.Errorf("a request to it: %q, %v", out, err)
	}
}

// Code a runner was not told of is not started on the way.
func TestCodeThatWasNotStartedIsRefused(t *testing.T) {
	if out, err := (&Runner{}).Run([32]byte{1}, []byte("\x7fELF"), state.Request{Payload: []byte("GET /")}, memory{}); err == nil {
		t.Errorf("answered %q", out)
	}
}

func TestAnswersOfAServer(t *testing.T) {
	for name, c := range map[string]struct{ raw, want string }{
		"plain":             {"HTTP/1.0 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 2\r\n\r\nhi", "200 text/plain|hi"},
		"no length":         {"HTTP/1.1 404 Not Found\r\ncontent-type:  a/b \r\n\r\nall of it\r\n", "404 a/b|all of it\r\n"},
		"no reason":         {"HTTP/1.0 204\r\n\r\n", "204 |"},
		"no headers end":    {"HTTP/1.0 200 OK\r\nContent-Type: a/b\r\n", ""},
		"bare line feeds":   {"HTTP/1.0 200 OK\n\nbody", ""},
		"not HTTP":          {"HELLO 200 OK\r\n\r\n", ""},
		"HTTP/2":            {"HTTP/2.0 200 OK\r\n\r\n", ""},
		"status 100":        {"HTTP/1.1 100 Continue\r\n\r\n", ""},
		"status of four":    {"HTTP/1.0 2000 OK\r\n\r\n", ""},
		"status of words":   {"HTTP/1.0 abc OK\r\n\r\n", ""},
		"in pieces":         {"HTTP/1.1 200 OK\r\nTransfer-Encoding: chunked\r\n\r\n2\r\nhi\r\n0\r\n\r\n", ""},
		"short":             {"HTTP/1.0 200 OK\r\nContent-Length: 5\r\n\r\nhi", ""},
		"long":              {"HTTP/1.0 200 OK\r\nContent-Length: 1\r\n\r\nhi", ""},
		"two lengths":       {"HTTP/1.0 200 OK\r\nContent-Length: 2\r\ncontent-length: 2\r\n\r\nhi", ""},
		"two types":         {"HTTP/1.0 200 OK\r\nContent-Type: a/b\r\nContent-Type: c/d\r\n\r\n", ""},
		"a signed length":   {"HTTP/1.0 200 OK\r\nContent-Length: +2\r\n\r\nhi", ""},
		"a header no name":  {"HTTP/1.0 200 OK\r\n: x\r\n\r\n", ""},
		"a header no colon": {"HTTP/1.0 200 OK\r\nnonsense\r\n\r\n", ""},
		"a control byte":    {"HTTP/1.0 200 OK\r\nX: a\x00b\r\n\r\n", ""},
		"nothing":           {"", ""},
	} {
		status, kind, _, body, err := parseAnswer([]byte(c.raw))
		got := ""
		if err == nil {
			got = fmt.Sprintf("%d %s|%s", status, kind, body)
		}
		if got != c.want {
			t.Errorf("%s: %q (%v), want %q", name, got, err, c.want)
		}
	}
}

// A program that ends is still started for every request.
func TestAProgramThatEndsIsNotAServer(t *testing.T) {
	code := guestbook(t)
	r := &Runner{}
	r.Start([32]byte{2}, code, 1700000000, memory{})
	if r.now.server != nil {
		t.Error("a program that ends was taken for a server")
	}
}

// A node that starts later and reads the log from its beginning has the
// same server as the node that was there all along.
func TestANodeThatReplaysTheLogHasTheSameServer(t *testing.T) {
	code := program(t, "counter-server")
	ctx := context.Background()
	ledger, app := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, chain.AppID{7}
	first := node.New(ledger, app, chain.Address{1}, &Runner{})
	first.SetCheck(Check)
	if _, err := first.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		if _, err := first.Write(ctx, state.EncodeCall([]byte("POST /hit\n"), nil)); err != nil {
			t.Fatal(err)
		}
	}
	hits := func(n *node.Node) string {
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte("GET /hits"), nil, 1_700_000_000) })
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	asked := hits(first) // a question on one node only

	late := node.New(ledger, app, chain.Address{2}, &Runner{})

	late.SetCheck(Check)
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if first.Status().Root != late.Status().Root {
		t.Error("the node that replayed the log has another state root")
	}
	if got := hits(late); got != asked || !strings.Contains(got, "3 hits") {
		t.Errorf("the late node answers %q, the first %q", got, asked)
	}
	// A new deploy starts the program anew, on both.
	if _, err := late.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	if err := first.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if got := hits(first); !strings.Contains(got, "0 hits") || first.Status().Root != late.Status().Root {
		t.Errorf("after a deploy: %q, roots equal: %v", got, first.Status().Root == late.Status().Root)
	}
}

// A server is given the headers of the request, and its own headers reach
// the client: a cookie, and a place to go to.
func TestAServerSeesHeadersAndSetsThem(t *testing.T) {
	code := program(t, "counter-server")
	hash := [32]byte{1}
	r, store := &Runner{}, memory{}
	r.Start(hash, code, 1700000000, store)
	out, err := r.Run(hash, code, state.Request{Payload: []byte("GET /login?name=ana"), Headers: []byte("host: example.org\n"), Query: true}, store)
	if err != nil {
		t.Fatal(err)
	}
	head, _, _ := strings.Cut(string(out), "\n\n")
	for _, want := range []string{"303\n", "\nlocation: /me", "\nset-cookie: name=ana; Path=/; HttpOnly"} {
		if !strings.Contains(head+"\n", want) {
			t.Errorf("the answer lacks %q:\n%s", want, head)
		}
	}
	out, err = r.Run(hash, code, state.Request{Payload: []byte("GET /me"), Headers: []byte("host: example.org\ncookie: name=ana\n"), Query: true}, store)
	if err != nil || !strings.HasSuffix(string(out), "\nhello ana\n") {
		t.Errorf("with the cookie: %q, %v", out, err)
	}
	if out, _ := r.Run(hash, code, state.Request{Payload: []byte("GET /me"), Query: true}, store); !strings.HasPrefix(string(out), "401") {
		t.Errorf("without the cookie: %q", out)
	}
}

func TestFormsOfAnAnswer(t *testing.T) {
	short, err := form(200, "text/plain", nil, []byte("hi"))
	if err != nil || string(short) != "200 text/plain\nhi" {
		t.Errorf("short: %q, %v", short, err)
	}
	full, err := form(302, "", [][2]string{{"location", "/x"}, {"set-cookie", "a=b"}, {"set-cookie", "c=d"}}, []byte("hi"))
	if err != nil || string(full) != "302\ncontent-type: application/octet-stream\nlocation: /x\nset-cookie: a=b\nset-cookie: c=d\n\nhi" {
		t.Errorf("full: %q, %v", full, err)
	}
	for name, h := range map[string][2]string{
		"a name with a space":      {"x y", "v"},
		"a name in capitals":       {"Location", "/x"},
		"a value with a line":      {"location", "/x\nset-cookie: a=b"},
		"an empty name":            {"", "v"},
		"a value that is too long": {"x", strings.Repeat("v", state.MaxHeaders)},
	} {
		if out, err := form(200, "a/b", [][2]string{h}, nil); err == nil {
			t.Errorf("%s was accepted: %q", name, out)
		}
	}
}

// The whole way through a node: a client logs in, is sent on, and is known
// by its cookie; what the app must not set is not passed on.
func TestHeadersThroughANode(t *testing.T) {
	code := program(t, "counter-server")
	n := node.New(&chain.Mem{}, chain.AppID{9}, chain.Address{1}, &Runner{})
	n.SetCheck(Check)
	if _, err := n.Deploy(context.Background(), code); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	jar, _ := cookiejar.New(nil)
	client := &http.Client{Jar: jar}
	res, err := client.Get(srv.URL + "/login?name=budi") // follows the redirect to /me
	if err != nil {
		t.Fatal(err)
	}
	text, _ := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if res.StatusCode != 200 || string(text) != "hello budi\n" || res.Request.URL.Path != "/me" {
		t.Errorf("after the login: %d %q at %s", res.StatusCode, text, res.Request.URL.Path)
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" || len(res.Header.Values("X-Content-Type-Options")) != 1 {
		t.Errorf("nosniff: %v", res.Header.Values("X-Content-Type-Options"))
	}
	if res, err := http.Get(srv.URL + "/me"); err != nil || res.StatusCode != 401 {
		t.Errorf("without the cookie: %v, %v", res, err)
	}
}

// A request cannot say what the node says: who sent it, and when. Not
// through a node, and not in an entry written by hand.
func TestARequestCannotPoseAsAnotherSender(t *testing.T) {
	for name, headers := range map[string]string{
		"the sender":         "serv-sender: ffffffffffffffffffffffffffffffffffffffff\n",
		"the time":           "serv-time: 1\n",
		"a length":           "content-length: 0\n",
		"pieces":             "transfer-encoding: chunked\n",
		"the connection":     "connection: keep-alive\n",
		"a proxy":            "proxy: http://example.org\n",
		"a name twice":       "cookie: a=b\ncookie: c=d\n",
		"two hosts":          "accept: x\nhost: a\nhost: b\n",
		"a name of a hyphen": "-: x\n",
		"a space at the end": "accept: x \n",
		"a line end":         "accept: x\r\n",
	} {
		if state.ValidRequestHeaders([]byte(headers)) {
			t.Errorf("%s was let through", name)
		}
	}
	if !state.ValidRequestHeaders([]byte("host: example.org\ncookie: a=b; c=d\nauthorization: Bearer x\n")) || !state.ValidRequestHeaders(nil) {
		t.Error("ordinary headers were refused")
	}

	// An entry written by hand with such headers is a bad entry on every
	// node, and a node does not send one.
	code := program(t, "counter-server")
	ctx := context.Background()
	c := &chain.Mem{}
	n := node.New(c, chain.AppID{3}, chain.Address{1}, &Runner{})
	n.SetCheck(Check)
	if _, err := n.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	forged := state.EncodeCall([]byte("POST /hit\n"), []byte("serv-sender: ffffffffffffffffffffffffffffffffffffffff\n"))
	if _, err := n.Write(ctx, forged); !errors.Is(err, state.ErrBadEntry) {
		t.Errorf("a forged sender: %v", err)
	}
	if _, err := c.Append(ctx, chain.AppID{3}, chain.Address{1}, forged); err != nil {
		t.Fatal(err)
	}
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	var out []byte
	n.View(func(m *state.Machine) { out, _ = m.Query([]byte("GET /hits"), nil, 0) })
	if !strings.Contains(string(out), "0 hits") {
		t.Errorf("the forged request was run: %q", out)
	}
}
