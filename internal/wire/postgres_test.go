package wire

import (
	"strings"
	"testing"
	"time"
)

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
		{"SELECT $1::text", []string{"SELECT pg_cast('text', ?1) AS \"text\""}, 1},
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
	for _, kind := range []uint32{oidInt4, oidBool, oidTimestamp, 600} {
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
