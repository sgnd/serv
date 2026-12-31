package rv

import (
	"encoding/binary"
	"maps"
	"slices"
)

// Memory that processes share on purpose, for as long as they want: what
// one writes the others read (mmap with MAP_SHARED, and shmget). It is in a
// part of the address space of its own. A piece has the same address in
// every process, so there is one set of pages for the whole machine.
const (
	commonBase = programEnd
	commonEnd  = 0x7000_0000

	maxPieces = 256
)

// common is the shared memory of a machine.
type common struct {
	pages  map[uint64]*page
	mine   map[uint64]bool
	pieces []piece // by address
	ids    uint64  // given out so far
}

// piece is one piece of shared memory.
type piece struct {
	from, length uint64
	size         uint64 // as it was asked for
	id           uint64
	key          uint64 // by which others find it; 0: they do not
	place        uint64 // the container it was made in
	named        bool   // made with shmget: it stays when nobody has it, until it is removed
	has          uint64 // how many times a process has it
	file         bool   // it is a file in /dev/shm: see memfiles.go
	path         string // its name, as Files would know it; empty: it has none any more
	opens        uint64 // how many open files stand for it
}

// holding is how many times a process has a piece.
type holding struct{ id, times uint64 }

func isCommon(page uint64) bool { return page >= commonBase>>pageBits && page < commonEnd>>pageBits }

// where is the set of pages that page n belongs to, and which of those this
// machine may write to.
func (m *Machine) where(n uint64) (pages map[uint64]*page, mine map[uint64]bool) {
	if m.common != nil && isCommon(n) {
		return m.common.pages, m.common.mine
	}
	return m.pages, m.mine
}

func (m *Machine) commonPages() int {
	if m.common == nil {
		return 0
	}
	return len(m.common.pages)
}

// newPiece finds room for length bytes of shared memory.
func (m *Machine) newPiece(size uint64) (*piece, uint64) {
	if size == 0 || size > commonEnd-commonBase {
		return nil, eINVAL
	}
	if m.common == nil {
		m.drop(commonBase, commonEnd-commonBase) // what the program wrote there before was its own
		m.common = &common{pages: map[uint64]*page{}, mine: map[uint64]bool{}}
	}
	c := m.common
	if len(c.pieces) >= maxPieces {
		return nil, eNOMEM
	}
	m.Cycles += uint64(len(c.pieces))
	length := (size + PageSize - 1) &^ (PageSize - 1)
	from, at := uint64(commonBase), 0
	for ; at < len(c.pieces) && c.pieces[at].from-from < length; at++ {
		from = c.pieces[at].from + c.pieces[at].length
	}
	if length > commonEnd-from {
		return nil, eNOMEM
	}
	m.empty(from, length) // a program can write where no piece is
	c.ids++
	c.pieces = slices.Insert(c.pieces, at, piece{from: from, length: length, size: size, id: c.ids, place: m.self().place})
	return &c.pieces[at], 0
}

// has notes that the process whose turn it is has the piece, once more.
func (m *Machine) has(p *piece) {
	p.has++
	memory := m.self().memory
	m.Cycles += uint64(len(memory.common)) / 4
	if i := memory.holds(p.id); i >= 0 {
		memory.common[i].times++
		return
	}
	memory.common = append(memory.common, holding{p.id, 1})
}

// holds is the place of a piece among those of a process, or -1.
func (m *memory) holds(id uint64) int {
	return slices.IndexFunc(m.common, func(h holding) bool { return h.id == id })
}

// gives takes a piece away from a process, as many times as times says at
// most. A piece nobody has and nobody can find is gone.
func (m *Machine) gives(from *memory, id, times uint64) {
	at := from.holds(id)
	if at < 0 {
		return
	}
	m.Cycles += uint64(len(from.common)+len(m.common.pieces)) / 4
	times = min(times, from.common[at].times)
	if from.common[at].times -= times; from.common[at].times == 0 {
		from.common = slices.Delete(from.common, at, at+1)
	}
	for i := range m.common.pieces {
		if p := &m.common.pieces[i]; p.id == id {
			p.has -= times
			m.gone(i)
			return
		}
	}
}

func (m *Machine) gone(i int) {
	p := m.common.pieces[i]
	if p.has > 0 || p.named || p.opens > 0 || p.path != "" {
		return
	}
	m.empty(p.from, p.length)
	m.common.pieces = slices.Delete(m.common.pieces, i, i+1)
}

// empty takes the pages of shared memory in a range away.
func (m *Machine) empty(from, length uint64) {
	if len(m.common.pages) == 0 {
		return
	}
	first, count := from/PageSize, length/PageSize
	m.Cycles += 4 * min(count, uint64(len(m.common.pages)))
	if count < uint64(len(m.common.pages)) {
		for n := first; n < first+count; n++ {
			delete(m.common.pages, n)
			delete(m.common.mine, n)
		}
	} else {
		maps.DeleteFunc(m.common.pages, func(n uint64, _ *page) bool { return n-first < count })
		maps.DeleteFunc(m.common.mine, func(n uint64, _ bool) bool { return n-first < count })
	}
	clear(m.near[:])
}

