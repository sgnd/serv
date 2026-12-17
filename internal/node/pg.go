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
	"regexp"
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
	pgConns      = 64              // at one time
	pgIdle       = 5 * time.Minute // a connection without a message
	pgTimeout    = 2 * time.Minute // one message, with its writes to the chain
	pgMaxMessage = state.MaxValue  // bytes of one message from a client
	pgMaxNamed   = 256             // prepared statements, and portals, of one connection
	pgMaxParams  = 1000            // parameters of one statement
	pgVersion    = "17.0 (serv)"   // clients read the number in front
	pgSSLRequest = 80877103        // "may we speak TLS?": no
	pgGSSRequest = 80877104        // "may we speak GSS?": no
	pgCancel     = 80877102        // "stop that other connection": not here
	pgProtocol3  = 3 << 16         // version 3.0
	oidBool      = 16
	oidInt8      = 20
	oidInt2      = 21
	oidInt4      = 23
	oidText      = 25
	oidOID       = 26
	oidFloat4    = 700
	oidFloat8    = 701
	oidNumeric   = 1700
	pgNoTx       = "serv has no transactions over more than one statement: every statement is committed as it runs"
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
		switch {
		case kind == 'X':
			cancel()
			_ = out.Flush()
			return
		case kind == 'Q':
			skip = false
			p.simple(msgCtx, body)
			p.ready()
		case kind == 'S':
			skip = false
			if !p.inTx {
				clear(p.portals) // a portal lives as long as its transaction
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
		case code == pgProtocol3:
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
			p.describe(res)
			for _, row := range res.rows {
				p.row(row)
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

// describe sends the names and kinds of the columns.
func (p *pgConn) describe(res pgResult) {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(res.columns)))
	for i, name := range res.columns {
		b = append(append(b, strings.ReplaceAll(name, "\x00", " ")...), 0)
		b = binary.BigEndian.AppendUint32(b, 0) // no table
		b = binary.BigEndian.AppendUint16(b, 0) // no column of a table
		b = binary.BigEndian.AppendUint32(b, res.types[i])
		b = binary.BigEndian.AppendUint16(b, 0xffff) // size: varies
		b = binary.BigEndian.AppendUint32(b, 0xffffffff)
		b = binary.BigEndian.AppendUint16(b, 0) // as text
	}
	p.send('T', b)
}

func (p *pgConn) row(row []any) {
	b := binary.BigEndian.AppendUint16(nil, uint16(len(row)))
	for _, v := range row {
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
		res := pgResult{tag: "ROLLBACK", notice: p.kept()}
		p.inTx, p.wrote, p.failed = false, 0, false
		return res, nil
	case "SAVEPOINT", "RELEASE":
		return pgResult{}, pgErr("0A000", "%s", pgNoTx)
	case "SET", "RESET", "DISCARD", "DEALLOCATE":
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
		Changes int64 `json:"changes"`
	}
	if err := json.Unmarshal(out.Value, &done); err != nil {
		return pgResult{}, pgErr("XX000", "the answer of the SQL service is not understood: %v", err)
	}
	switch word {
	case "INSERT", "REPLACE":
		return pgResult{tag: "INSERT 0 " + strconv.FormatInt(done.Changes, 10)}, nil
	case "UPDATE", "DELETE":
		return pgResult{tag: word + " " + strconv.FormatInt(done.Changes, 10)}, nil
	case "CREATE", "DROP", "ALTER":
		return pgResult{tag: word + " " + second}, nil
	}
	return pgResult{tag: word}, nil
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
	name := strings.ToLower(strings.Join(strings.Fields(strings.TrimRight(strings.TrimSpace(sql), ";"))[1:], " "))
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
			case strings.ContainsAny(n.String(), ".eE") && kind != oidText:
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
		if len(p.stmts) >= pgMaxNamed {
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
			if format != 0 {
				return pgErr("0A000", "parameter $%d is in binary form; serv takes parameters as text", i+1)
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
			if args[i], err = pgArgument(string(value), kind, i+1); err != nil {
				return err
			}
		}
		for range min(int(r.u16()), math.MaxUint16) {
			if r.u16() != 0 {
				return pgErr("0A000", "an answer in binary form was asked for; serv answers as text")
			}
		}
		if r.bad {
			return pgErr("08P01", "a Bind message that is cut short")
		}
		if _, taken := p.portals[portal]; !taken && len(p.portals) >= pgMaxNamed {
			return pgErr("53000", "at most %d portals on one connection", pgMaxNamed)
		}
		p.portals[portal] = &pgPortal{stmt: st, args: args}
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
				kind := uint32(oidText)
				if i < len(st.types) && st.types[i] != 0 {
					kind = st.types[i]
				}
				b = binary.BigEndian.AppendUint32(b, kind)
			}
			p.send('t', b)
			// The columns are known once the statement ran. It is run with
			// every parameter NULL, when it only reads; its columns are
			// described as text, for their kinds depend on the rows.
			nulls := make([]any, st.params)
			res, err := p.peek(st, nulls)
			if err != nil { // NULL does not fit everywhere (LIMIT): try a number
				for i := range nulls {
					nulls[i] = json.Number("1")
				}
				if res, err = p.peek(st, nulls); err != nil {
					return err
				}
			}
			if !res.isRows {
				p.send('n', nil)
				return nil
			}
			for i := range res.types {
				res.types[i] = oidText
			}
			p.describe(res)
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
			if !res.isRows {
				p.send('n', nil) // a statement that writes is not run to describe it
				return nil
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
		p.describe(po.res)
	case 'E': // Execute
		name := r.text()
		most := int(r.u32())
		if r.bad {
			return pgErr("08P01", "an Execute message that is cut short")
		}
		po := p.portals[name]
		if po == nil {
			return pgErr("34000", "portal %q does not exist", name)
		}
		if err := p.execute(ctx, po); err != nil {
			return err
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
			p.row(po.res.rows[po.sent])
			po.sent++
		}
		p.done(po.res)
		po.res.notice = ""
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

// execute runs the statement of a portal, once.
func (p *pgConn) execute(ctx context.Context, po *pgPortal) error {
	if po.ran || po.stmt.sql == "" {
		return nil
	}
	res, err := p.run(ctx, po.stmt.sql, po.args)
	if err != nil {
		return err
	}
	po.ran, po.res = true, res
	return nil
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
		if _, err := strconv.ParseInt(text, 10, 64); err != nil {
			return nil, pgErr("22P02", "parameter $%d is not a whole number", index)
		}
		return json.Number(text), nil
	case oidFloat4, oidFloat8, oidNumeric:
		f, err := strconv.ParseFloat(text, 64)
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, pgErr("22P02", "parameter $%d is not a number serv can hold", index)
		}
		return json.Number(strconv.FormatFloat(f, 'g', -1, 64)), nil
	}
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, pgErr("22021", "parameter $%d is not UTF-8 text", index)
	}
	// A client that does not say what a parameter is leaves it to the
	// server. Text that is a whole number as one writes it is taken as
	// that number: a column of text still stores it as the same text, and
	// a place that needs a number (LIMIT) gets one.
	if n, err := strconv.ParseInt(text, 10, 64); kind == 0 && err == nil && strconv.FormatInt(n, 10) == text {
		return json.Number(text), nil
	}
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

var createTrigger = regexp.MustCompile(`(?is)^\s*CREATE\s+(TEMP\s+|TEMPORARY\s+)?TRIGGER\b`)

// splitSQL divides text into its statements at every ";" that is not
// inside a quote or a comment, and turns the parameters of Postgres ("$1")
// into those of the SQL service ("?1"). What holds nothing but space and
// comments is no statement.
func splitSQL(text string) ([]sqlStatement, error) {
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0) {
		return nil, pgErr("22021", "the SQL is not UTF-8 text")
	}
	var (
		out     []sqlStatement
		cur     strings.Builder
		params  int
		content bool // something else than space and comments
		trigger int  // of the statement being read: 0 not looked at yet, 1 a trigger, 2 not one
	)
	end := func() {
		if sql := strings.TrimSpace(cur.String()); content && sql != "" { // some space is more than one byte
			out = append(out, sqlStatement{sql: sql, params: params})
		}
		cur.Reset()
		params, content, trigger = 0, false, 0
	}
	for i := 0; i < len(text); {
		c := text[i]
		switch {
		case c == '\'' || c == '"' || c == '`' || c == '[':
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
			i = j + 1
		case c == '-' && strings.HasPrefix(text[i:], "--"):
			j := strings.IndexByte(text[i:], '\n')
			if j < 0 {
				j = len(text) - i
			}
			cur.WriteString(text[i : i+j])
			i += j
		case c == '/' && strings.HasPrefix(text[i:], "/*"):
			j := strings.Index(text[i+2:], "*/")
			if j < 0 {
				return nil, pgErr("42601", "a comment that is not closed")
			}
			cur.WriteString(text[i : i+2+j+2])
			i += 2 + j + 2
		case c == ';':
			// The statements inside a trigger end with ";" too; the trigger ends with END.
			// Looked at once for a statement, and the end by its last bytes: a
			// text of nothing but ";" must not be read again at every one.
			so := cur.String()
			if trigger == 0 {
				trigger = 2
				if createTrigger.MatchString(so) {
					trigger = 1
				}
			}
			if tail := strings.TrimRight(so, " \t\r\n\f"); trigger == 1 && !(len(tail) >= 3 && strings.EqualFold(tail[len(tail)-3:], "END")) {
				cur.WriteByte(c)
			} else {
				end()
			}
			i++
		case c == '$' && i+1 < len(text) && text[i+1] >= '0' && text[i+1] <= '9' && (i == 0 || !identifier(text[i-1])):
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
			i = j
		default:
			if c != ' ' && c != '\t' && c != '\n' && c != '\r' && c != '\f' {
				content = true
			}
			cur.WriteByte(c)
			i++
		}
	}
	end()
	return out, nil
}

func identifier(c byte) bool {
	return c == '_' || c == '$' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= 0x80
}

// firstWords are the first two words of a statement in capitals, past the
// comments in front of it: what kind of statement it is.
func firstWords(sql string) (first, second string) {
	for {
		sql = strings.TrimLeft(sql, " \t\r\n\f")
		switch {
		case strings.HasPrefix(sql, "--"):
			_, sql, _ = strings.Cut(sql, "\n")
		case strings.HasPrefix(sql, "/*"):
			_, sql, _ = strings.Cut(sql[2:], "*/")
		default:
			words := strings.FieldsFunc(sql, func(r rune) bool { return !(r == '_' || r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') })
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
	}
}
