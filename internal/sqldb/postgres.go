package sqldb

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ncruces/go-sqlite3"
	sqlite3_wasm "github.com/ncruces/go-sqlite3-wasm/v6"
)

// Functions for what is written for Postgres and SQLite does in another way.
// Package wire puts them in the statements of Postgres clients; a table can
// hold them too, as a DEFAULT. A value that is none of its kind is an error
// that begins with NotOfKind.
//
//	pg_now() pg_today()         the time of the block
//	pg_cast(kind, value, n, s)  value as Postgres keeps one of this kind
//	pg_shift(time, sign, text)  a time and an interval; +d and -d: a date and days
//	pg_trunc(part, time)        date_trunc
//	pg_part(part, time)         extract
//	x MATCH y                   LIKE, where capitals count
//	x REGEXP y                  ILIKE

// NotOfKind begins the text of such an error.
const NotOfKind = "invalid input for type "

// spend counts work that was done in Go, in units of about 15 ns.
func spend(db *sqlite3.Conn, units int) {
	db.Limit(sqlite3_wasm.OpWork, -1-min(units, math.MaxInt32-1))
}

func postgres(db *sqlite3.Conn, now uint64) error {
	at := time.Unix(int64(min(now, 253402300799)), 0).UTC() // to the year 9999
	text := func(text string) sqlite3.ScalarFunction {
		return func(ctx sqlite3.Context, _ ...sqlite3.Value) { ctx.ResultText(text) }
	}
	const pure = sqlite3.DETERMINISTIC | sqlite3.INNOCUOUS
	counted := func(f func(ctx sqlite3.Context, arg ...sqlite3.Value) error) sqlite3.ScalarFunction {
		return func(ctx sqlite3.Context, arg ...sqlite3.Value) {
			size := 0
			for _, a := range arg {
				if t := a.Type(); t == sqlite3.TEXT || t == sqlite3.BLOB {
					size += len(a.RawBlob())
				}
			}
			spend(db, 150+size)
			if err := f(ctx, arg...); err != nil {
				ctx.ResultError(err)
			}
		}
	}
	for _, f := range []struct {
		name string
		args int
		flag sqlite3.FunctionFlag
		run  sqlite3.ScalarFunction
	}{
		{"pg_now", 0, sqlite3.INNOCUOUS, text(Time(at, "timestamptz"))},
		{"pg_today", 0, sqlite3.INNOCUOUS, text(Time(at, "date"))},
		{"pg_cast", 2, pure, counted(pgCast)},
		{"pg_cast", 3, pure, counted(pgCast)},
		{"pg_cast", 4, pure, counted(pgCast)},
		{"pg_shift", 3, pure, counted(pgShift)},
		{"pg_trunc", 2, pure, counted(pgTrunc)},
		{"pg_part", 2, pure, counted(pgPart)},
		{"match", 2, pure, pgLike(db, false)},
		{"match", 3, pure, pgLike(db, false)},
		{"regexp", 2, pure, pgLike(db, true)},
		{"regexp", 3, pure, pgLike(db, true)},
	} {
		if err := db.CreateFunction(f.name, f.args, f.flag, f.run); err != nil {
			return err
		}
	}
	return nil
}

func notOfKind(kind, text string) error {
	if len(text) > 60 {
		text = strings.ToValidUTF8(text[:60], "") + ".."
	}
	return fmt.Errorf("%s%s: %q", NotOfKind, kind, text)
}

func pgCast(ctx sqlite3.Context, arg ...sqlite3.Value) error {
	var v any
	switch arg[1].Type() {
	case sqlite3.NULL:
		ctx.ResultNull()
		return nil
	case sqlite3.INTEGER:
		v = arg[1].Int64()
	case sqlite3.FLOAT:
		v = arg[1].Float()
	case sqlite3.BLOB:
		v = `\x` + hex.EncodeToString(arg[1].RawBlob())
	default:
		v = arg[1].Text()
	}
	size, scale := -1, 0
	if len(arg) > 2 {
		size = arg[2].Int()
	}
	if len(arg) > 3 {
		scale = arg[3].Int()
	}
	v, err := Keep(arg[0].Text(), v, size, scale)
	switch v := v.(type) {
	case bool:
		ctx.ResultBool(v)
	case int64:
		ctx.ResultInt64(v)
	case float64:
		ctx.ResultFloat(v)
	case string:
		ctx.ResultText(v)
	}
	return err
}

