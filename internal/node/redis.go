package node

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/sgnd/serv/internal/state"
)

// The Redis protocol: the cache and the queue of a node the way existing
// Redis clients speak to them. A string of Redis is a value of the cache
// (SET, GET, DEL, EXISTS, EXPIRE, TTL, MGET); a list of Redis is a queue
// (RPUSH, LPOP, LLEN: in at the end, out at the front). Strings and lists
// have names of their own, so one name can be both.
//
// Every write is an entry in the log: it is on the chain, readable by
// anyone, and paid for. There are no passwords, so ServeRedis is for a
// local address only. Not there: counters (INCR), hashes, sets, sorted
// sets, streams, publish and subscribe, transactions, scripts, scans.

const (
	redisConns   = 256             // at one time
	redisArgs    = 64              // of one command
	redisIdle    = 5 * time.Minute // a connection without a command
	redisTimeout = 2 * time.Minute // one command, with its writes to the chain
)

// errRedis is a command that cannot be read: the connection is closed.
var errRedis = errors.New("not a Redis command")

// ServeRedis answers Redis clients on ln until ctx ends. It closes ln.
func (n *Node) ServeRedis(ctx context.Context, ln net.Listener) error {
	return serveConns(ctx, ln, "redis", redisConns, n.redis)
}

// serveConns hands every connection to ln to handle, at most limit at a
// time, until ctx ends. It closes ln and waits for the connections.
func serveConns(ctx context.Context, ln net.Listener, name string, limit int, handle func(context.Context, net.Conn)) error {
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		conns = map[net.Conn]struct{}{}
	)
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(ctx, func() {
		_ = ln.Close() // ends Accept below
		mu.Lock()
		defer mu.Unlock()
		for c := range conns {
			_ = c.Close() // ends its read
		}
	})
	defer stop()
	defer wg.Wait()
	defer cancel() // before the wait: on an error the connections are closed, not waited for
	slots := make(chan struct{}, limit)
	for {
		c, err := ln.Accept()
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(err, net.ErrClosed) {
				return fmt.Errorf("%s: %w", name, err)
			}
			// Out of file handles, most likely: it passes when a connection ends.
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(100 * time.Millisecond):
			}
			continue
		}
		select {
		case slots <- struct{}{}:
		default:
			_ = c.Close() // full
			continue
		}
		mu.Lock()
		conns[c] = struct{}{}
		mu.Unlock()
		wg.Go(func() {
			defer func() {
				_ = c.Close()
				mu.Lock()
				delete(conns, c)
				mu.Unlock()
				<-slots
			}()
			if ctx.Err() == nil { // else the close may have missed this one
				handle(ctx, c)
			}
		})
	}
}

// redis answers the commands of one connection.
func (n *Node) redis(ctx context.Context, c net.Conn) {
	in, out := bufio.NewReaderSize(c, 4096), bufio.NewWriter(c)
	for {
		_ = c.SetReadDeadline(time.Now().Add(redisIdle))
		args, err := readRedis(in)
		if err != nil {
			if errors.Is(err, errRedis) {
				_, _ = out.WriteString("-ERR " + err.Error() + "\r\n")
				_ = out.Flush()
			}
			return
		}
		// Set for every command: an answer larger than the buffer is sent while it is written.
		_ = c.SetWriteDeadline(time.Now().Add(2 * redisTimeout))
		cmdCtx, cancel := context.WithTimeout(ctx, redisTimeout)
		quit := n.redisDo(cmdCtx, out, args)
		cancel()
		if in.Buffered() == 0 || quit { // answers of commands sent together go out together
			if out.Flush() != nil || quit {
				return
			}
		}
	}
}

// readRedis reads one command: an array of strings with their lengths. The
// older form, a plain line, is refused: it is also what a web browser sent
// to this port would look like.
func readRedis(in *bufio.Reader) ([][]byte, error) {
	count, err := redisLen(in, '*', redisArgs)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("%w: no words", errRedis)
	}
	args := make([][]byte, 0, count)
	for range count {
		size, err := redisLen(in, '$', state.MaxValue)
		if err != nil {
			return nil, err
		}
		word := make([]byte, size+2)
		if _, err := io.ReadFull(in, word); err != nil {
			return nil, err
		}
		if string(word[size:]) != "\r\n" {
			return nil, fmt.Errorf("%w: a word does not end where it says", errRedis)
		}
		args = append(args, word[:size])
	}
	return args, nil
}

// redisLen reads a line that is kind and a number from 0 to most.
func redisLen(in *bufio.Reader, kind byte, most int) (int, error) {
	line, err := in.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return 0, fmt.Errorf("%w: a line is too long", errRedis)
	}
	if err != nil {
		return 0, err
	}
	if len(line) < 4 || line[0] != kind || line[len(line)-2] != '\r' {
		return 0, fmt.Errorf("%w: commands are arrays of strings with lengths", errRedis)
	}
	v, err := strconv.ParseUint(string(line[1:len(line)-2]), 10, 31)
	if err != nil || int(v) > most {
		return 0, fmt.Errorf("%w: a length is not a number from 0 to %d", errRedis, most)
	}
	return int(v), nil
}

