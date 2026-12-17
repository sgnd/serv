package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// The Postgres protocol (version 3.0) in front of the SQL service, so that a
// Postgres client or driver can talk to it. It is the protocol only:
// the SQL is that of the SQL service (SQLite), not that of Postgres, and
// there are no catalogs and no passwords. For a client of a node there are
// no transactions over more than one statement either: a statement that only
// reads is answered from this node's copy; any other is written to the log,
// like a write over HTTP. A program inside an app has them: see
// transaction.go.

const (
	pgMaxMessage   = state.MaxValue // bytes of one message from a client
	pgMaxNamed     = 256            // prepared statements, and portals, of one connection
	pgMaxHeld      = 8              // portals of one connection that hold rows not fetched yet
	pgMaxParams    = 1000           // parameters of one statement
	pgVersion      = "17.0 (serv)"  // clients read the number in front
	pgSSLRequest   = 80877103       // "may we speak TLS?": no
	pgGSSRequest   = 80877104       // "may we speak GSS?": no
	pgCancel       = 80877102       // "stop that other connection": not here
	pgProtocol3    = 3 << 16        // version 3.0
	oidBool        = 16
	oidBytes       = 17
	oidInt8        = 20
	oidInt2        = 21
	oidInt4        = 23
	oidText        = 25
	oidOID         = 26
	oidFloat4      = 700
	oidFloat8      = 701
	oidVarchar     = 1043
	oidDate        = 1082
	oidTimestamp   = 1114
	oidTimestamptz = 1184
	oidNumeric     = 1700
	oidJSON        = 114
	oidUUID        = 2950
	oidJSONB       = 3802
	pgNoTx         = "serv has no transactions over more than one statement: every statement is committed as it runs"
)

// pgError is an error a client is told, with its SQLSTATE code.
type pgError struct {
	code, text string
}

func (e *pgError) Error() string { return e.text }

func pgErr(code, format string, args ...any) error {
	return &pgError{code, fmt.Sprintf(format, args...)}
}

// ErrPostgres ends the connection: the client did not speak the protocol.
var ErrPostgres = errors.New("not the Postgres protocol")

// pgStatement is a prepared statement: one statement of SQL, its "$1"
// already "?1".
type pgStatement struct {
	sql    string
	params int      // how many parameters it has
	types  []uint32 // what the client said they are; 0: not said

	kept []uint32 // what the client was told they are; nil: it did not ask
	told []uint32 // the kinds of the answer's columns the client was told
}

// pgPortal is a statement with its arguments, and its answer once it ran.
type pgPortal struct {
	stmt *pgStatement
	sql  string // the statement with its values as the columns keep them
	args []any
	ran  bool
	res  pgResult
	sent int // rows of res sent so far

	formats []uint16 // how the client wants the columns: 0 text, 1 binary; one for all, or one each
	typed   bool     // the client was told the kinds of the columns; else it takes all as text
}

// binary reports whether column i goes out in binary form. A client that
// was told "text" for every column is sent text, which is the same in both.
func (po *pgPortal) binary(i int) bool {
	if !po.typed || len(po.formats) == 0 {
		return false
	}
	return po.formats[min(i, len(po.formats)-1)] == 1
}

// pgResult is the answer to one statement: rows, or only a tag.
type pgResult struct {
	columns []string
	types   []uint32
	rows    [][]any
	size    uint64 // about how many bytes the rows hold
	tag     string
	notice  string // a warning to send before the tag
	isRows  bool
}

// Postgres is one connection of a Postgres client: what it remembers from
// one message to the next. Make one with NewPostgres.
type Postgres struct {
	s       Store  // set for every message
	out     Writer // where the answers to it go
	work    uint64 // what it took, see Answer
	greeted bool
	skip    bool // after an error, until the client sends Sync
	stmts   map[string]*pgStatement
	portals map[string]*pgPortal
	inTx    bool // after BEGIN
	wrote   int  // statements that wrote since BEGIN
	failed  bool // a statement failed since BEGIN
	tx      *transaction
	alone   bool   // tx was begun by serv: a message, or those up to Sync, are one
	size    uint64 // see Size

	waiting   *pgPortal // a portal whose Describe is answered by the next message
	columnsOf pgResult  // what is told of it when that is not its Execute
}

// NewPostgres is a connection that was just made.
func NewPostgres() *Postgres {
	return &Postgres{stmts: map[string]*pgStatement{}, portals: map[string]*pgPortal{}}
}

// Greeted reports whether the client has said what it is.
func (p *Postgres) Greeted() bool { return p.greeted }

// Answer answers the first whole message of sent. It returns how many bytes
// that took (0: it is not all there yet, and nothing was done), the work
// beside that of the Store in steps of a simple machine, and whether the
// connection ends after the answer.
func (p *Postgres) Answer(ctx context.Context, s Store, out Writer, sent []byte) (used int, work uint64, last bool) {
	p.s, p.out, p.work = s, out, 0
	used, last = p.answer(ctx, sent)
	if used > 0 {
		if p.alone && p.tx.changes == 0 { // it only read: there is nothing to keep together yet
			p.tx, p.alone = nil, false
		}
		p.size = p.measure()
		p.work += 4*uint64(used) + 100*uint64(len(p.stmts)+len(p.portals))
	}
	work = p.work
	p.s, p.out, p.work = nil, nil, 0
	return used, work, last
}

