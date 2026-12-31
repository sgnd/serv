// Package chain is the seam between serv and a blockchain. A chain gives each
// app one ordered, append-only log; everything else in serv is derived from it.
package chain

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"sync"
	"time"
)

// MaxEntrySize bounds the data of one log entry. It stays well under the
// transaction size limit of common EVM nodes (128 KiB).
const MaxEntrySize = 64 << 10

var (
	ErrEntryTooLarge = errors.New("entry too large")
	ErrEmptyEntry    = errors.New("entry is empty")
	// ErrSent means that something was sent to the chain and that nobody knows
	// yet what became of it: it may still count. Who sends the same again may
	// have both, and pays for both.
	ErrSent = errors.New("it was sent to the chain and may still count: look for it before you send the same again")
	// ErrMoved means that the block the head of an app was read at is not on
	// the chain any more: the entries just read are not used. The next head is
	// read at a block of the chain as it is now.
	ErrMoved = errors.New("the chain moved to another branch while the log was read")
)

type (
	AppID   [32]byte
	Address [20]byte
	Hash    [32]byte
)

// Entry is one record of an app's log, with the facts the chain attaches to it.
type Entry struct {
	Seq    uint64  // position in the app's log, from 0
	Time   uint64  // block timestamp, seconds
	Sender Address // account that appended it
	Data   []byte
}

// Link returns the head of a log after e is appended to a log whose head was
// prev. contracts/ServLog.sol computes the same value:
// sha256(prev ‖ seq ‖ time ‖ sender ‖ sha256(data)).
func Link(prev Hash, e Entry) Hash {
	d := sha256.Sum256(e.Data)
	buf := make([]byte, 0, 32+8+8+20+32)
	buf = append(buf, prev[:]...)
	buf = binary.BigEndian.AppendUint64(buf, e.Seq)
	buf = binary.BigEndian.AppendUint64(buf, e.Time)
	buf = append(buf, e.Sender[:]...)
	buf = append(buf, d[:]...)
	return sha256.Sum256(buf)
}

// Chain is what serv needs from a blockchain.
type Chain interface {
	// Append adds data to the app's log and returns the entry as the chain
	// recorded it.
	Append(ctx context.Context, app AppID, sender Address, data []byte) (Entry, error)
	// Read returns up to limit entries starting at seq from, in order.
	Read(ctx context.Context, app AppID, from uint64, limit int) ([]Entry, error)
	// Head returns the number of entries and the head hash of the app's log.
	Head(ctx context.Context, app AppID) (count uint64, head Hash, err error)
}

// Mem is a Chain held in memory, for local development and tests. It follows
// the rules of contracts/ServLog.sol.
type Mem struct {
	// Now returns the block timestamp. Nil means the wall clock.
	Now func() uint64

	mu   sync.Mutex
	logs map[AppID]*memLog
}

type memLog struct {
	entries []Entry
	head    Hash
}

func (m *Mem) Append(_ context.Context, app AppID, sender Address, data []byte) (Entry, error) {
	if len(data) == 0 {
		return Entry{}, ErrEmptyEntry
	}
	if len(data) > MaxEntrySize {
		return Entry{}, fmt.Errorf("%w: %d bytes, limit %d", ErrEntryTooLarge, len(data), MaxEntrySize)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logs == nil {
		m.logs = make(map[AppID]*memLog)
	}
	l := m.logs[app]
	if l == nil {
		l = &memLog{}
		m.logs[app] = l
	}
	now := uint64(time.Now().Unix())
	if m.Now != nil {
		now = m.Now()
	}
	e := Entry{Seq: uint64(len(l.entries)), Time: now, Sender: sender, Data: append([]byte(nil), data...)}
	l.entries = append(l.entries, e)
	l.head = Link(l.head, e)
	return copyEntry(e), nil
}

func (m *Mem) Read(_ context.Context, app AppID, from uint64, limit int) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.logs[app]
	if l == nil || from >= uint64(len(l.entries)) || limit <= 0 {
		return nil, nil
	}
	end := min(from+uint64(limit), uint64(len(l.entries)))
	out := make([]Entry, 0, end-from)
	for _, e := range l.entries[from:end] {
		out = append(out, copyEntry(e))
	}
	return out, nil
}

func (m *Mem) Head(_ context.Context, app AppID) (uint64, Hash, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	l := m.logs[app]
	if l == nil {
		return 0, Hash{}, nil
	}
	return uint64(len(l.entries)), l.head, nil
}

func copyEntry(e Entry) Entry {
	e.Data = append([]byte(nil), e.Data...)
	return e
}

// String is the address as 0x and 40 hex characters.
func (a Address) String() string { return "0x" + hex.EncodeToString(a[:]) }
