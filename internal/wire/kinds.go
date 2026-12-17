package wire

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
)

// SQLite lets a column hold anything and tells of a value only whether it is
// a number or a text. What a Postgres client is told a column holds follows
// from the kind it was declared with.

// declared is the kind of Postgres for that of a column, in capitals as
// SQLite has it; 0 when the values themselves tell.
func declared(kind string) uint32 {
	name, _, _ := strings.Cut(kind, "(")
	switch strings.Join(strings.Fields(name), " ") {
	case "BOOL", "BOOLEAN":
		return oidBool
	case "SMALLINT", "INT2":
		return oidInt2
	case "INT", "INTEGER", "INT4":
		return oidInt4
	case "BIGINT", "INT8":
		return oidInt8
	case "REAL", "FLOAT", "FLOAT4", "FLOAT8", "DOUBLE", "DOUBLE PRECISION":
		return oidFloat8
	case "NUMERIC", "DECIMAL":
		return oidNumeric
	case "DATE":
		return oidDate
	case "TIMESTAMP", "DATETIME":
		return oidTimestamp
	case "TIMESTAMPTZ":
		return oidTimestamptz
	case "BYTEA":
		return oidBytes
	case "UUID":
		return oidUUID
	case "JSON":
		return oidJSON
	case "JSONB":
		return oidJSONB
	}
	return 0
}

// pgTimes are the ways a time is written that are understood, in this order.
var pgTimes = []string{
	"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05Z07", "2006-01-02 15:04:05",
	"2006-01-02 15:04Z07:00", "2006-01-02 15:04", "2006-01-02",
}

// pgTime reads a time or a date. ok is false when the text is none.
func pgTime(text string) (at time.Time, ok bool) {
	text = strings.TrimSpace(text)
	if len(text) > 10 && (text[10] == 'T' || text[10] == 't') {
		text = text[:10] + " " + text[11:]
	}
	for _, layout := range pgTimes {
		if at, err := time.Parse(layout, text); err == nil && at.Year() > 0 {
			return at, true
		}
	}
	return time.Time{}, false
}

// pgWritten is a time as Postgres writes one of this kind. One without a
// zone is the time on the clock of whoever wrote it.
func pgWritten(at time.Time, kind uint32) string {
	switch kind {
	case oidDate:
		return at.Format(time.DateOnly)
	case oidTimestamp:
		return at.Format("2006-01-02 15:04:05.999999")
	}
	return at.UTC().Format("2006-01-02 15:04:05.999999+00")
}

// pgValue is a value as one of this kind: its text, and its binary form when
// that is another. ok is false when it is none.
func pgValue(v any, kind uint32) (text string, bin []byte, ok bool) {
	number, isNumber := v.(json.Number)
	if text, ok = v.(string); !ok {
		if !isNumber {
			return "", nil, false
		}
		text = number.String()
	}
	switch kind {
	case oidBool:
		switch strings.ToLower(text) {
		case "1", "t", "true":
			return "t", []byte{1}, true
		case "0", "f", "false":
			return "f", []byte{0}, true
		}
		return "", nil, false
	case oidInt2, oidInt4, oidInt8:
		bits := map[uint32]int{oidInt2: 16, oidInt4: 32, oidInt8: 64}[kind]
		n, err := strconv.ParseInt(text, 10, bits)
		if err != nil {
			return "", nil, false
		}
		return text, binary.BigEndian.AppendUint64(nil, uint64(n))[8-bits/8:], true
	case oidFloat8:
		f, err := strconv.ParseFloat(text, 64)
		return text, binary.BigEndian.AppendUint64(nil, math.Float64bits(f)), err == nil
	case oidNumeric:
		bin, ok = pgNumeric(text)
		return text, bin, ok
	case oidDate, oidTimestamp, oidTimestamptz:
		at, ok := pgTime(text)
		if isNumber || !ok {
			return "", nil, false
		}
		text = pgWritten(at, kind)
		if kind == oidTimestamp { // the same numbers on the clock, without a zone
			at, _ = pgTime(text)
		}
		since := at.Unix() - time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
		if kind == oidDate {
			day, _ := pgTime(text)
			return text, binary.BigEndian.AppendUint32(nil, uint32(int32(day.Unix()/86400-10957))), true
		}
		return text, binary.BigEndian.AppendUint64(nil, uint64(since*1e6+int64(at.Nanosecond()/1000))), true
	case oidBytes: // kept as the text Postgres writes
		digits, is := strings.CutPrefix(text, `\x`)
		bin, err := hex.DecodeString(digits)
		return text, bin, is && err == nil
	case oidUUID:
		bin, err := hex.DecodeString(strings.ReplaceAll(text, "-", ""))
		return text, bin, err == nil && len(bin) == 16
	case oidJSON, oidJSONB:
		if !json.Valid([]byte(text)) {
			return "", nil, false
		}
		if kind == oidJSONB {
			return text, append([]byte{1}, text...), true
		}
		return text, nil, true
	}
	return text, nil, true
}

