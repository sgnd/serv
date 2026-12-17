package node

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/state"
)

func readingKey(t *testing.T) *seal.Private {
	t.Helper()
	key, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A private app works as a public one, and the chain holds nothing that can
// be read; a node its owner did not name stops.
func TestAPrivateApp(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{}
	owner, second := chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	at := func(sender chain.Address, key *seal.Private) *Node {
		n := New(c, chain.AppID{7}, sender, nil)
		n.Read(owner, key)
		return n
	}
	a, b := at(owner, mine), at(second, hers)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	if !a.Private() || b.Private() {
		t.Errorf("private: %v, and %v before it read that", a.Private(), b.Private())
	}
	if err := b.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write(ctx, state.EncodeKVSet("customer", []byte("a name nobody may read"))); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, state.EncodeSQL("CREATE TABLE orders (what TEXT); INSERT INTO orders VALUES ('coffee')", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeploySite(ctx, map[string]File{"index.html": {ContentType: "text/html", Data: []byte("<h1>inside only</h1>")}}); err != nil {
		t.Fatal(err)
	}
	// One that means nothing is as bad as it is in a public app.
	if _, err := a.Write(ctx, []byte{255}); !errors.Is(err, state.ErrBadEntry) {
		t.Errorf("a bad entry: %v", err)
	}
	if _, err := a.Write(ctx, state.EncodeSQL("SELECT nonsense", nil)); !errors.Is(err, state.ErrSQL) {
		t.Errorf("bad SQL: %v", err)
	}
	for _, n := range []*Node{a, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		n.View(func(m *state.Machine) {
			if v, _ := m.KV("customer"); string(v) != "a name nobody may read" {
				t.Errorf("the value is %q", v)
			}
		})
	}
	if a.Status() != b.Status() {
		t.Errorf("%+v, %+v", a.Status(), b.Status())
	}
	a.View(func(m *state.Machine) {
		if a.Status().Root == m.Root() {
			t.Error("the root of the state is told, and a guess can be checked with it")
		}
	})

	entries, err := c.Read(ctx, chain.AppID{7}, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		for _, secret := range []string{"customer", "nobody", "orders", "coffee", "INSERT", "index", "inside", "html"} {
			if bytes.Contains(bytes.ToLower(e.Data), []byte(strings.ToLower(secret))) {
				t.Errorf("entry %d tells %q", e.Seq, secret)
			}
		}
	}

	for name, n := range map[string]*Node{"a stranger": at(owner, readingKey(t)), "no key": at(owner, nil)} {
		if err := n.Sync(ctx); !errors.Is(err, seal.ErrNoKey) || n.Status().Applied != 0 {
			t.Errorf("%s: %v, %d entries", name, err, n.Status().Applied)
		}
		if _, err := n.Write(ctx, state.EncodeKVSet("leak", []byte("in the open"))); err == nil {
			t.Errorf("%s writes", name)
		}
		if count, _, _ := c.Head(ctx, chain.AppID{7}); count != uint64(len(entries)) {
			t.Errorf("%s put something on the chain", name)
		}
	}
}

// A node is taken off: it stops, the others go on, and a write sealed at
// that very moment is written again.
func TestAPrivateAppGetsANewKey(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{}
	owner, second := chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	a, again, b := New(c, chain.AppID{7}, owner, nil), New(c, chain.AppID{7}, owner, nil), New(c, chain.AppID{7}, second, nil)
	a.Read(owner, mine)
	again.Read(owner, mine)
	b.Read(owner, hers)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []*Node{again, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil {
		t.Fatal(err)
	}
	if _, err := again.Write(ctx, state.EncodeKVSet("k", []byte("v"))); err != nil { // it did not read the new key yet
		t.Errorf("a write at that moment: %v", err)
	}
	if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("the node that was taken off: %v", err)
	}
	// Named again, it catches up with all it missed.
	if changed, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil || !changed {
		t.Fatalf("%v, %v", changed, err)
	}
	for _, n := range []*Node{a, again, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.Status() != b.Status() {
		t.Errorf("%+v, %+v", a.Status(), b.Status())
	}
	if err := a.Sync(ctx); err != nil || a.Status() != again.Status() {
		t.Errorf("%v: %+v, %+v", err, a.Status(), again.Status())
	}
}
