package rv

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"
)

const (
	sRead, sWrite, sSeek, sCut, sStat, sStatFile = 63, 64, 62, 46, 79, 80
	sMap, sUnmap, sClose, sUnlink, sRename       = 222, 215, 57, 35, 276
)

// mapped is a file in memory, mapped by the process whose turn it is.
func mapped(m *Machine, fd int64, length uint64) int64 {
	const read, write, share = 1, 2, 1
	return sys(m, sMap, 0, length, read|write, share, uint64(fd), 0)
}

func removed(m *Machine, name string) int64 {
	m.Load(nameAt, append([]byte(name), 0))
	return sys(m, sUnlink, atHere, nameAt, 0)
}

// What shm_open does: one process makes a file, gives it a size and maps
// it, another finds it by its name, and what one writes the other reads.
// Nothing of it reaches the files that are kept.
func TestFilesInMemoryAreShared(t *testing.T) {
	kept := shelf{}
	m := fileMachine(kept)
	child := m.start(t)
	fd := open(m, "/dev/shm/seg", oCreate|oExclusive|2)
	if fd < 0 || sys(m, sCut, uint64(fd), 3*PageSize) != 0 {
		t.Fatalf("no file of three pages: %d", fd)
	}
	at := mapped(m, fd, 3*PageSize)
	if at < commonBase || at >= commonEnd {
		t.Fatalf("mapped at %#x", at)
	}
	m.write(uint64(at)+PageSize, 8, 7)
	sys(m, sClose, uint64(fd))

	m.on(child)
	other := open(m, "/dev/shm/seg", 2)
	if got := sys(m, sStatFile, uint64(other), scratch); got != 0 {
		t.Fatalf("fstat: %d", got)
	}
	if size, _ := m.read(scratch+48, 8); size != 3*PageSize {
		t.Errorf("it has %d bytes", size)
	}
	if got := mapped(m, other, 3*PageSize); got != at {
		t.Errorf("the other has it at %#x, want %#x", got, at)
	}
	if v, _ := m.read(uint64(at)+PageSize, 8); v != 7 {
		t.Errorf("the other reads %d", v)
	}
	put(m, other, "by write")
	m.on(1)
	if got := string(m.bytes(uint64(at), 8)); got != "by write" {
		t.Errorf("mapped memory holds %q", got)
	}
	if got := open(m, "/dev/shm/seg", oCreate|oExclusive|2); got != -eEXIST {
		t.Errorf("made twice: %d", got)
	}

	// Without a name it stays for who has it, and then it is gone.
	if got := removed(m, "/dev/shm/seg"); got != 0 {
		t.Fatalf("unlink: %d", got)
	}
	if got := open(m, "/dev/shm/seg", 2); got != -eNOENT {
		t.Errorf("found without a name: %d", got)
	}
	if v, _ := m.read(uint64(at)+PageSize, 8); v != 7 {
		t.Errorf("who has it reads %d", v)
	}
	sys(m, sUnmap, uint64(at), 3*PageSize)
	if len(m.common.pieces) != 1 {
		t.Error("it went while the other has it")
	}
	m.on(child)
	sys(m, 94, 0)
	m.on(1)
	if len(m.common.pieces) != 0 || m.commonPages() != 0 {
		t.Errorf("%d pieces and %d pages stay", len(m.common.pieces), m.commonPages())
	}
	if len(kept) != 0 || m.FilesLost != 0 {
		t.Errorf("kept: %v, lost: %d", kept, m.FilesLost)
	}
}

