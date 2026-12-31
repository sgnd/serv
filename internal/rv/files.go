package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"hash/fnv"
	"path"
	"slices"
	"strings"
)

// Files is where a program in Linux mode keeps its files. Whoever runs the
// machine decides what is behind it; a node puts the app's stored data
// there, so a file a program writes lives on the chain. It must be
// deterministic. Names are clean paths without a leading slash.
type Files interface {
	Read(name string) (data []byte, ok bool)
	Write(name string, data []byte) error
	Remove(name string) (ok bool)
}

// Lister is a Files that knows its folders. Without it a program has no
// folders to open: only files by their full name.
type Lister interface {
	// List tells what is in a folder: the names in it in order, that of a
	// folder with "/" at its end. ok is false when there is no such
	// folder; the top folder "" is always there. work is what finding out
	// cost, in steps.
	List(folder string) (entries []string, ok bool, work uint64)
}

// Worker is a Files that tells what its answers cost beyond the bytes in
// them, in steps, since it was asked last.
type Worker interface{ Work() uint64 }

// Follower is a Files with links: Follow is the name of what name stands for.
type Follower interface{ Follow(name string) string }

// ReadOnly is a Files that can tell that a file cannot be written now.
type ReadOnly interface{ ReadOnly(name string) bool }

func (m *Machine) readOnly(name string) bool {
	f, ok := m.Files.(ReadOnly)
	return ok && f.ReadOnly(name)
}

// openFile is a file a program has open. The program works on its own copy;
// what it wrote goes to Files when it closes the file or exits.
type openFile struct {
	*stored
	pos    uint64
	write  bool // opened for writing
	append bool // every write goes to the end
	refs   int  // the numbers it has, in all processes

	folder  bool     // it is a folder: pos counts the entries the program was told
	entries []string // what was in it when it was opened

	look, order uint64 // see objects
}

// stored is a file with a name, or a folder. Who opens a file that is open
// has the same, and sees what the others write.
type stored struct {
	name   string
	data   []byte // of a file that is only read
	parts  *parts // of one that is written to, or is kept in blocks; then data is nil
	dirty  bool   // differs from what Files holds
	gone   bool   // its name was removed: what is written goes nowhere
	shared uint64 // the number of the shared memory it is, and then nothing of the above holds its content; see memfiles.go
	locks  []lock

	digest [32]byte // of the entries of a folder, or of data that cannot change
	known  bool     // digest is there
}

// lock is a part of a file that one process keeps others from.
type lock struct {
	process *process
	from    uint64
	to      uint64 // the last byte
	write   bool   // nobody else may have any lock there
}

// unlock takes away what a process locked between two bytes.
func (s *stored) unlock(p *process, from, to uint64) {
	var rest []lock
	for _, l := range s.locks {
		if l.process != p || l.to < from || l.from > to {
			rest = append(rest, l)
			continue
		}
		if l.from < from {
			rest = append(rest, lock{p, l.from, from - 1, l.write})
		}
		if l.to > to {
			rest = append(rest, lock{p, to + 1, l.to, l.write})
		}
	}
	s.locks = rest
}

// lockCall is F_GETLK, F_SETLK and F_SETLKW of fcntl. A lock is told in 32
// bytes: its kind, from where its start counts, its start and length, and
// the process that has it.
func (m *Machine) lockCall(f *openFile, command, at uint64) uint64 {
	const get, waits, read, write, free = 5, 7, 0, 1, 2
	if !inMemory(at, 32) {
		return failed(eFAULT)
	}
	kind, _ := m.read(at, 2)
	whence, _ := m.read(at+2, 2)
	from, _ := m.read(at+8, 8)
	length, _ := m.read(at+16, 8)
	switch whence {
	case 1:
		from += f.pos
	case 2:
		from += m.length(f)
	}
	to := from + length - 1
	if length == 0 {
		to = 1<<63 - 1
	}
	if kind > free || int64(from) < 0 || int64(length) < 0 || int64(to) < int64(from) {
		return failed(eINVAL)
	}
	me := m.self()
	m.Cycles += uint64(len(f.locks))
	if kind != free {
		for _, l := range f.locks {
			if l.process == me || l.to < from || l.from > to || !l.write && kind == read {
				continue
			}
			if command == get {
				m.write(at, 2, b2u(l.write))
				m.write(at+2, 2, 0)
				m.write(at+8, 8, l.from)
				m.write(at+16, 8, l.to-l.from+1)
				m.write(at+24, 4, l.process.id)
				return 0
			}
			if command == waits {
				m.retry(0)
			}
			return failed(eAGAIN)
		}
	}
	if command == get {
		m.write(at, 2, free)
		return 0
	}
	splits := slices.ContainsFunc(f.locks, func(l lock) bool { return l.process == me && l.from < from && l.to > to })
	if len(f.locks) >= maxLocks && (kind != free || splits) {
		return failed(eNOLCK)
	}
	f.unlock(me, from, to)
	if kind != free {
		f.locks = append(f.locks, lock{me, from, to, kind == write})
	}
	m.wakeAll()
	return 0
}

