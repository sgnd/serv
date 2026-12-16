// Package state is the deterministic machine behind every serv service.
// Key-value store, cache, queue and blob store are all views of one flat map
// that is changed only by log entries. Two machines that apply the same
// entries hold the same map and report the same root.
package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/sgnd/serv/internal/chain"
)

// Operations. The first byte of an entry names the operation; the fields
// follow, each as a uvarint length and its bytes. A TTL is a bare uvarint.
const (
	OpKVSet     byte = 1 // key, value
	OpKVDel     byte = 2 // key
	OpCacheSet  byte = 3 // key, value, ttl seconds
	OpQueuePush byte = 4 // queue name, message
	OpQueuePop  byte = 5 // queue name
	OpBlobPut   byte = 6 // data
)

const (
	MaxKey   = 256
	MaxValue = 48 << 10
)

var ErrBadEntry = errors.New("bad entry")

// Prefixes of the flat map. A NUL separates the prefix from the key, and a
// queue name from its index, so names must not contain NUL.
const (
	pKV    = "k\x00"
	pCache = "c\x00" // value: expiry (8 bytes) ‖ data
	pQueue = "q\x00" // key: name ‖ NUL ‖ index (8 bytes)
	pMeta  = "m\x00" // value: head index (8 bytes) ‖ tail index (8 bytes)
	pBlob  = "b\x00" // key: sha256 of the data
)

// Machine holds the state of one app. The zero value is an empty machine.
// It is not safe for concurrent use.
type Machine struct {
	data map[string][]byte
}

// Result is what an applied entry gave back to its sender.
type Result struct {
	Value []byte // popped message, or blob hash
	Found bool   // false when a pop found the queue empty
}

func EncodeKVSet(key string, value []byte) []byte {
	return field(field([]byte{OpKVSet}, []byte(key)), value)
}

func EncodeKVDel(key string) []byte { return field([]byte{OpKVDel}, []byte(key)) }

func EncodeCacheSet(key string, value []byte, ttl uint64) []byte {
	return binary.AppendUvarint(field(field([]byte{OpCacheSet}, []byte(key)), value), ttl)
}

func EncodeQueuePush(name string, msg []byte) []byte {
	return field(field([]byte{OpQueuePush}, []byte(name)), msg)
}

func EncodeQueuePop(name string) []byte { return field([]byte{OpQueuePop}, []byte(name)) }

func EncodeBlobPut(data []byte) []byte { return field([]byte{OpBlobPut}, data) }

func field(b, f []byte) []byte {
	return append(binary.AppendUvarint(b, uint64(len(f))), f...)
}