func (p *Postgres) answer(ctx context.Context, sent []byte) (used int, last bool) {
	if !p.greeted {
		if len(sent) < 8 {
			return 0, false
		}
		size, code := binary.BigEndian.Uint32(sent), binary.BigEndian.Uint32(sent[4:])
		if size < 8 || size > 10_000 {
			return len(sent), true
		}
		if uint64(len(sent)) < uint64(size) {
			return 0, false
		}
		last = !p.hello(code)
		return int(size), last
	}
	if len(sent) < 5 {
		return 0, false
	}
	size := binary.BigEndian.Uint32(sent[1:])
	if size < 4 || size-4 > pgMaxMessage {
		p.fail(&pgError{"08P01", fmt.Sprintf("%v: a message of %d bytes; the most is %d", ErrPostgres, size, pgMaxMessage)}, "FATAL")
		return len(sent), true
	}
	used = int(size) + 1
	if len(sent) < used {
		return 0, false
	}
	last = p.message(ctx, sent[0], sent[5:used])
	return used, last
}

// message answers one message. It reports whether the connection ends.
func (p *Postgres) message(ctx context.Context, kind byte, body []byte) (last bool) {
	if kind != 'E' {
		p.settle()
	}
	switch {
	case kind == 'X':
		return true
	case kind == 'Q':
		p.skip = false
		if p.together(true) { // what came before without a Sync
			p.simple(ctx, body)
		}
		if !p.inTx {
			clear(p.portals) // a portal lives as long as its transaction
		}
		p.ready()
	case kind == 'S':
		p.together(!p.skip)
		p.skip = false
		if !p.inTx {
			clear(p.portals)
		}
		p.ready()
	case kind == 'H', p.skip: // everything is sent at once anyway
	default:
		if err := p.extended(ctx, kind, body); err != nil {
			p.fail(err, "ERROR")
			p.skip = true
			p.together(false)
			return errors.Is(err, ErrPostgres)
		}
	}
	return false
}

// hello answers what a client sends first, and greets it. It reports false
// when the connection ends.
func (p *Postgres) hello(code uint32) bool {
	switch {
	case code == pgSSLRequest || code == pgGSSRequest:
		p.out.WriteByte('N')
		return true
	case code == pgCancel:
		return false
	case code>>16 != 3:
		p.fail(pgErr("0A000", "serv speaks version 3.0 of the Postgres protocol, not %d.%d", code>>16, code&0xffff), "FATAL")
		return false
	}
	if code != pgProtocol3 { // a newer 3.x: told that 3.0 is spoken, and the client goes on with it
		p.send('v', append(binary.BigEndian.AppendUint32(nil, pgProtocol3), 0, 0, 0, 0))
	}
	p.send('R', binary.BigEndian.AppendUint32(nil, 0)) // no password is asked: the address is a local one
	for _, kv := range [][2]string{
		{"server_version", pgVersion}, {"server_encoding", "UTF8"}, {"client_encoding", "UTF8"},
		{"DateStyle", "ISO, MDY"}, {"integer_datetimes", "on"}, {"standard_conforming_strings", "on"},
	} {
		p.send('S', append(append(append([]byte(kv[0]), 0), kv[1]...), 0))
	}
	p.send('K', make([]byte, 8)) // a key to cancel with; nothing can be cancelled here
	p.ready()
	p.greeted = true
	return true
}

func (p *Postgres) send(kind byte, body []byte) {
	p.out.WriteByte(kind)
	p.out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)))
	p.out.Write(body)
}

func (p *Postgres) ready() {
	status := byte('I')
	switch {
	case p.failed:
		status = 'E'
	case p.inTx:
		status = 'T'
	}
	p.send('Z', []byte{status})
}

// sqlStates are the errors of the SQL service that programs look for, and
// the code Postgres has for each.
var sqlStates = [][2]string{
	{sqldb.NotOfKind, "22P02"}, {"numeric field overflow", "22003"},
	{"UNIQUE constraint failed", "23505"}, {"NOT NULL constraint failed", "23502"}, {"FOREIGN KEY constraint failed", "23503"}, {"CHECK constraint failed", "23514"},
	{"no such table", "42P01"}, {"no such column", "42703"}, {"no such function", "42883"},
}

// fail tells the client an error. What is not a pgError is the SQL
// service's own.
func (p *Postgres) fail(err error, severity string) {
	code, text := "XX000", err.Error()
	text, _, _ = strings.Cut(text, "\n") // the SQL service says some errors twice
	var pe *pgError
	switch {
	case errors.As(err, &pe):
		code = pe.code
	case errors.Is(err, state.ErrSQL):
		code = "42601"
		for _, known := range sqlStates {
			if at := strings.Index(text, known[0]); at >= 0 {
				code, text = known[1], text[at:]
				break
			}
		}
	}
	if p.inTx && severity == "ERROR" {
		p.failed = true
	}
	p.note(severity, code, text, 'E')
}

func (p *Postgres) note(severity, code, text string, kind byte) {
	var b []byte
	for _, f := range [][2]string{{"S", severity}, {"V", severity}, {"C", code}, {"M", text}} {
		b = append(append(append(b, f[0]...), strings.ReplaceAll(f[1], "\x00", " ")...), 0)
	}
	p.send(kind, append(b, 0))
}

