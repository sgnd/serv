package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/chain"
)

// The commands of Redis, carried out inside the machine: one entry holds
// one command, or several that are done together, so a counter that two
// clients raise at the same moment is raised twice. Strings are the values
// of the cache and lists are the queues, the same that HTTP works on; hashes,
// sets and sorted sets are here only. A name is one of these at a time.

const (
	// redisWork is the most steps the commands of one entry may take; a
	// step is about 10 ns.
	redisWork = 100_000_000
	// redisReply is the most bytes they may be answered with.
	redisReply = 500_000
	// maxRedisText is the longest string APPEND makes: it can be read.
	maxRedisText = 8 * MaxValue
)

// EncodeRedis is an entry for commands, each a list of words.
func EncodeRedis(commands [][][]byte) []byte {
	b := binary.AppendUvarint([]byte{OpRedis}, uint64(len(commands)))
	for _, words := range commands {
		b = binary.AppendUvarint(b, uint64(len(words)))
		for _, w := range words {
			b = field(b, w)
		}
	}
	return b
}

func decodeRedis(r *reader) (commands [][][]byte, ok bool) {
	for n := r.uvarint(); n > 0 && r.err == ""; n-- {
		var words [][]byte
		for k := r.uvarint(); k > 0 && r.err == ""; k-- {
			words = append(words, r.value())
		}
		if len(words) == 0 && r.err == "" {
			r.err = "a command without words"
		}
		commands = append(commands, words)
	}
	return commands, r.done()
}

// RedisCommand reports whether there is a command of this name, in capitals,
// that Redis carries out, and whether it takes this many words after it.
func RedisCommand(name string, words int) (known, fits bool) {
	c, known := redisCommands[name]
	return known, known && words >= c.least && (c.most < 0 || words <= c.most)
}

// TryRedis answers commands when that changes nothing. Where writes is true
// they have to be an entry of the log, and the answer is not that of it.
func (m *Machine) TryRedis(now uint64, commands [][][]byte) (reply []byte, writes bool, err error) {
	o := &overlay{m: m, writes: map[string][]byte{}, now: now}
	if reply, _, err = o.Redis(context.Background(), commands); err != nil {
		return nil, false, err
	}
	return reply, len(o.writes) > 0, nil
}

func (m *Machine) applyRedis(e chain.Entry) (Result, error) {
	r := reader{b: e.Data[1:]}
	commands, ok := decodeRedis(&r)
	if !ok {
		return Result{}, r.fail()
	}
	o := &overlay{m: m, writes: map[string][]byte{}, now: e.Time}
	reply, _, err := o.Redis(context.Background(), commands)
	if err != nil {
		return Result{}, err
	}
	o.commit()
	return Result{Value: reply, Found: true}, nil
}

// ErrRedisChanged ends commands that were to be done only when some names
// are as they were.
var ErrRedisChanged = errors.New("a watched key changed")

// RedisMark is the command that answers with 32 bytes that change whenever
// what is behind the name does. RedisMarked before other commands ends them
// when the name has another mark by now. Both are for the one who speaks with
// the client, not for the client.
func RedisMark(key []byte) [][]byte { return [][]byte{[]byte(" MARK"), key} }
func RedisMarked(key, mark []byte) [][]byte {
	return [][]byte{[]byte(" MARKED"), key, mark}
}

func redisMark(c *redisCall, w [][]byte) {
	key := string(w[0])
	kind, _ := c.kind(key)
	place := map[byte]string{'s': pCache, 'l': pMeta}[kind]
	if place == "" {
		place = pRedis
	}
	v := []byte(nil)
	if kind != 0 {
		v, _ = c.get(place + key)
	}
	if kind == 'l' { // HTTP makes no sign: where it is and what is at the ends tells too
		head, tail, _ := queueBounds(c.o, key, c.o.now)
		first, _ := c.get(queueKey(key, head))
		last, _ := c.get(queueKey(key, tail-1))
		v = slices.Concat(v, first, last)
	}
	c.spend(uint64(len(v)))
	mark := sha256.Sum256(append([]byte{kind}, v...))
	if len(w) == 1 {
		c.bulk(mark[:])
		return
	}
	if !bytes.Equal(mark[:], w[1]) {
		panic(redisStop{ErrRedisChanged})
	}
}

// errRedis ends the commands of an entry: none of them is done.
var errRedis = errors.New("the commands take too much work or their answer is too large: send fewer at a time, or ask for less")

