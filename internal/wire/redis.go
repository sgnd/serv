package wire

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/state"
)

// The Redis protocol: what existing Redis clients say to the cache and the
// queue of an app, and to hashes, sets and sorted sets beside them. What a
// command does is in package state; here are the words on the connection,
// and the transactions.
//
// What a command changes is an entry in the log: it is on the chain,
// readable by anyone, and paid for. A command that changes nothing is none.
// There are no passwords, so it is for a local address only. Not there:
// waiting (BLPOP), streams, publish and subscribe, scripts.

const (
	redisArgs = 1024      // of one command
	redisSize = 512 << 10 // bytes of one command, and of those of a transaction
	redisMany = 1024      // commands of a transaction
	// redisEntry is the most bytes a transaction from outside has: what it
	// changes is one entry of the log, which holds 64 KiB.
	redisEntry = 64<<10 - 64
)

// ErrRedis is a command that cannot be read: the connection is closed.
var ErrRedis = errors.New("not a Redis command")

// ReadRedis reads one command: an array of strings with their lengths. The
// older form, a plain line, is refused: it is also what a web browser sent
// to this port would look like.
func ReadRedis(in *bufio.Reader) ([][]byte, error) {
	count, err := redisLen(in, '*', redisArgs)
	if err != nil {
		return nil, err
	}
	if count == 0 {
		return nil, fmt.Errorf("%w: no words", ErrRedis)
	}
	var args [][]byte
	total := 0
	for range count {
		size, err := redisLen(in, '$', state.MaxValue)
		if err != nil {
			return nil, err
		}
		if total += size + 32; total > redisSize {
			return nil, fmt.Errorf("%w: it has more than %d bytes", ErrRedis, redisSize)
		}
		word := make([]byte, size+2)
		if _, err := io.ReadFull(in, word); err != nil {
			return nil, err
		}
		if string(word[size:]) != "\r\n" {
			return nil, fmt.Errorf("%w: a word does not end where it says", ErrRedis)
		}
		args = append(args, word[:size])
	}
	return args, nil
}

