package state

import (
	"fmt"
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
	if m.data.len != 5 { // four messages and what is known of them
		t.Errorf("%d values are left of the two lists, want 5", m.data.len)
	}
	if got := do(10, "LPOP big 9", "TYPE big"); got != "*4 $1 c $1 a $1 b $1 d +none " {
		t.Error(got)
	}
	// Nobody fills it again: one entry takes it out, all of it.
	do(10, "RPUSH big"+strings.Repeat(" x", 50_000))
	do(10, "EXPIRE big 5")
	apply(t, m, 15, EncodeKVDel("none"))
	if m.data.len != 0 || m.Root() != (&Machine{}).Root() {
		t.Errorf("%d values are left of a list that ran out", m.data.len)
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

// INCRBYFLOAT and HINCRBYFLOAT answer and keep what Redis on x86-64 does: the
// sum has 64 binary digits, and at most 17 digits after the point are written.
// The wanted values are worked out by hand from that rule. A float64 gives
// another answer to every line but those that say so.
func TestRedisCountsInLongDoubles(t *testing.T) {
	for _, c := range []struct{ was, by, want string }{
		{"0", "9223372036854775807", "9223372036854775807"},
		{"9223372036854775807", "0.25", "9223372036854775807"}, // half way to ..807.5, and the even one of two
		{"9223372036854775807", "0.5", "9223372036854775807.5"},
		{"9223372036854775807", "-3", "9223372036854775804"},
		{"9223372036854775807", "1", "9223372036854775808"},    // a float64 too
		{"9223372036854775807", "10.5", "9223372036854775818"}, // half way between ..817 and ..818
		{"-9223372036854775807", "-0.25", "-9223372036854775807"},
		{"0", "18446744073709551615", "18446744073709551615"},
		{"744428711892128384", "0.1", "744428711892128384.125"},
		{"0.1", "0.2", "0.3"},
		{"1000", "0.1", "1000.09999999999999998"},
		{"0", "0.000003814697265625", "0.00000381469726562"}, // 2^-18: half way, to the even digit below
		{"0", "0.000011444091796875", "0.00001144409179688"}, // 3 * 2^-18: half way, to the even digit above
		{"0", "-0.000003814697265625", "-0.00000381469726562"},
		{"0", "1e-20", "0"},
		{"0", "-1e-20", "0"},
		{"1e400", "-1e400", "0"}, // larger than any float64
		{"+.5e1", "007", "12"},   // a float64 too
		{"10.6", "-10.6", "0"},   // a float64 too
	} {
		_, do := commanded(t)
		bulk := fmt.Sprintf("$%d %s ", len(c.want), c.want)
		if got := do(0, "SET k "+c.was, "INCRBYFLOAT k "+c.by, "GET k"); got != "+OK "+bulk+bulk {
			t.Errorf("INCRBYFLOAT: %s and %s: %s, want %s", c.was, c.by, got, c.want)
		}
		if got := do(0, "HSET h f "+c.was, "HINCRBYFLOAT h f "+c.by, "HGET h f"); got != ":1 "+bulk+bulk {
			t.Errorf("HINCRBYFLOAT: %s and %s: %s, want %s", c.was, c.by, got, c.want)
		}
	}
}

// What a long double does not hold is refused, and costs no work with
// numbers of that size.
func TestRedisCountsWithNoOtherNumbers(t *testing.T) {
	for _, by := range []string{"1e5000", "-1e5000", "1e-5000", "1e99999999999999999999", "1e-99999999999999999999", "inf", "-Infinity", "nan", "x", "1x", "0x10", "1_0", "1e", ".", "-", "1.2.3", "0." + strings.Repeat("0", 5<<10) + "1"} {
		_, do := commanded(t)
		if got, want := do(0, "SET k 1", "INCRBYFLOAT k "+by, "GET k"), "+OK -ERR value is not a valid float $1 1 "; got != want {
			t.Errorf("%.40s: %s, want %s", by, got, want)
		}
	}
	_, do := commanded(t)
	if got, want := do(0, "SET k 1e4932", "INCRBYFLOAT k 1e4932"), "+OK -ERR increment would produce NaN or Infinity "; got != want {
		t.Errorf("a sum that is too large: %.80s, want %s", got, want)
	}
	if got, want := do(0, "SET k 0e99999999999999999999", "INCRBYFLOAT k 2"), "+OK $1 2 "; got != want {
		t.Errorf("0 with a large exponent: %s, want %s", got, want)
	}
}
