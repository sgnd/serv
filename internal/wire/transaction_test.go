package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"math/rand"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

func message(kind byte, body string) []byte {
	return append(binary.BigEndian.AppendUint32([]byte{kind}, uint32(len(body)+4)), body...)
}

func greeted(t testing.TB, db Store) *Postgres {
	t.Helper()
	p := NewPostgres()
	hello := append(binary.BigEndian.AppendUint32(binary.BigEndian.AppendUint32(nil, 9), pgProtocol3), 0)
	if used, _, last := p.Answer(context.Background(), db, &bytes.Buffer{}, hello); used != 9 || last {
		t.Fatal("not greeted")
	}
	return p
}

// tell sends a simple query and tells tags, rows and codes of errors.
func tell(p *Postgres, db Store, sql string) string {
	var answer bytes.Buffer
	p.Answer(context.Background(), db, &answer, message('Q', sql+"\x00"))
	out := answer.Bytes()
	var told []string
	for len(out) >= 5 {
		size := binary.BigEndian.Uint32(out[1:])
		body := out[5 : size+1]
		switch out[0] {
		case 'C':
			told = append(told, strings.TrimSuffix(string(body), "\x00"))
		case 'D':
			told = append(told, string(body[6:]))
		case 'E':
			for f := range strings.SplitSeq(string(body), "\x00") {
				if strings.HasPrefix(f, "C") {
					told = append(told, "error "+f[1:])
				}
			}
		case 'N':
			told = append(told, "notice")
		}
		out = out[size+1:]
	}
	return strings.Join(told, ", ")
}

func TestTransactions(t *testing.T) {
	db := state.Scratch(sqldb.Engine{}, 1).(Database)
	a, b := greeted(t, db), greeted(t, db)
	for i, c := range []struct {
		p         *Postgres
		sql, want string
	}{
		{a, "CREATE TABLE t (n INTEGER)", "CREATE TABLE"},
		{a, "BEGIN", "BEGIN"},
		{a, "INSERT INTO t VALUES (1)", "INSERT 0 1"},
		{a, "SELECT count(*) FROM t", "1, SELECT 1"},
		{b, "SELECT count(*) FROM t", "0, SELECT 1"}, // not told to others
		{a, "ROLLBACK", "ROLLBACK"},
		{a, "SELECT count(*) FROM t", "0, SELECT 1"},

		{a, "BEGIN; INSERT INTO t VALUES (1); COMMIT", "BEGIN, INSERT 0 1, COMMIT"},
		{b, "SELECT count(*) FROM t", "1, SELECT 1"},

		// An error ends what can be done but ROLLBACK, and COMMIT is one then.
		{a, "BEGIN; INSERT INTO t VALUES (2)", "BEGIN, INSERT 0 1"},
		{a, "INSERT INTO none VALUES (2)", "error 42P01"},
		{a, "SELECT 1", "error 25P02"},
		{a, "COMMIT", "ROLLBACK"},
		{a, "SELECT count(*) FROM t", "1, SELECT 1"},

		// Points to go back to.
		{a, "SAVEPOINT s", "error 25P01"},
		{a, "BEGIN; SAVEPOINT s; INSERT INTO t VALUES (2); SAVEPOINT \"S 2\"", "BEGIN, SAVEPOINT, INSERT 0 1, SAVEPOINT"},
		{a, "ROLLBACK TO SAVEPOINT S", "ROLLBACK"},
		{a, "SELECT count(*) FROM t", "1, SELECT 1"},
		{a, "INSERT INTO t VALUES (3); SAVEPOINT deep; INSERT INTO t VALUES (4); ROLLBACK WORK TO deep; RELEASE s", "INSERT 0 1, SAVEPOINT, INSERT 0 1, ROLLBACK, RELEASE"},
		{a, "ROLLBACK TO deep", "error 3B001"}, // gone with the one before it
		{a, "ROLLBACK", "ROLLBACK"},

		// Two that wrote: the second to commit has to try again.
		{a, "BEGIN; INSERT INTO t VALUES (5)", "BEGIN, INSERT 0 1"},
		{b, "INSERT INTO t VALUES (6)", "INSERT 0 1"},
		{a, "COMMIT", "error 40001"},
		{a, "SELECT n FROM t WHERE n > 1", "6, SELECT 1"},
		// One that only read does not.
		{a, "BEGIN; SELECT count(*) FROM t", "BEGIN, 2, SELECT 1"},
		{b, "INSERT INTO t VALUES (7)", "INSERT 0 1"},
		{a, "SELECT count(*) FROM t; COMMIT", "2, SELECT 1, COMMIT"},
		{a, "SELECT count(*) FROM t", "3, SELECT 1"},

		// The statements of one message are kept together, or not at all.
		{a, "INSERT INTO t VALUES (8); INSERT INTO none VALUES (8)", "INSERT 0 1, error 42P01"},
		{a, "SELECT count(*) FROM t", "3, SELECT 1"},
		{a, "INSERT INTO t VALUES (8); COMMIT; INSERT INTO none VALUES (8)", "INSERT 0 1, COMMIT, error 42P01"},
		{a, "SELECT count(*) FROM t", "4, SELECT 1"},
		{a, "INSERT INTO t VALUES (9); BEGIN; INSERT INTO t VALUES (9)", "INSERT 0 1, BEGIN, INSERT 0 1"},
		{b, "SELECT count(*) FROM t", "4, SELECT 1"},
		{a, "ROLLBACK AND NO CHAIN; SELECT count(*) FROM t", "ROLLBACK, 4, SELECT 1"},

		// Only what means here what it means in Postgres is taken.
		{a, "BEGIN ISOLATION LEVEL READ COMMITTED, READ ONLY; COMMIT AND CHAIN", "BEGIN, error 0A000"},
		{a, "ROLLBACK /* TO the start */ WORK", "ROLLBACK"},
		{a, "COMMIT PREPARED 'x'", "error 42601"},
		{a, "1 COMMIT", "error 42601"},
		{a, "BEGIN; SAVEPOINT a/**/; ROLLBACK TO a; COMMIT now", "BEGIN, SAVEPOINT, ROLLBACK, error 42601"},
		{a, "END", "ROLLBACK"},
	} {
		if got := tell(c.p, db, c.sql); got != c.want {
			t.Errorf("%d: %s: %q, want %q", i, c.sql, got, c.want)
		}
	}
}

