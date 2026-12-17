package sqldb

import (
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

const rows = "c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c WHERE x<100000)"

// heavy are statements that take long in one way each, most of them by what
// one step of SQLite's machine does.
var heavy = map[string]string{
	"counting":          "WITH RECURSIVE " + rows + " SELECT count(*) FROM c a, c b",
	"replace":           long("sum(length(replace(v,'x','yy')))"),
	"a search":          long("sum(instr(v,'xxxxxxxxxxxxxxxxxxxxy'))"),
	"a long search":     long("sum(instr(v,substr(v,1,400000)||'y'))"),
	"like":              long("sum(v LIKE '%x%x%x%y')"),
	"glob":              long("sum(v GLOB '*x*x*y')"),
	"upper":             long("sum(length(upper(v)))"),
	"hex":               long("sum(length(hex(v)))"),
	"quote":             long("sum(length(quote(v)))"),
	"trim":              long("sum(length(trim(v,'abcdefghijklmnopqrstuvwx')))"),
	"printf":            long("sum(length(printf('%s%s',v,v)))"),
	"put together":      long("sum(length(v||x||v))"),
	"compared":          long("sum(v||x = v||(x+1))"),
	"json":              long("sum(json_valid('[\"'||v||x||'\"]'))"),
	"json of numbers":   long("sum(json_array_length('['||replace(substr(v,1,300000),'x','1,')||x||']'))"),
	"a regular one":     long("sum(v||x REGEXP '(x*)*y')"),
	"put in order":      "WITH RECURSIVE " + rows + " SELECT max(y) FROM (SELECT printf('%d',a.x*7919%100003) y FROM c a, c b ORDER BY y LIMIT 10 OFFSET 1000000)",
	"numbers with many": "WITH RECURSIVE " + rows + " SELECT sum(length(printf('%.*f', 100000, x/3.0))) FROM c",
	"decimals":          "WITH RECURSIVE " + rows + ", d(v) AS MATERIALIZED (SELECT printf('%.*c',100000,'7')) SELECT count(decimal_mul(v,v)) FROM c,d",
	"many tables":       "SELECT count(*) FROM " + strings.TrimSuffix(strings.Repeat("sqlite_schema,", 60), ","),
	"a large text":      "WITH RECURSIVE " + rows + " SELECT sum(length(printf('%.*c', 16000000, 'x'))) FROM c",
	"a list that grows": "WITH RECURSIVE " + rows + " SELECT length(group_concat(printf('%.*c', 1000, 'x'))) FROM c",
}

func long(what string) string {
	return "WITH RECURSIVE s(v) AS MATERIALIZED (SELECT printf('%.*c',1000000,'x')), " + rows + " SELECT " + what + " FROM c,s"
}

// Whatever a statement does is counted: none gets far with little work.
func TestAllWorkIsCounted(t *testing.T) {
	for name, sql := range heavy {
		begin := time.Now()
		_, work, err := Engine{}.Query(nil, 0, sql, nil)
		took := time.Since(begin)
		t.Logf("%-18s %8v %7d thousand, %5.1f ns each, %.60v", name, took.Round(time.Millisecond), work, float64(took.Nanoseconds())/float64(work+1)/1000, err)
		if took > 60*time.Second || err == nil && work < 100 && took > time.Second {
			t.Errorf("%s: %v for %d thousand, %v", name, took, work, err)
		}
		if _, again, _ := (Engine{}).Query(nil, 0, sql, nil); again != work {
			t.Errorf("%s: %d thousand, then %d", name, work, again)
		}
	}
}

// A statement that is stopped in the middle leaves nothing behind.
func TestAStoppedStatementFreesItsMemory(t *testing.T) {
	var before, after runtime.MemStats
	runtime.ReadMemStats(&before)
	for range 20 {
		if _, _, err := (Engine{}).Query(nil, 0, heavy["a long search"], nil); !errors.Is(err, ErrWork) {
			t.Fatal(err)
		}
	}
	runtime.GC()
	runtime.ReadMemStats(&after)
	if after.HeapAlloc > before.HeapAlloc+50<<20 {
		t.Errorf("%d bytes more", after.HeapAlloc-before.HeapAlloc)
	}
}
