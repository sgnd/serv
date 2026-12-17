package wire

import (
	"encoding/json"
	"slices"
	"strconv"
	"strings"
)

// In Postgres '2025-01-02T03:04Z' beside a column of times is a time, and
// 't' beside one of truth values is true. SQLite compares and keeps what is
// written. So every value that is put in a column, or compared with one, is
// first written as the column keeps it.

// reader reads a statement that translate wrote.
type reader struct {
	raw  []piece // the whole statement
	in   []int   // where in it each of all is
	all  []piece // without the space
	ends []int   // where the bracket closes that opens here; 0: none does

	tables  map[string]string // by the name a statement uses for it: its name
	first   string            // the table that is written to, or read first
	derived bool              // it also reads what is no table: a name alone says nothing then
	kinds   map[string]map[string]column
}

func newReader(sql string) *reader {
	r := &reader{tables: map[string]string{}, raw: pieces(sql)}
	for i, p := range r.raw {
		if p.kind != ' ' {
			r.all, r.in = append(r.all, p), append(r.in, i)
		}
	}
	r.ends = make([]int, len(r.all))
	var open []int
	for i, p := range r.all {
		if p.kind == '(' {
			open = append(open, i)
		} else if n := len(open); p.kind == ')' && n > 0 {
			r.ends[open[n-1]], open = i, open[:n-1]
		}
	}
	return r
}

func (r *reader) at(i int) piece {
	if i >= 0 && i < len(r.all) {
		return r.all[i]
	}
	return piece{}
}

// name is the name at i, "" when there is none.
func (r *reader) name(i int) string {
	if p := r.at(i); p.kind == 'q' || p.kind == 'w' && !noName[p.upper] {
		return columnName(p.text)
	}
	return ""
}

// noName are words that stand where a name could.
var noName = func() map[string]bool {
	words := map[string]bool{}
	for w := range noFunction {
		words[w] = true
	}
	for _, w := range strings.Fields("INNER LEFT RIGHT FULL CROSS NATURAL OUTER GROUP ORDER UNION EXCEPT INTERSECT WINDOW NULL TRUE FALSE END INTO UPDATE DELETE INSERT DO NOTHING CONFLICT INDEXED WITH ASC DESC ISNULL NOTNULL MATCH REGEXP GLOB ESCAPE COLLATE FILTER OVER") {
		words[w] = true
	}
	return words
}()

// sources finds the tables of the statement.
func (r *reader) sources() {
	for i, p := range r.all {
		switch p.upper {
		case "WITH":
			r.derived = true
		case "INTO", "FROM", "JOIN", "UPDATE":
			for i++; ; i++ {
				if r.at(i).text == "(" {
					r.derived = true
					break
				}
				table := r.name(i)
				if table == "" {
					break
				}
				if r.first == "" {
					r.first = table
				}
				r.tables[table] = table
				if r.at(i+1).upper == "AS" {
					i++
				}
				if alias := r.name(i + 1); alias != "" {
					r.tables[alias] = table
					i++
				}
				if p.upper != "FROM" || r.at(i+1).text != "," {
					break
				}
				i++
			}
		}
	}
	if r.first != "" {
		r.tables["excluded"] = r.first
	}
}

// of is the column that is meant, when its kind is known.
func (r *reader) of(table, name string) (column, bool) {
	if table != "" {
		c, ok := r.kinds[r.tables[table]][name]
		return c, ok
	}
	if r.derived {
		return column{}, false
	}
	var found column
	known := false
	for _, columns := range r.kinds {
		if c, ok := columns[name]; ok {
			if known && found != c {
				return column{}, false
			}
			found, known = c, true
		}
	}
	return found, known
}

const arithmetic = "+-*/%|"

func (r *reader) sign(i int) bool {
	p := r.at(i)
	return p.text != "" && strings.Contains(arithmetic, p.text)
}

func (r *reader) compares(i int) bool {
	switch r.at(i).text {
	case "=", "<", ">", "!":
		return true
	}
	return false
}

// endingAt is the column whose name ends at i and is an operand of its own.
func (r *reader) endingAt(i int) (column, bool) {
	name, table := r.name(i), ""
	if name == "" {
		return column{}, false
	}
	if r.at(i-1).text == "." {
		if table = r.name(i - 2); table == "" {
			return column{}, false
		}
		i -= 2
	}
	if r.sign(i - 1) {
		return column{}, false
	}
	return r.of(table, name)
}

