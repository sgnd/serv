package node

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// The Postgres protocol (version 3.0) in front of the SQL service, so that a
// Postgres client or driver can talk to a node. It is the protocol only:
// the SQL is that of the SQL service (SQLite), not that of Postgres, and
// there are no catalogs, no passwords and no transactions over more than
// one statement. A statement that only reads is answered from this node's
// copy; any other is written to the log, like a write over HTTP.

const (
	pgConns        = 64              // at one time
	pgIdle         = 5 * time.Minute // a connection without a message
	pgTimeout      = 2 * time.Minute // one message, with its writes to the chain
	pgMaxMessage   = state.MaxValue  // bytes of one message from a client
	pgMaxNamed     = 256             // prepared statements, and portals, of one connection
	pgMaxHeld      = 8               // portals of one connection that hold rows not fetched yet
	pgMaxParams    = 1000            // parameters of one statement
	pgVersion      = "17.0 (serv)"   // clients read the number in front
	pgSSLRequest   = 80877103        // "may we speak TLS?": no
	pgGSSRequest   = 80877104        // "may we speak GSS?": no
	pgCancel       = 80877102        // "stop that other connection": not here
	pgProtocol3    = 3 << 16         // version 3.0
	oidBool        = 16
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

// errPgFatal ends the connection: the client did not speak the protocol.
var errPgFatal = errors.New("not the Postgres protocol")

// ServePostgres answers Postgres clients on ln until ctx ends. It closes ln.
func (n *Node) ServePostgres(ctx context.Context, ln net.Listener) error {
	return serveConns(ctx, ln, "postgres", pgConns, n.postgres)
}

// pgStatement is a prepared statement: one statement of SQL, its "$1"
// already "?1".
type pgStatement struct {
	sql    string
	params int      // how many parameters it has
	types  []uint32 // what the client said they are; 0: not said
}

// pgPortal is a statement with its arguments, and its answer once it ran.
type pgPortal struct {
	stmt *pgStatement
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
	tag     string
	notice  string // a warning to send before the tag
	isRows  bool
}

type pgConn struct {
	n       *Node
	out     *bufio.Writer
	stmts   map[string]*pgStatement
	portals map[string]*pgPortal
	inTx    bool // after BEGIN
	wrote   int  // statements that wrote since BEGIN
	failed  bool // a statement failed since BEGIN

	waiting   *pgPortal // a portal whose Describe is answered by the next message
	columnsOf pgResult  // what is told of it when that is not its Execute
}

// postgres answers the messages of one connection.
func (n *Node) postgres(ctx context.Context, c net.Conn) {
	in, out := bufio.NewReaderSize(c, 4096), bufio.NewWriter(c)
	p := &pgConn{n: n, out: out, stmts: map[string]*pgStatement{}, portals: map[string]*pgPortal{}}
	_ = c.SetDeadline(time.Now().Add(30 * time.Second))
	if !p.startup(in, c) {
		_ = out.Flush()
		return
	}
	skip := false // after an error, until the client sends Sync
	for {
		if in.Buffered() == 0 && out.Flush() != nil {
			return
		}
		_ = c.SetReadDeadline(time.Now().Add(pgIdle))
		kind, body, err := readPgMessage(in)
		if err != nil {
			if errors.Is(err, errPgFatal) {
				p.fail(&pgError{"08P01", err.Error()}, "FATAL")
				_ = out.Flush()
			}
			return
		}
		_ = c.SetWriteDeadline(time.Now().Add(2 * pgTimeout))
		msgCtx, cancel := context.WithTimeout(ctx, pgTimeout)
		if kind != 'E' {
			p.settle()
		}
		switch {
		case kind == 'X':
			cancel()
			_ = out.Flush()
			return
		case kind == 'Q':
			skip = false
			p.simple(msgCtx, body)
			if !p.inTx {
				clear(p.portals) // a portal lives as long as its transaction
			}
			p.ready()
		case kind == 'S':
			skip = false
			if !p.inTx {
				clear(p.portals)
			}
			p.ready()
		case kind == 'H':
			_ = out.Flush()
		case skip:
		default:
			if err := p.extended(msgCtx, kind, body); err != nil {
				p.fail(err, "ERROR")
				skip = true
				if errors.Is(err, errPgFatal) {
					cancel()
					_ = out.Flush()
					return
				}
			}
		}
		cancel()
	}
}

// startup reads what a client sends first and greets it.
func (p *pgConn) startup(in *bufio.Reader, c net.Conn) bool {
	for {
		var head [8]byte
		if _, err := io.ReadFull(in, head[:]); err != nil {
			return false
		}
		size, code := binary.BigEndian.Uint32(head[:4]), binary.BigEndian.Uint32(head[4:])
		if size < 8 || size > 10_000 {
			return false
		}
		rest := make([]byte, size-8)
		if _, err := io.ReadFull(in, rest); err != nil {
			return false
		}
		switch {
		case code == pgSSLRequest || code == pgGSSRequest:
			if _, err := c.Write([]byte{'N'}); err != nil { // not buffered: the client waits for this byte
				return false
			}
		case code == pgCancel:
			return false
		case code>>16 == 3:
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
			return true
		default:
			p.fail(pgErr("0A000", "serv speaks version 3.0 of the Postgres protocol, not %d.%d", code>>16, code&0xffff), "FATAL")
			return false
		}
	}
}

// readPgMessage reads one message: its kind and its body.
func readPgMessage(in *bufio.Reader) (kind byte, body []byte, err error) {
	var head [5]byte
	if _, err := io.ReadFull(in, head[:]); err != nil {
		return 0, nil, err
	}
	size := binary.BigEndian.Uint32(head[1:])
	if size < 4 || size-4 > pgMaxMessage {
		return 0, nil, fmt.Errorf("%w: a message of %d bytes; the most is %d", errPgFatal, size, pgMaxMessage)
	}
	body = make([]byte, size-4)
	if _, err := io.ReadFull(in, body); err != nil {
		return 0, nil, err
	}
	return head[0], body, nil
}

func (p *pgConn) send(kind byte, body []byte) {
	_ = p.out.WriteByte(kind) // an error stays in the writer and shows at the flush
	_, _ = p.out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)))
	_, _ = p.out.Write(body)
}

