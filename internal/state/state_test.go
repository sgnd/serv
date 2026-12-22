package state

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

func apply(t *testing.T, m *Machine, time uint64, data []byte) Result {
	t.Helper()
	r, err := m.Apply(chain.Entry{Time: time, Data: data})
	if err != nil {
		t.Fatalf("Apply: %v", err)
	}
	return r
}

func TestKV(t *testing.T) {
	var m Machine
	apply(t, &m, 0, EncodeKVSet("a", []byte("1")))
	apply(t, &m, 0, EncodeKVSet("a", []byte("2")))
	if v, ok := m.KV("a"); !ok || string(v) != "2" {
		t.Fatalf("KV(a) = %q, %v; want 2, true", v, ok)
	}
	apply(t, &m, 0, EncodeKVDel("a"))
	if _, ok := m.KV("a"); ok {
		t.Fatal("KV(a) found after delete")
	}
	if m.Root() != (&Machine{}).Root() {
		t.Fatal("root after set and delete differs from the empty root")
	}
}

func TestCacheExpiresByChainTime(t *testing.T) {
	var m Machine
	apply(t, &m, 100, EncodeCacheSet("k", []byte("v"), 10))
	if v, ok := m.Cache("k", 109); !ok || string(v) != "v" {
		t.Fatalf("Cache at 109 = %q, %v; want v, true", v, ok)
	}
	if _, ok := m.Cache("k", 110); ok {
		t.Fatal("Cache at 110 still found; it expires at 110")
	}
}

func TestQueueIsFirstInFirstOut(t *testing.T) {
	var m Machine
	apply(t, &m, 0, EncodeQueuePush("jobs", []byte("one")))
	apply(t, &m, 0, EncodeQueuePush("jobs", []byte("two")))
	if n := m.QueueLen("jobs", 0); n != 2 {
		t.Fatalf("QueueLen = %d, want 2", n)
	}
	for _, want := range []string{"one", "two"} {
		if r := apply(t, &m, 0, EncodeQueuePop("jobs")); !r.Found || string(r.Value) != want {
			t.Fatalf("pop = %q, %v; want %s, true", r.Value, r.Found, want)
		}
	}
	if r := apply(t, &m, 0, EncodeQueuePop("jobs")); r.Found {
		t.Fatalf("pop on an empty queue found %q", r.Value)
	}
}

func TestBlobIsAddressedByItsHash(t *testing.T) {
	var m Machine
	data := []byte("picture")
	r := apply(t, &m, 0, EncodeBlobPut(data))
	sum := sha256.Sum256(data)
	if !bytes.Equal(r.Value, sum[:]) {
		t.Fatalf("blob address = %x, want %x", r.Value, sum)
	}
	if v, ok := m.Blob(sum); !ok || !bytes.Equal(v, data) {
		t.Fatalf("Blob = %q, %v", v, ok)
	}
}

func TestBadEntryChangesNothing(t *testing.T) {
	long := make([]byte, MaxKey+1)
	for i := range long {
		long[i] = 'x'
	}
	cases := map[string][]byte{
		"empty":             {},
		"unknown operation": {99},
		"truncated field":   {OpKVSet, 5, 'a'},
		"trailing bytes":    append(EncodeKVDel("a"), 0),
		"empty key":         EncodeKVSet("", []byte("v")),
		"NUL in name":       EncodeQueuePush("a\x00b", []byte("v")),
		"key too long":      EncodeKVSet(string(long), nil),
		"value too long":    EncodeKVSet("a", make([]byte, MaxValue+1)),
		"huge length":       {OpKVSet, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x01},
		// The parts and commits of code before v0.22.0 had neither.
		"part without its hash":   {OpAppChunk, 4, 'c', 'o', 'd', 'e'},
		"part with a short hash":  append([]byte{OpAppChunk, 31}, make([]byte, 31+2)...),
		"commit without its size": append([]byte{OpAppCommit, 32}, make([]byte, 32)...),
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			var m Machine
			apply(t, &m, 0, EncodeKVSet("keep", []byte("v")))
			before := m.Root()
			if _, err := m.Apply(chain.Entry{Data: data}); !errors.Is(err, ErrBadEntry) {
				t.Fatalf("Apply error = %v, want ErrBadEntry", err)
			}
			if m.Root() != before {
				t.Fatal("a bad entry changed the state")
			}
		})
	}
}

