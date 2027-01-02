package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/state"
)

// otherKey is the second account of every anvil chain, published by it.
const otherKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

// folderWith is a new folder with these files.
func folderWith(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, text := range files {
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// largeApp is an app that goes to the log in three parts and a commit.
func largeApp(fill byte) []byte {
	return append(app(), section(0, append([]byte("\x04fill"), bytes.Repeat([]byte{fill}, 2*state.MaxValue)...)...)...)
}

// serv deploy without a node, on a real chain: it goes on after the parts of
// a deploy that broke off, writes nothing twice, and keeps to the owner and
// the readers of the app. serv verify then tells its code from another, for
// those who can read the app, without the key of an account.
func TestDeployOnAChain(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	alone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	t.Setenv("SERV_KEY", accountKey)
	mine, err := dialEVM(ctx, url, "", evm.Reading{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	contract := mine.Contract().String()
	code, other := largeApp('a'), largeApp('b')
	named := fmt.Sprintf("{rpc: %q, contract: %q}", url, contract)
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": "chains:\n  local: " + named + "\napps:\n  shop:\n    code: shop.wasm\n  blog:\n    public: true\n    code: shop.wasm\n    site: site\n",
		"one.yaml":  "chain: " + named + "\napps:\n  shop:\n    code: other.wasm\n",
		"shop.wasm": string(code), "other.wasm": string(other), "site/index.html": "<h1>a page",
	}))
	serv := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(ctx, args, &out, &out)
		return out.String(), err
	}
	count := func(app string) uint64 {
		t.Helper()
		n, _, err := mine.Head(ctx, appID(app))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}

	// A deploy that broke off after two of its four entries.
	n, _, err := nodeFor(ctx, mine, "shop", "", nil, privacy{}, chain.Address{}, false, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	entries := state.EncodeApp(code)
	if len(entries) != 4 {
		t.Fatalf("the code goes to the log in %d entries, want 4", len(entries))
	}
	for _, e := range entries[:2] {
		if _, err := n.Write(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	before := count("shop")
	if out, err := serv("deploy", "-chain", "local", "-app", "shop"); err != nil || !strings.Contains(out, "shop: code deployed") {
		t.Fatalf("serv deploy: %v, %s", err, out)
	}
	if got := count("shop") - before; got != 2 {
		t.Errorf("after a deploy that broke off %d entries were written, want the 2 that were missing", got)
	}
	before = count("shop")
	if out, err := serv("deploy", "-chain", "local", "-app", "shop", "shop.wasm"); err != nil || !strings.Contains(out, "code unchanged") || count("shop") != before {
		t.Errorf("the same code again: %v, %d entries more, %s", err, count("shop")-before, out)
	}
	sealed, err := mine.Read(ctx, appID("shop"), 0, 100)
	if err != nil || len(sealed) == 0 {
		t.Fatalf("%d entries, %v", len(sealed), err)
	}
	for _, e := range sealed {
		if bytes.Contains(e.Data, bytes.Repeat([]byte("a"), 100)) {
			t.Errorf("entry %d of a private app holds its code in the open", e.Seq)
		}
	}

	// An app of another account is not written into, unless the file names it.
	t.Setenv("SERV_KEY", otherKey)
	if out, err := serv("deploy", "-chain", "default", "-f", "one.yaml"); err == nil || !strings.Contains(err.Error(), "belongs to "+mine.Address().String()) || count("shop") != before {
		t.Errorf("an app of somebody else: %v, %d entries more, %s", err, count("shop")-before, out)
	}

	// From here on there is no account: who checks needs none.
	t.Setenv("SERV_KEY", "")
	if out, err := serv("deploy", "-chain", "default", "-f", "one.yaml"); err == nil || !strings.Contains(err.Error(), "SERV_KEY") {
		t.Errorf("a deploy without an account: %v, %s", err, out)
	}
	where := fmt.Sprintf("chain %s, contract %s", mine.ChainID(), contract)
	verify := func(app, file string) error {
		out, err := serv("verify", "-rpc", url, "-contract", contract, "-app", app, file)
		if err == nil && !strings.Contains(out, where) {
			t.Errorf("serv verify says %q, and not that it is about %s", out, where)
		}
		return err
	}
	text := manifestOf(t, code)
	for name, data := range map[string]string{"right": text, "wrong": strings.Replace(text, "kind webassembly", "kind linux", 1), "other": manifestOf(t, other)} {
		if err := os.WriteFile(name+".manifest", []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	check := func(app string) {
		t.Helper()
		for _, file := range []string{"shop.wasm", "right.manifest"} {
			if err := verify(app, file); err != nil {
				t.Errorf("%s, %s: %v", app, file, err)
			}
		}
		for file, says := range map[string]string{"other.wasm": "runs other code", "other.manifest": "runs other code", "wrong.manifest": "line 4"} {
			if err := verify(app, file); err == nil || !strings.Contains(err.Error(), says) {
				t.Errorf("%s, %s: %v; want %q", app, file, err, says)
			}
		}
	}
	check("shop") // with the reading key of the owner
	if err := verify("nowhere", "shop.wasm"); err == nil || !strings.Contains(err.Error(), "there is no app") {
		t.Errorf("an app that is not there: %v", err)
	}

	// A public app, with its site: everybody can check it.
	t.Setenv("SERV_KEY", accountKey)
	if out, err := serv("deploy", "-chain", "local", "-app", "blog"); err != nil || !strings.Contains(out, "site of 1 files, 2 entries written") {
		t.Fatalf("a public app: %v, %s", err, out)
	}
	t.Setenv("SERV_KEY", "")
	stranger, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := stranger.Text()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("SERV_READ_KEY", secret)
	check("blog")
	if err := verify("shop", "shop.wasm"); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("a private app, checked by who cannot read it: %v", err)
	}
	t.Run("no place for a reading key", func(t *testing.T) {
		for _, name := range []string{"SERV_READ_KEY", "HOME", "XDG_CONFIG_HOME", "AppData"} {
			t.Setenv(name, "")
		}
		if err := verify("blog", "shop.wasm"); err != nil {
			t.Errorf("a public app: %v", err)
		}
		if err := verify("shop", "shop.wasm"); !errors.Is(err, seal.ErrNoKey) || !strings.Contains(err.Error(), "no folder for the reading key") {
			t.Errorf("a private app: %v", err)
		}
	})
	t.Setenv("SERV_READ_KEY", "")

	// The chain under "chain" of the serv.yaml that is here.
	t.Setenv("SERV_KEY", accountKey)
	if err := os.Rename("one.yaml", "serv.yaml"); err != nil {
		t.Fatal(err)
	}
	if out, err := serv("deploy", "-chain", "default"); err != nil || !strings.Contains(out, "shop: code deployed") {
		t.Errorf("serv deploy in the folder of serv.yaml: %v, %s", err, out)
	}
	if err := verify("shop", "other.wasm"); err != nil {
		t.Error(err)
	}
}

// serv rollback says what it would do and what it costs, and does it when it
// is given the hash; a second time it writes nothing.
func TestRollbackOnAChain(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	alone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Minute)
	defer cancel()
	t.Setenv("SERV_KEY", accountKey)
	mine, err := dialEVM(ctx, url, "", evm.Reading{}, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	contract := mine.Contract().String()
	one, two := largeApp('a'), largeApp('b')
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: {shop: {code: one.wasm}}\n", url, contract),
		"one.wasm":  string(one), "two.wasm": string(two),
	}))
	serv := func(args ...string) (string, error) {
		var out bytes.Buffer
		err := run(ctx, args, &out, &out)
		return out.String(), err
	}
	back := func(args ...string) (string, error) {
		return serv(append([]string{"rollback", "-rpc", url, "-contract", contract, "-app", "shop"}, args...)...)
	}
	count := func() uint64 {
		t.Helper()
		n, _, err := mine.Head(ctx, appID("shop"))
		if err != nil {
			t.Fatal(err)
		}
		return n
	}
	if out, err := back(); err == nil || !strings.Contains(err.Error(), "there is no app") {
		t.Errorf("an app that is not there: %v, %s", err, out)
	}
	if out, err := serv("deploy", "-chain", "default"); err != nil {
		t.Fatal(err, out)
	}
	if out, err := back(); err == nil || !strings.Contains(err.Error(), "nothing to go back to") {
		t.Errorf("an app with one version: %v, %s", err, out)
	}
	if out, err := serv("deploy", "-chain", "default", "two.wasm"); err != nil {
		t.Fatal(err, out)
	}
	hash, entries := fmt.Sprintf("%x", sha256.Sum256(one)), count()
	out, err := back()
	if err != nil || !regexp.MustCompile(`costs 2 entries in the log, at most [1-9][0-9]* wei`).MatchString(out) ||
		!strings.Contains(out, "-to "+hash) || !strings.Contains(out, "What the newer code wrote stays") || count() != entries {
		t.Errorf("without -to: %v, %d entries more, %s", err, count()-entries, out)
	}
	for i, says := range []string{"runs the code of hash " + hash + " again", "already; nothing was written"} {
		if out, err := back("-to", hash); err != nil || !strings.Contains(out, says) || count() != entries+node.RollbackEntries {
			t.Errorf("run %d with -to: %v, %d entries more, %s", i+1, err, count()-entries, out)
		}
	}
	if out, err := serv("verify", "-rpc", url, "-contract", contract, "-app", "shop", "one.wasm"); err != nil {
		t.Errorf("the app runs other code after the rollback: %v, %s", err, out)
	}
	t.Setenv("SERV_KEY", otherKey)
	if out, err := back("-to", hash); err == nil || !strings.Contains(err.Error(), "belongs to") {
		t.Errorf("an app of somebody else: %v, %s", err, out)
	}
}

// Code no node can run is refused before the chain is asked for anything.
func TestDeployOnAChainChecksTheCodeFirst(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	for _, c := range refusedCode {
		t.Run(c.name, func(t *testing.T) {
			url, asked := askedChain(t, chain.Address{})
			t.Chdir(folderWith(t, map[string]string{
				"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: {shop: {code: bad}}\n", url, chain.Address{9}),
				"bad":       string(c.code),
			}))
			for _, args := range [][]string{{"deploy", "-chain", "default"}, {"deploy", "-chain", "default", "bad"}} {
				if err := run(t.Context(), args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), c.reason) {
					t.Errorf("serv %v does not refuse the code for %q: %v", args, c.reason, err)
				}
			}
			if got := asked(); len(got) > 0 {
				t.Errorf("the chain was asked %v", got)
			}
		})
	}
}

