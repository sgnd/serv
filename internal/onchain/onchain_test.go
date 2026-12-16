package onchain

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
)

// The published development keys of anvil; they hold no real funds.
const (
	ownerKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	guestKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
)

// TestOnAChain needs a development chain and the built example contract:
//
//	forge build examples/guestbook-onchain/Guestbook.sol -o examples/guestbook-onchain/out
//	SERV_TEST_RPC=http://127.0.0.1:8545 go test ./internal/onchain
func TestOnAChain(t *testing.T) {
	rpc := os.Getenv("SERV_TEST_RPC")
	if rpc == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	artifact, err := os.ReadFile("../../examples/guestbook-onchain/out/Guestbook.sol/Guestbook.json")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	dial := func(key string) *evm.Client {
		c, err := evm.Dial(ctx, rpc, key, chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	app, err := Deploy(ctx, dial(ownerKey), artifact)
	if err != nil {
		t.Fatal(err)
	}

	// A file larger than one contract can hold, so it spans parts.
	large := make([]byte, 60000) // three parts, each different
	for i := range large {
		large[i] = 'a' + byte(i%23)
	}
	files := map[string]File{
		"index.html": {ContentType: "text/html; charset=utf-8", Data: []byte("<h1>home</h1>")},
		"big.txt":    {ContentType: "text/plain", Data: large},
		"empty.txt":  {ContentType: "text/plain"},
	}
	sent, err := app.Publish(ctx, files)
	if err != nil {
		t.Fatal(err)
	}
	if sent != 7 { // 1 part + 3 parts, and 3 files
		t.Errorf("first publish sent %d transactions, want 7", sent)
	}
	if again, err := app.Publish(ctx, files); err != nil || again != 0 {
		t.Errorf("second publish sent %d transactions (%v), want 0", again, err)
	}

	// Someone who is not the owner cannot change the site.
	stranger := New(dial(guestKey), app.Address())
	if _, err := stranger.Publish(ctx, map[string]File{"index.html": {ContentType: "text/html", Data: []byte("defaced")}}); err == nil {
		t.Error("a stranger changed the site")
	}

	reader := httptest.NewServer(New(dial(""), app.Address()).Handler("sign(string)"))
	defer reader.Close()
	writer := httptest.NewServer(stranger.Handler("sign(string)"))
	defer writer.Close()

	get := func(base, path string) (int, string, string) {
		t.Helper()
		res, err := http.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var body bytes.Buffer
		if _, err := body.ReadFrom(res.Body); err != nil {
			t.Fatal(err)
		}
		return res.StatusCode, res.Header.Get("Content-Type"), body.String()
	}
	post := func(base, origin, body string) int {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/_serv/send", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		if origin != "" {
			req.Header.Set("Origin", origin)
		}
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
		return res.StatusCode
	}

	if code, typ, body := get(reader.URL, "/"); code != 200 || typ != "text/html; charset=utf-8" || body != "<h1>home</h1>" {
		t.Errorf("GET / = %d %q %q", code, typ, body)
	}
	if code, _, body := get(reader.URL, "/big.txt"); code != 200 || body != string(large) {
		t.Errorf("GET /big.txt = %d, %d bytes, want the %d bytes published", code, len(body), len(large))
	}
	if code, _, body := get(reader.URL, "/empty.txt"); code != 200 || body != "" {
		t.Errorf("GET /empty.txt = %d %q", code, body)
	}
	if code, _, _ := get(reader.URL, "/missing"); code != 404 {
		t.Errorf("GET /missing = %d, want 404", code)
	}

	const sign = `{"call":"sign(string)","args":["hello from a test"]}`
	if code := post(reader.URL, "", sign); code != http.StatusForbidden {
		t.Errorf("write without an account = %d, want 403", code)
	}
	if code := post(writer.URL, "https://evil.example", sign); code != http.StatusForbidden {
		t.Errorf("write from another site = %d, want 403", code)
	}
	if code, _, body := get(reader.URL, "/count"); code != 200 || body != "0" {
		t.Errorf("count after refused writes = %d %q, want 0", code, body)
	}
	// The page may only ask for the calls the user allowed.
	if code := post(writer.URL, "", `{"call":"seal()","args":[]}`); code != http.StatusForbidden {
		t.Errorf("a call that is not allowed = %d, want 403", code)
	}
	if code := post(writer.URL, "", sign); code != http.StatusNoContent {
		t.Errorf("write with an account = %d, want 204", code)
	}
	if code, _, body := get(reader.URL, "/list"); code != 200 || !strings.Contains(body, "hello from a test") {
		t.Errorf("GET /list = %d %q", code, body)
	}
	if code := post(writer.URL, "", `{"call":"sign(string)","args":[]}`); code == http.StatusNoContent {
		t.Error("a call with a missing argument was sent")
	}
}
