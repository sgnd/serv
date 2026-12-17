package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
)

// pgClient speaks the Postgres protocol as a client would, by hand.
type pgClient struct {
	t  *testing.T
	c  net.Conn
	in *bufio.Reader
}

// pgServer starts a node that answers Postgres clients.
func pgServer(t *testing.T) (*Node, string) {
	t.Helper()
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- n.ServePostgres(ctx, ln) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("ServePostgres: %v", err)
		}
	})
	return n, ln.Addr().String()
}

func pgDial(t *testing.T, addr string) *pgClient {
	t.Helper()
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = c.Close() })
	_ = c.SetDeadline(time.Now().Add(20 * time.Second))
	p := &pgClient{t, c, bufio.NewReader(c)}
	body := append(binary.BigEndian.AppendUint32(nil, pgProtocol3), "user\x00app\x00database\x00app\x00\x00"...)
	p.raw(append(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)), body...))
	if got := p.until('Z'); !strings.HasPrefix(got, "R S(server_version=17.0 (serv))") || !strings.HasSuffix(got, "K Z(I)") {
		t.Fatalf("the greeting: %s", got)
	}
	return p
}

func (p *pgClient) raw(b []byte) {
	p.t.Helper()
	if _, err := p.c.Write(b); err != nil {
		p.t.Fatal(err)
	}
}

func (p *pgClient) send(kind byte, body ...[]byte) {
	p.t.Helper()
	all := bytes.Join(body, nil)
	p.raw(append(append([]byte{kind}, binary.BigEndian.AppendUint32(nil, uint32(len(all)+4))...), all...))
}

func z(s string) []byte   { return append([]byte(s), 0) }
func u16(n int) []byte    { return binary.BigEndian.AppendUint16(nil, uint16(n)) }
func u32(n uint32) []byte { return binary.BigEndian.AppendUint32(nil, n) }
func val(s string) []byte { return append(u32(uint32(len(s))), s...) }
func null() []byte        { return u32(0xffffffff) }

// until reads messages up to one of kind last and tells them as text, such
// as "T(id:20,body:25) D(1,first) C(SELECT 1) Z(I)".
func (p *pgClient) until(last byte) string {
	p.t.Helper()
	var out []string
	for {
		var head [5]byte
		if _, err := io.ReadFull(p.in, head[:]); err != nil {
			p.t.Fatalf("reading after %v: %v", out, err)
		}
		body := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
		if _, err := io.ReadFull(p.in, body); err != nil {
			p.t.Fatal(err)
		}
		r := &pgReader{b: body}
		text := string(head[0])
		switch head[0] {
		case 'S':
			text += "(" + r.text() + "=" + r.text() + ")"
		case 'Z':
			text += "(" + string(body) + ")"
		case 'C':
			text += "(" + r.text() + ")"
		case 'E', 'N':
			fields := map[byte]string{}
			for k := r.byte(); k != 0; k = r.byte() {
				fields[k] = r.text()
			}
			text += "(" + fields['S'] + " " + fields['C'] + " " + fields['M'] + ")"
		case 'T':
			var cols []string
			for range r.u16() {
				name := r.text()
				r.bytes(6)
				cols = append(cols, fmt.Sprintf("%s:%d", name, r.u32()))
				r.bytes(8)
			}
			text += "(" + strings.Join(cols, ",") + ")"
		case 'D':
			var vals []string
			for range r.u16() {
				if size := r.u32(); size == 0xffffffff {
					vals = append(vals, "NULL")
				} else {
					vals = append(vals, string(r.bytes(size)))
				}
			}
			text += "(" + strings.Join(vals, ",") + ")"
		case 't':
			var kinds []string
			for range r.u16() {
				kinds = append(kinds, fmt.Sprint(r.u32()))
			}
			text += "(" + strings.Join(kinds, ",") + ")"
		}
		out = append(out, text)
		if head[0] == last {
			return strings.Join(out, " ")
		}
	}
}

func (p *pgClient) query(sql string) string {
	p.t.Helper()
	p.send('Q', z(sql))
	return p.until('Z')
}

