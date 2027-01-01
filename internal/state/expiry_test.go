package state

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// nothing is an entry that is carried out and changes no value itself.
var nothing = EncodeKVDel("none")

// endsOf is the order in which the values of m run out, made from the values
// alone: where the second stands in each is written out here.
func endsOf(m *Machine) []string {
	var ends []string
	for k, v := range m.data.from("") {
		at := map[string]int{"c\x00": 0, "r\x00": 1, "m\x00": 16, "o\x00": 48}
		if from, ok := at[k[:2]]; ok && len(v) >= from+8 {
			if end := string(v[from : from+8]); end != "\xff\xff\xff\xff\xff\xff\xff\xff" {
				ends = append(ends, end+k)
			}
		}
	}
	slices.Sort(ends)
	return ends
}

// whole says what is wrong with what the machine keeps beside its values: the
// order of what runs out, the count of values, messages of no queue.
func whole(m *Machine) error {
	var ends []string
	for k := range m.data.ends.since("") {
		ends = append(ends, k)
	}
	if want := endsOf(m); !slices.Equal(ends, want) || m.data.ends.len != len(want) {
		return fmt.Errorf("in the order of what runs out are %d of %q, want %q", m.data.ends.len, ends, want)
	}
	values, messages, named := 0, uint64(0), uint64(0)
	for k, v := range m.data.from("") {
		values++
		switch k[:2] {
		case "q\x00":
			messages++
		case "m\x00":
			named += binary.BigEndian.Uint64(v[8:]) - binary.BigEndian.Uint64(v)
		}
	}
	if values != m.data.len || messages != named {
		return fmt.Errorf("%d values are counted as %d; %d messages are there and the queues have %d", values, m.data.len, messages, named)
	}
	return nil
}

// Every kind of value that runs out is there up to its last second, and is
// gone with the entry after it: the state is that of a log that never had it.
func TestWhatRanOutLeavesTheState(t *testing.T) {
	for name, lines := range map[string][]string{
		"a string":              {"SET k v EX 10"},
		"a hash":                {"HSET k a 1 b 2", "EXPIRE k 10"},
		"a set":                 {"SADD k a b", "EXPIRE k 10"},
		"a sorted set":          {"ZADD k 1 a 2 b", "EXPIRE k 10"},
		"a list":                {"RPUSH k a b c", "EXPIRE k 10"},
		"a list from both ends": {"RPUSH k a b", "LPUSH k c d e", "EXPIRE k 10"},
	} {
		t.Run(name, func(t *testing.T) {
			m, do := commanded(t)
			other, doOther := commanded(t)
			do(1, "SET stays v")
			doOther(1, "SET stays v")
			do(1, lines...)
			full := m.Root()
			apply(t, m, 10, nothing)
			if m.Root() != full || do(10, "EXISTS k") != ":1 " {
				t.Error("it is gone a second early")
			}
			apply(t, m, 11, nothing)
			if m.Root() != other.Root() {
				t.Error("something of it is left")
			}
			if err := whole(m); err != nil {
				t.Error(err)
			}
		})
	}
	m, other := &Machine{}, &Machine{}
	apply(t, m, 1, EncodeCacheSet("k", []byte("v"), 10))
	apply(t, m, 11, nothing)
	if m.Root() != other.Root() {
		t.Error("a value of the cache is left")
	}
}