// forget is DEALLOCATE and DISCARD: the prepared statements of the
// connection, one or all. Portals made of them stay.
func (p *Postgres) forget(word, sql string) (pgResult, error) {
	words := strings.Fields(strings.TrimRight(lead(sql), "; \t\r\n"))
	if len(words) > 2 && strings.EqualFold(words[1], "PREPARE") {
		words = words[1:]
	}
	if len(words) != 2 {
		return pgResult{}, pgErr("42601", "%s names one statement, or ALL", word)
	}
	what := words[1]
	if strings.EqualFold(what, "ALL") {
		for name := range p.stmts {
			if name != "" {
				delete(p.stmts, name)
			}
		}
		return pgResult{tag: word + " ALL"}, nil
	}
	if word == "DISCARD" { // PLANS, SEQUENCES, TEMP: nothing of these is kept here
		return pgResult{tag: "DISCARD " + strings.ToUpper(what)}, nil
	}
	if quoted, ok := strings.CutPrefix(what, `"`); ok {
		what = strings.ReplaceAll(strings.TrimSuffix(quoted, `"`), `""`, `"`)
	} else {
		what = strings.ToLower(what)
	}
	if _, ok := p.stmts[what]; !ok {
		return pgResult{}, pgErr("26000", "prepared statement %q does not exist", what)
	}
	delete(p.stmts, what)
	return pgResult{tag: word}, nil
}

// simple answers a simple query: statements divided by ";".
func (p *Postgres) simple(ctx context.Context, body []byte) {
	text, ok := bytes.CutSuffix(body, []byte{0})
	if !ok {
		p.fail(pgErr("08P01", "a query without its end"), "ERROR")
		return
	}
	p.work += 60 * uint64(len(text))
	statements, err := splitSQL(string(text))
	if err != nil {
		p.fail(err, "ERROR")
		return
	}
	well := false
	defer func() { p.together(well) }()
	if len(statements) == 0 {
		p.send('I', nil)
		return
	}
	for _, s := range statements {
		if s.params > 0 {
			p.fail(pgErr("08P01", "a simple query has no parameters; $%d has no value", s.params), "ERROR")
			return
		}
		sql, _, err := p.fits(&pgStatement{sql: s.sql})
		res := pgResult{}
		if err == nil {
			res, err = p.run(ctx, sql, nil)
		}
		if err != nil {
			p.fail(err, "ERROR")
			return
		}
		if res.isRows {
			p.describe(res, &pgPortal{})
			for _, row := range res.rows {
				p.row(row, res.types, &pgPortal{})
			}
		}
		p.done(res)
	}
	well = true
}

func (p *Postgres) done(res pgResult) {
	if res.notice != "" {
		p.note("WARNING", "0A000", res.notice, 'N')
	}
	p.send('C', append([]byte(res.tag), 0))
}

// describe sends the names and kinds of the columns of res, in the form
// the portal sends them.
func (p *Postgres) describe(res pgResult, po *pgPortal) {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(res.columns)))
	for i, name := range res.columns {
		b = append(append(b, strings.ReplaceAll(name, "\x00", " ")...), 0)
		b = binary.BigEndian.AppendUint32(b, 0) // no table
		b = binary.BigEndian.AppendUint16(b, 0) // no column of a table
		b = binary.BigEndian.AppendUint32(b, res.types[i])
		b = binary.BigEndian.AppendUint16(b, 0xffff) // size: varies
		b = binary.BigEndian.AppendUint32(b, 0xffffffff)
		b = binary.BigEndian.AppendUint16(b, uint16(b2u(po.binary(i))))
	}
	p.send('T', b)
}

func b2u(b bool) uint32 {
	if b {
		return 1
	}
	return 0
}

func (p *Postgres) row(row []any, types []uint32, po *pgPortal) {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(row)))
	for i, v := range row {
		var text string
		switch v := v.(type) {
		case nil:
			b = binary.BigEndian.AppendUint32(b, 0xffffffff) // NULL
			continue
		case json.Number:
			text = v.String()
		case string:
			text = v
		default:
			text = fmt.Sprint(v)
		}
		if types[i] != oidText {
			said, bin, _ := pgValue(v, types[i]) // it is one: that was looked at
			if text = said; po.binary(i) && bin != nil {
				text = string(bin)
			}
		}
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(text))), text...)
	}
	p.send('D', b)
}

