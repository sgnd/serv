package state

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Lists: the queue of that name. It begins at a position made from the number of
// the entry (see values.begin). Positions may go below 0 or above the largest
// number: they wrap, and the length is right all the same.

func redisPush(c *redisCall, w [][]byte) {
	key := string(w[0])
	if !c.is(key, 'l') {
		return
	}
	head, tail, expiry := queueBounds(c.o, key, c.o.now)
	if head == tail {
		if strings.HasSuffix(c.name, "X") {
			c.int(0)
			return
		}
		c.remove(key) // what ran out
	}
	for _, v := range w[1:] {
		if c.name[0] == 'R' {
			c.put(queueKey(key, tail), v)
			tail++
		} else {
			head--
			c.put(queueKey(key, head), v)
		}
	}
	c.setBounds(key, head, tail, expiry)
	c.int(int64(tail - head))
}

func (c *redisCall) setBounds(key string, head, tail, expiry uint64) {
	if head == tail { // an empty list is one that is not there
		c.del(pMeta + key)
		return
	}
	meta, _ := c.o.get(pMeta + key)
	c.spend(300 + uint64(size(c.words))/8)
	if h, t, e := queueBounds(c.o, key, c.o.now); h == head && t == tail && e == expiry {
		return
	}
	sum := sha256.New()
	_, _ = sum.Write(queueSign(meta))
	_, _ = sum.Write(EncodeRedis([][][]byte{c.words}))
	c.put(pMeta+key, withSign(queueMeta(head, tail, expiry), sum.Sum(nil)[:8]))
}

func size(words [][]byte) (n int) {
	for _, w := range words {
		n += len(w) + 8
	}
	return n
}

// take removes one message at an end of a list that has one.
func (c *redisCall) take(key string, left bool) []byte {
	head, tail, expiry := queueBounds(c.o, key, c.o.now)
	at := tail - 1
	if left {
		at = head
		head++
	} else {
		tail--
	}
	v, _ := c.get(queueKey(key, at))
	c.del(queueKey(key, at))
	c.setBounds(key, head, tail, expiry)
	return v
}

// count reads a number of items that is 0 or more.
func (c *redisCall) count(text []byte) (int, bool) {
	v, ok := integer(text)
	if !ok || v < 0 {
		c.fail("value is out of range, must be positive")
		return 0, false
	}
	return int(min(v, math.MaxInt32)), true
}

func redisPop(c *redisCall, w [][]byte) {
	key := string(w[0])
	many, all := 1, len(w) == 2
	if all {
		var ok bool
		if many, ok = c.count(w[1]); !ok {
			return
		}
	}
	if !c.is(key, 'l') {
		return
	}
	there := queueLen(c.o, key, c.o.now)
	switch {
	case there == 0 && all:
		c.array(-1)
		return
	case there == 0:
		c.null()
		return
	case all:
		many = int(min(uint64(many), there))
		c.array(many)
	}
	for range many {
		c.bulk(c.take(key, c.name[0] == 'L'))
	}
}

// LLEN, HLEN, SCARD and ZCARD.
func redisLen(c *redisCall, w [][]byte) {
	key := string(w[0])
	if c.name == "LLEN" {
		if c.is(key, 'l') {
			c.int(int64(queueLen(c.o, key, c.o.now)))
		}
		return
	}
	if items, _, ok := c.load(key, c.its()); ok {
		c.int(int64(len(items)))
	}
}

// part is the positions from and to of a part of n items, given as Redis
// does: from 0, and below 0 from the end. It is empty when from >= to.
func (c *redisCall) part(start, stop []byte, n int) (from, to int, ok bool) {
	a, fine := integer(start)
	b, good := integer(stop)
	if !fine || !good {
		c.noInt()
		return 0, 0, false
	}
	place := func(v int64) int64 {
		if v < 0 {
			return max(v+int64(n), -1)
		}
		return min(v, int64(n))
	}
	from = int(max(place(a), 0))
	to = int(min(place(b)+1, int64(n)))
	return from, max(from, to), true
}

// LRANGE and LINDEX.
func redisLRange(c *redisCall, w [][]byte) {
	key := string(w[0])
	if !c.is(key, 'l') {
		return
	}
	head, tail, _ := queueBounds(c.o, key, c.o.now)
	if c.name == "LINDEX" && head == tail {
		c.null()
		return
	}
	from, to, ok := c.part(w[1], w[len(w)-1], int(tail-head))
	if !ok {
		return
	}
	if c.name == "LINDEX" {
		if v, _ := integer(w[1]); from == to || v < 0 && v+int64(tail-head) < 0 {
			c.null()
			return
		}
	} else {
		c.array(to - from)
	}
	for i := from; i < to; i++ {
		v, _ := c.get(queueKey(key, head+uint64(i)))
		c.bulk(v)
	}
}