// Where a deploy goes and which app is meant is never guessed.
func TestDeployNamesItsTarget(t *testing.T) {
	t.Setenv("SERV_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel() // a case that goes on to a node or a chain stops there
	t.Chdir(folderWith(t, map[string]string{
		"none.yaml":   "apps: {a: {code: app.wasm}}\n",
		"taken.yaml":  "chain: {rpc: x}\nchains: {default: {rpc: x}}\napps: {a: {code: app.wasm}}\n",
		"serv.yaml":   "chain: {rpc: \"http://127.0.0.1:1\", contract: \"0x0900000000000000000000000000000000000000\"}\napps: {a: {code: app.wasm}}\n",
		"many.yaml":   "chain: {rpc: \"http://127.0.0.1:1\"}\nchains: {test: {rpc: \"http://127.0.0.1:1\", contract: \"0x0900000000000000000000000000000000000000\"}, empty: }\napps: {a: {code: app.wasm}, b: {listen: x}}\n",
		"no-rpc":      "chain: {contract: \"\"}\napps: {a: {code: app.wasm}}\n",
		"wrong":       "chain: {rpc: x, name: y}\napps: {a: {code: app.wasm}}\n",
		"compose.yml": "services: {web: {image: x}}\n",
		"app.wasm":    string(app()),
	}))
	for _, c := range []struct {
		args string
		says string
	}{
		{"app.wasm", "reaching the node"}, // never to the chain of serv.yaml by itself
		{"-chain default", "set SERV_KEY"},
		{"-chain default app.wasm", "set SERV_KEY"},
		{"-chain test", `names no chain "test"`},
		{"-chain default -f none.yaml", `has no "chain"`},
		{"-chain default -f taken.yaml", "give it another name"},
		{"-chain main -f many.yaml -app a", `names no chain "main"`},
		{"-chain empty -f many.yaml -app a", `names no chain "empty"`},
		{"-chain test -f many.yaml", "name one with -app (a, b)"},
		{"-chain test -f many.yaml -app c", `has no app "c"`},
		{"-chain test -f many.yaml -app b", "nothing to deploy"},
		{"-chain test -f many.yaml -app a app.wasm", "set SERV_KEY"},
		{"-chain default -f no-rpc", `no "rpc"`},
		{"-chain default -f wrong", "field name not found"},
		{"-chain default -f compose.yml", "compose file"},
		{"-chain default -f missing", "missing"},
		{"-chain default a b", "give one file"},
		{"-f many.yaml app.wasm", "go with -chain"},
	} {
		err := run(ctx, append([]string{"deploy"}, strings.Fields(c.args)...), io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("serv deploy %s: %v; want %q", c.args, err, c.says)
		}
	}
}

// What a file says wrong is found before anything is sent: an app would stay
// on the chain half written.
func TestTheFileIsCheckedBeforeTheChain(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	for _, c := range []struct{ name, chain, app, says string }{
		{"no site", "", "site: sote", "sote"},
		{"a site with a name that is too long", "", "site: long", "too long"},
		{"a reader that is no key", "", "readers: [nobody.pub]", "nobody.pub"},
		{"a check that is no path", "", "check: health", "a path such as /health"},
		{"public, and readers", "", "public: true, readers: [nobody.pub]", `"readers" says nothing`},
		{"an owner that is no address", "", "owner: me", "owner"},
		{"a rent contract that is no address", ", rent: \"0x12\"", "site: site", "the address of the rent contract"},
	} {
		t.Run(c.name, func(t *testing.T) {
			url, asked := askedChain(t, chain.Address{})
			t.Chdir(folderWith(t, map[string]string{
				"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q%s}\napps: {shop: {listen: \"127.0.0.1:0\", code: app.wasm, %s}}\n", url, chain.Address{9}, c.chain, c.app),
				"app.wasm":  string(app()), "site/index.html": "<h1>",
				"long/" + strings.Repeat("d", 200) + "/" + strings.Repeat("f", 200): "a page",
			}))
			for _, args := range [][]string{{"deploy", "-chain", "default"}, {"up"}} {
				if err := run(t.Context(), args, io.Discard, io.Discard); err == nil || !strings.Contains(err.Error(), c.says) {
					t.Errorf("serv %v: %v; want %q", args, err, c.says)
				}
			}
			if got := asked(); len(got) > 0 {
				t.Errorf("the chain was asked %v", got)
			}
		})
	}
}

