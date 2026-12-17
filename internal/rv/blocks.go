package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
	"slices"
	"sync/atomic"
)

// BlockSize is how much of a file is copied, hashed and kept when a program
// changes a part of it. A file above it is kept in blocks.
const BlockSize = 64 << 10

// blockSteps is the price of a block that is written to beside that of the
// bytes: a copy of it may have to be made. Whether one is made depends on
// who else has the block, so it is paid every time.
const blockSteps = 400

// Blocks is a Files that keeps large files in blocks: with it a program
// writes files above MaxIO, and a change of a file above BlockSize keeps
// only what changed.
type Blocks interface {
	// ReadBlocks gives a file that is kept in blocks. Only the last block
	// is short, and what is missing from a block is zero. The caller does
	// not change them.
	ReadBlocks(name string) (size uint64, blocks [][]byte, ok bool)
	// WriteBlocks keeps a file: the blocks that changed, or all when it was
	// not kept in blocks so far. In the place of each it kept it puts its
	// own memory, which the caller does not change.
	WriteBlocks(name string, size uint64, blocks [][]byte, changed []bool) error
}

// block is a part of a file. It is changed only by the one machine that
// made it.
type block struct {
	data []byte // what is missing up to BlockSize is zero
	sum  atomic.Pointer[blockSum]
}

type blockSum struct {
	hash [32]byte
	crc  uint32
}

func (b *block) sums() *blockSum {
	if b == nil {
		return &blockSum{}
	}
	s := b.sum.Load()
	if s == nil {
		s = &blockSum{sha256.Sum256(b.data), crc32.ChecksumIEEE(b.data)}
		b.sum.Store(s)
	}
	return s
}

// slot is a block in its place in a file.
type slot struct {
	*block       // nil: all zero
	mine    bool // no copy of the machine and no Files has it too
	changed bool // since the file was kept
}

// parts is the content of a file in blocks.
type parts struct {
	size  uint64
	slots []slot
	apart bool   // Files has it in blocks, so those that did not change are there
	lent  bool   // what did not change is memory of the package, which is there once for all
	made  uint64 // bytes that were made for it, places of blocks too; see grew
}

// slotSize is what the place of a block counts for, also when it is empty.
const slotSize = 64

func inBlocks(data []byte) *parts {
	p := &parts{size: uint64(len(data))}
	for part := range slices.Chunk(data, BlockSize) {
		p.slots = append(p.slots, slot{block: &block{data: part}})
	}
	return p
}

func (p *parts) clone() *parts {
	if p == nil {
		return nil
	}
	for i := range p.slots {
		p.slots[i].mine = false
	}
	return &parts{size: p.size, slots: slices.Clone(p.slots), apart: p.apart, lent: p.lent}
}

// read copies what is at pos to out; it must be within the file.
func (p *parts) read(out []byte, pos uint64) {
	for len(out) > 0 {
		at := pos % BlockSize
		n := min(uint64(len(out)), BlockSize-at)
		piece := out[:n]
		if b := p.slots[pos/BlockSize].block; b != nil && at < uint64(len(b.data)) {
			piece = piece[copy(piece, b.data[at:]):]
		}
		clear(piece)
		out, pos = out[n:], pos+n
	}
}

// change gives a block that can be written to up to end.
func (p *parts) change(i, end uint64) *block {
	s := &p.slots[i]
	switch {
	case s.block == nil:
		s.block = &block{}
	case !s.mine:
		s.block = &block{data: slices.Clone(s.block.data)}
	}
	if !s.changed { // not "when it is copied": that depends on who else has the block
		p.made += uint64(len(s.data))
	}
	s.mine, s.changed = true, true
	s.sum.Store(nil)
	if have := uint64(len(s.data)); have < end {
		s.data = append(s.data, make([]byte, end-have)...)
		p.made += end - have
	}
	return s.block
}

// write puts data at pos. It reports how many blocks it touched.
func (p *parts) write(data []byte, pos uint64) (blocks uint64) {
	if end := pos + uint64(len(data)); end > p.size {
		p.resize(end)
	}
	for len(data) > 0 {
		at := pos % BlockSize
		n := min(uint64(len(data)), BlockSize-at)
		if s := &p.slots[pos/BlockSize]; s.block == nil && allZero(data[:n]) { // as it is
			s.changed = true
			data, pos = data[n:], pos+n
			blocks++
			continue
		}
		copy(p.change(pos/BlockSize, at+n).data[at:], data[:n])
		data, pos = data[n:], pos+n
		blocks++
	}
	return blocks
}

func allZero(data []byte) bool {
	for len(data) >= 8 {
		if binary.NativeEndian.Uint64(data) != 0 {
			return false
		}
		data = data[8:]
	}
	for _, b := range data {
		if b != 0 {
			return false
		}
	}
	return true
}

// resize makes the file longer, with zeros, or shorter.
func (p *parts) resize(size uint64) {
	count := (size + BlockSize - 1) / BlockSize
	if have := uint64(len(p.slots)); count > have {
		p.slots = append(p.slots, make([]slot, count-have)...)
		for i := have; i < count; i++ { // Files may have another block there, of before the file was cut off
			p.slots[i].changed = true
		}
		p.made += slotSize * (count - have)
	} else {
		clear(p.slots[count:])
		p.slots = fit(p.slots[:count])
	}
	if at := size % BlockSize; size < p.size && at > 0 {
		if s := p.slots[count-1]; s.block != nil && uint64(len(s.data)) > at {
			b := p.change(count-1, 0)
			b.data = fit(b.data[:at])
		}
	}
	p.size = size
}