// run runs one statement with its arguments.
func (p *Postgres) run(ctx context.Context, sql string, args []any) (pgResult, error) {
	p.work += 500 + uint64(len(sql))
	word, second := firstWords(sql)
	if p.failed && word != "ROLLBACK" && word != "ABORT" && word != "COMMIT" && word != "END" {
		return pgResult{}, pgErr("25P02", "a statement failed after BEGIN; send ROLLBACK first")
	}
	switch word {
	case "":
		return pgResult{}, pgErr("42601", "no statement")
	case "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE":
		return p.transact(sql)
	case "DISCARD", "DEALLOCATE":
		return p.forget(word, sql)
	case "SET", "RESET":
		return pgResult{tag: word}, nil // of the connection: nothing of it is kept here
	case "SHOW":
		return pgShow(sql)
	case "COMMENT":
		return pgResult{tag: word}, nil
	case "CREATE", "DROP", "ALTER":
		if notice := notHere[second]; notice != "" {
			return pgResult{tag: word + " " + second, notice: notice}, nil
		}
	}
	if why := p.s.Unpaid(); why != "" {
		return pgResult{}, pgErr("53400", "%s", why)
	}
	raw := []byte(nil)
	if len(args) > 0 {
		var err error
		if raw, err = json.Marshal(args); err != nil {
			return pgResult{}, pgErr("22023", "the arguments cannot be passed on: %v", err)
		}
	}
	answer, err := p.query(sql, raw)
	switch {
	case err == nil:
		return pgRows(answer)
	case !errors.Is(err, sqldb.ErrWrites):
		return pgResult{}, err
	}
	// It writes: it goes to the log, and every node runs it.
	if len(sql)+len(raw) > state.MaxValue-64 {
		return pgResult{}, pgErr("54000", "a statement that writes, with its arguments, is at most %d bytes", state.MaxValue-64)
	}
	out, err := p.exec(ctx, sql, raw)
	if err != nil {
		if errors.Is(err, state.ErrSQL) {
			return pgResult{}, err
		}
		return pgResult{}, pgErr("58000", "the write failed: %v", err)
	}
	if p.inTx {
		p.wrote++
	}
	var done struct {
		Changes int64    `json:"changes"`
		Columns []string `json:"columns"`
	}
	if err := json.Unmarshal(out, &done); err != nil {
		return pgResult{}, pgErr("XX000", "the answer of the SQL service is not understood: %v", err)
	}
	res := pgResult{}
	if len(done.Columns) > 0 {
		if res, err = pgRows(out); err != nil {
			return pgResult{}, err
		}
	}
	switch word {
	case "INSERT", "REPLACE":
		res.tag = "INSERT 0 " + strconv.FormatInt(done.Changes, 10)
	case "UPDATE", "DELETE":
		res.tag = word + " " + strconv.FormatInt(done.Changes, 10)
	case "CREATE", "DROP", "ALTER":
		res.tag = word + " " + second
	default:
		res.tag = word
	}
	return res, nil
}

// kept is the warning for a client that ends a transaction it thinks is
// undone: what its statements wrote stays.
func (p *Postgres) kept() string {
	if p.wrote == 0 || p.tx != nil {
		return ""
	}
	return fmt.Sprintf("%d statements since BEGIN wrote and stay written: %s", p.wrote, pgNoTx)
}

// pgShow answers SHOW for what a client asks at the start.
func pgShow(sql string) (pgResult, error) {
	fields := strings.Fields(strings.TrimRight(lead(sql), "; \t\r\n"))
	name := strings.ToLower(strings.Join(fields[min(1, len(fields)):], " "))
	value, ok := map[string]string{
		"server_version": pgVersion, "server_encoding": "UTF8", "client_encoding": "UTF8",
		"standard_conforming_strings": "on", "datestyle": "ISO, MDY", "integer_datetimes": "on",
		"transaction isolation level": "serializable", "transaction_isolation": "serializable",
	}[name]
	if !ok {
		return pgResult{}, pgErr("42704", "serv has no setting %q", name)
	}
	return pgResult{columns: []string{name}, types: []uint32{oidText}, rows: [][]any{{value}}, tag: "SHOW", isRows: true}, nil
}

// pgRows turns the JSON answer of the SQL service into rows. A column of
// whole numbers is int8, one of numbers float8, any other text.
func pgRows(answer []byte) (pgResult, error) {
	var a struct {
		Columns []string `json:"columns"`
		Types   []string `json:"types"`
		Rows    [][]any  `json:"rows"`
	}
	dec := json.NewDecoder(bytes.NewReader(answer))
	dec.UseNumber()
	if err := dec.Decode(&a); err != nil {
		return pgResult{}, pgErr("XX000", "the answer of the SQL service is not understood: %v", err)
	}
	if len(a.Columns) > math.MaxUint16 {
		return pgResult{}, pgErr("54011", "more columns than the protocol can carry")
	}
	res := pgResult{columns: a.Columns, rows: a.Rows, types: make([]uint32, len(a.Columns)), isRows: true}
	for i := range res.types {
		if i < len(a.Types) {
			if said := declared(a.Types[i]); said != 0 && are(a.Rows, i, said) {
				res.types[i] = said
				continue
			}
		}
		kind := uint32(0)
		for _, row := range a.Rows {
			if i >= len(row) || row[i] == nil {
				continue
			}
			n, isNumber := row[i].(json.Number)
			switch {
			case !isNumber:
				kind = oidText
			case kind == oidText:
			case !wholeNumber(n):
				kind = oidFloat8
			case kind == 0:
				kind = oidInt8
			}
			if kind == oidText {
				break
			}
		}
		if kind == 0 {
			kind = oidText
		}
		res.types[i] = kind
	}
	for _, row := range a.Rows {
		res.size += 24 + 32*uint64(len(row)) // as it is held here: a list, and in it each value
	}
	res.size += uint64(len(answer))
	res.tag = "SELECT " + strconv.Itoa(len(a.Rows))
	return res, nil
}

// wholeNumber reports whether n is a number an int8 holds.
func wholeNumber(n json.Number) bool {
	_, err := strconv.ParseInt(n.String(), 10, 64)
	return err == nil
}

// lead is sql without the space and the comments in front of it.
func lead(sql string) string {
	for {
		sql = strings.TrimLeft(sql, " \t\r\n\f\v")
		switch {
		case strings.HasPrefix(sql, "--"):
			_, sql, _ = strings.Cut(sql, "\n")
		case strings.HasPrefix(sql, "/*"):
			_, sql, _ = strings.Cut(sql[2:], "*/")
		default:
			return sql
		}
	}
}