// pgNumeric is a decimal number in binary form: digits of 10,000.
func pgNumeric(text string) ([]byte, bool) {
	if f, err := strconv.ParseFloat(text, 64); err != nil || math.IsInf(f, 0) || math.IsNaN(f) || strings.ContainsAny(text, "xX_pP") {
		return nil, false
	} else if strings.ContainsAny(text, "eE") {
		text = strconv.FormatFloat(f, 'f', -1, 64)
	}
	sign := uint16(0)
	if text[0] == '-' {
		sign = 0x4000
	}
	whole, part, _ := strings.Cut(strings.TrimLeft(text, "+-"), ".")
	if len(whole)+len(part) > 1000 {
		return nil, false
	}
	scale := len(part)
	whole = strings.Repeat("0", (4-len(whole)%4)%4) + whole
	part += strings.Repeat("0", (4-len(part)%4)%4)
	var digits []uint16
	for all := whole + part; len(all) > 0; all = all[4:] {
		d, _ := strconv.Atoi(all[:4])
		digits = append(digits, uint16(d))
	}
	weight := len(whole)/4 - 1
	for len(digits) > 0 && digits[0] == 0 {
		digits, weight = digits[1:], weight-1
	}
	for len(digits) > 0 && digits[len(digits)-1] == 0 {
		digits = digits[:len(digits)-1]
	}
	if len(digits) == 0 {
		weight, sign = 0, 0
	}
	var b []byte
	for _, v := range append([]uint16{uint16(len(digits)), uint16(int16(weight)), sign, uint16(scale)}, digits...) {
		b = binary.BigEndian.AppendUint16(b, v)
	}
	return b, true
}

// pgDecimal reads that form.
func pgDecimal(b []byte) (string, bool) {
	if len(b) < 8 || len(b)%2 != 0 {
		return "", false
	}
	u16 := func(i int) int { return int(binary.BigEndian.Uint16(b[2*i:])) }
	count, weight, sign, scale := u16(0), int(int16(u16(1))), u16(2), u16(3)
	if count != len(b)/2-4 || sign != 0 && sign != 0x4000 || weight > 250 || weight < -250 || scale > 1000 {
		return "", false
	}
	digit := func(place int) string { // the one that counts 10,000 to the power place
		if i := weight - place; i >= 0 && i < count {
			return strconv.Itoa(10000 + u16(4+i))[1:]
		}
		return "0000"
	}
	whole, part := "", ""
	for place := max(weight, 0); place >= 0; place-- {
		whole += digit(place)
	}
	for place := -1; len(part) < scale; place-- {
		part += digit(place)
	}
	if whole = strings.TrimLeft(whole, "0"); whole == "" {
		whole = "0"
	}
	if scale > 0 {
		whole += "." + part[:scale]
	}
	if sign != 0 {
		whole = "-" + whole
	}
	return whole, true
}

// are reports whether the values of column i are all of this kind.
func are(rows [][]any, i int, kind uint32) bool {
	for _, row := range rows {
		if i < len(row) && row[i] != nil {
			if _, _, ok := pgValue(row[i], kind); !ok {
				return false
			}
		}
	}
	return true
}