// Keep is a value (an int64, a float64, a string or a bool) as serv keeps one
// of this kind of Postgres: bool, int2, int4, int8, float8, numeric, date,
// timestamp, timestamptz, text, bytea, uuid or json. size is how many signs
// or digits there may be, -1 when that is not said, and scale how many of
// them are behind the point. A text that is too long is cut.
func Keep(kind string, v any, size, scale int) (any, error) {
	text, isText := v.(string)
	whole, isWhole := v.(int64)
	float, _ := v.(float64)
	switch w := v.(type) {
	case bool:
		text = strconv.FormatBool(w)
		if kind == "bool" {
			return w, nil
		} else if kind != "text" {
			whole, isWhole = 0, true
			if w {
				whole = 1
			}
		}
	case int64:
		text = strconv.FormatInt(w, 10)
	case float64:
		if text = strconv.FormatFloat(w, 'g', -1, 64); math.Abs(w) < 1e15 && math.Abs(w) >= 1e-4 || w == 0 {
			text = strconv.FormatFloat(w, 'f', -1, 64)
		}
	}
	switch kind {
	case "bool":
		if isWhole {
			return whole != 0, nil
		}
		if truth, ok := Bool(text); ok && isText {
			return truth, nil
		}
	case "int2", "int4", "int8":
		n, ok := whole, isWhole
		if isText {
			var err error
			n, err = strconv.ParseInt(strings.TrimSpace(text), 10, 64)
			ok = err == nil
		} else if !isWhole {
			f := math.RoundToEven(float)
			if ok = f >= -(1<<63) && f < 1<<63; ok {
				n = int64(f)
			}
		}
		bits := 8 * int(kind[3]-'0')
		if limit := int64(1)<<(bits-1) - 1; ok && n <= limit && n >= -limit-1 {
			return n, nil
		}
	case "float8":
		if f, err := strconv.ParseFloat(strings.TrimSpace(text), 64); err == nil && plain(text) && !math.IsInf(f, 0) && !math.IsNaN(f) {
			return f, nil
		}
	case "numeric":
		return decimal(text, size, scale)
	case "date", "timestamp", "timestamptz":
		if at, ok := ParseTime(text); ok && isText {
			if kind != "timestamptz" {
				at = wall(at)
			}
			return Time(at, kind), nil
		}
	case "text":
		if size >= 0 && utf8.RuneCountInString(text) > size {
			text = string([]rune(text)[:size])
		}
		return text, nil
	case "bytea":
		digits, is := strings.CutPrefix(text, `\x`)
		if !is {
			return `\x` + hex.EncodeToString([]byte(text)), nil
		}
		if bin, err := hex.DecodeString(digits); err == nil {
			return `\x` + hex.EncodeToString(bin), nil
		}
	case "uuid":
		bin, err := hex.DecodeString(strings.ReplaceAll(strings.Trim(strings.TrimSpace(text), "{}"), "-", ""))
		if err == nil && len(bin) == 16 {
			return fmt.Sprintf("%x-%x-%x-%x-%x", bin[:4], bin[4:6], bin[6:8], bin[8:10], bin[10:]), nil
		}
	case "json":
		if json.Valid([]byte(text)) {
			return text, nil
		}
	default:
		return nil, fmt.Errorf("there is no type %q", kind)
	}
	return nil, notOfKind(kind, text)
}

// plain reports whether a number is written with digits, a point and an e.
func plain(text string) bool { return !strings.ContainsAny(text, "xX_pP") }

// maxDigits is how many digits of a NUMERIC are kept: it is held as a float.
const maxDigits = 15

// decimal is a number with size digits, scale of them behind the point. One
// that would lose digits is refused. It is a float also when it is whole, or
// 5 / 2 would be 2.
func decimal(text string, size, scale int) (any, error) {
	said := text
	text = strings.TrimSpace(text)
	f, err := strconv.ParseFloat(text, 64)
	if err != nil || math.IsInf(f, 0) || math.IsNaN(f) || !plain(text) || len(text) > 400 {
		return nil, notOfKind("numeric", said)
	}
	if strings.ContainsAny(text, "eE") {
		text = strconv.FormatFloat(f, 'f', -1, 64)
	}
	sign := ""
	if strings.HasPrefix(text, "-") {
		sign = "-"
	}
	whole, part, _ := strings.Cut(strings.TrimLeft(text, "+-"), ".")
	whole = strings.TrimLeft(whole, "0")
	if size >= 0 {
		if scale < 0 || scale > 1000 {
			return nil, fmt.Errorf("NUMERIC scale %d is not from 0 to 1000", scale)
		}
		if len(part) > scale { // half away from zero
			up := part[scale] >= '5'
			digits := []byte("0" + whole + part[:scale])
			for i := len(digits) - 1; up && i >= 0; i-- {
				if up = digits[i] == '9'; up {
					digits[i] = '0'
				} else {
					digits[i]++
				}
			}
			at := len(digits) - scale
			whole, part = strings.TrimLeft(string(digits[:at]), "0"), string(digits[at:])
		}
		if len(whole) > size-scale {
			return nil, fmt.Errorf("numeric field overflow: at most %d digits, %d of them behind the point", size, scale)
		}
	}
	if digits := strings.Trim(whole+part, "0"); len(digits) > maxDigits {
		return nil, fmt.Errorf("serv keeps at most %d digits of a NUMERIC: %q", maxDigits, text)
	}
	if f, err = strconv.ParseFloat(sign+"0"+whole+"."+part+"0", 64); f == 0 {
		f = 0 // not -0
	}
	return f, err
}

