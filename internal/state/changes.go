package state

import (
	"bytes"
	"slices"
	"weak"
)

// SQLTeller is a SQLEngine that can tell which rows a write changes.
type SQLTeller interface {
	// Rows tells what Exec, which did not fail, changed when it was given the
	// same, at most bytes of it as SQLRow.Size counts them. It changes nothing.
	Rows(image []byte, now uint64, sql string, args []byte, most int) SQLChanges
}

// SQLChanges is what changed in the SQL database of an app.
type SQLChanges struct {
	Rows []SQLRow `json:"rows,omitempty"` // in the order in which they changed
	// Copy says why the rows are not told: who follows them has to read the
	// tables anew. Rows is empty then.
	Copy string `json:"copy,omitempty"`
}

// The reasons there are for SQLChanges.Copy.
const (
	CopyTables = "the tables themselves were changed"
	CopyMany   = "more changed than is told of one entry"
	CopyUntold = "what changed could not be told"
)

// SQLRow is a row that was inserted, updated or deleted. What is in it is not
// told.
type SQLRow struct {
	Table  string `json:"table"`
	Change string `json:"change"`
	// Row is the rowid of the row, an int64; in a table WITHOUT ROWID the values
	// of its primary key, a []any.
	Row any `json:"row"`
	// Was is what Row was before an update that changed it; else nil.
	Was any `json:"was,omitempty"`
}

// What SQLRow.Change can be.
const (
	RowInserted = "insert"
	RowUpdated  = "update"
	RowDeleted  = "delete"
)

// Size is about how many bytes the row takes.
func (r SQLRow) Size() int {
	n := 100 + len(r.Table)
	for _, name := range []any{r.Row, r.Was} {
		key, _ := name.([]any)
		for _, v := range key {
			n += 16
			switch v := v.(type) {
			case string:
				n += len(v)
			case []byte:
				n += len(v)
			}
		}
	}
	return n
}

// maxTold is the most bytes of rows that are told of one call.
const maxTold = 1 << 20

func (c *SQLChanges) add(more SQLChanges) {
	if c.Copy == "" {
		c.Copy = more.Copy
	}
	if c.Copy != "" {
		c.Rows = nil
		return
	}
	c.Rows = append(c.Rows, more.Rows...)
}

// Changes is what the entry that was applied last changed in the SQL database,
// when TellSQL is set.
func (m *Machine) Changes() SQLChanges { return m.changes }

// rows asks the SQL service what a write changed. Whatever goes wrong there is
// not the fault of the entry, and must not change what comes of it.
func (m *Machine) rows(image []byte, now uint64, sql string, args []byte, most int) (told SQLChanges) {
	engine, ok := m.SQL.(SQLTeller)
	if !ok {
		return SQLChanges{Copy: CopyUntold}
	}
	if most <= 0 {
		return SQLChanges{Copy: CopyMany}
	}
	defer func() {
		if p := recover(); p != nil {
			OfThisComputer(p)
			told = SQLChanges{Copy: CopyUntold}
		}
	}()
	return engine.Rows(image, now, sql, args, most)
}

// sqlSteps are the writes to the database in one call, told apart by the image
// each of them made: a transaction may go back to an earlier image, and only
// what led to the one that is kept counts.
type sqlSteps struct {
	room int // bytes of rows that may still be told
	// made is the last write that led to an image; nil for the image the call
	// found. An image is known by where it is in memory, in a way that does not
	// keep it there: a call may make many, of 64 MiB each.
	made map[weak.Pointer[byte]]*sqlStep
}

type sqlStep struct {
	before *sqlStep // nil: it was the first
	what   SQLChanges
}

// steps is for a call whose writes may be kept; nil when nobody wants to know.
func (m *Machine) steps() *sqlSteps {
	if !m.TellSQL {
		return nil
	}
	found := placeOf(m.data.at(pSQL + "main"))
	return &sqlSteps{room: maxTold, made: map[weak.Pointer[byte]]*sqlStep{found: nil}}
}

func placeOf(image []byte) weak.Pointer[byte] {
	if len(image) == 0 {
		return weak.Pointer[byte]{}
	}
	return weak.Make(&image[0])
}

// wrote notes the write that made the image after out of the image before.
func (s *sqlSteps) wrote(m *Machine, before, after []byte, now uint64, sql string, args []byte) {
	last := s.made[placeOf(before)]
	if !bytes.Equal(before, after) {
		last = &sqlStep{before: last, what: m.rows(before, now, sql, args, s.room)}
		for _, r := range last.what.Rows {
			s.room -= r.Size()
		}
	}
	s.made[placeOf(after)] = last
}

// upTo is what changed from the image the call found to this one.
func (s *sqlSteps) upTo(image []byte) (all SQLChanges) {
	last, known := s.made[placeOf(image)]
	if !known {
		return SQLChanges{Copy: CopyUntold}
	}
	var steps []*sqlStep
	for ; last != nil; last = last.before {
		steps = append(steps, last)
	}
	for _, step := range slices.Backward(steps) {
		all.add(step.what)
	}
	return all
}
