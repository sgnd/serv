package main

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/wasm"
)

// accountKey is the first account of every anvil chain, published by it.
const accountKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

// fakeChain is the address of a node of a chain on which every app belongs to
// owner, and that fails every call other than the two it must answer to be
// dialled and asked for an owner. Nothing can be sent to it.
func fakeChain(t *testing.T, owner chain.Address) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string `json:"method"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		answer := `{"jsonrpc":"2.0","id":1,"error":{"code":-32601,"message":"not answered by this test"}}`
		switch call.Method {
		case "eth_chainId":
			answer = `{"jsonrpc":"2.0","id":1,"result":"0x1"}`
		case "eth_call": // apps(): the owner, the count and the head
			word := append(make([]byte, 12), owner[:]...)
			answer = `{"jsonrpc":"2.0","id":1,"result":"0x` + hex.EncodeToString(append(word, make([]byte, 64)...)) + `"}`
		}
		_, _ = w.Write([]byte(answer))
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// An app that the host would refuse is refused before its runtime is made:
// the runtime is the heaviest part of opening an app, and an app that is
// refused is tried again and again.
func TestAnAppOfSomebodyElseBuildsNoRuntime(t *testing.T) {
	ctx := context.Background()
	client, err := evm.Dial(ctx, fakeChain(t, chain.Address{2}), accountKey, chain.Address{9})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name string
		app  node.App
	}{
		{"not named", node.App{Name: "api"}},
		{"named wrongly", node.App{Name: "api", Owner: chain.Address{3}}},
	} {
		t.Run(c.name, func(t *testing.T) {
			built := 0
			_, _, err := openHosted(ctx, client, c.app, "", func(context.Context) (*wasm.Runtime, error) {
				built++
				return nil, errors.New("no runtime in this test")
			})
			if err == nil || !strings.Contains(err.Error(), "belongs to") {
				t.Errorf("the app is not refused for its owner: %v", err)
			}
			if built != 0 {
				t.Errorf("%d runtimes were made for an app that is refused", built)
			}
		})
	}
}
