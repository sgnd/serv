package sqlite3_wasm

// This file is not a part of the original. See README.md.

import (
	"errors"
	"math"
)

// OpWork is what sqlite3_limit and sqlite3_db_status64 of this copy take
// beside their own. As a limit it sets the work that may be done from then
// on, in units of 1000; -1 is no limit, and below that it counts -1-n units
// of work that a function in Go did. As a status it tells how much is left, in units of 1.
const OpWork = 1000

// ErrSpent is what a call panics with when the work that was allowed is
// done. The database it was about cannot be used after that; to close it and
// its statements frees what they hold.
var ErrSpent = errors.New("sqlite: the work that was allowed is done")

type work struct {
	left  int64
	limit bool // off: the work is not counted against anything
	spent bool
}

// tick counts one turn of a loop.
func (m *Module) tick() {
	if m.left--; m.left < 0 {
		m.over()
	}
}

// moves counts n bytes that are copied or compared at once.
func (m *Module) moves(n int64) {
	if m.left -= n >> 5; m.left < 0 {
		m.over()
	}
}

// reads counts n bytes that are looked at one by one.
func (m *Module) reads(n int) {
	if m.left -= int64(n); m.left < 0 {
		m.over()
	}
}

func (m *Module) over() {
	if !m.limit {
		m.left = math.MaxInt64
		return
	}
	m.spent = true
	panic(ErrSpent)
}

// allow sets the limit, see OpWork.
func (m *Module) allow(thousands int32) int32 {
	if thousands < -1 {
		m.left = max(m.left+int64(thousands)+1, 0) // the next turn of a loop ends it
		return 0
	}
	if m.limit = thousands >= 0; m.limit {
		m.left = int64(thousands) * 1000
	} else {
		m.left = math.MaxInt64
	}
	return 0
}

// tell writes what is left to memory.
func (m *Module) tell(at int32) int32 {
	store64(*m.memory, uint32(at), uint64(max(m.left, 0)))
	return 0
}
