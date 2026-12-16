package node

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"net"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
)

// redisServer starts a node that answers Redis clients and returns a way
// to send it one command and read one answer.
func redisServer(t *testing.T) (n *Node, addr string, do func(words ...string) string) {
	t.Helper()
	return redisServerOn(t, &chain.Mem{})
}

func redisServerOn(t *testing.T, ledger chain.Chain) (n *Node, addr string, do func(words ...string) string) {
	t.Helper()
	n = New(ledger, chain.AppID{1}, chain.Address{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.ServeRedis(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("the server ended with %v", err)
		}
	})
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	in := bufio.NewReader(c)
	return n, ln.Addr().String(), func(words ...string) string {
		t.Helper()
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, command(words...)); err != nil {
			t.Fatal(err)
		}
		return answer(t, in)
	}
}

func command(words ...string) string {
	var b strings.Builder
	b.WriteString("*" + strconv.Itoa(len(words)) + "\r\n")
	for _, w := range words {
		b.WriteString("$" + strconv.Itoa(len(w)) + "\r\n" + w + "\r\n")
	}
	return b.String()
}

// answer reads one answer and writes it the short way: "+OK", ":3", "nil",
// a string in quotes, an array in brackets.
func answer(t *testing.T, in *bufio.Reader) string {
	t.Helper()
	line, err := in.ReadString('\n')
	if err != nil {
		t.Fatalf("reading an answer: %v", err)
	}
	line = strings.TrimSuffix(line, "\r\n")
	switch line[0] {
	case '$':
		size, _ := strconv.Atoi(line[1:])
		if size < 0 {
			return "nil"
		}
		text := make([]byte, size+2)
		if _, err := io.ReadFull(in, text); err != nil {
			t.Fatal(err)
		}
		return strconv.Quote(string(text[:size]))
	case '*':
		count, _ := strconv.Atoi(line[1:])
		items := make([]string, count)
		for i := range items {
			items[i] = answer(t, in)
		}
		return "[" + strings.Join(items, " ") + "]"
	}
	return line
}

func TestRedisStringsAreTheCache(t *testing.T) {
	n, _, do := redisServer(t)
	for _, c := range []struct {
		want  string
		words []string
	}{
		{"+PONG", []string{"PING"}},
		{`"hi"`, []string{"ping", "hi"}},
		{"+OK", []string{"SELECT", "0"}},
		{"nil", []string{"GET", "user:1"}},
		{"+OK", []string{"SET", "user:1", "ana"}},
		{`"ana"`, []string{"GET", "user:1"}},
		{":-1", []string{"TTL", "user:1"}},
		{"+OK", []string{"SET", "session", "abc", "EX", "100"}},
		{":100|:99", []string{"TTL", "session"}},
		{"+OK", []string{"SETEX", "short", "50", "v"}},
		{":50|:49", []string{"TTL", "short"}},
		{"+OK", []string{"SET", "ms", "v", "px", "1500"}}, // rounded up to whole seconds
		{":2|:1", []string{"TTL", "ms"}},
		{":2000|:1000", []string{"PTTL", "ms"}},
		{`["ana" nil "abc"]`, []string{"MGET", "user:1", "none", "session"}},
		{":2", []string{"EXISTS", "user:1", "none", "session"}},
		{":1", []string{"EXPIRE", "user:1", "30"}},
		{":30|:29", []string{"TTL", "user:1"}},
		{`"ana"`, []string{"GET", "user:1"}},
		{":0", []string{"EXPIRE", "none", "30"}},
		{":2", []string{"DEL", "user:1", "none", "session"}},
		{"nil", []string{"GET", "user:1"}},
		{":-2", []string{"TTL", "user:1"}},
		{":0", []string{"DEL", "user:1"}},
		{"+OK", []string{"SET", "empty", ""}},
		{`""`, []string{"GET", "empty"}},
	} {
		if got := do(c.words...); !slices.Contains(strings.Split(c.want, "|"), got) { // a second may pass
			t.Errorf("%v: %s, want %s", c.words, got, c.want)
		}
	}
	// A delete of what is not there writes nothing.
	before := n.Status().Applied
	do("DEL", "none", "user:1")
	do("GET", "empty")
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("reads and a delete of nothing wrote %d entries", got)
	}
}

