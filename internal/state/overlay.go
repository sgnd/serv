package state

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// overlay is the Store of one call: reads fall through to the machine,
// writes wait in a map. A nil value marks a deleted key.
type overlay struct {
	m      *Machine
	writes map[string][]byte
	// gone are the queues of the machine that ran out and whose messages go,
	// before the writes come: see flat.drop.
	gone map[string]bool
	now  uint64 // the time of the call, for the SQL service
	size uint64 // bytes written so far, without the database
	work uint64 // see SQLWork
}

var _ Services = (*overlay)(nil) // a runner asks the Store of a call for them

// MaxWritten is the most bytes one call may write, the database aside: every
// write counts, also one over another, and so does the place of a value that
// runs out in the order of those.
const MaxWritten = 64 << 20

// grows counts n bytes that a call is about to write.
func (o *overlay) grows(n int) error {
	if o.size += uint64(n) + 64; o.size > MaxWritten {
		return fmt.Errorf("one call writes at most %d bytes", MaxWritten)
	}
	return nil
}

// commit makes the writes those of the machine.
func (o *overlay) commit() {
	for name := range o.gone {
		o.m.data.drop(name)
	}
	for k, v := range o.writes {
		if v == nil {
			o.m.data.del(k)
		} else {
			o.m.data.set(k, v)
		}
	}
}

// SQLImage is the database as the call sees it.
func (o *overlay) SQLImage() []byte {
	if image, ok := o.writes[pSQL+"main"]; ok {
		return image
	}
	return o.m.data.at(pSQL + "main")
}

// SetSQLImage puts another database in its place.
func (o *overlay) SetSQLImage(image []byte) { o.writes[pSQL+"main"] = image }

func (o *overlay) SQLSize() int { return len(o.SQLImage()) }

// SQLWork implements SQLStore.
func (o *overlay) SQLWork() uint64 {
	work := o.work
	o.work = 0
	return work
}

var errNoSQL = fmt.Errorf("%w: this machine has no SQL service", ErrSQL)

// told is an error of the SQL service as a client is told it.
func told(err error) error {
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSQL, err)
	}
	return nil
}

func (o *overlay) SQLQuery(sql string, args []byte) ([]byte, error) {
	return o.SQLQueryOn(o.SQLImage(), sql, args)
}

func (o *overlay) SQLColumns(sql string) ([]string, bool, error) {
	return o.SQLColumnsOn(o.SQLImage(), sql)
}

func (o *overlay) SQLExec(sql string, args []byte) ([]byte, error) {
	image, answer, err := o.SQLExecOn(o.SQLImage(), sql, args)
	if err == nil {
		o.SetSQLImage(image)
	}
	return answer, err
}

// SQLQueryOn, SQLColumnsOn and SQLExecOn work on a database that was taken
// out with SQLImage.
func (o *overlay) SQLQueryOn(image []byte, sql string, args []byte) ([]byte, error) {
	if o.m.SQL == nil {
		return nil, errNoSQL
	}
	answer, work, err := o.m.SQL.Query(image, o.now, sql, args)
	o.work += work
	return answer, told(err)
}

func (o *overlay) SQLColumnsOn(image []byte, sql string) ([]string, bool, error) {
	if o.m.SQL == nil {
		return nil, false, errNoSQL
	}
	columns, reads, work, err := o.m.SQL.Columns(image, o.now, sql)
	o.work += work
	return columns, reads, told(err)
}

func (o *overlay) SQLExecOn(image []byte, sql string, args []byte) (newImage, answer []byte, err error) {
	if o.m.SQL == nil {
		return nil, nil, errNoSQL
	}
	newImage, answer, work, err := o.m.SQL.Exec(image, o.now, sql, args)
	o.work += work
	return newImage, answer, told(err)
}

// Now is the time of the call.
func (o *overlay) Now() uint64 { return o.now }

// Unpaid is for what asks from outside: a call that runs is paid for.
func (o *overlay) Unpaid() string { return "" }

// Write carries out an entry for the database as a part of the call.
func (o *overlay) Write(_ context.Context, entry []byte) (Result, error) {
	if len(entry) > 0 {
		switch entry[0] {
		case OpSQL:
			r := reader{b: entry[1:]}
			sql, args := r.value(), r.value()
			if !r.done() {
				return Result{}, r.fail()
			}
			answer, err := o.SQLExec(string(sql), args)
			return Result{Value: answer, Found: err == nil}, err
		}
	}
	return Result{}, fmt.Errorf("%w: not for a call", ErrBadEntry)
}

func (o *overlay) get(key string) ([]byte, bool) {
	if v, ok := o.writes[key]; ok {
		return v, v != nil
	}
	if name, ok := strings.CutPrefix(key, pQueue); ok && o.gone[name[:len(name)-9]] { // NUL and the index
		return nil, false
	}
	return o.m.get(key)
}

// drop is for a queue that ran out. The call itself wrote nothing to it: what
// it writes has not run out.
func (o *overlay) drop(name string) {
	if o.gone == nil {
		o.gone = map[string]bool{}
	}
	o.gone[name] = true
}

func (o *overlay) begin() uint64 { return o.m.begin() }

func (o *overlay) put(key string, value []byte) { o.writes[key] = append([]byte{}, value...) } // never nil: nil means deleted

