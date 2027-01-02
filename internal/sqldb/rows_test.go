package sqldb

import (
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

const toldTables = `CREATE TABLE t (id INTEGER PRIMARY KEY, a UNIQUE, b);
INSERT INTO t VALUES (1,'a',0), (2,'b',0), (3,'c',0);
CREATE TABLE k (x TEXT, n, y INTEGER, v, PRIMARY KEY (y, x)) WITHOUT ROWID;
INSERT INTO k VALUES ('p',0,7,1);
CREATE TABLE plain (v);
INSERT INTO plain VALUES (1), (2);
CREATE TABLE log (what);
CREATE TRIGGER gone AFTER DELETE ON t BEGIN INSERT INTO log VALUES (old.a); END;`

func toldAs(c state.SQLChanges) string {
	if c.Copy != "" {
		return fmt.Sprintf("copy, %d rows: %s", len(c.Rows), c.Copy)
	}
	var all []string
	for _, r := range c.Rows {
		one := fmt.Sprintf("%s %s %v", r.Change, r.Table, r.Row)
		if r.Was != nil {
			one += fmt.Sprintf(" was %v", r.Was)
		}
		all = append(all, one)
	}
	return strings.Join(all, ", ")
}

// Each row that changes is told, also where SQLite has a shorter way or does
// more than the statement says.
func TestRowsThatChangeAreTold(t *testing.T) {
	image, _ := exec(t, nil, 1, toldTables, "")
	tables := "copy, 0 rows: " + state.CopyTables
	for _, c := range []struct{ sql, want string }{
		{"INSERT INTO t VALUES (9,'z',1)", "insert t 9"},
		{"UPDATE t SET b = 1 WHERE id < 3", "update t 1, update t 2"},
		{"UPDATE t SET id = 20 WHERE id = 1", "update t 20 was 1"},
		{"DELETE FROM t WHERE id = 3", "delete t 3, insert log 1"},
		{"DELETE FROM plain", "delete plain 1, delete plain 2"}, // without a hook SQLite empties the table at once
		{"INSERT INTO plain SELECT v FROM plain", "insert plain 3, insert plain 4"},
		{"INSERT OR REPLACE INTO t VALUES (8,'a',5)", "delete t 1, insert t 8"},
		{"INSERT OR IGNORE INTO t VALUES (8,'a',5)", ""},
		{"INSERT INTO k VALUES ('q',0,7,1)", "insert k [7 q]"},
		{"UPDATE k SET v = 2", "update k [7 p]"},
		{"UPDATE k SET y = 8", "update k [8 p] was [7 p]"},
		{"DELETE FROM k", "delete k [7 p]"},
		{"INSERT INTO plain VALUES (3); DELETE FROM plain WHERE v = 1; -- end", "insert plain 3, delete plain 1"},
		{"SELECT * FROM t", ""},
		{"CREATE TABLE IF NOT EXISTS t (a)", ""},
		{"CREATE TEMP TABLE x (a); INSERT INTO x VALUES (1)", ""},
		{"CREATE TABLE w (x PRIMARY KEY) WITHOUT ROWID; INSERT INTO w VALUES (1)", tables},
		{"CREATE TABLE w AS SELECT * FROM t", tables},
		{"ALTER TABLE t DROP COLUMN b", tables},
		{"DROP TABLE plain", tables},
	} {
		exec(t, image, 2, c.sql, "") // it is asked only about what Exec took
		if got := toldAs(Engine{}.Rows(image, 2, c.sql, nil, 1<<20)); got != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.sql, got, c.want)
		}
	}
	if got := toldAs(Engine{}.Rows(image, 2, "INSERT INTO plain VALUES (?)", []byte(`["x"]`), 1<<20)); got != "insert plain 3" {
		t.Errorf("with an argument: %s", got)
	}
}

