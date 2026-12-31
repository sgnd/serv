package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
)

// emptyChain is the address of a node of a chain on which every app belongs
// to owner and has nothing in its log: enough for serv node to start.
func emptyChain(t *testing.T, owner chain.Address) string {
	t.Helper()
	apps := append(append(make([]byte, 12), owner[:]...), make([]byte, 64)...) // the owner, the count and the head
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		answer := `"error":{"code":-32601,"message":"not answered by this test"}`
		switch call.Method {
		case "eth_chainId":
			answer = `"result":"0x1"`
		case "eth_getBlockByNumber":
			answer = `"result":{"number":"0x1","hash":"0x` + strings.Repeat("11", 32) + `"}`
		case "eth_call":
			answer = `"result":"0x` + hex.EncodeToString(apps) + `"`
		}
		_, _ = io.WriteString(w, `{"jsonrpc":"2.0","id":1,`+answer+`}`)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// Nobody is asked for a password at the services of a node, and what is
// written there is paid by its account: serv node takes an address of this
// computer for them and refuses every other one before it serves anything.
func TestTheServicesOfANodeAreLocal(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	account, err := evm.ParseAddress("0xf39Fd6e51aad88F6F4ce6aB8827279cffFb92266") // of accountKey
	if err != nil {
		t.Fatal(err)
	}
	url := emptyChain(t, account)
	start := func(ctx context.Context, stdout io.Writer, flags ...string) error {
		args := []string{"node", "-rpc", url, "-contract", chain.Address{9}.String(), "-public", "-addr", "127.0.0.1:0"}
		return run(ctx, append(args, flags...), stdout, io.Discard)
	}

	for _, service := range []string{"-services", "-redis", "-postgres", "-database"} {
		for name, addr := range map[string]string{
			"every address":            "0.0.0.0:0",
			"every address, IPv6":      "[::]:0",
			"no host":                  ":0",
			"another computer":         "192.0.2.1:0",
			"a name, also a local one": "localhost:0",
			"no port":                  "127.0.0.1",
		} {
			t.Run(service+" "+name, func(t *testing.T) {
				// A node that takes the address serves until the time is up,
				// and then ends without an error.
				ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
				defer cancel()
				var out lockedBuffer
				err := start(ctx, &out, service, addr)
				if err == nil || !strings.Contains(err.Error(), "must be a local one") {
					t.Errorf("%s %s is not refused: %v", service, addr, err)
				}
				if strings.Contains(out.String(), "serv: http://") {
					t.Errorf("the node served before it refused %s %s: %s", service, addr, out.String())
				}
			})
		}
	}

	// The same node starts with local addresses: it is the address that is
	// refused above, and nothing else.
	const host = "127.0.0.1:0"
	t.Run("local", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		var out lockedBuffer
		ended := make(chan error, 1)
		go func() {
			ended <- start(ctx, &out, "-services", host, "-redis", host, "-postgres", host, "-database", "db@"+host)
		}()
		for !strings.Contains(out.String(), "serv: http://") {
			select {
			case err := <-ended:
				t.Fatalf("the node ended: %v\n%s", err, out.String())
			case <-time.After(10 * time.Millisecond):
			}
		}
		cancel()
		if err := <-ended; err != nil {
			t.Errorf("the node did not end well: %v", err)
		}
		for _, service := range []string{"http", "redis", "postgres", "database"} {
			if !strings.Contains(out.String(), "services at "+service+"://127.0.0.1:") {
				t.Errorf("no services at %s: %s", service, out.String())
			}
		}
	})
}