// extended answers one message of the extended protocol: a statement is
// parsed, bound to arguments, described and executed in steps.
func (p *Postgres) extended(ctx context.Context, kind byte, body []byte) error {
	r := &pgReader{b: body}
	switch kind {
	case 'P': // Parse
		name, text := r.text(), r.text()
		types := make([]uint32, min(int(r.u16()), pgMaxParams+1))
		for i := range types {
			types[i] = r.u32()
		}
		if r.bad {
			return pgErr("08P01", "a Parse message that is cut short")
		}
		p.work += 60 * uint64(len(text))
		statements, err := splitSQL(text)
		if err != nil {
			return err
		}
		if len(statements) > 1 {
			return pgErr("42601", "a prepared statement is one statement")
		}
		st := &pgStatement{types: types}
		if len(statements) == 1 {
			st.sql, st.params = statements[0].sql, statements[0].params
		}
		if len(types) > st.params {
			return pgErr("08P01", "%d kinds of parameters for a statement with %d", len(types), st.params)
		}
		if _, taken := p.stmts[name]; taken && name != "" {
			return pgErr("42P05", "prepared statement %q already exists", name)
		}
		if _, taken := p.stmts[name]; !taken && len(p.stmts) >= pgMaxNamed {
			return pgErr("53000", "at most %d prepared statements on one connection", pgMaxNamed)
		}
		p.stmts[name] = st
		p.send('1', nil)
	case 'B': // Bind
		portal, name := r.text(), r.text()
		formats := make([]uint16, min(int(r.u16()), pgMaxParams+1))
		for i := range formats {
			formats[i] = r.u16()
		}
		st := p.stmts[name]
		if st == nil {
			return pgErr("26000", "prepared statement %q does not exist", name)
		}
		count := int(r.u16())
		if count != st.params || (len(formats) > 1 && len(formats) != count) {
			return pgErr("08P01", "the statement has %d parameters, %d were bound", st.params, count)
		}
		sql, columns, err := p.fits(st)
		if err != nil {
			return err
		}
		args := make([]any, count)
		for i := range args {
			size := r.u32()
			format := uint16(0)
			switch {
			case len(formats) == 1:
				format = formats[0]
			case len(formats) > 1:
				format = formats[i]
			}
			if format > 1 {
				return pgErr("08P01", "parameter $%d is in a form that is not known", i+1)
			}
			if size == 0xffffffff {
				continue // NULL
			}
			kind := st.kindOf(i, columns)
			value := r.bytes(size)
			if r.bad {
				return pgErr("08P01", "a Bind message that is cut short")
			}
			text := string(value)
			if format == 1 {
				if text, err = pgBinary(value, kind, i+1); err != nil {
					return err
				}
			}
			if args[i], err = pgArgument(text, kind, i+1); err != nil {
				return err
			}
			if args[i], err = columns[i+1].keeps(args[i]); err != nil {
				return err
			}
		}
		wants := make([]uint16, r.u16())
		for i := range wants {
			if wants[i] = r.u16(); wants[i] > 1 {
				return pgErr("08P01", "an answer was asked for in a form that is not known")
			}
		}
		if r.bad {
			return pgErr("08P01", "a Bind message that is cut short")
		}
		if _, taken := p.portals[portal]; !taken && len(p.portals) >= pgMaxNamed {
			return pgErr("53000", "at most %d portals on one connection", pgMaxNamed)
		}
		p.portals[portal] = &pgPortal{stmt: st, sql: sql, args: args, formats: wants}
		p.send('2', nil)
	case 'D': // Describe
		what, name := r.byte(), r.text()
		if r.bad {
			return pgErr("08P01", "a Describe message that is cut short")
		}
		if what == 'S' {
			st := p.stmts[name]
			if st == nil {
				return pgErr("26000", "prepared statement %q does not exist", name)
			}
			_, columns, err := p.fits(st)
			if err != nil {
				return err
			}
			kinds := make([]uint32, st.params)
			for i := range kinds {
				kinds[i] = st.kindOf(i, columns)
			}
			st.kept = kinds
			b := binary.BigEndian.AppendUint16(nil, uint16(st.params))
			for _, kind := range kinds {
				b = binary.BigEndian.AppendUint32(b, kind) // 0: a driver then sends the kind its own value has
			}
			p.send('t', b)
			// The statement is not run for this: its columns are told as
			// they were declared, and its rows have to be so.
			res, err := p.columns(st)
			if err != nil {
				return err
			}
			if !res.isRows {
				p.send('n', nil)
				return nil
			}
			st.told = res.types
			p.describe(res, &pgPortal{})
			return nil
		}
		po := p.portals[name]
		if po == nil {
			return pgErr("34000", "portal %q does not exist", name)
		}
		if !po.ran {
			res, err := p.peek(po.sql, po.args)
			if err != nil {
				return err
			}
			if !res.isRows { // a statement that writes is not run to describe it
				named, err := p.columns(po.stmt)
				if err != nil {
					return err
				}
				if !named.isRows {
					p.send('n', nil)
					return nil
				}
				// It has a RETURNING. The kinds of its columns are known when
				// it has run; a client mostly asks for that in the next
				// message, so the answer waits for it.
				p.waiting, p.columnsOf = po, named
				return nil
			}
			if err := p.room(po); err != nil {
				return err
			}
			// It only reads: it is run now, and Execute sends these rows.
			if word, _ := firstWords(po.stmt.sql); word != "SHOW" && p.failed {
				return pgErr("25P02", "a statement failed after BEGIN; send ROLLBACK first")
			}
			po.ran, po.res = true, res
		}
		if !po.res.isRows {
			p.send('n', nil)
			return nil
		}
		po.typed = true
		p.describe(po.res, po)
	case 'E': // Execute
		name := r.text()
		most := int(r.u32())
		if r.bad {
			p.settle()
			return pgErr("08P01", "an Execute message that is cut short")
		}
		po := p.portals[name]
		if po == nil {
			p.settle()
			return pgErr("34000", "portal %q does not exist", name)
		}
		if po != p.waiting {
			p.settle()
		}
		if err := p.execute(ctx, po); err != nil {
			p.waiting = nil // the error is the answer to both
			return err
		}
		if po == p.waiting {
			p.waiting, po.typed = nil, true
			p.describe(po.res, po)
		}
		if told := po.stmt.told; !po.typed && po.res.isRows && len(told) == len(po.res.types) && po.sent == 0 {
			for i, kind := range told {
				if len(po.formats) == 0 || po.formats[min(i, len(po.formats)-1)] == 0 {
					continue // as text it goes out as it is
				}
				if !are(po.res.rows, i, kind) {
					return pgErr("22P02", "the column %q holds something that is not of the kind it was declared with", po.res.columns[i])
				}
			}
			po.res.types, po.typed = told, true
		}
		if po.stmt.sql == "" {
			p.send('I', nil)
			return nil
		}
		for sent := 0; po.sent < len(po.res.rows); sent++ {
			if most > 0 && sent == most {
				p.send('s', nil) // more rows wait in the portal
				return nil
			}
			p.row(po.res.rows[po.sent], po.res.types, po)
			po.sent++
		}
		p.done(po.res)
		po.res.notice, po.res.rows, po.res.size, po.sent = "", nil, 0, 0 // sent: not held any longer
	case 'C': // Close
		what, name := r.byte(), r.text()
		if r.bad {
			return pgErr("08P01", "a Close message that is cut short")
		}
		if what == 'S' {
			delete(p.stmts, name)
		} else {
			delete(p.portals, name)
		}
		p.send('3', nil)
	case 'd', 'c', 'f': // data of COPY
		return pgErr("0A000", "serv has no COPY")
	default:
		return fmt.Errorf("%w: a message of kind %q", ErrPostgres, kind)
	}
	return nil
}

