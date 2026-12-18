package main

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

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
		n, _, err := openApp(ctx, mine, app, nil, want, &out)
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
		n, _, err := openApp(ctx, theirs, "shop", nil, &privacy{}, &out)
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
		_, _, err := openApp(ctx, theirs, app, nil, want, &out)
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
