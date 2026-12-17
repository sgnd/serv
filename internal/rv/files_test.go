package rv

import (
	"errors"
	"strings"
	"testing"
)

// shelf is Files in memory. It refuses a file named "full".
// atHere is AT_FDCWD: a relative path starts at the current folder.
const atHere = ^uint64(99)

type shelf map[string][]byte

func (s shelf) Read(name string) ([]byte, bool) { v, ok := s[name]; return v, ok }
func (s shelf) Write(name string, data []byte) error {
	if name == "full" {
		return errors.New("no room")
	}
	s[name] = append([]byte(nil), data...)
	return nil
}
func (s shelf) Remove(name string) bool {
	_, ok := s[name]
	delete(s, name)
	return ok
}

// sys makes one system call on a machine that only has an ecall to run.
func sys(m *Machine, number uint64, args ...uint64) int64 {
	m.PC = 0x1000
	m.X[17] = number
	copy(m.X[10:], args)
	m.Step()
	return int64(m.X[10])
}

func fileMachine(files Files) *Machine {
	m := linuxMachine(ecallWord)
	m.Files = files
	return m
}

const (
	nameAt = 0x3000 // where the tests put a file name
	bufAt  = 0x4000 // and what they read and write

	oWrite, oCreate, oExclusive, oTruncate, oAppend = 1, 0x40, 0x80, 0x200, 0x400
)

func open(m *Machine, name string, flags uint64) int64 {
	m.Load(nameAt, append([]byte(name), 0))
	return sys(m, 56, atHere, nameAt, flags)
}

func put(m *Machine, fd int64, text string) int64 {
	m.Load(bufAt, []byte(text))
	return sys(m, 64, uint64(fd), bufAt, uint64(len(text)))
}

func get(m *Machine, fd int64, n uint64) string {
	got := sys(m, 63, uint64(fd), bufAt, n)
	if got < 0 {
		return "error"
	}
	out := make([]byte, got)
	for i := range out {
		b, _ := m.read(bufAt+uint64(i), 1)
		out[i] = byte(b)
	}
	return string(out)
}

func TestFilesOfAProgram(t *testing.T) {
	s := shelf{"old": []byte("0123456789")}
	m := fileMachine(s)

	if fd := open(m, "missing", 0); fd != -eNOENT {
		t.Errorf("a missing file opened: %d", fd)
	}
	if fd := open(m, "old", oCreate|oExclusive); fd != -eEXIST {
		t.Errorf("exclusive create of a file that is there: %d", fd)
	}
	if fd := open(m, strings.Repeat("n", MaxFileName+1), oCreate|oWrite); fd != -eNAMETOOLONG {
		t.Errorf("a name that is too long: %d", fd)
	}

	// Read, seek, read again.
	fd := open(m, "/a/../old", 0) // the same file by another spelling
	if fd != firstFile {
		t.Fatalf("open: %d", fd)
	}
	if got := get(m, fd, 4); got != "0123" {
		t.Errorf("read %q", got)
	}
	if pos := sys(m, 62, uint64(fd), 8, 0); pos != 8 {
		t.Errorf("seek to 8: %d", pos)
	}
	if got := get(m, fd, 100); got != "89" {
		t.Errorf("read at the end %q", got)
	}
	if n := put(m, fd, "x"); n != -eBADF {
		t.Errorf("write to a file opened for reading: %d", n)
	}
	if pos := sys(m, 62, uint64(fd), ^uint64(0), 0); pos != -eINVAL {
		t.Errorf("seek before the start: %d", pos)
	}
	if r := sys(m, 57, uint64(fd)); r != 0 {
		t.Errorf("close: %d", r)
	}
	if r := sys(m, 57, uint64(fd)); r != -eBADF {
		t.Errorf("close of a closed file: %d", r)
	}
	if r := sys(m, 62, 40, 0, 0); r != -eBADF {
		t.Errorf("seek in a file that was never open: %d", r)
	}

	// Append, truncate, and nothing is kept before the close.
	fd = open(m, "old", oWrite|oAppend)
	put(m, fd, "AB")
	if string(s["old"]) != "0123456789" {
		t.Error("the write was kept before the file was closed")
	}
	sys(m, 57, uint64(fd))
	if string(s["old"]) != "0123456789AB" {
		t.Errorf("after append: %q", s["old"])
	}
	fd = open(m, "old", oWrite|oTruncate)
	put(m, fd, "new")
	sys(m, 57, uint64(fd))
	if string(s["old"]) != "new" {
		t.Errorf("after truncate: %q", s["old"])
	}

	// A new file left open is kept when the program exits.
	fd = open(m, "dir/fresh", oWrite|oCreate)
	put(m, fd, "kept")
	sys(m, 94, 0)
	if string(s["dir/fresh"]) != "kept" || m.Halt != Exited || m.FilesLost != 0 {
		t.Errorf("at exit: %q, halt %d, lost %d", s["dir/fresh"], m.Halt, m.FilesLost)
	}

	// Remove.
	m = fileMachine(s)
	m.Load(nameAt, append([]byte("old"), 0))
	if r := sys(m, 35, atHere, nameAt, 0); r != 0 || s["old"] != nil {
		t.Errorf("remove: %d", r)
	}
	if r := sys(m, 35, atHere, nameAt, 0); r != -eNOENT {
		t.Errorf("remove again: %d", r)
	}
}

// A file that cannot be kept is counted, also when the program does not
// look at what close answers.
func TestAFileThatCannotBeKeptIsCounted(t *testing.T) {
	m := fileMachine(shelf{})
	fd := open(m, "full", oWrite|oCreate)
	put(m, fd, "data")
	sys(m, 94, 0)
	if m.FilesLost != 1 {
		t.Errorf("lost %d files, want 1", m.FilesLost)
	}
}

// The bytes a system call moves count as steps, so a step limit also limits
// that work.
func TestMovingBytesCostsSteps(t *testing.T) {
	m := fileMachine(shelf{"big": make([]byte, 1<<20)})
	fd := open(m, "big", 0)
	before := m.Cycles
	sys(m, 63, uint64(fd), bufAt, 1<<20)
	if cost := m.Cycles - before; cost < (1<<20)/bytesAStep {
		t.Errorf("reading 1 MiB cost %d steps", cost)
	}
}

func TestOpenFilesAreInTheHash(t *testing.T) {
	a, b := fileMachine(shelf{}), fileMachine(shelf{})
	fa, fb := open(a, "f", oWrite|oCreate), open(b, "f", oWrite|oCreate)
	if a.Hash() != b.Hash() {
		t.Fatal("two machines that did the same differ")
	}
	put(a, fa, "x")
	put(b, fb, "y")
	if a.Hash() == b.Hash() {
		t.Error("what a program wrote to a file is not in the hash")
	}
}
