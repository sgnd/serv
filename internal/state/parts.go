package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
)

// Data that is larger than an entry comes in parts: the code of an app, and a
// large blob. Each part names the SHA-256 of the whole and where in it it
// goes. The part at 0 begins an upload and drops what an earlier one left at
// the same place; another one has to follow the last. The code of an app has
// one place, so the deploy that began last counts. For blobs each account that
// writes has a place of its own, so nobody can touch the parts of another.

// MaxBlob is the most bytes of one blob. A machine holds its parts and the
// whole for a moment when the last one comes: twice as much.
const MaxBlob = 16 << 20

// partsKept is how many seconds the parts of a blob are kept after the last
// one that came: time for a person to see that an upload stopped, and to give
// the blob again.
const partsKept = 24 * 60 * 60

// ErrOtherUpload is a part of a blob that does not follow the last one of its
// account: the account began another blob since, it never began this one, or
// the parts ran out. It changes nothing.
var ErrOtherUpload = errors.New("this part does not follow the last one: the account began another blob since, or the parts before it ran out")

// ErrBadBlob means that the parts of a blob are not the data of the hash they
// name. They are dropped.
var ErrBadBlob = errors.New("the parts of the blob do not match its hash; they are dropped")

// place is where the parts of an upload wait: the key of what is known of it,
// and what the keys of its parts begin with.
type place struct{ about, parts string }

var ofApp = place{pApp + "parts", pApp + "part"}

// ofBlob is the place of the blob that an account writes: its 20 bytes.
func ofBlob(account string) place { return place{pOpen + account, pPart + account} }

func (p place) part(i uint64) string {
	return string(binary.BigEndian.AppendUint64([]byte(p.parts), i))
}

// upload is data of which parts came: the hash of the whole, how many parts
// and their size, and the second at which they run out.
type upload struct {
	sum        [32]byte
	many, size uint64
	end        uint64
}

// upload tells what waits at a place, if anything.
func (f *flat) upload(at place) (upload, bool) {
	v, ok := f.get(at.about)
	if !ok {
		return upload{}, false
	}
	return upload{
		sum:  [32]byte(v),
		many: binary.BigEndian.Uint64(v[32:]),
		size: binary.BigEndian.Uint64(v[40:]),
		end:  endOf(at.about, v),
	}, true
}

// addPart keeps one more part of the data of hash sum, which goes at offset.
// Parts that wait run out at the second end. It reports false, and changes
// nothing, when the part does not follow what is there at the second now.
func (f *flat) addPart(at place, sum [32]byte, offset uint64, part []byte, now, end uint64) bool {
	u, ok := f.upload(at)
	if offset == 0 {
		f.dropParts(at)
		u = upload{sum: sum}
	} else if !ok || now >= u.end || u.sum != sum || u.size != offset {
		return false
	}
	f.set(at.part(u.many), bytes.Clone(part))
	about := binary.BigEndian.AppendUint64(bytes.Clone(sum[:]), u.many+1)
	about = binary.BigEndian.AppendUint64(about, offset+uint64(len(part)))
	if end != never {
		about = binary.BigEndian.AppendUint64(about, end)
	}
	f.set(at.about, about)
	return true
}

// join puts the parts at a place together and drops them. right is false when
// that is not the data of the hash they name.
func (f *flat) join(at place) (data []byte, right bool) {
	u, _ := f.upload(at)
	data = make([]byte, 0, u.size)
	for i := range u.many {
		data = append(data, f.at(at.part(i))...)
	}
	f.dropParts(at)
	return data, sha256.Sum256(data) == u.sum
}

// dropParts drops what waits at a place. It is the work of a few values,
// however many parts there are.
func (f *flat) dropParts(at place) {
	u, ok := f.upload(at)
	if !ok {
		return
	}
	f.cut(at.parts+"\x00", at.parts+"\x01", int(u.many)) // the number of a part begins with a zero
	f.del(at.about)
}

// partsOf tells how many parts of data, each but the last of MaxValue bytes,
// wait at a place at the second now: 0 when what waits is anything else.
func (f *flat) partsOf(at place, data []byte, now uint64) int {
	u, ok := f.upload(at)
	size := uint64(len(data))
	if !ok || now >= u.end || u.sum != sha256.Sum256(data) || u.many > (size+MaxValue-1)/MaxValue || u.size != min(u.many*MaxValue, size) {
		return 0
	}
	i := uint64(0)
	for part := range slices.Chunk(data, MaxValue) {
		if i == u.many {
			break
		}
		if !bytes.Equal(f.at(at.part(i)), part) {
			return 0
		}
		i++
	}
	return int(u.many)
}

