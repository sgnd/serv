package state

import (
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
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