// Redis carries out commands as a part of the call. reply is what the
// protocol sends for each, one after another, and work is what they took in
// steps. With an error nothing of them is kept.
func (o *overlay) Redis(_ context.Context, commands [][][]byte) (reply []byte, work uint64, err error) {
	c := &redisCall{o: o, before: map[string]*[]byte{}}
	defer func() {
		if p := recover(); p != nil {
			if stop, ok := p.(redisStop); ok {
				for k, v := range c.before {
					if v == nil {
						delete(o.writes, k)
					} else {
						o.writes[k] = *v
					}
				}
				for _, name := range c.dropped {
					delete(o.gone, name)
				}
				// The same on every node: which name went over it is not.
				reply, work, err = nil, min(c.work, redisWork), stop.error
				return
			}
			panic(p)
		}
	}()
	for _, words := range commands {
		name := strings.ToUpper(string(words[0]))
		cmd := redisCommands[name]
		known, fits := RedisCommand(name, len(words)-1)
		c.spend(1000)
		from := len(c.out)
		switch {
		case !known:
			c.fail("unknown command")
		case !fits:
			c.fail("wrong number of arguments for '%s'", strings.ToLower(name))
		default:
			c.name, c.words = name, words
			if !c.keys(cmd, words[1:]) {
				break
			}
			cmd.run(c, words[1:])
		}
		c.spend(uint64(len(c.out)-from) / 8)
		if len(c.out) > redisReply {
			panic(redisStop{errRedis})
		}
	}
	return c.out, c.work, nil
}

type redisStop struct{ error }

// redisCall is the work on some commands.
type redisCall struct {
	o     *overlay
	name  string   // of the command, in capitals
	words [][]byte // of it, all
	out   []byte
	work  uint64
	// before is what the call had written at a place before these commands
	// did, nil where nothing.
	before map[string]*[]byte
	// dropped are the lists that ran out and that these commands took away.
	dropped []string
}

func (c *redisCall) spend(steps uint64) {
	if c.work += steps; c.work > redisWork {
		panic(redisStop{errRedis})
	}
}

// The answers of the protocol.

func (c *redisCall) ok()   { c.out = append(c.out, "+OK\r\n"...) }
func (c *redisCall) null() { c.out = append(c.out, "$-1\r\n"...) }
func (c *redisCall) int(v int64) {
	c.out = append(strconv.AppendInt(append(c.out, ':'), v, 10), "\r\n"...)
}
func (c *redisCall) array(n int) {
	c.out = append(strconv.AppendInt(append(c.out, '*'), int64(n), 10), "\r\n"...)
}
func (c *redisCall) bool(v bool) {
	if v {
		c.int(1)
	} else {
		c.int(0)
	}
}
func (c *redisCall) bulk(b []byte) {
	c.out = append(strconv.AppendInt(append(c.out, '$'), int64(len(b)), 10), "\r\n"...)
	c.out = append(append(c.out, b...), "\r\n"...)
	if len(c.out) > redisReply+MaxValue {
		panic(redisStop{errRedis})
	}
}
func (c *redisCall) bulks(all [][]byte) {
	c.array(len(all))
	for _, b := range all {
		c.bulk(b)
	}
}
func (c *redisCall) fail(format string, a ...any) {
	c.out = append(c.out, "-ERR "+fmt.Sprintf(format, a...)+"\r\n"...)
}
func (c *redisCall) wrongType() {
	c.out = append(c.out, "-WRONGTYPE Operation against a key holding the wrong kind of value\r\n"...)
}
func (c *redisCall) syntax()  { c.fail("syntax error, or an option that is not there yet") }
func (c *redisCall) noInt()   { c.fail("value is not an integer or out of range") }
func (c *redisCall) noFloat() { c.fail("value is not a valid float") }

// The values behind the names.

func (c *redisCall) get(key string) ([]byte, bool) {
	v, ok := c.o.get(key)
	c.spend(300 + uint64(len(v))/4)
	return v, ok
}

func (c *redisCall) put(key string, value []byte) {
	c.spend(200 + uint64(len(value))/16)
	if was, ok := c.o.get(key); ok && bytes.Equal(was, value) {
		return // a command that changes nothing is no entry of the log
	}
	c.spend(600 + uint64(len(value))/2)
	held := len(key) + len(value)
	if endOf(key, value) != never {
		held += endSize + len(key)
	}
	if err := c.o.grows(held); err != nil {
		panic(redisStop{err})
	}
	c.remember(key)
	c.o.put(key, value)
}

func (c *redisCall) del(key string) {
	c.spend(300)
	if _, ok := c.o.get(key); ok {
		c.remember(key)
		c.o.del(key)
	}
}

func (c *redisCall) remember(key string) {
	if _, known := c.before[key]; known {
		return
	}
	c.before[key] = nil
	if v, ok := c.o.writes[key]; ok {
		c.before[key] = &v
	}
}

const never = math.MaxUint64 // the expiry of what stays

// kind tells what a name is now: 's' a string, 'l' a list, 'h' a hash, 'e' a
// set, 'z' a sorted set, 0 nothing. expiry is when that ends.
func (c *redisCall) kind(key string) (kind byte, expiry uint64) {
	if v, ok := c.o.get(pCache + key); ok && c.o.now < binary.BigEndian.Uint64(v) {
		c.spend(100)
		return 's', binary.BigEndian.Uint64(v)
	}
	if v, ok := c.o.get(pRedis + key); ok && c.o.now < binary.BigEndian.Uint64(v[1:]) {
		c.spend(100)
		return v[0], binary.BigEndian.Uint64(v[1:])
	}
	c.spend(300)
	if head, tail, expiry := queueBounds(c.o, key, c.o.now); head != tail {
		return 'l', expiry
	}
	return 0, 0
}

