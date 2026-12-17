package wire

import (
	"strconv"
	"strings"
	"unicode"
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
	serial  map[string]bool
	key     map[string]bool
	column  int      // where the definition of the column began, in words
	kindIs  string   // of that column, as sqldb.Keep calls it
	cases   []int    // the CASE that are open, in words
	item    int      // where what a SELECT answers with began, in words; 0: not in there
	outside []around // what goes around a DEFAULT, when its casts are written
	named   string   // what that is called in Postgres, when a cast made it
}

// around is text to put before a piece and behind another.
type around struct {
	first, last   *piece
	before, after string
}

// written puts the pieces together.
func written(all []piece) string {
	var out strings.Builder
	for _, p := range all {
		out.WriteString(p.front)
		out.WriteString(p.text)
		out.WriteString(p.after)
	}
	return out.String()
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
	if first == "SELECT" {
		d.item = 1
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
				d.column, d.kindIs = d.at+1, ""
			} else if len(d.open) == 0 && d.item > 0 {
				d.called()
				d.item = d.at + 1
			}
		case ')':
			if n := len(d.open); n > 0 {
				from := d.open[n-1]
				d.open = d.open[:n-1]
				if before := d.before(from); from > 1 && (before.upper == "FILTER" || before.upper == "OVER") {
					from = d.start[from-2] // count(*) FILTER (..)
				} else if from > 0 && before.upper == "EXISTS" {
					from--
				} else if from > 0 && (before.kind == 'q' || before.kind == 'w' && !noFunction[before.upper]) {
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
	d.called()
	for _, a := range d.outside {
		a.first.front = a.before + a.first.front
		a.last.after += a.after
	}
	return written(d.all), nil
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
	if p.text == `"information_schema"` && d.get(1).text == "." {
		name = "INFORMATION_SCHEMA"
	}
	if b := d.get(-1); p.kind == 'q' && p.text[0] == '[' && (b.kind == 'q' || b.kind == 'n' || b.kind == ')' || b.upper == "ARRAY" || b.kind == 'w' && !noFunction[b.upper]) {
		return pgErr("0A000", "serv has no arrays")
	}
	if (name == "PUBLIC" || p.text == `"public"`) && d.get(1).text == "." {
		d.drop(2)
		return nil
	}
	if len(d.open) == 1 && d.at == d.column+1 && d.head == "CREATE TABLE" || d.head == "ALTER TABLE" && d.adds() {
		return d.declares()
	}
	if p.kind == 'q' && name == "" {
		return nil
	}
	called := d.get(1).text == "("
	none := called && d.get(2).text == ")"
	table := d.head == "CREATE TABLE" || d.head == "ALTER TABLE"
	switch name {
	case "FROM", "WHERE", "GROUP", "ORDER", "LIMIT", "UNION", "EXCEPT", "INTERSECT", "HAVING", "WINDOW", "FOR":
		if len(d.open) == 0 && d.item > 0 && !(name == "FROM" && d.get(-1).upper == "DISTINCT") {
			d.called()
			d.item = 0
		}
		if name == "FOR" {
			d.locks()
		}
	case "DISTINCT", "ALL":
		if d.item > 0 && d.at == d.item {
			d.item++
		}
	case "CASE":
		d.cases = append(d.cases, d.at)
	case "END":
		if n := len(d.cases); n > 0 {
			d.start[d.at], d.cases = d.cases[n-1], d.cases[:n-1]
		}
	case "LIKE":
		if !table {
			p.text = "MATCH" // see sqldb/postgres.go
		}
	case "ILIKE":
		p.text = "REGEXP"
	case "INTERVAL":
		if d.get(1).kind == 's' || d.get(1).kind == 'n' && d.get(1).text[0] == '?' {
			d.at++
			d.drop(0)
			d.get(-1).text = ""
			return d.interval(d.at - 1)
		}
	case "EXTRACT":
		if called && d.get(3).upper == "FROM" {
			if what := d.get(2); what.kind == 'w' {
				p.text, what.text, d.get(3).text = "pg_part", "'"+what.text+"'", ","
				d.at += 3
				d.open = append(d.open, d.at-2)
			}
		}
	case "DATE_TRUNC", "DATE_PART":
		if called {
			p.text = "pg_" + strings.ToLower(name[5:])
		}
	case "DATE", "TIMESTAMPTZ", "TIMESTAMP": // date '2025-01-02'
		if s := d.get(1); s.kind == 's' {
			p.text = ""
			s.text = "pg_cast('" + pgKinds[name].keep + "', " + s.text + ")"
			d.at++
			d.start[d.at] = d.at - 1
		}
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
			d.start[d.at] = d.at - 3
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
	case "CAST":
		if called {
			p.text = "pg_cast" // its first argument is told at AS
		}
	case "AS":
		if n := len(d.open); n > 0 && d.before(d.open[n-1]).text == "pg_cast" {
			p.text = ""
			open, value := d.open[n-1], d.at
			d.at++
			kind, size, err := d.kind()
			if err != nil {
				return err
			}
			if n == 1 && open-1 == d.item && d.start[value-1] == open+1 {
				d.named = d.calls(open+1, value, kind.name)
			}
			d.drop(size)
			bracket := &d.all[d.words[d.open[n-1]]]
			bracket.after = "'" + kind.keep + "', " + bracket.after
			d.get(0).text = strings.TrimPrefix(kind.sizes(), ",")
			if d.get(0).text != "" {
				d.get(0).text = "," + d.get(0).text
			}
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
				name := columnName(d.all[d.words[d.column]].text)
				if d.key[name] = true; d.serial[name] { // a number is not used again
					d.get(1).after = " AUTOINCREMENT"
				}
			}
		}
	case "GENERATED":
		if table {
			d.identity()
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
	if d.at += n - 1; d.key[columnName(d.all[d.words[d.column]].text)] { // PRIMARY KEY came before
		d.get(0).text = "AUTOINCREMENT"
	}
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
	before, after := "(", ")"
	switch d.kindIs {
	case "date", "timestamp", "timestamptz", "bool", "bytea", "uuid":
		if d.get(1).upper == "NULL" {
			return
		}
		before, after = "(pg_cast('"+d.kindIs+"', ", "))"
		more = true
	}
	if more {
		d.outside = append(d.outside, around{d.get(1), d.get(n), before, after})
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

// typed is the name of a kind as it is written in a statement.
type typed struct {
	pgKind
	name string // as it is written
	size string // what is in its brackets
}

// sizes are the arguments of pg_cast for how long or how exact it is.
func (t typed) sizes() string {
	if t.size == "" || t.keep != "text" && t.keep != "numeric" {
		return ""
	}
	return ", " + t.size
}

// kind reads the name of a kind that is next, and of how many pieces it is.
func (d *dialect) kind() (typed, int, error) {
	n := 1
	for s := strings.ToLower(strings.Trim(d.get(0).text, `"`)); (s == "pg_catalog" || s == "public") && d.get(1).text == "." && n == 1; {
		n = 3
	}
	last := d.get(n - 1)
	if last.kind != 'w' && last.kind != 'q' || last.text == "" {
		return typed{}, 0, pgErr("42601", "the name of a type is missing")
	}
	name := strings.ToUpper(strings.Trim(last.text, `"`))
	kind, known := pgKinds[name]
	switch {
	case name == "TIME" || name == "TIMETZ":
		kind, known = pgKinds["TEXT"], true // the time of a day, as it is written
	case !known && last.kind == 'q' && last.text[0] == '"':
		kind, known = pgKind{"text", oidText, "TEXT"}, true // of one's own, with names for values
	case !known:
		return typed{}, 0, pgErr("42704", "serv has no type %s", strings.ToLower(last.text))
	}
	t := typed{pgKind: kind, name: strings.ToLower(name)}
	if next := d.get(n).upper; name == "DOUBLE" && next == "PRECISION" || name == "CHARACTER" && next == "VARYING" {
		n++
	}
	if d.get(n).text == "(" { // how long, how exact
		end := d.closes(n)
		if end < 0 {
			return typed{}, 0, pgErr("42601", "a bracket is not closed")
		}
		for i := n + 1; i < end; i++ {
			p := d.get(i)
			if p.kind != 'n' && p.text != "," || p.text[0] == '?' || i > n+3 {
				return typed{}, 0, pgErr("42601", "how long a type is has to be a number")
			}
			t.size += p.text
		}
		n = end + 1
	}
	if next := d.get(n).upper; strings.HasPrefix(name, "TIME") && (next == "WITH" || next == "WITHOUT") && d.get(n+1).upper == "TIME" && d.get(n+2).upper == "ZONE" {
		if next == "WITH" && name == "TIMESTAMP" {
			t.pgKind = pgKinds["TIMESTAMPTZ"]
		}
		n += 3
	}
	if p := d.get(n); p.kind == 'q' && p.text[0] == '[' || p.upper == "ARRAY" {
		return typed{}, 0, pgErr("0A000", "serv has no arrays")
	}
	return t, n, nil
}

// adds reports whether this is the kind of the column that ALTER TABLE adds:
// the word behind the first name behind ADD.
func (d *dialect) adds() bool {
	n := d.at - 1
	name := d.before(n + 1)
	if n < 3 || name.kind != 'w' && name.kind != 'q' || name.upper == "COLUMN" || constraints[name.upper] {
		return false
	}
	before := d.before(n).upper
	if d.before(n).upper == "EXISTS" && n > 5 { // ADD COLUMN IF NOT EXISTS
		before = d.before(n - 3).upper
	}
	if before == "ADD" || before == "COLUMN" && d.headAdds() {
		d.column = n
		return true
	}
	return false
}

// headAdds reports whether the ALTER TABLE adds: it can also drop or rename.
func (d *dialect) headAdds() bool {
	for _, w := range d.words[:d.at] {
		if d.all[w].upper == "ADD" {
			return true
		}
	}
	return false
}

// constraints are the words a line of CREATE TABLE begins with that is no
// column.
var constraints = map[string]bool{"CONSTRAINT": true, "PRIMARY": true, "UNIQUE": true, "CHECK": true, "FOREIGN": true, "EXCLUDE": true, "LIKE": true}

// declares writes the kind of a column, which is next.
func (d *dialect) declares() error {
	p := d.get(0)
	if constraints[d.get(-1).upper] || p.kind != 'w' && p.kind != 'q' {
		return nil
	}
	switch p.upper {
	case "SERIAL", "BIGSERIAL", "SMALLSERIAL", "SERIAL2", "SERIAL4", "SERIAL8":
		d.counts(d.at)
		return nil
	case "INTERVAL", "INET", "CIDR", "XML", "MONEY", "POINT":
		return pgErr("0A000", "serv has no type %s", strings.ToLower(p.upper))
	}
	if _, known := pgKinds[p.upper]; !known && p.kind == 'w' && p.upper != "TIME" && p.upper != "PG_CATALOG" {
		if d.get(1).kind == 'q' && d.get(1).text[0] == '[' {
			return pgErr("0A000", "serv has no arrays")
		}
		return nil // one of SQLite, or no kind at all
	}
	kind, size, err := d.kind()
	if err != nil {
		return err
	}
	if d.kindIs = kind.keep; kind.column != "" {
		d.drop(size)
		p.text = kind.column
		if kind.sizes() != "" {
			p.text += "(" + kind.size + ")"
		}
	}
	d.at += size - 1
	return nil
}

// cast writes "value::kind" as pg_cast('kind', value).
func (d *dialect) cast() error {
	if d.at == 0 {
		return pgErr("42601", "a type without a value")
	}
	at, from := d.at, d.start[d.at-1]
	d.at++
	if d.get(0).upper == "INTERVAL" {
		d.drop(1)
		d.all[d.words[at]].text = ""
		return d.interval(from)
	}
	kind, size, err := d.kind()
	if err != nil {
		return err
	}
	d.drop(size)
	d.at += size - 1
	d.start[d.at] = from
	d.all[d.words[at]].text = ""
	first, end := &d.all[d.words[from]], &d.all[d.words[d.at]]
	if len(first.front) > 4000 {
		return pgErr("54001", "too many casts of one value")
	}
	first.front = "pg_cast('" + kind.keep + "', " + first.front
	end.after = kind.sizes() + ")" + end.after
	if len(d.open) == 0 && d.item > 0 && from == d.item {
		d.named = d.calls(from, at, kind.name)
	} else {
		d.named = ""
	}
	return nil
}

// calls is what Postgres calls an answer that is a cast of the words from..at.
func (d *dialect) calls(from, at int, kind string) string {
	if d.named != "" {
		return d.named
	}
	switch p := d.all[d.words[at-1]]; {
	case p.kind == 'w' && p.upper != "END" && p.upper != "NULL" && p.upper != "TRUE" && p.upper != "FALSE" && p.text != "", p.kind == 'q':
		return strings.Trim(p.text, "\"")
	case p.kind == ')' && d.all[d.words[from]].kind == 'w' && d.all[d.words[from]].text != "":
		return strings.ToLower(d.all[d.words[from]].text)
	}
	if pg := map[string]string{"integer": "int4", "int": "int4", "bigint": "int8", "smallint": "int2", "boolean": "bool", "double": "float8", "real": "float4", "decimal": "numeric", "character": "varchar"}[kind]; pg != "" {
		return pg
	}
	return kind
}

// called gives what ends here the name it has in Postgres, when it has no
// other and is written in another way now: SQLite names it as it is written.
func (d *dialect) called() {
	named := d.named
	d.named = ""
	last := d.at - 1
	if d.item < 1 || last < d.item {
		return
	}
	word := func(i int) piece { return d.all[d.words[i]] }
	changed := false
	for i := d.item; i <= last; i++ {
		p := word(i)
		changed = changed || p.front != "" || p.kind == 'w' && p.upper != strings.ToUpper(p.text)
	}
	end, before := word(last), piece{}
	if last > d.item {
		before = word(last - 1)
	}
	isName := end.kind == 'q' || end.kind == 'w' && end.front == "" && end.after == "" && end.upper != "END"
	if !changed || before.upper == "AS" || isName && (before.text == "" || before.kind == ')' || before.kind == 'q' || before.kind == 's' || before.kind == 'n' || before.kind == 'w' && (!noFunction[before.upper] || before.upper == "END")) {
		return
	}
	if d.start[last] != d.item {
		named = "?column?"
	} else if named == "" {
		if named = "?column?"; word(d.item).kind == 'w' {
			named = strings.ToLower(word(d.item).upper)
		}
	}
	d.before(d.at).after += ` AS "` + strings.ReplaceAll(named, `"`, `""`) + `"`
}

// interval writes "time + interval", of which the interval began at from and
// ends here, as pg_shift(time, '+', interval).
func (d *dialect) interval(from int) error {
	d.start[d.at] = from
	sign := d.before(from)
	if d.get(1).text == "*" || d.get(1).text == "/" || from < 2 || sign.text != "+" && sign.text != "-" {
		return pgErr("0A000", "serv has an interval only where it is added to a time or taken from one: time + interval '1 day'")
	}
	value := d.start[from-2]
	d.shift(value, from-1, sign.text)
	d.get(0).after += ")"
	d.start[d.at] = value
	return nil
}

func (d *dialect) shift(value, sign int, how string) {
	first := &d.all[d.words[value]]
	first.front = "pg_shift(" + first.front
	d.all[d.words[sign]].text = ", '" + how + "',"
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
			case 'x', 'u', 'U', '0', '1', '2', '3', '4', '5', '6', '7':
				base, most, from := 16, map[byte]int{'x': 2, 'u': 4, 'U': 8}[c], i+1
				if most == 0 {
					base, most, from = 8, 3, i
				}
				end := from
				for end < min(from+most, len(text)-1) {
					if _, err := strconv.ParseUint(text[end:end+1], base, 8); err != nil {
						break
					}
					end++
				}
				if n, err := strconv.ParseUint(text[from:end], base, 32); err == nil && n > 0 && n <= unicode.MaxRune {
					if c == 'u' || c == 'U' {
						out.WriteRune(rune(n))
					} else {
						out.WriteByte(byte(n))
					}
					i = end - 1
					continue
				}
			case '\'':
				out.WriteByte('\'') // a quote in the text is two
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
 CASE WHEN c."notnull" OR c.pk THEN 'NO' ELSE 'YES' END is_nullable, replace(replace(lower(c.type), ' text', ''), ' real', '') data_type, replace(replace(lower(c.type), ' text', ''), ' real', '') udt_name
 FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type IN ('table', 'view') AND m.name NOT GLOB 'sqlite_*')`,
	"SCHEMATA": `(SELECT 'app' catalog_name, 'public' schema_name)`,
}
