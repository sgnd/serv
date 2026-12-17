package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"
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

// ReadOnly is a Files that can tell that nothing can be written now.
type ReadOnly interface{ ReadOnly() bool }

func (m *Machine) readOnly() bool {
	f, ok := m.Files.(ReadOnly)
	return ok && f.ReadOnly()
}

// openFile is a file a program has open. The program works on its own copy;
// what it wrote goes to Files when it closes the file or exits.
type openFile struct {
	name   string
	data   []byte
	pos    uint64
	write  bool // opened for writing
	append bool // every write goes to the end
	dirty  bool // differs from what Files holds
	gone   bool // its name was removed: what is written goes nowhere

	folder  bool     // it is a folder: pos counts the entries the program was told
	entries []string // what was in it when it was opened
	digest  [32]byte // of entries, or of data that cannot change
	known   bool     // digest is there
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
	if f.write || len(f.data) == 0 {
		return sha256.Sum256(f.data)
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
// memory: files it has open to write to, and what is in its sockets.
func (m *Machine) OpenSize() uint64 {
	var n uint64
	for i, f := range m.files {
		if f != nil && f.write && slices.Index(m.files, f) == i { // once, if it has two numbers
			n += uint64(len(f.data))
		}
	}
	if m.net != nil {
		n += uint64(len(m.net.response))
		for _, s := range m.net.socks {
			if s != nil {
				n += uint64(len(s.in) + len(s.out) + 32*len(s.watch))
			}
		}
	}
	return n + uint64(len(m.errors))
}

const (
	firstFile = 5  // file numbers below are the standard three and the two of the poller
	maxFiles  = 64 // open at the same time
	maxPath   = 1024
	// MaxFileName is the longest name of a file, in bytes.
	MaxFileName = 200
	// MaxKept is the most bytes of files one run, or one request to a
	// server, may have kept, every time a file is kept counted.
	MaxKept = 64 << 20
	// fileSize is what a file counts for in MaxKept beside its bytes, so
	// that the number of files one run makes is limited too.
	fileSize = 4 << 10

	eIO          = 5
	eFAULT       = 14
	eEXIST       = 17
	eXDEV        = 18
	eISDIR       = 21
	eMFILE       = 24
	eFBIG        = 27
	eNAMETOOLONG = 36
	eNOTDIR      = 20
	eROFS        = 30
	eNOTEMPTY    = 39
)

// list asks Files for a folder, and charges the program for the answer.
func (m *Machine) list(name string) ([]string, bool) {
	l, ok := m.Files.(Lister)
	if !ok {
		return nil, false
	}
	entries, ok, work := l.List(name)
	m.Cycles += work
	return entries, ok
}

// belowFile reports whether a part on the way to name is a file.
func (m *Machine) belowFile(name string) bool {
	for i, c := range []byte(name) {
		if c == '/' {
			data, isFile := m.Files.Read(name[:i])
			m.charge(uint64(len(data)))
			if isFile {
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
	data, ok := m.Files.Read(name)
	m.charge(uint64(len(data)))
	if ok {
		return true
	}
	_, ok = m.list(name)
	return ok
}

// fileName reads a path from the program's memory. A relative path starts
// at the open folder the number names, or else at the top. What is wrong
// with it is told as an error number, or 0.
func (m *Machine) fileName(folder, addr uint64) (name string, wrong uint64) {
	var raw []byte
	for i := uint64(0); ; i++ {
		b, ok := m.read(addr+i, 1)
		switch {
		case !ok:
			return "", eFAULT
		case i > maxPath:
			return "", eNAMETOOLONG
		}
		if b == 0 {
			break
		}
		raw = append(raw, byte(b))
	}
	const here = -100 // atFolder, as the program writes it
	if len(raw) == 0 {
		return "", eNOENT
	}
	if raw[0] != '/' {
		if f := m.file(folder); f != nil && f.folder {
			raw = append([]byte(f.name+"/"), raw...)
		} else if int32(folder) != here {
			return "", eBADF
		} else if m.Folder != "" {
			raw = append([]byte(m.Folder+"/"), raw...)
		}
	}
	m.charge(uint64(16 * len(raw)))
	name = strings.TrimPrefix(path.Clean("/"+string(raw)), "/")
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

// number gives an open file a number, the first free one from least on. A
// file can have more than one: they share the place it is read from.
func (m *Machine) number(f *openFile, least uint64) uint64 {
	slot := max(least, firstFile) - firstFile
	for ; slot < uint64(len(m.files)) && m.files[slot] != nil; slot++ {
	}
	if slot >= maxFiles {
		return failed(eMFILE)
	}
	for uint64(len(m.files)) <= slot {
		m.files = append(m.files, nil)
	}
	m.files[slot] = f
	return slot + firstFile
}

func (m *Machine) file(fd uint64) *openFile {
	if fd < firstFile || fd-firstFile >= uint64(len(m.files)) {
		return nil
	}
	return m.files[fd-firstFile]
}

// flush hands what the program wrote to Files. What cannot be kept is
// counted in FilesLost: whoever runs the machine must not take such a run
// for a good one.
func (m *Machine) flush(f *openFile) bool {
	if !f.dirty || f.gone {
		return true
	}
	m.charge(2 * uint64(len(f.data)))
	if !m.keep(f.name, f.data) {
		m.FilesLost++
		return false
	}
	f.dirty = false
	return true
}

// keep gives a file to Files, as long as the run may keep more.
func (m *Machine) keep(name string, data []byte) bool {
	m.kept += fileSize + uint64(len(data))
	return m.Files != nil && m.kept <= MaxKept && m.Files.Write(name, data) == nil
}

// flushAll is for the end of the program: files it left open are kept too.
func (m *Machine) flushAll() {
	for _, f := range m.files {
		if f != nil {
			m.flush(f)
		}
	}
}

// stat writes what Linux tells about a file: an ordinary file of a size, or
// a folder.
//
// Its time is made of its content, as a number of seconds: no time is kept,
// and a program that remembers the time of a file to see whether it changed,
// as Python does, must see that it did.
func (m *Machine) stat(addr uint64, name string, data []byte, folder bool) uint64 {
	size := uint64(len(data))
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
	number := fnv.New64a() // a loader takes two files with one number for the same file
	number.Write([]byte(name))
	m.write(addr+8, 8, number.Sum64())
	m.write(addr+16, 4, mode)
	m.write(addr+20, 4, 1) // links
	m.write(addr+48, 8, size)
	m.write(addr+56, 4, PageSize)
	if !folder {
		for _, at := range []uint64{72, 88, 104} { // used, changed, its entry changed
			m.write(addr+at, 8, uint64(crc32.ChecksumIEEE(data)))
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
		var data []byte
		exists := false
		if name != "" {
			data, exists = m.Files.Read(name)
			m.charge(uint64(len(data)))
		}
		var folder *openFile
		if !exists {
			if entries, ok := m.list(name); ok {
				folder = &openFile{name: name, folder: true, entries: entries, digest: sha256.Sum256([]byte(strings.Join(entries, "\x00"))), known: true}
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
		case a2&accessMask != 0 && m.readOnly():
			return failed(eROFS), true
		case len(data) > MaxIO && a2&accessMask != 0:
			return failed(eFBIG), true
		}
		f := folder
		if f == nil {
			f = &openFile{name: name, data: data, write: a2&accessMask != 0, append: a2&appendFlag != 0, dirty: !exists}
		}
		if f.write {
			f.data = slices.Clone(data)
		}
		if f.write && a2&truncate != 0 && len(f.data) > 0 {
			f.data, f.dirty = nil, true
		}
		return m.number(f, firstFile), true
	case 63: // read(file, buffer, length)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if f.folder {
			return failed(eISDIR), true
		}
		n := min(a2, uint64(len(f.data))-min(f.pos, uint64(len(f.data))))
		if !inMemory(a1, n) {
			return failed(eINVAL), true
		}
		if n > 0 { // pos can be past the end
			m.Load(a1, f.data[f.pos:f.pos+n])
		}
		f.pos += n
		m.charge(n)
		return n, true
	case 64: // write(file, buffer, length)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if f.append {
			f.pos = uint64(len(f.data))
		}
		switch {
		case !f.write:
			return failed(eBADF), true
		case !inMemory(a1, a2):
			return failed(eINVAL), true
		case f.pos > MaxIO || a2 > MaxIO-f.pos:
			return failed(eFBIG), true
		}
		if end := f.pos + a2; end > uint64(len(f.data)) {
			m.charge(end - uint64(len(f.data)))
			f.data = append(f.data, make([]byte, end-uint64(len(f.data)))...)
		}
		copy(f.data[f.pos:], m.bytes(a1, a2)) // in range: checked above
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
			base = uint64(len(f.data))
		}
		if pos := base + a1; a2 <= 2 && pos <= max(MaxIO, uint64(len(f.data))) {
			f.pos = pos
			return pos, true
		}
		return failed(eINVAL), true
	case 46: // ftruncate(file, length)
		f := m.file(a0)
		switch {
		case f == nil:
			return 0, false
		case !f.write || a1 > MaxIO:
			return failed(eINVAL), true
		case a1 <= uint64(len(f.data)):
			f.data = f.data[:a1]
		default:
			m.charge(a1 - uint64(len(f.data)))
			f.data = append(f.data, make([]byte, a1-uint64(len(f.data)))...)
		}
		f.dirty = true
		return 0, true
	case 82: // fsync(file)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if !m.flush(f) {
			return failed(eIO), true
		}
		return 0, true
	case 57: // close(file)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		m.files[a0-firstFile] = nil
		if !m.flush(f) {
			return failed(eIO), true
		}
		return 0, true
	case 80: // fstat(file, answer)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		return m.stat(a1, f.name, f.data, f.folder), true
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
			at := a1 + written
			for i := uint64(0); i < size; i += 8 {
				m.write(at+i, 8, 0)
			}
			m.write(at, 8, f.pos+1)   // a number of the file: any but 0
			m.write(at+8, 8, f.pos+1) // where the next entry is
			m.write(at+16, 2, size)
			m.write(at+18, 1, kind)
			for i := range len(name) {
				m.write(at+19+uint64(i), 1, uint64(name[i]))
			}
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
		data, exists := m.Files.Read(name)
		m.charge(uint64(len(data)))
		if !exists {
			if _, ok := m.list(name); ok {
				return m.stat(a2, name, nil, true), true
			}
			return failed(eNOENT), true
		}
		return m.stat(a2, name, data, false), true
	case 49: // chdir(name)
		name, wrong := m.fileName(atFolder, a0)
		if wrong != 0 {
			return failed(wrong), true
		}
		if _, ok := m.list(name); ok {
			m.Folder = name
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
		m.Folder = f.name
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
		return failed(eINVAL), true
	case 25: // fcntl(file, command, value)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		if command := a1; command == 6 || command == 7 { // F_SETLK, F_SETLKW: nobody else has it open
			return 0, true
		}
		if command := a1; command == 0 || command == 1030 { // F_DUPFD, F_DUPFD_CLOEXEC: a second number, at least a2
			return m.number(f, a2), true
		}
		return fcntl(a1, 2*b2u(f.write)|0x400*b2u(f.append)), true
	case 23: // dup(file)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		return m.number(f, firstFile), true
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
		case m.readOnly():
			return failed(eROFS), true
		}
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
		for _, f := range m.files { // what was written to it and is not kept yet goes along
			if f != nil && f.dirty && !f.gone && f.name == from {
				if !m.flush(f) {
					return failed(eIO), true
				}
			}
		}
		data, isFile := m.Files.Read(from)
		m.charge(2 * uint64(len(data)))
		_, toFile := m.Files.Read(to)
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
		case !m.Files.Remove(from): // it came with the program
			return failed(eROFS), true
		}
		if !m.keep(to, data) {
			m.FilesLost++
			return failed(eIO), true
		}
		for _, f := range m.files { // what was there is gone
			if f != nil && f.name == to {
				f.gone = true
			}
		}
		for _, f := range m.files { // what is open goes with it; a file can have two numbers
			if f != nil && f.name == from {
				f.name = to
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
		if name != "" && a2&folder == 0 {
			removed := m.Files.Remove(name)
			for _, f := range m.files { // who has it open goes on with it, and nobody else sees it
				if f != nil && f.name == name && !f.gone && (removed || f.dirty) {
					f.gone, removed = true, true
				}
			}
			if removed {
				return 0, true
			}
		}
		if name != "" {
			data, isFile := m.Files.Read(name)
			m.charge(uint64(len(data)))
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
		return failed(eROFS), true
	}
	return 0, false
}

// hashFiles adds the open files to what Hash covers.
func (m *Machine) hashFiles(state []byte) []byte {
	state = binary.BigEndian.AppendUint64(state, uint64(len(m.files)))
	for i, f := range m.files {
		if f == nil {
			state = append(state, 0)
			continue
		}
		if first := slices.Index(m.files, f); first < i { // a second number of it
			state = binary.BigEndian.AppendUint64(append(state, 2), uint64(first))
			continue
		}
		sum := m.sum(f)
		state = append(append(append(state, 1), f.name...), 0)
		state = binary.BigEndian.AppendUint64(state, f.pos)
		state = append(state, byte(b2u(f.write)), byte(b2u(f.append)), byte(b2u(f.dirty)), byte(b2u(f.gone)), byte(b2u(f.folder)))
		state = append(state, sum[:]...)
	}
	errs := sha256.Sum256(m.errors)
	state = append(append(state, m.Folder...), 0)
	return binary.BigEndian.AppendUint64(append(state, errs[:]...), m.FilesLost)
}

// random fills memory with bytes for a program that asks for random ones.
// They are the same in every run: a machine that every node must repeat has
// no dice. A program must not make secrets from them.
func (m *Machine) random(addr, n uint64) uint64 {
	n = min(n, 256)
	if !inMemory(addr, n) {
		return failed(eINVAL)
	}
	count := m.kernel(kRandomCount)
	var block [32]byte
	for i := range n {
		if i%32 == 0 {
			block = sha256.Sum256(binary.BigEndian.AppendUint64([]byte("serv has no dice"), count))
			count++
		}
		m.write(addr+i, 1, uint64(block[i%32]))
	}
	m.charge(n * bytesAStep) // a hash for every 32 bytes
	m.write(kRandomCount, 8, count)
	return n
}
