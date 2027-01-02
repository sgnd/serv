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
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"math"
	"slices"
	"strings"
	"syscall"

	"github.com/ncruces/go-sqlite3"
	sqlite3_wasm "github.com/ncruces/go-sqlite3-wasm/v6"
)

const (
	MaxImage  = 64 << 20 // bytes of one database
	MaxAnswer = 4 << 20  // bytes of one query answer
	// MaxWritten is the most bytes a write answers with (RETURNING): what
	// fits every way to ask, also from inside an app.
	MaxWritten = 500_000
	// MaxText is the most bytes of one text, blob or row.
	MaxText = 16 << 20

	// heap is what SQLite may hold while it works: the database, what a
	// transaction changes of it, and what it sorts.
	heap = "PRAGMA hard_heap_limit=268435456; PRAGMA temp_store=MEMORY"
)

var errAnswer = fmt.Errorf("answer is above the limit of %d bytes; ask for less", MaxAnswer)

// answerWork is what the rows that were read before that took, as work.
const answerWork = MaxAnswer / 1500

var errMemory = errors.New("the statement needs more memory than one request may take")

// denied are the SQL functions whose result depends on the node, not the log.
var denied = map[string]bool{
	"random": true, "randomblob": true, "load_extension": true,
	"uuid":           true,
	"sqlite_version": true, "sqlite_source_id": true, // differ between builds of a node
	"date": true, "time": true, "datetime": true, "julianday": true, "unixepoch": true,
	"strftime": true, "timediff": true,
	"current_date": true, "current_time": true, "current_timestamp": true,
	// Their last digits differ between processors, and mod is not counted.
	"sin": true, "cos": true, "tan": true, "asin": true, "acos": true, "atan": true, "atan2": true,
	"sinh": true, "cosh": true, "tanh": true, "asinh": true, "acosh": true, "atanh": true,
	"exp": true, "ln": true, "log": true, "log10": true, "log2": true, "pow": true, "power": true, "mod": true,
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
	defer func() { work, err = done(db, recover(), work, err) }()
	values, err := decodeArgs(args)
	if err != nil {
		return nil, nil, 0, err
	}
	unlock(true)
	err = db.Exec("BEGIN")
	unlock(false)
	if err != nil {
		return nil, nil, 0, err
	}
	said := map[string]any{}
	if err := runAll(db, sql, values, said, nil); err != nil {
		return nil, nil, 0, err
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
	err = db.Exec("COMMIT")
	unlock(false)
	if err != nil {
		return nil, nil, 0, err
	}
	work = used(db)
	allow(db, -1) // saving is no work of the statement
	newImage, err = save(db)
	if err != nil {
		return nil, nil, work, fmt.Errorf("saving the database: %w", err)
	}
	if len(newImage) > MaxImage {
		return nil, nil, work, fmt.Errorf("database of %d bytes is above the limit of %d", len(newImage), MaxImage)
	}
	return newImage, answer, work, nil
}

// runAll runs the statements in sql one after another. What the last one with a
// RETURNING gives is put in said. before is called ahead of each statement; nil:
// nothing is.
func runAll(db *sqlite3.Conn, sql string, values []any, said map[string]any, before func() error) error {
	statements := 0
	for rest := sql; strings.TrimSpace(rest) != ""; {
		if before != nil {
			if err := before(); err != nil {
				return err
			}
		}
		stmt, tail, err := db.Prepare(rest)
		if err != nil {
			return err
		}
		rest = tail
		if stmt == nil { // only a comment or white space
			continue
		}
		if statements++; statements > 1 && len(values) > 0 {
			return errors.Join(errors.New("with arguments, give one statement"), stmt.Close())
		}
		if err := step(stmt, values, said); err != nil {
			return err
		}
	}
	return nil
}

// step runs a statement of runAll and closes it, also when it panics: a
// connection with a statement that is open does not give its memory back.
func step(stmt *sqlite3.Stmt, values []any, said map[string]any) (err error) {
	defer func() { err = errors.Join(err, stmt.Close()) }()
	if err := bind(stmt, values); err != nil {
		return err
	}
	if stmt.ColumnCount() > 0 && !stmt.ReadOnly() { // RETURNING
		said["columns"] = columnNames(stmt)
		said["rows"], err = collect(stmt)
		return errors.Join(err, stmt.Err())
	}
	for stmt.Step() {
	}
	return stmt.Err()
}

// Query runs one statement that only reads and returns
// {"columns":[...],"rows":[[...],...]} as JSON. A blob is base64 text.
func (Engine) Query(image []byte, now uint64, sql string, args []byte) (answer []byte, work uint64, err error) {
	db, _, err := open(image, now)
	if err != nil {
		return nil, 0, err
	}
	defer func() { work, err = done(db, recover(), work, err) }()
	values, err := decodeArgs(args)
	if err != nil {
		return nil, 0, err
	}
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
	rows, err := collect(stmt)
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
func collect(stmt *sqlite3.Stmt) ([][]any, error) {
	rows := [][]any{}
	size := 0
	for stmt.Step() {
		row := make([]any, stmt.ColumnCount())
		size += 32 + 20*len(row) // also when there is nothing in it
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
			return nil, errAnswer
		}
		rows = append(rows, row)
	}
	return rows, nil
}

// Columns prepares one statement and tells the columns it answers with. It
// runs nothing. reads is false for a statement that would write.
func (Engine) Columns(image []byte, now uint64, sql string) (columns []string, reads bool, work uint64, err error) {
	db, _, err := open(image, now)
	if err != nil {
		return nil, false, 0, err
	}
	defer func() { work, err = done(db, recover(), work, err) }()
	stmt, tail, err := db.Prepare(sql)
	if err != nil {
		return nil, false, 0, err
	}
	if stmt == nil {
		return nil, false, 0, errors.New("no statement")
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	if strings.TrimSpace(tail) != "" {
		return nil, false, 0, errors.New("a query is one statement")
	}
	return columnNames(stmt), stmt.ReadOnly(), 0, nil
}

// MaxWork is the most work one request may ask of SQLite, in thousands of
// turns of its loops. Everything it does is counted: the steps of its
// machine, the search for a way to answer, and what a function does with a
// long text. The count is the same on every node, so a statement that runs
// too long fails on all of them alike.
const MaxWork = 100_000

// ErrWork is what a request that needs more than MaxWork fails with.
var ErrWork = errors.New("the statement needs more work than one request may ask of the database")

// ErrDeep is what a statement that is nested too deeply fails with.
var ErrDeep = errors.New("the statement is nested too deeply, with the views it reads")

// allow sets what SQLite may do from now on; a negative number is no limit.
func allow(db *sqlite3.Conn, thousands int) { db.Limit(sqlite3_wasm.OpWork, thousands) }

// done is deferred with what recover says. It closes a connection, and tells
// the work its statements took, in thousands, and err as a caller is told it.
func done(db *sqlite3.Conn, stopped any, work uint64, err error) (uint64, error) {
	if stopped != nil {
		if stopped == sqlite3_wasm.ErrSpent {
			_ = db.Close() // it only frees the memory
			return MaxWork, ErrWork
		}
		if stopped == sqlite3_wasm.ErrDeep {
			work = used(db)
			_ = db.Close()
			return work, ErrDeep
		}
		if _, system := stopped.(syscall.Errno); system || fmt.Sprint(stopped) != "sqlite3: out of memory" {
			// Of this computer or a mistake in here: not the same everywhere.
			// The caller may go on, so the memory of the database goes first.
			_ = db.Close()
			panic(stopped)
		}
		err = errMemory
	}
	if work == 0 {
		work = used(db)
	}
	if errors.Is(err, errAnswer) {
		work = min(MaxWork, work+answerWork)
	}
	allow(db, -1) // closing is no work of the statement
	if err = errors.Join(err, db.Close()); err != nil && errors.Is(err, sqlite3.NOMEM) {
		err = errMemory // the text of our own
	}
	return work, err
}

// used is the work the statements of db took so far, in thousands.
func used(db *sqlite3.Conn) uint64 {
	left, _, err := db.Status(sqlite3_wasm.OpWork, false)
	if err != nil || left < 0 || left > MaxWork*1000 {
		return MaxWork
	}
	return uint64(MaxWork*1000-left+999) / 1000
}

// open returns a connection to a copy of image with the rules of this
// package in force. unlock(true) lets the package's own BEGIN, COMMIT and PRAGMA
// pass.
func open(image []byte, now uint64) (db *sqlite3.Conn, unlock func(bool), err error) {
	if db, err = sqlite3.Open(":memory:"); err != nil {
		return nil, nil, err
	}
	defer func() {
		if p := recover(); p != nil {
			_, err = done(db, p, 0, nil)
			db, unlock = nil, nil
		}
	}()
	// What SQLite takes from chance is the same on every node, and another
	// after each change.
	db.Limit(sqlite3_wasm.OpSeed, int(int32(crc32.ChecksumIEEE(image)^uint32(now))))
	fail := func(err error) (*sqlite3.Conn, func(bool), error) {
		return nil, nil, errors.Join(err, db.Close())
	}
	// The authorizer is not asked for what a table already computes, nor for
	// a column that ALTER TABLE adds: there the functions themselves refuse.
	// In one order: SQLite counts its search through them as work.
	for _, name := range slices.Sorted(maps.Keys(denied)) {
		refuse := func(ctx sqlite3.Context, _ ...sqlite3.Value) {
			ctx.ResultError(errors.New("not authorized to use function: " + name))
		}
		counts := []int{-1}
		if name == "uuid" { // it is no part of SQLite's own: each way to call it has to be replaced
			counts = []int{-1, 0, 1}
		}
		for _, n := range counts {
			if err := db.CreateFunction(name, n, sqlite3.DETERMINISTIC|sqlite3.INNOCUOUS, refuse); err != nil {
				return fail(err)
			}
		}
	}
	if len(image) > 0 {
		if err := load(db, image); err != nil {
			return fail(fmt.Errorf("opening the database: %w", err))
		}
	}
	err = db.CreateFunction("now", 0, sqlite3.INNOCUOUS, func(ctx sqlite3.Context, _ ...sqlite3.Value) {
		ctx.ResultInt64(int64(now))
	})
	if err != nil {
		return fail(err)
	}
	if err := db.Exec(heap); err != nil {
		return fail(err)
	}
	db.Limit(sqlite3.LIMIT_LENGTH, MaxText)
	allow(db, MaxWork)
	own := false
	err = db.SetAuthorizer(func(action sqlite3.AuthorizerActionCode, _, name, _, _ string) sqlite3.AuthorizerReturnCode {
		switch action {
		case sqlite3.AUTH_ATTACH, sqlite3.AUTH_DETACH:
			return sqlite3.AUTH_DENY
		case sqlite3.AUTH_PRAGMA, sqlite3.AUTH_TRANSACTION, sqlite3.AUTH_SAVEPOINT:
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
