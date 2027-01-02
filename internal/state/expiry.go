package state

import (
	"encoding/binary"
	"strings"
)

// flat is the flat map of a machine, and beside it the order in which its
// values run out. That order is made from the values, at every change of one,
// so it is not in the root, and a copy of a flat is a picture as one of a
// table is.
type flat struct {
	table
	// ends has a key for each value that runs out: the second (8 bytes) ‖ its
	// key in the map. A queue runs out with its meta, and the parts of a blob
	// with what is known of them.
	ends table
}

// expireEach is how many values that ran out an entry takes out of the state,
// beside as many as it added that will run out: see Machine.Apply.
const expireEach = 256

// endSize is what the order of ends holds of a value beside its key.
const endSize = 64 + 8

// endOf is the second at which the value of key runs out, never for one that
// stays.
func endOf(key string, value []byte) uint64 {
	var at int
	switch {
	case strings.HasPrefix(key, pCache):
		at = 0
	case strings.HasPrefix(key, pRedis):
		at = 1
	case strings.HasPrefix(key, pMeta):
		at = 16
	case strings.HasPrefix(key, pOpen):
		at = 48
	default:
		return never
	}
	if len(value) < at+8 {
		return never
	}
	return binary.BigEndian.Uint64(value[at:])
}

func endKey(end uint64, key string) string {
	return string(binary.BigEndian.AppendUint64(nil, end)) + key
}

// set keeps value itself: nobody may change it afterwards.
func (f *flat) set(key string, value []byte) {
	f.ending(key, endOf(key, value))
	f.table.set(key, value)
}

func (f *flat) del(key string) {
	f.ending(key, never)
	f.table.del(key)
}

// ending puts key, whose value is still the one before, where its new end is
// in the order.
func (f *flat) ending(key string, end uint64) {
	was := endOf(key, f.at(key))
	if was == end {
		return
	}
	if was != never {
		f.ends.del(endKey(was, key))
	}
	if end != never {
		f.ends.set(endKey(end, key), nil)
	}
}

// drop takes out the messages of a queue, but not its meta. It is the work of
// a few values, however many messages there are.
func (f *flat) drop(name string) {
	meta, ok := f.get(pMeta + name)
	if !ok {
		return
	}
	head, tail := binary.BigEndian.Uint64(meta), binary.BigEndian.Uint64(meta[8:])
	// All of this name and no other: a name has no NUL.
	f.cut(pQueue+name+"\x00", pQueue+name+"\x01", int(tail-head))
}

// expire takes out what ran out by the second now, what ran out first before
// the rest, and at most this many values. A queue counts as one, and so do the
// parts of a blob.
func (f *flat) expire(now uint64, most int) {
	for k := range f.ends.since("") { // of the order as it is here: a table can change meanwhile
		if most == 0 || binary.BigEndian.Uint64([]byte(k)) > now {
			return
		}
		most--
		key := k[8:]
		if name, ok := strings.CutPrefix(key, pMeta); ok {
			f.drop(name)
		}
		if account, ok := strings.CutPrefix(key, pOpen); ok {
			f.dropParts(ofBlob(account))
		}
		f.del(key)
	}
}

// ranOut reports whether there is a queue of this name whose time is over.
func ranOut(d values, name string, now uint64) bool {
	meta, ok := d.get(pMeta + name)
	return ok && now >= endOf(pMeta+name, meta)
}