// takeCommon gives a process that was started the shared memory of the one
// that started it.
func (m *Machine) takeCommon(from, to *memory) {
	to.common = slices.Clone(from.common)
	for _, h := range to.common {
		for i := range m.common.pieces {
			if p := &m.common.pieces[i]; p.id == h.id {
				p.has += h.times
			}
		}
		m.Cycles += uint64(len(m.common.pieces)) / 4
	}
}

// pieceAt is the piece that begins at addr.
func (m *Machine) pieceAt(addr uint64) *piece {
	if m.common != nil {
		for i := range m.common.pieces {
			if p := &m.common.pieces[i]; p.from == addr {
				return p
			}
		}
	}
	return nil
}

// commonCall answers the system calls about shared memory.
func (m *Machine) commonCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	find := func(is func(p *piece) bool) int {
		if m.common == nil {
			return -1
		}
		m.Cycles += uint64(len(m.common.pieces)) / 4
		place := m.self().place
		return slices.IndexFunc(m.common.pieces, func(p piece) bool { return p.named && p.place == place && is(&p) })
	}
	switch m.X[17] {
	case 194: // shmget(key, size, flags)
		const create, alone = 0o1000, 0o2000
		key := a0 & 0xffffffff
		if key != 0 {
			if i := find(func(p *piece) bool { return p.key == key }); i >= 0 {
				switch {
				case a2&create != 0 && a2&alone != 0:
					return failed(eEXIST), true
				case a1 > m.common.pieces[i].size:
					return failed(eINVAL), true
				}
				return m.common.pieces[i].id, true
			}
			if a2&create == 0 {
				return failed(eNOENT), true
			}
		}
		p, wrong := m.newPiece(a1)
		if p == nil {
			return failed(wrong), true
		}
		p.key, p.named = key, true
		return p.id, true
	case 195: // shmctl(id, command, answer)
		const remove, stat = 0, 2
		i := find(func(p *piece) bool { return p.id == a0 })
		if i < 0 {
			return failed(eINVAL), true
		}
		p := &m.common.pieces[i]
		switch a1 {
		case remove:
			p.named, p.key = false, 0
			m.gone(i)
			return 0, true
		case stat:
			if !inMemory(a2, 112) {
				return failed(eFAULT), true
			}
			for at := uint64(0); at < 112; at += 8 {
				m.write(a2+at, 8, 0)
			}
			me := m.self()
			m.write(a2, 4, p.key)
			m.write(a2+4, 4, me.user)
			m.write(a2+8, 4, me.team)
			m.write(a2+12, 4, me.user)
			m.write(a2+16, 4, me.team)
			m.write(a2+20, 4, 0o600)
			m.write(a2+48, 8, p.size)
			m.write(a2+88, 8, p.has)
			return 0, true
		}
		return failed(eINVAL), true
	case 196: // shmat(id, address, flags)
		i := find(func(p *piece) bool { return p.id == a0 })
		if i < 0 || a1 != 0 && a1 != m.common.pieces[i].from {
			return failed(eINVAL), true
		}
		m.has(&m.common.pieces[i])
		return m.common.pieces[i].from, true
	case 197: // shmdt(address)
		p := m.pieceAt(a0)
		if p == nil || m.self().memory.holds(p.id) < 0 {
			return failed(eINVAL), true
		}
		m.gives(m.self().memory, p.id, 1)
		return 0, true
	}
	return 0, false
}

// hashCommon adds the shared memory to what Hash hashes.
func (m *Machine) hashCommon(state []byte) []byte {
	if m.common == nil {
		return state
	}
	other := Machine{pages: m.common.pages}
	root := other.MemoryRoot()
	state = append(append(state, "common"...), root[:]...)
	add := func(values ...uint64) {
		for _, v := range values {
			state = binary.BigEndian.AppendUint64(state, v)
		}
	}
	add(m.common.ids, uint64(len(m.common.pieces)))
	for _, p := range m.common.pieces {
		add(p.from, p.size, p.id, p.key, p.place, b2u(p.named), p.has)
		state = p.hashFile(state)
	}
	return state
}

// clone gives a copy of the machine shared memory of its own.
func (c *common) clone() *common {
	if c == nil {
		return nil
	}
	copied := *c
	copied.pages, copied.mine, copied.pieces = maps.Clone(c.pages), map[uint64]bool{}, slices.Clone(c.pieces)
	c.mine = map[uint64]bool{}
	return &copied
}