// Apply changes the state by one log entry. An entry that cannot be decoded
// changes nothing and returns ErrBadEntry: the log may hold anything, and
// every machine must treat a bad entry the same way.
func (m *Machine) Apply(e chain.Entry) (Result, error) {
	if len(e.Data) == 0 {
		return Result{}, fmt.Errorf("%w: empty", ErrBadEntry)
	}
	r := reader{b: e.Data[1:]}
	switch e.Data[0] {
	case OpKVSet:
		key, val := r.name(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		m.set(pKV+key, val)
	case OpKVDel:
		key := r.name()
		if !r.done() {
			return Result{}, r.fail()
		}
		delete(m.data, pKV+key)
	case OpCacheSet:
		key, val, ttl := r.name(), r.value(), r.uvarint()
		if !r.done() {
			return Result{}, r.fail()
		}
		expiry := e.Time + ttl
		if expiry < e.Time {
			expiry = ^uint64(0)
		}
		m.set(pCache+key, append(binary.BigEndian.AppendUint64(nil, expiry), val...))
	case OpQueuePush:
		name, msg := r.name(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		head, tail := m.queueBounds(name)
		m.set(queueKey(name, tail), msg)
		m.setQueueBounds(name, head, tail+1)
	case OpQueuePop:
		name := r.name()
		if !r.done() {
			return Result{}, r.fail()
		}
		head, tail := m.queueBounds(name)
		if head == tail {
			return Result{}, nil
		}
		k := queueKey(name, head)
		msg := m.data[k]
		delete(m.data, k)
		m.setQueueBounds(name, head+1, tail)
		return Result{Value: msg, Found: true}, nil
	case OpBlobPut:
		data := r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		sum := sha256.Sum256(data)
		m.set(pBlob+string(sum[:]), data)
		return Result{Value: sum[:], Found: true}, nil
	default:
		return Result{}, fmt.Errorf("%w: unknown operation %d", ErrBadEntry, e.Data[0])
	}
	return Result{Found: true}, nil
}

// KV returns the value stored under key.
func (m *Machine) KV(key string) ([]byte, bool) {
	v, ok := m.data[pKV+key]
	return bytes.Clone(v), ok
}

// Cache returns the cached value of key while now (seconds) is before its expiry.
func (m *Machine) Cache(key string, now uint64) ([]byte, bool) {
	v, ok := m.data[pCache+key]
	if !ok || now >= binary.BigEndian.Uint64(v) {
		return nil, false
	}
	return bytes.Clone(v[8:]), true
}

// QueueLen returns the number of messages waiting in the queue.
func (m *Machine) QueueLen(name string) uint64 {
	head, tail := m.queueBounds(name)
	return tail - head
}

// Blob returns the data whose SHA-256 is sum.
func (m *Machine) Blob(sum [32]byte) ([]byte, bool) {
	v, ok := m.data[pBlob+string(sum[:])]
	return bytes.Clone(v), ok
}

// Root is a hash of the whole state. Equal roots mean equal state.
func (m *Machine) Root() chain.Hash {
	keys := make([]string, 0, len(m.data))
	for k := range m.data {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	h := sha256.New()
	var n [binary.MaxVarintLen64]byte
	for _, k := range keys {
		v := m.data[k]
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(k)))])
		h.Write([]byte(k))
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(v)))])
		h.Write(v)
	}
	return chain.Hash(h.Sum(nil))
}

func (m *Machine) set(k string, v []byte) {
	if m.data == nil {
		m.data = make(map[string][]byte)
	}
	m.data[k] = bytes.Clone(v)
}

func queueKey(name string, i uint64) string {
	return string(binary.BigEndian.AppendUint64([]byte(pQueue+name+"\x00"), i))
}

func (m *Machine) queueBounds(name string) (head, tail uint64) {
	v, ok := m.data[pMeta+name]
	if !ok {
		return 0, 0
	}
	return binary.BigEndian.Uint64(v), binary.BigEndian.Uint64(v[8:])
}

func (m *Machine) setQueueBounds(name string, head, tail uint64) {
	m.set(pMeta+name, binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, head), tail))
}

// reader decodes the fields of an entry and remembers the first failure.
type reader struct {
	b   []byte
	err string
}

func (r *reader) uvarint() uint64 {
	if r.err != "" {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.err = "truncated number"
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) bytes(limit int, what string) []byte {
	n := r.uvarint()
	if r.err != "" {
		return nil
	}
	if n > uint64(limit) {
		r.err = what + " too long"
		return nil
	}
	if n > uint64(len(r.b)) {
		r.err = "truncated " + what
		return nil
	}
	f := r.b[:n]
	r.b = r.b[n:]
	return f
}

// name reads a key or queue name: 1 to MaxKey bytes, no NUL.
func (r *reader) name() string {
	f := r.bytes(MaxKey, "name")
	if r.err == "" && (len(f) == 0 || bytes.IndexByte(f, 0) >= 0) {
		r.err = "name is empty or holds NUL"
	}
	return string(f)
}

func (r *reader) value() []byte { return r.bytes(MaxValue, "value") }

func (r *reader) done() bool {
	if r.err == "" && len(r.b) != 0 {
		r.err = "trailing bytes"
	}
	return r.err == ""
}

func (r *reader) fail() error { return fmt.Errorf("%w: %s", ErrBadEntry, r.err) }