// What is above the limit is not told in part.
func TestTooManyRowsAreNotTold(t *testing.T) {
	image, _ := exec(t, nil, 1, "CREATE TABLE plain (v)", "")
	many := "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<%d) INSERT INTO plain SELECT x FROM c"
	// A row of this table counts 105 bytes.
	if got := (Engine{}).Rows(image, 1, fmt.Sprintf(many, 10), nil, 1050); len(got.Rows) != 10 || got.Copy != "" {
		t.Errorf("at the limit: %s", toldAs(got))
	}
	for _, n := range []int{11, 100_000} {
		if got := toldAs(Engine{}.Rows(image, 1, fmt.Sprintf(many, n), nil, 1050)); got != "copy, 0 rows: "+state.CopyMany {
			t.Errorf("%d rows: %s", n, got)
		}
	}
	if got := toldAs(Engine{}.Rows(image, 1, heavy["counting"], nil, 1050)); got != "copy, 0 rows: "+state.CopyUntold {
		t.Errorf("a statement that is stopped: %s", got)
	}
}

// contents are the rows of t and k by the names Rows gives them.
func contents(t *testing.T, image []byte) map[string]string {
	t.Helper()
	all := map[string]string{}
	for sql, name := range map[string]func(r []any) string{
		"SELECT id, a, b FROM t":   func(r []any) string { return fmt.Sprintf("t %v", r[0]) },
		"SELECT y, x, v, n FROM k": func(r []any) string { return fmt.Sprintf("k %v", r[:2]) },
	} {
		answer, _, err := Engine{}.Query(image, 1, sql, nil)
		if err != nil {
			t.Fatal(err)
		}
		var out struct{ Rows [][]any }
		dec := json.NewDecoder(strings.NewReader(string(answer)))
		dec.UseNumber()
		if err := dec.Decode(&out); err != nil {
			t.Fatal(err)
		}
		for _, r := range out.Rows {
			all[name(r)] = fmt.Sprint(r)
		}
	}
	return all
}

// Who reads anew only the rows that are told has the whole database, whatever
// was written.
func TestACopyThatFollowsStaysTheSame(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	image, _ := exec(t, nil, 1, toldTables, "")
	mirror := contents(t, image)
	wrote := 0
	for i := range 400 {
		n := func() int { return r.IntN(12) }
		sql := []string{
			fmt.Sprintf("INSERT OR REPLACE INTO t VALUES (%d, %d, %d)", n(), n(), i),
			fmt.Sprintf("INSERT INTO t (a, b) VALUES (%d, %d) ON CONFLICT (a) DO UPDATE SET b = excluded.b", n(), i),
			fmt.Sprintf("UPDATE OR REPLACE t SET id = id + %d, a = %d WHERE id = %d", n(), n(), n()),
			fmt.Sprintf("DELETE FROM t WHERE id %% 5 = %d", n()),
			fmt.Sprintf("INSERT OR REPLACE INTO k VALUES ('%d', %d, %d, 1)", n(), i, n()),
			fmt.Sprintf("UPDATE OR REPLACE k SET y = %d, n = %d WHERE x = '%d'", n(), i, n()),
			fmt.Sprintf("DELETE FROM k WHERE y = %d", n()),
			"DELETE FROM k",
			fmt.Sprintf("INSERT OR IGNORE INTO k SELECT a, b, id, %d FROM t", i),
		}[r.IntN(9)]
		next, _, _, err := Engine{}.Exec(image, 1, sql, nil)
		if err != nil {
			continue
		}
		told := Engine{}.Rows(image, 1, sql, nil, 1<<20)
		if told.Copy != "" {
			t.Fatalf("%s: %s", sql, told.Copy)
		}
		image = next
		now := contents(t, image)
		for _, row := range told.Rows {
			wrote++
			for _, name := range []any{row.Row, row.Was} {
				key := fmt.Sprintf("%s %v", row.Table, name)
				if value, there := now[key]; there {
					mirror[key] = value
				} else {
					delete(mirror, key)
				}
			}
		}
		if !maps.Equal(mirror, now) {
			t.Fatalf("after %s, which told %s:\nthe copy %v\nthere is %v", sql, toldAs(told), slices.Sorted(maps.Values(mirror)), slices.Sorted(maps.Values(now)))
		}
	}
	if wrote < 200 {
		t.Errorf("only %d rows were told", wrote)
	}
}