func TestReadsReturnCopies(t *testing.T) {
	var m Machine
	apply(t, &m, 0, EncodeKVSet("a", []byte("value")))
	v, _ := m.KV("a")
	v[0] = 'X'
	if got, _ := m.KV("a"); string(got) != "value" {
		t.Fatalf("state changed through a returned slice: %q", got)
	}
}

func FuzzApplyNeverPanics(f *testing.F) {
	f.Add(EncodeKVSet("a", []byte("b")))
	f.Add(EncodeCacheSet("a", []byte("b"), ^uint64(0)))
	f.Add(EncodeQueuePop("q"))
	f.Add([]byte{OpBlobPut, 0xff})
	f.Fuzz(func(t *testing.T, data []byte) {
		var m Machine
		_, _ = m.Apply(chain.Entry{Time: ^uint64(0) - 1, Data: data}) // only a panic fails this test
		m.Root()
	})
}

// Code comes in parts. A part costs what it is, not what came before it.
func TestCodeInParts(t *testing.T) {
	m := &Machine{}
	code := bytes.Repeat([]byte("0123456789"), 1000)
	sum := sha256.Sum256(code)
	for i, part := range slices.Collect(slices.Chunk(code, 7)) {
		apply(t, m, 1, EncodeAppChunk(sum, uint64(7*i), part))
	}
	if _, err := m.Apply(chain.Entry{Data: EncodeAppChunk(sum, uint64(len(code)), nil)}); err == nil {
		t.Error("a part with nothing in it is taken")
	}
	apply(t, m, 1, EncodeAppCommit(sum, uint64(len(code))))
	if !bytes.Equal(m.data.at(pApp+"code"), code) {
		t.Error("the code differs")
	}
	for k := range m.data.from(pApp + "part") {
		t.Errorf("%q is left", k)
	}
	// Bytes that are not the code of the hash they name are not taken.
	other := sha256.Sum256([]byte("y"))
	apply(t, m, 1, EncodeAppChunk(other, 0, []byte("x")))
	if _, err := m.Apply(chain.Entry{Data: EncodeAppCommit(other, 1)}); !errors.Is(err, ErrBadApp) {
		t.Errorf("commit of bytes that are not the code: %v, want ErrBadApp", err)
	}
	if got, _ := m.AppHash(); got != sum {
		t.Error("the app changed")
	}
}

// codeOf is code of three parts, all of them the byte b.
func codeOf(b byte) []byte { return bytes.Repeat([]byte{b}, 2*MaxValue+1) }

// A deploy that broke off leaves its parts behind. The next deploy starts
// clean: it does not take them for the first parts of its own code, and
// none of them stays, also when it has fewer parts.
func TestADeployStartsClean(t *testing.T) {
	for _, code := range [][]byte{codeOf('b'), []byte("b")} {
		m := &Machine{}
		broken := EncodeApp(codeOf('a'))
		apply(t, m, 1, broken[0])
		apply(t, m, 1, broken[1])
		for _, e := range EncodeApp(code) {
			apply(t, m, 1, e)
		}
		if got, _ := m.AppHash(); got != sha256.Sum256(code) {
			t.Errorf("the app is code of hash %x, want the code deployed last", got)
		}
		for k := range m.data.from(pApp + "part") {
			t.Errorf("after code of %d bytes, %q is left", len(code), k)
		}
	}
}

