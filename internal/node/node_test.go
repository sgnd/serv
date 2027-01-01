package node

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

var app = chain.AppID{1}

// Two nodes that write to one log, and a third that only replays it, must
// hold the same state: that is what lets any node replace any other.
func TestNodesOnOneLogAgree(t *testing.T) {
	ctx := context.Background()
	now := uint64(1000)
	c := &chain.Mem{Now: func() uint64 { now++; return now }} // so that what is cached runs out
	a, b := New(c, app, chain.Address{0xa}, nil), New(c, app, chain.Address{0xb}, nil)
	rng := rand.New(rand.NewPCG(1, 2))
	for i := range 500 {
		n := a
		if rng.IntN(2) == 0 {
			n = b
		}
		key := fmt.Sprintf("k%d", rng.IntN(20))
		var data []byte
		switch rng.IntN(7) {
		case 0:
			data = state.EncodeKVSet(key, []byte{byte(i)})
		case 1:
			data = state.EncodeKVDel(key)
		case 2:
			data = state.EncodeCacheSet(key, []byte{byte(i)}, uint64(rng.IntN(50)))
		case 3:
			data = state.EncodeQueuePush("q", []byte{byte(i)})
		case 4:
			data = state.EncodeQueuePop("q")
		case 5:
			data = state.EncodeBlobPut([]byte{byte(i % 5)})
		case 6: // garbage is part of a real log; a node does not send it, others may
			if _, err := c.Append(ctx, app, n.sender, []byte{200, byte(i)}); err != nil {
				t.Fatalf("Append %d: %v", i, err)
			}
			continue
		}
		if _, err := n.Write(ctx, data); err != nil && !errors.Is(err, state.ErrBadEntry) {
			t.Fatalf("Write %d: %v", i, err)
		}
	}
	fresh := New(c, app, chain.Address{}, nil)
	for name, n := range map[string]*Node{"a": a, "b": b, "fresh": fresh} {
		if err := n.Sync(ctx); err != nil {
			t.Fatalf("Sync %s: %v", name, err)
		}
	}
	want := a.Status()
	if want.Applied != 500 {
		t.Fatalf("applied = %d, want 500", want.Applied)
	}
	if got := b.Status(); got != want {
		t.Fatalf("node b = %+v, node a = %+v", got, want)
	}
	if got := fresh.Status(); got != want {
		t.Fatalf("fresh node = %+v, node a = %+v", got, want)
	}
}

// tampered serves a log whose entry 1 was changed after the chain hashed it.
type tampered struct{ chain.Chain }

func (c tampered) Read(ctx context.Context, id chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	entries, err := c.Chain.Read(ctx, id, from, limit)
	for i := range entries {
		if entries[i].Seq == 1 {
			entries[i].Data = state.EncodeKVSet("a", []byte("forged"))
		}
	}
	return entries, err
}

func TestSyncRejectsATamperedLog(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{}
	w := New(c, app, chain.Address{}, nil)
	for _, v := range []string{"1", "2", "3"} {
		if _, err := w.Write(ctx, state.EncodeKVSet("a", []byte(v))); err != nil {
			t.Fatal(err)
		}
	}
	if err := New(tampered{c}, app, chain.Address{}, nil).Sync(ctx); !errors.Is(err, ErrDiverged) {
		t.Fatalf("Sync error = %v, want ErrDiverged", err)
	}
}

