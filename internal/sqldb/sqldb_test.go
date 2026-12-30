package sqldb

import (
	"bytes"
	"errors"
	"runtime"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
)

func exec(t *testing.T, image []byte, now uint64, sql, args string) ([]byte, string) {
	t.Helper()
	out, answer, _, err := Engine{}.Exec(image, now, sql, []byte(args))
	if err != nil {
		t.Fatalf("Exec %q: %v", sql, err)
	}
	return out, string(answer)
}

func script(t *testing.T) []byte {
	t.Helper()
	img, _ := exec(t, nil, 100, `CREATE TABLE notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, at INTEGER); CREATE INDEX notes_at ON notes(at);`, "")
	for i, body := range []string{"one", "two", "three"} {
		var answer string
		img, answer = exec(t, img, uint64(200+i), `INSERT INTO notes (body, at) VALUES (?, now())`, `["`+body+`"]`)
		if !strings.Contains(answer, `"changes":1`) {
			t.Fatalf("insert answered %s", answer)
		}
	}
	img, _ = exec(t, img, 300, `UPDATE notes SET body = upper(body) WHERE id = ?; `, `[2]`)
	img, _ = exec(t, img, 301, `DELETE FROM notes WHERE id = 1`, "")
	return img
}

// The same writes must give the same file, byte for byte: nodes compare
// state roots, and the file is part of the state.
func TestSameWritesGiveTheSameFile(t *testing.T) {
	a, b := script(t), script(t)
	if !bytes.Equal(a, b) {
		t.Fatalf("two runs of the same writes gave different files (%d and %d bytes)", len(a), len(b))
	}
	got, _, err := Engine{}.Query(a, 999, `SELECT id, body, at FROM notes ORDER BY id`, nil)
	want := `{"columns":["id","body","at"],"rows":[[2,"TWO",201],[3,"three",202]]}`
	if err != nil || string(got) != want {
		t.Fatalf("Query = %s, %v\nwant %s", got, err, want)
	}
}

func TestWhatDiffersBetweenNodesIsRefused(t *testing.T) {
	img, _ := exec(t, nil, 1, `CREATE TABLE t (x)`, "")
	for _, sql := range []string{
		`INSERT INTO t VALUES (random())`,
		`INSERT INTO t VALUES (randomblob(4))`,
		`INSERT INTO t VALUES (datetime('now'))`,
		`INSERT INTO t VALUES (CURRENT_TIMESTAMP)`,
		`INSERT INTO t VALUES (unixepoch())`,
		`PRAGMA journal_mode = WAL`,
		`ATTACH DATABASE 'other.db' AS other`,
		`BEGIN`,
		`COMMIT; INSERT INTO t VALUES (1)`,
		`SAVEPOINT s`,
	} {
		if _, _, _, err := (Engine{}).Exec(img, 1, sql, nil); err == nil {
			t.Errorf("%s was accepted", sql)
		}
	}
}

// The table functions of PRAGMA are PRAGMA too: SQLite prepares the PRAGMA
// that one stands for when it is read, and the rules refuse it there. So an app
// reads none of them, in a question, a write or a view.
func TestThePragmaTablesAreRefused(t *testing.T) {
	img, _ := exec(t, nil, 1, `CREATE TABLE t (x)`, "")
	for _, table := range []string{"pragma_table_info('t')", "pragma_table_xinfo('t')", "pragma_index_list('t')",
		"pragma_function_list", "pragma_compile_options", "pragma_database_list", "pragma_page_count", "pragma_data_version"} {
		read := "SELECT * FROM " + table
		if out, _, err := (Engine{}).Query(img, 1, read, nil); err == nil {
			t.Errorf("%s: %s", read, out)
		}
		if _, out, _, err := (Engine{}).Exec(img, 1, "CREATE TABLE c AS "+read, nil); err == nil {
			t.Errorf("a write that reads %s: %s", table, out)
		}
		if _, out, _, err := (Engine{}).Exec(img, 1, "INSERT INTO t SELECT 1 FROM "+table+" RETURNING *", nil); err == nil {
			t.Errorf("a write that returns from %s: %s", table, out)
		}
		if view, _, _, err := (Engine{}).Exec(img, 1, "CREATE VIEW v AS "+read, nil); err == nil {
			if out, _, err := (Engine{}).Query(view, 1, "SELECT * FROM v", nil); err == nil {
				t.Errorf("a view of %s: %s", table, out)
			}
		}
	}
}

// A panic that is not SQLite's own, from inside a statement, goes on to the
// caller, and the database does not keep its memory: its module is gone.
func TestAPanicOfNoKnownKindClosesTheDatabase(t *testing.T) {
	db, _, err := open(nil, 1)
	if err != nil {
		t.Fatal(err)
	}
	const mistake = "a mistake of no known kind"
	err = db.CreateFunction("mistake", 0, 0, func(sqlite3.Context, ...sqlite3.Value) { panic(mistake) })
	if err != nil {
		t.Fatal(err)
	}
	got := func() (p any) {
		defer func() { p = recover() }()
		defer func() { _, _ = done(db, recover(), 0, nil) }() // as the engine does
		_ = db.Exec("SELECT mistake()")
		return nil
	}()
	if got != mistake {
		t.Fatalf("the statement panicked with %v, not with the mistake", got)
	}
	// A closed connection has no module left: a call into it fails on that,
	// where one that was left open, even in the middle of a statement, answers.
	asked := func() (p any) {
		defer func() { p = recover() }()
		db.GetAutocommit()
		return nil
	}()
	if _, gone := asked.(runtime.Error); !gone {
		t.Errorf("the connection is open still, with its memory: a call into it ended with %v", asked)
	}
}

