package cgi

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// A server speaks to Redis and to Postgres as it does anywhere: by name, on
// connections that stay open from one request to the next. What it does in
// a question is not kept, also not what the connection remembers.
func TestAServerUsesRedisAndPostgres(t *testing.T) {
	code := built(t, "./testdata/clients")
	r := &Runner{}
	m := state.Machine{Runner: r, SQL: sqldb.Engine{}}
	seq, now := uint64(0), uint64(1700000000)
	apply := func(data []byte) (state.Result, error) {
		seq++
		return m.Apply(chain.Entry{Seq: seq, Time: now, Data: data})
	}
	for _, e := range state.EncodeApp(code) {
		if _, err := apply(e); err != nil {
			t.Fatal(err)
		}
	}
	if r.now.server == nil {
		t.Fatal("it is no server")
	}
	text := func(out []byte, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSpace(string(out[bytes.LastIndex(bytes.TrimSpace(out), []byte("\n"))+1:]))
	}
	target := func(method, kind, what string) []byte {
		return []byte(method + " /?" + kind + "=" + url.QueryEscape(what) + "\n")
	}
	ask := func(kind, what string) string {
		t.Helper()
		return text(m.Query(target("GET", kind, what), nil, now))
	}
	do := func(kind, what string) string {
		t.Helper()
		res, err := apply(state.EncodeCall(target("POST", kind, what), nil))
		return text(res.Value, err)
	}
	for i, c := range []struct {
		got, want string
	}{
		{ask("redis", "GET started"), "yes"},
		{do("redis", "SET a b EX 100"), "+OK"},
		{ask("redis", "SET a lost"), "+OK"},
		{ask("redis", "GET a"), "b"},
		{do("redis", "RPUSH jobs one"), ":1"},
		{ask("redis", "LPOP jobs"), "one"},
		{do("redis", "LPOP jobs"), "one"},
		{ask("redis", "LLEN jobs"), ":0"},
		{do("sql", "INSERT INTO t VALUES (1)"), "CINSERT 0 1 ZI"},
		{ask("sql", "BEGIN"), "CBEGIN ZT"}, // forgotten with the question
		{do("sql", "BEGIN"), "CBEGIN ZT"},
		{do("sql", "INSERT INTO t VALUES (2)"), "CINSERT 0 1 ZT"}, // another request, the same transaction
		{ask("sql", "SELECT count(*) FROM t"), "D2 CSELECT 1 ZT"},
	} {
		if c.got != c.want {
			t.Errorf("%d: %q, want %q", i, c.got, c.want)
		}
	}
	count := func() string {
		out, err := m.SQLQuery("SELECT count(*) AS n FROM t", nil, now)
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := count(); !strings.Contains(got, "[[1]]") {
		t.Errorf("before COMMIT others see %s", got)
	}
	process := r.Process()
	if got := do("sql", "COMMIT"); got != "CCOMMIT ZI" {
		t.Errorf("COMMIT: %q", got)
	}
	if got := count(); !strings.Contains(got, "[[2]]") {
		t.Errorf("after COMMIT others see %s", got)
	}
	if bytes.Equal(process, r.Process()) {
		t.Error("the state of the connection is not in the hash of the server")
	}
	// A blob larger than an entry is kept with the request, and not before.
	const large = "31731ec46c3318e622490d1102d6a5f2d0b33995b35ede8cdbbb76252ee6d87b" // the SHA-256 of 200,000 times "b"
	sum, err := hex.DecodeString(large)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		how  func(kind, what string) string
		kept bool
	}{{ask, false}, {do, true}} {
		if got := c.how("blob", "200000"); got != large+" 200000" {
			t.Errorf("a blob: %q", got)
		}
		if v, ok := m.Blob([32]byte(sum)); ok != c.kept || ok && len(v) != 200_000 {
			t.Errorf("the state has it: %v, %d bytes; want %v", ok, len(v), c.kept)
		}
	}
	now += 200
	if got := ask("redis", "GET a"); got != "$-1" {
		t.Errorf("a value that ran out: %q", got)
	}
}

