package sqlite3_wasm

// This file is not a part of the original. See README.md.

import (
	"errors"
	"math"
)

// OpWork is what sqlite3_limit and sqlite3_db_status64 of this copy take
// beside their own. As a limit it sets the work that may be done from then
// on, in units of 1000; as a status it tells how much is left, in units of 1.
const OpWork = 1000

// OpSeed is an sqlite3_limit of this copy too: what SQLite takes from chance,
// such as the number of a row after the largest there can be, follows from it.
// It has to be set before the first statement.
const OpSeed = 1001

// stackFloor is how near to its end the stack of SQLite may come. What is
// below it is for functions that use the stack without saying so.
const stackFloor = 4096

// ErrDeep is what a call panics with when a statement needs a deeper stack
// than SQLite has: views on views, with deep expressions. For the database it
// is as ErrSpent.
var ErrDeep = errors.New("sqlite: the statement is nested too deeply")

// ErrSpent is what a call panics with when the work that was allowed is
// done. The database it was about cannot be used after that; to close it and
// its statements frees what they hold.
var ErrSpent = errors.New("sqlite: the work that was allowed is done")

type work struct {
	left  int64
	limit bool // off: the work is not counted against anything
	spent bool
	seed  uint64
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

func (m *Module) deep() {
	m.spent = true
	panic(ErrDeep)
}

// chance fills n bytes with what follows from the seed (splitmix64).
func (m *Module) chance(n, at int32) int32 {
	out := (*m.memory)[uint32(at):][:uint32(n)]
	for i := range out {
		m.seed += 0x9e3779b97f4a7c15
		z := m.seed
		z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
		z = (z ^ z>>27) * 0x94d049bb133111eb
		out[i] = byte(z >> 56)
	}
	return n
}

// allow sets the limit; a negative one takes it away.
func (m *Module) allow(thousands int32) int32 {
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
