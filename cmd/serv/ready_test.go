package main

import (
	"fmt"
	"io"
	"net"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// What only the chain and this computer can tell is asked of every app before
// the first paid step: also of the second app, and also when there is no log
// contract yet and the first paid step is that contract.
func TestAllIsAskedBeforeAnythingIsPaid(t *testing.T) {
	theirs, contract := chain.Address{2}, chain.Address{9}.String()
	far := "http://127.0.0.1:1" // nobody answers there
	for _, c := range []struct {
		name, more, contract, apps, says string
		noHome                           bool
	}{
		{name: "the owner of the second app", contract: contract, says: `app "b" belongs to`,
			apps: "{a: {listen: \"127.0.0.1:0\", owner: \"" + theirs.String() + "\"}, b: {listen: \"localhost:0\"}}"},
		{name: "no contract, and an app of somebody else", says: `app "b" does not exist yet`,
			apps: "{a: {listen: \"127.0.0.1:0\"}, b: {listen: \"localhost:0\", owner: \"" + theirs.String() + "\"}}"},
		{name: "no contract, and another address that does not answer", more: "," + far, says: "a node of the chain to agree with",
			apps: "{a: {listen: \"127.0.0.1:0\"}}"},
		{name: "no contract, and no place for the reading key", noHome: true, says: "no folder for the reading key",
			apps: "{a: {listen: \"127.0.0.1:0\"}}"},
	} {
		t.Run(c.name, func(t *testing.T) {
			alone(t)
			t.Setenv("SERV_KEY", accountKey)
			if c.noHome {
				for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
					t.Setenv(name, "")
				}
			}
			url, asked := askedChain(t, theirs)
			dir := folderWith(t, map[string]string{
				"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: %s\n", url+c.more, c.contract, c.apps),
			})
			err := run(t.Context(), []string{"up", "-f", filepath.Join(dir, "serv.yaml")}, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%v; want %q", err, c.says)
			}
			onlyAsked(t, asked())
		})
	}
	t.Run("no contract, and no rent contract", func(t *testing.T) {
		alone(t)
		t.Setenv("SERV_KEY", accountKey)
		url, asked := askedChain(t, theirs)
		err := run(t.Context(), []string{"node", "-addr", "127.0.0.1:0", "-rpc", url, "-rent", chain.Address{8}.String()}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "no rent contract") {
			t.Errorf("serv node: %v; want it to miss the rent contract", err)
		}
		onlyAsked(t, asked())
	})
}

// The code of an app that does not exist yet is tried before the app is
// created: a program that ends without an answer is not paid for.
func TestNewCodeIsTriedBeforeTheAppIsCreated(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	url, asked := askedChain(t, chain.Address{})
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: {shop: {listen: \"127.0.0.1:0\", code: program, check: /health}}\n", url, chain.Address{9}),
		"program":   string(linuxCode),
	}))
	for _, args := range [][]string{{"up"}, {"deploy", "-chain", "default"}} {
		err := run(t.Context(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "tried on a copy of the data and is refused") {
			t.Errorf("serv %v: %v; want the code to be refused", args, err)
		}
	}
	onlyAsked(t, asked())
}

// onlyAsked checks that a chain was asked, and nothing was made ready to be sent.
func onlyAsked(t *testing.T, methods []string) {
	t.Helper()
	if len(methods) == 0 {
		t.Error("the chain was not asked at all")
	}
	for _, m := range methods {
		if m != "eth_chainId" && m != "eth_call" && m != "eth_blockNumber" {
			t.Errorf("it went on to %s: %v", m, methods)
			return
		}
	}
}

// serv node takes its addresses before it asks the chain for anything: one
// that is taken is no reason to pay for a contract and an app.
func TestServNodeTakesItsAddressesFirst(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close() //nolint:errcheck // the test ends here
	at := taken.Addr().String()
	for _, args := range [][]string{{"-addr", at}, {"-addr", "127.0.0.1:0", "-redis", at}} {
		url, asked := askedChain(t, chain.Address{})
		err := run(t.Context(), append([]string{"node", "-rpc", url}, args...), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "listening on "+at) {
			t.Errorf("serv node %v: %v; want the address that is taken", args, err)
		}
		if got := asked(); len(got) != 0 {
			t.Errorf("serv node %v asked the chain first: %v", args, got)
		}
	}
}

// A container without an address would be a database nobody can reach, with no
// word about it.
func TestADatabaseNeedsAnAddress(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	url, asked := askedChain(t, chain.Address{})
	dir := folderWith(t, map[string]string{
		"serv.yaml": "apps: {shop: {listen: \"127.0.0.1:0\", database: db@, build: [no-such-program]}}\n",
	})
	for _, args := range [][]string{
		{"dev", "-addr", "127.0.0.1:0", "-services", "", "-database", "db@"},
		{"node", "-addr", "127.0.0.1:0", "-rpc", url, "-database", "db@"},
		{"up", "-f", filepath.Join(dir, "serv.yaml")}, // before anything is built
	} {
		err := run(t.Context(), args, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), "no address for its clients") || !strings.Contains(err.Error(), "db@127.0.0.1:5433") {
			t.Errorf("serv %v: %v; want it to miss the address and to show one", args, err)
		}
	}
	if got := asked(); len(got) != 0 {
		t.Errorf("the chain was asked %v", got)
	}
	for text, want := range map[string][2]string{"": {}, "127.0.0.1:1": {"", "127.0.0.1:1"}, "db@127.0.0.1:1": {"db", "127.0.0.1:1"}} {
		if container, addr, err := databaseAt(text); err != nil || container != want[0] || addr != want[1] {
			t.Errorf("%q is %q at %q, %v; want %q", text, container, addr, err, want)
		}
	}
}