func redisLTrim(c *redisCall, w [][]byte) {
	key := string(w[0])
	if !c.is(key, 'l') {
		return
	}
	head, tail, expiry := queueBounds(c.o, key, c.o.now)
	from, to, ok := c.part(w[1], w[2], int(tail-head))
	if !ok {
		return
	}
	c.ok()
	if head == tail {
		return
	}
	for i := range uint64(from) {
		c.del(queueKey(key, head+i))
	}
	for i := uint64(to); i < tail-head; i++ {
		c.del(queueKey(key, head+i))
	}
	c.setBounds(key, head+uint64(from), head+uint64(to), expiry)
}

func redisLRem(c *redisCall, w [][]byte) {
	key := string(w[0])
	most, ok := integer(w[1])
	if !ok {
		c.noInt()
		return
	}
	if !c.is(key, 'l') {
		return
	}
	head, tail, expiry := queueBounds(c.o, key, c.o.now)
	var all [][]byte
	for at := head; at != tail; at++ {
		v, _ := c.get(queueKey(key, at))
		all = append(all, v)
	}
	if most < 0 {
		slices.Reverse(all)
	}
	removed := int64(0)
	kept := slices.DeleteFunc(slices.Clone(all), func(v []byte) bool {
		gone := bytes.Equal(v, w[2]) && (most == 0 || removed < max(most, -most))
		if gone {
			removed++
		}
		return gone
	})
	c.int(removed)
	if removed == 0 {
		return
	}
	if most < 0 {
		slices.Reverse(kept)
	}
	for i, v := range kept {
		c.put(queueKey(key, head+uint64(i)), v)
	}
	for at := head + uint64(len(kept)); at != tail; at++ {
		c.del(queueKey(key, at))
	}
	c.setBounds(key, head, head+uint64(len(kept)), expiry)
}

// RPOPLPUSH and LMOVE.
func redisLMove(c *redisCall, w [][]byte) {
	from, to, left, front := string(w[0]), string(w[1]), false, true
	if c.name == "LMOVE" {
		for i, side := range []*bool{&left, &front} {
			switch strings.ToUpper(string(w[2+i])) {
			case "LEFT":
				*side = true
			case "RIGHT":
				*side = false
			default:
				c.syntax()
				return
			}
		}
	}
	if !c.is(from, 'l') {
		return
	}
	if queueLen(c.o, from, c.o.now) == 0 {
		c.null()
		return
	}
	if !c.is(to, 'l') {
		return
	}
	if queueLen(c.o, to, c.o.now) == 0 {
		c.remove(to) // what ran out
	}
	_, _, expiry := queueBounds(c.o, to, c.o.now) // kept, also when to is from and is empty for a moment
	v := bytes.Clone(c.take(from, left))
	c.words = append(slices.Clip(c.words), v) // for the sign of the list: it is another when the item is
	head, tail, _ := queueBounds(c.o, to, c.o.now)
	if front {
		head--
		c.put(queueKey(to, head), v)
	} else {
		c.put(queueKey(to, tail), v)
		tail++
	}
	c.setBounds(to, head, tail, expiry)
	c.bulk(v)
}

// Hashes, sets and sorted sets are one value each: their items in the order
// of the names. An item of a sorted set has its score as the 8 bytes of the
// number, an item of a set has nothing.

type redisItem struct {
	name  []byte
	value []byte
}

func score(value []byte) float64 { return math.Float64frombits(binary.BigEndian.Uint64(value)) }

func scored(v float64) []byte {
	if v == 0 {
		v = 0 // not -0
	}
	return binary.BigEndian.AppendUint64(nil, math.Float64bits(v))
}

// its is the kind the command works on.
func (c *redisCall) its() byte {
	return map[byte]byte{'H': 'h', 'S': 'e', 'Z': 'z'}[c.name[0]]
}