func TestPostgresSimpleQueries(t *testing.T) {
	n, addr := pgServer(t)
	p := pgDial(t, addr)
	for _, c := range []struct{ sql, want string }{
		{"CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, stars INTEGER, score REAL)", "C(CREATE TABLE) Z(I)"},
		{"INSERT INTO notes (body, stars, score) VALUES ('first', 5, 1.5), ('se;cond', NULL, 2)", "C(INSERT 0 2) Z(I)"},
		{"SELECT * FROM notes ORDER BY id", "T(id:20,body:25,stars:20,score:701) D(1,first,5,1.5) D(2,se;cond,NULL,2) C(SELECT 2) Z(I)"},
		{"UPDATE notes SET stars = 4 WHERE id = 1; -- a comment; with a semicolon\nDELETE FROM notes WHERE id = 9;", "C(UPDATE 1) C(DELETE 0) Z(I)"},
		{"", "I Z(I)"},
		{" ; /* nothing */ ; ", "I Z(I)"},
		{"SELECT 1 AS a; SELECT x FROM nowhere; SELECT 2", `T(a:20) D(1) C(SELECT 1) E(ERROR 42601 SQL failed: sqlite3: SQL logic error: no such table: nowhere) Z(I)`},
		{"SELECT 'it''s', \"id\" FROM notes WHERE id = 1", "T('it''s':25,id:20) D(it's,1) C(SELECT 1) Z(I)"},
		{"SELECT $1", "E(ERROR 08P01 a simple query has no parameters; $1 has no value) Z(I)"},
		{"SELECT 'open", "E(ERROR 42601 a quote that opens with ' is not closed) Z(I)"},
		{"SELECT body FROM notes WHERE id = 99", "T(body:25) C(SELECT 0) Z(I)"},
		{"CREATE UNIQUE INDEX by_body ON notes (body)", "C(CREATE INDEX) Z(I)"},
		{"SET client_encoding = 'UTF8'", "C(SET) Z(I)"},
		{"SHOW transaction isolation level", "T(transaction isolation level:25) D(serializable) C(SHOW) Z(I)"},
		{"SHOW nothing_like_it", `E(ERROR 42704 serv has no setting "nothing_like_it") Z(I)`},
		{"SELECT random()", "E(ERROR 42601 SQL failed: sqlite3: SQL logic error: not authorized to use function: random) Z(I)"},
		{"COPY notes FROM STDIN", `E(ERROR 42601 SQL failed: sqlite3: SQL logic error: near "COPY": syntax error) Z(I)`},
	} {
		if got := p.query(c.sql); got != c.want {
			t.Errorf("%q:\n got %s\nwant %s", c.sql, got, c.want)
		}
	}
	// A statement that fails before it writes is not in the log; one that reads is not either.
	before := n.Status().Applied
	p.query("SELECT count(*) FROM notes")
	p.query("INSERT INTO nowhere VALUES (1)")
	if got := n.Status().Applied; got != before {
		t.Errorf("a read or a statement that cannot be prepared was written to the log: %d entries, then %d", before, got)
	}
	// A trigger holds statements of its own.
	trigger := "CREATE TRIGGER count_notes AFTER INSERT ON notes BEGIN UPDATE notes SET stars = 9 WHERE id = new.id; END; INSERT INTO notes (body) VALUES ('third'); SELECT stars FROM notes WHERE body = 'third'"
	if got, want := p.query(trigger), "C(CREATE TRIGGER) C(INSERT 0 1) T(stars:20) D(9) C(SELECT 1) Z(I)"; got != want {
		t.Errorf("a trigger:\n got %s\nwant %s", got, want)
	}
	p.send('X')
}