// content is data that cannot change, for finding its digest again.
type content struct {
	first *byte
	size  int
}

// sum is the hash of what is in the file. That of a file that is only read
// is made once: the same content open many times is hashed one time.
func (m *Machine) sum(f *openFile) [32]byte {
	if f.known {
		return f.digest
	}
	if f.parts != nil {
		return f.parts.hash()
	}
	if len(f.data) == 0 {
		return sha256.Sum256(nil)
	}
	key := content{&f.data[0], len(f.data)}
	digest, ok := m.digests[key]
	if !ok {
		digest = sha256.Sum256(f.data)
		if m.digests == nil {
			m.digests = map[content][32]byte{}
		}
		m.digests[key] = digest
	}
	f.digest, f.known = digest, true
	return digest
}

// OpenSize is how many bytes the machine holds for the program outside its
// memory: files and folders it has open, and what is in its sockets. A file
// above MaxIO that is not in blocks is one of the package, which is there once for all.
func (m *Machine) OpenSize() uint64 {
	const perNumber, perObject = 64, 512 // the work of copying and hashing them, as bytes
	const perName = 16
	files, socks := m.objects()
	n := uint64(len(m.response) + len(m.output) + perObject*(len(files)+len(socks)))
	for _, p := range m.processes {
		n += uint64(perNumber * len(p.numbers))
	}
	counted := map[*stored]bool{}
	for _, f := range files {
		n += uint64(48 * len(f.locks))
		for _, name := range f.entries {
			n += uint64(len(name)) + perName
		}
		if counted[f.stored] {
			continue
		}
		counted[f.stored] = true
		switch {
		case f.parts != nil: // what was kept is in Files too, unless it was removed there
			n += f.parts.held(f.gone || !f.parts.apart && !f.parts.lent) + slotSize*uint64(len(f.parts.slots))
		case len(f.data) <= MaxIO:
			n += uint64(len(f.data))
		}
	}
	for _, s := range socks {
		n += uint64(len(s.in) + len(s.out) + 40*len(s.watch))
		if s.talk != nil {
			n += s.talk.Size()
		}
	}
	return n + uint64(len(m.errors))
}

const (
	maxPath  = 1024
	maxLocks = 256 // of one file
	// MaxFileName is the longest name of a file, in bytes.
	MaxFileName = 200
	// MaxFile is the most bytes of a file a program writes.
	// With a Files that is no Blocks it is MaxIO.
	MaxFile = 256 << 20
	// MaxKept is the most bytes of files one run, or one request to a
	// server, may have kept, every time a file is kept counted.
	MaxKept = 64 << 20
	// fileSize is what a file counts for in MaxKept beside its bytes, so
	// that the number of files one run makes is limited too.
	fileSize = 4 << 10

	eIO          = 5
	eACCES       = 13
	eFAULT       = 14
	eNOLCK       = 37
	eEXIST       = 17
	eXDEV        = 18
	eISDIR       = 21
	eMFILE       = 24
	eFBIG        = 27
	eNAMETOOLONG = 36
	eNOTDIR      = 20
	eROFS        = 30
	eNOTEMPTY    = 39
	eNOSPC       = 28
	eOPNOTSUPP   = 95
)

// maxMade is the most folders a program makes.
const maxMade = 4096

// list asks Files for a folder, and charges the program for the answer.
func (m *Machine) list(name string) ([]string, bool) {
	var entries []string
	var ok bool
	if l, can := m.Files.(Lister); can {
		var work uint64
		entries, ok, work = l.List(name)
		m.Cycles += work
	}
	if files, is := m.listMemory(name); is { // whatever Files has there is not seen
		entries, ok = files, name == m.rooted(memoryFolder)
	}
	if len(m.made) == 0 {
		return entries, ok
	}
	m.Cycles += uint64(len(m.made))
	_, made := slices.BinarySearch(m.made, name)
	below := name + "/"
	if name == "" {
		below = ""
	}
	var added []string
	for _, f := range m.made {
		if rest, is := strings.CutPrefix(f, below); is && rest != "" && !strings.Contains(rest, "/") {
			m.Cycles += 10
			if _, there := slices.BinarySearch(entries, rest+"/"); !there { // they are in order
				added = append(added, rest+"/")
			}
		}
	}
	if len(added) > 0 {
		entries = append(added, entries...)
		slices.Sort(entries)
		m.Cycles += 20 * uint64(len(entries))
	}
	return entries, ok || made || len(added) > 0
}