// is reports whether a name is of this kind or nothing, and answers the
// error when it is another.
func (c *redisCall) is(key string, kind byte) bool {
	if k, _ := c.kind(key); k != 0 && k != kind {
		c.wrongType()
		return false
	}
	return true
}

// remove takes a name away, whatever it is, also what of it ran out.
func (c *redisCall) remove(key string) {
	c.del(pCache + key)
	c.del(pRedis + key)
	if ranOut(c.o, key, c.o.now) { // at one price, however long it is
		c.spend(300)
		c.o.drop(key)
		c.dropped = append(c.dropped, key)
		c.del(pMeta + key)
	} else if head, tail, _ := queueBounds(c.o, key, c.o.now); head != tail {
		for ; head != tail; head++ {
			c.del(queueKey(key, head))
		}
		c.del(pMeta + key)
	}
}

func (c *redisCall) text(key string) ([]byte, uint64, bool) {
	v, ok := c.get(pCache + key)
	if !ok || c.o.now >= binary.BigEndian.Uint64(v) {
		return nil, never, false
	}
	return v[8:], binary.BigEndian.Uint64(v), true
}

func (c *redisCall) setText(key string, value []byte, expiry uint64) {
	if len(value) > maxRedisText {
		panic(redisStop{fmt.Errorf("a string is at most %d bytes", maxRedisText)})
	}
	c.put(pCache+key, append(binary.BigEndian.AppendUint64(nil, expiry), value...))
}

// redisCommand is how many words a command takes after its name (most below
// zero: any number), which of them are names, and what it does.
type redisCommand struct {
	least, most int
	names       int // 0: none; 1: the first; 2: the first two; -1: all; -2: every second
	run         func(c *redisCall, w [][]byte)
}

// keys checks the words that are names.
func (c *redisCall) keys(cmd redisCommand, w [][]byte) bool {
	step, end := 1, len(w)
	switch cmd.names {
	case 0, 1, 2:
		end = cmd.names
	case -2:
		step = 2
	}
	for i := 0; i < end; i += step {
		if len(w[i]) == 0 || len(w[i]) > MaxKey || bytes.IndexByte(w[i], 0) >= 0 {
			c.fail("a key is 1 to %d bytes, none of them 0", MaxKey)
			return false
		}
	}
	return true
}