// A time that is moved, taken off or set again is the one that counts.
func TestATimeThatChanges(t *testing.T) {
	for _, c := range []struct {
		lines []string // at the second 1, each an entry
		last  uint64   // the last second it is there, 0 when it stays
	}{
		{[]string{"SET k v EX 10", "EXPIRE k 100"}, 100},
		{[]string{"SET k v EX 100", "EXPIRE k 10"}, 10},
		{[]string{"SET k v EX 10", "EXPIRE k 100 NX"}, 10},
		{[]string{"SET k v EX 10", "PERSIST k"}, 0},
		{[]string{"SET k v EX 10", "PERSIST k", "EXPIRE k 50"}, 50},
		{[]string{"SET k v EX 10", "GETEX k EX 100"}, 100},
		{[]string{"SET k v EX 10", "GETEX k PERSIST"}, 0},
		{[]string{"SET k v EX 10", "SET k w"}, 0},
		{[]string{"SET k v EX 10", "SET k w KEEPTTL"}, 10},
		{[]string{"SET k v EX 10", "APPEND k w"}, 10},
		{[]string{"SET k v EX 10", "DEL k", "SET k w"}, 0},
		{[]string{"SET k v EX 10", "DEL k", "RPUSH k a"}, 0},
		{[]string{"SADD k a", "EXPIRE k 10", "SADD k b"}, 10},
		{[]string{"SADD k a", "EXPIRE k 10", "PERSIST k"}, 0},
		{[]string{"HSET k a 1", "EXPIRE k 10", "EXPIREAT k 61"}, 60},
		{[]string{"RPUSH k a b", "EXPIRE k 10", "EXPIRE k 100"}, 100},
		{[]string{"RPUSH k a b", "EXPIRE k 10", "LPOP k"}, 10},
		{[]string{"RPUSH k a b", "EXPIRE k 10", "PERSIST k"}, 0},
		{[]string{"RPUSH k a", "EXPIRE k 10", "LPOP k", "RPUSH k b"}, 0},
	} {
		m, do := commanded(t)
		for _, line := range c.lines {
			do(1, line)
		}
		there := func(now uint64, want string) {
			t.Helper()
			apply(t, m, now, nothing)
			if got := do(now, "EXISTS k"); got != want {
				t.Errorf("%q: at %d there are %s, want %s", c.lines, now, got, want)
			}
			if err := whole(m); err != nil {
				t.Errorf("%q: at %d: %v", c.lines, now, err)
			}
		}
		if c.last == 0 {
			there(1_000_000, ":1 ")
			continue
		}
		there(c.last, ":1 ")
		there(c.last+1, ":0 ")
		if m.Root() != (&Machine{}).Root() {
			t.Errorf("%q: something is left", c.lines)
		}
	}
}

// An entry takes out 256 values that ran out and as many more as it added. The
// rest waits for the next entries, and nobody sees it meanwhile.
func TestAnEntryTakesOutSoMany(t *testing.T) {
	m, do := commanded(t)
	add := func(now uint64, name string, n int) {
		t.Helper()
		var lines []string
		for i := range n {
			lines = append(lines, fmt.Sprintf("SET %s%d v EX 4", name, i))
		}
		if got := do(now, lines...); got != strings.Repeat("+OK ", n) {
			t.Fatalf("%.100s", got)
		}
	}
	add(1, "a", 1000)
	for _, c := range []struct {
		adds, left int
		live       int // of those left: they have not run out
	}{{0, 744, 0}, {100, 744 + 100 - 356, 100}, {0, 232, 100}, {0, 100, 100}, {0, 100, 100}} {
		if c.adds > 0 {
			add(5, "b", c.adds)
		} else {
			apply(t, m, 5, nothing)
		}
		if m.data.len != c.left || m.data.ends.len != c.left {
			t.Fatalf("%d values are left, %d of them to run out; want %d", m.data.len, m.data.ends.len, c.left)
		}
		want := fmt.Sprintf(":%d *0 :0 $-1 ", c.live)
		reply, writes, err := m.TryRedis(5, [][][]byte{redisWords("DBSIZE"), redisWords("KEYS a*"), redisWords("EXISTS a1 a999"), redisWords("GET a999")})
		if got := strings.ReplaceAll(string(reply), "\r\n", " "); err != nil || writes || got != want {
			t.Errorf("with %d values left it says %s, %v; want %s", c.left, got, err, want)
		}
	}
}