// settle answers a Describe that waits, when no Execute follows it: the
// columns are told as text.
func (p *Postgres) settle() {
	if p.waiting != nil {
		p.waiting = nil
		p.describe(p.columnsOf, &pgPortal{})
	}
}

// execute runs the statement of a portal, once.
func (p *Postgres) execute(ctx context.Context, po *pgPortal) error {
	if po.ran || po.stmt.sql == "" {
		return nil
	}
	if err := p.room(po); err != nil {
		return err
	}
	res, err := p.run(ctx, po.sql, po.args)
	if err != nil {
		return err
	}
	po.ran, po.res = true, res
	return nil
}

// room refuses one more portal that holds rows when the connection already
// has pgMaxHeld of them: an answer can be 4 MiB.
func (p *Postgres) room(po *pgPortal) error {
	held := 0
	for _, other := range p.portals {
		if other != po && len(other.res.rows) > 0 {
			held++
		}
	}
	if held >= pgMaxHeld {
		return pgErr("53000", "at most %d portals of one connection hold rows that were not fetched; fetch or close them first", pgMaxHeld)
	}
	return nil
}

// noRows reports whether a statement is one that the database never sees.
func noRows(sql string) bool {
	switch word, second := firstWords(sql); word {
	case "", "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE", "SET", "RESET", "DISCARD", "DEALLOCATE", "COMMENT":
		return true
	case "CREATE", "DROP", "ALTER":
		return notHere[second] != ""
	}
	return false
}

// notHere are things that are made in Postgres and that serv does not have,
// and what is told of them.
var notHere = map[string]string{
	"EXTENSION": "serv has no extensions; nothing was done",
	"SCHEMA":    "serv has one schema; nothing was done",
	"TYPE":      "serv has no types of one's own: a column of one holds any text; nothing was done",
}

// columns tells whether a statement answers with rows and names its
// columns, without running it: one that is no column of a table is told as
// text.
func (p *Postgres) columns(st *pgStatement) (pgResult, error) {
	if word, _ := firstWords(st.sql); word == "SHOW" {
		return pgShow(st.sql)
	}
	if noRows(st.sql) {
		return pgResult{}, nil
	}
	if why := p.s.Unpaid(); why != "" {
		return pgResult{}, pgErr("53400", "%s", why)
	}
	names, kinds, reads, err := p.named(st.sql)
	if err != nil || !reads && len(names) == 0 || len(names) > math.MaxUint16 {
		return pgResult{}, err
	}
	res := pgResult{columns: names, types: make([]uint32, len(names)), isRows: true}
	for i := range res.types {
		if res.types[i] = declared(kinds[i]); res.types[i] == 0 {
			res.types[i] = oidText
		}
	}
	return res, nil
}