// What only the chain or this computer can tell is asked before the app is
// created: whether there is a rent contract, and whether there is a place for
// the reading key.
func TestAnAppIsCreatedLast(t *testing.T) {
	for _, c := range []struct{ name, rent, home, says string }{
		{"no rent contract", chain.Address{8}.String(), t.TempDir(), "no rent contract"},
		{"no place for the reading key", "", "", "no folder for the reading key"},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("SERV_KEY", accountKey)
			t.Setenv("SERV_READ_KEY", "")
			for _, name := range []string{"HOME", "XDG_CONFIG_HOME", "AppData"} {
				t.Setenv(name, c.home)
			}
			url, asked := askedChain(t, chain.Address{})
			dir := folderWith(t, map[string]string{
				"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q, rent: %q}\napps: {shop: {listen: \"127.0.0.1:0\"}}\n", url, chain.Address{9}, c.rent),
			})
			err := run(t.Context(), []string{"up", "-f", filepath.Join(dir, "serv.yaml")}, io.Discard, io.Discard)
			if err == nil || !strings.Contains(err.Error(), c.says) {
				t.Errorf("%v; want %q", err, c.says)
			}
			for _, m := range asked() {
				if m != "eth_chainId" && m != "eth_call" {
					t.Errorf("serv up went on to %s", m)
				}
			}
		})
	}
}