// load returns the items of a name, none when it is not there. It answers
// the error when the name is something else.
func (c *redisCall) load(key string, kind byte) (items []redisItem, expiry uint64, ok bool) {
	is, expiry := c.kind(key)
	if is == 0 {
		return nil, never, true
	}
	if is != kind {
		c.wrongType()
		return nil, 0, false
	}
	v, _ := c.get(pRedis + key)
	r := reader{b: v[9:]}
	for len(r.b) > 0 {
		items = append(items, redisItem{r.bytes(MaxAppValue, "item"), r.bytes(MaxAppValue, "item")})
	}
	c.spend(uint64(len(items)) * 4)
	return items, expiry, true
}

func (c *redisCall) store(key string, kind byte, expiry uint64, items []redisItem) {
	if len(items) == 0 {
		c.del(pRedis + key)
		return
	}
	v := binary.BigEndian.AppendUint64([]byte{kind}, expiry)
	for _, item := range items {
		v = field(field(v, item.name), item.value)
	}
	c.spend(uint64(len(items))*4 + uint64(len(v))/4)
	if len(v) > MaxAppValue {
		panic(redisStop{fmt.Errorf("a hash or a set is at most %d bytes", MaxAppValue)})
	}
	c.put(pRedis+key, v)
}

// find is the place of a name.
func (c *redisCall) find(items []redisItem, name []byte) (at int, there bool) {
	c.spend(30)
	return slices.BinarySearchFunc(items, name, func(item redisItem, name []byte) int { return bytes.Compare(item.name, name) })
}

// with puts an item in. added is false when the name was there.
func (c *redisCall) with(items []redisItem, name, value []byte) (out []redisItem, added bool) {
	at, there := c.find(items, name)
	if there {
		items[at].value = value
		return items, false
	}
	c.spend(uint64(len(items)) / 3)
	return slices.Insert(items, at, redisItem{name, value}), true
}

func redisHSet(c *redisCall, w [][]byte) {
	key := string(w[0])
	if len(w)%2 == 0 {
		c.fail("wrong number of arguments for '%s'", strings.ToLower(c.name))
		return
	}
	items, expiry, ok := c.load(key, 'h')
	if !ok {
		return
	}
	if _, there := c.find(items, w[1]); there && c.name == "HSETNX" {
		c.int(0)
		return
	}
	added := int64(0)
	for i := 1; i < len(w); i += 2 {
		var is bool
		if items, is = c.with(items, w[i], w[i+1]); is {
			added++
		}
	}
	if c.name == "HMSET" {
		c.ok()
	} else {
		c.int(added)
	}
	c.store(key, 'h', expiry, items)
}

// HGET and HMGET.
func redisHGet(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), 'h')
	if !ok {
		return
	}
	if c.name == "HMGET" {
		c.array(len(w) - 1)
	}
	for _, name := range w[1:] {
		if at, there := c.find(items, name); there {
			c.bulk(items[at].value)
		} else {
			c.null()
		}
	}
}

// HGETALL, HKEYS, HVALS and SMEMBERS.
func redisHAll(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), c.its())
	if !ok {
		return
	}
	var out [][]byte
	for _, item := range items {
		if c.name != "HVALS" {
			out = append(out, item.name)
		}
		if c.name == "HGETALL" || c.name == "HVALS" {
			out = append(out, item.value)
		}
	}
	c.bulks(out)
}

// HDEL, SREM and ZREM.
func redisItemDel(c *redisCall, w [][]byte) {
	key := string(w[0])
	items, expiry, ok := c.load(key, c.its())
	if !ok {
		return
	}
	removed := int64(0)
	for _, name := range w[1:] {
		if at, there := c.find(items, name); there {
			c.spend(uint64(len(items)) / 3)
			items = slices.Delete(items, at, at+1)
			removed++
		}
	}
	c.int(removed)
	if removed > 0 {
		c.store(key, c.its(), expiry, items)
	}
}

// HEXISTS, SISMEMBER and SMISMEMBER.
func redisHas(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), c.its())
	if !ok {
		return
	}
	if c.name == "SMISMEMBER" {
		c.array(len(w) - 1)
	}
	for _, name := range w[1:] {
		_, there := c.find(items, name)
		c.bool(there)
	}
}

