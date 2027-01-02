package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
)

func TestServeListFollowsTheListAndStops(t *testing.T) {
	defer func(d time.Duration) { stopTime = d }(stopTime)
	stopTime = 300 * time.Millisecond
	h := &node.Host{Follow: 5 * time.Millisecond, Open: func(_ context.Context, app node.App) (*node.Node, func(), error) {
		return node.New(&chain.Mem{}, chain.AppID([]byte(fmt.Sprintf("%-32s", app.Name))), chain.Address{1}, nil), func() {}, nil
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
	go func() { done <- serveList(ctx, h, ln, list, "a\n", []node.App{{Name: "a"}}, chain.Address{1}) }()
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

func TestReadApps(t *testing.T) {
	const them = "0x0200000000000000000000000000000000000000"
	me := chain.Address{1}
	got, err := readApps("# shops\nshop\r\n\n  blog-2 "+them+"\nshop\nblog-2\t"+them+"\n", me)
	if want := []node.App{{Name: "shop"}, {Name: "blog-2", Owner: chain.Address{2}}}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%v, %v", got, err)
	}
	// The address of the host itself on a line says the same as no address.
	for _, c := range []struct{ name, text string }{
		{"alone", "shop " + me.String() + "\n"},
		{"after the name", "shop\nshop " + me.String() + "\n"},
		{"before the name", "shop " + me.String() + "\nshop\n"},
		{"twice", "shop " + me.String() + "\nshop " + me.String() + "\n"},
	} {
		if got, err := readApps(c.text, me); err != nil || !slices.Equal(got, []node.App{{Name: "shop"}}) {
			t.Errorf("%s: %v, %v", c.name, got, err)
		}
	}
	for _, c := range []struct{ line, says string }{
		{"Shop", "lower-case letters"},
		{"a.b", "lower-case letters"},
		{"-a", "lower-case letters"},
		{"a/b", "lower-case letters"},
		{strings.Repeat("a", 64), "lower-case letters"},
		{"a b", "owner: address"},
		{"a 0x02", "owner: address"},
		{"a 0x0000000000000000000000000000000000000000", "owner: the address of nobody"},
		{"a " + them + " b", "after it the account"},
		{"ok " + them, "another owner"},
	} {
		if _, err := readApps("ok\n"+c.line, me); err == nil || !strings.Contains(err.Error(), "line 2: ") || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%q: %v", c.line, err)
		}
	}
}

// serv host serves an app of its account, or of the account its line in the
// list names: anybody can take a name first, name the reading key of the host
// and let its account write. A line that is refused stops no other app.
func TestAHostNamesTheOwner(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	alone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var out bytes.Buffer
	me, err := readingKey(true, &out)
	if err != nil {
		t.Fatal(err)
	}
	// The first two accounts of every anvil chain, published by it.
	const myKey, theirKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80", "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
	t.Setenv("SERV_KEY", theirKey)
	theirs, err := dialEVM(ctx, url, "", evm.Reading{}, &out)
	if err != nil {
		t.Fatal(err)
	}
	contract := theirs.Contract().String()
	t.Setenv("SERV_KEY", myKey)
	mine, err := dialEVM(ctx, url, contract, evm.Reading{}, &out)
	if err != nil {
		t.Fatal(err)
	}

	// They take api first, name the reading key of this computer and let this
	// account write. own is of this account.
	their, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := their.Text()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERV_READ_KEY", secret)
	api, _, err := openApp(ctx, theirs, "api", nil, &privacy{readers: []seal.Public{me.Public()}}, theirs.Address(), false, &out)
	if err != nil {
		t.Fatal(err)
	}
	// Both apps have code: a request for an app without any does nothing on
	// any node, and a node does not send it.
	if _, err := api.Deploy(ctx, app()); err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERV_READ_KEY", "")
	addr := mine.Address()
	allow := evm.CallData("setWriter(bytes32,address,bool)", evm.Bytes32(appID("api")), evm.Word(addr[:]), evm.Word([]byte{1}))
	if err := theirs.Send(ctx, theirs.Contract(), allow); err != nil {
		t.Fatal(err)
	}
	own, _, err := nodeFor(ctx, mine, "own", "", nil, privacy{}, chain.Address{}, false, &out)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := own.Deploy(ctx, app()); err != nil {
		t.Fatal(err)
	}
	written := func(t *testing.T, app string) int {
		t.Helper()
		entries, err := mine.Read(ctx, appID(app), 0, 100)
		if err != nil {
			t.Fatal(err)
		}
		n := 0
		for _, e := range entries {
			if e.Sender == addr {
				n++
			}
		}
		return n
	}

	list := filepath.Join(t.TempDir(), "apps.txt")
	write := func(text string) {
		if err := os.WriteFile(list, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("api\nown\n")
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	at := ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	running, stop := context.WithCancel(ctx)
	defer stop()
	done := make(chan error, 1)
	go func() {
		done <- run(running, []string{"host", "-rpc", url, "-contract", contract, "-apps", list, "-addr", at}, io.Discard, io.Discard)
	}()
	ask := func(method, app, path string) int {
		req, err := http.NewRequestWithContext(ctx, method, "http://"+at+path, strings.NewReader("1"))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = app + ".localhost"
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return 0 // not listening yet
		}
		defer resp.Body.Close()
		_, _ = io.Copy(io.Discard, resp.Body)
		return resp.StatusCode
	}
	serves := func(app string) bool { return ask(http.MethodGet, app, "/_serv/status") == http.StatusOK }
	wait := func(t *testing.T, app string, want bool) {
		t.Helper()
		for end := time.Now().Add(time.Minute); serves(app) != want; time.Sleep(20 * time.Millisecond) {
			if time.Now().After(end) {
				t.Fatalf("app %s: serves %v, want %v", app, !want, want)
			}
		}
	}
	// stays checks that app is not served while the host has time to take
	// the list and to open what it names.
	stays := func(t *testing.T, app string) {
		t.Helper()
		for end := time.Now().Add(3 * followEvery); time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			if serves(app) {
				t.Errorf("app %s is served", app)
				return
			}
		}
	}

	t.Run("not named", func(t *testing.T) {
		wait(t, "own", true)
		stays(t, "api")
		ask(http.MethodPut, "api", "/x")
		if n := written(t, "api"); n != 0 {
			t.Errorf("%d entries of this account in an app of somebody else", n)
		}
	})
	t.Run("named wrongly", func(t *testing.T) {
		write("api 0x0300000000000000000000000000000000000000\nown\n")
		stays(t, "api")
		if n := written(t, "api"); n != 0 {
			t.Errorf("%d entries of this account in an app of somebody else", n)
		}
	})
	t.Run("named", func(t *testing.T) {
		write("api " + theirs.Address().String() + "\nown\n")
		wait(t, "api", true)
		ask(http.MethodPut, "api", "/x")
		if written(t, "api") == 0 {
			t.Error("what the list says is meant is not written")
		}
	})
	t.Run("named no more", func(t *testing.T) {
		write("api\nown\n")
		wait(t, "api", false)
		stays(t, "api")
	})
	t.Run("mine", func(t *testing.T) {
		wait(t, "own", true)
		before := written(t, "own")
		ask(http.MethodPut, "own", "/x")
		if written(t, "own") == before {
			t.Error("a write to an app of this account is not kept")
		}
	})
	stop()
	if err := <-done; err != nil {
		t.Error(err)
	}
}
