package node

import (
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The same commands, drawn by lot, to serv and to a real Redis: the answers
// are the same. It empties that Redis. SERV_TEST_REDIS is its address:
//
//	redis-server --port 6390 --save "" &
//	SERV_TEST_REDIS=127.0.0.1:6390 go test ./internal/node -run LikeRedis
func TestRedisAnswersLikeRedis(t *testing.T) {
	addr := os.Getenv("SERV_TEST_REDIS")
	if addr == "" {
		t.Skip("SERV_TEST_REDIS is not set")
	}
	c, in := dialRedis(t, addr)
	_ = c.SetDeadline(time.Now().Add(5 * time.Minute))
	real := func(words ...string) string {
		if _, err := fmt.Fprint(c, command(words...)); err != nil {
			t.Fatal(err)
		}
		return answer(t, in)
	}
	_, _, do := redisServer(t)
	real("FLUSHALL")
	seed, err := strconv.Atoi(os.Getenv("SERV_TEST_SEED"))
	if err != nil {
		seed = os.Getpid()
	}
	r := rand.New(rand.NewPCG(uint64(seed), 1))
	t.Log("SERV_TEST_SEED", seed)
	of := func(words string) func() string {
		all := strings.Fields(words)
		return func() string { return all[r.IntN(len(all))] }
	}
	parts := map[string]func() string{
		"K": of("k1 k2 k3"), "M": of("a b c d e aa"), "N": func() string { return strconv.Itoa(r.IntN(12) - 4) },
		"V": of("1 2 x 10.5 -3 007 1e3 hello 0.25 9223372036854775807"), "F": of("1 2 2 2.5 -1 inf -inf 0.1 1e20 3.0 x nan 1e-7 1e-400 744428711892128384 29486810897443592 2.9025e-4 1.5e300 4.2e-5 123456.789e10 1e17 -7.25e18"),
		"B": of("(1 2 (2 -inf +inf 2.5 3 x"), "T": of("100 200 0 -5 x +3 00012 9223372036854775807 9000000000000000"), "P": of("* k* ?1 [a-c] [^a]* a* k[12] \\a [b-] [b-]c] *[a-b [^ k**1 *?? [\\a-c] [c-a]*"),
	}
	// Each word may have more than one form, with / between them; - is none.
	forms := strings.Split(strings.TrimSpace(`
GET K|SET K V|SET K V NX/XX/GET/KEEPTTL|SET K V EX T|SET K V NX GET|SETNX K V|GETSET K V|GETDEL K|GETEX K EX T|GETEX K PERSIST|APPEND K x|STRLEN K
INCR K|DECR K|INCRBY K N|DECRBY K V|INCRBYFLOAT K V|MGET K K M|MSET K V K V|MSETNX K V M V|MSET K
DEL K|DEL K K|EXISTS K K|TYPE K|EXPIRE K T|EXPIRE K T NX/XX|PERSIST K|TTL K|KEYS P|DBSIZE|SCAN 0 MATCH P COUNT 10/0/x|SCAN 0 TYPE string/hash|HSCAN K 0 NOVALUES/COUNT|SSCAN K 0 MATCH P
RPUSH K V M|LPUSH K V M|RPUSHX K V|LPUSHX K V|LPOP K|RPOP K|LPOP K N|RPOP K N|LLEN K|LRANGE K N N|LINDEX K N|LTRIM K N N|LREM K N V|RPOPLPUSH K K|LMOVE K K LEFT/RIGHT LEFT/RIGHT
HSET K M V|HSET K M V M V|HMSET K M V|HSETNX K M V|HGET K M|HMGET K M M|HGETALL K|HKEYS K|HVALS K|HDEL K M|HDEL K M M|HEXISTS K M|HLEN K|HINCRBY K M N|HINCRBYFLOAT K M V
SADD K M|SADD K M M M|SREM K M|SMEMBERS K|SISMEMBER K M|SMISMEMBER K M M|SCARD K|SINTER K K|SUNION K K|SDIFF K K|SINTERSTORE K K K|SUNIONSTORE K K K|SDIFFSTORE K K K|SMOVE K K M
ZADD K F M|ZADD K F M F M|ZADD K NX/XX/GT/LT/CH F M|ZADD K NX/XX/GT/LT CH/INCR F M|ZINCRBY K F M|ZREM K M|ZCARD K|ZSCORE K M|ZMSCORE K M M|ZRANK K M|ZREVRANK K M
ZRANGE K N N|ZRANGE K N N WITHSCORES/REV|ZREVRANGE K N N WITHSCORES|ZRANGE K B B BYSCORE WITHSCORES|ZRANGE K B B BYSCORE REV|ZRANGE K B B BYSCORE LIMIT N N
ZRANGEBYSCORE K B B|ZRANGEBYSCORE K B B WITHSCORES LIMIT N N|ZREVRANGEBYSCORE K B B|ZCOUNT K B B|ZREMRANGEBYSCORE K B B|ZREMRANGEBYRANK K N N|ZPOPMIN K|ZPOPMAX K N
MULTI|EXEC|EXEC|DISCARD|PING|ECHO V|SELECT 0|UNWATCH`), "\n")
	var all []string
	for _, line := range forms {
		all = append(all, strings.Split(line, "|")...)
	}
	differ := 0
	for i := range 60_000 {
		var words []string
		for _, w := range strings.Fields(all[r.IntN(len(all))]) {
			if draw, ok := parts[w]; ok {
				words = append(words, draw())
			} else {
				options := strings.Split(w, "/")
				words = append(words, options[r.IntN(len(options))])
			}
		}
		if i%50 == 49 {
			words = []string{"DEL", "k1", "k2"}
		}
		want, got := real(words...), do(words...)
		if loose(words[0], want) != loose(words[0], got) {
			if words[0] == "EXEC" {
				got, want = loose("EXEC", got), loose("EXEC", want)
			}
			t.Errorf("%d: %v: %s, Redis says %s", i, words, got, want)
			if differ++; differ > 15 {
				return
			}
		}
	}
}

// loose is an answer without what is not promised: the order of a hash or a
// set, the words of an error, a second that passed.
func loose(name, text string) string {
	if text[0] == '-' {
		return "-" // which of two errors is told first
	}
	switch name {
	case "HGETALL", "HKEYS", "HVALS", "SMEMBERS", "SUNION", "SINTER", "SDIFF", "KEYS", "EXEC", "SCAN", "HSCAN", "SSCAN":
		words := strings.FieldsFunc(text, func(c rune) bool { return strings.ContainsRune("[] ", c) })
		inError := false
		words = slices.DeleteFunc(words, func(w string) bool { // the words of an error in between
			starts := strings.ContainsAny(w[:1], `:"-+`) || w == "nil"
			inError = strings.HasPrefix(w, "-") || inError && !starts
			return inError && !starts
		})
		for i, w := range words {
			if strings.HasPrefix(w, "-") {
				words[i] = "-"
			}
			if w == ":99" || w == ":199" { // a TTL
				words[i] = map[string]string{":99": ":100", ":199": ":200"}[w]
			}
		}
		slices.Sort(words)
		return strings.Join(words, " ")
	case "TTL":
		if v, err := strconv.Atoi(text[1:]); err == nil && v > 0 {
			return strconv.Itoa((v + 9) / 10)
		}
	}
	return text
}
