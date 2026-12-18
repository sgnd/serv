package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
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

// alone gives this process no keys and a folder for settings of its own.
func alone(t *testing.T) (home string) {
	t.Helper()
	home = t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "config"))
	t.Setenv("AppData", filepath.Join(home, "config"))
	t.Setenv("SERV_READ_KEY", "")
	return home
}

func TestTheReadingKeyIsMadeOnce(t *testing.T) {
	home := alone(t)
	if key, err := readingKey(false, t.Output()); key != nil || err != nil {
		t.Fatalf("there is one already: %v", err)
	}
	var out, log, again bytes.Buffer
	if err := run(t.Context(), []string{"key"}, &out, &log); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"key"}, &again, &log); err != nil || again.String() != out.String() {
		t.Errorf("the second time it is another one, %v", err)
	}
	if _, err := seal.ParsePublic(out.String()); err != nil || strings.Contains(out.String()+log.String(), "secret") {
		t.Errorf("it prints %.80q, %v", out.String(), err)
	}
	found := ""
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, _ error) error {
		if d.Name() == "read.key" {
			found = p
		}
		return nil
	})
	info, err := os.Stat(found)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("%q: %v, %v", found, info, err)
	}
	if runtime.GOOS != "windows" { // a key others can read is told about
		if err := os.Chmod(found, 0o644); err != nil {
			t.Fatal(err)
		}
		log.Reset()
		if err := run(t.Context(), []string{"key"}, &again, &log); err != nil || !strings.Contains(log.String(), "chmod 600") {
			t.Errorf("%v, %s", err, log.String())
		}
	}
	if err := os.WriteFile(found, []byte("serv-read-secret-12"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := run(t.Context(), []string{"key"}, &out, &log); err == nil {
		t.Error("a broken key is replaced or taken")
	}
}

// On a chain: an app is private unless its owner says otherwise, and who
// reads it is who the owner names.
func TestPrivateAppsOnAChain(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	alone(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	// The first two accounts of every anvil chain, published by it.
	t.Setenv("SERV_KEY", "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	var out bytes.Buffer
	mine, err := dialEVM(ctx, url, "", &out)
	if err != nil {
		t.Fatal(err)
	}
	open := func(app string, want *privacy) (*node.Node, error) {
		n, _, err := nodeFor(ctx, mine, app, "", nil, *want, chain.Address{}, &out) // as serv up does
		return n, err
	}
	a, err := open("shop", &privacy{})
	if err != nil {
		t.Fatal(err)
	}
	if !a.Private() || !strings.Contains(out.String(), "Keep a copy") {
		t.Errorf("private: %v; it says %s", a.Private(), out.String())
	}
	if _, err := a.Write(ctx, state.EncodeKVSet("customer", []byte("nobody may read this"))); err != nil {
		t.Fatal(err)
	}

	t.Setenv("SERV_KEY", "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d")
	theirs, err := dialEVM(ctx, url, mine.Contract().String(), &out)
	if err != nil {
		t.Fatal(err)
	}
	other, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	secret, err := other.Text()
	if err != nil {
		t.Fatal(err)
	}
	second := func() (*node.Node, error) {
		t.Setenv("SERV_READ_KEY", secret)
		defer t.Setenv("SERV_READ_KEY", "")
		n, _, err := openApp(ctx, theirs, "shop", nil, &privacy{}, chain.Address{}, &out) // as serv node does
		return n, err
	}
	if _, err := second(); !errors.Is(err, seal.ErrNoKey) || !strings.Contains(err.Error(), "serv key") {
		t.Errorf("somebody else: %v", err)
	}
	readers, err := readersFrom([]string{"node.pub"}, func(string) ([]byte, error) { return []byte(other.Public().String() + "\n"), nil })
	if err != nil {
		t.Fatal(err)
	}
	if a, err = open("shop", &privacy{readers: readers}); err != nil {
		t.Fatal(err)
	}
	b, err := second()
	if err != nil {
		t.Fatal(err)
	}
	if a.Status() != b.Status() {
		t.Errorf("%+v, %+v", a.Status(), b.Status())
	}
	b.View(func(m *state.Machine) {
		if v, _ := m.KV("customer"); string(v) != "nobody may read this" {
			t.Errorf("it reads %q", v)
		}
	})
	if a, err = open("shop", &privacy{}); err != nil { // without the reader
		t.Fatal(err)
	}
	if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("who was taken off: %v", err)
	}
	if _, err := open("shop", &privacy{public: true}); err == nil {
		t.Error("a private app becomes public")
	}

	entries, err := mine.Read(ctx, appID("shop"), 0, 100)
	if err != nil || len(entries) != 4 {
		t.Fatalf("%d entries, %v", len(entries), err)
	}
	for _, e := range entries {
		if bytes.Contains(e.Data, []byte("customer")) || bytes.Contains(e.Data, []byte("nobody")) {
			t.Errorf("entry %d can be read by anybody", e.Seq)
		}
	}

	p, err := open("blog", &privacy{public: true})
	if err != nil || p.Private() {
		t.Fatalf("a public app: %v", err)
	}
	if _, err := p.Write(ctx, state.EncodeKVSet("a", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := open("blog", &privacy{}); err == nil || !strings.Contains(err.Error(), "public: true") {
		t.Errorf("it becomes private: %v", err)
	}

	// Somebody else took the name, and lets this account write to it.
	theirOpen := func(app string, want *privacy) error {
		t.Setenv("SERV_READ_KEY", secret)
		defer t.Setenv("SERV_READ_KEY", "")
		_, _, err := openApp(ctx, theirs, app, nil, want, chain.Address{}, &out)
		return err
	}
	if err := mine.CreateApp(ctx, appID("taken")); err != nil {
		t.Fatal(err)
	}
	for _, app := range []string{"taken", "blog"} {
		if err := theirOpen(app, &privacy{}); err == nil {
			t.Errorf("%s: what is meant to be private goes into an open app of somebody else", app)
		}
	}
	if err := theirOpen("blog", &privacy{public: true}); err != nil {
		t.Errorf("a public app of somebody else: %v", err)
	}

	// Somebody else takes a name first, names this reading key and lets this
	// account write: what serv up writes would be sealed with their data key.
	me, err := readingKey(false, &out)
	if err != nil || me == nil {
		t.Fatalf("the reading key of this computer: %v", err)
	}
	if err := theirOpen("api", &privacy{readers: []seal.Public{me.Public()}}); err != nil {
		t.Fatal(err)
	}
	addr := mine.Address()
	allow := evm.CallData("setWriter(bytes32,address,bool)", evm.Bytes32(appID("api")), evm.Word(addr[:]), evm.Word([]byte{1}))
	if err := theirs.Send(ctx, theirs.Contract(), allow); err != nil {
		t.Fatal(err)
	}
	if _, err := open("api", &privacy{}); err == nil || !strings.Contains(err.Error(), "owner: "+theirs.Address().String()) {
		t.Errorf("serv up writes into an app of somebody else: %v", err)
	}
	// When the file names that account, it is meant.
	out.Reset()
	shared, _, err := nodeFor(ctx, mine, "api", "", nil, privacy{}, theirs.Address(), &out)
	if err != nil || !shared.Private() || !strings.Contains(out.String(), "not to your account") {
		t.Fatalf("an app the file says is of somebody else: %v, %s", err, out.String())
	}
	if _, _, err := nodeFor(ctx, mine, "shop", "", nil, privacy{}, theirs.Address(), &out); err == nil {
		t.Error("the file names another owner than the one the app has")
	}
	if _, _, err := nodeFor(ctx, mine, "nowhere", "", nil, privacy{}, theirs.Address(), &out); err == nil {
		t.Error("an app the file says is of somebody else is created")
	}
	if who, err := mine.Owner(ctx, appID("nowhere")); err != nil || who != (chain.Address{}) {
		t.Errorf("nowhere belongs to %s, %v", who, err)
	}

	// Without a word about readers they stay; with a list, who is missing is named.
	if _, err := open("shop", &privacy{readers: readers}); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if _, err := open("shop", &privacy{keep: true}); err != nil || out.Len() > 0 {
		t.Errorf("%v, %s", err, out.String())
	}
	if _, err := open("shop", &privacy{}); err != nil || !strings.Contains(out.String(), "taken off, they read nothing that comes after this: "+other.Public().Name()) {
		t.Errorf("%v, %s", err, out.String())
	}
}

// serv up writes only into an app of its account, or of the one its file
// names: anybody can take a name first and name your reading key.
func TestAnAppOfSomebodyElse(t *testing.T) {
	me, them, nobody := chain.Address{1}, chain.Address{2}, chain.Address{}
	for _, c := range []struct {
		name        string
		owner, must chain.Address
		ok          bool
		says        string
	}{
		{"mine", me, me, true, ""},
		{"new", nobody, me, true, ""},
		{"serv node", them, nobody, true, ""},
		{"serv node, new", nobody, nobody, true, ""},
		{"named", them, them, true, ""},
		{"taken", them, me, false, `"owner: 0x0200000000000000000000000000000000000000"`},
		{"named, new", nobody, them, false, "does not exist yet"},
		{"named, of another", me, them, false, "not to 0x02"},
	} {
		err := belongs("api", c.owner, me, c.must)
		if (err == nil) != c.ok || err != nil && !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", c.name, err)
		}
	}
	for text, ok := range map[string]bool{"": true, "0x0200000000000000000000000000000000000000": true, "0x0000000000000000000000000000000000000000": false, "0x02": false} {
		if _, err := ownerFrom(text); (err == nil) != ok {
			t.Errorf("owner %q: %v", text, err)
		}
	}
}

// A secret key in the wrong place is not shown.
func TestASecretKeyAmongTheReaders(t *testing.T) {
	_, err := readersFrom([]string{"serv-read-secret-0123456789"}, func(name string) ([]byte, error) { return nil, errors.New(name) })
	if err == nil || strings.Contains(err.Error(), "0123456789") {
		t.Errorf("it says %v", err)
	}
}

func TestAReadingKeyThatLeadsNowhere(t *testing.T) {
	alone(t)
	dir, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "serv"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("nothing", filepath.Join(dir, "serv", "read.key")); err != nil {
		t.Skip(err)
	}
	if key, err := readingKey(true, t.Output()); key != nil || err == nil {
		t.Errorf("%v, %v", key, err)
	}
}

// A program that serv starts on this computer, such as docker, gets neither
// key of serv, and the rest of the environment as it is.
func TestProgramsGetNoKeys(t *testing.T) {
	t.Setenv("SERV_KEY", "the key of the account")
	t.Setenv("SERV_READ_KEY", "serv-read-secret-0123456789")
	t.Setenv("SERV_TEST_OTHER", "kept")
	env := withoutKey()
	for _, kv := range env {
		if name, _, _ := strings.Cut(kv, "="); name == "SERV_KEY" || name == "SERV_READ_KEY" {
			t.Errorf("a program gets %s", name)
		}
	}
	if !slices.Contains(env, "SERV_TEST_OTHER=kept") {
		t.Error("a program loses the rest of the environment")
	}
}

// The reading key, in its file or in SERV_READ_KEY, is among what the files
// of a compose app may not hold, also when only its digits were copied; no
// container sees SERV_READ_KEY as a variable.
func TestComposeLooksForTheReadingKey(t *testing.T) {
	alone(t)
	key, err := readingKey(true, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	other, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close() //nolint:errcheck // read only
	for _, k := range []*seal.Private{key, other} {
		text, err := k.Text()
		if err != nil {
			t.Fatal(err)
		}
		if k == other {
			t.Setenv("SERV_READ_KEY", text)
		}
		env, keys, err := composeEnv(root, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(keys, text) || !slices.Contains(keys, text[len(seal.PrivateMark):]) {
			t.Errorf("a reading key is not looked for: %d texts", len(keys))
		}
		if _, ok := env("SERV_READ_KEY"); ok {
			t.Error("a container can name SERV_READ_KEY")
		}
	}
}