// A node whose log does not hash to the head of the chain serves nothing of
// the state it built from it, to no client, and writes nothing more.
func TestANodeThatDivergedServesNothing(t *testing.T) {
	ctx := t.Context()
	c := &chain.Mem{}
	w := New(c, app, chain.Address{}, nil)
	for _, v := range []string{"1", "2", "3"} {
		if _, err := w.Write(ctx, state.EncodeKVSet("a", []byte(v))); err != nil {
			t.Fatal(err)
		}
	}
	n := New(tampered{c}, app, chain.Address{}, nil)
	if err := n.Sync(ctx); !errors.Is(err, ErrDiverged) {
		t.Fatalf("Sync error = %v, want ErrDiverged", err)
	}
	for name, h := range map[string]http.Handler{"visitors": n.Handler(), "services": n.Services()} {
		for _, path := range []string{"/", "/_serv/kv/a"} {
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("%s: GET %s = %d %q, want 503", name, path, rec.Code, rec.Body.String())
			}
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/_serv/status", nil))
		if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"diverged":true`) {
			t.Errorf("%s: the status = %d %q; want 200 that says it diverged", name, rec.Code, rec.Body.String())
		}
	}
	if (served{n, ctx, ctx}).Unpaid() == "" {
		t.Error("Redis and Postgres clients are served")
	}
	before, _, _ := c.Head(ctx, app)
	if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte("4"))); !errors.Is(err, ErrDiverged) {
		t.Errorf("a write: %v, want ErrDiverged", err)
	}
	if after, _, _ := c.Head(ctx, app); after != before {
		t.Error("it wrote to the chain")
	}
}

// A chain that counts fewer entries than it did before does not take the
// node back, and the node says so once while it lasts.
func TestAChainThatCountsFewerIsSaidOnce(t *testing.T) {
	out := logged(t)
	ctx := t.Context()
	c := &blind{Chain: &chain.Mem{}}
	n := New(c, app, chain.Address{1}, nil)
	for _, v := range []string{"1", "2"} {
		if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte(v))); err != nil {
			t.Fatal(err)
		}
	}
	c.fewer = 1
	for range 2 {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if got := strings.Count(out.String(), "counts fewer entries"); got != 1 {
		t.Errorf("said %d times, want once:\n%s", got, out)
	}
	if n.Status().Applied != 2 {
		t.Errorf("the node is at %d entries, want 2", n.Status().Applied)
	}
}

// behind answers Head, the first two times after an entry was appended, as
// nodes of a chain that agree do while one of them is a block behind the
// one that took the entry: without that entry.
type behind struct {
	*chain.Mem
	mu  sync.Mutex
	lag int
}

func (b *behind) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	e, err := b.Mem.Append(ctx, id, sender, data)
	b.mu.Lock()
	b.lag = 2
	b.mu.Unlock()
	return e, err
}

func (b *behind) Head(ctx context.Context, id chain.AppID) (uint64, chain.Hash, error) {
	b.mu.Lock()
	lag := b.lag > 0
	if lag {
		b.lag--
	}
	b.mu.Unlock()
	count, head, err := b.Mem.Head(ctx, id)
	if !lag || err != nil || count == 0 {
		return count, head, err
	}
	entries, err := b.Mem.Read(ctx, id, 0, int(count-1))
	head = chain.Hash{}
	for _, e := range entries {
		head = chain.Link(head, e)
	}
	return count - 1, head, err
}

// A write waits until the head counts its entry, and answers with what the
// entry gave back: the entry is on the chain, and paid for.
func TestAWriteWaitsForTheHeadThatCountsIt(t *testing.T) {
	n := New(&behind{Mem: &chain.Mem{}}, app, chain.Address{1}, nil)
	for i := range 3 {
		data := []byte{byte(i)}
		res, err := n.Write(t.Context(), state.EncodeBlobPut(data))
		if sum := sha256.Sum256(data); err != nil || !bytes.Equal(res.Value, sum[:]) {
			t.Fatalf("write %d: %x, %v", i, res.Value, err)
		}
	}
}

// meanwhile answers Head the first time with what the chain held, after then
// ran: as when other rounds of the node go on between that answer and the
// write. The entries from seq from on are not those the chain hashed.
type meanwhile struct {
	chain.Chain
	then  func()
	asked bool
	from  uint64
}

func (m *meanwhile) Head(ctx context.Context, id chain.AppID) (uint64, chain.Hash, error) {
	count, head, err := m.Chain.Head(ctx, id)
	if !m.asked {
		m.asked = true
		m.then()
	}
	return count, head, err
}

func (m *meanwhile) Read(ctx context.Context, id chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	entries, err := m.Chain.Read(ctx, id, from, limit)
	for i := range entries {
		if entries[i].Seq >= m.from {
			entries[i].Data = state.EncodeKVSet("a", []byte("other"))
		}
	}
	return entries, err
}

// A write that began before another round found that the log does not
// match is not sent.
func TestNothingIsSentOnceTheLogDidNotMatch(t *testing.T) {
	ctx := t.Context()
	mem := &chain.Mem{}
	w := New(mem, app, chain.Address{1}, nil)
	for _, v := range []string{"1", "2"} {
		if _, err := w.Write(ctx, state.EncodeKVSet("a", []byte(v))); err != nil {
			t.Fatal(err)
		}
	}
	c := &meanwhile{Chain: mem, from: 2}
	n := New(c, app, chain.Address{2}, nil)
	c.then = func() {
		if err := n.Sync(ctx); err != nil { // entries 0 and 1 are the chain's
			t.Error(err)
		}
		if _, err := w.Write(ctx, state.EncodeKVSet("a", []byte("3"))); err != nil {
			t.Error(err)
		}
		if err := n.Sync(ctx); !errors.Is(err, ErrDiverged) {
			t.Errorf("the round after: %v, want ErrDiverged", err)
		}
	}
	if _, err := n.Write(ctx, state.EncodeKVSet("b", []byte("x"))); !errors.Is(err, ErrDiverged) {
		t.Errorf("the write: %v, want ErrDiverged", err)
	}
	if count, _, _ := mem.Head(ctx, app); count != 3 {
		t.Errorf("%d entries on the chain, want 3: it wrote", count)
	}
}

// unsure is a chain that takes entries and does not say so.
type unsure struct{ chain.Chain }

func (u unsure) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	if _, err := u.Chain.Append(ctx, id, sender, data); err != nil {
		return chain.Entry{}, err
	}
	return chain.Entry{}, fmt.Errorf("https://secret.example: %w", chain.ErrSent)
}

// A write whose outcome is not known is not called a failure to any client:
// who sends it again may have it twice.
func TestAnOutcomeThatIsNotKnown(t *testing.T) {
	logged(t)
	c := unsure{&chain.Mem{}}
	n := New(c, app, chain.Address{1}, nil)
	srv := httptest.NewServer(n.Services())
	t.Cleanup(srv.Close)
	for _, path := range []string{"/_serv/kv/a", "/_serv/s3/bucket/a"} {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+path, strings.NewReader("v"))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		said, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil || resp.StatusCode != http.StatusGatewayTimeout || !strings.Contains(string(said), "may still count") || strings.Contains(string(said), "secret") {
			t.Errorf("PUT %s: %d %q, %v; want %d that says it may still count, without the address", path, resp.StatusCode, said, err, http.StatusGatewayTimeout)
		}
	}
	_, _, do := redisServerOn(t, c)
	if said := do("SET", "a", "v"); !strings.Contains(said, "may still count") || strings.Contains(said, "failed") {
		t.Errorf("SET: %q; want that it may still count", said)
	}
	_, addr := pgServerOn(t, c)
	p := pgDial(t, addr)
	if said := p.query("CREATE TABLE t (a)"); !strings.Contains(said, "08007") || strings.Contains(said, "failed") {
		t.Errorf("CREATE TABLE: %q; want the code 08007", said)
	}
}

// moving is a chain that moves to another branch at the first reads.
type moving struct {
	chain.Chain
	moves int
}

func (m *moving) Read(ctx context.Context, id chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if m.moves > 0 {
		m.moves--
		return nil, chain.ErrMoved
	}
	return m.Chain.Read(ctx, id, from, limit)
}

// A sync outlasts a chain that moves to another branch while it reads: a node
// that starts would end with it. One that never stops moving ends it.
func TestASyncOutlastsAChainThatMoves(t *testing.T) {
	mem := &chain.Mem{}
	if _, err := New(mem, app, chain.Address{1}, nil).Write(t.Context(), state.EncodeKVSet("a", []byte("v"))); err != nil {
		t.Fatal(err)
	}
	n := New(&moving{mem, 3}, app, chain.Address{2}, nil)
	if err := n.Sync(t.Context()); err != nil || n.Status().Applied != 1 {
		t.Errorf("sync: %v, %d entries applied; want 1", err, n.Status().Applied)
	}
	if err := New(&moving{mem, 1000}, app, chain.Address{2}, nil).Sync(t.Context()); !errors.Is(err, chain.ErrMoved) {
		t.Errorf("a chain that never stops moving: %v, want ErrMoved", err)
	}
}

// sending counts the entries sent to the chain.
type sending struct {
	chain.Chain
	sent int
}

func (c *sending) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	c.sent++
	return c.Chain.Append(ctx, id, sender, data)
}

// An entry that does nothing on any node is not sent: it would be paid for.
func TestNothingIsSentThatDoesNothing(t *testing.T) {
	ctx := t.Context()
	c := &sending{Chain: &chain.Mem{}}
	n := New(c, app, chain.Address{1}, nil)
	for name, data := range map[string][]byte{
		"a key too long":        state.EncodeKVSet(strings.Repeat("k", state.MaxKey+1), []byte("v")),
		"an unknown operation":  {250, 1, 2},
		"cut short":             state.EncodeKVSet("a", []byte("value"))[:5],
		"a call without an app": state.EncodeCall([]byte("POST /\n"), nil),
	} {
		if _, err := n.Write(ctx, data); !errors.Is(err, state.ErrBadEntry) && !errors.Is(err, state.ErrNoApp) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if c.sent != 0 {
		t.Errorf("%d entries were sent that do nothing", c.sent)
	}
	if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte("v"))); err != nil || c.sent != 1 {
		t.Errorf("a good entry: %v, %d sent", err, c.sent)
	}
}

func TestHTTP(t *testing.T) {
	srv := httptest.NewServer(New(&chain.Mem{}, app, chain.Address{}, nil).Services())
	t.Cleanup(srv.Close)
	do := func(method, path, body string) (int, string) {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	steps := []struct {
		method, path, body string
		code               int
		want               string
	}{
		{"GET", "/_serv/kv/user", "", 404, "not found"},
		{"PUT", "/_serv/kv/user", "guest", 200, ""},
		{"GET", "/_serv/kv/user", "", 200, "guest"},
		{"DELETE", "/_serv/kv/user", "", 200, ""},
		{"GET", "/_serv/kv/user", "", 404, "not found"},
		{"PUT", "/_serv/cache/session?ttl=60", "tok", 200, ""},
		{"GET", "/_serv/cache/session", "", 200, "tok"},
		{"PUT", "/_serv/cache/session", "tok", 400, "ttl must be a number of seconds above 0"},
		{"POST", "/_serv/queue/mail", "hello", 200, ""},
		{"GET", "/_serv/queue/mail", "", 200, "1"},
		{"POST", "/_serv/queue/mail/pop", "", 200, "hello"},
		{"POST", "/_serv/queue/mail/pop", "", 204, ""},
		{"POST", "/_serv/blob", "file", 200, "3b9c358f36f0a31b6ad3e14f309c7cf198ac9246e8316f9ce543d5b19ac02b80"},
		{"GET", "/_serv/blob/3b9c358f36f0a31b6ad3e14f309c7cf198ac9246e8316f9ce543d5b19ac02b80", "", 200, "file"},
		{"GET", "/_serv/blob/zz", "", 400, "blob address must be 64 hex characters"},
		{"PUT", "/_serv/kv/big", strings.Repeat("x", state.MaxValue+1), 413, fmt.Sprintf("body is larger than %d bytes", state.MaxValue)},
	}
	for _, s := range steps {
		code, got := do(s.method, s.path, s.body)
		if code != s.code || got != s.want {
			t.Fatalf("%s %s = %d %q; want %d %q", s.method, s.path, code, got, s.code, s.want)
		}
	}
	// The site: files are blobs in the log; a second deploy writes nothing.
	n := New(&chain.Mem{}, app, chain.Address{}, nil)
	site := httptest.NewServer(n.Handler())
	t.Cleanup(site.Close)
	large := strings.Repeat("0123456789abcdef", 8192) // 128 KiB, three parts
	files := map[string]File{
		"index.html":      {ContentType: "text/html; charset=utf-8", Data: []byte("<h1>home</h1>")},
		"docs/index.html": {ContentType: "text/html; charset=utf-8", Data: []byte("docs")},
		"big.txt":         {ContentType: "text/plain", Data: []byte(large)},
		"old.txt":         {ContentType: "text/plain", Data: []byte("old")},
	}
	if w, err := n.DeploySite(context.Background(), files); err != nil || w != 9 {
		t.Fatalf("DeploySite wrote %d entries, %v; want 9 (5 blobs, as two parts of big.txt are equal, and 4 files)", w, err)
	}
	delete(files, "old.txt")
	if w, err := n.DeploySite(context.Background(), files); err != nil || w != 1 {
		t.Fatalf("second DeploySite wrote %d entries, %v; want 1 (old.txt removed)", w, err)
	}
	get := func(path string) (int, string, string) {
		t.Helper()
		resp, err := site.Client().Get(site.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, resp.Header.Get("Content-Type"), string(b)
	}
	for path, want := range map[string]string{"/": "<h1>home</h1>", "/index.html": "<h1>home</h1>", "/docs": "docs", "/docs/": "docs", "/big.txt": large} {
		if code, _, got := get(path); code != 200 || got != want {
			t.Errorf("GET %s = %d, %d bytes; want 200, %d bytes", path, code, len(got), len(want))
		}
	}
	if _, ctype, _ := get("/"); ctype != "text/html; charset=utf-8" {
		t.Errorf("content type of / = %q", ctype)
	}
	for _, path := range []string{"/old.txt", "/missing", "/_serv/nothing"} {
		if code, _, _ := get(path); code != 404 {
			t.Errorf("GET %s = %d, want 404", path, code)
		}
	}

	// Requests another web page could send from the operator's browser.
	hostile := func(method, host string, header ...string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(context.Background(), method, srv.URL+"/_serv/kv/user", strings.NewReader("x"))
		if err != nil {
			t.Fatal(err)
		}
		if host != "" {
			req.Host = host
		}
		for i := 0; i+1 < len(header); i += 2 {
			req.Header.Set(header[i], header[i+1])
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	own := strings.TrimPrefix(srv.URL, "http://")
	for name, got := range map[string]int{
		"write with a foreign Origin":        hostile("PUT", "", "Origin", "https://evil.example"),
		"write marked cross-site":            hostile("PUT", "", "Sec-Fetch-Site", "cross-site"),
		"read through a rebound DNS name":    hostile("GET", "evil.example:80"),
		"read through localhost.evil":        hostile("GET", "localhost.evil.example"),
		"write from the page of another app": hostile("PUT", "two.localhost:80", "Origin", "http://one.localhost:80"),
	} {
		if got != http.StatusForbidden {
			t.Errorf("%s = %d, want 403", name, got)
		}
	}
	if got := hostile("PUT", "", "Origin", "http://"+own, "Sec-Fetch-Site", "same-origin"); got != http.StatusOK {
		t.Errorf("write from the node's own page = %d, want 200", got)
	}

	if got := hostile("PUT", "one.localhost:80", "Origin", "http://one.localhost:80"); got != http.StatusOK {
		t.Errorf("write at the name of an app on this computer = %d, want 200", got)
	}

	if code, got := do("GET", "/_serv/status", ""); code != 200 || !strings.Contains(got, `"applied":9`) {
		t.Fatalf("GET /status = %d %s; want 9 applied entries", code, got)
	}
}

// module is a WebAssembly module with one function, of no parameters and no
// results, exported as serv_call, whose body has the locals and the code
// given.
func module(code ...byte) []byte { return withLocals(nil, code...) }

// withLocals is module with locals, given as the code section declares them.
func withLocals(locals []byte, code ...byte) []byte {
	if locals == nil {
		locals = []byte{0}
	}
	body := append(append(slices.Clone(locals), code...), 0x0b)
	section := append(binary.AppendUvarint([]byte{1}, uint64(len(body))), body...) // the unsigned LEB128 of WebAssembly
	m := []byte("\x00asm\x01\x00\x00\x00\x01\x04\x01\x60\x00\x00\x03\x02\x01\x00\x07\x0d\x01\x09serv_call\x00\x00\x0a")
	return append(binary.AppendUvarint(m, uint64(len(section))), section...)
}

// Code a node's check refuses, and what the refusal names.
var refusedCode = []struct {
	name, reason string
	code         []byte
}{
	{"SIMD", "SIMD", module(append(append([]byte{0xfd, 0x0c}, make([]byte, 16)...), 0x1a)...)}, // v128.const 0; drop
	{"not WebAssembly", "not a valid WebAssembly module", []byte("an app, honestly")},
	{"types that are wrong", "not a valid WebAssembly module", module(0x6a)}, // i32.add of nothing
	{"a compile that would take too long", "would take too long to compile", loopsThatRead(200, 200)},
	{"no code", "app code must be 1 to", nil},
}

// loopsThatRead is a module of loops loops in each other; the innermost reads
// each of its locals i64 locals. wazero's compiler would make more joins for
// it than the limit lets a module of its size make.
func loopsThatRead(loops, locals int) []byte {
	var code []byte
	code = append(code, bytes.Repeat([]byte{0x03, 0x40}, loops)...)
	for i := range locals {
		code = append(binary.AppendUvarint(append(code, 0x20), uint64(i)), 0x1a) // local.get i; drop
	}
	code = append(code, bytes.Repeat([]byte{0x0b}, loops)...)
	return withLocals(append(binary.AppendUvarint([]byte{1}, uint64(locals)), 0x7e), code...)
}

// anyCode is the check of a node whose code no runtime of serv runs: a
// stand-in runner, or a test of how code is written to the log.
func anyCode([]byte) error { return nil }

// written is how many entries the log of app holds.
func written(t *testing.T, c *chain.Mem) int {
	t.Helper()
	entries, err := c.Read(t.Context(), app, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	return len(entries)
}

// Deploy checks the code before it writes any of it: code no node can run
// would stay on the chain for good. A node that was given no check deploys
// nothing.
func TestDeployChecksTheCode(t *testing.T) {
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			ch := &chain.Mem{}
			n := New(ch, app, chain.Address{}, nil)
			n.SetCheck(wasm.Check)
			if _, err := n.Deploy(t.Context(), c.code); err == nil || !strings.Contains(err.Error(), c.reason) {
				t.Errorf("Deploy does not refuse the code for %q: %v", c.reason, err)
			}
			if got := written(t, ch); got != 0 {
				t.Errorf("%d entries written for code that was refused", got)
			}
		})
	}
	t.Run("no check", func(t *testing.T) {
		ch := &chain.Mem{}
		if _, err := New(ch, app, chain.Address{}, nil).Deploy(t.Context(), module()); err == nil {
			t.Error("a node without a check deploys code")
		}
		if got := written(t, ch); got != 0 {
			t.Errorf("%d entries written by a node without a check", got)
		}
	})
	t.Run("a module it takes", func(t *testing.T) {
		ch := &chain.Mem{}
		n := New(ch, app, chain.Address{}, nil)
		n.SetCheck(wasm.Check)
		code := module()
		sum, err := n.Deploy(t.Context(), code)
		if err != nil || sum != sha256.Sum256(code) {
			t.Fatalf("Deploy = %x, %v; want the hash of the code given", sum, err)
		}
		if hash, ok := n.AppHash(); !ok || hash != sha256.Sum256(code) {
			t.Errorf("the app runs code of hash %x, not the code given", hash)
		}
	})
}

// wanting is a runner whose code starts only with the data it wants: the
// stored value "shape" is its first byte. It answers its code, and "/broken"
// with an error.
type wanting struct{ up bool }

func (w *wanting) Start(_ [32]byte, code []byte, _ uint64, store state.Store) bool {
	shape, _ := store.Get("shape")
	w.up = len(shape) == 1 && shape[0] == code[0]
	return w.up
}

func (w *wanting) Unready([32]byte, []byte) error {
	if !w.up {
		return errors.New("the data has another shape")
	}
	return nil
}

func (w *wanting) Picture() state.Runner { c := *w; return &c }

func (w *wanting) Run(_ [32]byte, code []byte, req state.Request, _ state.Store) ([]byte, error) {
	switch {
	case !w.up:
		return nil, errors.New("it does not run")
	case bytes.HasPrefix(req.Payload, []byte("GET /broken")):
		return []byte("500 text/plain\nno"), nil
	}
	return append([]byte("200 text/plain\n"), code...), nil
}

// New code is tried on the data the app has. Code that does not start with it,
// or does not answer what it is asked, is refused before anything is written,
// and the code before it goes on.
func TestCodeIsTriedOnTheDataFirst(t *testing.T) {
	logged(t)
	ch := &chain.Mem{}
	n := New(ch, app, chain.Address{0xa}, &wanting{})
	n.SetCheck(anyCode)
	if _, err := n.Write(t.Context(), state.EncodeKVSet("shape", []byte("a"))); err != nil {
		t.Fatal(err)
	}
	if _, err := n.Deploy(t.Context(), []byte("a, the first")); err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(n.Services())
	t.Cleanup(srv.Close)
	post := func(query, code string) (int, string) {
		t.Helper()
		resp, err := srv.Client().Post(srv.URL+"/_serv/deploy"+query, "application/wasm", strings.NewReader(code))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		said, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, string(said)
	}
	before, entries := n.Status(), written(t, ch)
	for _, c := range []struct{ name, query, code, says string }{
		{"it does not start with this data", "", "b, for other data", "nothing of the code was written, and the app goes on as it is: it does not start: the data has another shape"},
		{"it answers with an error", "?check=/broken", "a, the second", "nothing of the code was written, and the app goes on as it is: it answers GET /broken with status 500"},
		{"no path", "?check=broken", "a, the second", "a path such as /health"},
		{"a path with a line end", "?check=/a%0Ab", "a, the second", "a path such as /health"},
	} {
		if status, said := post(c.query, c.code); status != http.StatusUnprocessableEntity || !strings.Contains(said, c.says) {
			t.Errorf("%s: %d %q; want 422 and %q", c.name, status, said, c.says)
		}
		if n.Status() != before || written(t, ch) != entries {
			t.Errorf("%s: something was written", c.name)
		}
		if status, body := ask(n.Handler(), http.MethodGet, "/", ""); status != http.StatusOK || body != "a, the first" {
			t.Errorf("%s: the app answers %d %q, want the code before to go on", c.name, status, body)
		}
	}
	if status, said := post("?check=/health", "a, the second"); status != http.StatusOK {
		t.Fatalf("code that starts and answers: %d %q", status, said)
	}
	if _, body := ask(n.Handler(), http.MethodGet, "/", ""); body != "a, the second" {
		t.Errorf("the app answers %q after the deploy", body)
	}
}

// A rollback writes two entries however large the code is, goes on where it
// broke off, and writes nothing when the code is back already.
func TestARollbackIsSmall(t *testing.T) {
	c := &chain.Mem{}
	n := New(c, app, chain.Address{0xa}, nil)
	n.SetCheck(anyCode)
	for _, b := range []byte("ab") {
		if _, err := n.Deploy(t.Context(), codeOf(b)); err != nil {
			t.Fatal(err)
		}
	}
	a := sha256.Sum256(codeOf('a'))
	if hash, size, ok := n.Before(); !ok || hash != a || size != len(codeOf('a')) {
		t.Fatalf("the code before is %x of %d bytes (%v)", hash, size, ok)
	}
	if err := n.Rollback(t.Context(), sha256.Sum256(codeOf('c')), ""); !errors.Is(err, state.ErrNotBefore) || written(t, c) != 8 {
		t.Errorf("to code that never ran: %v, %d entries, want ErrNotBefore and 8", err, written(t, c))
	}
	broken := New(&cutIn{Mem: c, at: 2, then: func() error { return errors.New("the connection broke") }}, app, chain.Address{0xa}, nil)
	if err := broken.Rollback(t.Context(), a, ""); err == nil {
		t.Fatal("a rollback whose commit was not written did not fail")
	}
	for range 2 {
		if err := n.Rollback(t.Context(), a, ""); err != nil {
			t.Fatal(err)
		}
		if got := written(t, c); got != 8+RollbackEntries {
			t.Errorf("%d entries, want 8 of the deploys and %d", got, RollbackEntries)
		}
	}
	for _, e := range state.EncodeApp(state.BackTo(a)) {
		if len(e) > 256 {
			t.Errorf("an entry of %d bytes: it does not fit the smallest one of a private app", len(e))
		}
	}
	deploysAgree(t, c, codeOf('a'), n, broken)
}

// The code before is tried on the data as the newer code left it, and does not
// come back when it cannot run with it.
func TestARollbackIsTriedFirst(t *testing.T) {
	c := &chain.Mem{}
	n := New(c, app, chain.Address{0xa}, &wanting{})
	n.SetCheck(anyCode)
	write := func(shape string) {
		t.Helper()
		if _, err := n.Write(t.Context(), state.EncodeKVSet("shape", []byte(shape))); err != nil {
			t.Fatal(err)
		}
	}
	for _, code := range []string{"a", "b"} {
		write(code)
		if _, err := n.Deploy(t.Context(), []byte(code)); err != nil {
			t.Fatal(err)
		}
	}
	before, a := n.Status(), sha256.Sum256([]byte("a"))
	if err := n.Rollback(t.Context(), a, ""); err == nil || !strings.Contains(err.Error(), "the data has another shape") || n.Status() != before {
		t.Errorf("with data of the newer code: %v; want it refused and nothing written", err)
	}
	write("a")
	if err := n.Rollback(t.Context(), a, "/broken"); err == nil || !strings.Contains(err.Error(), "status 500") {
		t.Errorf("a path it does not answer: %v", err)
	}
	if err := n.Rollback(t.Context(), a, "/"); err != nil {
		t.Fatal(err)
	}
	if _, body := ask(n.Handler(), http.MethodGet, "/", ""); body != "a" {
		t.Errorf("the app answers %q, want the code before", body)
	}
}

// A trial judges the status that a client would get for the same answer.
func TestATrialSeesTheStatusOfAClient(t *testing.T) {
	for out, want := range map[string]int{
		"404 text/plain\nno": 404, "500\n\nno": 500, "302\nlocation: /a\n\n": 302,
		"404": 200, "500\nno header lines": 200, "": 200, "a page": 200,
	} {
		w := httptest.NewRecorder()
		appAnswer(w, []byte(out))
		if got := answeredWith([]byte(out)); got != want || w.Code != want {
			t.Errorf("%q: a trial sees %d and a client %d, want %d", out, got, w.Code, want)
		}
	}
}

// Code that breaks the check is refused, and the node goes on; when it was
// this computer that failed, the node stops.
func TestACheckThatBreaks(t *testing.T) {
	logged(t)
	ch := &chain.Mem{}
	n := New(ch, app, chain.Address{}, nil)
	n.SetCheck(func([]byte) error { panic("index out of range") })
	srv := httptest.NewServer(n.Services())
	t.Cleanup(srv.Close)
	resp, err := srv.Client().Post(srv.URL+"/_serv/deploy", "application/wasm", strings.NewReader("code"))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusUnprocessableEntity || written(t, ch) != 0 {
		t.Errorf("the deploy answered %s, with %d entries written; want 422 and none", resp.Status, written(t, ch))
	}

	failed := fmt.Errorf("%w: out of maps", state.ErrThisComputer)
	n.SetCheck(func([]byte) error { panic(failed) })
	defer func() {
		if p := recover(); p != failed {
			t.Errorf("a node whose computer failed went on: %v", p)
		}
	}()
	_, _ = n.Deploy(t.Context(), []byte("code"))
}

// cutIn is a chain that runs then before the at-th entry its node appends,
// counting from 1. An error of then is the error of that append.
type cutIn struct {
	*chain.Mem
	appended, at int
	then         func() error
}

func (c *cutIn) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	if c.appended++; c.appended == c.at {
		if err := c.then(); err != nil {
			return chain.Entry{}, err
		}
	}
	return c.Mem.Append(ctx, id, sender, data)
}

// codeOf is code of three parts, all of them the byte b.
func codeOf(b byte) []byte { return bytes.Repeat([]byte{b}, 2*state.MaxValue+1) }

// deploysAgree checks that a node that replays the log from the start comes
// to the state of nodes, and runs the code want.
func deploysAgree(t *testing.T, c *chain.Mem, want []byte, nodes ...*Node) {
	t.Helper()
	fresh := New(c, app, chain.Address{}, nil)
	nodes = append(nodes, fresh)
	for _, n := range nodes {
		if err := n.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	for _, n := range nodes {
		if hash, ok := n.AppHash(); !ok || hash != sha256.Sum256(want) {
			t.Errorf("a node runs code of hash %x (%v), want %x", hash, ok, sha256.Sum256(want))
		}
		if n.Status() != fresh.Status() {
			t.Errorf("a node is at %+v, the one that replayed the log at %+v", n.Status(), fresh.Status())
		}
	}
}

// A deploy that broke off after some of its parts leaves them in the log for
// good. The next deploy starts clean all the same.
func TestADeployAfterOneThatBrokeOff(t *testing.T) {
	c := &chain.Mem{}
	broken := New(&cutIn{Mem: c, at: 2, then: func() error { return errors.New("the connection broke") }}, app, chain.Address{0xa}, nil)
	broken.SetCheck(anyCode)
	if _, err := broken.Deploy(t.Context(), codeOf('a')); err == nil {
		t.Fatal("a deploy whose second part was not written did not fail")
	}
	n := New(c, app, chain.Address{0xb}, nil)
	n.SetCheck(anyCode)
	if _, err := n.Deploy(t.Context(), codeOf('b')); err != nil {
		t.Fatalf("the deploy after one that broke off: %v", err)
	}
	deploysAgree(t, c, codeOf('b'), broken, n)
}

// A deploy that broke off goes on from where it stopped when the same code is
// given again, also by another node: no part of it is sent twice.
func TestADeployGoesOnFromWhereItStopped(t *testing.T) {
	for _, stop := range []int{1, 2, 3, 4} { // 4: all parts are there, and the commit is not
		c := &chain.Mem{}
		broken := New(&cutIn{Mem: c, at: stop, then: func() error { return errors.New("the connection broke") }}, app, chain.Address{0xa}, nil)
		broken.SetCheck(anyCode)
		if _, err := broken.Deploy(t.Context(), codeOf('a')); err == nil {
			t.Fatalf("stopped at entry %d: the deploy did not fail", stop)
		}
		again := New(c, app, chain.Address{0xb}, nil)
		again.SetCheck(anyCode)
		if _, err := again.Deploy(t.Context(), codeOf('a')); err != nil {
			t.Fatalf("stopped at entry %d: the same code again: %v", stop, err)
		}
		if got := written(t, c); got != 4 {
			t.Errorf("stopped at entry %d: %d entries were written, want 4: three parts and the commit", stop, got)
		}
		deploysAgree(t, c, codeOf('a'), broken, again)
	}
}

// A deploy goes on only after parts that are those of its code.
func TestADeployComparesTheParts(t *testing.T) {
	c := &chain.Mem{}
	part := bytes.Repeat([]byte{'z'}, state.MaxValue)
	if _, err := c.Append(t.Context(), app, chain.Address{0xb}, state.EncodeAppChunk(sha256.Sum256(codeOf('a')), 0, part)); err != nil {
		t.Fatal(err)
	}
	n := New(c, app, chain.Address{0xa}, nil)
	n.SetCheck(anyCode)
	if _, err := n.Deploy(t.Context(), codeOf('a')); err != nil {
		t.Fatal(err)
	}
	deploysAgree(t, c, codeOf('a'), n)
}

// The commit of a deploy was sent, and nobody knew that it arrived. The same
// code again finds it, and sends nothing.
func TestADeployWhoseCommitWasNotSeen(t *testing.T) {
	c := &chain.Mem{}
	n := New(&cutIn{Mem: c, at: 4, then: func() error {
		if _, err := c.Append(t.Context(), app, chain.Address{0xa}, state.EncodeApp(codeOf('a'))[3]); err != nil {
			return err
		}
		return chain.ErrSent
	}}, app, chain.Address{0xa}, nil)
	n.SetCheck(anyCode)
	if _, err := n.Deploy(t.Context(), codeOf('a')); !errors.Is(err, chain.ErrSent) {
		t.Fatalf("the deploy: %v, want ErrSent", err)
	}
	if err := n.Sync(t.Context()); err != nil { // the node follows the chain meanwhile
		t.Fatal(err)
	}
	if sum, err := n.Deploy(t.Context(), codeOf('a')); err != nil || sum != sha256.Sum256(codeOf('a')) {
		t.Fatalf("the same code again: %x, %v", sum, err)
	}
	if got := written(t, c); got != 4 {
		t.Errorf("%d entries were written, want 4: the commit is there", got)
	}
	deploysAgree(t, c, codeOf('a'), n)
}

// unsettled is a chain that says what its account sent before counts only
// after a while, and then has it.
type unsettled struct {
	*chain.Mem
	before []byte
}

func (u *unsettled) Settle(ctx context.Context) error {
	if u.before == nil {
		return nil
	}
	_, err := u.Append(ctx, app, chain.Address{0xa}, u.before)
	u.before = nil
	return err
}

// What the account sent before a deploy, and nobody saw arrive, is waited for:
// it may be a part of this deploy.
func TestADeployWaitsForWhatWasSentBefore(t *testing.T) {
	c := &unsettled{Mem: &chain.Mem{}, before: state.EncodeApp(codeOf('a'))[0]}
	n := New(c, app, chain.Address{0xa}, nil)
	n.SetCheck(anyCode)
	if _, err := n.Deploy(t.Context(), codeOf('a')); err != nil {
		t.Fatal(err)
	}
	if got := written(t, c.Mem); got != 4 {
		t.Errorf("%d entries were written, want 4: the first part was sent before", got)
	}
}

// held is a chain whose third entry waits until gate is closed, or until who
// sends it goes away.
type held struct {
	*chain.Mem
	gate    chan struct{}
	reached chan struct{} // closed when the third entry waits

	mu   sync.Mutex
	sent int
}

func (h *held) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	h.mu.Lock()
	h.sent++
	third := h.sent == 3
	h.mu.Unlock()
	if third {
		close(h.reached)
		select {
		case <-h.gate:
		case <-ctx.Done():
			return chain.Entry{}, ctx.Err()
		}
	}
	return h.Mem.Append(ctx, id, sender, data)
}

// abandoned gives a node that finished a deploy of codeOf('a') over HTTP after
// who asked for it went away. post asks it to deploy codeOf(b); the node
// refuses code of 'x'.
func abandoned(t *testing.T) (n *Node, c *chain.Mem, post func(b byte) (int, string)) {
	t.Helper()
	logged(t)
	h := &held{Mem: &chain.Mem{}, gate: make(chan struct{}), reached: make(chan struct{})}
	n = New(h, app, chain.Address{0xa}, nil)
	n.SetCheck(func(code []byte) error {
		if code[0] == 'x' {
			return errors.New("no node runs this")
		}
		return nil
	})
	services := n.Services()
	var once sync.Once
	left := make(chan struct{}) // closed when the node is done with the first request
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		services.ServeHTTP(w, r)
		once.Do(func() { close(left) })
	}))
	t.Cleanup(srv.Close)
	ask := func(ctx context.Context, b byte) (int, string, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/_serv/deploy", bytes.NewReader(codeOf(b)))
		if err != nil {
			return 0, "", err
		}
		resp, err := srv.Client().Do(req)
		if err != nil {
			return 0, "", err
		}
		defer resp.Body.Close()
		said, err := io.ReadAll(resp.Body)
		return resp.StatusCode, string(said), err
	}
	leaving, leave := context.WithCancel(t.Context())
	gone := make(chan error, 1)
	go func() { _, _, err := ask(leaving, 'a'); gone <- err }()
	<-h.reached
	leave()
	if err := <-gone; err == nil {
		t.Fatal("the first request was answered")
	}
	<-left
	close(h.gate)
	want := sha256.Sum256(codeOf('a'))
	for end := time.Now().Add(time.Minute); ; time.Sleep(time.Millisecond) {
		if hash, ok := n.AppHash(); ok && hash == want {
			break
		}
		if time.Now().After(end) {
			t.Fatal("the deploy did not go on")
		}
	}
	return n, h.Mem, func(b byte) (int, string) {
		t.Helper()
		status, said, err := ask(t.Context(), b)
		if err != nil {
			t.Fatal(err)
		}
		return status, said
	}
}

// A deploy over HTTP goes on when who asked for it goes away, and who asks
// again gets its outcome, also after other code was refused: nothing is sent
// twice. Code that is deployed again on purpose, after somebody was told, is
// deployed anew.
func TestADeployOutlivesWhoAskedForIt(t *testing.T) {
	_, c, post := abandoned(t)
	if status, said := post('x'); status != http.StatusUnprocessableEntity {
		t.Fatalf("other code: %d %q, want it refused", status, said)
	}
	sum := sha256.Sum256(codeOf('a'))
	want := hex.EncodeToString(sum[:])
	for _, entries := range []int{4, 8} {
		if status, said := post('a'); status != http.StatusOK || said != want {
			t.Fatalf("asked again: %d %q; want the hash of the code", status, said)
		}
		if got := written(t, c); got != entries {
			t.Errorf("%d entries were written, want %d", got, entries)
		}
	}
}

// The outcome of a deploy that nobody was told of says nothing any more once
// other code became the app: the code is deployed when it is asked for again.
func TestAnOldOutcomeIsNotTold(t *testing.T) {
	n, c, post := abandoned(t)
	other := New(c, app, chain.Address{0xb}, nil)
	other.SetCheck(anyCode)
	if _, err := other.Deploy(t.Context(), codeOf('b')); err != nil {
		t.Fatal(err)
	}
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if status, said := post('a'); status != http.StatusOK {
		t.Fatalf("asked again: %d %q", status, said)
	}
	deploysAgree(t, c, codeOf('a'), n, other)
}

// slowChain is a chain that takes its time for each entry.
type slowChain struct {
	chain.Chain
	takes time.Duration
}

func (s slowChain) Append(ctx context.Context, id chain.AppID, sender chain.Address, data []byte) (chain.Entry, error) {
	select {
	case <-time.After(s.takes):
	case <-ctx.Done():
		return chain.Entry{}, ctx.Err()
	}
	return s.Chain.Append(ctx, id, sender, data)
}

// A write is answered however long the chain takes for it: the limits of the
// web server and of the clients of Redis and Postgres are not for that.
func TestAWriteTakesAsLongAsTheChain(t *testing.T) {
	defer func(was time.Duration) { messageTime = was }(messageTime)
	messageTime = 500 * time.Millisecond
	c := slowChain{&chain.Mem{}, 1200 * time.Millisecond}
	n := New(c, app, chain.Address{1}, nil)

	srv := httptest.NewUnstartedServer(n.Services())
	srv.Config.WriteTimeout = messageTime
	srv.Start()
	t.Cleanup(srv.Close)
	req, err := http.NewRequestWithContext(t.Context(), http.MethodPut, srv.URL+"/_serv/kv/a", strings.NewReader("v"))
	if err != nil {
		t.Fatal(err)
	}
	if resp, err := srv.Client().Do(req); err != nil {
		t.Errorf("PUT: %v", err)
	} else {
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Errorf("PUT: %s", resp.Status)
		}
	}

	t.Run("Redis", func(t *testing.T) {
		_, _, do := redisServerOn(t, c)
		if said := do("SET", "a", "v"); said != "+OK" {
			t.Errorf("SET: %q", said)
		}
	})
	t.Run("Postgres", func(t *testing.T) {
		_, addr := pgServerOn(t, c)
		if said := pgDial(t, addr).query("CREATE TABLE t (a)"); strings.Contains(said, "E(") {
			t.Errorf("CREATE TABLE: %q", said)
		}
	})
}

// Two writers deploy at once, and their parts come in turns. The deploy that
// began last is the app; the other stops at its next part with the reason,
// and none of the code is a mix of the two.
func TestTwoDeploysAtOnce(t *testing.T) {
	c := &chain.Mem{}
	later := New(c, app, chain.Address{0xb}, nil)
	later.SetCheck(anyCode)
	var laterErr error
	first := New(&cutIn{Mem: c, at: 2, then: func() error {
		_, laterErr = later.Deploy(t.Context(), codeOf('b'))
		return nil
	}}, app, chain.Address{0xa}, nil)
	first.SetCheck(anyCode)
	_, err := first.Deploy(t.Context(), codeOf('a'))
	if err == nil || !strings.Contains(err.Error(), "another deploy") {
		t.Errorf("the deploy that began first: %v; want it to fail as another deploy began", err)
	}
	if laterErr != nil {
		t.Errorf("the deploy that began later: %v", laterErr)
	}
	entries, err := c.Read(t.Context(), app, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	var byFirst int
	for _, e := range entries {
		if e.Sender == (chain.Address{0xa}) {
			byFirst++
		}
	}
	if byFirst != 2 {
		t.Errorf("the deploy that began first wrote %d entries, want 2: its first part and the one refused", byFirst)
	}
	deploysAgree(t, c, codeOf('b'), first, later)
}

// The deploy of the services refuses what Deploy refuses, and tells why.
func TestTheDeployOfTheServicesChecksTheCode(t *testing.T) {
	post := func(t *testing.T, n *Node, code []byte) (int, string) {
		t.Helper()
		srv := httptest.NewServer(n.Services())
		t.Cleanup(srv.Close)
		resp, err := srv.Client().Post(srv.URL+"/_serv/deploy", "application/wasm", bytes.NewReader(code))
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		return resp.StatusCode, strings.TrimSpace(string(b))
	}
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			ch := &chain.Mem{}
			n := New(ch, app, chain.Address{}, nil)
			n.SetCheck(wasm.Check)
			if status, said := post(t, n, c.code); status != http.StatusUnprocessableEntity || !strings.Contains(said, c.reason) {
				t.Errorf("the deploy answered %d %q; want %d naming %q", status, said, http.StatusUnprocessableEntity, c.reason)
			}
			if got := written(t, ch); got != 0 {
				t.Errorf("%d entries written for code that was refused", got)
			}
		})
	}
	t.Run("a module it takes", func(t *testing.T) {
		n := New(&chain.Mem{}, app, chain.Address{}, nil)
		n.SetCheck(wasm.Check)
		code := module()
		sum := sha256.Sum256(code)
		if status, said := post(t, n, code); status != http.StatusOK || said != hex.EncodeToString(sum[:]) {
			t.Errorf("the deploy answered %d %q; want the hash of the code given", status, said)
		}
	})
	t.Run("another deploy began after it", func(t *testing.T) {
		c := &chain.Mem{}
		later := New(c, app, chain.Address{0xb}, nil)
		later.SetCheck(anyCode)
		n := New(&cutIn{Mem: c, at: 2, then: func() error {
			_, err := later.Deploy(t.Context(), codeOf('b'))
			return err
		}}, app, chain.Address{0xa}, nil)
		n.SetCheck(anyCode)
		if status, said := post(t, n, codeOf('a')); status != http.StatusConflict || said != state.ErrOtherDeploy.Error() {
			t.Errorf("the deploy answered %d %q; want %d and the reason", status, said, http.StatusConflict)
		}
	})
}