// redisLen reads a line that is kind and a number from 0 to most.
func redisLen(in *bufio.Reader, kind byte, most int) (int, error) {
	line, err := in.ReadSlice('\n')
	if errors.Is(err, bufio.ErrBufferFull) {
		return 0, fmt.Errorf("%w: a line is too long", ErrRedis)
	}
	if err != nil {
		return 0, err
	}
	if len(line) < 4 || line[0] != kind || line[len(line)-2] != '\r' {
		return 0, fmt.Errorf("%w: commands are arrays of strings with lengths", ErrRedis)
	}
	v, err := strconv.ParseUint(string(line[1:len(line)-2]), 10, 31)
	if err != nil || int(v) > most {
		return 0, fmt.Errorf("%w: a length is not a number from 0 to %d", ErrRedis, most)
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

// Redis is one connection of a Redis client.
type Redis struct {
	// Inside is for a connection that only the app itself can make: a
	// password is taken there, whatever it is.
	Inside bool

	open    bool       // after MULTI
	broken  bool       // a command after MULTI was refused
	waiting [][][]byte // the commands after MULTI
	watched [][][]byte // the conditions of WATCH, as commands
	size    int        // bytes of both
	entry   int        // bytes of both in an entry
}

// own are the commands that are answered here: the fewest and the most words
// after the name; -1 is any number.
var own = map[string][2]int{
	"PING": {0, 1}, "ECHO": {1, 1}, "QUIT": {0, 0}, "SELECT": {1, 1}, "HELLO": {0, -1}, "AUTH": {1, 2}, "RESET": {0, 0},
	"CLIENT": {1, -1}, "COMMAND": {0, -1}, "INFO": {0, -1}, "CONFIG": {2, -1}, "TIME": {0, 0},
	"MULTI": {0, 0}, "EXEC": {0, 0}, "DISCARD": {0, 0}, "WATCH": {1, -1}, "UNWATCH": {0, 0},
}

// Answer answers one command. It reports whether the client said goodbye.
func (c *Redis) Answer(ctx context.Context, s Store, w *bufio.Writer, words [][]byte) (quit bool) {
	r := resp{w}
	name := strings.ToUpper(string(words[0]))
	args := words[1:]
	want, mine := own[name]
	known, fits := mine, len(args) >= want[0] && (want[1] < 0 || len(args) <= want[1])
	if !mine && !strings.HasPrefix(name, " ") { // a name with a space is not for clients
		known, fits = state.RedisCommand(name, len(args))
	}
	refused := true
	switch why := s.Unpaid(); {
	case !known:
		r.fail("unknown command '%s': serv does not have it yet", printable(name))
	case !fits:
		r.fail("wrong number of arguments for '%s'", strings.ToLower(name))
	case why != "" && name != "PING" && name != "QUIT":
		r.fail("%s", why)
	case c.open && (!mine || queues(name)) && (len(c.waiting) == redisMany || c.size+size(words) > redisSize):
		r.fail("a transaction is at most %d commands and %d bytes", redisMany, redisSize)
	case c.open && (!mine || queues(name)) && !c.Inside && c.entry+entry(words) > redisEntry:
		r.fail("a transaction is one entry of the log: at most %d bytes", redisEntry)
	case c.open && mine && !queues(name) && !slices.Contains([]string{"EXEC", "DISCARD", "MULTI", "WATCH", "QUIT", "RESET"}, name):
		r.fail("%s has no place in a transaction", name)
	default:
		refused = false
	}
	if refused {
		c.broken = c.broken || c.open
		return false
	}
	if c.open && (!mine || queues(name)) {
		c.waiting = append(c.waiting, words)
		c.size += size(words)
		c.entry += entry(words)
		r.simple("QUEUED")
		return false
	}
	if !mine {
		if reply, _, err := s.Redis(ctx, [][][]byte{words}); err != nil {
			r.fail("%v", err)
		} else {
			_, _ = w.Write(reply)
		}
		return false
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
	case "AUTH":
		if !c.Inside {
			r.fail("there are no passwords: anyone who reaches this address is let in")
		} else {
			r.ok()
		}
	case "HELLO":
		if len(args) > 0 && string(args[0]) != "2" || len(args) > 1 && !c.Inside {
			_, _ = w.WriteString("-NOPROTO this node speaks version 2 of the protocol, without passwords\r\n")
			return false
		}
		r.array(8)
		for _, pair := range [][2]string{{"server", "serv"}, {"version", "7.0.0"}, {"mode", "standalone"}, {"role", "master"}} {
			r.bulk([]byte(pair[0]))
			r.bulk([]byte(pair[1]))
		}
	case "CLIENT": // names and library notes of a client: taken, not kept
		switch strings.ToUpper(string(args[0])) {
		case "ID":
			r.int(1)
		case "GETNAME":
			r.null()
		default:
			r.ok()
		}
	case "COMMAND", "CONFIG": // a client asking what there is
		r.array(0)
	case "INFO":
		r.bulk([]byte("# Server\r\nserver_name:serv\r\nredis_version:7.0.0\r\nredis_mode:standalone\r\n"))
	case "TIME":
		r.array(2)
		r.bulk(strconv.AppendUint(nil, s.Now(), 10))
		r.bulk([]byte("0"))

	case "RESET":
		c.end()
		r.simple("RESET")
	case "MULTI":
		if c.open {
			r.fail("MULTI calls can not be nested")
			return false
		}
		c.open = true
		r.ok()
	case "DISCARD":
		if !c.open {
			r.fail("DISCARD without MULTI")
			return false
		}
		c.end()
		r.ok()
	case "EXEC":
		c.exec(ctx, s, r)
	case "UNWATCH":
		c.end()
		r.ok()
	case "WATCH":
		c.watch(ctx, s, r, args)
	}
	return false
}

// end forgets a transaction.
func (c *Redis) end() { *c = Redis{Inside: c.Inside} }

// watch remembers what is behind some names now.
func (c *Redis) watch(ctx context.Context, s Store, r resp, keys [][]byte) {
	if c.open {
		r.fail("WATCH inside MULTI is not allowed")
		return
	}
	for _, key := range keys {
		if len(c.watched) == redisMany || c.size+len(key)+200 > redisSize {
			r.fail("too many keys are watched")
			return
		}
		reply, _, err := s.Redis(ctx, [][][]byte{state.RedisMark(key)})
		if err != nil {
			r.fail("%v", err)
			return
		}
		_, mark, ok := bytes.Cut(reply, []byte("\r\n"))
		if reply[0] != '$' || !ok || len(mark) < 2 {
			_, _ = r.w.Write(reply) // the name is none
			return
		}
		condition := state.RedisMarked(key, mark[:len(mark)-2])
		c.watched = append(c.watched, condition)
		c.size += size(condition)
		c.entry += entry(condition)
	}
	r.ok()
}

func (c *Redis) exec(ctx context.Context, s Store, r resp) {
	t := *c
	if !t.open {
		r.fail("EXEC without MULTI")
		return
	}
	c.end()
	if t.broken {
		_, _ = r.w.WriteString("-EXECABORT Transaction discarded because of previous errors.\r\n")
		return
	}
	// What is answered here waits for the answers of the others.
	commands := t.watched
	for _, words := range t.waiting {
		if !queues(strings.ToUpper(string(words[0]))) {
			commands = append(commands, words)
		}
	}
	reply := []byte(nil)
	if len(commands) > 0 {
		var err error
		reply, _, err = s.Redis(ctx, commands)
		if errors.Is(err, state.ErrRedisChanged) {
			r.array(-1)
			return
		}
		if err != nil {
			r.fail("%v", err)
			return
		}
	}
	r.array(len(t.waiting))
	for _, words := range t.waiting {
		if queues(strings.ToUpper(string(words[0]))) {
			c.Answer(ctx, s, r.w, words)
			continue
		}
		n := replyLen(reply)
		_, _ = r.w.Write(reply[:n])
		reply = reply[n:]
	}
}

// queues reports whether a command that is answered here may wait in a
// transaction.
func queues(name string) bool {
	switch name {
	case "PING", "ECHO", "SELECT", "TIME", "UNWATCH", "CLIENT", "COMMAND", "INFO", "CONFIG":
		return true
	}
	return false
}

// replyLen is how long the first answer in b is.
func replyLen(b []byte) int {
	at := 0
	for answers := 1; answers > 0 && at < len(b); answers-- {
		end := bytes.IndexByte(b[at:], '\n')
		if end < 0 {
			return len(b)
		}
		line := b[at : at+end+1]
		at += len(line)
		n, _ := strconv.Atoi(string(bytes.TrimSpace(line[1:])))
		switch {
		case line[0] == '$' && n >= 0:
			at += n + 2
		case line[0] == '*' && n > 0:
			answers += n
		}
	}
	return min(at, len(b))
}

// entry is about how many bytes a command is in an entry of the log.
func entry(words [][]byte) int {
	n := 3
	for _, w := range words {
		n += len(w) + 3
	}
	return n
}

// size is about how many bytes the words of a command are.
func size(words [][]byte) int {
	n := 64
	for _, w := range words {
		n += len(w) + 32
	}
	return n
}

// Clone returns a copy that shares nothing that changes.
func (c *Redis) Clone() *Redis {
	copied := *c
	copied.waiting, copied.watched = slices.Clone(c.waiting), slices.Clone(c.watched)
	return &copied
}

// Size is about how many bytes the connection holds.
func (c *Redis) Size() uint64 { return 128 + uint64(c.size) }

// Hash is one of all that the connection remembers.
func (c *Redis) Hash() [32]byte {
	b := fmt.Appendf(nil, "%t %t %t %d %d", c.Inside, c.open, c.broken, len(c.waiting), len(c.watched))
	b = append(b, state.EncodeRedis(c.waiting)...)
	return sha256.Sum256(append(b, state.EncodeRedis(c.watched)...))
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
