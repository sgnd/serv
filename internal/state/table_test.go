package state

import (
	"bytes"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
)

// A table must hold what a map holds, give its keys in order, and a copy of
// it must not see what changes later.
func TestTableIsAMapWithPictures(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	var tab table
	want := map[string][]byte{}
	type picture struct {
		t    table
		want map[string][]byte
	}
	var pictures []picture
	for i := range 20_000 {
		k := fmt.Sprintf("%c/%d", 'a'+rune(r.IntN(3)), r.IntN(700))
		if r.IntN(3) == 0 {
			tab.del(k)
			delete(want, k)
		} else {
			v := fmt.Appendf(nil, "%d", i)
			tab.set(k, v)
			want[k] = v
		}
		if i%997 == 996 { // a part of it goes in one piece
			start, many := fmt.Sprintf("b/%d", r.IntN(10)), 0
			end := start + "5"
			for k := range want {
				if k >= start && k < end {
					delete(want, k)
					many++
				}
			}
			tab.cut(start, end, many)
		}
		if i%1000 == 0 {
			pictures = append(pictures, picture{tab, maps.Clone(want)})
		}
	}
	for i, p := range append(pictures, picture{tab, want}) {
		for _, prefix := range []string{"", "a", "b/", "b/1", "c/69", "d", "\x00"} {
			var keys, wanted []string
			for k, v := range p.t.from(prefix) {
				keys = append(keys, k)
				if !bytes.Equal(v, p.want[k]) {
					t.Fatalf("picture %d: %q is %q, want %q", i, k, v, p.want[k])
				}
			}
			for _, k := range slices.Sorted(maps.Keys(p.want)) {
				if strings.HasPrefix(k, prefix) {
					wanted = append(wanted, k)
				}
			}
			if !slices.Equal(keys, wanted) {
				t.Fatalf("picture %d, prefix %q: %d keys, want %d in order", i, prefix, len(keys), len(wanted))
			}
		}
		if p.t.len != len(p.want) {
			t.Fatalf("picture %d: len %d, want %d", i, p.t.len, len(p.want))
		}
		for k := range p.want {
			if v, ok := p.t.get(k); !ok || !bytes.Equal(v, p.want[k]) {
				t.Fatalf("picture %d: get %q", i, k)
			}
		}
		if _, ok := p.t.get("b/x"); ok {
			t.Fatal("a key that was never set is there")
		}
	}
}

// Keys in order, the worst for a plain tree, must not make it deep.
func TestTableStaysShallow(t *testing.T) {
	var tab table
	for i := range 100_000 {
		tab.set(fmt.Sprintf("%08d", i), nil)
	}
	var depth func(n *node) int
	depth = func(n *node) int {
		if n == nil {
			return 0
		}
		return 1 + max(depth(n.left), depth(n.right))
	}
	if d := depth(tab.root); d > 90 {
		t.Errorf("100000 keys are %d deep", d)
	}
}

func BenchmarkTableSet(b *testing.B) {
	var tab table
	for i := range 1_000_000 {
		tab.set(fmt.Sprintf("%08d", i), nil)
	}
	for i := 0; b.Loop(); i++ {
		tab.set(fmt.Sprintf("%08d", i*7919%1_000_000), nil)
	}
}
