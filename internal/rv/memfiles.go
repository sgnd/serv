package rv

import (
	"encoding/binary"
	"path"
	"slices"
	"strings"
)

// The files in /dev/shm are memory, as on Linux: a program makes one with
// shm_open, gives it a size, and others map the same one by its name. Such a
// file is a piece of the shared memory of the machine (common.go), so it is
// counted, paid for, copied and hashed as that is, and it never reaches
// Files: it is gone when the machine ends. Until then it stays, also when
// nobody has it open, until its name is removed. Each container has a folder
// of its own.

const memoryFolder = "dev/shm"

// inMemoryFolder reports whether name, as Files would know it, is below the
// folder of memory of the container whose turn it is.
func (m *Machine) inMemoryFolder(name string) bool {
	return strings.HasPrefix(name, m.rooted(memoryFolder)+"/")
}

// pieceNamed is the file in memory of this name, or nil.
func (m *Machine) pieceNamed(name string) *piece {
	if m.common == nil {
		return nil
	}
	m.Cycles += uint64(len(m.common.pieces)) / 4
	i := slices.IndexFunc(m.common.pieces, func(p piece) bool { return p.path == name && name != "" })
	if i < 0 {
		return nil
	}
	return &m.common.pieces[i]
}

// pieceOf is the piece of this number; it must be there. What makes or
// removes a piece can move the others: then it is asked for again.
func (m *Machine) pieceOf(id uint64) *piece {
	m.Cycles += uint64(len(m.common.pieces)) / 4
	return &m.common.pieces[slices.IndexFunc(m.common.pieces, func(p piece) bool { return p.id == id })]
}

// listMemory is what is straight in a folder of memory, in order; is reports
// whether name is one, or could be.
func (m *Machine) listMemory(name string) (entries []string, is bool) {
	if name != m.rooted(memoryFolder) && !m.inMemoryFolder(name) {
		return nil, false
	}
	if m.common == nil {
		return nil, true
	}
	m.Cycles += uint64(len(m.common.pieces))
	for _, p := range m.common.pieces {
		if rest, below := strings.CutPrefix(p.path, name+"/"); below && !strings.Contains(rest, "/") {
			entries = append(entries, rest)
		}
	}
	m.Cycles += 20 * uint64(len(entries))
	slices.Sort(entries)
	return entries, true
}

// length is how long an open file is, also one in memory.
func (m *Machine) length(f *openFile) uint64 {
	if f.shared != 0 {
		return m.pieceOf(f.shared).size
	}
	return f.size()
}

// openMemory is openat for a file in memory.
func (m *Machine) openMemory(name string, flags uint64) uint64 {
	const (
		accessMask = 3
		create     = 0x40
		exclusive  = 0x80
		truncate   = 0x200
		appendFlag = 0x400
		directory  = 0x10000
	)
	p := m.pieceNamed(name)
	switch {
	case p != nil && flags&directory != 0:
		return failed(eNOTDIR)
	case p == nil && flags&create == 0:
		return failed(eNOENT)
	case p != nil && flags&create != 0 && flags&exclusive != 0:
		return failed(eEXIST)
	}
	fresh := p == nil
	if fresh {
		if _, ok := m.list(path.Dir(name)); !ok {
			return failed(eNOENT)
		}
		var wrong uint64
		if p, wrong = m.newPiece(PageSize); wrong != 0 { // addresses for one page; memory comes when it is written to
			return failed(eNOSPC)
		}
		p.size, p.file, p.path = 0, true, name
	}
	kept := m.opened(name)
	if kept == nil {
		kept = &stored{name: name, shared: p.id}
	}
	fd := m.addFile(&openFile{stored: kept, write: flags&accessMask != 0, append: flags&appendFlag != 0}, flags)
	if int64(fd) < 0 { // no number is free: then no file was made either
		if fresh {
			m.removeMemory(name)
		}
		return fd
	}
	p.opens++
	if flags&accessMask != 0 && flags&truncate != 0 && p.size > 0 {
		m.resizeMemory(p.id, 0)
	}
	return fd
}

// closedMemory is for a file in memory that was open and is not any more.
func (m *Machine) closedMemory(id uint64) {
	m.Cycles += uint64(len(m.common.pieces)) / 4
	i := slices.IndexFunc(m.common.pieces, func(p piece) bool { return p.id == id })
	m.common.pieces[i].opens--
	m.gone(i)
}

// readMemory and writeMemory are read and write on a file in memory.
func (m *Machine) readMemory(f *openFile, addr, n uint64) uint64 {
	p := m.pieceOf(f.shared)
	n = min(n, p.size-min(f.pos, p.size))
	if !inMemory(addr, n) {
		return failed(eINVAL)
	}
	m.charge(n)
	m.copyMemory(addr, p.from+f.pos, n)
	f.pos += n
	return n
}

func (m *Machine) writeMemory(f *openFile, addr, n uint64) uint64 {
	const most = commonEnd - commonBase
	if f.append {
		f.pos = m.length(f)
	}
	switch {
	case !f.write:
		return failed(eBADF)
	case !inMemory(addr, n):
		return failed(eINVAL)
	case f.pos > most || n > most-f.pos:
		return failed(eFBIG)
	case n == 0:
		return 0
	}
	if end := f.pos + n; end > m.length(f) {
		if wrong := m.resizeMemory(f.shared, end); wrong != 0 {
			return failed(wrong)
		}
	}
	m.charge(n)
	m.copyMemory(m.pieceOf(f.shared).from+f.pos, addr, n)
	f.pos += n
	return n
}