func (p *pgConn) ready() {
	status := byte('I')
	switch {
	case p.failed:
		status = 'E'
	case p.inTx:
		status = 'T'
	}
	p.send('Z', []byte{status})
}

// fail tells the client an error. What is not a pgError is the SQL
// service's own.
func (p *pgConn) fail(err error, severity string) {
	code, text := "XX000", err.Error()
	text, _, _ = strings.Cut(text, "\n") // the SQL service says some errors twice
	var pe *pgError
	switch {
	case errors.As(err, &pe):
		code = pe.code
	case errors.Is(err, state.ErrSQL):
		code = "42601"
	}
	if p.inTx && severity == "ERROR" {
		p.failed = true
	}
	p.note(severity, code, text, 'E')
}

func (p *pgConn) note(severity, code, text string, kind byte) {
	var b []byte
	for _, f := range [][2]string{{"S", severity}, {"V", severity}, {"C", code}, {"M", text}} {
		b = append(append(append(b, f[0]...), strings.ReplaceAll(f[1], "\x00", " ")...), 0)
	}
	p.send(kind, append(b, 0))
}

// forget is DEALLOCATE and DISCARD: the prepared statements of the
// connection, one or all. Portals made of them stay.
func (p *pgConn) forget(word, sql string) (pgResult, error) {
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
func (p *pgConn) simple(ctx context.Context, body []byte) {
	text, ok := bytes.CutSuffix(body, []byte{0})
	if !ok {
		p.fail(pgErr("08P01", "a query without its end"), "ERROR")
		return
	}
	statements, err := splitSQL(string(text))
	if err != nil {
		p.fail(err, "ERROR")
		return
	}
	if len(statements) == 0 {
		p.send('I', nil)
		return
	}
	for _, s := range statements {
		if s.params > 0 {
			p.fail(pgErr("08P01", "a simple query has no parameters; $%d has no value", s.params), "ERROR")
			return
		}
		res, err := p.run(ctx, s.sql, nil)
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
}

func (p *pgConn) done(res pgResult) {
	if res.notice != "" {
		p.note("WARNING", "0A000", res.notice, 'N')
	}
	p.send('C', append([]byte(res.tag), 0))
}

// describe sends the names and kinds of the columns of res, in the form
// the portal sends them.
func (p *pgConn) describe(res pgResult, po *pgPortal) {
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

func (p *pgConn) row(row []any, types []uint32, po *pgPortal) {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(row)))
	for i, v := range row {
		var text string
		switch v := v.(type) {
		case nil:
			b = binary.BigEndian.AppendUint32(b, 0xffffffff) // NULL
			continue
		case json.Number:
			text = v.String()
			if po.binary(i) && types[i] == oidInt8 {
				n, _ := v.Int64() // it is one: the kind says so
				b = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(b, 8), uint64(n))
				continue
			}
			if po.binary(i) && types[i] == oidFloat8 {
				f, _ := v.Float64()
				b = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint32(b, 8), math.Float64bits(f))
				continue
			}
		case string:
			text = v
		default:
			text = fmt.Sprint(v)
		}
		b = append(binary.BigEndian.AppendUint32(b, uint32(len(text))), text...)
	}
	p.send('D', b)
}