func TestRedisListsAreTheQueue(t *testing.T) {
	_, _, do := redisServer(t)
	for _, c := range []struct {
		want  string
		words []string
	}{
		{":0", []string{"LLEN", "jobs"}},
		{"nil", []string{"LPOP", "jobs"}},
		{":2", []string{"RPUSH", "jobs", "a", "b"}},
		{":3", []string{"RPUSH", "jobs", "c"}},
		{":3", []string{"LLEN", "jobs"}},
		{`"a"`, []string{"LPOP", "jobs"}},
		{`"b"`, []string{"LPOP", "jobs"}},
		{`"c"`, []string{"LPOP", "jobs"}},
		{"nil", []string{"LPOP", "jobs"}},
	} {
		if got := do(c.words...); got != c.want {
			t.Errorf("%v: %s, want %s", c.words, got, c.want)
		}
	}
}

func TestRedisRefusals(t *testing.T) {
	n, _, do := redisServer(t)
	before := n.Status().Applied
	for name, c := range map[string]struct {
		want  string
		words []string
	}{
		"a command that is not there":  {"-ERR unknown command 'INCR'", []string{"INCR", "n"}},
		"a name with a line end":       {"-ERR unknown command 'X??+OK'", []string{"X\r\n+OK"}},
		"too few words":                {"-ERR wrong number of arguments for 'get'", []string{"GET"}},
		"too many words":               {"-ERR wrong number of arguments for 'get'", []string{"GET", "a", "b"}},
		"an empty key":                 {"-ERR a key is 1 to 256 bytes", []string{"SET", "", "v"}},
		"a key with a zero":            {"-ERR a key is 1 to 256 bytes", []string{"SET", "a\x00b", "v"}},
		"a list with a zero":           {"-ERR a key is 1 to 256 bytes", []string{"RPUSH", "q\x00b", "v"}},
		"a key too long":               {"-ERR a key is 1 to 256 bytes", []string{"SET", strings.Repeat("k", 257), "v"}},
		"an option that is not there":  {"-ERR this option of SET", []string{"SET", "k", "v", "NX"}},
		"a time to live of nothing":    {"-ERR the time to live", []string{"SET", "k", "v", "EX", "0"}},
		"a time to live that is words": {"-ERR the time to live", []string{"EXPIRE", "k", "soon"}},
		"another database":             {"-ERR there is one database", []string{"SELECT", "1"}},
		"the newer protocol":           {"-NOPROTO", []string{"HELLO", "3"}},
		"a password":                   {"-NOPROTO", []string{"HELLO", "2", "AUTH", "u", "p"}},
	} {
		if got := do(c.words...); !strings.HasPrefix(got, c.want) {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("refused commands wrote %d entries", got)
	}
	// What a client says when it connects is answered.
	for _, words := range [][]string{{"CLIENT", "SETINFO", "LIB-NAME", "x"}, {"COMMAND", "DOCS"}, {"INFO"}, {"HELLO"}} {
		if got := do(words...); strings.HasPrefix(got, "-") {
			t.Errorf("%v: %s", words, got)
		}
	}
}

// What is not an array of strings ends the connection: a plain line is
// also what a web browser sent to this port would say.
func TestRedisClosesOnWhatIsNotACommand(t *testing.T) {
	n, addr, _ := redisServer(t)
	before := n.Status().Applied
	for name, text := range map[string]string{
		"a web request":         "POST / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n*3\r\n$3\r\nSET\r\n$1\r\nk\r\n$1\r\nv\r\n",
		"a plain line":          "SET k v\r\n",
		"too many words":        "*65\r\n",
		"a word too large":      "*1\r\n$99999999\r\n",
		"a word that overruns":  "*1\r\n$3\r\nPINGX\r\n",
		"no words":              "*0\r\n",
		"a line without an end": strings.Repeat("*", 4096), // as much as a line may hold; more would be left unread
	} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		if _, err := io.WriteString(c, text); err != nil {
			t.Fatal(err)
		}
		all, err := io.ReadAll(c) // returns when the server closes
		if err != nil {
			t.Errorf("%s: the connection was not closed: %v", name, err)
		}
		if !strings.HasPrefix(string(all), "-ERR not a Redis command") || strings.Count(string(all), "\r\n") != 1 {
			t.Errorf("%s: answer %q", name, all)
		}
		_ = c.Close()
	}
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("what is not a command wrote %d entries", got)
	}
}