// Two deploys at once: their entries come in turns. The deploy that began
// last is the app, whole; each entry of the other that comes after it is
// refused and changes nothing. A fresh machine that replays the same entries
// comes to the same state.
func TestTwoDeploysAtOnce(t *testing.T) {
	a, b := EncodeApp(codeOf('a')), EncodeApp(codeOf('b'))
	orders := map[string][][]byte{
		"a begins, b begins, a goes on":   {a[0], b[0], a[1], b[1], a[2], b[2], a[3], b[3]},
		"a has all its parts, then b":     {a[0], a[1], a[2], b[0], a[3], b[1], b[2], b[3]},
		"a commits as b is half way":      {b[0], a[0], b[1], a[1], a[2], a[3], b[2], b[3]},
		"the same code twice":             {a[0], a[1], a[0], a[2], a[3], a[1], a[2], a[3]},
		"b commits in a's first part gap": {a[0], b[0], b[1], b[2], b[3], a[1], a[2], a[3]},
	}
	for name, entries := range orders {
		t.Run(name, func(t *testing.T) {
			m, replay := &Machine{}, &Machine{}
			var hashes [][32]byte
			for _, e := range entries {
				before := m.Root()
				res, err := m.Apply(chain.Entry{Time: 1, Data: e})
				if _, again := replay.Apply(chain.Entry{Time: 1, Data: e}); (err == nil) != (again == nil) {
					t.Fatalf("a replay of the entry gives %v, the first run %v", again, err)
				}
				switch {
				case errors.Is(err, ErrOtherDeploy):
					if m.Root() != before {
						t.Error("a refused entry changed the state")
					}
				case err != nil:
					t.Fatalf("an entry failed with %v, want it taken or refused as of another deploy", err)
				case e[0] == OpAppCommit:
					hashes = append(hashes, [32]byte(res.Value))
				}
			}
			got, ok := m.AppHash()
			if !ok || len(hashes) == 0 || got != hashes[len(hashes)-1] {
				t.Fatalf("the app is %x (%v), want the code committed last of %x", got, ok, hashes)
			}
			if got != sha256.Sum256(codeOf('a')) && got != sha256.Sum256(codeOf('b')) {
				t.Errorf("the app is code of hash %x: neither deploy", got)
			}
			if !bytes.Equal(m.data.at(pApp+"code"), codeOf('a')) && !bytes.Equal(m.data.at(pApp+"code"), codeOf('b')) {
				t.Error("the code is a mix of the two")
			}
			if m.Root() != replay.Root() {
				t.Error("a replay of the log comes to another state")
			}
		})
	}
}

// A part names the code it is of and where in it it goes. Only the first
// part of a deploy begins one; another part must come right after the last.
func TestAPartGoesWhereItSays(t *testing.T) {
	code := codeOf('a')
	sum, size := sha256.Sum256(code), uint64(len(code))
	parts := EncodeApp(code)
	for _, c := range []struct {
		name  string
		after int // parts of the deploy written before it
		entry []byte
	}{
		{"a part with no deploy begun", 0, parts[1]},
		{"a part that skips one", 1, parts[2]},
		{"a part that comes again", 2, parts[1]},
		{"a part of other code", 1, EncodeAppChunk(sha256.Sum256(nil), MaxValue, code[MaxValue:2*MaxValue])},
		{"a commit with no deploy begun", 0, EncodeAppCommit(sum, size)},
		{"a commit of other code", 3, EncodeAppCommit(sha256.Sum256(code[1:]), size-1)},
		{"a commit before the last part", 2, EncodeAppCommit(sum, size)},
		{"a commit of another size", 3, EncodeAppCommit(sum, size+1)},
	} {
		t.Run(c.name, func(t *testing.T) {
			m := &Machine{}
			for _, e := range parts[:c.after] {
				apply(t, m, 1, e)
			}
			before := m.Root()
			if _, err := m.Apply(chain.Entry{Time: 1, Data: c.entry}); !errors.Is(err, ErrOtherDeploy) {
				t.Errorf("it gives %v, want ErrOtherDeploy", err)
			}
			if m.Root() != before {
				t.Error("it changed the state")
			}
			if c.after < 3 {
				return
			}
			if _, err := m.Apply(chain.Entry{Time: 1, Data: parts[3]}); err != nil {
				t.Errorf("the deploy that was begun does not go on: %v", err)
			}
		})
	}
}
