package node

import (
	"fmt"
	"strings"
	"sync"
	"testing"
)

// What each command answers, with the answers of Redis itself. Where Redis
// has no order, serv has that of the names.
func TestRedisCommands(t *testing.T) {
	_, _, do := redisServer(t)
	for _, line := range strings.Split(strings.TrimSpace(`
INCR n => :1
INCRBY n 9 => :10
DECR n => :9
DECRBY n 10 => :-1
GET n => "-1"
SET n 9223372036854775807 => +OK
INCR n => -ERR increment or decrement would overflow
SET n 010 => +OK
INCR n => -ERR value is not an integer or out of range
INCRBYFLOAT f 10.5 => "10.5"
INCRBYFLOAT f 0.1 => "10.6"
INCRBYFLOAT f -10.6 => "0"
APPEND s ab => :2
APPEND s cd => :4
STRLEN s => :4
GETSET s x => "abcd"
GETDEL s => "x"
EXISTS s => :0
SET s 1 NX => +OK
SET s 2 NX => nil
SET s 3 XX => +OK
SET none 3 XX => nil
SET s 4 GET => "3"
SET s 5 EX 100 => +OK
SET s 6 KEEPTTL => +OK
PERSIST s => :1
PERSIST s => :0
TTL s => :-1
SETNX s 1 => :0
SETNX s2 1 => :1
GETEX s2 EX 50 => "1"
EXPIRE s2 20 GT => :0
EXPIRE s2 0 => :1
GET s2 => nil
MSET a 1 b 2 => +OK
MSETNX b 3 c 4 => :0
MSETNX c 4 d 5 => :1
MGET a b c d => ["1" "2" "4" "5"]
DEL a b c d n f s => :7
HSET h b 2 a 1 => :2
HSET h a 3 c 4 => :1
HGET h a => "3"
HGET h none => nil
HMGET h a none c => ["3" nil "4"]
HGETALL h => ["a" "3" "b" "2" "c" "4"]
HKEYS h => ["a" "b" "c"]
HVALS h => ["3" "2" "4"]
HLEN h => :3
HEXISTS h a => :1
HINCRBY h a 4 => :7
HINCRBY h new -4 => :-4
HINCRBYFLOAT h a 0.5 => "7.5"
HINCRBY h a 1 => -ERR hash value is not an integer
HSETNX h a 1 => :0
HDEL h a b none => :2
HMSET h a 1 => +OK
HSCAN h 0 MATCH n* => ["0" ["new" "-4"]]
TYPE h => +hash
GET h => -WRONGTYPE Operation against a key holding the wrong kind of value
SADD h x => -WRONGTYPE Operation against a key holding the wrong kind of value
HDEL h a c new => :3
TYPE h => +none
SADD s a b c b => :3
SADD s a => :0
SMEMBERS s => ["a" "b" "c"]
SISMEMBER s a => :1
SMISMEMBER s a x => [:1 :0]
SCARD s => :3
SADD r b c d => :3
SINTER s r => ["b" "c"]
SUNION s r => ["a" "b" "c" "d"]
SDIFF s r => ["a"]
SINTERSTORE u s r => :2
SMOVE u r b => :1
SMOVE u r b => :0
SMEMBERS u => ["c"]
SREM r b c d => :3
EXISTS r => :0
SPOP u => "c"
SPOP u => nil
SRANDMEMBER none 3 => []
ZADD z 1 a 3 c 2 b => :3
ZADD z CH 4 a 3 c => :1
ZADD z NX 9 a => :0
ZADD z GT 3 a 5 c => :0
ZADD z INCR 0.5 b => "2.5"
ZINCRBY z -0.5 b => "2"
ZSCORE z a => "4"
ZMSCORE z a none => ["4" nil]
ZCARD z => :3
ZRANK z b => :0
ZREVRANK z b => :2
ZRANK z none => nil
ZRANGE z 0 -1 => ["b" "a" "c"]
ZRANGE z 0 -1 WITHSCORES => ["b" "2" "a" "4" "c" "5"]
ZREVRANGE z 0 1 => ["c" "a"]
ZRANGE z 0 0 REV => ["c"]
ZRANGE z (2 +inf BYSCORE => ["a" "c"]
ZRANGE z 5 4 BYSCORE REV LIMIT 1 1 => ["a"]
ZRANGEBYSCORE z -inf (5 LIMIT 0 1 => ["b"]
ZREVRANGEBYSCORE z 5 4 WITHSCORES => ["c" "5" "a" "4"]
ZCOUNT z 4 5 => :2
ZREMRANGEBYRANK z 0 0 => :1
ZREMRANGEBYSCORE z 5 5 => :1
ZADD z 1 y 1 x => :2
ZRANGE z 0 -1 => ["x" "y" "a"]
ZPOPMIN z => ["x" "1"]
ZPOPMAX z 2 => ["a" "4" "y" "1"]
ZPOPMIN z => []
ZADD z nan a => -ERR value is not a valid float
ZADD z 1e400 a => -ERR value is not a valid float
EXISTS z => :0
RPUSH l b c => :2
LPUSH l a => :3
LPUSHX none a => :0
LRANGE l 0 -1 => ["a" "b" "c"]
LRANGE l -2 5 => ["b" "c"]
LRANGE l 2 1 => []
LRANGE l -9 -8 => []
LINDEX l -1 => "c"
LINDEX l -4 => nil
LINDEX l 3 => nil
RPOP l => "c"
LPOP l 5 => ["a" "b"]
LPOP l 5 => []
RPUSH l a b a c a => :5
LREM l -2 a => :2
LRANGE l 0 -1 => ["a" "b" "c"]
RPOPLPUSH l m => "c"
LMOVE l l LEFT RIGHT => "a"
LRANGE l 0 -1 => ["b" "a"]
LTRIM l 1 5 => +OK
LRANGE l 0 -1 => ["a"]
TYPE l => +list
SET l x => +OK
TYPE l => +string
DEL l m s => :3
MSET user:1 a user:2 b post:1 c => +OK
KEYS user:* => ["user:1" "user:2"]
KEYS user:[^1] => ["user:2"]
KEYS *:? => ["post:1" "user:1" "user:2"]
SCAN 0 MATCH p*1 COUNT 5 => ["0" ["post:1"]]
SCAN 0 TYPE hash => ["0" []]
DBSIZE => :3
MULTI => +OK
INCR k => +QUEUED
HSET h f v => +QUEUED
GET k => +QUEUED
EXEC => [:1 :1 "1"]
MULTI => +OK
GET => -ERR wrong number of arguments for 'get'
EXEC => -EXECABORT Transaction discarded because of previous errors.
MULTI => +OK
HGET k f => +QUEUED
INCR k => +QUEUED
EXEC => [-WRONGTYPE Operation against a key holding the wrong kind of value :2]
MULTI => +OK
SET k 9 => +QUEUED
DISCARD => +OK
GET k => "2"
WATCH k => +OK
MULTI => +OK
INCR k => +QUEUED
EXEC => [:3]
WATCH k => +OK
SET k 7 => +OK
MULTI => +OK
INCR k => +QUEUED
EXEC => []
GET k => "7"
RPUSH again a => :1
WATCH again => +OK
LPOP again => "a"
RPUSH again a => :1
MULTI => +OK
RPUSH again b => +QUEUED
EXEC => []
DEL again => :1
EXEC => -ERR EXEC without MULTI`), "\n") {
		words, want, _ := strings.Cut(line, " => ")
		if got := do(strings.Fields(words)...); got != want {
			t.Errorf("%s: %s, want %s", words, got, want)
		}
	}
}