// peek tells whether a statement answers with rows, and gives them,
// without writing anything: it runs it with args when it only reads.
func (p *Postgres) peek(sql string, args []any) (pgResult, error) {
	if word, _ := firstWords(sql); word == "SHOW" {
		return pgShow(sql)
	}
	if noRows(sql) {
		return pgResult{}, nil
	}
	if why := p.s.Unpaid(); why != "" {
		return pgResult{}, pgErr("53400", "%s", why)
	}
	raw := []byte(nil)
	if len(args) > 0 {
		var err error
		if raw, err = json.Marshal(args); err != nil {
			return pgResult{}, pgErr("22023", "the arguments cannot be passed on: %v", err)
		}
	}
	answer, err := p.query(sql, raw)
	switch {
	case errors.Is(err, sqldb.ErrWrites):
		return pgResult{}, nil
	case err != nil:
		return pgResult{}, err
	}
	return pgRows(answer)
}

// pgBinary is a parameter in binary form as the text of the same value.
func pgBinary(value []byte, kind uint32, index int) (string, error) {
	var n uint64
	for _, b := range value {
		n = n<<8 | uint64(b)
	}
	switch {
	case kind == oidText || kind == oidVarchar || kind == oidJSON:
		return string(value), nil
	case kind == oidJSONB && len(value) > 0 && value[0] == 1:
		return string(value[1:]), nil
	case kind == oidUUID && len(value) == 16:
		return fmt.Sprintf("%x-%x-%x-%x-%x", value[:4], value[4:6], value[6:8], value[8:10], value[10:]), nil
	case kind == oidBytes:
		return fmt.Sprintf(`\x%x`, value), nil
	case kind == oidNumeric:
		if text, ok := pgDecimal(value); ok {
			return text, nil
		}
	case kind == oidBool && len(value) == 1:
		return strconv.FormatBool(n != 0), nil
	case kind == oidInt2 && len(value) == 2:
		return strconv.Itoa(int(int16(n))), nil
	case kind == oidInt4 && len(value) == 4:
		return strconv.Itoa(int(int32(n))), nil
	case kind == oidInt8 && len(value) == 8, kind == oidOID && len(value) == 4:
		return strconv.FormatInt(int64(n), 10), nil
	case kind == oidFloat4 && len(value) == 4:
		return strconv.FormatFloat(float64(math.Float32frombits(uint32(n))), 'g', -1, 64), nil
	case kind == oidFloat8 && len(value) == 8:
		return strconv.FormatFloat(math.Float64frombits(n), 'g', -1, 64), nil
	}
	// Days, or microseconds, since the year 2000: as text, the way SQLite
	// and Postgres write them.
	epoch := time.Date(2000, 1, 1, 0, 0, 0, 0, time.UTC)
	switch {
	case kind == oidDate && len(value) == 4:
		at := epoch.AddDate(0, 0, int(int32(n)))
		if y := at.Year(); y < 1 || y > 9999 {
			return "", pgErr("22008", "parameter $%d is a date serv cannot hold", index)
		}
		return at.Format(time.DateOnly), nil
	case (kind == oidTimestamp || kind == oidTimestamptz) && len(value) == 8:
		us := int64(n)
		at := time.Unix(epoch.Unix()+us/1e6, us%1e6*1000).UTC()
		if y := at.Year(); y < 1 || y > 9999 {
			return "", pgErr("22008", "parameter $%d is a time serv cannot hold", index)
		}
		if kind == oidTimestamp {
			return at.Format("2006-01-02 15:04:05.999999"), nil
		}
		return at.Format("2006-01-02 15:04:05.999999+00"), nil
	}
	return "", pgErr("0A000", "parameter $%d is in the binary form of kind %d, which serv does not read; send it as text", index, kind)
}

// pgArgument is the value of a parameter sent as text: a number or a truth
// value when the client said it is one, text otherwise.
func pgArgument(text string, kind uint32, index int) (any, error) {
	switch kind {
	case oidBool:
		switch strings.ToLower(text) {
		case "t", "true", "1", "y", "yes", "on":
			return true, nil
		case "f", "false", "0", "n", "no", "off":
			return false, nil
		}
		return nil, pgErr("22P02", "parameter $%d is not true or false", index)
	case oidInt2, oidInt4, oidInt8, oidOID:
		n, err := strconv.ParseInt(strings.TrimSpace(text), 10, 64)
		if err != nil {
			return nil, pgErr("22P02", "parameter $%d is not a whole number", index)
		}
		return json.Number(strconv.FormatInt(n, 10)), nil
	case oidFloat4, oidFloat8, oidNumeric:
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, pgErr("22P02", "parameter $%d is not a number serv can hold", index)
		}
		number := strconv.FormatFloat(f, 'g', -1, 64)
		if !strings.ContainsAny(number, ".e") && (kind != oidNumeric || strings.Contains(text, ".")) {
			number += ".0" // else it is a whole number from here on, and 5/2 is 2
		}
		return json.Number(number), nil
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, pgErr("22021", "parameter $%d is not UTF-8 text", index)
	}
	// A parameter the client did not name the kind of stays text: a column
	// of numbers takes it as a number, as SQLite does with text.
	return text, nil
}

// pgReader takes the fields of a message apart. After a field that is not
// there, bad is set and every field is empty.
type pgReader struct {
	b   []byte
	bad bool
}