var redisCommands = map[string]redisCommand{
	" MARK": {1, 1, 1, redisMark}, " MARKED": {2, 2, 1, redisMark},
	"GET": {1, 1, 1, redisGet}, "GETDEL": {1, 1, 1, redisGet}, "GETEX": {1, 3, 1, redisGet},
	"SET": {2, -1, 1, redisSet}, "SETEX": {3, 3, 1, redisSetEx}, "PSETEX": {3, 3, 1, redisSetEx},
	"SETNX": {2, 2, 1, redisSetOld}, "GETSET": {2, 2, 1, redisSetOld},
	"MGET": {1, -1, -1, redisMGet}, "MSET": {2, -1, -2, redisMSet}, "MSETNX": {2, -1, -2, redisMSet},
	"APPEND": {2, 2, 1, redisAppend}, "STRLEN": {1, 1, 1, redisStrlen},
	"INCR": {1, 1, 1, redisCount}, "DECR": {1, 1, 1, redisCount}, "INCRBY": {2, 2, 1, redisCount}, "DECRBY": {2, 2, 1, redisCount},
	"INCRBYFLOAT": {2, 2, 1, redisCountFloat},

	"DEL": {1, -1, -1, redisDel}, "UNLINK": {1, -1, -1, redisDel}, "EXISTS": {1, -1, -1, redisExists}, "TYPE": {1, 1, 1, redisType},
	"EXPIRE": {2, 3, 1, redisExpire}, "PEXPIRE": {2, 3, 1, redisExpire}, "EXPIREAT": {2, 3, 1, redisExpire}, "PEXPIREAT": {2, 3, 1, redisExpire},
	"PERSIST": {1, 1, 1, redisPersist}, "TTL": {1, 1, 1, redisTTL}, "PTTL": {1, 1, 1, redisTTL},
	"KEYS": {1, 1, 0, redisKeys}, "SCAN": {1, -1, 0, redisKeys}, "DBSIZE": {0, 0, 0, redisKeys},

	"RPUSH": {2, -1, 1, redisPush}, "LPUSH": {2, -1, 1, redisPush}, "RPUSHX": {2, -1, 1, redisPush}, "LPUSHX": {2, -1, 1, redisPush},
	"LPOP": {1, 2, 1, redisPop}, "RPOP": {1, 2, 1, redisPop}, "LLEN": {1, 1, 1, redisLen},
	"LRANGE": {3, 3, 1, redisLRange}, "LINDEX": {2, 2, 1, redisLRange}, "LTRIM": {3, 3, 1, redisLTrim}, "LREM": {3, 3, 1, redisLRem},
	"RPOPLPUSH": {2, 2, 2, redisLMove}, "LMOVE": {4, 4, 2, redisLMove},

	"HSET": {3, -1, 1, redisHSet}, "HMSET": {3, -1, 1, redisHSet}, "HSETNX": {3, 3, 1, redisHSet},
	"HGET": {2, 2, 1, redisHGet}, "HMGET": {2, -1, 1, redisHGet}, "HGETALL": {1, 1, 1, redisHAll}, "HKEYS": {1, 1, 1, redisHAll}, "HVALS": {1, 1, 1, redisHAll},
	"HDEL": {2, -1, 1, redisItemDel}, "HEXISTS": {2, 2, 1, redisHas}, "HLEN": {1, 1, 1, redisLen},
	"HINCRBY": {3, 3, 1, redisHCount}, "HINCRBYFLOAT": {3, 3, 1, redisHCount}, "HSCAN": {2, -1, 1, redisItemScan},

	"SADD": {2, -1, 1, redisSAdd}, "SREM": {2, -1, 1, redisItemDel}, "SMEMBERS": {1, 1, 1, redisHAll}, "SISMEMBER": {2, 2, 1, redisHas}, "SMISMEMBER": {2, -1, 1, redisHas},
	"SCARD": {1, 1, 1, redisLen}, "SINTER": {1, -1, -1, redisSets}, "SUNION": {1, -1, -1, redisSets}, "SDIFF": {1, -1, -1, redisSets}, "SINTERSTORE": {2, -1, -1, redisSets}, "SUNIONSTORE": {2, -1, -1, redisSets}, "SDIFFSTORE": {2, -1, -1, redisSets},
	"SPOP": {1, 2, 1, redisSPick}, "SRANDMEMBER": {1, 2, 1, redisSPick}, "SMOVE": {3, 3, 2, redisSMove}, "SSCAN": {2, -1, 1, redisItemScan},

	"ZADD": {3, -1, 1, redisZAdd}, "ZINCRBY": {3, 3, 1, redisZAdd}, "ZREM": {2, -1, 1, redisItemDel}, "ZCARD": {1, 1, 1, redisLen},
	"ZSCORE": {2, 2, 1, redisZScore}, "ZMSCORE": {2, -1, 1, redisZScore}, "ZRANK": {2, 2, 1, redisZRank}, "ZREVRANK": {2, 2, 1, redisZRank},
	"ZRANGE": {3, -1, 1, redisZRange}, "ZREVRANGE": {3, 4, 1, redisZRange}, "ZRANGEBYSCORE": {3, -1, 1, redisZRange}, "ZREVRANGEBYSCORE": {3, -1, 1, redisZRange},
	"ZCOUNT": {3, 3, 1, redisZCount}, "ZREMRANGEBYSCORE": {3, 3, 1, redisZCut}, "ZREMRANGEBYRANK": {3, 3, 1, redisZCut},
	"ZPOPMIN": {1, 2, 1, redisZPop}, "ZPOPMAX": {1, 2, 1, redisZPop}, "ZSCAN": {2, -1, 1, redisItemScan},
}

// Strings.

func redisGet(c *redisCall, w [][]byte) {
	key := string(w[0])
	if !c.is(key, 's') {
		return
	}
	v, expiry, ok := c.text(key)
	if !ok {
		c.null()
		return
	}
	if c.name == "GETEX" && len(w) > 1 {
		if expiry, ok = c.until(w[1:]); !ok {
			return
		}
	}
	c.bulk(v)
	switch c.name {
	case "GETDEL":
		c.remove(key)
	case "GETEX":
		c.setText(key, v, expiry)
	}
}

// until reads a time to live: EX, PX, EXAT or PXAT with a number, or
// PERSIST. It answers the error itself.
func (c *redisCall) until(w [][]byte) (expiry uint64, ok bool) {
	unit := strings.ToUpper(string(w[0]))
	if len(unit) == 0 {
		c.syntax()
		return 0, false
	}
	if unit == "PERSIST" && len(w) == 1 {
		return never, true
	}
	if len(w) != 2 {
		c.syntax()
		return 0, false
	}
	v, ok := integer(w[1])
	if !ok {
		c.noInt()
		return 0, false
	}
	if v <= 0 {
		c.fail("invalid expire time in '%s' command", strings.ToLower(c.name))
		return 0, false
	}
	return c.second(unit, v)
}

// second is the second of the log's clock at which a time to live ends. That
// clock has whole seconds: parts are rounded up.
func (c *redisCall) second(unit string, v int64) (expiry uint64, ok bool) {
	// In milliseconds it has to fit a number of 8 bytes, as in Redis.
	most := int64(math.MaxInt64)
	if strings.HasPrefix(unit, "EX") {
		most /= 1000
	}
	if unit == "EX" || unit == "PX" {
		now := int64(min(c.o.now, math.MaxInt64/1000))
		if unit == "PX" {
			now *= 1000
		}
		most -= now
	}
	if v > most || unit[0] == 'E' && v < math.MinInt64/1000 {
		c.fail("invalid expire time in '%s' command", strings.ToLower(c.name))
		return 0, false
	}
	if unit == "PX" || unit == "PXAT" {
		if v > 0 {
			v = (v-1)/1000 + 1
		} else {
			v /= 1000
		}
	}
	switch unit {
	case "EX", "PX":
		if v <= 0 {
			return 0, true
		}
		return c.o.now + uint64(v), true
	case "EXAT", "PXAT":
		return uint64(max(v, 0)), true
	}
	c.syntax()
	return 0, false
}

