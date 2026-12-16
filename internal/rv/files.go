package rv

import (
	"crypto/sha256"
	"encoding/binary"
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

// openFile is a file a program has open. The program works on its own copy;
// what it wrote goes to Files when it closes the file or exits.
type openFile struct {
	name   string
	data   []byte
	pos    uint64
	write  bool // opened for writing
	append bool // every write goes to the end
	dirty  bool // differs from what Files holds
}

const (
	firstFile = 5  // file numbers below are the standard three and the two of the poller
	maxFiles  = 64 // open at the same time
	maxPath   = 1024
	// MaxFileName is the longest name of a file, in bytes.
	MaxFileName = 200

	eIO          = 5
	eEXIST       = 17
	eISDIR       = 21
	eMFILE       = 24
	eFBIG        = 27
	eNAMETOOLONG = 36
)

// fileName reads a path from the program's memory. A relative and an
// absolute path name the same file: there is one folder tree.
func (m *Machine) fileName(addr uint64) (string, bool) {
	var raw []byte
	for i := uint64(0); ; i++ {
		b, ok := m.read(addr+i, 1)
		if !ok || i > maxPath {
			return "", false
		}
		if b == 0 {
			break
		}
		raw = append(raw, byte(b))
	}
	return strings.TrimPrefix(path.Clean("/"+string(raw)), "/"), true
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
	if !f.dirty {
		return true
	}
	if m.Files == nil || m.Files.Write(f.name, f.data) != nil {
		m.FilesLost++
		return false
	}
	f.dirty = false
	return true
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
func (m *Machine) stat(addr uint64, size uint64, folder bool) uint64 {
	if !inMemory(addr, 128) {
		return failed(eINVAL)
	}
	for i := uint64(0); i < 128; i += 8 {
		m.write(addr+i, 8, 0)
	}
	mode := uint64(0o100644)
	if folder {
		mode = 0o040755
	}
	m.write(addr+16, 4, mode)
	m.write(addr+20, 4, 1) // links
	m.write(addr+48, 8, size)
	m.write(addr+56, 4, PageSize)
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
		)
		name, ok := m.fileName(a1)
		if !ok {
			return failed(eINVAL), true
		}
		if m.Files == nil {
			return failed(eNOENT), true
		}
		if name == "" {
			return failed(eISDIR), true
		}
		if len(name) > MaxFileName {
			return failed(eNAMETOOLONG), true
		}
		data, exists := m.Files.Read(name)
		m.charge(uint64(len(data)))
		switch {
		case !exists && a2&create == 0:
			return failed(eNOENT), true
		case exists && a2&create != 0 && a2&exclusive != 0:
			return failed(eEXIST), true
		case len(data) > MaxIO:
			return failed(eFBIG), true
		}
		f := &openFile{name: name, data: slices.Clone(data), write: a2&accessMask != 0, append: a2&appendFlag != 0, dirty: !exists}
		if f.write && a2&truncate != 0 && len(f.data) > 0 {
			f.data, f.dirty = nil, true
		}
		slot := slices.Index(m.files, nil)
		if slot < 0 {
			if len(m.files) >= maxFiles {
				return failed(eMFILE), true
			}
			slot = len(m.files)
			m.files = append(m.files, nil)
		}
		m.files[slot] = f
		return uint64(slot) + firstFile, true
	case 63: // read(file, buffer, length)
		f := m.file(a0)
		if f == nil {
			return 0, false
		}
		n := min(a2, uint64(len(f.data))-min(f.pos, uint64(len(f.data))))
		if !inMemory(a1, n) {
			return failed(eINVAL), true
		}
		for i := range n {
			m.write(a1+i, 1, uint64(f.data[f.pos+i]))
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
			f.data = append(f.data, make([]byte, end-uint64(len(f.data)))...)
		}
		for i := range a2 {
			b, _ := m.read(a1+i, 1) // in range: checked above
			f.data[f.pos+i] = byte(b)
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
			base = uint64(len(f.data))
		}
		if pos := base + a1; a2 <= 2 && pos <= MaxIO {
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
			f.data = append(f.data, make([]byte, a1-uint64(len(f.data)))...)
		}
		f.dirty = true
		return 0, true
	case 82: // fsync(file): the data is kept when the file is closed
		return 0, m.file(a0) != nil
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
		return m.stat(a1, uint64(len(f.data)), false), true
	case 79: // newfstatat(folder, path, answer, flags)
		name, ok := m.fileName(a1)
		switch {
		case !ok:
			return failed(eINVAL), true
		case name == "":
			return m.stat(a2, 0, true), true
		case m.Files == nil:
			return failed(eNOENT), true
		}
		data, exists := m.Files.Read(name)
		if !exists {
			return failed(eNOENT), true
		}
		return m.stat(a2, uint64(len(data)), false), true
	case 35: // unlinkat(folder, path, flags)
		name, ok := m.fileName(a1)
		if !ok || m.Files == nil || !m.Files.Remove(name) {
			return failed(eNOENT), true
		}
		return 0, true
	case 34: // mkdirat: folders are there as soon as a file is in them
		return 0, true
	}
	return 0, false
}

// hashFiles adds the open files to what Hash covers.
func (m *Machine) hashFiles(state []byte) []byte {
	state = binary.BigEndian.AppendUint64(state, uint64(len(m.files)))
	for _, f := range m.files {
		if f == nil {
			state = append(state, 0)
			continue
		}
		sum := sha256.Sum256(f.data)
		state = append(append(append(state, 1), f.name...), 0)
		state = binary.BigEndian.AppendUint64(state, f.pos)
		state = append(state, byte(b2u(f.write)), byte(b2u(f.append)), byte(b2u(f.dirty)))
		state = append(state, sum[:]...)
	}
	errs := sha256.Sum256(m.errors)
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