// A file in memory answers as one that is kept would: both are asked the
// same, beside a plain list of bytes. Copies of the machine go on alike, and
// a neighbour in memory makes the file move.
func TestAFileInMemoryIsAFile(t *testing.T) {
	const most = 40_000
	r := rand.New(rand.NewSource(1))
	m := fileMachine(shelf{})
	fd := uint64(open(m, "/dev/shm/f", oCreate|2))
	var want []byte
	pos := 0
	for i := range 2000 {
		if r.Intn(20) == 0 {
			c := m.Clone()
			if c.Hash() != m.Hash() {
				t.Fatalf("%d: a copy has another hash", i)
			}
			m = c
		}
		switch r.Intn(5) {
		case 0:
			pos = r.Intn(most)
			sys(m, sSeek, fd, uint64(pos), 0)
		case 1:
			size := r.Intn(most)
			if got := sys(m, sCut, fd, uint64(size)); got != 0 {
				t.Fatalf("%d: ftruncate to %d: %d", i, size, got)
			}
			if size < len(want) {
				want = want[:size:size]
			} else {
				want = append(want, make([]byte, size-len(want))...)
			}
		case 2:
			text := bytes.Repeat([]byte{byte(i) | 1}, 1+r.Intn(9000))
			m.Load(0x80000, text)
			if got := sys(m, sWrite, fd, 0x80000, uint64(len(text))); got != int64(len(text)) {
				t.Fatalf("%d: write: %d", i, got)
			}
			if end := pos + len(text); end > len(want) {
				want = append(want, make([]byte, end-len(want))...)
			}
			pos += copy(want[pos:], text)
		case 3:
			n := min(1+r.Intn(9000), max(len(want)-pos, 0))
			if got := sys(m, sRead, fd, 0x80000, uint64(n)); got != int64(n) || !bytes.Equal(m.bytes(0x80000, uint64(n)), want[min(pos, len(want)):][:n]) {
				t.Fatalf("%d: %d bytes at %d are not what was written", i, got, pos)
			}
			pos += n
		case 4: // what stands behind it, so that it has to move when it grows
			name := string(rune('a' + r.Intn(3)))
			if removed(m, "/dev/shm/"+name) != 0 {
				sys(m, sClose, uint64(open(m, "/dev/shm/"+name, oCreate|2)))
			}
		}
		if got := sys(m, sSeek, fd, 0, 2); got != int64(len(want)) {
			t.Fatalf("%d: it is %d bytes long, want %d", i, got, len(want))
		}
		sys(m, sSeek, fd, uint64(pos), 0)
	}
}

func TestTheFolderOfMemory(t *testing.T) {
	m := fileMachine(shelf{"dev/shm/old": []byte("came with the image"), "plain": []byte("p")})
	stat := func(name string) int64 {
		m.Load(nameAt, append([]byte(name), 0))
		return sys(m, sStat, atHere, nameAt, scratch, 0)
	}
	if stat("/dev/shm") != 0 || stat("/dev/shm/old") != -eNOENT || open(m, "/dev/shm/old", 0) != -eNOENT {
		t.Error("the folder is not there, or shows what the image has at its place")
	}
	open(m, "/dev/shm/b", oCreate|2)
	open(m, "/dev/shm/a", oCreate|2)
	if got, ok := m.list("dev/shm"); !ok || len(got) != 2 || got[0] != "a" || got[1] != "b" {
		t.Errorf("it holds %q", got)
	}
	if got := open(m, "/dev/shm/none/a", oCreate|2); got != -eNOENT {
		t.Errorf("a file in a folder that is not there: %d", got)
	}
	rename := func(from, to string, flags uint64) int64 {
		m.Load(nameAt, append([]byte(from), 0))
		m.Load(nameAt+256, append([]byte(to), 0))
		return sys(m, sRename, atHere, nameAt, atHere, nameAt+256, flags)
	}
	for _, c := range []struct {
		from, to string
		flags    uint64
		want     int64
	}{
		{"/dev/shm/a", "/dev/shm/b", 1, -eEXIST},
		{"/dev/shm/a", "/plain2", 0, -eXDEV},
		{"/plain", "/dev/shm/c", 0, -eXDEV},
		{"/dev/shm/none", "/dev/shm/c", 0, -eNOENT},
		{"/dev/shm/a", "/dev/shm/b", 0, 0},
	} {
		if got := rename(c.from, c.to, c.flags); got != c.want {
			t.Errorf("%s to %s: %d, want %d", c.from, c.to, got, c.want)
		}
	}
	if got, _ := m.list("dev/shm"); len(got) != 1 || got[0] != "b" {
		t.Errorf("after the rename it holds %q", got)
	}
}