// HINCRBY and HINCRBYFLOAT.
func redisHCount(c *redisCall, w [][]byte) {
	key := string(w[0])
	items, expiry, ok := c.load(key, 'h')
	if !ok {
		return
	}
	was := []byte("0")
	if at, there := c.find(items, w[1]); there {
		was = items[at].value
	}
	var is []byte
	if c.name == "HINCRBY" {
		by, fine := integer(w[2])
		v, good := integer(was)
		if !fine {
			c.noInt()
			return
		}
		if !good {
			c.fail("hash value is not an integer")
			return
		}
		if v, ok = sum(v, by); !ok {
			c.fail("increment or decrement would overflow")
			return
		}
		c.int(v)
		is = strconv.AppendInt(nil, v, 10)
	} else {
		by, fine := c.longDouble(w[2])
		v, good := c.longDouble(was)
		if !fine || !good {
			c.noFloat()
			return
		}
		if is, ok = c.counted(v, by); !ok {
			c.fail("increment would produce NaN or Infinity")
			return
		}
		c.bulk(is)
	}
	items, _ = c.with(items, w[1], is)
	c.store(key, 'h', expiry, items)
}

// HSCAN, SSCAN and ZSCAN give all at once, as SCAN does.
func redisItemScan(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), c.its())
	if !ok {
		return
	}
	options := w[1:]
	if len(items) == 0 { // Redis looks at no more then
		options = options[:1]
	}
	match, _, names, ok := c.scan(options)
	if !ok {
		return
	}
	var out [][]byte
	fits := c.pattern(match)
	for _, item := range items {
		if !c.matches(fits, string(item.name)) {
			continue
		}
		if out = append(out, item.name); names {
			continue
		}
		switch c.its() {
		case 'h':
			out = append(out, item.value)
		case 'z':
			c.spend(floatSteps)
			out = append(out, floatText(score(item.value)))
		}
	}
	c.array(2)
	c.bulk([]byte("0"))
	c.bulks(out)
}

func redisSAdd(c *redisCall, w [][]byte) {
	key := string(w[0])
	items, expiry, ok := c.load(key, 'e')
	if !ok {
		return
	}
	added := int64(0)
	for _, name := range w[1:] {
		var is bool
		if items, is = c.with(items, name, nil); is {
			added++
		}
	}
	c.int(added)
	c.store(key, 'e', expiry, items)
}

// SINTER, SUNION and SDIFF, and those that keep what they find.
func redisSets(c *redisCall, w [][]byte) {
	how, keep := strings.CutSuffix(c.name, "STORE")
	into := ""
	if keep {
		into, w = string(w[0]), w[1:]
	}
	var out []redisItem
	for i, key := range w {
		items, _, ok := c.load(string(key), 'e')
		if !ok {
			return
		}
		switch {
		case i == 0:
			out = items
		case how == "SUNION":
			for _, item := range items {
				out, _ = c.with(out, item.name, nil)
			}
		default:
			out = slices.DeleteFunc(out, func(item redisItem) bool {
				_, there := c.find(items, item.name)
				return there == (how == "SDIFF")
			})
		}
	}
	if keep {
		c.remove(into)
		c.store(into, 'e', never, out)
		c.int(int64(len(out)))
		return
	}
	c.array(len(out))
	for _, item := range out {
		c.bulk(item.name)
	}
}

// SPOP and SRANDMEMBER. Which members is decided by the time and by what is
// in the set: every node has to take the same. So it can be foreseen, and is
// no drawing of lots.
func redisSPick(c *redisCall, w [][]byte) {
	key := string(w[0])
	many, all, again := 1, len(w) == 2, false
	if all {
		v, ok := integer(w[1])
		if !ok || v < 0 && c.name == "SPOP" || v < -math.MaxInt32 {
			c.fail("value is out of range, must be positive")
			return
		}
		again = v < 0 // the same member may come more than once
		many = int(min(max(v, -v), math.MaxInt32))
	}
	items, expiry, ok := c.load(key, 'e')
	if !ok {
		return
	}
	if !all && len(items) == 0 {
		c.null()
		return
	}
	if !again || len(items) == 0 {
		many = min(many, len(items))
	}
	if all {
		c.array(many)
	}
	seed := binary.BigEndian.AppendUint64([]byte(key), c.o.now)
	for i := range many {
		c.spend(100 + uint64(len(items))/3)
		sum := sha256.Sum256(binary.BigEndian.AppendUint64(seed, uint64(i)<<32|uint64(len(items))))
		at := int(binary.BigEndian.Uint64(sum[:]) % uint64(len(items)))
		c.bulk(items[at].name)
		if !again {
			items = slices.Delete(items, at, at+1)
		}
	}
	if c.name == "SPOP" && many > 0 {
		c.store(key, 'e', expiry, items)
	}
}