func (r *pgReader) bytes(n uint32) []byte {
	if r.bad || uint64(n) > uint64(len(r.b)) {
		r.bad, r.b = true, nil
		return nil
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *pgReader) byte() byte {
	if b := r.bytes(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

func (r *pgReader) u16() uint16 {
	if b := r.bytes(2); len(b) == 2 {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (r *pgReader) u32() uint32 {
	if b := r.bytes(4); len(b) == 4 {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

// text reads text that ends with a 0 byte.
func (r *pgReader) text() string {
	i := bytes.IndexByte(r.b, 0)
	if r.bad || i < 0 {
		r.bad, r.b = true, nil
		return ""
	}
	out := string(r.b[:i])
	r.b = r.b[i+1:]
	return out
}

// sqlStatement is one statement of a text of SQL.
type sqlStatement struct {
	sql    string // with "$1" as "?1"
	params int    // the highest parameter it names
}

// splitSQL divides text into its statements at every ";" that is not
// inside a quote or a comment, and turns the parameters of Postgres ("$1")
// into those of the SQL service ("?1"). What holds nothing but space and
// comments is no statement. A trigger holds statements of its own: as in
// SQLite it ends at "; END ;".
func splitSQL(text string) ([]sqlStatement, error) {
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, pgErr("22021", "the SQL is not UTF-8 text")
	}
	var (
		out          []sqlStatement
		cur          strings.Builder
		params       int
		content      bool     // something else than space and comments
		head         []string // the first three tokens of the statement
		last, before string   // its two newest tokens: a word in capitals, ";", or "." for anything else
		word         = -1     // where the word being read began
	)
	token := func(t string) {
		if len(head) < 3 {
			head = append(head, t)
		}
		before, last = last, t
	}
	flush := func(end int) { // the word being read is over
		if word >= 0 {
			token(strings.ToUpper(text[word:end]))
			word = -1
		}
	}
	trigger := func() bool {
		return len(head) >= 2 && head[0] == "CREATE" && (head[1] == "TRIGGER" ||
			len(head) == 3 && (head[1] == "TEMP" || head[1] == "TEMPORARY") && head[2] == "TRIGGER")
	}
	end := func() error {
		if sql := strings.TrimSpace(cur.String()); content && sql != "" { // some space is more than one byte
			sql, err := translate(sql)
			if err != nil {
				return err
			}
			out = append(out, sqlStatement{sql: sql, params: params})
		}
		cur.Reset()
		params, content, head, last, before = 0, false, nil, "", ""
		return nil
	}
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\'' || c == '"' || c == '`' || c == '[':
			flush(i)
			closer := c
			if c == '[' {
				closer = ']'
			}
			j := i + 1
			for j < len(text) {
				if text[j] == closer {
					if closer != ']' && j+1 < len(text) && text[j+1] == closer { // '' is a quote inside the quote
						j += 2
						continue
					}
					break
				}
				j++
			}
			if j >= len(text) {
				return nil, pgErr("42601", "a quote that opens with %c is not closed", c)
			}
			cur.WriteString(text[i : j+1])
			content = true
			token(".")
			i = j + 1
		case c == '-' && strings.HasPrefix(text[i:], "--"):
			flush(i)
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				j = len(text) - i
			}
			cur.WriteString(text[i : i+j])
			i += j
		case c == '/' && strings.HasPrefix(text[i:], "/*"):
			flush(i)
			j := strings.Index(text[i+2:], "*/")
			if j < 0 {
				return nil, pgErr("42601", "a comment that is not closed")
			}
			cur.WriteString(text[i : i+2+j+2])
			i += 2 + j + 2
		case c == ';':
			flush(i)
			if trigger() && !(last == "END" && before == ";") {
				cur.WriteByte(c)
				token(";")
			} else {
				if err := end(); err != nil {
					return nil, err
				}
			}
			i++
		case c == '$' && word < 0 && i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9' && (i == 0 || !identifier(text[i-1])):
			j := i + 1
			for j < len(text) && text[j] >= '0' && text[j] <= '9' {
				j++
			}
			n, err := strconv.Atoi(text[i+1 : j])
			if err != nil || n < 1 || n > pgMaxParams {
				return nil, pgErr("42P02", "a parameter is $1 to $%d", pgMaxParams)
			}
			params = max(params, n)
			cur.WriteString("?" + text[i+1:j])
			content = true
			token(".")
			i = j
		default:
			switch {
			case identifier(c):
				if word < 0 {
					word = i
				}
				content = true
			case c == ' ' || c == '\t' || c == '\n' || c == '\r' || c == '\f' || c == '\v':
				flush(i)
			default:
				flush(i)
				token(".")
				content = true
			}
			cur.WriteByte(c)
			i++
		}
	}
	flush(len(text))
	if err := end(); err != nil {
		return nil, err
	}
	return out, nil
}

func identifier(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// firstWords are the first two words of a statement in capitals, past the
// comments in front of it: what kind of statement it is.
func firstWords(sql string) (first, second string) {
	sql = strings.TrimLeft(lead(sql), "( \t\r\n")
	if sql == "" || !(sql[0] == '_' || sql[0] >= 'a' && sql[0] <= 'z' || sql[0] >= 'A' && sql[0] <= 'Z') {
		return "", "" // no statement begins like that
	}
	words := strings.FieldsFunc(sql[:min(len(sql), 256)], func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
	for i := 1; i < len(words); i++ { // CREATE UNIQUE INDEX is told as CREATE INDEX
		if w := strings.ToUpper(words[i]); w != "UNIQUE" && w != "TEMP" && w != "TEMPORARY" && w != "VIRTUAL" {
			second = w
			break
		}
	}
	if len(words) > 0 {
		first = strings.ToUpper(words[0])
	}
	return first, second
}
