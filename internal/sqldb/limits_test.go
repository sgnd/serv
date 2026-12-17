package sqldb

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	sqlite3_wasm "github.com/ncruces/go-sqlite3-wasm/v6"
	"time"
)

// Work that ends at its limit, wherever that is, is in the way of no call
// after it.
func TestLimitLeavesNothingBehind(t *testing.T) {
	stmt := func(rows int) string {
		return fmt.Sprintf("CREATE TABLE t(n); INSERT INTO t WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<%d) SELECT max(x) FROM c", rows)
	}
	lo, hi := 1, 50_000_000
	for hi-lo > 20 {
		mid := (lo + hi) / 2
		switch _, _, _, err := (Engine{}).Exec(nil, 1, stmt(mid), nil); {
		case err == nil:
			lo = mid
		case errors.Is(err, ErrWork):
			hi = mid
		default:
			t.Fatal(err)
		}
		end := make(chan error, 1)
		go func() { _, _, _, err := Engine{}.Exec(nil, 1, "CREATE TABLE a(b)", nil); end <- err }()
		select {
		case err := <-end:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(30 * time.Second):
			t.Fatalf("after %d rows the next call hangs", mid)
		}
	}
}

// Memory that runs out is an answer, also where SQLite's wrapper panics.
func TestOutOfMemoryIsAnError(t *testing.T) {
	failed := false
	for big := 13; big <= 17; big++ {
		for extra := 0; extra < 16_000_000; extra += 1_500_000 {
			_, _, work, err := Engine{}.Exec(nil, 1, "CREATE TABLE x(v);"+strings.Repeat("INSERT INTO x VALUES(zeroblob(15900000));", big)+
				fmt.Sprintf("INSERT INTO x VALUES(zeroblob(%d));", extra+1)+
				strings.Repeat("INSERT INTO x VALUES(zeroblob(4000));", 270)+"--"+strings.Repeat("x", 36000), nil)
			failed = failed || err != nil
			if err != nil && (strings.Contains(err.Error(), "unable to close") || work > MaxWork) { // it would keep its memory
				t.Fatal(work, err)
			}
		}
	}
	if !failed {
		t.Error("270 MiB fit in the memory of a statement")
	}
}

func TestAnswerOfNothingHasASize(t *testing.T) {
	_, _, err := Engine{}.Query(nil, 1, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<30000) SELECT NULL"+strings.Repeat(",NULL", 1999)+" FROM c", nil)
	if err == nil {
		t.Error("60 million times NULL were answered")
	}
}

func TestTemporaryDataIsMemory(t *testing.T) {
	t.Setenv("TMPDIR", "/nowhere")
	if _, err := os.Stat("/nowhere"); err == nil {
		t.Skip("there is a /nowhere")
	}
	out, _, err := Engine{}.Query(nil, 1, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<5), s(v) AS MATERIALIZED (SELECT printf('%.*c',15000000,'x') FROM c) SELECT count(*) FROM s a, s b", nil)
	if err != nil || !strings.Contains(string(out), "25") {
		t.Errorf("%.200s, %v", out, err)
	}
	if _, _, err := (Engine{}).Query(nil, 1, "WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<60), s(v) AS MATERIALIZED (SELECT printf('%.*c',15000000,'x') FROM c) SELECT count(*) FROM s a, s b", nil); err == nil {
		t.Error("900 MB of temporary data were held")
	}
}

// What has other digits on another processor is not there.
func TestNoMathOfTheProcessor(t *testing.T) {
	for _, call := range []string{"sin(1)", "cos(1)", "tan(1)", "asin(1)", "acos(1)", "atan(1)", "atan2(1,2)", "sinh(1)", "cosh(1)", "tanh(1)", "asinh(1)", "acosh(1)", "atanh(0.5)",
		"exp(1)", "ln(2)", "log(2)", "log(2,3)", "log10(2)", "log2(3)", "pow(2,0.5)", "power(2,0.5)", "mod(1.7e308,3)"} {
		if out, _, err := (Engine{}).Query(nil, 1, "SELECT "+call, nil); err == nil {
			t.Errorf("%s: %s", call, out)
		}
	}
	for _, call := range []string{"sqrt(2)", "ceil(1.5)", "floor(1.5)", "round(2.345,2)", "abs(-1)", "17 % 5", "trunc(1.5)", "pi()"} {
		if _, _, err := (Engine{}).Query(nil, 1, "SELECT "+call, nil); err != nil {
			t.Errorf("%s: %v", call, err)
		}
	}
}

// A function that is not there is not there for a column that is computed
// either, however it came into the table.
func TestNoWayToADeniedFunction(t *testing.T) {
	for _, how := range []string{"AS (%s)", "AS (%s) CHECK (y > 0)", "DEFAULT (%s)"} {
		for _, call := range []string{"sin(x)", "mod(x, 2)", "exp(1)", "strftime('%s', 'now')", "random()", "pow(x, 0.5)", "uuid()", "uuid(x)"} {
			image, _, _, err := Engine{}.Exec(nil, 1, "CREATE TABLE a (x)", nil)
			if err != nil {
				t.Fatal(err)
			}
			next, _, _, err := Engine{}.Exec(image, 1, "ALTER TABLE a ADD COLUMN y "+strings.Replace(how, "%s", call, 1), nil)
			if err != nil {
				continue
			}
			if _, out, _, err := (Engine{}).Exec(next, 1, "INSERT INTO a (x) VALUES (0.7) RETURNING *", nil); err == nil {
				t.Errorf("%s %s: %s", how, call, out)
			}
			if _, _, _, err := (Engine{}).Exec(next, 1, "CREATE INDEX i ON a (y); INSERT INTO a (x) VALUES (0.7)", nil); err == nil {
				t.Errorf("%s %s: it is in an index", how, call)
			}
		}
	}
}

func TestWorkOfADatabaseThatIsTooLarge(t *testing.T) {
	_, _, work, err := Engine{}.Exec(nil, 1, "CREATE TABLE x(v);"+strings.Repeat("INSERT INTO x VALUES(zeroblob(15900000));", 5), nil)
	if err == nil || work == 0 || work > MaxWork {
		t.Errorf("%d, %v", work, err)
	}
}

// The work of a statement is one number, also where it looks for functions
// that are not there.
func TestWorkIsTheSameEveryTime(t *testing.T) {
	var sum strings.Builder
	for name := range denied {
		for range 900 / len(denied) {
			sum.WriteString("+\"" + name + "\"(x)")
		}
	}
	image, _, _, err := Engine{}.Exec(nil, 1, "CREATE TABLE a (x)", nil)
	if err != nil {
		t.Fatal(err)
	}
	if image, _, _, err = (Engine{}).Exec(image, 1, "ALTER TABLE a ADD COLUMN y AS (0"+sum.String()+")", nil); err != nil {
		t.Fatal(err)
	}
	counts := map[int64]bool{}
	for range 50 {
		db, _, err := open(image, 1)
		if err != nil {
			t.Fatal(err)
		}
		if err := db.Exec("DELETE FROM a"); err != nil {
			t.Fatal(err)
		}
		left, _, err := db.Status(sqlite3_wasm.OpWork, false)
		if err != nil {
			t.Fatal(err)
		}
		counts[int64(left)] = true
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if len(counts) != 1 {
		t.Errorf("%d different counts", len(counts))
	}
}