func redisSMove(c *redisCall, w [][]byte) {
	from, to := string(w[0]), string(w[1])
	items, expiry, ok := c.load(from, 'e')
	if !ok {
		return
	}
	if len(items) == 0 {
		c.int(0)
		return
	}
	if !c.is(to, 'e') {
		return
	}
	at, there := c.find(items, w[2])
	if c.bool(there); !there || from == to {
		return
	}
	c.store(from, 'e', expiry, slices.Delete(items, at, at+1))
	others, until, _ := c.load(to, 'e')
	others, _ = c.with(others, w[2], nil)
	c.store(to, 'e', until, others)
}

// Sorted sets.

// readScore reads a score: a number, inf, +inf or -inf.
func readScore(text []byte) (float64, bool) {
	switch strings.ToLower(string(text)) {
	case "inf", "+inf", "infinity", "+infinity":
		return math.Inf(1), true
	case "-inf", "-infinity":
		return math.Inf(-1), true
	}
	return float(text)
}

func redisZAdd(c *redisCall, w [][]byte) {
	key, rest := string(w[0]), w[1:]
	var onlyNew, onlyOld, greater, less, changed, adds bool
	if c.name == "ZINCRBY" {
		adds = true
	} else {
	options:
		for len(rest) > 0 {
			switch strings.ToUpper(string(rest[0])) {
			case "NX":
				onlyNew = true
			case "XX":
				onlyOld = true
			case "GT":
				greater = true
			case "LT":
				less = true
			case "CH":
				changed = true
			case "INCR":
				adds = true
			default:
				break options
			}
			rest = rest[1:]
		}
	}
	if len(rest) == 0 || len(rest)%2 != 0 || adds && len(rest) != 2 || onlyNew && (onlyOld || greater || less) || greater && less {
		c.syntax()
		return
	}
	for i := 0; i < len(rest); i += 2 {
		if _, ok := readScore(rest[i]); !ok {
			c.noFloat()
			return
		}
	}
	items, expiry, ok := c.load(key, 'z')
	if !ok {
		return
	}
	added, moved, done, is := int64(0), int64(0), false, 0.0
	for i := 0; i < len(rest); i += 2 {
		v, _ := readScore(rest[i])
		at, there := c.find(items, rest[i+1])
		was := 0.0
		if there {
			was = score(items[at].value)
		}
		if there && onlyNew || !there && onlyOld {
			continue
		}
		if adds {
			if v += was; math.IsNaN(v) {
				c.fail("resulting score is not a number (NaN)")
				return
			}
		}
		if there && (greater && v <= was || less && v >= was) {
			continue
		}
		done, is = true, v
		if !there {
			added++
		} else if v != was {
			moved++
		}
		items, _ = c.with(items, rest[i+1], scored(v))
	}
	switch {
	case adds && done:
		c.bulk(floatText(is))
	case adds:
		c.null()
	case changed:
		c.int(added + moved)
	default:
		c.int(added)
	}
	if done {
		c.store(key, 'z', expiry, items)
	}
}

// ZSCORE and ZMSCORE.
func redisZScore(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), 'z')
	if !ok {
		return
	}
	if c.name == "ZMSCORE" {
		c.array(len(w) - 1)
	}
	for _, name := range w[1:] {
		if at, there := c.find(items, name); there {
			c.spend(floatSteps)
			c.bulk(floatText(score(items[at].value)))
		} else {
			c.null()
		}
	}
}

// ranked puts items in the order of their scores, and of their names where
// these are equal.
func (c *redisCall) ranked(items []redisItem) []redisItem {
	c.spend(uint64(len(items)) * 40)
	slices.SortStableFunc(items, func(a, b redisItem) int { return cmp.Compare(score(a.value), score(b.value)) })
	return items
}

// ZRANK and ZREVRANK.
func redisZRank(c *redisCall, w [][]byte) {
	items, _, ok := c.load(string(w[0]), 'z')
	if !ok {
		return
	}
	if _, there := c.find(items, w[1]); !there {
		c.null()
		return
	}
	at := slices.IndexFunc(c.ranked(items), func(item redisItem) bool { return bytes.Equal(item.name, w[1]) })
	if c.name == "ZREVRANK" {
		at = len(items) - 1 - at
	}
	c.int(int64(at))
}

// between reads the two ends of a part by score, each with ( in front when
// the end itself is not meant, and returns what is in it.
func (c *redisCall) between(low, high []byte) (in func(v float64) bool, ok bool) {
	read := func(text []byte) (v float64, open, ok bool) {
		text, open = bytes.CutPrefix(text, []byte("("))
		v, ok = readScore(text)
		return v, open, ok
	}
	from, after, fine := read(low)
	to, before, good := read(high)
	if !fine || !good {
		c.fail("min or max is not a float")
		return nil, false
	}
	return func(v float64) bool {
		return (v > from || v == from && !after) && (v < to || v == to && !before)
	}, true
}

