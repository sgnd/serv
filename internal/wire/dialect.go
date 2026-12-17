package wire

import (
	"strings"
)

// The SQL service is SQLite. Most of what people write for Postgres means
// the same there; this file changes what is written in another way. It
// looks at words and brackets only. What it does not know it leaves as it
// is, and what would come to mean something else it refuses.

// piece is a word, a text, a sign or the space of a statement.
type piece struct {
	kind  byte   // 'w' word, 'q' quoted name, 's' text, 'n' number or parameter, ' ' space and comments, or the sign
	text  string // as it is written; changed in place
	upper string // of a word
	front string // what comes before it
	after string // and behind it
}

// pieces divides a statement that splitSQL has read.
func pieces(sql string) []piece {
	var out []piece
	for i := 0; i < len(sql); {
		j, kind := i+1, sql[i]
		switch c := sql[i]; {
		case c == '\'' || c == '"' || c == '`' || c == '[':
			closer := c
			if c == '[' {
				closer = ']'
			}
			for j < len(sql) && (sql[j] != closer || closer != ']' && j+1 < len(sql) && sql[j+1] == closer) {
				if sql[j] == closer {
					j++
				}
				j++
			}
			j = min(j+1, len(sql))
			kind = 'q'
			if c == '\'' {
				kind = 's'
			}
		case strings.HasPrefix(sql[i:], "--"):
			kind = ' '
			for j < len(sql) && sql[j] != '\n' {
				j++
			}
		case strings.HasPrefix(sql[i:], "/*"):
			kind = ' '
			if n := strings.Index(sql[i+2:], "*/"); n >= 0 {
				j = i + 2 + n + 2
			} else {
				j = len(sql)
			}
		case strings.IndexByte(" \t\r\n\f\v", c) >= 0:
			kind = ' '
			for j < len(sql) && strings.IndexByte(" \t\r\n\f\v", sql[j]) >= 0 {
				j++
			}
		case c == '?' || c >= '0' && c <= '9':
			kind = 'n'
			for j < len(sql) && (identifier(sql[j]) || sql[j] == '.' && c != '?') {
				j++
			}
		case identifier(c):
			kind = 'w'
			for j < len(sql) && identifier(sql[j]) {
				j++
			}
		case strings.HasPrefix(sql[i:], "::"):
			j++
		}
		p := piece{kind: kind, text: sql[i:j]}
		if kind == 'w' {
			p.upper = strings.ToUpper(p.text)
		}
		out = append(out, p)
		i = j
	}
	return out
}

// dialect is a statement while it is changed.
type dialect struct {
	all   []piece
	words []int // where the pieces are that are no space
	at    int   // the one looked at, in words
	start []int // for each of words: where the value that ends there begins
	open  []int // the brackets that are open, in words
	ends  []int // for each bracket that opens: where it closes; 0: nowhere
	head  string
	// Of CREATE TABLE: the columns SERIAL, and the ones that are a key.
	serial map[string]bool
	key    map[string]bool
	column int // where the definition of the column began, in words
}

// get is the n-th piece from here that is no space.
func (d *dialect) get(n int) *piece {
	if n += d.at; n >= 0 && n < len(d.words) {
		return &d.all[d.words[n]]
	}
	return &piece{}
}

// is reports whether these words come next.
func (d *dialect) is(words ...string) bool {
	for i, w := range words {
		if p := d.get(i); p.upper != w && !(p.kind != 'w' && p.text == w) {
			return false
		}
	}
	return true
}

// drop takes n pieces away, and those between them.
func (d *dialect) drop(n int) {
	for i := range n {
		d.get(i).text = ""
	}
}

// noFunction are words with a bracket behind them that are no functions.
var noFunction = map[string]bool{
	"AND": true, "OR": true, "NOT": true, "IN": true, "SELECT": true, "WHERE": true, "VALUES": true, "ON": true, "BY": true,
	"HAVING": true, "THEN": true, "ELSE": true, "WHEN": true, "CASE": true, "AS": true, "RETURNING": true, "SET": true, "LIMIT": true,
	"OFFSET": true, "BETWEEN": true, "LIKE": true, "ILIKE": true, "IS": true, "EXISTS": true, "ANY": true, "ALL": true, "FROM": true, "JOIN": true, "USING": true, "DEFAULT": true, "CHECK": true, "DISTINCT": true,
}