// copyMemory copies n bytes in memory, part by part: it can be more than
// there is room for, and then it stops.
func (m *Machine) copyMemory(to, from, n uint64) {
	for at := uint64(0); at < n && m.Halt == Running; at += BlockSize {
		m.Load(to+at, m.bytes(from+at, min(BlockSize, n-at)))
	}
}

// resizeMemory makes a file in memory longer, with zeros that take no room
// until they are written to, or shorter. It returns what is wrong, or 0.
func (m *Machine) resizeMemory(id, size uint64) (wrong uint64) {
	if size > commonEnd-commonBase {
		return eFBIG
	}
	p := m.pieceOf(id)
	if size > p.length {
		if wrong := m.lengthen(id, (size+PageSize-1)&^(PageSize-1)); wrong != 0 {
			return wrong
		}
		p = m.pieceOf(id)
	}
	if size < p.size { // what is cut off reads as zero when it grows again
		end := p.from + size
		if at := end % PageSize; at > 0 {
			if m.at(end) != nil {
				clear(m.page(end).data[at:])
			}
			end += PageSize - at
		}
		m.empty(end, p.from+p.length-end)
	}
	p.size = size
	return 0
}

// lengthen gives a file in memory more addresses: those behind it when they
// are free, or else others, unless a process has it mapped where it is.
func (m *Machine) lengthen(id, length uint64) (wrong uint64) {
	c := m.common
	i := slices.IndexFunc(c.pieces, func(p piece) bool { return p.id == id })
	p, end := &c.pieces[i], uint64(commonEnd)
	if i+1 < len(c.pieces) {
		end = c.pieces[i+1].from
	}
	if length <= end-p.from {
		m.empty(p.from+p.length, length-p.length) // a program can write where no piece is
		p.length = length
		return 0
	}
	if p.has > 0 {
		return eNOSPC
	}
	old := *p
	to, wrong := m.newPiece(length)
	if wrong != 0 {
		return eNOSPC
	}
	from := to.from
	*to = old
	to.from, to.length = from, length
	c.pieces = slices.DeleteFunc(c.pieces, func(p piece) bool { return p.from == old.from })
	first, next, count := old.from/PageSize, from/PageSize, old.length/PageSize
	m.Cycles += 20 * count
	for n := range count {
		pg := c.pages[first+n]
		if pg == nil {
			continue
		}
		c.pages[next+n] = pg
		if c.mine[first+n] {
			c.mine[next+n] = true
		}
		delete(c.pages, first+n)
		delete(c.mine, first+n)
	}
	clear(m.near[:])
	return 0
}

// mapMemory is mmap of a file in memory: every process has it at the same
// addresses, those of the piece. Only the whole of it from its start can be
// mapped, and only to share it.
func (m *Machine) mapMemory(f *openFile, length, protection, flags, offset uint64) uint64 {
	const (
		shared = 1
		fixed  = 0x10
		write  = 2
	)
	p := m.pieceOf(f.shared)
	switch {
	case length == 0 || offset%PageSize != 0 || flags&fixed != 0:
		return failed(eINVAL)
	case flags&shared == 0 || offset != 0:
		return failed(eNODEV)
	case protection&write != 0 && !f.write:
		return failed(eACCES)
	case length > (p.size+PageSize-1)&^(PageSize-1): // Linux ends a program that reads behind the end
		return failed(eNOMEM)
	}
	m.has(p)
	return p.from
}

// statMemory is stat for a file in memory.
func (m *Machine) statMemory(addr uint64, p *piece) uint64 {
	ret := m.stat(addr, p.path, nil, false)
	if ret == 0 {
		m.write(addr+48, 8, p.size)
		m.write(addr+64, 8, (p.size+511)/512)
	}
	return ret
}

// removeMemory takes the name of a file in memory away. Who has it goes on
// with it.
func (m *Machine) removeMemory(name string) {
	p := m.pieceNamed(name)
	if kept := m.opened(name); kept != nil {
		kept.gone = true
	}
	p.path = ""
	m.gone(slices.IndexFunc(m.common.pieces, func(o piece) bool { return o.id == p.id }))
}

// renameMemory is renameat when one of the names is in the folder of memory:
// a file does not leave it, nor come in.
func (m *Machine) renameMemory(from, to string, flags uint64) uint64 {
	const keep = 1 // RENAME_NOREPLACE
	p := m.pieceNamed(from)
	switch {
	case flags&^keep != 0:
		return failed(eINVAL)
	case p == nil && !m.exists(from):
		return failed(eNOENT)
	case p == nil || !m.inMemoryFolder(to):
		return failed(eXDEV)
	case from == to:
		return 0
	}
	there := m.pieceNamed(to) != nil
	switch _, ok := m.list(path.Dir(to)); {
	case there && flags&keep != 0:
		return failed(eEXIST)
	case !there && m.exists(to):
		return failed(eISDIR)
	case !ok:
		return failed(eNOENT)
	}
	if there {
		m.removeMemory(to)
		p = m.pieceNamed(from)
	}
	if kept := m.opened(from); kept != nil {
		kept.name = to
	}
	p.path = to
	return 0
}

// hashFile adds what only a file in memory has to what Hash hashes.
func (p *piece) hashFile(state []byte) []byte {
	if !p.file {
		return state
	}
	state = append(append(state, p.path...), 0)
	return binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(state, p.opens), p.length)
}