// belowFile reports whether a part on the way to name is a file.
func (m *Machine) belowFile(name string) bool {
	for i, c := range []byte(name) {
		if c == '/' {
			if _, isFile := m.fetch(name[:i]); isFile {
				return true
			}
		}
	}
	return false
}

// exists reports whether there is a file or a folder of this name.
func (m *Machine) exists(name string) bool {
	if name == "" {
		return true
	}
	if m.Files == nil {
		return false
	}
	if m.inMemoryFolder(name) {
		if m.pieceNamed(name) != nil || m.named(name) != nil {
			return true
		}
		_, ok := m.list(name)
		return ok
	}
	if _, ok := m.look(name); ok {
		return true
	}
	if _, ok := m.device(name); ok || m.named(name) != nil {
		return true
	}
	_, ok := m.list(name)
	return ok
}

// opened is the file of this name that is open, or nil.
func (m *Machine) opened(name string) *stored {
	for _, p := range m.processes {
		m.Cycles += 2 * uint64(len(p.numbers)) // long names can differ at their end only
		for _, n := range p.numbers {
			if f := n.file; f != nil && !f.folder && !f.gone && f.name == name {
				return f.stored
			}
		}
	}
	return nil
}

// ownProgram is the name under which a program finds its own file.
const ownProgram = "/proc/self/exe"

// fileName reads a path from the program's memory. A relative path starts
// at the open folder the number names, or else at the top. What is wrong
// with it is told as an error number, or 0.
func (m *Machine) fileName(folder, addr uint64) (name string, wrong uint64) {
	var raw []byte
	for i := uint64(0); ; i++ {
		b, ok := m.read(addr+i, 1)
		switch {
		case !ok:
			m.Cycles += i
			return "", eFAULT
		case i > maxPath:
			m.Cycles += i
			return "", eNAMETOOLONG
		}
		if b == 0 {
			break
		}
		raw = append(raw, byte(b))
	}
	return m.nameOf(folder, raw)
}

// nameOf is the same for a name that was read already.
func (m *Machine) nameOf(folder uint64, raw []byte) (name string, wrong uint64) {
	const here = -100 // atFolder, as the program writes it
	if len(raw) == 0 {
		return "", eNOENT
	}
	if raw[0] != '/' {
		if f := m.file(folder); f != nil && f.folder {
			raw = append([]byte(m.seen(f.name)+"/"), raw...)
		} else if int32(folder) != here {
			return "", eBADF
		} else if m.Folder != "" {
			raw = append([]byte(m.Folder+"/"), raw...)
		}
	}
	m.charge(uint64(16 * len(raw)))
	if me := m.self(); string(raw) == ownProgram && me.runs != "" {
		raw = []byte(me.runs)
	}
	name = m.rooted(strings.TrimPrefix(path.Clean("/"+string(raw)), "/"))
	if len(name) <= MaxFileName {
		if f, ok := m.Files.(Follower); ok { // from here on a file has one name
			name = f.Follow(name)
		}
	}
	if len(name) > MaxFileName {
		return "", eNAMETOOLONG
	}
	return name, 0
}

// flush hands what the program wrote to Files. What cannot be kept is
// counted in FilesLost: whoever runs the machine must not take such a run
// for a good one.
func (m *Machine) flush(f *openFile) bool {
	if !f.dirty || f.gone {
		return true
	}
	if !m.keep(f.name, f.parts) {
		m.FilesLost++
		return false
	}
	f.dirty = false
	return true
}

// keeps is how many bytes of files the run may have kept.
func (m *Machine) keeps() uint64 {
	if m.Keeps > 0 {
		return m.Keeps
	}
	return MaxKept
}

// Made is the folders the program made that are there still, in order.
func (m *Machine) Made() []string { return slices.Clone(m.made) }

// largest is how long a file may become.
func (m *Machine) largest() uint64 {
	if _, can := m.Files.(Blocks); can {
		return MaxFile
	}
	return MaxIO
}