func TestPostgresExtendedProtocol(t *testing.T) {
	n, addr := pgServer(t)
	p := pgDial(t, addr)
	p.query("CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, n INTEGER)")

	// Parse, Bind, Describe, Execute, Sync: what a driver sends for one statement.
	p.send('P', z(""), z("INSERT INTO t (name, n) VALUES ($1, $2)"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(2), val("ana"), val("7"), u16(0))
	p.send('D', []byte{'P'}, z(""))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 2 n C(INSERT 0 1) Z(I)"; got != want {
		t.Errorf("an insert:\n got %s\nwant %s", got, want)
	}

	// A named statement, used twice; a parameter that is NULL; kinds the client names.
	p.send('P', z("ins"), z("INSERT INTO t (name, n) VALUES ($1, $2)"), u16(2), u32(oidText), u32(oidInt4))
	p.send('D', []byte{'S'}, z("ins"))
	p.send('B', z(""), z("ins"), u16(1), u16(0), u16(2), val("budi"), null(), u16(1), u16(0))
	p.send('E', z(""), u32(0))
	p.send('B', z(""), z("ins"), u16(0), u16(2), val("007"), val("12"), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 t(25,23) n 2 C(INSERT 0 1) 2 C(INSERT 0 1) Z(I)"; got != want {
		t.Errorf("a named statement:\n got %s\nwant %s", got, want)
	}

	// A query with parameters, also where SQL wants a number; rows in parts.
	p.send('P', z("sel"), z("SELECT name, n FROM t WHERE n >= $1 OR name = $2 ORDER BY id LIMIT $3"), u16(0))
	p.send('D', []byte{'S'}, z("sel"))
	p.send('B', z("rows"), z("sel"), u16(0), u16(3), val("7"), val("007"), val("10"), u16(0))
	p.send('D', []byte{'P'}, z("rows"))
	p.send('E', z("rows"), u32(2))
	p.send('E', z("rows"), u32(2))
	p.send('S')
	// Two rows match and two are asked for: all are sent, nothing waits.
	if got, want := p.until('Z'), "1 t(0,0,0) T(name:25,n:25) 2 T(name:25,n:20) D(ana,7) D(007,12) C(SELECT 2) C(SELECT 2) Z(I)"; got != want {
		t.Errorf("a query:\n got %s\nwant %s", got, want)
	}
	p.send('B', z("one"), z("sel"), u16(0), u16(3), val("0"), val(""), val("10"), u16(0))
	p.send('E', z("one"), u32(1))
	p.send('E', z("one"), u32(5))
	p.send('S')
	if got, want := p.until('Z'), "2 D(ana,7) s D(007,12) C(SELECT 2) Z(I)"; got != want {
		t.Errorf("rows in parts:\n got %s\nwant %s", got, want)
	}

	// After an error everything up to Sync is skipped; the connection goes on.
	p.send('P', z(""), z("SELECT 1; SELECT 2"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(0), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "E(ERROR 42601 a prepared statement is one statement) Z(I)"; got != want {
		t.Errorf("two statements:\n got %s\nwant %s", got, want)
	}
	for name, c := range map[string]struct {
		send func()
		want string
	}{
		"a statement that is not there": {func() { p.send('B', z(""), z("nope"), u16(0), u16(0), u16(0)) }, `E(ERROR 26000 prepared statement "nope" does not exist) Z(I)`},
		"a portal that is not there":    {func() { p.send('E', z("nope"), u32(0)) }, `E(ERROR 34000 portal "nope" does not exist) Z(I)`},
		"too few parameters":            {func() { p.send('B', z(""), z("ins"), u16(0), u16(1), val("x"), u16(0)) }, "E(ERROR 08P01 the statement has 2 parameters, 1 were bound) Z(I)"},
		"a parameter in binary":         {func() { p.send('B', z(""), z("ins"), u16(1), u16(1), u16(2), val("x"), val("y"), u16(0)) }, "E(ERROR 0A000 parameter $2 is in the binary form of kind 23, which serv does not read; send it as text) Z(I)"},
		"an unknown form":               {func() { p.send('B', z(""), z("ins"), u16(0), u16(2), val("x"), val("1"), u16(1), u16(2)) }, "E(ERROR 08P01 an answer was asked for in a form that is not known) Z(I)"},
		"not a number":                  {func() { p.send('B', z(""), z("ins"), u16(0), u16(2), val("x"), val("y"), u16(0)) }, "E(ERROR 22P02 parameter $2 is not a whole number) Z(I)"},
		"a name twice":                  {func() { p.send('P', z("ins"), z("SELECT 1"), u16(0)) }, `E(ERROR 42P05 prepared statement "ins" already exists) Z(I)`},
		"a message cut short":           {func() { p.send('B', z(""), z("ins"), u16(0), u16(2), u32(50), []byte("x")) }, "E(ERROR 08P01 a Bind message that is cut short) Z(I)"},
		"a parameter out of reach":      {func() { p.send('P', z(""), z("SELECT $1001"), u16(0)) }, "E(ERROR 42P02 a parameter is $1 to $1000) Z(I)"},
	} {
		c.send()
		p.send('S')
		if got := p.until('Z'); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", name, got, c.want)
		}
	}
	// Describing a statement runs nothing and writes nothing, also one that writes.
	before := n.Status().Applied
	p.send('P', z("w"), z("INSERT INTO t (name) VALUES ($1)"), u16(0))
	p.send('D', []byte{'S'}, z("w"))
	p.send('B', z("pw"), z("w"), u16(0), u16(1), val("never"), u16(0))
	p.send('D', []byte{'P'}, z("pw"))
	p.send('S')
	if got, want := p.until('Z'), "1 t(0) n 2 n Z(I)"; got != want || n.Status().Applied != before {
		t.Errorf("describing a write:\n got %s\nwant %s (entries %d, then %d)", got, want, before, n.Status().Applied)
	}
	// Text that looks like a number stays text where the client did not say otherwise.
	p.query("INSERT INTO t (name, n) VALUES ('42', 1)")
	p.send('P', z(""), z("SELECT count(*) AS c FROM t WHERE lower(name) = $1"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(1), val("42"), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 2 D(1) C(SELECT 1) Z(I)"; got != want {
		t.Errorf("text that looks like a number:\n got %s\nwant %s", got, want)
	}
	p.query("DELETE FROM t WHERE name = '42'")
	// A whole number the client names as one may be written as +7 or 007.
	p.send('P', z(""), z("SELECT $1 + 1 AS x"), u16(1), u32(oidInt8))
	p.send('B', z(""), z(""), u16(0), u16(1), val("+007"), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 2 D(8) C(SELECT 1) Z(I)"; got != want {
		t.Errorf("a number written +007:\n got %s\nwant %s", got, want)
	}
	// A statement that writes and has a parameter without a value is refused before it is sent.
	if got := p.query("INSERT INTO t (name) VALUES (?)"); !strings.Contains(got, "statement has 1 parameters, 0 arguments given") || n.Status().Applied != before+2 {
		t.Errorf("a write with a parameter left open: %s (entries %d)", got, n.Status().Applied-before)
	}
	// Few portals hold rows that were not fetched.
	p.query("BEGIN") // portals stay over Sync
	for i := range pgMaxHeld + 1 {
		p.send('B', z(fmt.Sprint("held", i)), z("sel"), u16(0), u16(3), val("0"), val(""), val("10"), u16(0))
		p.send('E', z(fmt.Sprint("held", i)), u32(1))
		p.send('S')
		got := p.until('Z')
		if want := "2 D(ana,7) s Z(T)"; i < pgMaxHeld && got != want {
			t.Fatalf("portal %d: %s", i, got)
		}
		if i == pgMaxHeld && !strings.Contains(got, "E(ERROR 53000 at most 8 portals") {
			t.Errorf("one portal too many: %s", got)
		}
	}
	p.query("ROLLBACK")
	// Close frees the name.
	p.send('C', []byte{'S'}, z("ins"))
	p.send('P', z("ins"), z("SELECT count(*) AS n FROM t"), u16(0))
	p.send('B', z(""), z("ins"), u16(0), u16(0), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "3 1 2 D(3) C(SELECT 1) Z(I)"; got != want {
		t.Errorf("after Close:\n got %s\nwant %s", got, want)
	}
	// The text 007 stayed text; the number 7 is a number.
	if got, want := p.query("SELECT name, typeof(name), n, typeof(n) FROM t ORDER BY id"), "D(ana,text,7,integer) D(budi,text,NULL,null) D(007,text,12,integer)"; !strings.Contains(got, want) {
		t.Errorf("what was stored: %s", got)
	}
}

func TestPostgresTransactionsAreTold(t *testing.T) {
	_, addr := pgServer(t)
	p := pgDial(t, addr)
	p.query("CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT NOT NULL)")
	const no = "serv has no transactions over more than one statement: every statement is committed as it runs"
	for _, c := range []struct{ sql, want string }{
		{"BEGIN", "N(WARNING 0A000 " + no + ") C(BEGIN) Z(T)"},
		{"INSERT INTO t (name) VALUES ('kept')", "C(INSERT 0 1) Z(T)"},
		{"ROLLBACK", "N(WARNING 0A000 1 statements since BEGIN wrote and stay written: " + no + ") C(ROLLBACK) Z(I)"},
		{"SELECT name FROM t", "T(name:25) D(kept) C(SELECT 1) Z(I)"},
		{"START TRANSACTION", "N(WARNING 0A000 " + no + ") C(BEGIN) Z(T)"},
		{"SELECT 1 AS a", "T(a:20) D(1) C(SELECT 1) Z(T)"},
		{"COMMIT", "C(COMMIT) Z(I)"},
		{"BEGIN", "N(WARNING 0A000 " + no + ") C(BEGIN) Z(T)"},
		{"INSERT INTO t (name) VALUES (NULL)", "E(ERROR 42601 SQL failed: sqlite3: constraint failed: NOT NULL constraint failed: t.name) Z(E)"},
		{"SELECT 1", "E(ERROR 25P02 a statement failed after BEGIN; send ROLLBACK first) Z(E)"},
		{"COMMIT", "C(ROLLBACK) Z(I)"},
		{"SAVEPOINT a", "E(ERROR 0A000 " + no + ") Z(I)"},
		{"BEGIN", "N(WARNING 0A000 " + no + ") C(BEGIN) Z(T)"},
		{"ROLLBACK TO SAVEPOINT a", "E(ERROR 0A000 " + no + ") Z(E)"},
		{"ROLLBACK", "C(ROLLBACK) Z(I)"},
		{"/* why */ SHOW server_version;", "T(server_version:25) D(17.0 (serv)) C(SHOW) Z(I)"},
		{"SELECT 12345678901234567000.0 AS big, 2 AS small", "T(big:701,small:20) D(12345678901234567000,2) C(SELECT 1) Z(I)"},
		{"ROLLBACK", "C(ROLLBACK) Z(I)"},
	} {
		if got := p.query(c.sql); got != c.want {
			t.Errorf("%q:\n got %s\nwant %s", c.sql, got, c.want)
		}
	}
}

func TestPostgresStartAndLimits(t *testing.T) {
	n, addr := pgServer(t)

	// A client that asks for TLS is told no, and goes on in the clear.
	c, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close() //nolint:errcheck // a test
	_ = c.SetDeadline(time.Now().Add(10 * time.Second))
	if _, err := c.Write(append(u32(8), u32(pgSSLRequest)...)); err != nil {
		t.Fatal(err)
	}
	var answer [1]byte
	if _, err := io.ReadFull(c, answer[:]); err != nil || answer[0] != 'N' {
		t.Fatalf("the answer to a request for TLS: %q, %v", answer, err)
	}

	// A newer 3.x is told that 3.0 is spoken, and greeted.
	newer, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer newer.Close() //nolint:errcheck // a test
	_ = newer.SetDeadline(time.Now().Add(10 * time.Second))
	_, _ = newer.Write(append(u32(9), append(u32(pgProtocol3+2), 0)...))
	if got := (&pgClient{t, newer, bufio.NewReader(newer)}).until('Z'); !strings.HasPrefix(got, "v R S(server_version") {
		t.Errorf("a client of protocol 3.2: %s", got)
	}

	// Another version of the protocol, a message that is too large, a kind that is not known: the connection ends.
	for name, first := range map[string][]byte{
		"version 2":            append(u32(8), u32(2<<16)...),
		"a huge first message": append(u32(1<<30), u32(pgProtocol3)...),
		"not Postgres":         []byte("GET / HTTP/1.1\r\nHost: x\r\n\r\n"),
	} {
		c, err := net.Dial("tcp", addr)
		if err != nil {
			t.Fatal(err)
		}
		_ = c.SetDeadline(time.Now().Add(10 * time.Second))
		_, _ = c.Write(first)
		rest, _ := io.ReadAll(c)
		_ = c.Close()
		if bytes.Contains(rest, []byte("\x00\x00\x00\x05I")) {
			t.Errorf("%s was greeted: %q", name, rest)
		}
	}
	p := pgDial(t, addr)
	p.raw(append([]byte{'Q'}, u32(pgMaxMessage+5)...))
	if got := p.until('E'); !strings.Contains(got, "E(FATAL 08P01 not the Postgres protocol: a message of") {
		t.Errorf("a message that is too large: %s", got)
	}
	p = pgDial(t, addr)
	p.send('?')
	if got := p.until('E'); !strings.Contains(got, "not the Postgres protocol") {
		t.Errorf("a kind that is not known: %s", got)
	}

	// A statement that writes and is too large for one entry is refused before it is sent.
	p = pgDial(t, addr)
	p.query("CREATE TABLE big (v TEXT)")
	before := n.Status().Applied
	p.send('P', z(""), z("INSERT INTO big VALUES ($1)"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(1), val(strings.Repeat("x", pgMaxMessage-80)), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got := p.until('Z'); !strings.Contains(got, "E(ERROR 54000 a statement that writes") || n.Status().Applied != before {
		t.Errorf("a write that is too large: %s", got)
	}

	// An app whose rent ran out is not served; settings still answer.
	if err := n.SetRent(context.Background(), func(context.Context) (uint64, error) { return 1, nil }); err != nil {
		t.Fatal(err)
	}
	if got := p.query("SELECT 1"); !strings.Contains(got, "E(ERROR 53400 the rent of this app ran out at 1970-01-01T00:00:01Z") {
		t.Errorf("unpaid: %s", got)
	}
	if got := p.query("INSERT INTO big VALUES ('x')"); !strings.Contains(got, "E(ERROR 53400") || n.Status().Applied != before {
		t.Errorf("a write unpaid: %s", got)
	}
	if got := p.query("SHOW server_version"); !strings.Contains(got, "D(17.0 (serv))") {
		t.Errorf("a setting unpaid: %s", got)
	}
}

func TestSplitSQL(t *testing.T) {
	for _, c := range []struct {
		in     string
		want   []string
		params int
	}{
		{"SELECT 1", []string{"SELECT 1"}, 0},
		{"a;b ; c;", []string{"a", "b", "c"}, 0},
		{"SELECT ';' , \";\" , `;` , [;] ; x", []string{"SELECT ';' , \";\" , `;` , [;]", "x"}, 0},
		{"SELECT 'a''b;' ; x", []string{"SELECT 'a''b;'", "x"}, 0},
		{"-- only a comment;\n/* and; another */", nil, 0},
		{"x -- tail; \n ; y /* ; */ z", []string{"x -- tail;", "y /* ; */ z"}, 0},
		{"SELECT $1, $12, '$3', \"$4\", a$5, $2", []string{"SELECT ?1, ?12, '$3', \"$4\", a$5, ?2"}, 12},
		{"SELECT $1::text", []string{"SELECT ?1::text"}, 1},
		{"SELECT 'é', $1", []string{"SELECT 'é', ?1"}, 1},
		// A trigger ends at "; END ;" as SQLite reads it, whatever else ends in "end".
		{"/* c */ CREATE /* c */ TRIGGER t AFTER INSERT ON x BEGIN SELECT a FROM legend; SELECT CASE WHEN 1 THEN 2 ELSE 3 END; SELECT 'END;'; end ; y",
			[]string{"/* c */ CREATE /* c */ TRIGGER t AFTER INSERT ON x BEGIN SELECT a FROM legend; SELECT CASE WHEN 1 THEN 2 ELSE 3 END; SELECT 'END;'; end", "y"}, 0},
		{"create temp trigger t after insert on x begin select 1; END -- c\n; y", []string{"create temp trigger t after insert on x begin select 1; END -- c", "y"}, 0},
		{"CREATE TABLE trigger_log (a); y", []string{"CREATE TABLE trigger_log (a)", "y"}, 0},
	} {
		got, err := splitSQL(c.in)
		if err != nil {
			t.Errorf("%q: %v", c.in, err)
			continue
		}
		var texts []string
		params := 0
		for _, s := range got {
			texts = append(texts, s.sql)
			params = max(params, s.params)
		}
		if strings.Join(texts, "|") != strings.Join(c.want, "|") || params != c.params {
			t.Errorf("%q: %q with %d parameters; want %q with %d", c.in, texts, params, c.want, c.params)
		}
	}
	// A long text of nothing but ";" is read once, not once for every ";".
	start := time.Now()
	if got, err := splitSQL("CREATE TRIGGER t AFTER INSERT ON x BEGIN " + strings.Repeat("SELECT 1;", 40_000)); err != nil || len(got) != 1 || time.Since(start) > 5*time.Second {
		t.Errorf("a long trigger: %d statements, %v, in %v", len(got), err, time.Since(start))
	}
	if got, _ := splitSQL("\v ; \u00a0 ;"); len(got) != 0 {
		t.Errorf("space of several kinds gave statements: %v", got)
	}
	for _, bad := range []string{"SELECT 'open", "x /* open", "SELECT \"open", "SELECT $0", "SELECT $99999999999999999999", "x\x00y", "\xff"} {
		if got, err := splitSQL(bad); err == nil {
			t.Errorf("%q was accepted: %v", bad, got)
		}
	}
	for in, want := range map[string]string{
		"select 1": "SELECT ", " /* c */ -- d\n insert into t": "INSERT INTO", "CREATE UNIQUE INDEX i": "CREATE INDEX",
		"create temp table x": "CREATE TABLE", "": " ", "-- only": " ", "(select 1)": "SELECT ",
	} {
		if first, second := firstWords(in); first+" "+second != want {
			t.Errorf("firstWords(%q) = %q %q, want %q", in, first, second, want)
		}
	}
}

// FuzzSplitSQL: whatever the text, no crash, and no statement is empty or
// has more parameters than the limit.
func FuzzSplitSQL(f *testing.F) {
	for _, s := range []string{"SELECT 1; SELECT $1", "a 'b;' \"c\" -- d\n /* e */ [f] `g`", "CREATE TRIGGER t AFTER INSERT ON x BEGIN SELECT 1; END; y", "$", "$1$2", "'"} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, text string) {
		statements, err := splitSQL(text)
		if err != nil {
			return
		}
		for _, s := range statements {
			if strings.TrimSpace(s.sql) == "" || s.params < 0 || s.params > pgMaxParams {
				t.Fatalf("statement %q with %d parameters from %q", s.sql, s.params, text)
			}
			firstWords(s.sql)
		}
	})
}

// FuzzPostgresMessages: whatever a client sends after the greeting, the
// node does not crash and does not hang.
func FuzzPostgresMessages(f *testing.F) {
	msg := func(kind byte, body ...[]byte) []byte {
		all := bytes.Join(body, nil)
		return append(append([]byte{kind}, u32(uint32(len(all)+4))...), all...)
	}
	f.Add(msg('Q', z("SELECT 1; CREATE TABLE t (a); INSERT INTO t VALUES (1)")))
	f.Add(bytes.Join([][]byte{msg('P', z("s"), z("SELECT $1"), u16(1), u32(oidInt4)), msg('B', z("p"), z("s"), u16(0), u16(1), val("5"), u16(0)), msg('D', []byte{'P'}, z("p")), msg('E', z("p"), u32(1)), msg('S')}, nil))
	f.Add(bytes.Join([][]byte{msg('D', []byte{'S'}, z("")), msg('C', []byte{'P'}, z("")), msg('H'), msg('S'), msg('X')}, nil))
	f.Fuzz(func(t *testing.T, data []byte) {
		n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
		client, server := net.Pipe()
		done := make(chan struct{})
		go func() {
			defer close(done)
			n.postgres(context.Background(), server)
			_ = server.Close()
		}()
		go func() { _, _ = io.Copy(io.Discard, client) }()
		_ = client.SetWriteDeadline(time.Now().Add(5 * time.Second))
		start := append(u32(8), u32(pgProtocol3)...)
		_, _ = client.Write(append(start, data...))
		_ = client.Close()
		select {
		case <-done:
		case <-time.After(20 * time.Second):
			t.Fatal("the connection did not end")
		}
	})
}

// What an ORM does to learn the number of a new row: RETURNING, described
// and executed in one go, in text and in binary.
func TestPostgresReturningAndBinary(t *testing.T) {
	n, addr := pgServer(t)
	p := pgDial(t, addr)
	p.query("CREATE TABLE t (id INTEGER PRIMARY KEY, name TEXT, f REAL)")
	if got, want := p.query("INSERT INTO t (name) VALUES ('a'), ('b') RETURNING id, name"), "T(id:20,name:25) D(1,a) D(2,b) C(INSERT 0 2) Z(I)"; got != want {
		t.Errorf("a simple query:\n got %s\nwant %s", got, want)
	}
	bind := func(form int) {
		p.send('P', z(""), z("INSERT INTO t (name, f) VALUES ($1, $2) RETURNING id, f, name"), u16(2), u32(oidText), u32(oidFloat8))
		p.send('B', z(""), z(""), u16(1), u16(1), u16(2), val("c"), val("\x3f\xf8\x00\x00\x00\x00\x00\x00"), u16(1), u16(form))
		p.send('D', []byte{'P'}, z(""))
	}
	before := n.Status().Applied
	bind(0)
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 2 T(id:20,f:701,name:25) D(3,1.5,c) C(INSERT 0 1) Z(I)"; got != want {
		t.Errorf("in text:\n got %s\nwant %s", got, want)
	}
	bind(1)
	p.send('E', z(""), u32(0))
	p.send('S')
	if got, want := p.until('Z'), "1 2 T(id:20,f:701,name:25) D(\x00\x00\x00\x00\x00\x00\x00\x04,\x3f\xf8\x00\x00\x00\x00\x00\x00,c) C(INSERT 0 1) Z(I)"; got != want {
		t.Errorf("in binary:\n got %q\nwant %q", got, want)
	}
	if got := n.Status().Applied - before; got != 2 {
		t.Errorf("%d entries for two writes", got)
	}
	// Described and not executed: the columns are told, nothing is written.
	bind(1)
	p.send('S')
	if got, want := p.until('Z'), "1 2 T(id:25,f:25,name:25) Z(I)"; got != want || n.Status().Applied-before != 2 {
		t.Errorf("only described:\n got %s\nwant %s", got, want)
	}
	// A write that fails is one error, and no columns before it.
	p.send('P', z(""), z("INSERT INTO t (id) VALUES (1) RETURNING id"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(0), u16(0))
	p.send('D', []byte{'P'}, z(""))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got := p.until('Z'); !strings.HasPrefix(got, "1 2 E(ERROR ") || strings.Count(got, "E(") != 1 {
		t.Errorf("a write that fails: %s", got)
	}
}

func TestPgBinary(t *testing.T) {
	for _, c := range []struct {
		kind        uint32
		value, want string
	}{
		{oidInt2, "\xff\xfe", "-2"},
		{oidInt4, "\xff\xff\xff\xfe", "-2"},
		{oidInt8, "\xff\xff\xff\xff\xff\xff\xff\xfe", "-2"},
		{oidBool, "\x01", "true"},
		{oidText, "it's", "it's"},
		{oidDate, "\x00\x00\x00\x00", "2000-01-01"},
		{oidFloat8, "\x40\x14\x00\x00\x00\x00\x00\x00", "5"},
		{oidDate, "\xff\xff\xff\xff", "1999-12-31"},
		{oidTimestamp, "\xff\xff\xff\xff\xff\xff\xff\xff", "1999-12-31 23:59:59.999999"},
		{oidTimestamptz, "\x00\x00\x00\x00\x00\x0f\x42\x40", "2000-01-01 00:00:01+00"},
	} {
		if got, err := pgBinary([]byte(c.value), c.kind, 1); err != nil || got != c.want {
			t.Errorf("kind %d, %q: %q, %v; want %q", c.kind, c.value, got, err, c.want)
		}
	}
	for _, kind := range []uint32{oidInt4, oidBool, oidTimestamp, 17} {
		if got, err := pgBinary([]byte("abc"), kind, 1); err == nil {
			t.Errorf("kind %d of three bytes was read as %q", kind, got)
		}
	}
	for _, c := range []struct {
		kind  uint32
		value string
	}{{oidDate, "\x7f\xff\xff\xff"}, {oidDate, "\x80\x00\x00\x00"}, {0, "ABCD"}} { // infinity, -infinity, and no kind
		if got, err := pgBinary([]byte(c.value), c.kind, 1); err == nil {
			t.Errorf("kind %d, %q was read as %q", c.kind, c.value, got)
		}
	}
}

// A prepared statement that is given back makes room for another of its
// name; a number with a point stays one.
func TestPostgresDeallocateAndFloats(t *testing.T) {
	_, addr := pgServer(t)
	p := pgDial(t, addr)
	prepare := func(name, sql string) string {
		p.send('P', z(name), z(sql), u16(1), u32(oidFloat8))
		p.send('S')
		return p.until('Z')
	}
	if got := prepare("s1", "SELECT $1/2"); got != "1 Z(I)" {
		t.Fatal(got)
	}
	p.send('B', z(""), z("s1"), u16(0), u16(1), val("5.0"), u16(0))
	p.send('E', z(""), u32(0))
	p.send('S')
	if got := p.until('Z'); got != "2 D(2.5) C(SELECT 1) Z(I)" {
		t.Errorf("5.0/2: %s", got)
	}
	for sql, want := range map[string]string{
		"DEALLOCATE none":       `E(ERROR 26000 prepared statement "none" does not exist) Z(I)`,
		"DEALLOCATE PREPARE S1": "C(DEALLOCATE) Z(I)",
	} {
		if got := p.query(sql); got != want {
			t.Errorf("%s: %s", sql, got)
		}
	}
	if got := prepare("s1", "SELECT $1"); got != "1 Z(I)" {
		t.Errorf("the name again: %s", got)
	}
	if got := p.query("DISCARD ALL"); got != "C(DISCARD ALL) Z(I)" || prepare("s1", "SELECT $1") != "1 Z(I)" {
		t.Errorf("DISCARD ALL: %s", got)
	}
	// A portal that is not there: what was described comes before the error.
	p.query("CREATE TABLE t (id INTEGER PRIMARY KEY)")
	p.send('P', z(""), z("INSERT INTO t DEFAULT VALUES RETURNING id"), u16(0))
	p.send('B', z(""), z(""), u16(0), u16(0), u16(0))
	p.send('D', []byte{'P'}, z(""))
	p.send('E', z("nope"), u32(0))
	p.send('S')
	if got, want := p.until('Z'), `1 2 T(id:25) E(ERROR 34000 portal "nope" does not exist) Z(I)`; got != want {
		t.Errorf("got %s\nwant %s", got, want)
	}
}