func redisSet(c *redisCall, w [][]byte) {
	key, value, expiry := string(w[0]), w[1], uint64(never)
	var onlyNew, onlyOld, old, keep, timed bool
	for i := 2; i < len(w); i++ {
		switch option := strings.ToUpper(string(w[i])); option {
		case "NX":
			onlyNew = true
		case "XX":
			onlyOld = true
		case "GET":
			old = true
		case "KEEPTTL":
			keep = true
		default:
			if timed || i+1 >= len(w) {
				c.syntax()
				return
			}
			var ok bool
			if expiry, ok = c.until(w[i : i+2]); !ok {
				return
			}
			timed = true
			i++
		}
	}
	if onlyNew && onlyOld || keep && timed {
		c.syntax()
		return
	}
	kind, until := c.kind(key)
	if old && kind != 0 && kind != 's' {
		c.wrongType()
		return
	}
	was, _, there := c.text(key)
	if keep && kind != 0 {
		expiry = until
	}
	done := !(onlyNew && kind != 0 || onlyOld && kind == 0)
	switch {
	case old && there:
		c.bulk(was)
	case old || !done:
		c.null()
	default:
		c.ok()
	}
	if done {
		c.setWhole(key, value, expiry)
	}
}

// setWhole makes a name a string, whatever it was.
func (c *redisCall) setWhole(key string, value []byte, expiry uint64) {
	if kind, _ := c.kind(key); kind != 0 && kind != 's' {
		c.remove(key)
	}
	c.setText(key, value, expiry)
}

func redisSetEx(c *redisCall, w [][]byte) {
	unit := map[string]string{"SETEX": "EX", "PSETEX": "PX"}[c.name]
	if expiry, ok := c.until([][]byte{[]byte(unit), w[1]}); ok {
		c.ok()
		c.setWhole(string(w[0]), w[2], expiry)
	}
}

func redisSetOld(c *redisCall, w [][]byte) {
	key := string(w[0])
	if c.name == "SETNX" {
		kind, _ := c.kind(key)
		if c.bool(kind == 0); kind == 0 {
			c.setText(key, w[1], never)
		}
		return
	}
	if !c.is(key, 's') {
		return
	}
	if was, _, ok := c.text(key); ok {
		c.bulk(was)
	} else {
		c.null()
	}
	c.setText(key, w[1], never)
}

func redisMGet(c *redisCall, w [][]byte) {
	c.array(len(w))
	for _, key := range w {
		if v, _, ok := c.text(string(key)); ok {
			c.bulk(v)
		} else {
			c.null()
		}
	}
}

func redisMSet(c *redisCall, w [][]byte) {
	if len(w)%2 != 0 {
		c.fail("wrong number of arguments for '%s'", strings.ToLower(c.name))
		return
	}
	if c.name == "MSETNX" {
		for i := 0; i < len(w); i += 2 {
			if kind, _ := c.kind(string(w[i])); kind != 0 {
				c.int(0)
				return
			}
		}
		c.int(1)
	} else {
		c.ok()
	}
	for i := 0; i < len(w); i += 2 {
		c.setWhole(string(w[i]), w[i+1], never)
	}
}

func redisAppend(c *redisCall, w [][]byte) {
	key := string(w[0])
	if !c.is(key, 's') {
		return
	}
	v, expiry, _ := c.text(key)
	v = slices.Concat(v, w[1])
	c.int(int64(len(v)))
	c.setText(key, v, expiry)
}

func redisStrlen(c *redisCall, w [][]byte) {
	if c.is(string(w[0]), 's') {
		v, _, _ := c.text(string(w[0]))
		c.int(int64(len(v)))
	}
}

// integer reads a number as Redis does: no sign in front, no zeros, no space.
func integer(text []byte) (int64, bool) {
	v, err := strconv.ParseInt(string(text), 10, 64)
	return v, err == nil && strconv.FormatInt(v, 10) == string(text)
}

// sum adds two numbers; ok is false when the result does not fit.
func sum(a, b int64) (v int64, ok bool) {
	v = a + b
	return v, (v > a) == (b > 0) || b == 0
}

func redisCount(c *redisCall, w [][]byte) {
	key, by, ok := string(w[0]), int64(1), true
	if len(w) == 2 {
		by, ok = integer(w[1])
	}
	if strings.HasPrefix(c.name, "DECR") {
		ok = ok && by != math.MinInt64
		by = -by
	}
	if !ok {
		c.noInt()
		return
	}
	if !c.is(key, 's') {
		return
	}
	text, expiry, there := c.text(key)
	v := int64(0)
	if there {
		if v, ok = integer(text); !ok {
			c.noInt()
			return
		}
	}
	if v, ok = sum(v, by); !ok {
		c.fail("increment or decrement would overflow")
		return
	}
	c.int(v)
	c.setText(key, strconv.AppendInt(nil, v, 10), expiry)
}