// Bool reads a truth value as Postgres does.
func Bool(text string) (truth, ok bool) {
	switch strings.ToLower(strings.TrimSpace(text)) {
	case "t", "tr", "tru", "true", "y", "ye", "yes", "on", "1":
		return true, true
	case "f", "fa", "fal", "fals", "false", "n", "no", "of", "off", "0":
		return false, true
	}
	return false, false
}

// Time is a time as Postgres writes one of this kind: date, timestamp or
// timestamptz.
func Time(at time.Time, kind string) string {
	switch kind {
	case "date":
		return at.Format(time.DateOnly)
	case "timestamp":
		return at.Format("2006-01-02 15:04:05.999999")
	}
	return at.UTC().Format("2006-01-02 15:04:05.999999+00")
}

// wall is what the clock shows at that time, as a time without a zone.
func wall(at time.Time) time.Time {
	return time.Date(at.Year(), at.Month(), at.Day(), at.Hour(), at.Minute(), at.Second(), at.Nanosecond(), time.UTC)
}

// pgTimes are the ways a time is written that are understood, in this order.
var pgTimes = []string{
	"2006-01-02 15:04:05Z07:00", "2006-01-02 15:04:05Z0700", "2006-01-02 15:04:05Z07", "2006-01-02 15:04:05",
	"2006-01-02 15:04Z07:00", "2006-01-02 15:04Z0700", "2006-01-02 15:04Z07", "2006-01-02 15:04", "2006-01-02",
}

// ParseTime reads a time or a date, to the microsecond.
func ParseTime(text string) (at time.Time, ok bool) {
	text = strings.TrimSpace(text)
	if len(text) > 64 {
		return time.Time{}, false
	}
	if len(text) > 10 && (text[10] == 'T' || text[10] == 't') {
		text = text[:10] + " " + text[11:]
	}
	text = strings.TrimSuffix(text, " UTC")
	for _, layout := range pgTimes {
		if at, err := time.Parse(layout, text); err == nil && at.Year() > 0 && at.UTC().Year() > 0 && at.UTC().Year() < 10000 {
			return at.Round(time.Microsecond), true
		}
	}
	return time.Time{}, false
}

// kindOfTime is the kind a time was written as by Time.
func kindOfTime(text string) string {
	switch {
	case len(text) <= 10:
		return "date"
	case strings.HasSuffix(text, "+00"):
		return "timestamptz"
	}
	return "timestamp"
}