// Parts of a command and of a message wait for the rest.
func TestServicesWaitForTheRest(t *testing.T) {
	s := services(state.Scratch(sqldb.Engine{}, 1))
	command := "*2\r\n$4\r\nECHO\r\n$2\r\nhi\r\n"
	for n := range len(command) {
		if answer, used, _, last := s.Answer(redisPort, s.Dial(redisPort), []byte(command[:n])); used != 0 || answer != nil || last {
			t.Fatalf("after %d bytes: %q", n, answer)
		}
	}
	if answer, used, _, _ := s.Answer(redisPort, s.Dial(redisPort), []byte(command+"*1")); used != len(command) || string(answer) != "$2\r\nhi\r\n" {
		t.Errorf("%d, %q", used, answer)
	}
	if _, used, _, last := s.Answer(redisPort, s.Dial(redisPort), []byte("GET / HTTP/1.1\r\n")); !last || used == 0 {
		t.Error("what is no command does not end the connection")
	}
	talk := s.Dial(postgresPort)
	hello := binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 9), 3<<16)
	hello = append(hello, 0)
	for n := range len(hello) {
		if _, used, _, last := s.Answer(postgresPort, talk, hello[:n]); used != 0 || last {
			t.Fatalf("after %d bytes of the start", n)
		}
	}
	before := talk.Hash()
	if answer, used, _, last := s.Answer(postgresPort, talk, hello); used != 9 || last || !bytes.HasSuffix(answer, []byte("Z\x00\x00\x00\x05I")) {
		t.Errorf("%d, %q", used, answer)
	}
	if talk.Hash() == before {
		t.Error("being greeted is not in the hash")
	}
}