// startingAt is the column whose name begins at i and is an operand of its own.
func (r *reader) startingAt(i int) (column, bool) {
	name, table := r.name(i), ""
	if r.at(i+1).text == "." {
		table, name = name, r.name(i+2)
		i += 2
	}
	if name == "" || r.at(i+1).text == "(" || r.sign(i+1) {
		return column{}, false
	}
	return r.of(table, name)
}

// value is the end of the value that begins at i, when it is one that can be
// written in another way: a text, a number, a parameter, or a time that a
// function tells. 0 when it is none.
func (r *reader) value(i int) int {
	end := 0
	switch p := r.at(i); {
	case p.kind == 's' || p.kind == 'n':
		end = i
	case r.at(i+1).text == "(" && (p.text == "pg_now" || p.text == "pg_today" || p.text == "pg_shift" || p.text == "pg_trunc"):
		end = r.ends[i+1]
	}
	if end == 0 && i > 0 || r.sign(i-1) || r.sign(end+1) {
		return 0
	}
	return end
}

// fit writes the values of a statement as the columns they are for keep them.
// It returns what the parameters are for, by their number.
func (p *Postgres) fit(sql string) (string, map[int]column, error) {
	switch word, _ := firstWords(sql); word {
	case "SELECT", "INSERT", "UPDATE", "DELETE", "REPLACE", "WITH":
	default:
		return sql, nil, nil
	}
	r := newReader(sql)
	p.work += 25 * uint64(len(sql))
	if !slices.ContainsFunc(r.all, func(p piece) bool {
		return p.kind == 's' || p.kind == 'n' || strings.HasPrefix(p.text, "pg_") || p.text == "+" || p.text == "-"
	}) {
		return sql, nil, nil
	}
	r.sources()
	if err := p.kindsOf(r); err != nil {
		return "", nil, err
	}
	given := map[int]column{}
	changed := false
	use := func(i, end int, c column) error {
		one := &r.all[i]
		if one.kind == 'n' && one.text[0] == '?' {
			n, _ := strconv.Atoi(one.text[1:])
			if had, ok := given[n]; ok && had != c {
				c = column{} // for two kinds: as the client says it
			}
			given[n] = c
			return nil
		}
		if i != end {
			if c.keep == "date" || c.keep == "timestamp" || c.keep == "timestamptz" {
				one.front, r.all[end].after = "pg_cast('"+c.keep+"', "+one.front, r.all[end].after+")"
				changed = true
			}
			return nil
		}
		v := any(json.Number(one.text))
		if one.kind == 's' {
			v = strings.ReplaceAll(one.text[1:len(one.text)-1], "''", "'")
		} else if _, err := v.(json.Number).Float64(); err != nil {
			return nil // 0x10
		}
		kept, err := c.keeps(v)
		if err != nil || kept == v {
			return err
		}
		changed = true
		switch kept := kept.(type) {
		case string:
			one.text = "'" + strings.ReplaceAll(kept, "'", "''") + "'"
		case json.Number:
			one.text = kept.String()
		case bool:
			one.text = strconv.Itoa(int(b2u(kept)))
		}
		return nil
	}
	if err := r.inserted(use); err != nil {
		return "", nil, err
	}
	type list struct { // an IN (..) or a BETWEEN that is open
		column
		end int // the bracket that closes it; 0: of BETWEEN, up to its AND
	}
	var in, between list
	for i := range r.all {
		switch r.at(i).upper {
		case "IN":
			if r.at(i+1).text == "(" && r.at(i+2).upper != "SELECT" {
				before := i - 1
				if r.at(before).upper == "NOT" {
					before--
				}
				if c, ok := r.endingAt(before); ok {
					in = list{c, r.ends[i+1]}
				}
			}
		case "BETWEEN":
			before := i - 1
			if r.at(before).upper == "NOT" {
				before--
			}
			c, _ := r.endingAt(before)
			between = list{column: c}
			if end := r.value(i + 1); end > 0 && c.keep != "" && r.at(end+1).upper == "AND" {
				between.end = end + 1
			}
		case "LIMIT", "OFFSET":
			if r.at(i+1).kind == 'n' {
				if err := use(i+1, i+1, declaredAs("BIGINT")); err != nil {
					return "", nil, err
				}
			}
		}
		if r.times(i) {
			return "", nil, pgErr("0A000", "serv counts with a time only as time + interval '..' and date_trunc, extract or a cast; %s is a time", r.at(i).text)
		}
		end := r.value(i)
		if end == 0 && i > 0 || r.at(i).kind == 0 {
			continue
		}
		c, ok := column{}, false
		before, after := i-1, end+1
		for r.compares(before) {
			before--
		}
		for r.compares(after) {
			after++
		}
		switch {
		case before < i-1:
			c, ok = r.endingAt(before)
		case after > end+1:
			c, ok = r.startingAt(after)
		case i < in.end && (r.at(i-1).text == "(" || r.at(i-1).text == ",") && (r.at(end+1).text == ")" || r.at(end+1).text == ","):
			c, ok = in.column, true
		case r.at(i-1).upper == "BETWEEN", between.end > 0 && i == between.end+1:
			c, ok = between.column, between.keep != ""
		case r.at(i-1).upper == "FROM" && r.at(i-2).upper == "DISTINCT":
			at := i - 4
			if r.at(i-3).upper == "NOT" {
				at--
			}
			c, ok = r.endingAt(at)
		}
		if ok {
			if err := use(i, end, c); err != nil {
				return "", nil, err
			}
		}
	}
	if !changed {
		return sql, given, nil
	}
	for i, at := range r.in {
		r.raw[at] = r.all[i]
	}
	return written(r.raw), given, nil
}

