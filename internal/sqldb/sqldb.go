// Package sqldb is the SQL service: a SQLite database whose whole file is
// part of an app's state. A write opens the file image, runs the statements
// and returns the new image, so the same writes give the same file on every
// node.
//
// SQL that would differ between nodes is refused: random(), the date and time
// functions (they read the node's clock), PRAGMA, ATTACH and transaction
// statements. now() gives the block time instead.
package sqldb

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/ncruces/go-sqlite3"
	"github.com/ncruces/go-sqlite3/ext/serdes"
)

const (
	MaxImage  = 64 << 20 // bytes of one database
	MaxAnswer = 4 << 20  // bytes of one query answer
	// MaxWritten is the most bytes a write answers with (RETURNING): what
	// fits every way to ask, also from inside an app.
	MaxWritten = 500_000
)

// denied are the SQL functions whose result depends on the node, not the log.
var denied = map[string]bool{
	"random": true, "randomblob": true, "load_extension": true,
	"sqlite_version": true, "sqlite_source_id": true, // differ between builds of a node
	"date": true, "time": true, "datetime": true, "julianday": true, "unixepoch": true,
	"strftime": true, "timediff": true,
	"current_date": true, "current_time": true, "current_timestamp": true,
}

// ErrWrites is what Query answers to a statement that would change the
// database: it has to be sent as a write.
var ErrWrites = errors.New("a query must only read; send a statement that writes as a write")

// Engine is a state.SQLEngine. The zero value is ready and safe for
// concurrent use.
type Engine struct{}

// Exec runs the statements in sql against the database image and returns the
// new image and a JSON answer {"changes":n,"last_insert_rowid":id}, with the
// "columns" and "rows" of the last statement that has a RETURNING. args is a
// JSON array bound to the parameters; with args, sql must be one statement.
// On an error nothing is changed.
func (Engine) Exec(image []byte, now uint64, sql string, args []byte) (newImage, answer []byte, work uint64, err error) {
	db, unlock, err := open(image, now)
	if err != nil {
		return nil, nil, 0, err
	}
	defer func() { work, err = done(db, err) }()
	values, err := decodeArgs(args)
	if err != nil {
		return nil, nil, 0, err
	}
	unlock(true)
	own(db)
	err = db.Exec("BEGIN")
	unlock(false)
	if err != nil {
		return nil, nil, 0, err
	}
	said := map[string]any{}
	statements := 0
	for rest := sql; strings.TrimSpace(rest) != ""; {
		own(db)
		stmt, tail, err := db.Prepare(rest)
		if err != nil {
			return nil, nil, 0, err
		}
		rest = tail
		if stmt == nil { // only a comment or white space
			continue
		}
		if statements++; statements > 1 && len(values) > 0 {
			return nil, nil, 0, errors.Join(errors.New("with arguments, give one statement"), stmt.Close())
		}
		err = bind(stmt, values)
		switch {
		case err != nil:
		case stmt.ColumnCount() > 0 && !stmt.ReadOnly(): // RETURNING
			said["columns"] = columnNames(stmt)
			said["rows"], err = collect(db, stmt)
		default:
			for step(db, stmt) {
			}
		}
		if err = errors.Join(err, stmt.Err(), stmt.Close()); err != nil {
			return nil, nil, 0, err
		}
	}
	said["changes"], said["last_insert_rowid"] = db.Changes(), db.LastInsertRowID()
	answer, err = json.Marshal(said)
	if err != nil {
		return nil, nil, 0, err
	}
	if len(answer) > MaxWritten { // before anything is kept
		return nil, nil, 0, fmt.Errorf("the rows a write answers with are above the limit of %d bytes; nothing was written", MaxWritten)
	}
	unlock(true)
	own(db)
	err = db.Exec("COMMIT")
	unlock(false)
	if err != nil {
		return nil, nil, 0, err
	}
	limit := db.SetInterrupt(context.Background()) // saving is not work of the statement
	newImage, err = serdes.Serialize(db, "main")
	db.SetInterrupt(limit)
	if err != nil {
		return nil, nil, 0, fmt.Errorf("saving the database: %w", err)
	}
	if len(newImage) > MaxImage {
		return nil, nil, 0, fmt.Errorf("database of %d bytes is above the limit of %d", len(newImage), MaxImage)
	}
	return newImage, answer, 0, nil
}