// float reads a number with a point. What is no number, or has no end, is
// refused.
func float(text []byte) (float64, bool) {
	v, err := strconv.ParseFloat(string(text), 64)
	if v == 0 && bytes.ContainsAny(bytes.SplitN(bytes.ToLower(text), []byte("e"), 2)[0], "123456789") {
		return 0, false // too small to be told from 0
	}
	return v, err == nil && !math.IsNaN(v) && !math.IsInf(v, 0) && !bytes.ContainsAny(text, "xX_pP")
}

// floatSteps is what it costs to write one, or to count with one.
const floatSteps = 30

// floatText is how a number with a point is written.
func floatText(v float64) []byte {
	switch {
	case math.IsInf(v, 1):
		return []byte("inf")
	case math.IsInf(v, -1):
		return []byte("-inf")
	case v == 0:
		return []byte("0") // also for -0
	case v == math.Trunc(v) && math.Abs(v) < 1<<62:
		return strconv.AppendInt(nil, int64(v), 10)
	}
	// The fewest digits that are this number, times 10 to the power of zeros.
	text := strconv.FormatFloat(v, 'e', -1, 64)
	mantissa, power, _ := strings.Cut(text, "e")
	digits := len(strings.TrimLeft(strings.Replace(mantissa, ".", "", 1), "-"))
	exponent, _ := strconv.Atoi(power)
	zeros := exponent - digits + 1
	if zeros >= 0 && exponent < digits+7 || zeros < 0 && (zeros > -7 || exponent > -4 && exponent < 4) {
		return strconv.AppendFloat(nil, v, 'f', -1, 64)
	}
	return fmt.Appendf(nil, "%se%+d", mantissa, exponent)
}

// INCRBYFLOAT and HINCRBYFLOAT count as Redis does on x86-64: in the long
// double of that processor, which has countBits binary digits (a float64 has
// 53) and exponents from countLeast to countMost, as big.Float counts them.
// It is done in whole numbers here, so every kind of computer gives the same.
const (
	countBits  = 64
	countMost  = 16384
	countLeast = -16445
	// countPoint is how many digits Redis writes after the point.
	countPoint = 17
	// countLong is the length from which Redis takes no text as a number.
	countLong = 5 << 10
)

// tenTo is 10 to the power of n.
func tenTo(n int) *big.Int {
	return new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(n)), nil)
}

// longDouble reads a number to count with, rounded once to the nearest there is,
// and the even one of two. What is no number, has no end, or is too small to
// be told from 0 is refused.
func (c *redisCall) longDouble(text []byte) (*big.Float, bool) {
	if len(text) >= countLong || bytes.ContainsAny(text, "xX_pPiInN") {
		return nil, false
	}
	if _, err := strconv.ParseFloat(string(text), 64); errors.Is(err, strconv.ErrSyntax) {
		return nil, false
	}
	mantissa, after, _ := strings.Cut(strings.ToLower(string(text)), "e")
	whole, part, _ := strings.Cut(strings.TrimLeft(mantissa, "+-"), ".")
	digits := strings.TrimLeft(whole+part, "0")
	v := new(big.Float).SetPrec(countBits)
	if digits == "" {
		return v, true
	}
	power, _ := strconv.Atoi(after) // 0 without one, and the nearest int for one that is larger
	power = min(max(power, -4*countMost), 4*countMost) - len(part)
	// The number is at least 10^(size-1) and below 10^size. The largest there
	// is, is about 10^4932, the smallest 10^-4951: no work for others.
	size := len(digits) + power
	if size > 4933 || size < -4950 {
		return nil, false
	}
	c.spend(floatSteps + 2*uint64(len(digits)+max(power, -power)))
	n, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return nil, false
	}
	if power >= 0 {
		v.SetInt(n.Mul(n, tenTo(power)))
	} else { // the two are exact, only what comes out is rounded
		v.Quo(new(big.Float).SetInt(n), new(big.Float).SetInt(tenTo(-power)))
	}
	if exponent := v.MantExp(nil); exponent > countMost || exponent < countLeast {
		return nil, false
	}
	if mantissa[0] == '-' {
		v.Neg(v)
	}
	return v, true
}