// keep gives a file to Files, as long as the run may keep more.
func (m *Machine) keep(name string, p *parts) bool {
	to, can := m.Files.(Blocks)
	if p.size <= BlockSize || !can {
		m.charge(2 * p.size)
		m.kept += fileSize + p.size
		if m.Files == nil || m.kept > m.keeps() || m.Files.Write(name, p.bytes()) != nil {
			return false
		}
		p.kept(false)
		return true
	}
	changed := make([]bool, len(p.slots))
	blocks := make([][]byte, len(p.slots))
	for i, s := range p.slots {
		changed[i] = s.changed || !p.apart
		if s.block != nil {
			blocks[i] = s.data
		}
	}
	n := p.held(!p.apart)
	m.charge(2 * n)
	m.Cycles += uint64(len(blocks))
	m.kept += fileSize + n
	if m.kept > m.keeps() || to.WriteBlocks(name, p.size, blocks, changed) != nil {
		return false
	}
	p.kept(true)
	p.takeBack(blocks) // Files has its own copy of what was made here: one is enough
	return true
}

// flushAll is for the end of the program: files it left open are kept too.
func (m *Machine) flushAll() {
	for _, f := range m.walkFiles() {
		m.flush(f)
	}
}

// stat writes what Linux tells about a file: an ordinary file of a size, or
// a folder.
//
// Its time is made of its content, as a number of seconds: no time is kept,
// and a program that remembers the time of a file to see whether it changed,
// as Python does, must see that it did.
func (m *Machine) stat(addr uint64, name string, s *stored, folder bool) uint64 {
	size := uint64(0)
	if s != nil {
		size = s.size()
	}
	m.charge(size)
	if !inMemory(addr, 128) {
		return failed(eINVAL)
	}
	for i := uint64(0); i < 128; i += 8 {
		m.write(addr+i, 8, 0)
	}
	mode := uint64(0o100755) // who may do what is not kept: everyone may do everything
	if folder {
		mode = 0o040755
	}
	if me := m.self(); me.user != 0 { // its own, and nobody else's: some programs ask for that
		mode &^= 0o077
		m.write(addr+24, 4, me.user)
		m.write(addr+28, 4, me.team)
	}
	number := fnv.New64a() // a loader takes two files with one number for the same file
	number.Write([]byte(name))
	m.write(addr+8, 8, number.Sum64())
	m.write(addr+16, 4, mode)
	m.write(addr+20, 4, 1) // links
	m.write(addr+48, 8, size)
	m.write(addr+56, 4, PageSize)
	if !folder {
		crc := uint32(0)
		if s != nil {
			crc = s.crc()
		}
		for _, at := range []uint64{72, 88, 104} { // used, changed, its entry changed
			m.write(addr+at, 8, uint64(crc))
		}
	}
	m.write(addr+64, 8, (size+511)/512)
	return 0
}

