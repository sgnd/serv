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
	for part := range slices.Chunk(code, 7) {
		apply(t, m, 1, EncodeAppChunk(part))
	}
	if _, err := m.Apply(chain.Entry{Data: EncodeAppChunk(nil)}); err == nil {
		t.Error("a part with nothing in it is taken")
	}
	sum := sha256.Sum256(code)
	apply(t, m, 1, EncodeAppCommit(sum))
	if !bytes.Equal(m.data.at(pApp+"code"), code) {
		t.Error("the code differs")
	}
	for k := range m.data.from(pApp + "part") {
		t.Errorf("%q is left", k)
	}
	// Parts of code that was not meant are gone as well.
	apply(t, m, 1, EncodeAppChunk([]byte("x")))
	if _, err := m.Apply(chain.Entry{Data: EncodeAppCommit(sum)}); err == nil {
		t.Error("other code is taken")
	}
	if many, size := m.parts(); many != 0 || size != 0 {
		t.Errorf("%d parts of %d bytes are left", many, size)
	}
}