// run runs one statement with its arguments.
func (p *pgConn) run(ctx context.Context, sql string, args []any) (pgResult, error) {
	word, second := firstWords(sql)
	if p.failed && word != "ROLLBACK" && word != "ABORT" && word != "COMMIT" && word != "END" {
		return pgResult{}, pgErr("25P02", "a statement failed after BEGIN; send ROLLBACK first")
	}
	switch word {
	case "":
		return pgResult{}, pgErr("42601", "no statement")
	case "BEGIN", "START":
		if !p.inTx {
			p.inTx, p.wrote = true, 0
		}
		return pgResult{tag: "BEGIN", notice: pgNoTx}, nil
	case "COMMIT", "END":
		res := pgResult{tag: "COMMIT"}
		if p.failed {
			res = pgResult{tag: "ROLLBACK", notice: p.kept()}
		}
		p.inTx, p.wrote, p.failed = false, 0, false
		return res, nil
	case "ROLLBACK", "ABORT":
		if second == "TO" {
			return pgResult{}, pgErr("0A000", "%s", pgNoTx)
		}
		res := pgResult{tag: "ROLLBACK", notice: p.kept()}
		p.inTx, p.wrote, p.failed = false, 0, false
		return res, nil
	case "SAVEPOINT", "RELEASE":
		return pgResult{}, pgErr("0A000", "%s", pgNoTx)
	case "DISCARD", "DEALLOCATE":
		return p.forget(word, sql)
	case "SET", "RESET":
		return pgResult{tag: word}, nil // of the connection: nothing of it is kept here
	case "SHOW":
		return pgShow(sql)
	}
	if until, paid := p.n.Paid(); !paid {
		return pgResult{}, pgErr("53400", "%s", unpaid(until))
	}
	raw := []byte(nil)
	if len(args) > 0 {
		var err error
		if raw, err = json.Marshal(args); err != nil {
			return pgResult{}, pgErr("22023", "the arguments cannot be passed on: %v", err)
		}
	}
	var answer []byte
	var err error
	now := p.n.Now()
	p.n.View(func(m *state.Machine) { answer, err = m.SQLQuery(sql, raw, now) })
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
	out, err := p.n.Write(ctx, state.EncodeSQL(sql, raw))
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
	if err := json.Unmarshal(out.Value, &done); err != nil {
		return pgResult{}, pgErr("XX000", "the answer of the SQL service is not understood: %v", err)
	}
	res := pgResult{}
	if len(done.Columns) > 0 {
		if res, err = pgRows(out.Value); err != nil {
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
func (p *pgConn) kept() string {
	if p.wrote == 0 {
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
func (p *pgConn) extended(ctx context.Context, kind byte, body []byte) error {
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
			var kind uint32
			if i < len(st.types) {
				kind = st.types[i]
			}
			value := r.bytes(size)
			if r.bad {
				return pgErr("08P01", "a Bind message that is cut short")
			}
			var err error
			text := string(value)
			if format == 1 {
				if text, err = pgBinary(value, kind, i+1); err != nil {
					return err
				}
			}
			if args[i], err = pgArgument(text, kind, i+1); err != nil {
				return err
			}
		}
		columns := make([]uint16, r.u16())
		for i := range columns {
			if columns[i] = r.u16(); columns[i] > 1 {
				return pgErr("08P01", "an answer was asked for in a form that is not known")
			}
		}
		if r.bad {
			return pgErr("08P01", "a Bind message that is cut short")
		}
		if _, taken := p.portals[portal]; !taken && len(p.portals) >= pgMaxNamed {
			return pgErr("53000", "at most %d portals on one connection", pgMaxNamed)
		}
		p.portals[portal] = &pgPortal{stmt: st, args: args, formats: columns}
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
			b := binary.BigEndian.AppendUint16(nil, uint16(st.params))
			for i := range st.params {
				kind := uint32(0) // not known: a driver then sends the kind its own value has
				if i < len(st.types) {
					kind = st.types[i]
				}
				b = binary.BigEndian.AppendUint32(b, kind)
			}
			p.send('t', b)
			// The statement is not run for this. Its columns are described
			// as text: their kinds depend on the rows.
			res, err := p.columns(st)
			if err != nil {
				return err
			}
			if !res.isRows {
				p.send('n', nil)
				return nil
			}
			p.describe(res, &pgPortal{})
			return nil
		}
		po := p.portals[name]
		if po == nil {
			return pgErr("34000", "portal %q does not exist", name)
		}
		if !po.ran {
			res, err := p.peek(po.stmt, po.args)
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
		po.res.notice, po.res.rows, po.sent = "", nil, 0 // sent: not held any longer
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
		return fmt.Errorf("%w: a message of kind %q", errPgFatal, kind)
	}
	return nil
}

// settle answers a Describe that waits, when no Execute follows it: the
// columns are told as text.
func (p *pgConn) settle() {
	if p.waiting != nil {
		p.waiting = nil
		p.describe(p.columnsOf, &pgPortal{})
	}
}

// execute runs the statement of a portal, once.
func (p *pgConn) execute(ctx context.Context, po *pgPortal) error {
	if po.ran || po.stmt.sql == "" {
		return nil
	}
	if err := p.room(po); err != nil {
		return err
	}
	res, err := p.run(ctx, po.stmt.sql, po.args)
	if err != nil {
		return err
	}
	po.ran, po.res = true, res
	return nil
}

// room refuses one more portal that holds rows when the connection already
// has pgMaxHeld of them: an answer can be 4 MiB.
func (p *pgConn) room(po *pgPortal) error {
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

// columns tells whether a statement answers with rows and names its
// columns, all as text, without running it.
func (p *pgConn) columns(st *pgStatement) (pgResult, error) {
	switch word, _ := firstWords(st.sql); word {
	case "SHOW":
		return pgShow(st.sql)
	case "", "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE", "SET", "RESET", "DISCARD", "DEALLOCATE":
		return pgResult{}, nil
	}
	if until, paid := p.n.Paid(); !paid {
		return pgResult{}, pgErr("53400", "%s", unpaid(until))
	}
	var names []string
	var reads bool
	var err error
	now := p.n.Now()
	p.n.View(func(m *state.Machine) { names, reads, err = m.SQLColumns(st.sql, now) })
	if err != nil || !reads && len(names) == 0 || len(names) > math.MaxUint16 {
		return pgResult{}, err
	}
	res := pgResult{columns: names, types: make([]uint32, len(names)), isRows: true}
	for i := range res.types {
		res.types[i] = oidText
	}
	return res, nil
}

// peek tells whether a statement answers with rows, and gives them,
// without writing anything: it runs it with args when it only reads.
func (p *pgConn) peek(st *pgStatement, args []any) (pgResult, error) {
	switch word, _ := firstWords(st.sql); word {
	case "SHOW":
		return pgShow(st.sql)
	case "", "BEGIN", "START", "COMMIT", "END", "ROLLBACK", "ABORT", "SAVEPOINT", "RELEASE", "SET", "RESET", "DISCARD", "DEALLOCATE":
		return pgResult{}, nil
	}
	if until, paid := p.n.Paid(); !paid {
		return pgResult{}, pgErr("53400", "%s", unpaid(until))
	}
	raw := []byte(nil)
	if len(args) > 0 {
		var err error
		if raw, err = json.Marshal(args); err != nil {
			return pgResult{}, pgErr("22023", "the arguments cannot be passed on: %v", err)
		}
	}
	var answer []byte
	var err error
	now := p.n.Now()
	p.n.View(func(m *state.Machine) { answer, err = m.SQLQuery(st.sql, raw, now) })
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
	case kind == oidText || kind == oidVarchar:
		return string(value), nil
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
	end := func() {
		if sql := strings.TrimSpace(cur.String()); content && sql != "" { // some space is more than one byte
			out = append(out, sqlStatement{sql: sql, params: params})
		}
		cur.Reset()
		params, content, head, last, before = 0, false, nil, "", ""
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
				end()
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
	end()
	return out, nil
}

func identifier(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// firstWords are the first two words of a statement in capitals, past the
// comments in front of it: what kind of statement it is.
func firstWords(sql string) (first, second string) {
	words := strings.FieldsFunc(lead(sql), func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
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