// fileCall answers the system calls about files. handled is false for a
// call that is not about a file of the program.
func (m *Machine) fileCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	switch m.X[17] {
	case 56: // openat(folder, path, flags, mode)
		const (
			accessMask = 3
			create     = 0x40
			exclusive  = 0x80
			truncate   = 0x200
			appendFlag = 0x400
			directory  = 0x10000
		)
		name, wrong := m.fileName(a0, a1)
		if wrong != 0 {
			return failed(wrong), true
		}
		if m.Files == nil {
			return failed(eNOENT), true
		}
		if n, ok := m.device(name); ok {
			n.closes = closing(a2)
			return m.place(n, 0), true
		}
		var kept *stored
		exists, memory := false, m.inMemoryFolder(name)
		if memory {
			if _, isFolder := m.list(name); !isFolder {
				return m.openMemory(name, a2), true
			}
		}
		if name != "" && !memory {
			kept, exists = m.look(name)
		}
		var folder *openFile
		if !exists {
			if entries, ok := m.list(name); ok {
				folder = &openFile{stored: &stored{name: name, digest: sha256.Sum256([]byte(strings.Join(entries, "\x00"))), known: true}, folder: true, entries: entries}
			}
		}
		switch {
		case folder != nil && a2&(accessMask|create) != 0, folder == nil && name == "":
			return failed(eISDIR), true
		case folder != nil:
		case exists && a2&directory != 0:
			return failed(eNOTDIR), true
		case !exists && a2&create == 0:
			return failed(eNOENT), true
		case !exists && m.belowFile(name):
			return failed(eNOTDIR), true
		case exists && a2&create != 0 && a2&exclusive != 0:
			return failed(eEXIST), true
		case (a2&accessMask != 0 || !exists) && m.readOnly(name):
			return failed(eROFS), true
		case exists && a2&accessMask != 0 && kept.size() > m.largest():
			return failed(eFBIG), true
		}
		f := folder
		if f == nil {
			if !exists {
				kept = &stored{name: name, dirty: true}
			}
			f = &openFile{stored: kept, write: a2&accessMask != 0, append: a2&appendFlag != 0}
		}
		fd := m.addFile(f, a2)
		if int64(fd) < 0 {
			return fd, true
		}
		if f.folder {
			m.grew(64 * uint64(len(f.entries)))
			return fd, true
		}
		m.grew(min(f.size(), MaxIO))
		if (f.write || !exists) && f.parts == nil {
			lent := len(f.data) > MaxIO // as for one that is only read
			f.parts, f.data, f.known = inBlocks(f.data), nil, false
			f.parts.lent = lent
		}
		if f.write && a2&truncate != 0 && f.size() > 0 {
			m.resize(f.stored, 0)
		}
		return fd, true
	case 63: // read(file, buffer, length)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if f.folder {
			return failed(eISDIR), true
		}
		if f.shared != 0 {
			return m.readMemory(f, a1, a2), true
		}
		n := min(a2, f.size()-min(f.pos, f.size()))
		if !inMemory(a1, n) {
			return failed(eINVAL), true
		}
		m.charge(n)
		m.loadFile(a1, f.stored, f.pos, n)
		f.pos += n
		return n, true
	case 64: // write(file, buffer, length)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if f.shared != 0 {
			return m.writeMemory(f, a1, a2), true
		}
		if f.append {
			f.pos = f.size()
		}
		switch {
		case !f.write:
			return failed(eBADF), true
		case !inMemory(a1, a2):
			return failed(eINVAL), true
		case f.pos > m.largest() || a2 > m.largest()-f.pos:
			return failed(eFBIG), true
		}
		if a2 == 0 {
			return 0, true
		}
		if end := f.pos + a2; end > f.size() {
			m.resize(f.stored, end)
		}
		for at := uint64(0); at < a2 && m.Halt == Running; { // block by block: it can be more than there is room for
			n := min(a2-at, BlockSize-(f.pos+at)%BlockSize)
			m.Cycles += blockSteps * f.parts.write(m.bytes(a1+at, n), f.pos+at) // in range: checked above
			m.grewFile(f.parts)
			at += n
		}
		f.pos += a2
		f.dirty = f.dirty || a2 > 0
		m.charge(a2)
		return a2, true
	case 62: // lseek(file, offset, from)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		base := uint64(0)
		switch a2 {
		case 1:
			base = f.pos
		case 2:
			base = m.length(f)
		}
		if pos := base + a1; a2 <= 2 && pos <= max(MaxFile, m.length(f)) {
			f.pos = pos
			return pos, true
		}
		return failed(eINVAL), true
	case 45: // truncate(path, length)
		name, wrong := m.fileName(atFolder, a0)
		switch {
		case wrong != 0:
			return failed(wrong), true
		case !m.exists(name):
			return failed(eNOENT), true
		}
		const readWrite = 2
		m.X[17], m.X[10], m.X[11], m.X[12], m.X[13] = 56, atFolder, a0, readWrite, 0
		m.syscall()
		if fd := m.X[10]; int64(fd) >= 0 {
			m.X[17], m.X[10], m.X[11] = 46, fd, a1
			m.syscall()
			ret := m.X[10]
			m.X[17], m.X[10] = 57, fd
			m.syscall()
			if int64(m.X[10]) < 0 && ret == 0 {
				ret = m.X[10]
			}
			m.X[10] = ret
		}
		m.X[17], m.X[11], m.X[12] = 45, a1, a2
		return m.X[10], true
	case 46: // ftruncate(file, length)
		f := m.file(a0)
		switch {
		case f == nil:
			return 0, false
		case !f.write || f.folder:
			return failed(eINVAL), true
		case f.shared != 0:
			return failed(m.resizeMemory(f.shared, a1)), true
		case a1 > m.largest():
			return failed(eFBIG), true
		}
		m.resize(f.stored, a1)
		return 0, true
	case 47: // fallocate(file, mode, offset, length): the file is at least so long
		f := m.file(a0)
		size := a2 + m.X[13]
		switch {
		case f == nil:
			return 0, false
		case a1 != 0:
			return failed(eOPNOTSUPP), true
		case !f.write || f.folder || m.X[13] == 0 || int64(a2) < 0 || int64(m.X[13]) < 0:
			return failed(eINVAL), true
		case f.shared != 0 && size <= m.length(f):
			return 0, true
		case f.shared != 0:
			return failed(m.resizeMemory(f.shared, size)), true
		case size > m.largest():
			return failed(eFBIG), true
		case size > f.size():
			m.resize(f.stored, size)
		}
		return 0, true
	case 52, 55: // fchmod, fchown(file, ..): who may do what is not kept
		if m.file(a0) == nil {
			return 0, false
		}
		return 0, true
	case 53, 54, 88: // fchmodat, fchownat, utimensat(folder, path, ..): nor is the time
		if m.X[17] == 88 && a1 == 0 { // of an open file
			if m.file(a0) == nil {
				return failed(eBADF), true
			}
			return 0, true
		}
		name, wrong := m.fileName(a0, a1)
		switch {
		case wrong != 0:
			return failed(wrong), true
		case !m.exists(name):
			return failed(eNOENT), true
		}
		return 0, true
	case 81: // sync
		m.flushAll()
		return 0, true
	case 82, 83, 84, 267: // fsync, fdatasync, sync_file_range, syncfs(file)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if !m.flush(f) {
			return failed(eIO), true
		}
		return 0, true
	case 80: // fstat(file, answer)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if f.shared != 0 {
			return m.statMemory(a1, m.pieceOf(f.shared)), true
		}
		return m.stat(a1, f.name, f.stored, f.folder), true
	case 61: // getdents64(folder, buffer, length): entries of 19 bytes and a name, each a multiple of 8 long
		f := m.file(a0)
		switch {
		case f == nil:
			return failed(eBADF), true
		case !f.folder:
			return failed(eNOTDIR), true
		case !inMemory(a1, a2):
			return failed(eINVAL), true
		}
		const fileKind, folderKind = 8, 4
		var written uint64
		for f.pos < uint64(len(f.entries)) {
			name, kind := f.entries[f.pos], uint64(fileKind)
			if strings.HasSuffix(name, "/") {
				name, kind = strings.TrimSuffix(name, "/"), folderKind
			}
			size := (19 + uint64(len(name)) + 1 + 7) &^ 7
			if written+size > a2 {
				if written == 0 {
					return failed(eINVAL), true // not room for one
				}
				break
			}
			entry := make([]byte, size)
			binary.LittleEndian.PutUint64(entry, f.pos+1)     // a number of the file: any but 0
			binary.LittleEndian.PutUint64(entry[8:], f.pos+1) // where the next entry is
			binary.LittleEndian.PutUint16(entry[16:], uint16(size))
			entry[18] = byte(kind)
			copy(entry[19:], name)
			m.Load(a1+written, entry)
			m.Cycles += 10
			written += size
			f.pos++
		}
		m.charge(written)
		return written, true
	case 79: // newfstatat(folder, path, answer, flags)
		const emptyPath = 0x1000
		if first, ok := m.read(a1, 1); m.X[13]&emptyPath != 0 && ok && first == 0 { // the open file itself
			m.X[17], m.X[11] = 80, a2
			m.syscall()
			m.X[17], m.X[11] = 79, a1
			return m.X[10], true
		}
		name, wrong := m.fileName(a0, a1)
		switch {
		case wrong != 0:
			return failed(wrong), true
		case name == "":
			return m.stat(a2, name, nil, true), true
		case m.Files == nil:
			return failed(eNOENT), true
		}
		if m.named(name) != nil {
			ret := m.stat(a2, name, nil, false)
			if ret == 0 {
				m.write(a2+16, 4, 0o140777)
			}
			return ret, true
		}
		if m.inMemoryFolder(name) {
			if p := m.pieceNamed(name); p != nil {
				return m.statMemory(a2, p), true
			}
			if _, ok := m.list(name); ok {
				return m.stat(a2, name, nil, true), true
			}
			return failed(eNOENT), true
		}
		file, exists := m.look(name)
		if !exists {
			if _, ok := m.device(name); ok {
				ret := m.stat(a2, name, nil, false)
				if ret == 0 {
					m.write(a2+16, 4, 0o020666)
				}
				return ret, true
			}
			if _, ok := m.list(name); ok {
				return m.stat(a2, name, nil, true), true
			}
			return failed(eNOENT), true
		}
		return m.stat(a2, name, file, false), true
	case 49: // chdir(name)
		name, wrong := m.fileName(atFolder, a0)
		if wrong != 0 {
			return failed(wrong), true
		}
		if _, ok := m.list(name); ok {
			m.Folder = m.seen(name)
			return 0, true
		}
		if m.exists(name) {
			return failed(eNOTDIR), true
		}
		return failed(eNOENT), true
	case 50: // fchdir(folder)
		f := m.file(a0)
		if f == nil {
			return failed(eBADF), true
		}
		if !f.folder {
			return failed(eNOTDIR), true
		}
		m.Folder = m.seen(f.name)
		return 0, true
	case 48, 439: // faccessat, faccessat2(folder, path, mode): what is there may be used
		name, wrong := m.fileName(a0, a1)
		if wrong == 0 && !m.exists(name) {
			wrong = eNOENT
		}
		return failed(wrong), true
	case 78: // readlinkat(folder, path, ...): links are followed, none is told
		name, wrong := m.fileName(a0, a1)
		switch {
		case wrong != 0:
			return failed(wrong), true
		case !m.exists(name):
			return failed(eNOENT), true
		}
		if me := m.self(); me.runs != "" && inMemory(a1, uint64(len(ownProgram)+1)) && string(m.bytes(a1, uint64(len(ownProgram)+1))) == ownProgram+"\x00" {
			text := []byte(me.runs)
			text = text[:min(uint64(len(text)), m.X[13])]
			if !inMemory(a2, uint64(len(text))) {
				return failed(eFAULT), true
			}
			m.Load(a2, text)
			return uint64(len(text)), true
		}
		return failed(eINVAL), true
	case 25: // fcntl(file, command, value)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		switch a1 {
		case 3: // F_GETFL
			return 2*b2u(f.write) | 0x400*b2u(f.append), true
		case 4: // F_SETFL
			return 0, true
		case 5, 6, 7:
			if f.folder {
				return failed(eINVAL), true
			}
			return m.lockCall(f, a1, a2), true
		}
		return failed(eINVAL), true
	case 34: // mkdirat(folder, path, mode): a folder is there as soon as a file is in it
		name, wrong := m.fileName(a0, a1)
		switch {
		case wrong != 0:
			return failed(wrong), true
		case m.Files == nil:
			return failed(eNOENT), true
		case m.exists(name):
			return failed(eEXIST), true
		case m.belowFile(name):
			return failed(eNOTDIR), true
		case len(m.made) >= maxMade:
			return failed(eNOSPC), true
		}
		at, _ := slices.BinarySearch(m.made, name)
		m.made = slices.Insert(slices.Clone(m.made), at, name) // copies of the machine have the old list
		m.Cycles += uint64(len(m.made))
		return 0, true
	case 38, 276: // renameat, renameat2(folder, path, folder, new path, flags): of a file
		from, wrong1 := m.fileName(a0, a1)
		to, wrong2 := m.fileName(a2, m.X[13])
		if wrong := max(wrong1, wrong2); wrong != 0 {
			return failed(wrong), true
		}
		if m.Files == nil || from == "" {
			return failed(eNOENT), true
		}
		if m.inMemoryFolder(from) || m.inMemoryFolder(to) {
			return m.renameMemory(from, to, m.X[14]*b2u(m.X[17] == 276)), true
		}
		files := m.walkFiles()
		for _, f := range files { // what was written to it and is not kept yet goes along
			if !f.folder && f.dirty && !f.gone && f.name == from {
				if !m.flush(f) {
					return failed(eIO), true
				}
			}
		}
		file, isFile := m.fetch(from)
		_, toFile := m.fetch(to)
		const keep = 1 // RENAME_NOREPLACE
		switch {
		case m.X[17] == 276 && m.X[14]&^keep != 0:
			return failed(eINVAL), true
		case !isFile && m.exists(from): // a folder of files: not there yet
			return failed(eXDEV), true
		case !isFile:
			return failed(eNOENT), true
		case toFile && m.X[17] == 276 && m.X[14] == keep:
			return failed(eEXIST), true
		case from == to:
			return 0, true
		case !toFile && m.exists(to):
			return failed(eISDIR), true
		case m.belowFile(to):
			return failed(eNOTDIR), true
		}
		moved := file.parts
		if moved == nil {
			moved = inBlocks(file.data)
		}
		moved.apart = false // under its new name nothing is there yet
		if m.kept+fileSize+moved.held(true) > m.keeps() {
			return failed(eNOSPC), true
		}
		if !m.Files.Remove(from) { // it came with the program
			return failed(eROFS), true
		}
		for i := range moved.slots { // Files lets go of them under the old name, and lends its copy back
			moved.slots[i].mine = moved.slots[i].block != nil
		}
		if !m.keep(to, moved) {
			m.FilesLost++
			return failed(eIO), true
		}
		for _, f := range files { // what was there is gone
			if !f.folder && f.name == to {
				f.gone = true
			}
		}
		for _, f := range files { // what is open goes with it
			if !f.folder && !f.gone && f.name == from {
				f.name = to
				if moved.apart && f.parts != nil { // it was kept: the blocks Files has now, not a second copy
					f.parts = moved
				}
			}
		}
		return 0, true
	case 35: // unlinkat(folder, path, flags)
		name, wrong := m.fileName(a0, a1)
		const folder = 0x200
		if wrong != 0 {
			return failed(wrong), true
		}
		if m.Files == nil {
			return failed(eNOENT), true
		}
		if s := m.named(name); s != nil && a2&folder == 0 { // nobody finds it any more
			s.path = ""
			return 0, true
		}
		if m.inMemoryFolder(name) && m.pieceNamed(name) != nil {
			if a2&folder != 0 {
				return failed(eNOTDIR), true
			}
			m.removeMemory(name)
			return 0, true
		}
		if name != "" && a2&folder == 0 {
			removed := m.Files.Remove(name)
			for _, f := range m.walkFiles() { // who has it open goes on with it, and nobody else sees it
				if !f.folder && f.name == name && !f.gone && (removed || f.dirty) {
					f.gone, removed = true, true
				}
			}
			if removed {
				return 0, true
			}
		}
		if name != "" {
			_, isFile := m.fetch(name)
			switch {
			case isFile && a2&folder != 0:
				return failed(eNOTDIR), true
			case isFile: // it came with the program
				return failed(eROFS), true
			}
		}
		entries, isFolder := m.list(name)
		switch {
		case !isFolder: // also a folder whose last file was removed: it went with it
			return failed(eNOENT), true
		case a2&folder == 0:
			return failed(eISDIR), true
		case len(entries) > 0:
			return failed(eNOTEMPTY), true
		}
		at, made := slices.BinarySearch(m.made, name)
		if !made {
			return failed(eROFS), true
		}
		m.Cycles += uint64(len(m.made))
		m.made = slices.Delete(slices.Clone(m.made), at, at+1) // as above
		return 0, true
	}
	return 0, false
}

