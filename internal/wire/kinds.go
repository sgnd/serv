package wire

import (
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sgnd/serv/internal/sqldb"
)

// SQLite lets a column hold anything and tells of a value only whether it is
// a number or a text. What a Postgres client is told a column holds follows
// from the kind it was declared with.

// pgKind is a kind of Postgres.
type pgKind struct {
	keep   string // what sqldb.Keep calls it
	oid    uint32 // what a client is told
	column string // what a column of it is declared as, when SQLite would change such values else
}

// pgKinds are the kinds there are, by each of their names.
var pgKinds = func() map[string]pgKind {
	kinds := map[string]pgKind{}
	for names, kind := range map[string]pgKind{
		"BOOL BOOLEAN":             {"bool", oidBool, ""},
		"SMALLINT INT2":            {"int2", oidInt2, ""},
		"INT INTEGER INT4":         {"int4", oidInt4, ""},
		"BIGINT INT8 OID":          {"int8", oidInt8, ""},
		"REAL FLOAT4":              {"float8", oidFloat8, ""},
		"FLOAT FLOAT8 DOUBLE":      {"float8", oidFloat8, ""},
		"NUMERIC DECIMAL":          {"numeric", oidNumeric, "NUMERIC REAL"},
		"DATE":                     {"date", oidDate, "DATE TEXT"},
		"TIMESTAMP DATETIME":       {"timestamp", oidTimestamp, "TIMESTAMP TEXT"},
		"TIMESTAMPTZ":              {"timestamptz", oidTimestamptz, "TIMESTAMPTZ TEXT"},
		"BYTEA":                    {"bytea", oidBytes, "BYTEA TEXT"},
		"UUID":                     {"uuid", oidUUID, "UUID TEXT"},
		"JSON":                     {"json", oidJSON, "JSON TEXT"},
		"JSONB":                    {"json", oidJSONB, "JSONB TEXT"},
		"TEXT VARCHAR CHAR BPCHAR": {"text", oidText, ""},
		"CHARACTER NAME CITEXT":    {"text", oidText, "TEXT"},
	} {
		for _, name := range strings.Fields(names) {
			kinds[name] = kind
		}
	}
	return kinds
}()

// column is what a column was declared as.
type column struct {
	pgKind
	size, scale int // how many signs or digits; -1: not said
}

// declaredAs reads what SQLite has as the kind of a column, in capitals.
func declaredAs(kind string) column {
	name, sizes, sized := strings.Cut(kind, "(")
	words := strings.Fields(name)
	if n := len(words); n > 1 && (words[n-1] == "TEXT" || words[n-1] == "REAL" || words[n-1] == "PRECISION" || words[n-1] == "VARYING") {
		words = words[:n-1]
	}
	c := column{pgKind: pgKinds[strings.Join(words, " ")], size: -1}
	if len(words) == 1 && words[0] == "INTEGER" {
		c.keep = "int8" // it may have been a BIGSERIAL, see counts
	}
	if sized && (c.keep == "text" || c.keep == "numeric") {
		size, scale, _ := strings.Cut(strings.TrimSuffix(strings.TrimSpace(sizes), ")"), ",")
		if n, err := strconv.ParseInt(strings.TrimSpace(size), 10, 32); err == nil && n >= 0 {
			c.size = int(n)
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(scale), 10, 32); err == nil {
			c.scale = int(n)
		}
	}
	return c
}

// declared is the kind a client is told for such a column; 0 when the values
// themselves tell.
func declared(kind string) uint32 {
	if oid := declaredAs(kind).oid; oid != oidText {
		return oid
	}
	return 0
}

// keeps is a value as the column keeps it: what is compared with the column,
// or put in it, is then written in the one way that all of it is.
func (c column) keeps(v any) (any, error) {
	given := v
	switch w := v.(type) {
	case nil:
		return nil, nil
	case json.Number:
		if n, err := strconv.ParseInt(w.String(), 10, 64); err == nil {
			v = n
		} else if v, err = w.Float64(); err != nil {
			return nil, pgErr("22003", "a number out of range: %s", w)
		}
	}
	if _, isText := v.(string); c.keep == "" || c.keep == "text" && !isText {
		return given, nil
	}
	if c.keep == "text" {
		if c.size >= 0 && utf8.RuneCountInString(strings.TrimRight(v.(string), " ")) > c.size {
			return nil, pgErr("22001", "value too long for type character varying(%d)", c.size)
		}
		return given, nil
	}
	kept, err := sqldb.Keep(c.keep, v, c.size, c.scale)
	if err != nil {
		return nil, pgErr("22P02", "%v", err)
	}
	switch w := kept.(type) {
	case int64:
		return json.Number(strconv.FormatInt(w, 10)), nil
	case float64:
		number := strconv.FormatFloat(w, 'g', -1, 64)
		if !strings.ContainsAny(number, ".e") {
			number += ".0"
		}
		return json.Number(number), nil
	}
	return kept, nil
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
		if digits, is := strings.CutSuffix(text, ".0"); is {
			text = digits // as Postgres writes it
		}
		return text, binary.BigEndian.AppendUint64(nil, math.Float64bits(f)), err == nil
	case oidNumeric:
		text = strings.TrimSuffix(text, ".0")
		bin, ok = pgNumeric(text)
		return text, bin, ok
	case oidDate, oidTimestamp, oidTimestamptz:
		kept, err := sqldb.Keep(map[uint32]string{oidDate: "date", oidTimestamp: "timestamp", oidTimestamptz: "timestamptz"}[kind], text, -1, 0)
		if isNumber || err != nil {
			return "", nil, false
		}
		text = kept.(string)
		at, _ := sqldb.ParseTime(text)
		since := at.Unix() - time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC).Unix()
		if kind == oidDate {
			return text, binary.BigEndian.AppendUint32(nil, uint32(int32(since/86400))), true // it is a whole number of days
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

// fits is fit for a statement, when the database can be asked.
func (p *Postgres) fits(st *pgStatement) (string, map[int]column, error) {
	if noRows(st.sql) || p.failed || p.s.Unpaid() != "" {
		return st.sql, nil, nil // why it is not run is told when it is
	}
	return p.fit(st.sql)
}

// kindOf is the kind parameter i is sent as: what the client says, what it
// was told, or that of the column it is for.
func (st *pgStatement) kindOf(i int, columns map[int]column) uint32 {
	if i < len(st.types) && st.types[i] != 0 {
		return st.types[i]
	}
	if i < len(st.kept) {
		return st.kept[i]
	}
	if oid := columns[i+1].oid; oid != oidText {
		return oid
	}
	return 0
}