func TestWhatAFileInMemoryRefuses(t *testing.T) {
	const read, write, share, private, fixed = 1, 2, 1, 2, 0x10
	m := fileMachine(shelf{})
	fd := uint64(open(m, "/dev/shm/f", oCreate|2))
	sys(m, sCut, fd, PageSize+1)
	reads := uint64(open(m, "/dev/shm/f", 0))
	for name, c := range map[string]struct {
		fd, length, protection, flags, offset uint64
		want                                  int64
	}{
		"nothing":             {fd, 0, read, share, 0, -eINVAL},
		"a private copy":      {fd, 100, read, private, 0, -eNODEV},
		"a part":              {fd, 100, read, share, PageSize, -eNODEV},
		"at a place":          {fd, 100, read, share | fixed, 0, -eINVAL},
		"more than it has":    {fd, 2*PageSize + 1, read, share, 0, -eNOMEM},
		"to write, only read": {reads, 100, read | write, share, 0, -eACCES},
	} {
		if got := sys(m, sMap, 0, c.length, c.protection, c.flags, c.fd, c.offset); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	if got := put(m, int64(reads), "x"); got != -eBADF {
		t.Errorf("written through a number to read: %d", got)
	}
	if got := sys(m, sCut, fd, commonEnd-commonBase+1); got != -eFBIG {
		t.Errorf("larger than there are addresses: %d", got)
	}
	mapped(m, int64(fd), PageSize)
	open(m, "/dev/shm/behind", oCreate|2)
	if got := sys(m, sCut, fd, 3*PageSize); got != -eNOSPC {
		t.Errorf("moved while it is mapped: %d", got)
	}
	for i := range maxPieces - 2 {
		more := open(m, fmt.Sprint("/dev/shm/", i), oCreate|2)
		if more < 0 {
			t.Fatalf("file %d: %d", i, more)
		}
		sys(m, sClose, uint64(more))
	}
	if got := open(m, "/dev/shm/more", oCreate|2); got != -eNOSPC {
		t.Errorf("one file too many: %d", got)
	}
}

// A process that has no number left makes no file.
func TestAFileInMemoryNeedsANumber(t *testing.T) {
	m := fileMachine(shelf{})
	open(m, "/dev/shm/there", oCreate|2)
	for i := 0; ; i++ {
		fd := open(m, "/dev/shm/there", 2)
		if fd == -eMFILE {
			break
		}
		if fd < 0 || i > maxNumbers {
			t.Fatalf("open %d: %d", i, fd)
		}
	}
	if got := open(m, "/dev/shm/new", oCreate|2); got != -eMFILE {
		t.Errorf("one more: %d", got)
	}
	if got, _ := m.list("dev/shm"); len(got) != 1 || len(m.common.pieces) != 1 {
		t.Errorf("the folder holds %q", got)
	}
}

// Memory in files is counted as memory, and costs what a page costs.
func TestFilesInMemoryTakeRoom(t *testing.T) {
	m := fileMachine(shelf{})
	fd := uint64(open(m, "/dev/shm/f", oCreate|2))
	before, pages := m.Cycles, m.Pages()
	sys(m, sCut, fd, 100*PageSize)
	if m.Pages() != pages {
		t.Error("a hole takes room")
	}
	m.Load(0x80000, bytes.Repeat([]byte{1}, PageSize))
	pages = m.Pages()
	for range 100 {
		sys(m, sWrite, fd, 0x80000, PageSize)
	}
	if got := m.Pages() - pages; got != 100 {
		t.Errorf("100 pages of a file count as %d", got)
	}
	if got := m.Cycles - before; got < 100*PageSteps {
		t.Errorf("they cost %d steps", got)
	}
	m.Room = m.Pages() + 10
	for i := 0; i < 20 && m.Halt == Running; i++ {
		sys(m, sWrite, fd, 0x80000, PageSize)
	}
	if m.Halt != FaultRoom {
		t.Errorf("halt %d: it takes more than there is", m.Halt)
	}
}

// Each container has a folder of its own.
func TestEachContainerHasItsMemoryFiles(t *testing.T) {
	m := fileMachine(shelf{})
	m.self().root = "one"
	open(m, "/dev/shm/f", oCreate|2)
	m.self().root = "two"
	if got := open(m, "/dev/shm/f", 0); got != -eNOENT {
		t.Errorf("the other container finds it: %d", got)
	}
	if got, ok := m.list("two/dev/shm"); !ok || len(got) != 0 {
		t.Errorf("its folder holds %q", got)
	}
}

// Two files of one content can have more or fewer addresses, and that decides
// whether they can grow: the hash tells it.
func TestTheAddressesOfAFileAreInTheHash(t *testing.T) {
	m := fileMachine(shelf{})
	fd := uint64(open(m, "/dev/shm/f", oCreate|2))
	sys(m, sCut, fd, 3*PageSize)
	c := m.Clone()
	if c.Hash() != m.Hash() {
		t.Fatal("a copy has another hash")
	}
	c.common.pieces[0].length = PageSize
	if c.Hash() == m.Hash() {
		t.Error("the hash does not tell how many addresses it has")
	}
}

// Nodes that differ in the name or the content of such a file differ in the
// hash of the machine.
func TestFilesInMemoryAreInTheHash(t *testing.T) {
	made := func(name, text string) [32]byte {
		m := fileMachine(shelf{})
		put(m, open(m, "/dev/shm/"+name, oCreate|2), text)
		m.Load(nameAt, make([]byte, 64)) // where the name was
		m.Load(bufAt, make([]byte, 64))
		return m.Hash()
	}
	one := made("a", "x")
	if one != made("a", "x") {
		t.Error("the same file has two hashes")
	}
	if one == made("b", "x") {
		t.Error("the hash does not tell the name")
	}
	if one == made("a", "y") {
		t.Error("the hash does not tell the content")
	}
}