// counted is v and by together, as Redis writes it: never with an exponent,
// rounded to countPoint digits after the point, without the zeros at the end.
// ok is false when the sum is too large.
func (c *redisCall) counted(v, by *big.Float) (text []byte, ok bool) {
	v = new(big.Float).SetPrec(countBits).Add(v, by)
	exponent := v.MantExp(nil)
	if exponent > countMost {
		return nil, false
	}
	// v is n times 2 to the power of shift. n becomes v with the point moved
	// countPoint digits.
	shift := exponent - countBits
	n, _ := new(big.Float).SetMantExp(new(big.Float).Abs(v), -shift).Int(nil)
	n.Mul(n, tenTo(countPoint))
	if shift >= 0 {
		n.Lsh(n, uint(shift))
	} else {
		cut := uint(-shift)
		all := new(big.Int).Set(n)
		n.Rsh(n, cut)
		rest := all.Sub(all, new(big.Int).Lsh(n, cut))
		half := new(big.Int).Lsh(big.NewInt(1), cut-1)
		if d := rest.Cmp(half); d > 0 || d == 0 && n.Bit(0) == 1 { // nearest, and the even one of two
			n.Add(n, big.NewInt(1))
		}
	}
	if n.Sign() == 0 {
		return []byte("0"), true // also for a small number below 0
	}
	digits := fmt.Sprintf("%0*d", countPoint+1, n)
	at := len(digits) - countPoint
	if v.Sign() < 0 {
		text = append(text, '-')
	}
	text = append(text, digits[:at]...)
	if part := strings.TrimRight(digits[at:], "0"); part != "" {
		text = append(append(text, '.'), part...)
	}
	c.spend(floatSteps + uint64(len(text)))
	return text, true
}

func redisCountFloat(c *redisCall, w [][]byte) {
	key := string(w[0])
	by, ok := c.longDouble(w[1])
	if !ok {
		c.noFloat()
		return
	}
	if !c.is(key, 's') {
		return
	}
	was, expiry, there := c.text(key)
	if !there {
		was = []byte("0")
	}
	v, ok := c.longDouble(was)
	if !ok {
		c.noFloat()
		return
	}
	is, ok := c.counted(v, by)
	if !ok {
		c.fail("increment would produce NaN or Infinity")
		return
	}
	c.bulk(is)
	c.setText(key, is, expiry)
}

// Names.

func redisDel(c *redisCall, w [][]byte) {
	removed := int64(0)
	for _, key := range w {
		if kind, _ := c.kind(string(key)); kind != 0 {
			c.remove(string(key))
			removed++
		}
	}
	c.int(removed)
}

func redisExists(c *redisCall, w [][]byte) {
	found := int64(0)
	for _, key := range w {
		if kind, _ := c.kind(string(key)); kind != 0 {
			found++
		}
	}
	c.int(found)
}

var redisKinds = map[byte]string{0: "none", 's': "string", 'l': "list", 'h': "hash", 'e': "set", 'z': "zset"}

func redisType(c *redisCall, w [][]byte) {
	kind, _ := c.kind(string(w[0]))
	c.out = append(c.out, "+"+redisKinds[kind]+"\r\n"...)
}

func redisExpire(c *redisCall, w [][]byte) {
	key := string(w[0])
	v, ok := integer(w[1])
	if !ok {
		c.noInt()
		return
	}
	option := ""
	if len(w) == 3 {
		if option = strings.ToUpper(string(w[2])); !slices.Contains([]string{"NX", "XX", "GT", "LT"}, option) {
			c.syntax()
			return
		}
	}
	unit := map[string]string{"EXPIRE": "EX", "PEXPIRE": "PX", "EXPIREAT": "EXAT", "PEXPIREAT": "PXAT"}[c.name]
	expiry, ok := c.second(unit, v)
	if !ok {
		return
	}
	kind, was := c.kind(key)
	switch {
	case kind == 0, option == "NX" && was != never, option == "XX" && was == never, option == "GT" && expiry <= was, option == "LT" && expiry >= was:
		c.int(0)
		return
	}
	c.int(1)
	if expiry <= c.o.now {
		c.remove(key)
		return
	}
	c.setExpiry(key, kind, expiry)
}

func (c *redisCall) setExpiry(key string, kind byte, expiry uint64) {
	switch kind {
	case 's':
		v, _, _ := c.text(key)
		c.setText(key, v, expiry)
		return
	case 'l':
		head, tail, _ := queueBounds(c.o, key, c.o.now)
		c.setBounds(key, head, tail, expiry)
		return
	}
	v, _ := c.get(pRedis + key)
	v = bytes.Clone(v)
	binary.BigEndian.PutUint64(v[1:], expiry)
	c.put(pRedis+key, v)
}

func redisPersist(c *redisCall, w [][]byte) {
	kind, was := c.kind(string(w[0]))
	if c.bool(kind != 0 && was != never); kind != 0 && was != never {
		c.setExpiry(string(w[0]), kind, never)
	}
}

func redisTTL(c *redisCall, w [][]byte) {
	kind, expiry := c.kind(string(w[0]))
	left := int64(min(expiry-c.o.now, math.MaxInt64/1000))
	switch {
	case kind == 0:
		c.int(-2)
	case expiry == never:
		c.int(-1)
	case c.name == "PTTL":
		c.int(left * 1000)
	default:
		c.int(left)
	}
}

// names are the names there are, in order.
func (c *redisCall) names() []string {
	all := map[string]bool{}
	c.spend(uint64(c.o.m.data.len+len(c.o.writes)) * 6)
	see := func(k string) {
		for _, prefix := range []string{pCache, pRedis, pMeta} {
			if name, ok := strings.CutPrefix(k, prefix); ok && !all[name] {
				if kind, _ := c.kind(name); kind != 0 {
					c.spend(uint64(100 + len(name)))
					all[name] = true
				}
			}
		}
	}
	for k := range c.o.m.data.from("") {
		see(k)
	}
	for k := range c.o.writes {
		see(k)
	}
	return slices.Sorted(maps.Keys(all))
}