// A copy of a connection is the same connection, whatever was said, and
// what is said to one is not known to the other.
func TestACopyOfAConnection(t *testing.T) {
	db := state.Scratch(sqldb.Engine{}, 1).(Database)
	setup := greeted(t, db)
	tell(setup, db, "CREATE TABLE t (n INTEGER); INSERT INTO t VALUES (1), (2), (3)")
	u16 := func(n int) string { return string(binary.BigEndian.AppendUint16(nil, uint16(n))) }
	u32 := func(n int) string { return string(binary.BigEndian.AppendUint32(nil, uint32(n))) }
	said := [][]byte{
		message('P', "a\x00SELECT n FROM t WHERE n >= $1\x00"+u16(1)+u32(oidInt8)),
		message('P', "\x00INSERT INTO t VALUES ($1) RETURNING n\x00"+u16(0)),
		message('P', "bad\x00SELECT (\x00"+u16(0)),
		message('B', "p\x00a\x00"+u16(0)+u16(1)+u32(1)+"1"+u16(1)+u16(1)),
		message('B', "\x00\x00"+u16(0)+u16(1)+u32(1)+"9"+u16(0)),
		message('D', "Pp\x00"), message('D', "P\x00"), message('D', "Sa\x00"),
		message('E', "p\x00"+u32(1)), message('E', "\x00"+u32(0)),
		message('C', "Sa\x00"), message('C', "Pp\x00"),
		message('S', ""), message('S', ""), message('S', ""),
		message('Q', "BEGIN\x00"), message('Q', "SAVEPOINT x\x00"), message('Q', "INSERT INTO t VALUES (4)\x00"),
		message('Q', "ROLLBACK TO x\x00"), message('Q', "COMMIT\x00"), message('Q', "nonsense\x00"),
	}
	ctx := context.Background()
	changed := 0
	for seed := range int64(300) {
		r := rand.New(rand.NewSource(seed))
		one, two := setup.Clone(), setup.Clone()
		dbs := [2]Database{state.Scratch(sqldb.Engine{}, 1).(Database), state.Scratch(sqldb.Engine{}, 1).(Database)}
		for _, d := range dbs {
			d.SetSQLImage(db.SQLImage())
		}
		for i := range 30 {
			msg := said[r.Intn(len(said))]
			before := two.Hash()
			var a, b bytes.Buffer
			usedA, workA, lastA := one.Answer(ctx, dbs[0], &a, msg)
			if two.Hash() != before {
				t.Fatalf("seed %d, %d: what was said to one is known to its copy", seed, i)
			}
			usedB, workB, lastB := two.Answer(ctx, dbs[1], &b, msg)
			if a.String() != b.String() || workA != workB || usedA != usedB || lastA != lastB || one.Hash() != two.Hash() || one.Size() != two.Size() {
				t.Fatalf("seed %d, %d: %q answered %q, its copy %q", seed, i, msg, a.String(), b.String())
			}
			if two.Hash() != before {
				changed++
			}
			if r.Intn(3) == 0 {
				two = one.Clone()
			}
		}
	}
	if changed < 1000 {
		t.Errorf("only %d messages changed the hash", changed)
	}
	if fmt.Sprint(setup.Size()) == "0" {
		t.Error("a connection has no size")
	}
}

// What came before a simple query without a Sync is kept first. When that
// fails, the query does not run.
func TestAQueryAfterAFailedCommit(t *testing.T) {
	db := state.Scratch(sqldb.Engine{}, 1).(Database)
	a, b := greeted(t, db), greeted(t, db)
	tell(a, db, "CREATE TABLE t (n INTEGER)")
	for _, m := range [][]byte{message('P', "\x00INSERT INTO t VALUES (5)\x00\x00\x00"), message('B', strings.Repeat("\x00", 8)), message('E', "\x00\x00\x00\x00\x00")} {
		a.Answer(context.Background(), db, &bytes.Buffer{}, m)
	}
	if got := tell(b, db, "INSERT INTO t VALUES (7)"); got != "INSERT 0 1" {
		t.Fatal(got)
	}
	if got := tell(a, db, "INSERT INTO t VALUES (6)"); got != "error 40001" {
		t.Errorf("after a failed commit: %s", got)
	}
	if got := tell(b, db, "SELECT group_concat(n) FROM t"); got != "7, SELECT 1" {
		t.Errorf("there is %s", got)
	}
}