// wanted finds which column each parameter of a statement is for: by its
// place in INSERT, and where a column is compared with it or set to it. It
// looks at one table, the first. A count after LIMIT or OFFSET has no name.
func wanted(sql string) (table string, columns map[int]string) {
	var all []piece
	for _, p := range pieces(sql) {
		if p.kind != ' ' {
			all = append(all, p)
		}
	}
	at := func(i int) piece {
		if i >= 0 && i < len(all) {
			return all[i]
		}
		return piece{}
	}
	name := func(p piece) string {
		if p.kind == 'w' || p.kind == 'q' {
			return columnName(p.text)
		}
		return ""
	}
	parameter := func(i int) int {
		if p := at(i); p.kind == 'n' && p.text[0] == '?' {
			n, _ := strconv.Atoi(p.text[1:])
			return n
		}
		return 0
	}
	columns = map[int]string{}
	alias, i := "", 0
	for ; i < len(all) && table == ""; i++ {
		if w := all[i].upper; w == "INTO" || w == "FROM" || w == "UPDATE" {
			table = name(at(i + 1))
		}
	}
	if next := at(i + 1); next.upper == "AS" {
		alias = name(at(i + 2))
	} else {
		alias = name(next)
	}
	if i++; table != "" && at(i).text == "(" { // the columns of INSERT
		var list []string
		for i++; i < len(all) && all[i].text != ")"; i++ {
			if n := name(all[i]); n != "" {
				list = append(list, n)
			}
		}
		for deep, place := 0, 0; i < len(all) && at(i).upper != "RETURNING" && at(i).upper != "ON" && at(i).upper != "SELECT"; i++ {
			switch all[i].text {
			case "(":
				if deep++; deep == 1 {
					place = 0
				}
			case ")":
				deep = max(deep-1, 0)
			case ",":
				if deep == 1 {
					place++
				}
			default:
				if n := parameter(i); n > 0 && deep == 1 && place < len(list) && (at(i-1).text == "(" || at(i-1).text == ",") && (at(i+1).text == ")" || at(i+1).text == ",") {
					columns[n] = list[place]
				}
			}
		}
	}
	inList := "" // of which column it is the list
	for i := range all {
		if inList != "" && all[i].text == ")" {
			inList = ""
		}
		n := parameter(i)
		if n == 0 {
			if all[i].text == "(" && at(i-1).upper == "IN" {
				if inList = name(at(i - 2)); at(i-2).upper == "NOT" {
					inList = name(at(i - 3))
				}
			}
			continue
		}
		j := i - 1
		for k := at(j).text; k == "=" || k == "<" || k == ">" || k == "!"; k = at(j).text {
			j--
		}
		of := name(at(j))
		switch {
		case inList != "":
			columns[n] = inList
		case j == i-1 || of == "":
			if u := at(i - 1).upper; u == "LIMIT" || u == "OFFSET" {
				columns[n] = ""
			}
		case at(j-1).text != ".", name(at(j-2)) == table, name(at(j-2)) == alias:
			columns[n] = of
		}
	}
	return table, columns
}

// guess fills in the kinds of parameters the client did not name, from the
// columns they are for: a client then sends, and the database keeps, what the
// column should hold.
func (p *Postgres) guess(st *pgStatement) {
	if st.guessed || st.params == 0 {
		return
	}
	st.guessed, st.kept = true, make([]uint32, st.params)
	table, columns := wanted(st.sql)
	kinds := map[string]uint32{}
	if table != "" && len(columns) > 0 {
		answer, err := p.query("SELECT lower(name), upper(type) FROM pragma_table_info('"+strings.ReplaceAll(table, "'", "''")+"')", nil)
		if err != nil {
			return // of no use: it stays as the client says it
		}
		res, err := pgRows(answer)
		if err != nil {
			return
		}
		for _, row := range res.rows {
			name, _ := row[0].(string)
			kind, _ := row[1].(string)
			kinds[name] = declared(kind)
		}
	}
	for n, column := range columns {
		if n > st.params {
			continue
		}
		kind := kinds[column]
		if column == "" {
			kind = oidInt8
		}
		st.kept[n-1] = kind
	}
}

// kindOf is the kind of parameter i: what the client says, or the guess.
func (st *pgStatement) kindOf(i int) uint32 {
	if i < len(st.types) && st.types[i] != 0 {
		return st.types[i]
	}
	if i < len(st.kept) {
		return st.kept[i]
	}
	return 0
}

// keeps is an argument as the column it is for keeps it: times of one
// column are all written in one way, so that they can be compared.
func (st *pgStatement) keeps(i int, arg any) any {
	text, ok := arg.(string)
	if !ok || i >= len(st.kept) {
		return arg
	}
	if kind := st.kept[i]; kind == oidDate || kind == oidTimestamp || kind == oidTimestamptz {
		if at, ok := pgTime(text); ok {
			return pgWritten(at, kind)
		}
	}
	return arg
}