// translate writes a statement for Postgres as SQLite wants it.
func translate(sql string) (string, error) {
	d := &dialect{all: pieces(sql), serial: map[string]bool{}, key: map[string]bool{}}
	for i := range d.all {
		if d.all[i].kind != ' ' {
			d.words = append(d.words, i)
		}
	}
	d.start, d.ends = make([]int, len(d.words)), make([]int, len(d.words))
	var open []int
	for i, w := range d.words {
		if kind := d.all[w].kind; kind == '(' {
			open = append(open, i)
		} else if n := len(open); kind == ')' && n > 0 {
			d.ends[open[n-1]], open = i, open[:n-1]
		}
	}
	first, second := firstWords(sql)
	d.head = first + " " + second
	if first == "TRUNCATE" {
		d.truncate()
	}
	for d.at = 0; d.at < len(d.words); d.at++ {
		p := d.get(0)
		d.start[d.at] = d.at
		var err error
		switch p.kind {
		case 'w', 'q':
			if d.get(-1).text == "." && d.at >= 2 {
				d.start[d.at] = d.start[d.at-2]
			}
			err = d.word(p)
		case '(':
			d.open = append(d.open, d.at)
			if len(d.open) == 1 {
				d.column = d.at + 1
			}
		case ',':
			if len(d.open) == 1 {
				d.column = d.at + 1
			}
		case ')':
			if n := len(d.open); n > 0 {
				from := d.open[n-1]
				d.open = d.open[:n-1]
				if before := d.before(from); from > 0 && (before.kind == 'q' || before.kind == 'w' && !noFunction[before.upper]) {
					from = d.start[from-1]
				}
				d.start[d.at] = from
			}
		case ':':
			if p.text == "::" {
				err = d.cast()
			}
		}
		if err != nil {
			return "", err
		}
	}
	for name := range d.serial {
		if !d.key[name] {
			return "", pgErr("0A000", "serv counts by itself only for a column that is the primary key alone; %s is not", name)
		}
	}
	var out strings.Builder
	for _, p := range d.all {
		out.WriteString(p.front)
		out.WriteString(p.text)
		out.WriteString(p.after)
	}
	return out.String(), nil
}

// closes is the piece that closes the bracket which is the n-th from here;
// below zero when there is none.
func (d *dialect) closes(n int) int {
	if end := d.ends[d.at+n]; end > 0 {
		return end - d.at
	}
	return -1
}

// before is the piece before the n-th.
func (d *dialect) before(n int) *piece {
	if n < 1 {
		return &piece{}
	}
	return &d.all[d.words[n-1]]
}

func (d *dialect) word(p *piece) error {
	name := p.upper
	if d.get(-1).text == "." {
		return nil // a column, whatever it is called
	}
	if (name == "PUBLIC" || p.text == `"public"`) && d.get(1).text == "." {
		d.drop(2)
		return nil
	}
	if p.kind == 'q' {
		return nil
	}
	called := d.get(1).text == "("
	none := called && d.get(2).text == ")"
	table := d.head == "CREATE TABLE" || d.head == "ALTER TABLE"
	switch name {
	case "ILIKE":
		p.text = "LIKE"
	case "NOW", "TRANSACTION_TIMESTAMP", "STATEMENT_TIMESTAMP", "CLOCK_TIMESTAMP":
		if none {
			p.text = "pg_now"
		}
	case "CURRENT_TIMESTAMP", "LOCALTIMESTAMP":
		p.text = "pg_now()"
		if called && d.get(3).text == ")" { // how exact
			d.at++
			d.drop(3)
			d.at += 2
		}
	case "CURRENT_DATE":
		p.text = "pg_today()"
	case "CHAR_LENGTH", "CHARACTER_LENGTH":
		if called {
			p.text = "length"
		}
	case "VERSION", "CURRENT_DATABASE", "CURRENT_SCHEMA", "CURRENT_USER", "SESSION_USER":
		if none || name != "VERSION" && name != "CURRENT_DATABASE" && !called {
			p.text = map[string]string{"VERSION": "'PostgreSQL " + pgVersion + "'", "CURRENT_SCHEMA": "'public'"}[name]
			if p.text == "" {
				p.text = "'app'"
			}
			if none {
				d.at++
				d.drop(2)
				d.at++
				d.start[d.at] = d.at - 2
			}
		}
	case "E":
		if s := &d.all[min(d.words[d.at]+1, len(d.all)-1)]; s.kind == 's' {
			p.text, s.text = "", unescape(s.text)
		}
	case "FOR":
		d.locks()
	case "AS":
		if n := len(d.open); n > 0 && d.before(d.open[n-1]).upper == "CAST" {
			d.at++
			kind, size, err := d.kind()
			if err != nil {
				return err
			}
			first := d.get(0)
			d.drop(size)
			first.text = kind
			d.at += size - 1
		}
	case "INFORMATION_SCHEMA":
		if view := informationSchema[d.get(2).upper]; view != "" && d.get(1).text == "." {
			d.drop(3)
			p.text = view
			d.at += 2
		}
	case "CONCURRENTLY":
		if strings.HasSuffix(d.head, " INDEX") {
			d.drop(1)
		}
	case "USING":
		if d.head == "CREATE INDEX" && d.get(2).text == "(" {
			d.drop(2)
		}
	case "CASCADE", "RESTRICT":
		if strings.HasPrefix(d.head, "DROP ") {
			d.drop(1)
		}
	case "DEFAULT":
		if table {
			d.fallback()
		}
	case "PRIMARY":
		if table && d.is("PRIMARY", "KEY") {
			if d.is("PRIMARY", "KEY", "(") && d.get(4).text == ")" {
				d.key[columnName(d.get(3).text)] = true
			} else if d.get(2).text != "(" && d.column < len(d.words) {
				d.key[columnName(d.all[d.words[d.column]].text)] = true
			}
		}
	case "GENERATED":
		if table {
			d.identity()
		}
	case "SERIAL", "BIGSERIAL", "SMALLSERIAL", "SERIAL2", "SERIAL4", "SERIAL8":
		if table && d.at == d.column+1 || d.head == "ALTER TABLE" && d.get(-1).kind != '(' && d.at > 3 {
			d.counts(d.at)
		}
	case "TIMESTAMP", "TIME":
		if table && d.at == d.column+1 {
			kind := p.upper
			_, size, err := d.kind()
			if err != nil {
				return err
			}
			if size > 1 && d.get(size-1).upper == "ZONE" && d.is(kind, "WITH") || d.get(size-3).upper == "WITH" && size > 3 {
				kind += "TZ"
			}
			d.drop(size)
			p.text = kind
			d.at += size - 1
		}
	}
	return nil
}