// interval reads "1 day 2 hours", "-3 months" or "01:30:00".
func interval(text string) (months, days int, rest time.Duration, ok bool) {
	words := strings.Fields(strings.ToLower(text))
	ago := len(words) > 1 && words[len(words)-1] == "ago"
	if ago {
		words = words[:len(words)-1]
	}
	if len(words) == 0 || len(words) > 20 {
		return 0, 0, 0, false
	}
	const most = 1e6 // of anything: longer than there are years
	for i := 0; i < len(words); i++ {
		w := words[i]
		if strings.Contains(w, ":") {
			sign := time.Duration(1)
			if strings.HasPrefix(w, "-") {
				sign, w = -1, w[1:]
			}
			parts := strings.Split(w, ":")
			if len(parts) == 2 {
				parts = append(parts, "0")
			}
			h, errH := strconv.ParseUint(parts[0], 10, 20)
			m, errM := strconv.ParseUint(parts[1], 10, 6)
			s, errS := strconv.ParseFloat(parts[min(2, len(parts)-1)], 64)
			if len(parts) != 3 || errH != nil || errM != nil || errS != nil || m > 59 || !(s >= 0 && s < 60) {
				return 0, 0, 0, false
			}
			rest += sign * (time.Duration(h)*time.Hour + time.Duration(m)*time.Minute + time.Duration(math.Round(s*1e6))*time.Microsecond)
			continue
		}
		end := strings.LastIndexAny(w, "0123456789.") + 1
		number, unit := w[:end], w[end:]
		if unit == "" {
			if i++; i < len(words) {
				unit = words[i]
			}
		}
		n, err := strconv.ParseFloat(number, 64)
		if err != nil || !(math.Abs(n) <= most) || strings.ContainsAny(number, "xXpP_") {
			return 0, 0, 0, false
		}
		whole := n == math.Trunc(n)
		switch strings.TrimSuffix(unit, "s") {
		case "year", "yr", "y":
			if n*12 != math.Trunc(n*12) {
				return 0, 0, 0, false
			}
			months += int(n * 12)
		case "month", "mon":
			if !whole {
				return 0, 0, 0, false
			}
			months += int(n)
		case "week", "w":
			days += int(n * 7)
			rest += time.Duration(math.Round((n*7-math.Trunc(n*7))*86400e6)) * time.Microsecond
		case "day", "d":
			days += int(n)
			rest += time.Duration(math.Round((n-math.Trunc(n))*86400e6)) * time.Microsecond
		case "hour", "hr", "h":
			rest += time.Duration(math.Round(n*3600e6)) * time.Microsecond
		case "minute", "min", "m":
			rest += time.Duration(math.Round(n*60e6)) * time.Microsecond
		case "second", "sec", "": // "s" is empty here
			if unit == "" {
				return 0, 0, 0, false
			}
			rest += time.Duration(math.Round(n*1e6)) * time.Microsecond
		case "millisecond", "msec":
			rest += time.Duration(math.Round(n*1e3)) * time.Microsecond
		default:
			return 0, 0, 0, false
		}
	}
	if ago {
		months, days, rest = -months, -days, -rest
	}
	return months, days, rest, true
}

func pgShift(ctx sqlite3.Context, arg ...sqlite3.Value) error {
	if arg[0].Type() == sqlite3.NULL || arg[2].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return nil
	}
	text := arg[0].Text()
	at, ok := ParseTime(text)
	if !ok || arg[0].Type() != sqlite3.TEXT {
		return notOfKind("timestamp", text)
	}
	sign, by := arg[1].Text(), arg[2].Text()
	if strings.HasSuffix(sign, "d") {
		by += " days"
	}
	months, days, rest, ok := interval(by)
	if !ok {
		return notOfKind("interval", by)
	}
	if strings.HasPrefix(sign, "-") {
		months, days, rest = -months, -days, -rest
	}
	if months != 0 { // the 31st of a shorter month is its last day
		day := at.Day()
		first := time.Date(at.Year(), at.Month()+time.Month(months), 1, at.Hour(), at.Minute(), at.Second(), at.Nanosecond(), at.Location())
		last := first.AddDate(0, 1, -1).Day()
		at = first.AddDate(0, 0, min(day, last)-1)
	}
	at = at.AddDate(0, 0, days).Add(rest)
	if y := at.UTC().Year(); y < 1 || y > 9999 {
		return fmt.Errorf("timestamp out of range")
	}
	kind := kindOfTime(text)
	if kind == "date" && !strings.HasSuffix(sign, "d") {
		kind = "timestamp"
	}
	ctx.ResultText(Time(at, kind))
	return nil
}

func pgTrunc(ctx sqlite3.Context, arg ...sqlite3.Value) error {
	if arg[0].Type() == sqlite3.NULL || arg[1].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return nil
	}
	text := arg[1].Text()
	at, ok := ParseTime(text)
	if !ok || arg[1].Type() != sqlite3.TEXT {
		return notOfKind("timestamp", text)
	}
	y, m, d := at.Date()
	h, mi, s, ns := at.Hour(), at.Minute(), at.Second(), at.Nanosecond()
	part := strings.ToLower(arg[0].Text())
	switch part {
	case "year":
		m, d, h, mi, s, ns = 1, 1, 0, 0, 0, 0
	case "quarter":
		m, d, h, mi, s, ns = (m-1)/3*3+1, 1, 0, 0, 0, 0
	case "month":
		d, h, mi, s, ns = 1, 0, 0, 0, 0
	case "week":
		d, h, mi, s, ns = d-(int(at.Weekday())+6)%7, 0, 0, 0, 0
	case "day":
		h, mi, s, ns = 0, 0, 0, 0
	case "hour":
		mi, s, ns = 0, 0, 0
	case "minute":
		s, ns = 0, 0
	case "second":
		ns = 0
	case "millisecond", "milliseconds":
		ns = ns / 1e6 * 1e6
	default:
		return fmt.Errorf("serv has no date_trunc to %q", part)
	}
	kind := kindOfTime(text)
	if kind == "date" {
		kind = "timestamptz" // as in Postgres
	}
	ctx.ResultText(Time(time.Date(y, m, d, h, mi, s, ns, at.Location()), kind))
	return nil
}

