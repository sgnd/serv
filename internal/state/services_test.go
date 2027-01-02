package state

import (
	"bytes"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// callOn is the Store of a call at the time now on m.
func callOn(m *Machine, now uint64) *overlay {
	return &overlay{m: m, writes: map[string][]byte{}, now: now}
}

// A listing gives what a sorted list of the keys of the machine and of the
// call gives: whatever the prefix, the key it goes on after and where it ends,
// and nothing of the other services.
func TestListAgreesWithASortedList(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	word := func(least int) string {
		w := ""
		for range least + r.IntN(4-least) {
			i := r.IntN(4)
			w += "ab/\x00"[i : i+1]
		}
		return w
	}
	for range 2000 {
		m, want := &Machine{}, map[string]bool{}
		for range r.IntN(30) {
			k := word(1)
			m.set(pKV+k, []byte("v"))
			m.set(pCache+k, []byte("12345678v"))
			m.set(pMeta+k, make([]byte, 16))
			want[k] = true
		}
		o := callOn(m, 1)
		for range r.IntN(20) {
			k := word(1)
			var err error
			if want[k] = r.IntN(2) == 0; want[k] {
				err = o.Set(k, []byte("w"))
			} else {
				err = o.Del(k)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		prefix, after, most := word(0), word(0), 1+r.IntN(30)
		var wanted []string
		for _, k := range slices.Sorted(maps.Keys(want)) {
			if want[k] && strings.HasPrefix(k, prefix) && k > after && len(wanted) < most {
				wanted = append(wanted, k)
			}
		}
		var got []string
		o.List(prefix, after, func(key string) bool {
			got = append(got, key)
			return len(got) < most
		})
		if !slices.Equal(got, wanted) {
			t.Fatalf("prefix %q after %q, at most %d: %q, want %q", prefix, after, most, got, wanted)
		}
	}
}

// A listing pays for the keys it passes and for the writes of its call, not
// for all that the app stores.
func TestAListLooksOnlyAtWhatItPasses(t *testing.T) {
	m := &Machine{}
	for i := range 1000 {
		m.set(pKV+"a/"+string([]byte{'0' + byte(i/100), '0' + byte(i/10%10), '0' + byte(i%10)}), []byte("v"))
	}
	for _, k := range []string{"b/1", "b/2", "c"} {
		m.set(pKV+k, []byte("v"))
	}
	o := callOn(m, 1)
	if err := o.Set("b/3", []byte("v")); err != nil {
		t.Fatal(err)
	}
	if err := o.Del("b/1"); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		name, prefix, after string
		most                int
		first               string
		keys, looked        int
	}{
		{"all of a few", "b/", "", 100, "b/2", 2, 2 + 2},
		{"a part of many", "a/", "a/499", 10, "a/500", 10, 2 + 10},
		{"nothing", "x", "", 100, "", 0, 2},
		{"after the last", "a/", "a/999", 100, "", 0, 2},
	} {
		var got []string
		looked := o.List(c.prefix, c.after, func(key string) bool {
			got = append(got, key)
			return len(got) < c.most
		})
		if len(got) != c.keys || looked != c.looked || len(got) > 0 && got[0] != c.first {
			t.Errorf("%s: %d keys %q, %d looked at; want %d from %q, %d", c.name, len(got), got, looked, c.keys, c.first, c.looked)
		}
	}
}

// What a call writes to a service is what the entries of the log for it write
// at the same time, byte for byte.
func TestACallWritesWhatTheEntriesWrite(t *testing.T) {
	for _, c := range []struct {
		name    string
		entries [][]byte
		calls   func(o *overlay) error
	}{
		{"cache", [][]byte{EncodeCacheSet("k", []byte("old"), 5), EncodeCacheSet("k", []byte("v"), 60), EncodeCacheSet("ever", nil, never)},
			func(o *overlay) error {
				return errors.Join(o.CacheSet("k", []byte("old"), 5), o.CacheSet("k", []byte("v"), 60), o.CacheSet("ever", nil, never))
			}},
		{"queue", [][]byte{EncodeQueuePop("q"), EncodeQueuePush("q", []byte("one")), EncodeQueuePush("q", []byte("two")), EncodeQueuePop("q"), EncodeQueuePush("other", nil)},
			func(o *overlay) error {
				_, _, none := o.QueuePop("q", 100)
				push := errors.Join(o.QueuePush("q", []byte("one")), o.QueuePush("q", []byte("two")))
				_, _, pop := o.QueuePop("q", 100)
				return errors.Join(none, push, pop, o.QueuePush("other", nil))
			}},
		{"blobs", [][]byte{EncodeBlobPut([]byte("one")), EncodeBlobPut([]byte("one")), EncodeBlobPut(nil)},
			func(o *overlay) error {
				_, first := o.BlobPut([]byte("one"))
				_, again := o.BlobPut([]byte("one"))
				_, empty := o.BlobPut(nil)
				return errors.Join(first, again, empty)
			}},
	} {
		t.Run(c.name, func(t *testing.T) {
			log, m := &Machine{}, &Machine{}
			for _, e := range c.entries {
				if _, err := log.Apply(chain.Entry{Time: 100, Data: e}); err != nil {
					t.Fatal(err)
				}
			}
			o := callOn(m, 100)
			if err := c.calls(o); err != nil {
				t.Fatal(err)
			}
			if m.Root() != (&Machine{}).Root() {
				t.Error("the machine changed before the call ended")
			}
			o.commit()
			if m.Root() != log.Root() {
				t.Error("the call and the entries leave different states")
			}
		})
	}
}

// A cached value runs out by the time of the call, and a call sees what it
// cached itself.
func TestACallReadsTheCacheAtItsTime(t *testing.T) {
	m := &Machine{}
	o := callOn(m, 100)
	if err := o.CacheSet("k", []byte("v"), 10); err != nil {
		t.Fatal(err)
	}
	if v, ok := o.CacheGet("k"); !ok || string(v) != "v" {
		t.Errorf("the call that cached it finds %q, %v", v, ok)
	}
	if v, ok := callOn(m, 100).CacheGet("k"); ok {
		t.Errorf("another call finds %q before the first ended", v)
	}
	o.commit()
	if v, ok := callOn(m, 109).CacheGet("k"); !ok || string(v) != "v" {
		t.Errorf("at 109: %q, %v", v, ok)
	}
	if v, ok := callOn(m, 110).CacheGet("k"); ok {
		t.Errorf("at 110 it is still there: %q", v)
	}
}

// What an entry of the log may not write, a call may not write to a service:
// it writes nothing.
func TestAServiceRefuses(t *testing.T) {
	long, large := strings.Repeat("k", MaxKey+1), make([]byte, MaxValue+1)
	for name, write := range map[string]func(o *overlay) error{
		"cache: no key":           func(o *overlay) error { return o.CacheSet("", nil, 1) },
		"cache: a key with NUL":   func(o *overlay) error { return o.CacheSet("a\x00b", nil, 1) },
		"cache: a key too long":   func(o *overlay) error { return o.CacheSet(long, nil, 1) },
		"cache: a value too long": func(o *overlay) error { return o.CacheSet("k", large, 1) },
		"cache: for no time":      func(o *overlay) error { return o.CacheSet("k", nil, 0) },
		"queue: no name":          func(o *overlay) error { return o.QueuePush("", nil) },
		"queue: a name with NUL":  func(o *overlay) error { return o.QueuePush("a\x00b", nil) },
		"queue: a name too long":  func(o *overlay) error { return o.QueuePush(long, nil) },
		"queue: a long message":   func(o *overlay) error { return o.QueuePush("q", large) },
		"queue: a pop of no name": func(o *overlay) error { _, _, err := o.QueuePop("", 100); return err },
		"blobs: a blob too long":  func(o *overlay) error { _, err := o.BlobPut(make([]byte, MaxBlob+1)); return err },
	} {
		o := callOn(&Machine{}, 1)
		if err := write(o); err == nil || len(o.writes) != 0 {
			t.Errorf("%s: %v, with %d writes", name, err, len(o.writes))
		}
	}
}

// All that a call writes counts towards the most it may write, also one value
// over another.
func TestTheWritesToTheServicesAreBounded(t *testing.T) {
	value := make([]byte, MaxValue)
	for name, write := range map[string]func(o *overlay) error{
		"cache": func(o *overlay) error { return o.CacheSet("k", value, 1) },
		"queue": func(o *overlay) error { return o.QueuePush("q", value) },
		"blobs": func(o *overlay) error { _, err := o.BlobPut(value); return err },
	} {
		o := callOn(&Machine{}, 1)
		most := MaxWritten/MaxValue + 1
		n := 0
		for n < most && write(o) == nil {
			n++
		}
		if n == most || n < most*9/10 {
			t.Errorf("%s: %d values of %d bytes were taken", name, n, MaxValue)
		}
	}
}

// A call takes the messages that were there first, then its own, each once.
// One that has no room stays, and so does the queue beside it. Until the call
// ends, another one finds the queue as it was.
func TestACallPopsInOrder(t *testing.T) {
	m := &Machine{}
	for _, message := range []string{"first", "second"} {
		apply(t, m, 1, EncodeQueuePush("q", []byte(message)))
	}
	apply(t, m, 1, EncodeQueuePush("q2", []byte("of another queue")))
	o := callOn(m, 2)
	if err := o.QueuePush("q", []byte("third")); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		room int
		want string
		ok   bool
	}{
		{4, "first", true}, // it stays
		{5, "first", true},
		{5, "second", true}, // it stays
		{6, "second", true},
		{100, "third", true},
		{100, "", false},
		{100, "", false},
	} {
		message, ok, err := o.QueuePop("q", c.room)
		if err != nil || ok != c.ok || string(message) != c.want {
			t.Fatalf("with room for %d: %q, %v, %v; want %q, %v", c.room, message, ok, err, c.want, c.ok)
		}
	}
	if n := m.QueueLen("q", 2); n != 2 {
		t.Errorf("before the call ended %d messages are left, want 2", n)
	}
	o.commit()
	if n, other := m.QueueLen("q", 2), m.QueueLen("q2", 2); n != 0 || other != 1 {
		t.Errorf("after the call %d messages are left and %d in the other queue, want 0 and 1", n, other)
	}
}

// A blob is found by the SHA-256 of its data: by the call that kept it, and by
// others once that call ended.
func TestACallFindsBlobsByTheirHash(t *testing.T) {
	m := &Machine{}
	data := []byte("picture")
	o := callOn(m, 1)
	sum, err := o.BlobPut(data)
	if err != nil || sum != sha256.Sum256(data) {
		t.Fatalf("kept under %x, %v", sum, err)
	}
	if v, ok := o.BlobGet(sum); !ok || !bytes.Equal(v, data) {
		t.Errorf("the call that kept it finds %q, %v", v, ok)
	}
	if v, ok := callOn(m, 1).BlobGet(sum); ok {
		t.Errorf("another call finds %q before the first ended", v)
	}
	o.commit()
	if v, ok := callOn(m, 1).BlobGet(sum); !ok || !bytes.Equal(v, data) {
		t.Errorf("once it ended another finds %q, %v", v, ok)
	}
	if v, ok := callOn(m, 1).BlobGet(sha256.Sum256(nil)); ok {
		t.Errorf("a blob nobody kept is %q", v)
	}
}

// Who reads a machine from outside gets a copy of a cached value and of a blob:
// a change of it does not change the state.
func TestReadsFromOutsideAreCopies(t *testing.T) {
	m := &Machine{}
	apply(t, m, 1, EncodeCacheSet("k", []byte("value"), 60))
	sum := [32]byte(apply(t, m, 1, EncodeBlobPut([]byte("value"))).Value)
	before := m.Root()
	cached, _ := m.Cache("k", 2)
	blob, _ := m.Blob(sum)
	cached[0], blob[0] = 'X', 'X'
	if m.Root() != before {
		t.Error("the state changed through what a read gave")
	}
}

// BenchmarkList tells what a step of a listing takes, in ns, over keys of the
// machine and over writes of the call, which are put in order each time. A
// step is about 10 ns; no work may take more than twice that. Run it on a quiet
// machine before a release, with BenchmarkPriceOfServices of internal/wasm.
func BenchmarkList(b *testing.B) {
	for _, c := range []struct {
		name    string
		written bool // by the call itself
		keys    int
		form    string // of a key
	}{
		{"stored", false, 100_000, "file/%08d"},
		{"written", true, 100_000, "file/%08d"},
		{"twice as many written", true, 200_000, "file/%08d"},
		{"long ones written that differ at the end", true, 100_000, "file/%0251d"}, // MaxKey bytes
	} {
		b.Run(strings.ReplaceAll(c.name, " ", "_"), func(b *testing.B) {
			o := callOn(&Machine{}, 1)
			for i := range c.keys {
				key := fmt.Sprintf(c.form, i*7919%c.keys)
				if !c.written {
					o.m.set(pKV+key, []byte("v"))
				} else if err := o.Set(key, []byte("v")); err != nil {
					b.Fatal(err)
				}
			}
			steps := 0
			for b.Loop() {
				n := 0
				steps += KeySteps * o.List("file/", "", func(string) bool { n++; return n < 1000 })
			}
			perStep := float64(b.Elapsed().Nanoseconds()) / float64(steps)
			b.ReportMetric(perStep, "ns/step")
			if perStep > 20 {
				b.Errorf("a step takes %.1f ns", perStep)
			}
		})
	}
}