// columnName is a name as SQLite compares it.
func columnName(text string) string { return strings.ToLower(strings.Trim(text, "\"`[]")) }

// counts makes the column whose kind is the n-th of words one that counts by
// itself: an INTEGER that is the primary key does in SQLite.
func (d *dialect) counts(n int) {
	d.all[d.words[n]].text = "INTEGER"
	d.serial[columnName(d.before(n).text)] = true
}

// identity takes GENERATED .. AS IDENTITY away.
func (d *dialect) identity() {
	n := 0
	switch {
	case d.is("GENERATED", "ALWAYS", "AS", "IDENTITY"):
		n = 4
	case d.is("GENERATED", "BY", "DEFAULT", "AS", "IDENTITY"):
		n = 5
	default:
		return
	}
	if d.get(n).text == "(" { // where it begins, and how it goes on
		end := d.closes(n)
		if end < 0 {
			return
		}
		n = end + 1
	}
	d.drop(n)
	d.counts(d.column + 1)
	d.at += n - 1
}

// fallback puts brackets around a DEFAULT that is more than a value, which
// SQLite wants.
func (d *dialect) fallback() {
	n := 1
	if p := d.get(1); p.kind != 'w' && p.kind != 's' && p.kind != 'n' {
		return
	}
	more := strings.HasPrefix(d.get(1).upper, "CURRENT_") || d.get(1).upper == "LOCALTIMESTAMP"
	if d.get(2).text == "(" {
		more = true
		if n = d.closes(2); n < 0 {
			return
		}
	}
	at := d.at
	for d.get(n+1).text == "::" {
		more = true
		d.at += n + 2
		_, size, err := d.kind()
		d.at = at
		if err != nil {
			return // told when it is reached
		}
		n += 1 + size
	}
	if more {
		d.get(1).front = "(" + d.get(1).front
		d.get(n).after += ")"
	}
}

// locks takes FOR UPDATE and the like away: nobody else writes meanwhile.
func (d *dialect) locks() {
	n := 1
	switch {
	case d.is("FOR", "UPDATE"), d.is("FOR", "SHARE"):
		n = 2
	case d.is("FOR", "KEY", "SHARE"):
		n = 3
	case d.is("FOR", "NO", "KEY", "UPDATE"):
		n = 4
	default:
		return
	}
	if d.get(n).upper == "OF" {
		for n += 2; d.get(n).text == ","; n += 2 {
		}
	}
	if d.get(n).upper == "NOWAIT" {
		n++
	} else if d.get(n).upper == "SKIP" && d.get(n+1).upper == "LOCKED" {
		n += 2
	}
	d.drop(n)
	d.at += n - 1
}

// truncate makes TRUNCATE a DELETE.
func (d *dialect) truncate() {
	d.get(0).text = "DELETE FROM"
	for d.at = 1; d.at < len(d.words); d.at++ {
		switch d.get(0).upper {
		case "TABLE", "ONLY", "RESTART", "CONTINUE", "IDENTITY", "CASCADE", "RESTRICT":
			d.drop(1)
		}
	}
}