func pgPart(ctx sqlite3.Context, arg ...sqlite3.Value) error {
	if arg[1].Type() == sqlite3.NULL {
		ctx.ResultNull()
		return nil
	}
	text := arg[1].Text()
	at, ok := ParseTime(text)
	if !ok || arg[1].Type() != sqlite3.TEXT {
		return notOfKind("timestamp", text)
	}
	micro := at.Nanosecond() / 1000
	isoYear, isoWeek := at.ISOWeek()
	part := strings.ToLower(arg[0].Text())
	if part == "epoch" || part == "second" || part == "seconds" {
		n := int64(at.Second())
		if part == "epoch" {
			n = at.Unix()
		}
		if micro == 0 {
			ctx.ResultInt64(n)
		} else {
			ctx.ResultFloat(float64(n*1e6+int64(micro)) / 1e6)
		}
		return nil
	}
	n, known := map[string]int{
		"year": at.Year(), "month": int(at.Month()), "day": at.Day(), "hour": at.Hour(), "minute": at.Minute(), "quarter": (int(at.Month())-1)/3 + 1,
		"dow": int(at.Weekday()), "isodow": (int(at.Weekday())+6)%7 + 1, "doy": at.YearDay(), "week": isoWeek, "isoyear": isoYear,
		"microseconds": at.Second()*1e6 + micro,
	}[part]
	if !known {
		return fmt.Errorf("serv has no part %q of a time", part)
	}
	ctx.ResultInt(n)
	return nil
}

// pgLike is LIKE of Postgres: capitals count, and the sign behind a \ is
// meant itself. Its arguments are the pattern, the text and another sign for
// that. With fold it is ILIKE: capitals do not count.
func pgLike(db *sqlite3.Conn, fold bool) sqlite3.ScalarFunction {
	return func(ctx sqlite3.Context, arg ...sqlite3.Value) {
		for _, a := range arg {
			if a.Type() == sqlite3.NULL {
				ctx.ResultNull()
				return
			}
		}
		pattern, text, escape := arg[0].Text(), arg[1].Text(), `\`
		if len(arg) > 2 {
			escape = arg[2].Text()
		}
		if fold {
			pattern, text, escape = strings.ToLower(pattern), strings.ToLower(text), strings.ToLower(escape)
		}
		left, _, err := db.Status(sqlite3_wasm.OpWork, false)
		if err != nil || utf8.RuneCountInString(escape) > 1 {
			ctx.ResultError(fmt.Errorf("the sign for ESCAPE is one sign"))
			return
		}
		is, steps := like(pattern, text, escape, int(min(left, math.MaxInt32)))
		spend(db, 100+len(pattern)+len(text)+steps)
		ctx.ResultBool(is)
	}
}

// like matches with at most so many steps; when they are used up the answer
// does not matter.
func like(pattern, text, escape string, most int) (is bool, steps int) {
	back, from := -1, 0 // behind the last %, and what it took
	p, t := 0, 0
	for t < len(text) {
		if steps++; steps >= most {
			return false, steps
		}
		_, size := utf8.DecodeRuneInString(text[t:])
		if p < len(pattern) {
			if escape != "" && strings.HasPrefix(pattern[p:], escape) && p+len(escape) < len(pattern) {
				q := p + len(escape)
				_, width := utf8.DecodeRuneInString(pattern[q:])
				if pattern[q:q+width] == text[t:t+size] {
					p, t = q+width, t+size
					continue
				}
			} else if pattern[p] == '%' {
				p++
				back, from = p, t
				continue
			} else if _, width := utf8.DecodeRuneInString(pattern[p:]); pattern[p] == '_' || pattern[p:p+width] == text[t:t+size] {
				p, t = p+width, t+size
				continue
			}
		}
		if back < 0 {
			return false, steps
		}
		_, size = utf8.DecodeRuneInString(text[from:])
		from += size
		p, t = back, from
	}
	return strings.Trim(pattern[p:], "%") == "", steps
}