// KEYS, SCAN and DBSIZE. SCAN gives all at once: its cursor is 0 after the
// first call.
func redisKeys(c *redisCall, w [][]byte) {
	match, kind := "*", ""
	if c.name == "KEYS" {
		match = string(w[0])
	}
	if c.name == "SCAN" {
		var ok bool
		if match, kind, _, ok = c.scan(w); !ok {
			return
		}
	}
	names := c.names()
	if c.name == "DBSIZE" {
		c.int(int64(len(names)))
		return
	}
	var out [][]byte
	fits := c.pattern(match)
	for _, name := range names {
		if is, _ := c.kind(name); (kind == "" || redisKinds[is] == kind) && c.matches(fits, name) {
			out = append(out, []byte(name))
		}
	}
	if c.name == "SCAN" {
		c.array(2)
		c.bulk([]byte("0"))
	}
	c.bulks(out)
}

// scan reads the words after SCAN: a cursor, and MATCH, COUNT, TYPE (of SCAN)
// or NOVALUES (of HSCAN).
func (c *redisCall) scan(w [][]byte) (match, kind string, names, ok bool) {
	match = "*"
	if _, err := strconv.ParseUint(string(w[0]), 10, 64); err != nil {
		c.fail("invalid cursor")
		return
	}
	for i := 1; i < len(w); i++ {
		option := strings.ToUpper(string(w[i]))
		if option == "NOVALUES" && c.name == "HSCAN" {
			names = true
			continue
		}
		if i++; i == len(w) {
			c.syntax()
			return
		}
		switch {
		case option == "MATCH":
			match = string(w[i])
		case option == "COUNT":
			v, fine := integer(w[i])
			if !fine {
				c.noInt()
				return
			}
			if v < 1 {
				c.syntax()
				return
			}
		case option == "TYPE" && c.name == "SCAN":
			kind = strings.ToLower(string(w[i]))
		default:
			c.syntax()
			return
		}
	}
	return match, kind, names, true
}

// redisPattern is a pattern of Redis, read: * for any text, ? for one byte,
// [a-c] for one of these, and \ before a sign that is meant.
type redisPattern struct {
	parts []redisPart
	any   int // from here on it is * only
}

// redisPart is for one byte, or a *.
type redisPart struct {
	star bool
	all  bool       // any byte
	one  byte       // this byte, when there is no set
	set  *[256]bool // one of these
}

// pattern reads a pattern, once for all names: what a name then takes does
// not depend on how it is written.
func (c *redisCall) pattern(text string) redisPattern {
	c.spend(uint64(len(text)) * 15) // a range of 3 signs is up to 256 bytes to fill
	var p redisPattern
	for i := 0; i < len(text); i++ {
		part := redisPart{one: text[i]}
		switch text[i] {
		case '*':
			if n := len(p.parts); n > 0 && p.parts[n-1].star {
				continue
			}
			part.star = true
		case '?':
			part.all = true
		case '\\':
			if i+1 < len(text) {
				i++
				part.one = text[i]
			}
		case '[':
			c.spend(150)
			part.set, i = redisSet256(text, i+1)
		}
		p.parts = append(p.parts, part)
	}
	if p.any = len(p.parts); p.any > 0 && p.parts[p.any-1].star {
		p.any--
	}
	return p
}

// redisSet256 reads what is behind a [ and returns where it ends. As in
// Redis, [b-] is from b to ], and a set without its end goes to the end.
func redisSet256(text string, i int) (set *[256]bool, end int) {
	set = new([256]bool)
	not := i < len(text) && text[i] == '^'
	if not {
		i++
	}
	for ; i < len(text) && text[i] != ']'; i++ {
		switch {
		case text[i] == '\\' && i+1 < len(text):
			i++
			set[text[i]] = true
		case i+2 < len(text) && text[i+1] == '-':
			for b := int(min(text[i], text[i+2])); b <= int(max(text[i], text[i+2])); b++ {
				set[b] = true
			}
			i += 2
		default:
			set[text[i]] = true
		}
	}
	if not {
		for b := range set {
			set[b] = !set[b]
		}
	}
	return set, i
}

// matches reports whether a name fits a pattern.
func (c *redisCall) matches(p redisPattern, name string) bool {
	back, from := -1, 0 // behind the last * there was, and what it took so far
	at, n := 0, 0
	for n < len(name) {
		c.spend(1)
		if at < len(p.parts) {
			part := &p.parts[at]
			if part.star {
				at++
				back, from = at, n
				continue
			}
			if part.all || part.set != nil && part.set[name[n]] || part.set == nil && part.one == name[n] {
				at, n = at+1, n+1
				continue
			}
		}
		if back < 0 {
			return false
		}
		from++
		at, n = back, from
	}
	return at >= p.any
}