// A file or an app that is given and empty, such as a variable of the shell
// that is not set, does not stand for what serv.yaml names.
func TestAnEmptyNameIsNotTheDefault(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	url, asked := askedChain(t, chain.Address{})
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: {shop: {code: app.wasm}}\n", url, chain.Address{9}),
		"app.wasm":  string(app()),
	}))
	for _, args := range [][]string{
		{"deploy", "-chain", "default", ""},
		{"deploy", "-chain", "default", "-app", ""},
		{"deploy", "-chain", "default", "-f", ""},
		{"deploy", "-chain", "", "app.wasm"},
		{"deploy", ""},
		{"manifest", ""},
		{"manifest", "-app", ""},
		{"manifest", "-f", "", "-app", "shop"},
	} {
		var out bytes.Buffer
		if err := run(t.Context(), args, &out, io.Discard); err == nil || !strings.Contains(err.Error(), "is given and is empty") || out.Len() > 0 {
			t.Errorf("serv %q: %v, it printed %q", args, err, out.String())
		}
	}
	if got := asked(); len(got) > 0 {
		t.Errorf("the chain was asked %v", got)
	}
}

// Without the address of a log contract nothing is sent: a new contract, and
// all of the app in it, would be paid for at each run.
func TestADeployNeedsTheContract(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	url, asked := askedChain(t, chain.Address{})
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: \"\"}\nchains: {test: {rpc: %q}}\napps: {shop: {code: app.wasm}}\n", url, url),
		"app.wasm":  string(app()),
	}))
	for _, name := range []string{"default", "test"} {
		err := run(t.Context(), []string{"deploy", "-chain", name}, io.Discard, io.Discard)
		if err == nil || !strings.Contains(err.Error(), `has no "contract"`) || !strings.Contains(err.Error(), "serv up") {
			t.Errorf("-chain %s: %v; want an error that says how to get a contract", name, err)
		}
	}
	if got := asked(); len(got) > 0 {
		t.Errorf("the chain was asked %v", got)
	}
}