// What ran out first goes first. Of one second it is the order of the keys in
// the state: cached values, then lists, then hashes, each by name. Which are
// left is written out here: it is a rule of the log.
func TestWhatRanOutFirstGoesFirst(t *testing.T) {
	m, do := commanded(t)
	lines := []string{"HSET h f v", "EXPIRE h 5", "RPUSH l x", "EXPIRE l 5"}
	for i := range 150 {
		lines = append(lines, fmt.Sprintf("SET a%03d v EX 5", 149-i), fmt.Sprintf("SET z%03d v EX 4", i))
	}
	do(1, lines...)
	apply(t, m, 6, nothing) // all 302 ran out: z000 to z149 at 5, the others at 6
	var left, want []string
	for k := range m.data.from("") {
		left = append(left, k)
	}
	for i := 106; i < 150; i++ { // 150 and the 106 before these are gone
		want = append(want, fmt.Sprintf("c\x00a%03d", i))
	}
	want = append(want, "m\x00l", "q\x00l\x00\x00\x00\x00\x00\x00\x00\x00\x00", "r\x00h")
	if !slices.Equal(left, want) {
		t.Errorf("left are %q, want %q", left, want)
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
	apply(t, m, 6, nothing)
	if m.data.len != 0 {
		t.Errorf("%d values are left after the next entry", m.data.len)
	}
}

// A list that is emptied leaves nothing, however it is emptied, and a list
// that is made of its only item again keeps its time.
func TestAnEmptiedListLeavesNothing(t *testing.T) {
	for name, entries := range map[string][][]byte{
		"LPOP":  {EncodeRedis([][][]byte{redisWords("RPUSH l a b"), redisWords("EXPIRE l 60"), redisWords("LPOP l 2")})},
		"RPOP":  {EncodeRedis([][][]byte{redisWords("LPUSH l a")}), EncodeRedis([][][]byte{redisWords("RPOP l")})},
		"LTRIM": {EncodeRedis([][][]byte{redisWords("RPUSH l a b")}), EncodeRedis([][][]byte{redisWords("LTRIM l 5 9")})},
		"LREM":  {EncodeRedis([][][]byte{redisWords("RPUSH l a a")}), EncodeRedis([][][]byte{redisWords("LREM l 0 a")})},
		"LMOVE": {EncodeRedis([][][]byte{redisWords("RPUSH l a")}), EncodeRedis([][][]byte{redisWords("LMOVE l to LEFT LEFT"), redisWords("LPOP to")})},
		"HTTP":  {EncodeQueuePush("l", []byte("a")), EncodeQueuePush("l", []byte("b")), EncodeQueuePop("l"), EncodeQueuePop("l")},
	} {
		m := &Machine{}
		for _, e := range entries {
			apply(t, m, 1, e)
		}
		if m.Root() != (&Machine{}).Root() || m.data.len != 0 {
			t.Errorf("%s: %d values are left", name, m.data.len)
		}
		if err := whole(m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	m := &Machine{}
	apply(t, m, 1, EncodeQueuePush("l", []byte("a")))
	o := callOn(m, 1)
	if v, ok, err := o.QueuePop("l", 9); err != nil || !ok || string(v) != "a" {
		t.Fatalf("%q, %v, %v", v, ok, err)
	}
	o.commit()
	if m.Root() != (&Machine{}).Root() {
		t.Error("a call that emptied it left something")
	}
	_, do := commanded(t)
	if got := do(1, "RPUSH l a", "EXPIRE l 60", "LMOVE l l LEFT RIGHT", "TTL l", "LRANGE l 0 -1"); got != ":1 :1 $1 a :60 *1 $1 a " {
		t.Errorf("a list moved onto itself: %s", got)
	}
}

// caching is an app that caches a value for 5 seconds, and fails when it is
// told to.
type caching struct{}

func (caching) Run(_ [32]byte, _ []byte, req Request, store Store) ([]byte, error) {
	if err := store.(Services).CacheSet("of the app", []byte("v"), 5); err != nil {
		return nil, err
	}
	if string(req.Payload) == "fail" {
		return nil, errors.New("told to")
	}
	return nil, nil
}

// An entry that is refused or fails takes out nothing and leaves the order of
// what runs out as it was, and so does a question. The next one that is
// carried out does the work.
func TestWhatFailsTakesOutNothing(t *testing.T) {
	m := &Machine{Runner: caching{}}
	for _, e := range EncodeApp([]byte("code")) {
		apply(t, m, 1, e)
	}
	apply(t, m, 1, EncodeCacheSet("old", []byte("v"), 5))
	root := m.Root()
	same := func(what string) {
		t.Helper()
		if m.Root() != root || !slices.Equal(endsOf(m), []string{"\x00\x00\x00\x00\x00\x00\x00\x06c\x00old"}) {
			t.Errorf("%s changed the state", what)
		}
		if err := whole(m); err != nil {
			t.Errorf("%s: %v", what, err)
		}
	}
	for name, data := range map[string][]byte{
		"an entry of no form":      {99},
		"a call that failed":       EncodeCall([]byte("fail"), nil),
		"commands that were ended": EncodeRedis([][][]byte{redisWords("SET new v EX 5"), redisWords("SET old w EX 90"), RedisMarked([]byte("new"), nil)}),
	} {
		if _, err := m.Apply(chain.Entry{Time: 50, Data: data}); err == nil {
			t.Errorf("%s was carried out", name)
		}
		same(name)
	}
	if _, err := m.Query(nil, nil, 50); err != nil {
		t.Error(err)
	}
	same("a question")
	apply(t, m, 50, EncodeCall(nil, nil))
	if got := endsOf(m); !slices.Equal(got, []string{"\x00\x00\x00\x00\x00\x00\x00\x37c\x00of the app"}) {
		t.Errorf("after a call that did not fail %q run out", got)
	}
}

// A list that ran out and is filled again, before an entry took it out, is as
// one that never was: by Redis, over HTTP and when its first item is the same.
func TestAListFilledAgain(t *testing.T) {
	for name, fill := range map[string][]byte{
		"Redis": EncodeRedis([][][]byte{redisWords("RPUSH l a")}),
		"HTTP":  EncodeQueuePush("l", []byte("a")),
		"moved": EncodeRedis([][][]byte{redisWords("RPUSH from a"), redisWords("LMOVE from l LEFT LEFT")}),
	} {
		m, do := commanded(t)
		do(1, "RPUSH l a b c d", "EXPIRE l 4")
		other := &Machine{}
		apply(t, m, 5, fill)
		apply(t, other, 5, fill)
		if m.Root() != other.Root() {
			t.Errorf("%s: the list is another than one that never ran out", name)
		}
		if got := do(5, "LRANGE l 0 -1"); got != "*1 $1 a " {
			t.Errorf("%s: it holds %s", name, got)
		}
		if err := whole(m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Commands that end in the middle of a call leave a list that ran out as it
// was, and the rest of the call can still fill it.
func TestAListFilledAgainInACall(t *testing.T) {
	m, do := commanded(t)
	do(1, "RPUSH l a b c", "EXPIRE l 4")
	root := m.Root()
	o := callOn(m, 5)
	stop := RedisMarked([]byte("l"), nil)
	if _, _, err := o.Redis(context.Background(), [][][]byte{redisWords("RPUSH l a"), stop}); !errors.Is(err, ErrRedisChanged) {
		t.Fatal(err)
	}
	o.commit()
	if m.Root() != root {
		t.Error("commands that were ended changed the state")
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
	o = callOn(m, 5)
	if err := o.QueuePush("l", []byte("x")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := o.Redis(context.Background(), [][][]byte{redisWords("RPUSH l b"), stop}); !errors.Is(err, ErrRedisChanged) {
		t.Fatal(err)
	}
	if err := o.QueuePush("l", []byte("y")); err != nil {
		t.Fatal(err)
	}
	o.commit()
	if got := do(5, "LRANGE l 0 -1"); got != "*2 $1 x $1 y " {
		t.Errorf("the list holds %s", got)
	}
	if err := whole(m); err != nil {
		t.Error(err)
	}
}

// A watched list that went and was filled again has another mark, also when it
// looks the same: by Redis, over HTTP, after a DEL, and after it ran out, whether
// an entry took it out before or not. What happens to other names leaves the
// mark as it is.
func TestTheMarkOfAListFilledAgain(t *testing.T) {
	type step struct {
		now  uint64
		data []byte
	}
	say := func(now uint64, line string) step { return step{now, EncodeRedis([][][]byte{redisWords(line)})} }
	push := func(message string) step { return step{1, EncodeQueuePush("l", []byte(message))} }
	pop := step{1, EncodeQueuePop("l")}
	for name, c := range map[string]struct {
		before, after []step
		same          bool
	}{
		"emptied by Redis":      {[]step{say(1, "RPUSH l a")}, []step{say(1, "LPOP l"), say(1, "RPUSH l a")}, false},
		"emptied over HTTP":     {[]step{push("a")}, []step{pop, push("a")}, false},
		"with another middle":   {[]step{push("a"), push("b"), push("c")}, []step{pop, pop, pop, push("a"), push("x"), push("c")}, false},
		"deleted":               {[]step{say(1, "RPUSH l a")}, []step{say(1, "DEL l"), say(1, "RPUSH l a")}, false},
		"deleted, then HTTP":    {[]step{push("a")}, []step{say(1, "DEL l"), push("a")}, false},
		"in one entry":          {[]step{say(1, "RPUSH l a")}, []step{{1, EncodeRedis([][][]byte{redisWords("DEL l"), redisWords("RPUSH l a")})}}, false},
		"ran out, still stored": {[]step{say(1, "RPUSH l a")}, []step{say(1, "EXPIRE l 4"), say(9, "RPUSH l a")}, false},
		"ran out, taken out":    {[]step{say(1, "RPUSH l a")}, []step{say(1, "EXPIRE l 4"), {9, nothing}, say(9, "RPUSH l a")}, false},
		"ran out, then HTTP":    {[]step{push("a")}, []step{say(1, "EXPIRE l 4"), {9, EncodeQueuePush("l", []byte("a"))}}, false},
		"another list":          {[]step{say(1, "RPUSH l a")}, []step{say(1, "RPUSH other a"), say(1, "DEL other"), {1, nothing}}, true},
	} {
		m, seq, now := &Machine{}, uint64(0), uint64(0)
		do := func(steps []step) {
			t.Helper()
			for _, s := range steps {
				if _, err := m.Apply(chain.Entry{Seq: seq, Time: s.now, Data: s.data}); err != nil {
					t.Fatalf("%s: %v", name, err)
				}
				seq, now = seq+1, s.now
			}
		}
		ask := func(command [][]byte) string {
			t.Helper()
			reply, _, err := m.TryRedis(now, [][][]byte{command})
			if err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			return string(reply)
		}
		do(c.before)
		mark, length := ask(RedisMark([]byte("l"))), ask(redisWords("LLEN l"))
		do(c.after)
		if got := ask(redisWords("LLEN l")); got != length {
			t.Errorf("%s: the list is of %q items, want %q", name, got, length)
		}
		if same := ask(RedisMark([]byte("l"))) == mark; same != c.same {
			t.Errorf("%s: the mark is the same: %v, want %v", name, same, c.same)
		}
		if err := whole(m); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A list is right wherever it begins: in the first entry, whose positions go
// below 0, in the last there can be, and where the numbers come again.
func TestAListBeginsAnywhere(t *testing.T) {
	for _, seq := range []uint64{0, 1, 1<<32 - 1, 1 << 32, 1<<64 - 1} {
		m := &Machine{}
		do := func(line string) string {
			t.Helper()
			res, err := m.Apply(chain.Entry{Seq: seq, Time: 1, Data: EncodeRedis([][][]byte{redisWords(line)})})
			if err != nil {
				t.Fatal(err)
			}
			return strings.ReplaceAll(string(res.Value), "\r\n", " ")
		}
		for _, c := range [][2]string{
			{"RPUSH l c d", ":2 "},
			{"LPUSH l b a", ":4 "},
			{"LRANGE l 0 -1", "*4 $1 a $1 b $1 c $1 d "},
			{"LREM l 1 b", ":1 "},
			{"RPOP l", "$1 d "},
			{"LRANGE l 0 -1", "*2 $1 a $1 c "},
		} {
			if got := do(c[0]); got != c[1] {
				t.Errorf("from entry %d, %s: %s, want %s", seq, c[0], got, c[1])
			}
		}
		if err := whole(m); err != nil {
			t.Errorf("from entry %d: %v", seq, err)
		}
		if do("LTRIM l 1 0"); m.data.len != 0 {
			t.Errorf("from entry %d: %d values are left", seq, m.data.len)
		}
	}
}

// What a value takes in the order of what runs out counts towards what a call
// may write. The bytes are written out.
func TestThePlaceOfWhatRunsOutCounts(t *testing.T) {
	for _, c := range []struct {
		name  string
		held  uint64
		write func(o *overlay) error
	}{
		// 6 bytes of entry, 3 of the key, 8 of the second, 64 for each of the two.
		{"a cached value", 6 + 64 + 3 + 8 + 64, func(o *overlay) error { return o.CacheSet("k", []byte("v"), 5) }},
		// 3 bytes of the key, 9 of the value, and the same place.
		{"a string of Redis", 3 + 9 + 64 + 3 + 8 + 64, func(o *overlay) error {
			_, _, err := o.Redis(context.Background(), [][][]byte{redisWords("SET k v EX 5")})
			return err
		}},
		{"a string that stays", 3 + 9 + 64, func(o *overlay) error {
			_, _, err := o.Redis(context.Background(), [][][]byte{redisWords("SET k v")})
			return err
		}},
	} {
		o := callOn(&Machine{}, 1)
		o.size = MaxWritten - c.held
		if err := c.write(o); err != nil {
			t.Errorf("%s: with room for it: %v", c.name, err)
		}
		o = callOn(&Machine{}, 1)
		o.size = MaxWritten - c.held + 1
		if err := c.write(o); err == nil {
			t.Errorf("%s: it is taken with a byte too little room", c.name)
		}
	}
}

// A log drawn by lot, on three machines: one that goes on, one that is asked
// questions and now and then begins anew from the first entry, and one that
// takes nothing out. The first two have the same root after every entry, and
// nothing in them has run out. All three give every entry the same answer: what
// ran out is not seen, whether it is there or not.
func TestNobodySeesWhatRanOut(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	forms := strings.Split("SET K V EX N|SET K V|SET K V KEEPTTL|GET K|GETEX K EX N|GETEX K PERSIST|GETDEL K|APPEND K V|DEL K|EXISTS K K|TYPE K|"+
		"EXPIRE K N|EXPIRE K N|EXPIRE K N|PERSIST K|TTL K|KEYS *|SCAN 0|DBSIZE|RPUSH K V V|LPUSH K V|LPOP K|RPOP K 2|LRANGE K 0 -1|LREM K 1 V|LTRIM K 1 -1|LMOVE K K LEFT RIGHT|"+
		"HSET K V V|HGETALL K|HDEL K V|SADD K V|SMEMBERS K|SMOVE K K V|SUNIONSTORE K K K|ZADD K N V|ZRANGE K 0 -1", "|")
	m, again, keeps := &Machine{}, &Machine{}, &Machine{}
	var log []chain.Entry
	now, more := uint64(1), 0
	for i := range 6000 {
		now += uint64(r.IntN(3))
		key := fmt.Sprintf("k%d", r.IntN(6))
		var data []byte
		switch r.IntN(8) {
		case 0:
			data = EncodeCacheSet(key, []byte("v"), uint64(r.IntN(9)))
		case 1:
			data = EncodeQueuePush(key, []byte("a"))
		case 2:
			data = EncodeQueuePop(key)
		default:
			var commands [][][]byte
			for range 1 + r.IntN(3) {
				words := redisWords(forms[r.IntN(len(forms))])
				for j, w := range words {
					switch string(w) {
					case "K":
						words[j] = fmt.Appendf(nil, "k%d", r.IntN(6))
					case "V":
						words[j] = []byte{"ab"[r.IntN(2)]}
					case "N":
						words[j] = fmt.Appendf(nil, "%d", 1+r.IntN(12))
					}
				}
				commands = append(commands, words)
			}
			data = EncodeRedis(commands)
		}
		e := chain.Entry{Seq: uint64(i), Time: now, Data: data}
		log = append(log, e)
		if r.IntN(500) == 0 {
			again = &Machine{}
			for _, e := range log[:i] {
				_, _ = again.Apply(e)
			}
		}
		if r.IntN(3) == 0 { // at the clock of a computer, which is ahead
			if _, _, err := again.Picture().TryRedis(now+uint64(r.IntN(20)), [][][]byte{redisWords("KEYS *"), redisWords("DEL k1")}); err != nil {
				t.Fatal(err)
			}
		}
		got, err := m.Apply(e)
		other, errOther := again.Apply(e)
		want, errWant := keeps.carryOut(e)
		if string(got.Value) != string(want.Value) || got.Found != want.Found || fmt.Sprint(err) != fmt.Sprint(errWant) {
			t.Fatalf("entry %d, %q at %d: %q, %v; where nothing is taken out %q, %v", i, data, now, got.Value, err, want.Value, errWant)
		}
		if string(other.Value) != string(got.Value) || fmt.Sprint(errOther) != fmt.Sprint(err) || again.Root() != m.Root() {
			t.Fatalf("entry %d, %q at %d: two machines differ", i, data, now)
		}
		if err := whole(m); err != nil {
			t.Fatalf("entry %d, %q at %d: %v", i, data, now, err)
		}
		if ends := endsOf(m); err == nil && len(ends) > 0 && binary.BigEndian.Uint64([]byte(ends[0])) <= now {
			t.Fatalf("entry %d, %q at %d: %q ran out and is there", i, data, now, ends[0])
		}
		if keeps.data.len > m.data.len {
			more++
		}
	}
	if more < 100 {
		t.Errorf("only after %d entries there was something taken out", more)
	}
}

// BenchmarkExpire is the work that values which run out add, among a million of
// them: what one entry may take out unpaid, and a write that runs out beside one
// that stays. A write and the taking out of it are to stay below its price, see
// WriteSteps: 1,200 steps of about 10 ns. Run it on a quiet machine before a
// release.
//
//	go test -run xxx -bench Expire ./internal/state
func BenchmarkExpire(b *testing.B) {
	var full flat
	for i := range 1_000_000 {
		full.set(fmt.Sprintf("%s%08d", pCache, i*7919%1_000_000), binary.BigEndian.AppendUint64(nil, uint64(i)))
	}
	b.Run("take out 256", func(b *testing.B) {
		for b.Loop() {
			f := full
			f.expire(never, expireEach)
		}
	})
	for _, c := range []struct {
		name string
		end  uint64
	}{{"a write that stays", never}, {"a write that runs out", 500_000}} {
		b.Run(c.name, func(b *testing.B) {
			for i := 0; b.Loop(); i++ {
				f := full
				f.set(fmt.Sprintf("%snew%08d", pCache, i), binary.BigEndian.AppendUint64(nil, c.end))
			}
		})
	}
}