// resp writes the answers of the protocol.
type resp struct{ w *bufio.Writer }

func (r resp) ok()             { _, _ = r.w.WriteString("+OK\r\n") }
func (r resp) simple(s string) { _, _ = r.w.WriteString("+" + s + "\r\n") }
func (r resp) int(v int64)     { _, _ = r.w.WriteString(":" + strconv.FormatInt(v, 10) + "\r\n") }
func (r resp) array(n int)     { _, _ = r.w.WriteString("*" + strconv.Itoa(n) + "\r\n") }
func (r resp) null()           { _, _ = r.w.WriteString("$-1\r\n") }
func (r resp) bulk(b []byte) {
	_, _ = r.w.WriteString("$" + strconv.Itoa(len(b)) + "\r\n")
	_, _ = r.w.Write(b)
	_, _ = r.w.WriteString("\r\n")
}

// fail answers an error. The text is ours and has no line end.
func (r resp) fail(format string, a ...any) {
	text := strings.NewReplacer("\r", " ", "\n", " ").Replace(fmt.Sprintf(format, a...))
	_, _ = r.w.WriteString("-ERR " + text + "\r\n")
}

// forever is the time to live of a string set without one.
const forever = math.MaxUint64

// redisDo answers one command. It reports whether the client said goodbye.
func (n *Node) redisDo(ctx context.Context, w *bufio.Writer, args [][]byte) (quit bool) {
	r := resp{w}
	name := strings.ToUpper(string(args[0]))
	args = args[1:]
	now := n.Now()

	arity := map[string][2]int{ // fewest and most words after the name; -1: any number
		"PING": {0, 1}, "ECHO": {1, 1}, "QUIT": {0, 0}, "SELECT": {1, 1}, "HELLO": {0, -1},
		"CLIENT": {1, -1}, "COMMAND": {0, -1}, "INFO": {0, -1},
		"GET": {1, 1}, "SET": {2, 4}, "SETEX": {3, 3}, "PSETEX": {3, 3}, "MGET": {1, -1},
		"DEL": {1, -1}, "UNLINK": {1, -1}, "EXISTS": {1, -1},
		"EXPIRE": {2, 2}, "PEXPIRE": {2, 2}, "TTL": {1, 1}, "PTTL": {1, 1},
		"RPUSH": {2, -1}, "LPOP": {1, 1}, "LLEN": {1, 1},
	}
	want, known := arity[name]
	if !known {
		r.fail("unknown command '%s': serv does not have it yet", printable(name))
		return false
	}
	if len(args) < want[0] || want[1] >= 0 && len(args) > want[1] {
		r.fail("wrong number of arguments for '%s'", strings.ToLower(name))
		return false
	}
	if until, paid := n.Paid(); !paid && name != "PING" && name != "QUIT" {
		r.fail("%s", unpaid(until))
		return false
	}
	for _, key := range keysOf(name, args) {
		if len(key) == 0 || len(key) > state.MaxKey || bytes.IndexByte(key, 0) >= 0 {
			r.fail("a key is 1 to %d bytes, none of them 0", state.MaxKey)
			return false
		}
	}
	// write sends one entry to the log; it answers the error itself.
	write := func(entry []byte) (state.Result, bool) {
		res, err := n.Write(ctx, entry)
		if err != nil {
			r.fail("the write failed: %v", err)
			return res, false
		}
		return res, true
	}
	get := func(key []byte) (v []byte, ok bool) {
		n.View(func(m *state.Machine) { v, ok = m.Cache(string(key), now) })
		return v, ok
	}
	set := func(key, value []byte, ttl uint64) bool {
		_, ok := write(state.EncodeCacheSet(string(key), value, ttl))
		return ok
	}

	switch name {
	case "PING":
		if len(args) == 1 {
			r.bulk(args[0])
		} else {
			r.simple("PONG")
		}
	case "ECHO":
		r.bulk(args[0])
	case "QUIT":
		r.ok()
		return true
	case "SELECT":
		if string(args[0]) != "0" {
			r.fail("there is one database, 0")
		} else {
			r.ok()
		}
	case "HELLO":
		if len(args) > 1 || len(args) == 1 && string(args[0]) != "2" {
			_, _ = w.WriteString("-NOPROTO this node speaks version 2 of the protocol, without passwords\r\n")
			return false
		}
		r.array(8)
		for _, pair := range [][2]string{{"server", "serv"}, {"version", "7.0.0"}, {"mode", "standalone"}, {"role", "master"}} {
			r.bulk([]byte(pair[0]))
			r.bulk([]byte(pair[1]))
		}
	case "CLIENT": // names and library notes of a client: taken, not kept
		r.ok()
	case "COMMAND": // a client asking what there is, to complete what is typed
		r.array(0)
	case "INFO":
		r.bulk([]byte("# Server\r\nserver_name:serv\r\nredis_version:7.0.0\r\nredis_mode:standalone\r\n"))

	case "GET":
		if v, ok := get(args[0]); ok {
			r.bulk(v)
		} else {
			r.null()
		}
	case "MGET":
		r.array(len(args))
		for _, key := range args {
			if v, ok := get(key); ok {
				r.bulk(v)
			} else {
				r.null()
			}
		}
	case "SET", "SETEX", "PSETEX":
		key, value, ttl := args[0], args[1], uint64(forever)
		unit, amount := "", []byte(nil)
		switch {
		case name == "SETEX":
			unit, amount, value = "EX", args[1], args[2]
		case name == "PSETEX":
			unit, amount, value = "PX", args[1], args[2]
		case len(args) == 4:
			unit, amount = strings.ToUpper(string(args[2])), args[3]
		case len(args) == 3:
			r.fail("this option of SET is not there yet; there are EX and PX")
			return false
		}
		if unit != "" {
			var ok bool
			if ttl, ok = seconds(unit, amount); !ok {
				r.fail("the time to live is EX or PX and a number above 0")
				return false
			}
		}
		if set(key, value, ttl) {
			r.ok()
		}
	case "DEL", "UNLINK":
		removed := int64(0)
		for _, key := range args {
			if _, ok := get(key); !ok {
				continue
			}
			if !set(key, nil, 0) { // a value that has run out at once
				return false
			}
			removed++
		}
		r.int(removed)
	case "EXISTS":
		found := int64(0)
		for _, key := range args {
			if _, ok := get(key); ok {
				found++
			}
		}
		r.int(found)
	case "EXPIRE", "PEXPIRE":
		unit := map[string]string{"EXPIRE": "EX", "PEXPIRE": "PX"}[name]
		ttl, ok := seconds(unit, args[1])
		if !ok {
			r.fail("the time to live is a number above 0")
			return false
		}
		v, ok := get(args[0])
		if !ok {
			r.int(0)
			return false
		}
		// Read, then written again: another writer in between is overwritten.
		if set(args[0], v, ttl) {
			r.int(1)
		}
	case "TTL", "PTTL":
		var expiry uint64
		var ok bool
		n.View(func(m *state.Machine) { expiry, ok = m.CacheExpiry(string(args[0])) })
		switch {
		case !ok || now >= expiry:
			r.int(-2)
		case expiry == forever:
			r.int(-1)
		case name == "PTTL":
			r.int(int64(min(expiry-now, math.MaxInt64/1000)) * 1000)
		default:
			r.int(int64(min(expiry-now, math.MaxInt64)))
		}

	case "RPUSH":
		for _, msg := range args[1:] {
			if _, ok := write(state.EncodeQueuePush(string(args[0]), msg)); !ok {
				return false
			}
		}
		var length uint64
		n.View(func(m *state.Machine) { length = m.QueueLen(string(args[0])) })
		r.int(int64(min(length, math.MaxInt64)))
	case "LPOP":
		var waiting uint64
		n.View(func(m *state.Machine) { waiting = m.QueueLen(string(args[0])) })
		if waiting == 0 { // a worker asking an empty queue again and again pays nothing
			r.null()
			return false
		}
		res, ok := write(state.EncodeQueuePop(string(args[0])))
		switch {
		case !ok:
		case res.Found:
			r.bulk(res.Value)
		default:
			r.null()
		}
	case "LLEN":
		var length uint64
		n.View(func(m *state.Machine) { length = m.QueueLen(string(args[0])) })
		r.int(int64(min(length, math.MaxInt64)))
	}
	return false
}

// keysOf returns the words of a command that are keys.
func keysOf(name string, args [][]byte) [][]byte {
	switch name {
	case "GET", "SET", "SETEX", "PSETEX", "EXPIRE", "PEXPIRE", "TTL", "PTTL", "RPUSH", "LPOP", "LLEN":
		return args[:1]
	case "MGET", "DEL", "UNLINK", "EXISTS":
		return args
	}
	return nil
}

// seconds reads a time to live: whole seconds (EX), or milliseconds (PX)
// rounded up, because the clock of the log counts seconds.
func seconds(unit string, amount []byte) (uint64, bool) {
	v, err := strconv.ParseUint(string(amount), 10, 62)
	if err != nil || v == 0 {
		return 0, false
	}
	switch unit {
	case "EX":
		return v, true
	case "PX":
		return (v + 999) / 1000, true
	}
	return 0, false
}

// printable is s, short and without bytes that would change the answer.
func printable(s string) string {
	if len(s) > 32 {
		s = s[:32]
	}
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r > 0x7e {
			return '?'
		}
		return r
	}, s)
}