func TestAFailedWriteChangesNothing(t *testing.T) {
	img, _ := exec(t, nil, 1, `CREATE TABLE t (x INTEGER NOT NULL)`, "")
	if _, _, _, err := (Engine{}).Exec(img, 1, `INSERT INTO t VALUES (1); INSERT INTO t VALUES (NULL)`, nil); err == nil {
		t.Fatal("a statement that breaks NOT NULL was accepted")
	}
	got, _, err := Engine{}.Query(img, 1, `SELECT count(*) FROM t`, nil)
	if err != nil || string(got) != `{"columns":["count(*)"],"rows":[[0]]}` {
		t.Fatalf("count after the failed write = %s, %v", got, err)
	}
}

func TestQueryRules(t *testing.T) {
	img, _ := exec(t, nil, 1, `CREATE TABLE t (x); INSERT INTO t VALUES (1)`, "")
	cases := map[string]struct{ sql, args string }{
		"a write":           {`DELETE FROM t`, ""},
		"two statements":    {`SELECT 1; SELECT 2`, ""},
		"nothing":           {`  `, ""},
		"missing argument":  {`SELECT ?`, ""},
		"argument not JSON": {`SELECT ?`, `oops`},
		"argument a list":   {`SELECT ?`, `[[1]]`},
	}
	for name, c := range cases {
		if _, _, err := (Engine{}).Query(img, 1, c.sql, []byte(c.args)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	got, _, err := Engine{}.Query(img, 7, `SELECT ?, ?, ?, ?, now()`, []byte(`["a", 9007199254740993, 1.5, null]`))
	if err != nil || !strings.Contains(string(got), `"rows":[["a",9007199254740993,1.5,null,7]]`) {
		t.Fatalf("Query = %s, %v", got, err)
	}
}

// A statement that would run for ever fails after the same amount of work
// on every node, as a read and as a write, and changes nothing.
func TestAStatementHasALimitOfWork(t *testing.T) {
	const endless = "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT count(*) FROM c"
	if _, _, err := (Engine{}).Query(nil, 0, endless, nil); !errors.Is(err, ErrWork) {
		t.Errorf("a query without an end: %v", err)
	}
	image, _, _, err := (Engine{}).Exec(nil, 0, "CREATE TABLE t (x)", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := (Engine{}).Exec(image, 0, "INSERT INTO t "+strings.TrimSuffix(endless, " SELECT count(*) FROM c")+" SELECT x FROM c", nil); !errors.Is(err, ErrWork) {
		t.Errorf("a write without an end: %v", err)
	}
	// Rows of an answer and statements of a script are not work by themselves.
	if out, _, err := (Engine{}).Query(image, 0, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 20000) SELECT x FROM c", nil); err != nil || !strings.HasSuffix(string(out), "[20000]]}") {
		t.Errorf("an answer of 20,000 rows: %.40s, %v", out, err)
	}
	if _, _, _, err := (Engine{}).Exec(image, 0, strings.Repeat("SELECT 1;", 4000), nil); err != nil {
		t.Errorf("a script of 4,000 statements: %v", err)
	}
	if _, _, err := (Engine{}).Query(nil, 0, "SELECT 1e999", nil); err == nil || strings.Contains(err.Error(), "json:") {
		t.Errorf("a number that is not finite: %v", err)
	}
	if _, _, err := (Engine{}).Query(nil, 0, "SELECT ?", []byte("[1] junk")); err == nil {
		t.Error("arguments with something after them were taken")
	}
	// Work below the limit is done.
	if out, _, err := (Engine{}).Query(image, 0, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x < 100000) SELECT count(*) FROM c", nil); err != nil || !strings.Contains(string(out), "[[100000]]") {
		t.Errorf("a query with an end: %s, %v", out, err)
	}
}

// RETURNING answers with rows from a write; a statement that only reads in
// a script does not.
func TestReturningAnswersWithRows(t *testing.T) {
	image, _, _, err := (Engine{}).Exec(nil, 0, "CREATE TABLE t (id INTEGER PRIMARY KEY, x)", nil)
	if err != nil {
		t.Fatal(err)
	}
	for sql, want := range map[string]string{
		"INSERT INTO t (x) VALUES ('a'), ('b') RETURNING id, x":                   `{"changes":2,"columns":["id","x"],"last_insert_rowid":2,"rows":[[1,"a"],[2,"b"]]}`,
		"INSERT INTO t (x) VALUES ('a'); SELECT 5":                                `{"changes":1,"last_insert_rowid":1}`,
		"UPDATE t SET x = 1 RETURNING x":                                          `{"changes":0,"columns":["x"],"last_insert_rowid":0,"rows":[]}`,
		"INSERT INTO t (x) VALUES (1) RETURNING id; INSERT INTO t (x) VALUES (2)": `{"changes":1,"columns":["id"],"last_insert_rowid":2,"rows":[[1]]}`,
	} {
		if _, answer, _, err := (Engine{}).Exec(image, 0, sql, nil); err != nil || string(answer) != want {
			t.Errorf("%s:\n got %s, %v\nwant %s", sql, answer, err, want)
		}
	}
}

// A write that would answer with too much is not done.
func TestALargeReturningWritesNothing(t *testing.T) {
	image, _, _, err := (Engine{}).Exec(nil, 0, "CREATE TABLE t (x)", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, err := (Engine{}).Exec(image, 0, "INSERT INTO t SELECT printf('%.*c', 600000, 'x') RETURNING x", nil); err == nil || !strings.Contains(err.Error(), "nothing was written") {
		t.Errorf("600,000 bytes from a write: %v", err)
	}
}
