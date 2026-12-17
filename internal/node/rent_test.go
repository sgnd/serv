package node

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
)

// A node that asks rent serves its app while the rent is paid, and says so
// when it is not. The status is always served.
func TestANodeServesWhileTheRentIsPaid(t *testing.T) {
	ctx := context.Background()
	n, _, redis := redisServer(t)
	srv := httptest.NewServer(n.Handler())
	defer srv.Close()
	get := func(path string) (int, string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close() //nolint:errcheck // a test
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	put := func(path, body string) int {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}

	// No rent asked: everything is served.
	if code := put("/_serv/kv/a", "1"); code != 200 {
		t.Fatalf("without rent: %d", code)
	}
	if until, paid := n.Paid(); until != 0 || !paid {
		t.Errorf("a node that asks no rent: %d, %v", until, paid)
	}

	var until atomic.Uint64
	var broken atomic.Bool
	rent := func(context.Context) (uint64, error) {
		if broken.Load() {
			return 0, errors.New("the chain is out of reach")
		}
		return until.Load(), nil
	}

	// Never paid.
	if err := n.SetRent(ctx, rent); err != nil {
		t.Fatal(err)
	}
	applied := n.Status().Applied
	for _, path := range []string{"/_serv/kv/a", "/", "/_serv/s3/b/k", "/_serv/queue/q"} {
		if code, body := get(path); code != 402 || !strings.Contains(body, "never paid") {
			t.Errorf("GET %s unpaid: %d %q", path, code, body)
		}
	}
	if code := put("/_serv/kv/a", "2"); code != 402 {
		t.Errorf("a write unpaid: %d", code)
	}
	if got := redis("SET", "k", "v"); !strings.HasPrefix(got, "-ERR") || !strings.Contains(got, "never paid") {
		t.Errorf("redis unpaid: %q", got)
	}
	for _, words := range [][]string{{"GET", "k"}, {"INFO"}, {"HELLO"}, {"LLEN", "q"}} {
		if got := redis(words...); !strings.HasPrefix(got, "-ERR") {
			t.Errorf("redis %v unpaid: %q", words, got)
		}
	}
	for _, path := range []string{"/_serv/status/", "/_serv/status/x", "//_serv/status", "/_serv/sql?q=select+1", "/_serv/STATUS"} {
		if code, _ := get(path); code == 200 {
			t.Errorf("GET %s unpaid was served", path)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodDelete} {
		req, _ := http.NewRequest(method, srv.URL+"/_serv/status", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode == 200 && method != http.MethodHead {
			t.Errorf("%s /_serv/status unpaid: %d", method, res.StatusCode)
		}
	}
	if got := redis("PING"); got != "+PONG" {
		t.Errorf("redis PING unpaid: %q", got)
	}
	if n.Status().Applied != applied {
		t.Error("an unpaid app wrote to the log")
	}
	if code, body := get("/_serv/status"); code != 200 || !strings.Contains(body, `"paid":false`) {
		t.Errorf("the status unpaid: %d %q", code, body)
	}

	// Paid: the node learns it when it follows the chain.
	until.Store(uint64(time.Now().Unix()) + 3600)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/_serv/kv/a"); code != 200 || body != "1" {
		t.Errorf("paid: %d %q", code, body)
	}
	if got := redis("SET", "k", "v"); got != "+OK" {
		t.Errorf("redis paid: %q", got)
	}
	if code, body := get("/_serv/status"); code != 200 || !strings.Contains(body, `"paid":true`) {
		t.Errorf("the status paid: %d %q", code, body)
	}

	// A chain out of reach does not end paid hours, and is reported.
	broken.Store(true)
	if err := n.Sync(ctx); err == nil {
		t.Error("a rent that cannot be read was not reported")
	}
	if code, _ := get("/_serv/kv/a"); code != 200 {
		t.Errorf("paid, chain out of reach: %d", code)
	}
	broken.Store(false)

	// Ran out a second ago.
	until.Store(uint64(time.Now().Unix()) - 1)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/_serv/kv/a"); code != 402 || !strings.Contains(body, "ran out at ") {
		t.Errorf("ran out: %d %q", code, body)
	}

	// A rent that cannot be read at the start is an error, not a free node.
	broken.Store(true)
	if err := New(&chain.Mem{}, chain.AppID{2}, chain.Address{}, nil).SetRent(ctx, rent); err == nil {
		t.Error("a node started with a rent it could not read")
	}
}

// The rent runs out by the time of the chain too, when that is ahead of
// this computer's clock.
func TestTheRentRunsOutByTheTimeOfTheChain(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	soon := uint64(time.Now().Unix()) + 3600
	if err := n.SetRent(context.Background(), func(context.Context) (uint64, error) { return soon, nil }); err != nil {
		t.Fatal(err)
	}
	if _, paid := n.Paid(); !paid {
		t.Fatal("paid for an hour, and not served")
	}
	now := *n.now.Load()
	now.clock = soon // an entry of that second was applied
	n.now.Store(&now)
	if _, paid := n.Paid(); paid {
		t.Error("served at the second the rent ran out")
	}
}