// Commands that change nothing cost nothing.
func TestRedisReadsWriteNothing(t *testing.T) {
	n, _, do := redisServer(t)
	do("SET", "k", "v")
	do("SADD", "s", "a")
	before := n.Status().Applied
	for _, line := range []string{"SET k w NX", "SADD s a", "HGETALL none", "DEL none", "SREM s b", "ZADD z XX 1 a", "PERSIST k", "EXPIRE none 1", "LTRIM none 0 1", "INCR s", "SINTERSTORE none a b", "SET k v", "SCAN 0", "SRANDMEMBER s", "RPOPLPUSH none k2", "WATCH k"} {
		do(strings.Fields(line)...)
	}
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("%d entries", got)
	}
}

// Two clients that count at the same time count twice.
func TestRedisCountersFromManyClients(t *testing.T) {
	_, addr, do := redisServer(t)
	var wg sync.WaitGroup
	for range 8 {
		c, in := dialRedis(t, addr)
		wg.Go(func() {
			for range 25 {
				if _, err := fmt.Fprint(c, command("INCR", "hits")); err != nil {
					t.Error(err)
					return
				}
				if _, err := in.ReadString('\n'); err != nil {
					t.Error(err)
					return
				}
			}
		})
	}
	wg.Wait()
	if got := do("GET", "hits"); got != `"200"` {
		t.Error(got)
	}
}