// hashFiles adds the open files to what Hash covers.
func (m *Machine) hashFiles(state []byte, files []*openFile) []byte {
	add := func(values ...uint64) {
		for _, v := range values {
			state = binary.BigEndian.AppendUint64(state, v)
		}
	}
	places := map[*stored]uint64{}
	add(uint64(len(m.made)))
	for _, name := range m.made {
		state = append(append(state, name...), 0)
	}
	add(uint64(len(files)))
	for _, f := range files {
		add(f.pos, b2u(f.write), b2u(f.append), b2u(f.folder), places[f.stored])
		if places[f.stored] > 0 { // the same file, opened again
			continue
		}
		places[f.stored] = uint64(len(places)) + 1
		if f.shared != 0 {
			add(f.shared)
		}
		sum := m.sum(f)
		state = append(append(state, f.name...), 0)
		add(b2u(f.parts != nil), b2u(f.dirty), b2u(f.gone), uint64(len(f.locks)))
		for _, l := range f.locks {
			add(l.process.id, l.from, l.to, b2u(l.write))
		}
		state = append(state, sum[:]...)
	}
	state = append(append(state, m.Folder...), 0)
	add(m.FilesLost)
	return state
}

// random fills memory with bytes for a program that asks for random ones.
// They are the same in every run: a machine that every node must repeat has
// no dice. A program must not make secrets from them.
func (m *Machine) random(addr, n uint64) uint64 {
	n = min(n, 256)
	if !inMemory(addr, n) {
		return failed(eINVAL)
	}
	var block [32]byte
	for i := range n {
		if i%32 == 0 {
			block = sha256.Sum256(binary.BigEndian.AppendUint64([]byte("serv has no dice"), m.randoms))
			m.randoms++
		}
		m.write(addr+i, 1, uint64(block[i%32]))
	}
	m.charge(n * BytesAStep) // a hash for every 32 bytes
	return n
}