func TestRedisCommandsSentTogetherAndGoodbye(t *testing.T) {
	_, addr, _ := redisServer(t)
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close() //nolint:errcheck // a test
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := io.WriteString(c, command("SET", "a", "1")+command("GET", "a")+command("QUIT")+command("GET", "a")); err != nil {
		t.Fatal(err)
	}
	all, err := io.ReadAll(c)
	if err != nil || string(all) != "+OK\r\n$1\r\n1\r\n+OK\r\n" {
		t.Errorf("answers %q, %v", all, err)
	}
}

// The chain's clock and the node's are not the same clock.
func TestRedisWhenTheChainIsAhead(t *testing.T) {
	var ahead atomic.Uint64
	ahead.Store(5)
	c := &chain.Mem{Now: func() uint64 { return uint64(time.Now().Unix()) + ahead.Load() }}
	n, _, do := redisServerOn(t, c)
	do("SET", "k", "v")
	if got := do("DEL", "k"); got != ":1" {
		t.Fatalf("delete: %s", got)
	}
	before := n.Status().Applied
	for _, c := range [][]string{{"nil", "GET", "k"}, {":0", "EXISTS", "k"}, {":-2", "TTL", "k"}, {":0", "DEL", "k"}} {
		if got := do(c[1:]...); got != c[0] {
			t.Errorf("after the delete, %v: %s, want %s", c[1:], got, c[0])
		}
	}
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("a second delete wrote %d entries", got)
	}
}

func TestRedisCostsNothingWhereNothingChanges(t *testing.T) {
	n, _, do := redisServer(t)
	before := n.Status().Applied
	do("LPOP", "empty")
	do("LPOP", "empty")
	do("LLEN", "empty")
	if got := n.Status().Applied - before; got != 0 {
		t.Errorf("asking an empty queue wrote %d entries", got)
	}
}

// An answer larger than the buffer, and the largest value there is.
func TestRedisLargeValues(t *testing.T) {
	_, _, do := redisServer(t)
	big := strings.Repeat("x", 40_000)
	if got := do("SET", "big", big); got != "+OK" {
		t.Fatalf("set: %.80s", got)
	}
	if got := do("GET", "big"); got != strconv.Quote(big) {
		t.Errorf("get gave %d bytes back", len(got))
	}
	if got := do("MGET", "big", "big", "big"); len(got) < 3*len(big) {
		t.Errorf("mget gave %d bytes back", len(got))
	}
}

// Ending the server ends a connection that is open and silent.
func TestRedisEndsWithOpenConnections(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.ServeRedis(ctx, ln) }()
	c, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close() //nolint:errcheck // a test
	if _, err := io.WriteString(c, command("PING")); err != nil {
		t.Fatal(err)
	}
	if got := answer(t, bufio.NewReader(c)); got != "+PONG" {
		t.Fatal(got)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("ended with %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the server waits for a silent client")
	}
}

func FuzzReadRedis(f *testing.F) {
	for _, seed := range []string{command("SET", "k", "v"), "*1\r\n$4\r\nPING\r\n", "*-1\r\n", "*1\r\n$-1\r\n", "GET k\r\n", "*2\r\n$1\r\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		args, err := readRedis(bufio.NewReaderSize(bytes.NewReader(data), 4096))
		if err == nil && (len(args) == 0 || len(args) > redisArgs) {
			t.Errorf("a command of %d words was read", len(args))
		}
	})
}
