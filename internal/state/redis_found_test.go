package state

import (
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// commanded is a machine that is told commands as entries, each a line of words.
func commanded(t *testing.T) (*Machine, func(now uint64, lines ...string) string) {
	t.Helper()
	m := &Machine{}
	return m, func(now uint64, lines ...string) string {
		var all [][][]byte
		for _, line := range lines {
			var words [][]byte
			for _, w := range strings.Fields(line) {
				words = append(words, []byte(w))
			}
			all = append(all, words)
		}
		res, err := m.Apply(chain.Entry{Time: now, Data: EncodeRedis(all)})
		if err != nil {
			return err.Error()
		}
		return strings.ReplaceAll(string(res.Value), "\r\n", " ")
	}
}

// The mark of a list tells of an item that was put where another was.
func TestTheMarkOfAListChanges(t *testing.T) {
	for name, change := range map[string]func(m *Machine, do func(uint64, ...string) string){
		"the last one":   func(_ *Machine, do func(uint64, ...string) string) { do(1, "RPOP l"); do(1, "RPUSH l x") },
		"the middle one": func(_ *Machine, do func(uint64, ...string) string) { do(1, "LREM l 1 b"); do(1, "LPUSH l a") },
		"one that was moved": func(_ *Machine, do func(uint64, ...string) string) {
			do(1, "DEL l s", "RPUSH s a", "LMOVE s l LEFT RIGHT", "RPUSH s x", "LMOVE s l LEFT RIGHT", "RPUSH s c", "LMOVE s l LEFT RIGHT")
		},
		"all of it": func(m *Machine, do func(uint64, ...string) string) {
			do(1, "DEL l")
			for _, v := range []string{"x", "b", "c"} {
				_, _ = m.Apply(chain.Entry{Time: 1, Data: EncodeQueuePush("l", []byte(v))})
			}
		},
	} {
		m, do := commanded(t)
		for _, v := range []string{"a", "b", "c"} {
			_, _ = m.Apply(chain.Entry{Time: 1, Data: EncodeQueuePush("l", []byte(v))})
		}
		mark := func() string {
			reply, _, err := m.TryRedis(1, [][][]byte{RedisMark([]byte("l"))})
			if err != nil {
				t.Fatal(err)
			}
			return string(reply)
		}
		was := mark()
		if do(1, "LTRIM l 0 -1"); mark() != was {
			t.Errorf("%s: the mark changed when nothing did", name)
		}
		if change(m, do); mark() == was {
			t.Errorf("%s: the mark is the same: %s", name, do(1, "LRANGE l 0 -1"))
		}
	}
}

// A long list that ran out does not stand in the way of a new one.
func TestALongListThatRanOut(t *testing.T) {
	m, do := commanded(t)
	for range 8 {
		do(1, "RPUSH big"+strings.Repeat(" x", 50_000))
	}
	do(1, "EXPIRE big 5")
	if got := do(10, "EXISTS big", "RPUSH big a b", "LPUSH big c", "LRANGE big 0 -1", "LLEN big"); got != ":0 :2 :3 *3 $1 c $1 a $1 b :3 " {
		t.Error(got)
	}
	_, _ = m.Apply(chain.Entry{Time: 10, Data: EncodeQueuePush("big", []byte("d"))})
	if got := do(10, "LPOP big 9", "TYPE big"); got != "*4 $1 c $1 a $1 b $1 d +none " {
		t.Error(got)
	}
}

// What a name takes does not depend on how the pattern is written.
func TestPatternsArePaidFor(t *testing.T) {
	c := &redisCall{o: &overlay{m: &Machine{}}}
	for _, pattern := range []string{"*[" + strings.Repeat("b", 45_000) + "]", "?" + strings.Repeat("*", 45_000) + "b", "*[" + strings.Repeat("a-z", 15_000) + "]x"} {
		p := c.pattern(pattern)
		if c.work < uint64(len(pattern)) || len(p.parts) > 3 {
			t.Errorf("%.5s..: %d steps, %d parts", pattern, c.work, len(p.parts))
		}
		c.work = 0
	}
	for _, c2 := range []struct {
		pattern, name string
		want          bool
	}{
		{"*", "", true}, {"a*", "abc", true}, {"*c", "abc", true}, {"*b", "abc", false}, {"a?c", "abc", true}, {"", "", true}, {"", "a", false},
		{"[^a]*", "abc", false}, {"[b-]x]", "x", true}, {"[b-]x]", "^", true}, {"\\*", "*", true}, {"\\*", "a", false}, {"a**b*", "axxbyy", true}, {"[a", "a", true}, {"a\\", "a\\", true},
	} {
		if got := c.matches(c.pattern(c2.pattern), c2.name); got != c2.want {
			t.Errorf("%q fits %q: %t", c2.name, c2.pattern, got)
		}
	}
}