// kinds are the kinds of Postgres, and what a value becomes that is made
// one of them.
var kinds = map[string]string{
	"INT": "INTEGER", "INT2": "INTEGER", "INT4": "INTEGER", "INT8": "INTEGER", "INTEGER": "INTEGER", "BIGINT": "INTEGER", "SMALLINT": "INTEGER", "OID": "INTEGER",
	"BOOL": "INTEGER", "BOOLEAN": "INTEGER",
	"REAL": "REAL", "FLOAT": "REAL", "FLOAT4": "REAL", "FLOAT8": "REAL", "DOUBLE": "REAL",
	"NUMERIC": "NUMERIC", "DECIMAL": "NUMERIC",
	"BYTEA": "BLOB", "BLOB": "BLOB",
	"REGCLASS": "", "REGTYPE": "", "REGPROC": "", "INTERVAL": "", "POINT": "", "INET": "TEXT",
}

// kind reads the name of a kind that is next. It returns what SQLite calls
// it, and of how many pieces the name is.
func (d *dialect) kind() (string, int, error) {
	n := 1
	if d.get(0).upper == "PG_CATALOG" && d.get(1).text == "." {
		n = 3
	}
	last := d.get(n - 1)
	if last.kind != 'w' && last.kind != 'q' {
		return "", 0, pgErr("42601", "the name of a type is missing")
	}
	kind, known := kinds[strings.ToUpper(strings.Trim(last.text, `"`))]
	if !known {
		kind = "TEXT" // a text, a date, or a kind of one's own with names for values
	}
	if kind == "" {
		return "", 0, pgErr("0A000", "serv has no type %s", strings.ToLower(last.text))
	}
	if next := d.get(n).upper; last.upper == "DOUBLE" && next == "PRECISION" || last.upper == "CHARACTER" && next == "VARYING" {
		n++
	}
	if d.get(n).text == "(" { // how long, how exact
		end := d.closes(n)
		if end < 0 {
			return "", 0, pgErr("42601", "a bracket is not closed")
		}
		n = end + 1
	}
	if next := d.get(n).upper; strings.HasPrefix(last.upper, "TIME") && (next == "WITH" || next == "WITHOUT") && d.get(n+2).upper == "ZONE" {
		n += 3
	}
	if p := d.get(n); p.kind == 'q' && p.text[0] == '[' {
		return "", 0, pgErr("0A000", "serv has no arrays")
	}
	return kind, n, nil
}

// cast writes "value::kind" as CAST(value AS kind).
func (d *dialect) cast() error {
	if d.at == 0 {
		return pgErr("42601", "a type without a value")
	}
	at, from := d.at, d.start[d.at-1]
	d.at++
	kind, size, err := d.kind()
	if err != nil {
		return err
	}
	name := strings.ToUpper(d.get(0).text)
	for i := range size {
		d.get(i).text = ""
	}
	value := &d.all[d.words[at-1]]
	d.at += size - 1
	d.start[d.at] = from
	d.all[d.words[at]].text = ""
	if truth, ok := map[string]string{"'t'": "1", "'true'": "1", "'f'": "0", "'false'": "0"}[strings.ToLower(value.text)]; ok && strings.HasPrefix(name, "BOOL") {
		value.text = truth
		return nil
	}
	first := &d.all[d.words[from]]
	first.front += "CAST("
	d.all[d.words[d.at]].after = " AS " + kind + ")" + d.all[d.words[d.at]].after
	return nil
}

// unescape is the text of E'..' in quotes.
func unescape(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if c == '\\' && i+1 < len(text)-1 {
			i++
			switch c = text[i]; c {
			case 'n':
				c = '\n'
			case 't':
				c = '\t'
			case 'r':
				c = '\r'
			case 'b':
				c = '\b'
			case 'f':
				c = '\f'
			}
		}
		out.WriteByte(c)
	}
	return out.String()
}

// informationSchema are views of Postgres on the tables there are.
var informationSchema = map[string]string{
	"TABLES": `(SELECT 'app' table_catalog, 'public' table_schema, name table_name, CASE type WHEN 'view' THEN 'VIEW' ELSE 'BASE TABLE' END table_type
 FROM sqlite_schema WHERE type IN ('table', 'view') AND name NOT GLOB 'sqlite_*')`,
	"COLUMNS": `(SELECT 'app' table_catalog, 'public' table_schema, m.name table_name, c.name column_name, c.cid + 1 ordinal_position, c.dflt_value column_default,
 CASE WHEN c."notnull" OR c.pk THEN 'NO' ELSE 'YES' END is_nullable, lower(c.type) data_type, lower(c.type) udt_name
 FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type IN ('table', 'view') AND m.name NOT GLOB 'sqlite_*')`,
	"SCHEMATA": `(SELECT 'app' catalog_name, 'public' schema_name)`,
}