// ZRANGE, ZREVRANGE, ZRANGEBYSCORE and ZREVRANGEBYSCORE.
func redisZRange(c *redisCall, w [][]byte) {
	low, high := w[1], w[2]
	byScore := strings.HasSuffix(c.name, "BYSCORE")
	back := strings.HasPrefix(c.name, "ZREV")
	scores, skip, most := false, int64(0), int64(-1)
	limited := false
	for i := 3; i < len(w); i++ {
		switch option := strings.ToUpper(string(w[i])); {
		case option == "WITHSCORES":
			scores = true
		case option == "BYSCORE" && c.name == "ZRANGE":
			byScore = true
		case option == "REV" && c.name == "ZRANGE":
			back = true
		case option == "LIMIT" && i+2 < len(w):
			var fine, good bool
			skip, fine = integer(w[i+1])
			most, good = integer(w[i+2])
			if !fine || !good {
				c.noInt()
				return
			}
			limited = true
			i += 2
		default:
			c.syntax()
			return
		}
	}
	if limited && !byScore {
		c.fail("LIMIT is for a part by score")
		return
	}
	items, _, ok := c.load(string(w[0]), 'z')
	if !ok {
		return
	}
	items = c.ranked(items)
	if back {
		slices.Reverse(items)
	}
	if byScore {
		if back {
			low, high = high, low
		}
		in, ok := c.between(low, high)
		if !ok {
			return
		}
		items = slices.DeleteFunc(items, func(item redisItem) bool { return !in(score(item.value)) })
		if skip < 0 {
			skip = int64(len(items))
		}
		items = items[min(skip, int64(len(items))):]
		if most >= 0 {
			items = items[:min(most, int64(len(items)))]
		}
	} else {
		from, to, ok := c.part(low, high, len(items))
		if !ok {
			return
		}
		items = items[from:to]
	}
	c.scores(items, scores)
}

func (c *redisCall) scores(items []redisItem, with bool) {
	if !with {
		c.array(len(items))
	} else {
		c.array(2 * len(items))
	}
	for _, item := range items {
		c.bulk(item.name)
		if with {
			c.spend(floatSteps)
			c.bulk(floatText(score(item.value)))
		}
	}
}

func redisZCount(c *redisCall, w [][]byte) {
	in, ok := c.between(w[1], w[2])
	if !ok {
		return
	}
	items, _, ok := c.load(string(w[0]), 'z')
	if !ok {
		return
	}
	found := int64(0)
	for _, item := range items {
		if in(score(item.value)) {
			found++
		}
	}
	c.int(found)
}

// ZREMRANGEBYSCORE and ZREMRANGEBYRANK.
func redisZCut(c *redisCall, w [][]byte) {
	key := string(w[0])
	items, expiry, ok := c.load(key, 'z')
	if !ok {
		return
	}
	n := len(items)
	if c.name == "ZREMRANGEBYSCORE" {
		in, ok := c.between(w[1], w[2])
		if !ok {
			return
		}
		items = slices.DeleteFunc(items, func(item redisItem) bool { return in(score(item.value)) })
	} else {
		items = c.ranked(items)
		from, to, ok := c.part(w[1], w[2], n)
		if !ok {
			return
		}
		items = c.named(slices.Delete(items, from, to))
	}
	c.int(int64(n - len(items)))
	if n != len(items) {
		c.store(key, 'z', expiry, items)
	}
}

// named puts items back in the order of their names.
func (c *redisCall) named(items []redisItem) []redisItem {
	c.spend(uint64(len(items)) * 40)
	slices.SortFunc(items, func(a, b redisItem) int { return bytes.Compare(a.name, b.name) })
	return items
}

// ZPOPMIN and ZPOPMAX.
func redisZPop(c *redisCall, w [][]byte) {
	key, many := string(w[0]), 1
	if len(w) == 2 {
		var ok bool
		if many, ok = c.count(w[1]); !ok {
			return
		}
	}
	items, expiry, ok := c.load(key, 'z')
	if !ok {
		return
	}
	items = c.ranked(items)
	if c.name == "ZPOPMAX" {
		slices.Reverse(items)
	}
	many = min(many, len(items))
	c.scores(items[:many], true)
	if many > 0 {
		c.store(key, 'z', expiry, c.named(items[many:]))
	}
}
