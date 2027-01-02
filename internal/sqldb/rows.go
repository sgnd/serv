package sqldb

import (
	"cmp"
	"errors"
	"math"
	"reflect"
	"slices"
	"strings"

	"github.com/ncruces/go-sqlite3"

	"github.com/sgnd/serv/internal/state"
)

var _ state.SQLTeller = Engine{}

// Rows implements state.SQLTeller. It runs the statements once more, on a copy
// of image that is thrown away, and lets SQLite tell each row before it
// changes (its pre-update hook). Exec itself cannot be asked: with the hook
// SQLite takes other ways, such as to empty a table row by row, which cost
// other work and leave another file than on a node that nobody asks.
func (Engine) Rows(image []byte, now uint64, sql string, args []byte, most int) (told state.SQLChanges) {
	db, unlock, err := open(image, now)
	if err != nil {
		return state.SQLChanges{Copy: state.CopyUntold}
	}
	w := &watcher{db: db, unlock: unlock, most: most}
	defer func() {
		// A statement that was stopped since there were too many rows ends
		// with an error too: that it was is in w.
		if _, err = done(db, recover(), 1, err); err != nil && w.told.Copy == "" {
			w.told = state.SQLChanges{Copy: state.CopyUntold}
		}
		told = w.told
	}()
	allow(db, 2*MaxWork) // to tell the rows is work too
	err = w.run(sql, args)
	return told
}

// watcher collects the rows that the statements of one connection change.
type watcher struct {
	db     *sqlite3.Conn
	unlock func(bool)
	told   state.SQLChanges
	size   int // of told, as state.SQLRow.Size counts
	most   int

	version int64 // of the schema that keys are of
	// keys are the columns of the primary key of each table WITHOUT ROWID, in
	// the order of the key. The rows of other tables have a number.
	keys map[string][]int
}

func (w *watcher) run(sql string, args []byte) error {
	values, err := decodeArgs(args)
	if err != nil {
		return err
	}
	w.unlock(true)
	err = w.db.Exec("BEGIN")
	w.unlock(false)
	if err != nil {
		return err
	}
	if err := w.schema(); err != nil {
		return err
	}
	first := w.version
	w.db.PreUpdateHook(w.row)
	if err := runAll(w.db, sql, values, map[string]any{}, w.schema); err != nil {
		return err
	}
	if err := w.schema(); err != nil {
		return err
	}
	// What ALTER TABLE, DROP TABLE and CREATE TABLE .. AS do to rows is not told
	// one by one.
	if w.version != first && w.told.Copy == "" {
		w.told = state.SQLChanges{Copy: state.CopyTables}
	}
	return nil // the copy goes, so there is nothing to commit
}

// schema reads keys anew when a statement changed the tables.
func (w *watcher) schema() error {
	version := w.version
	if err := w.pragma("PRAGMA main.schema_version", func(s *sqlite3.Stmt) { version = s.ColumnInt64(0) }); err != nil {
		return err
	}
	if w.keys != nil && version == w.version {
		return nil
	}
	w.version, w.keys = version, map[string][]int{}
	var tables []string
	err := w.pragma("PRAGMA main.table_list", func(s *sqlite3.Stmt) { // schema, name, type, ncol, wr, strict
		if s.ColumnInt64(4) != 0 {
			tables = append(tables, s.ColumnText(1))
		}
	})
	if err != nil {
		return err
	}
	for _, table := range tables {
		type part struct{ column, place int }
		var key []part
		err := w.pragma("PRAGMA main.table_xinfo("+sqlite3.QuoteIdentifier(table)+")", func(s *sqlite3.Stmt) { // cid, name, type, notnull, dflt_value, pk, hidden
			if place := s.ColumnInt(5); place > 0 {
				key = append(key, part{s.ColumnInt(0), place})
			}
		})
		if err != nil {
			return err
		}
		slices.SortFunc(key, func(a, b part) int { return cmp.Compare(a.place, b.place) })
		columns := make([]int, len(key))
		for i, p := range key {
			columns[i] = p.column
		}
		w.keys[table] = columns
	}
	return nil
}

// pragma runs a PRAGMA of this package and calls row for each row of its answer.
func (w *watcher) pragma(sql string, row func(*sqlite3.Stmt)) (err error) {
	w.unlock(true)
	defer w.unlock(false)
	stmt, _, err := w.db.Prepare(sql)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, stmt.Close()) }()
	for stmt.Step() {
		row(stmt)
	}
	return stmt.Err()
}

// row is called by SQLite before a row changes.
func (w *watcher) row(d sqlite3.PreUpdateData) {
	if w.told.Copy != "" || d.Schema != "main" || strings.HasPrefix(strings.ToLower(d.Table), "sqlite_") { // temporary tables, and SQLite's own
		return
	}
	r := state.SQLRow{Table: d.Table}
	var err, errWas error
	switch d.Op {
	case sqlite3.AUTH_INSERT:
		r.Change = state.RowInserted
		r.Row, err = w.name(d.Table, d.NewRowID, d.New)
	case sqlite3.AUTH_DELETE:
		r.Change = state.RowDeleted
		r.Row, err = w.name(d.Table, d.OldRowID, d.Old)
	default:
		r.Change = state.RowUpdated
		r.Row, err = w.name(d.Table, d.NewRowID, d.New)
		r.Was, errWas = w.name(d.Table, d.OldRowID, d.Old)
		if reflect.DeepEqual(r.Was, r.Row) {
			r.Was = nil
		}
	}
	w.size += r.Size()
	switch {
	case err != nil || errWas != nil:
		w.told = state.SQLChanges{Copy: state.CopyUntold}
	case w.size > w.most:
		w.told = state.SQLChanges{Copy: state.CopyMany}
	default:
		w.told.Rows = append(w.told.Rows, r)
		return
	}
	allow(w.db, 0) // no more is told, so the statement need not go on
}

// name is what a row is known by: its number, or in a table WITHOUT ROWID the
// values of its primary key.
func (w *watcher) name(table string, number int64, column func(int) (sqlite3.Value, error)) (any, error) {
	columns, keyed := w.keys[table]
	if !keyed {
		return number, nil
	}
	key := make([]any, len(columns))
	for i, c := range columns {
		v, err := column(c)
		if err != nil {
			return nil, err
		}
		switch v.Type() {
		case sqlite3.INTEGER:
			key[i] = v.Int64()
		case sqlite3.FLOAT:
			f := v.Float()
			if math.IsInf(f, 0) || math.IsNaN(f) {
				return nil, errors.New("a number of the key is not finite: JSON cannot hold it")
			}
			key[i] = f
		case sqlite3.TEXT:
			key[i] = v.Text()
		case sqlite3.BLOB:
			key[i] = v.Blob([]byte{})
		}
	}
	return key, nil
}