// del removes a value. Only of one that the machine has is it noted that it
// is gone: there are no more such notes than values.
func (o *overlay) del(key string) {
	if _, there := o.m.data.get(key); there {
		o.writes[key] = nil
	} else {
		delete(o.writes, key)
	}
}

func (o *overlay) Keys(prefix string) ([]string, int) {
	var keys []string
	prefix = pKV + prefix
	for k := range o.m.data.from(prefix) {
		if _, changed := o.writes[k]; !changed {
			keys = append(keys, k[len(pKV):])
		}
	}
	for k, v := range o.writes {
		if v != nil && strings.HasPrefix(k, prefix) {
			keys = append(keys, k[len(pKV):])
		}
	}
	slices.Sort(keys) // the order of a map is not the same twice
	return keys, o.m.data.len + len(o.writes)
}

// List implements Services. It looks at every write of the call, which are in
// no order, and of the machine only at the keys it passes.
func (o *overlay) List(prefix, after string, yield func(key string) bool) (looked int) {
	start := prefix
	if after >= prefix {
		start = after + "\x00" // the first key there can be after it
	}
	prefix, start = pKV+prefix, pKV+start
	var written []string
	for k, v := range o.writes {
		if v != nil && k >= start && strings.HasPrefix(k, prefix) {
			written = append(written, k)
		}
	}
	slices.Sort(written)
	looked = len(o.writes)
	for k := range o.m.data.since(start) {
		if !strings.HasPrefix(k, prefix) {
			break
		}
		looked++
		for len(written) > 0 && written[0] < k {
			if !yield(written[0][len(pKV):]) {
				return looked
			}
			written = written[1:]
		}
		if _, changed := o.writes[k]; !changed && !yield(k[len(pKV):]) {
			return looked
		}
	}
	for _, k := range written {
		if !yield(k[len(pKV):]) {
			break
		}
	}
	return looked
}

// enter carries out an entry for one of the services as a part of the call,
// so that it takes, refuses and writes the same as from the log. beside is what
// the machine holds for it beside its bytes.
func (o *overlay) enter(entry []byte, beside int) (Result, error) {
	if err := o.grows(len(entry) + beside); err != nil {
		return Result{}, err
	}
	return serve(o, o.now, entry)
}

// CacheGet implements Services.
func (o *overlay) CacheGet(key string) ([]byte, bool) { return cached(o, key, o.now) }

// CacheSet implements Services.
func (o *overlay) CacheSet(key string, value []byte, ttl uint64) error {
	if ttl == 0 {
		return errors.New("a cached value is kept for 1 second or more")
	}
	_, err := o.enter(EncodeCacheSet(key, value, ttl), endSize+len(pCache)+len(key))
	return err
}

// QueuePush implements Services.
func (o *overlay) QueuePush(name string, message []byte) error {
	_, err := o.enter(EncodeQueuePush(name, message), 0)
	return err
}

// QueuePop implements Services.
func (o *overlay) QueuePop(name string, room int) ([]byte, bool, error) {
	if head, tail, _ := queueBounds(o, name, o.now); head != tail {
		if message, _ := o.get(queueKey(name, head)); len(message) > room {
			return message, true, nil
		}
	}
	r, err := o.enter(EncodeQueuePop(name), 0)
	return r.Value, r.Found, err
}

// BlobGet implements Services.
func (o *overlay) BlobGet(sum [32]byte) ([]byte, bool) {
	return o.get(pBlob + string(sum[:]))
}

// BlobPut implements Services. A call is one piece of work, whatever it writes:
// its blob needs no parts, and may be larger than an entry.
func (o *overlay) BlobPut(data []byte) ([32]byte, error) {
	if len(data) > MaxBlob {
		return [32]byte{}, fmt.Errorf("a blob of %d bytes is above the limit of %d", len(data), MaxBlob)
	}
	entry := binary.AppendUvarint([]byte{OpBlobPut}, uint64(len(data))) // and the data: it counts as from the log
	if err := o.grows(len(entry) + len(data)); err != nil {
		return [32]byte{}, err
	}
	sum := sha256.Sum256(data)
	o.put(pBlob+string(sum[:]), data)
	return sum, nil
}

func (o *overlay) Get(key string) ([]byte, bool) {
	if v, ok := o.writes[pKV+key]; ok {
		return bytes.Clone(v), v != nil
	}
	return o.m.KV(key)
}

// Shared implements Services.
func (o *overlay) Shared(key string) ([]byte, bool) {
	if v, ok := o.writes[pKV+key]; ok {
		return v, v != nil
	}
	return o.m.data.get(pKV + key)
}

func (o *overlay) Set(key string, value []byte) error {
	if err := checkAppKey(key); err != nil {
		return err
	}
	if len(value) > MaxAppValue {
		return fmt.Errorf("value of %d bytes is above the limit of %d", len(value), MaxAppValue)
	}
	if err := o.grows(len(key) + len(value)); err != nil {
		return err
	}
	o.writes[pKV+key] = append([]byte{}, value...) // never nil: nil means deleted
	return nil
}

func (o *overlay) Del(key string) error {
	if err := checkAppKey(key); err != nil {
		return err
	}
	o.del(pKV + key)
	return nil
}

// Scratch is a Store of an app without any data, for a trial outside the
// chain: what is written to it stays in it.
func Scratch(sql SQLEngine, now uint64) SQLStore {
	return &overlay{m: &Machine{SQL: sql}, writes: make(map[string][]byte), now: now}
}
