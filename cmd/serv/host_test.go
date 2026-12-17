package main

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
)

func TestServeListFollowsTheListAndStops(t *testing.T) {
	defer func(d time.Duration) { stopTime = d }(stopTime)
	stopTime = 300 * time.Millisecond
	h := &node.Host{Follow: 5 * time.Millisecond, Open: func(_ context.Context, name string) (*node.Node, func(), error) {
		return node.New(&chain.Mem{}, chain.AppID([]byte(fmt.Sprintf("%-32s", name))), chain.Address{1}, nil), func() {}, nil
	}}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	list := filepath.Join(t.TempDir(), "apps.txt")
	write := func(text string) {
		if err := os.WriteFile(list, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("a\n")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serveList(ctx, h, ln, list, "a\n", []string{"a"}) }()
	status := func(app string) int {
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+ln.Addr().String()+"/_serv/status", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = app + ".localhost"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	wait := func(app string, want int) {
		t.Helper()
		for end := time.Now().Add(20 * time.Second); status(app) != want; time.Sleep(time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("app %s does not answer %d", app, want)
			}
		}
	}
	wait("a", 200)
	write("Not A Name\n")
	time.Sleep(50 * time.Millisecond) // a wrong list changes nothing; sooner only makes the test easier
	wait("a", 200)
	write("b\n")
	wait("b", 200)
	wait("a", 404)

	// A client that does not send all it said holds nothing up.
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	fmt.Fprint(c, "PUT /_serv/kv/x HTTP/1.1\r\nHost: b.localhost\r\nContent-Length: 10\r\n\r\nab")
	time.Sleep(50 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the node does not stop")
	}
}