// fit gives what was cut to s memory of its own when it is the smaller part
// of what it was cut from: memory counts by its length. So a series of cuts
// copies no more than what is cut off.
func fit[T any](s []T) []T {
	if 2*len(s) >= cap(s) {
		return s
	}
	own := make([]T, len(s)) // slices.Clone can hold on to the old memory when s is empty
	copy(own, s)
	return own
}

// bytes is the whole content, as a copy.
func (p *parts) bytes() []byte {
	out := make([]byte, p.size)
	p.read(out, 0)
	return out
}

// held is how many bytes the blocks have: those that were not kept yet, or
// all.
func (p *parts) held(all bool) (n uint64) {
	for _, s := range p.slots {
		if (all || s.changed) && s.block != nil {
			n += uint64(len(s.data))
		}
	}
	return n
}

// kept notes that Files has it all now, in blocks or as one value.
func (p *parts) kept(apart bool) {
	p.apart, p.lent = apart, false
	for i := range p.slots {
		p.slots[i].changed = false
	}
}

// takeBack has the file hold the blocks as Files does. They are the same.
func (p *parts) takeBack(shared [][]byte) {
	for i, data := range shared {
		if s := &p.slots[i]; s.block != nil && s.mine && len(data) == len(s.data) {
			held := &block{data: data}
			held.sum.Store(s.sum.Load())
			s.block, s.mine = held, false
		}
	}
}

// hash covers the content, and what of it was not kept yet.
func (p *parts) hash() [32]byte {
	h := sha256.New()
	h.Write(binary.BigEndian.AppendUint64([]byte{byte(b2u(p.apart)), byte(b2u(p.lent))}, p.size))
	for _, s := range p.slots {
		sum := s.sums()
		h.Write(sum.hash[:])
		h.Write([]byte{byte(b2u(s.changed))})
	}
	return [32]byte(h.Sum(nil))
}

// crc is a number that is another one when the content is.
func (p *parts) crc() uint32 {
	if len(p.slots) == 1 {
		return p.slots[0].sums().crc // as of one that is only read
	}
	all := binary.BigEndian.AppendUint64(nil, p.size)
	for _, s := range p.slots {
		all = binary.BigEndian.AppendUint32(all, s.sums().crc)
	}
	return crc32.ChecksumIEEE(all)
}

// size is how long the file is.
func (s *stored) size() uint64 {
	if s.parts != nil {
		return s.parts.size
	}
	return uint64(len(s.data))
}

// piece is n bytes at pos, or what there is of them. It is not changed.
func (s *stored) piece(pos, n uint64) []byte {
	size := s.size()
	pos = min(pos, size)
	n = min(n, size-pos)
	if s.parts == nil {
		return s.data[pos : pos+n]
	}
	out := make([]byte, n)
	s.parts.read(out, pos)
	return out
}

// loadFile puts n bytes of a file, from pos on, in memory at addr. Both must
// have them. It can be more than there is room for: then it stops.
func (m *Machine) loadFile(addr uint64, s *stored, pos, n uint64) {
	for at := uint64(0); at < n && m.Halt == Running; at += BlockSize {
		m.Load(addr+at, s.piece(pos+at, min(BlockSize, n-at)))
	}
}

func (s *stored) crc() uint32 {
	if s.parts != nil {
		return s.parts.crc()
	}
	return crc32.ChecksumIEEE(s.data)
}

// resize makes a file that is written to longer or shorter.
func (m *Machine) resize(s *stored, size uint64) {
	if size > s.parts.size {
		// Zeros take no room until they are written to, but a place each.
		m.Cycles += (size - s.parts.size) / BlockSize
	} else {
		m.Cycles += blockSteps + (s.parts.size-size)/BlockSize
	}
	s.parts.resize(size)
	s.dirty = true
	m.grewFile(s.parts)
}

// grewFile counts what was made for a file since it was counted last. New
// memory has its price beside that of writing to it: the system clears it.
func (m *Machine) grewFile(p *parts) {
	n := p.made
	m.Cycles += n / 64
	p.made = 0
	m.grew(n)
}

// look gives a file as whoever has it open left it, or as Files has it.
func (m *Machine) look(name string) (*stored, bool) {
	s := m.opened(name)
	if s == nil {
		return m.fetch(name)
	}
	m.charge(s.size())
	return s, true
}

// fetchSteps is the price of asking Files for a name, also when it has none.
const fetchSteps = 50

// fetch gives a file as Files has it.
func (m *Machine) fetch(name string) (*stored, bool) {
	m.Cycles += fetchSteps
	if b, can := m.Files.(Blocks); can {
		if size, blocks, ok := b.ReadBlocks(name); ok {
			p := &parts{size: size, slots: make([]slot, len(blocks)), apart: true}
			for i, data := range blocks {
				if data != nil {
					p.slots[i].block = &block{data: data}
				}
			}
			m.charge(size)
			return &stored{name: name, parts: p}, true
		}
	}
	data, ok := m.Files.Read(name)
	if !ok {
		return nil, false
	}
	m.charge(uint64(len(data)))
	return &stored{name: name, data: data}, true
}
