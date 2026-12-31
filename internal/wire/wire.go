// Package wire speaks the protocols of other services, so that the clients
// and drivers people have can use those of serv: Redis in front of the cache
// and the queue, Postgres in front of the SQL database. It reads and writes
// bytes and nothing else. A node puts it behind a network address, and the
// machine of an app behind a port the app's own program connects to.
package wire

import (
	"context"
	"io"

	"github.com/sgnd/serv/internal/state"
)

// Writer is where answers go.
type Writer interface {
	io.Writer
	io.ByteWriter
}

// Refused is the error of a Write to an app that is not served now, and says
// why, as Unpaid does.
type Refused string

func (r Refused) Error() string { return string(r) }

// Store is what a client works on.
type Store interface {
	// Now is the second by which is told what has run out.
	Now() uint64
	// Unpaid says why the app is not served now, or nothing.
	Unpaid() string
	// Redis carries out commands of Redis, all of them or with an error
	// none, and returns the answers of the protocol one after another, and
	// the work in steps. The names of the commands are there, and have as
	// many words as they take: see state.RedisCommand.
	Redis(ctx context.Context, commands [][][]byte) (reply []byte, work uint64, err error)
	SQLQuery(sql string, args []byte) (answer []byte, err error)
	SQLColumns(sql string) (columns []string, reads bool, err error)
	// Write carries out an entry of the log, see the Encode functions of
	// package state.
	Write(ctx context.Context, entry []byte) (state.Result, error)
}

// Database is a Store nobody else writes to while a message is answered. Its
// SQL database can be taken out, changed and put back whole: that makes
// transactions.
type Database interface {
	Store
	SQLImage() []byte
	SQLWork() uint64 // see state.SQLStore
	SetSQLImage(image []byte)
	SQLExecOn(image []byte, sql string, args []byte) (newImage, answer []byte, err error)
	SQLQueryOn(image []byte, sql string, args []byte) (answer []byte, err error)
	SQLColumnsOn(image []byte, sql string) (columns []string, reads bool, err error)
}