// One message cannot ask for more than a program could pay: the program is
// told, and what it cost is charged.
func TestOneMessageHasALimit(t *testing.T) {
	s := services(state.Scratch(sqldb.Engine{}, 1))
	talk := s.Dial(postgresPort)
	query := func(sql string) (string, uint64) {
		answer, used, cost, last := s.Answer(postgresPort, talk, append(binary.BigEndian.AppendUint32([]byte("Q"), uint32(len(sql)+5)), sql+"\x00"...))
		if used != len(sql)+6 || last {
			t.Fatalf("%.40s: %d bytes used, last %v", sql, used, last)
		}
		return string(answer), cost
	}
	s.Answer(postgresPort, talk, []byte("\x00\x00\x00\x09\x00\x03\x00\x00\x00"))
	query("CREATE TABLE b (x TEXT)")
	query("INSERT INTO b SELECT printf('%.*c', 400000, 'x')")
	for _, sql := range []string{
		strings.Repeat("SELECT 1;", 5000),
		strings.Repeat("SELECT * FROM b;", 300),
		strings.Repeat("UPDATE b SET x=x RETURNING x;", 300),
		"WITH s(v) AS MATERIALIZED (SELECT printf('%.*c',1000000,'x')), c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<4000) SELECT sum(length(replace(v,'x','yy'))) FROM c,s;SELECT 1",
		strings.Repeat("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<400000) SELECT max(x) FROM c;", 40),
	} {
		answer, cost := query(sql)
		if !strings.Contains(answer, errMessage.Error()) && !strings.Contains(answer, sqldb.ErrWork.Error()) || len(answer) > 2*maxMessageRows || cost > 2*messageSteps {
			t.Errorf("%.40s: %d bytes of answer, %d steps", sql, len(answer), cost)
		}
	}
	for range 20 { // a database of some MiB, and copies of it
		query("INSERT INTO b SELECT printf('%.*c', 400000, 'x')")
	}
	answer, _ := query("BEGIN;" + strings.Repeat("INSERT INTO b VALUES ('y');SAVEPOINT s;", 60))
	if !strings.Contains(answer, "53200") || talk.Size() > 120<<20 {
		t.Errorf("savepoints hold %d bytes", talk.Size())
	}
	query("ROLLBACK")
	// A transaction holds the database once, and one that only reads not
	// longer than its message.
	size := s.store.SQLSize()
	if query("BEGIN;SELECT count(*) FROM b"); talk.Size() > uint64(size)*5/4 {
		t.Errorf("a transaction that read holds %d bytes of a database of %d", talk.Size(), size)
	}
	if query("INSERT INTO b VALUES ('z')"); talk.Size() > uint64(size)*5/4 {
		t.Errorf("a transaction that wrote holds %d bytes of a database of %d", talk.Size(), size)
	}
	query("ROLLBACK")
	for _, m := range []string{"P\x00\x00\x00\x1e\x00SELECT count(*) FROM b\x00\x00\x00", "B\x00\x00\x00\x0c\x00\x00\x00\x00\x00\x00\x00\x00", "E\x00\x00\x00\x09\x00\x00\x00\x00\x00"} {
		out, used, _, _ := s.Answer(postgresPort, talk, []byte(m))
		if used != len(m) || bytes.Contains(out, []byte("ERROR")) || talk.Size() > 10000 {
			t.Errorf("%q: %q, %d bytes held", m[:1], out, talk.Size())
		}
	}
	s.Answer(postgresPort, talk, []byte("S\x00\x00\x00\x04"))
	if talk.Size() > 1000 {
		t.Errorf("after ROLLBACK the connection holds %d bytes", talk.Size())
	}

	// What one call writes to the cache and the queue has a limit too.
	big := "*3\r\n$5\r\nRPUSH\r\n$1\r\nq\r\n$48000\r\n" + strings.Repeat("q", 48000) + "\r\n"
	for i := 0; ; i++ {
		out, _, _, _ := s.Answer(redisPort, s.Dial(redisPort), []byte(big))
		if out[0] == '-' {
			break
		}
		if i > state.MaxWritten/48000 {
			t.Fatal("a call writes without an end")
		}
	}
}

// A connection of a Redis client remembers its transaction, and a copy of it
// goes on alone.
func TestARedisTransactionIsCopied(t *testing.T) {
	s := services(state.Scratch(sqldb.Engine{}, 1))
	talk := s.Dial(redisPort)
	say := func(talk rv.Talk, words ...string) string {
		sent := fmt.Sprintf("*%d\r\n", len(words))
		for _, w := range words {
			sent += fmt.Sprintf("$%d\r\n%s\r\n", len(w), w)
		}
		answer, used, cost, last := s.Answer(redisPort, talk, []byte(sent))
		if used != len(sent) || cost == 0 || last {
			t.Fatalf("%v: %d used, %d steps, %v", words, used, cost, last)
		}
		return string(answer)
	}
	if got := say(talk, "AUTH", "any"); got != "+OK\r\n" { // only the app gets here
		t.Error(got)
	}
	seen := map[[32]byte]bool{talk.Hash(): true}
	for _, words := range [][]string{{"WATCH", "a"}, {"MULTI"}, {"INCR", "a"}, {"INCR", "a"}} {
		size := talk.Size()
		say(talk, words...)
		if seen[talk.Hash()] || words[0] != "MULTI" && talk.Size() <= size {
			t.Errorf("after %v it has the same hash or size", words)
		}
		seen[talk.Hash()] = true
	}
	other := talk.Clone()
	if other.Hash() != talk.Hash() || other.Size() != talk.Size() {
		t.Error("the copy is another")
	}
	say(other, "INCR", "a")
	if got := say(talk, "EXEC"); got != "*2\r\n:1\r\n:2\r\n" {
		t.Errorf("%q", got)
	}
	if got := say(other, "EXEC"); got != "*-1\r\n" { // a changed since
		t.Errorf("%q", got)
	}
}