// When no node answers, the error names -chain in a folder whose serv.yaml has
// a chain, and only there. Another error is left as it is.
func TestADeployThatFindsNoNode(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	nobody := "http://" + ln.Addr().String()
	if err := ln.Close(); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct{ name, chains, says string }{
		{"a chain", "chain: {rpc: x}\nchains: {test: {rpc: x}}\n", "add -chain default"},
		{"chains alone", "chains: {test: {rpc: x}}\n", "add -chain test"},
		{"none", "", ""},
	} {
		t.Run(c.name, func(t *testing.T) {
			t.Chdir(folderWith(t, map[string]string{"serv.yaml": c.chains + "apps: {a: {code: app.wasm}}\n", "app.wasm": string(app())}))
			failed := giveNode(t.Context(), nobody, "app.wasm", "", io.Discard)
			if failed == nil {
				t.Fatal("a node that is not there took the code")
			}
			got := tellOfChain(failed)
			if !errors.Is(got, failed) || !strings.Contains(got.Error(), c.says) || c.says == "" && got.Error() != failed.Error() {
				t.Errorf("%v; want %q", got, c.says)
			}
			refused := errors.New("node answered 422")
			if got := tellOfChain(refused); got.Error() != refused.Error() {
				t.Errorf("a node that answered: %v", got)
			}
		})
	}
	if tellOfChain(nil) != nil {
		t.Error("a deploy that went well has an error")
	}
}