// EncodeApp gives the entries that make code the app, in the order they are
// written: its parts, then the commit.
func EncodeApp(code []byte) [][]byte {
	sum := sha256.Sum256(code)
	var entries [][]byte
	for i, part := range slices.Collect(slices.Chunk(code, MaxValue)) {
		entries = append(entries, EncodeAppChunk(sum, uint64(i)*MaxValue, part))
	}
	return append(entries, EncodeAppCommit(sum, uint64(len(code))))
}

// EncodeAppChunk is the part of the code of hash sum that begins at offset.
// A part at offset 0 begins a deploy.
func EncodeAppChunk(sum [32]byte, offset uint64, part []byte) []byte {
	return field(binary.AppendUvarint(field([]byte{OpAppChunk}, sum[:]), offset), part)
}

// EncodeAppCommit makes the code of hash sum and size bytes the app, once
// all its parts came.
func EncodeAppCommit(sum [32]byte, size uint64) []byte {
	return binary.AppendUvarint(field([]byte{OpAppCommit}, sum[:]), size)
}

// EncodeBlob gives the entries that keep data as a blob, in the order they are
// written. One that fits an entry is one; of a larger one each is a part, and
// the blob is there from the last one on.
func EncodeBlob(data []byte) [][]byte {
	if len(data) <= MaxValue {
		return [][]byte{EncodeBlobPut(data)}
	}
	sum := sha256.Sum256(data)
	var entries [][]byte
	for i, part := range slices.Collect(slices.Chunk(data, MaxValue)) {
		entries = append(entries, EncodeBlobPart(sum, uint64(len(data)), uint64(i)*MaxValue, part))
	}
	return entries
}

// EncodeBlobPart is the part that begins at offset of the blob of hash sum
// and size bytes. A part at offset 0 begins an upload; the one that ends at
// size keeps the blob.
func EncodeBlobPart(sum [32]byte, size, offset uint64, part []byte) []byte {
	return field(binary.AppendUvarint(binary.AppendUvarint(field([]byte{OpBlobPart}, sum[:]), size), offset), part)
}

// PartsOf tells how many of the first entries of EncodeApp(code) need not be
// written: the deploy that began last is of this code, and broke off after
// them. It is 0 when there is no such deploy, or a part is not that of code.
func (m *Machine) PartsOf(code []byte) int { return m.data.partsOf(ofApp, code, 0) }

// BlobPartsOf is the same of EncodeBlob(data), for what account wrote, at the
// second now.
func (m *Machine) BlobPartsOf(account [20]byte, data []byte, now uint64) int {
	n := m.data.partsOf(ofBlob(string(account[:])), data, now)
	if n*MaxValue >= len(data) {
		return 0 // all of it, under another size: no entry is left that would keep it
	}
	return n
}

// blobPart is what an entry of OpBlobPart says.
type blobPart struct {
	sum          [32]byte
	size, offset uint64
	part         []byte
}

// blobPart reads one, and refuses what no state would take.
func (r *reader) blobPart() (blobPart, error) {
	p := blobPart{sum: r.hash(), size: r.uvarint(), offset: r.uvarint(), part: r.value()}
	switch {
	case !r.done():
		return p, r.fail()
	case len(p.part) == 0:
		return p, fmt.Errorf("%w: a part of the blob is empty", ErrBadEntry)
	case p.size > MaxBlob:
		return p, fmt.Errorf("%w: a blob above %d bytes", ErrBadEntry, MaxBlob)
	case p.offset > p.size || uint64(len(p.part)) > p.size-p.offset:
		return p, fmt.Errorf("%w: a part that goes beyond the end of its blob", ErrBadEntry)
	}
	return p, nil
}

// putPart carries out an entry of OpBlobPart that account sent.
func (m *Machine) putPart(account [20]byte, now uint64, r *reader) (Result, error) {
	p, err := r.blobPart()
	if err != nil {
		return Result{}, err
	}
	at, end := ofBlob(string(account[:])), uint64(never)
	if now < never-partsKept {
		end = now + partsKept
	}
	if !m.data.addPart(at, p.sum, p.offset, p.part, now, end) {
		return Result{}, ErrOtherUpload
	}
	if p.offset+uint64(len(p.part)) < p.size {
		return Result{Found: true}, nil
	}
	blob, right := m.data.join(at)
	if !right {
		return Result{}, ErrBadBlob
	}
	m.data.set(pBlob+string(p.sum[:]), blob)
	return Result{Value: p.sum[:], Found: true}, nil
}