// times reports whether a column of times at i is added to or taken from,
// which SQLite would do with the year alone.
func (r *reader) times(i int) bool {
	name := r.name(i)
	if name == "" || r.at(i+1).text == "(" || r.at(i+1).text == "." {
		return false
	}
	table, before := "", i-1
	if r.at(i-1).text == "." {
		table, before = r.name(i-2), i-3
	}
	count := func(i int) bool { t := r.at(i).text; return t == "+" || t == "-" && r.at(i+1).text != ">" }
	if !count(before) && !count(i+1) {
		return false
	}
	c, ok := r.of(table, name)
	return ok && (c.keep == "date" || c.keep == "timestamp" || c.keep == "timestamptz")
}

// inserted goes through the values of INSERT INTO table (columns) VALUES.
func (r *reader) inserted(use func(i, end int, c column) error) error {
	i := slices.IndexFunc(r.all, func(p piece) bool { return p.upper == "INTO" })
	if i < 0 || r.name(i+1) == "" {
		return nil
	}
	table := r.name(i + 1)
	if i += 2; r.at(i).upper == "AS" {
		i += 2
	}
	if r.at(i).text != "(" {
		return nil
	}
	var columns []string
	end := r.ends[i]
	for i++; i < end; i++ {
		if n := r.name(i); n != "" {
			columns = append(columns, n)
		}
	}
	if r.at(end+1).upper != "VALUES" {
		return nil
	}
	for i = end + 2; r.at(i).text == "(" && r.ends[i] > 0; i++ {
		last := r.ends[i]
		for place := 0; i < last; place++ {
			i++ // behind the bracket or the comma
			if stop := r.value(i); stop > 0 && (stop+1 == last || r.at(stop+1).text == ",") && place < len(columns) {
				if c, ok := r.of(table, columns[place]); ok || r.derived {
					if !ok {
						c = r.kinds[table][columns[place]]
					}
					if err := use(i, stop, c); err != nil {
						return err
					}
				}
			}
			for i < last && r.at(i).text != "," {
				if r.at(i).text == "(" && r.ends[i] > 0 {
					i = r.ends[i]
				}
				i++
			}
		}
		i = last + 1 // a comma, or the end
	}
	return nil
}

// kindsOf asks what the columns of the tables were declared as.
func (p *Postgres) kindsOf(r *reader) error {
	r.kinds = map[string]map[string]column{}
	if len(r.tables) == 0 {
		return nil
	}
	var names []string
	for _, table := range r.tables {
		if name := "'" + strings.ReplaceAll(table, "'", "''") + "'"; !slices.Contains(names, name) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	answer, err := p.query("SELECT lower(m.name), lower(c.name), upper(substr(c.type, 1, 64)) FROM sqlite_schema m, pragma_table_info(m.name) c WHERE m.type IN ('table', 'view') AND lower(m.name) IN ("+strings.Join(names, ", ")+")", nil)
	if err != nil {
		return err
	}
	res, err := pgRows(answer)
	if err != nil {
		return err
	}
	for _, row := range res.rows {
		table, _ := row[0].(string)
		name, _ := row[1].(string)
		kind, _ := row[2].(string)
		if r.kinds[table] == nil {
			r.kinds[table] = map[string]column{}
		}
		r.kinds[table][name] = declaredAs(kind)
	}
	for _, table := range r.tables {
		if r.kinds[table] == nil {
			r.derived = true // what it is, the database says
		}
	}
	return nil
}