// A node that does not say that it knows -check would take the code and pass
// over the path, so it is not given the code. One that says so gets both.
func TestACheckNeedsANodeThatKnowsIt(t *testing.T) {
	t.Chdir(folderWith(t, map[string]string{"app.wasm": string(app())}))
	for _, c := range []struct {
		status string
		given  bool
	}{{`{"applied":1}`, false}, {"not found", false}, {`{"applied":1,"checks_deploys":true}`, true}} {
		var got lockedBuffer
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/_serv/status" {
				_, _ = io.WriteString(w, c.status)
				return
			}
			fmt.Fprintf(&got, "%s %s %s", r.Method, r.URL.Path, r.URL.Query().Get("check"))
		}))
		err := run(t.Context(), []string{"deploy", "-node", srv.URL, "-check", "/health?deep=1", "app.wasm"}, io.Discard, io.Discard)
		srv.Close()
		if c.given && (err != nil || got.String() != "POST /_serv/deploy /health?deep=1") {
			t.Errorf("a node that knows it: %v, it was asked %q", err, got.String())
		}
		if !c.given && (err == nil || !strings.Contains(err.Error(), "older serv") || got.String() != "") {
			t.Errorf("status %s: %v, and the node was asked %q", c.status, err, got.String())
		}
	}
}

// A running node says that it knows -check.
func TestANodeSaysThatItChecksDeploys(t *testing.T) {
	srv := httptest.NewServer(newNode(&chain.Mem{}, appID("a"), chain.Address{}, nil).Services())
	t.Cleanup(srv.Close)
	if err := checksDeploys(t.Context(), srv.URL); err != nil {
		t.Error(err)
	}
}

// When a deploy ends while nobody knows what became of what it sent, it says
// so, and that the same command goes on from there.
func TestADeployWhoseOutcomeIsNotKnown(t *testing.T) {
	alone(t)
	t.Setenv("SERV_KEY", accountKey)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client, err := evm.Dial(ctx, fakeChain(t, chain.Address{}), accountKey, chain.Address{9})
	if err != nil {
		t.Fatal(err)
	}
	me := client.Address()
	word := func(b []byte) string {
		digits := hex.EncodeToString(b)
		return strings.Repeat("0", 64-len(digits)) + digits
	}
	var asked lockedBuffer
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		fmt.Fprintln(&asked, call.Method)
		result := map[string]any{
			"eth_chainId":               "0x1",
			"eth_blockNumber":           "0x64",
			"eth_getBlockByNumber":      map[string]any{"number": "0x64", "hash": "0x" + word([]byte{1})},
			"eth_call":                  "0x" + word(me[:]) + word(nil) + word(nil), // an app of this account with no entry
			"eth_getTransactionCount":   "0x0",
			"eth_estimateGas":           "0x5208",
			"eth_gasPrice":              "0x1",
			"eth_sendRawTransaction":    "0x" + word([]byte{2}),
			"eth_getTransactionReceipt": nil, // no block takes it
		}[call.Method]
		if call.Method == "eth_getTransactionReceipt" {
			cancel() // somebody ends serv deploy while it waits
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(srv.Close)
	t.Chdir(folderWith(t, map[string]string{
		"serv.yaml": fmt.Sprintf("chain: {rpc: %q, contract: %q}\napps: {shop: {public: true, code: app.wasm}}\n", srv.URL, chain.Address{9}),
		"app.wasm":  string(app()),
	}))
	var said bytes.Buffer
	err = run(ctx, []string{"deploy", "-chain", "default"}, &said, io.Discard)
	if want := fmt.Sprintf("to chain 1, contract %s, paid by %s\n", chain.Address{9}, me); !strings.Contains(said.String(), want) {
		t.Errorf("it said %q before it spent anything, want %q", said.String(), want)
	}
	if !errors.Is(err, chain.ErrSent) || !strings.Contains(err.Error(), "may still count") || !strings.Contains(err.Error(), "run the same command again") {
		t.Errorf("%v; want an error that says what was sent may count, and what to do", err)
	}
	methods := strings.Fields(asked.String())
	if n := len(slices.DeleteFunc(methods, func(m string) bool { return m != "eth_sendRawTransaction" })); n != 1 {
		t.Errorf("%d transactions were sent, want 1", n)
	}
}