// Query runs one statement that only reads and returns
// {"columns":[...],"rows":[[...],...]} as JSON. A blob is base64 text.
func (Engine) Query(image []byte, now uint64, sql string, args []byte) (answer []byte, work uint64, err error) {
	db, _, err := open(image, now)
	if err != nil {
		return nil, 0, err
	}
	defer func() { work, err = done(db, err) }()
	values, err := decodeArgs(args)
	if err != nil {
		return nil, 0, err
	}
	own(db)
	stmt, tail, err := db.Prepare(sql)
	if err != nil {
		return nil, 0, err
	}
	if stmt == nil {
		return nil, 0, errors.New("no statement")
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	if strings.TrimSpace(tail) != "" {
		return nil, 0, errors.New("a query is one statement")
	}
	if !stmt.ReadOnly() {
		if n := stmt.BindCount(); n != len(values) { // told here, before it is sent as a write that fails
			return nil, 0, fmt.Errorf("statement has %d parameters, %d arguments given", n, len(values))
		}
		return nil, 0, ErrWrites
	}
	if err := bind(stmt, values); err != nil {
		return nil, 0, err
	}
	columns := columnNames(stmt)
	rows, err := collect(db, stmt)
	if err := errors.Join(err, stmt.Err()); err != nil {
		return nil, 0, err
	}
	answer, err = json.Marshal(map[string]any{"columns": columns, "rows": rows})
	return answer, 0, err // done tells the work
}

func columnNames(stmt *sqlite3.Stmt) []string {
	names := make([]string, stmt.ColumnCount())
	for i := range names {
		names[i] = stmt.ColumnName(i)
	}
	return names
}

// collect runs stmt to its end and returns its rows. Whether it ended well
// is for the caller to ask: stmt.Err.
func collect(db *sqlite3.Conn, stmt *sqlite3.Stmt) ([][]any, error) {
	rows := [][]any{}
	size := 0
	for step(db, stmt) {
		row := make([]any, stmt.ColumnCount())
		for i := range row {
			switch stmt.ColumnType(i) {
			case sqlite3.INTEGER:
				row[i] = stmt.ColumnInt64(i)
				size += 8
			case sqlite3.FLOAT:
				f := stmt.ColumnFloat(i)
				if math.IsInf(f, 0) || math.IsNaN(f) {
					return nil, errors.New("a number of the answer is not finite: JSON cannot hold it")
				}
				row[i] = f
				size += 8
			case sqlite3.TEXT:
				s := stmt.ColumnText(i)
				row[i] = s
				size += len(s)
			case sqlite3.BLOB:
				b := stmt.ColumnBlob(i, nil)
				row[i] = b
				size += len(b)
			}
		}
		if size > MaxAnswer {
			return nil, fmt.Errorf("answer is above the limit of %d bytes; ask for less", MaxAnswer)
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Columns prepares one statement and tells the columns it answers with. It
// runs nothing. reads is false for a statement that would write.
func (Engine) Columns(image []byte, now uint64, sql string) (columns []string, reads bool, err error) {
	db, _, err := open(image, now)
	if err != nil {
		return nil, false, err
	}
	defer func() { err = told(errors.Join(err, shut(db))) }()
	own(db)
	stmt, tail, err := db.Prepare(sql)
	if err != nil {
		return nil, false, err
	}
	if stmt == nil {
		return nil, false, errors.New("no statement")
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	if strings.TrimSpace(tail) != "" {
		return nil, false, errors.New("a query is one statement")
	}
	return columnNames(stmt), stmt.ReadOnly(), nil
}

// MaxWork is the most work one request may ask of the SQL machine, in
// thousands of its steps. The count is the same on every node, so a
// statement that runs too long fails on all of them alike.
const MaxWork = 10_000

// ErrWork is what a request that needs more than MaxWork fails with.
var ErrWork = errors.New("the statement needs more than 10 million steps of the SQL machine")

// budget is the context of a connection. SQLite asks it every thousand
// steps whether to go on; it counts the questions and says no after left.
type budget struct {
	context.Context
	left  int
	spent bool
}

func (b *budget) Err() error {
	if b.spent || b.left <= 0 {
		b.spent = true
		return ErrWork
	}
	b.left--
	return nil
}

// own is called before a call of this package into SQLite. The binding
// asks the budget once at the start of such a call too; that question is
// not work of the statement, so it is given back. A spent budget stays
// spent.
func own(db *sqlite3.Conn) {
	if b, ok := db.GetInterrupt().(*budget); ok && !b.spent {
		b.left++
	}
}

// step is stmt.Step, whose own question to the budget does not count.
func step(db *sqlite3.Conn, stmt *sqlite3.Stmt) bool {
	own(db)
	return stmt.Step()
}

// done closes a connection and tells the work its statements took, in
// thousands of steps of the SQL machine, and err as a caller is told it.
func done(db *sqlite3.Conn, err error) (uint64, error) {
	work := 0
	if b, ok := db.GetInterrupt().(*budget); ok {
		work = MaxWork - b.left
	}
	return uint64(max(work, 0)), told(errors.Join(err, shut(db)))
}

// shut closes a connection, also one whose budget is spent.
func shut(db *sqlite3.Conn) error {
	db.SetInterrupt(context.Background())
	return db.Close()
}

// told is err as a caller is told it: a spent budget by its own name.
func told(err error) error {
	if errors.Is(err, sqlite3.INTERRUPT) {
		return ErrWork
	}
	return err
}

// open returns a connection to a copy of image with the rules of this
// package in force. unlock(true) lets the package's own BEGIN and COMMIT pass.
func open(image []byte, now uint64) (db *sqlite3.Conn, unlock func(bool), err error) {
	if db, err = sqlite3.Open(":memory:"); err != nil {
		return nil, nil, err
	}
	fail := func(err error) (*sqlite3.Conn, func(bool), error) {
		return nil, nil, errors.Join(err, shut(db))
	}
	if len(image) > 0 {
		if err := serdes.Deserialize(db, "main", image); err != nil {
			return fail(fmt.Errorf("opening the database: %w", err))
		}
	}
	err = db.CreateFunction("now", 0, sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
		ctx.ResultInt64(int64(now))
	})
	if err != nil {
		return fail(err)
	}
	db.SetInterrupt(&budget{left: MaxWork})
	own := false
	err = db.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, _, name, _, _ string) sqlite3.AuthorizerReturnCode {
		switch action {
		case sqlite3.AUTH_ATTACH, sqlite3.AUTH_DETACH, sqlite3.AUTH_PRAGMA:
			return sqlite3.AUTH_DENY
		case sqlite3.AUTH_TRANSACTION, sqlite3.AUTH_SAVEPOINT:
			if !own {
				return sqlite3.AUTH_DENY
			}
		case sqlite3.AUTH_FUNCTION:
			if denied[strings.ToLower(name)] {
				return sqlite3.AUTH_DENY
			}
		}
		return sqlite3.AUTH_OK
	})
	if err != nil {
		return fail(err)
	}
	return db, func(on bool) { own = on }, nil
}

func decodeArgs(raw []byte) ([]any, error) {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber() // keep integers exact
	var values []any
	if err := dec.Decode(&values); err != nil || dec.More() {
		return nil, errors.New("arguments must be a JSON array") // a text of our own: that of the decoder differs between Go versions
	}
	return values, nil
}

func bind(stmt *sqlite3.Stmt, values []any) error {
	if n := stmt.BindCount(); n != len(values) {
		return fmt.Errorf("statement has %d parameters, %d arguments given", n, len(values))
	}
	for i, v := range values {
		var err error
		switch v := v.(type) {
		case nil:
			err = stmt.BindNull(i + 1)
		case bool:
			err = stmt.BindBool(i+1, v)
		case string:
			err = stmt.BindText(i+1, v)
		case json.Number:
			if n, intErr := v.Int64(); intErr == nil {
				err = stmt.BindInt64(i+1, n)
			} else if f, floatErr := v.Float64(); floatErr == nil {
				err = stmt.BindFloat(i+1, f)
			} else {
				err = fmt.Errorf("argument %d is not a number SQLite can hold", i+1)
			}
		default:
			err = fmt.Errorf("argument %d must be text, a number, true, false or null", i+1)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
