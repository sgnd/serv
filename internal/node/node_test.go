package node

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

var app = chain.AppID{1}

// Two nodes that write to one log, and a third that only replays it, must
// hold the same state: that is what lets any node replace any other.
func TestNodesOnOneLogAgree(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{Now: func() uint64 { return 1000 }}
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
		case 6:
			data = []byte{200, byte(i)} // garbage is part of a real log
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
