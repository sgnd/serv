package state

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

func redisWords(line string) [][]byte {
	var words [][]byte
	for _, w := range strings.Fields(line) {
		words = append(words, []byte(w))
	}
	return words
}

// Commands that end in the middle leave a call as it was, also what the call
// wrote itself before.
func TestRedisCommandsAllOrNone(t *testing.T) {
	m := &Machine{}
	if _, err := m.Apply(chain.Entry{Data: EncodeRedis([][][]byte{redisWords("SET stored 1"), redisWords("RPUSH list a b")})}); err != nil {
		t.Fatal(err)
	}
	o := &overlay{m: m, writes: map[string][]byte{}}
	if _, _, err := o.Redis(context.Background(), [][][]byte{redisWords("SET mine 1"), redisWords("DEL stored")}); err != nil {
		t.Fatal(err)
	}
	before := fmt.Sprint(o.writes)
	stop := RedisMarked([]byte("mine"), []byte("other"))
	_, _, err := o.Redis(context.Background(), [][][]byte{redisWords("SET mine 2"), redisWords("SET stored 3"), redisWords("LPOP list"), redisWords("SADD new x"), stop})
	if !errors.Is(err, ErrRedisChanged) || fmt.Sprint(o.writes) != before {
		t.Errorf("%v, %v, before %s", err, o.writes, before)
	}
}

// Whatever one entry asks for, it ends, with a bounded answer.
func TestRedisLimits(t *testing.T) {
	m := &Machine{}
	apply := func(lines ...string) error {
		var all [][][]byte
		for _, line := range lines {
			all = append(all, redisWords(line))
		}
		_, err := m.Apply(chain.Entry{Data: EncodeRedis(all)})
		return err
	}
	long := strings.Repeat("a", 40_000)
	for i := range 20 {
		if err := apply("RPUSH list " + long); err != nil {
			t.Fatal(i, err)
		}
	}
	root := m.Root()
	for name, lines := range map[string][]string{
		"a long answer":       {"SET x 1", "LRANGE list 0 -1"},
		"many random members": {"SADD s a", "SRANDMEMBER s -2000000000"},
		"a text that grows":   append([]string{"SET x 1"}, strings.Split(strings.Repeat("APPEND x "+long+"\n", 12)+"GET x", "\n")...),
		"a hash that grows":   strings.Split(strings.TrimSpace(strings.Repeat("HINCRBY h N 1\n", 1)+hashes(30, long)), "\n"),
	} {
		if err := apply(lines...); err == nil {
			t.Errorf("%s: taken", name)
		}
		if m.Root() != root {
			t.Fatalf("%s: something was kept", name)
		}
	}
}

func hashes(n int, value string) string {
	var b strings.Builder
	for i := range n {
		fmt.Fprintf(&b, "HSET h f%d %s\n", i, value)
	}
	return b.String()
}

// Entries that hold anything are refused or carried out, the same on two
// machines, and reads say the same as the entry does.
func FuzzRedis(f *testing.F) {
	for _, line := range []string{"SET a 1 EX 5;INCR a", "ZADD z 1 a 2 b;ZRANGE z 0 -1 REV WITHSCORES", "RPUSH l a;LMOVE l l LEFT RIGHT;LREM l -1 a", "KEYS [a-", "SCAN 0 MATCH *a*", "SADD s a b;SPOP s 1;SINTERSTORE d s s", "EXPIRE a 1", "HSET h a 1;HINCRBYFLOAT h a 1e300"} {
		f.Add(line)
	}
	f.Fuzz(func(t *testing.T, text string) {
		var all [][][]byte
		for _, line := range strings.Split(text, ";") {
			if words := redisWords(line); len(words) > 0 {
				all = append(all, words)
			}
		}
		one, two := &Machine{}, &Machine{}
		for _, m := range []*Machine{one, two} {
			if _, err := m.Apply(chain.Entry{Data: EncodeRedis([][][]byte{redisWords("SET s1 5"), redisWords("RPUSH l1 a b c"), redisWords("ZADD z1 1 a 2 b")})}); err != nil {
				t.Fatal(err)
			}
		}
		said, writes, errTry := one.TryRedis(1, all)
		a, errA := one.Apply(chain.Entry{Time: 1, Data: EncodeRedis(all)})
		b, errB := two.Apply(chain.Entry{Time: 1, Data: EncodeRedis(all)})
		if !bytes.Equal(a.Value, b.Value) || fmt.Sprint(errA) != fmt.Sprint(errB) || one.Root() != two.Root() {
			t.Fatalf("%q: two machines differ", text)
		}
		if errA == nil && (errTry != nil || !writes && !bytes.Equal(said, a.Value)) {
			t.Fatalf("%q: told %q, %v, done %q", text, said, errTry, a.Value)
		}
	})
}

// What commands take is the same in whatever order the map of names is.
func TestRedisWorkIsTheSameEveryTime(t *testing.T) {
	m := &Machine{}
	r := rand.New(rand.NewPCG(1, 2))
	for i := range 3000 {
		line := []string{"SET k%d 1 EX 5", "SADD k%d a", "RPUSH k%d a", "SET other%d 1"}[r.IntN(4)]
		if _, err := m.Apply(chain.Entry{Time: uint64(i % 9), Data: EncodeRedis([][][]byte{redisWords(fmt.Sprintf(line, r.IntN(500)))})}); err != nil {
			t.Fatal(err)
		}
	}
	for _, commands := range [][][][]byte{{redisWords("KEYS *")}, redisMany("KEYS *", 200)} {
		works := map[string]bool{}
		for range 20 {
			o := &overlay{m: m, writes: map[string][]byte{}, now: 9}
			_, work, err := o.Redis(context.Background(), commands)
			works[strconv.FormatUint(work, 10)+fmt.Sprint(err)] = true
		}
		if len(works) != 1 {
			t.Errorf("%v", works)
		}
	}
}

func redisMany(line string, n int) (all [][][]byte) {
	for range n {
		all = append(all, redisWords(line))
	}
	return all
}
