package rv

import (
	"encoding/binary"
	"strings"
	"testing"
)

// tiny is an ELF file of one segment with this code, for address 0x10000.
func tiny(code ...uint32) []byte {
	le := binary.LittleEndian
	out := make([]byte, 120, 120+4*len(code))
	copy(out, "\x7fELF\x02\x01\x01")
	le.PutUint16(out[16:], 2)
	le.PutUint16(out[18:], 243)
	le.PutUint64(out[24:], 0x10000+120)
	le.PutUint64(out[32:], 64)
	le.PutUint16(out[54:], 56)
	le.PutUint16(out[56:], 1)
	le.PutUint32(out[64:], 1)
	le.PutUint64(out[80:], 0x10000)
	size := uint64(120 + 4*len(code))
	le.PutUint64(out[96:], size)
	le.PutUint64(out[104:], size)
	for _, word := range code {
		out = le.AppendUint32(out, word)
	}
	return out
}

// execMachine is a machine whose next step starts name with args.
func execMachine(s shelf, name string, args ...string) *Machine {
	m := fileMachine(s)
	m.toStart(name, args)
	return m
}

func (m *Machine) toStart(name string, args []string) {
	const list, texts = scratch + 0x1000, scratch + 0x2000
	m.Load(nameAt, []byte(name+"\x00"))
	at := uint64(texts)
	for i, a := range args {
		m.write(list+8*uint64(i), 8, at)
		m.Load(at, []byte(a+"\x00"))
		at += uint64(len(a)) + 1
	}
	m.write(list+8*uint64(len(args)), 8, 0)
	m.PC = 0x1000
	m.write(0x1000, 4, ecallWord)
	m.X[17], m.X[10], m.X[11], m.X[12] = 221, nameAt, list, list
}

// arguments reads what a program was started with.
func (m *Machine) arguments() string {
	n, _ := m.read(m.X[2], 8)
	var out []string
	for i := range n {
		at, _ := m.read(m.X[2]+8+8*i, 8)
		text := ""
		for {
			b, _ := m.read(at, 1)
			if b == 0 {
				break
			}
			text, at = text+string(rune(b)), at+1
		}
		out = append(out, text)
	}
	return strings.Join(out, "|")
}

func TestAProgramStartsAnother(t *testing.T) {
	const jump = 0x0000006f // to itself
	s := shelf{"bin/prog": tiny(jump), "bin/script": []byte("#! /bin/prog -x \nrest"), "run": []byte("#!/bin/script")}
	m := execMachine(s, "/run", "run", "a b", "")
	m.Load(nameAt+64, []byte("log\x00"))
	m.Load(scratch, []byte("text"))
	log := uint64(sys(m, 56, atHere, nameAt+64, 0x80041)) // it closes when a program starts
	sys(m, callPut, log, scratch, 4)
	sys(m, callPut, 1, scratch, 4)
	m.toStart("/run", []string{"run", "a b", ""})
	m.threads = append(m.threads, thread{blocked: true, futex: 8})
	m.Folder = "bin"
	m.Step()
	if m.Halt != Running || m.PC != 0x10000+120 {
		t.Fatalf("halt %d at %#x, answer %d", m.Halt, m.PC, int64(m.X[10]))
	}
	if got := m.arguments(); got != "/bin/prog|-x|/bin/script|/run|a b|" {
		t.Errorf("started as %q", got)
	}
	if len(m.threads) != 1 || m.Folder != "bin" || string(s["log"]) != "text" || m.file(log) != nil {
		t.Errorf("%d threads, folder %q, log %q", len(m.threads), m.Folder, s["log"])
	}
	if v, _ := m.read(scratch, 8); v != 0 {
		t.Error("the memory of the first program is still there")
	}
	if got := string(m.LinuxOutput()); got != "text" {
		t.Errorf("what was written before: %q", got)
	}
	m.Step()
	if m.Halt != Running || m.PC != 0x10000+120 {
		t.Errorf("its first step: halt %d at %#x", m.Halt, m.PC)
	}
}

func TestAProgramThatCannotStartAnotherGoesOn(t *testing.T) {
	s := shelf{"text": []byte("no program"), "none": []byte("#!/bin/none"), "loop": []byte("#!/loop"), "empty": []byte("#!\n")}
	for name, want := range map[string]int64{"/text": -eNOEXEC, "/none": -eNOENT, "/loop": -eNOEXEC, "/empty": -eNOEXEC, "/missing": -eNOENT, "": -eNOENT} {
		m := execMachine(s, name, "x")
		m.write(scratch, 8, 7)
		m.Step()
		if v, _ := m.read(scratch, 8); int64(m.X[10]) != want || m.PC != 0x1004 || v != 7 {
			t.Errorf("%q: answer %d at %#x, want %d", name, int64(m.X[10]), m.PC, want)
		}
	}
	m := execMachine(s, "/text", strings.Repeat("a", maxArgs))
	if m.Step(); int64(m.X[10]) != -eE2BIG {
		t.Errorf("too many arguments: %d", int64(m.X[10]))
	}
	m = execMachine(s, "/text")
	m.X[11] = 1<<AddrBits - 4
	if m.Step(); int64(m.X[10]) != -eFAULT {
		t.Errorf("a list outside of memory: %d", int64(m.X[10]))
	}
}

// A program with more memory than it may have is stopped, also as it starts.
func TestStartingAnotherKeepsToTheRoom(t *testing.T) {
	m := execMachine(shelf{"prog": tiny(make([]uint32, 5*PageSize)...)}, "/prog", "x")
	m.Room = 4
	if m.Step(); m.Halt != FaultRoom {
		t.Errorf("halt %d", m.Halt)
	}
}

// folders is a shelf with the folder a/b.
type folders struct{ shelf }

func (folders) List(name string) ([]string, bool, uint64) { return []string{"file"}, name == "a/b", 1 }

func TestTheFolderAProgramIsIn(t *testing.T) {
	m := fileMachine(folders{shelf{"a/b/file": []byte("x"), "top": nil}})
	m.Load(nameAt, []byte("a/b\x00"))
	m.Load(nameAt+64, []byte("../b/file\x00"))
	m.Load(nameAt+128, []byte("/top\x00"))
	m.Load(nameAt+192, []byte("/missing\x00"))
	before := m.Hash()
	if got := sys(m, 49, nameAt); got != 0 || m.Folder != "a/b" {
		t.Fatalf("chdir: %d, %q", got, m.Folder)
	}
	m.X, m.Cycles = [32]uint64{}, 0
	if m.Hash() == before {
		t.Error("the folder is not in the hash")
	}
	fd := sys(m, 56, atHere, nameAt+64, 0)
	if fd < 3 {
		t.Errorf("a name from there: %d", fd)
	}
	if got := sys(m, 17, scratch, 100); got != 5 || string(m.bytes(scratch, 5)) != "/a/b\x00" {
		t.Errorf("getcwd: %d", got)
	}
	for i, c := range [][3]int64{{17, scratch, -eRANGE}, {49, nameAt + 128, -eNOTDIR}, {49, nameAt + 192, -eNOENT}, {50, fd, -eNOTDIR}, {50, 60, -eBADF}} {
		if got := sys(m, uint64(c[0]), uint64(c[1]), 3); got != c[2] {
			t.Errorf("call %d: %d, want %d", i, got, c[2])
		}
	}
}

// A second number of a file shares the place, in a copy of the machine too.
func TestAFileHasTwoNumbers(t *testing.T) {
	m := fileMachine(shelf{"f": []byte("abcdef")})
	m.Load(nameAt, []byte("f\x00"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0))
	if got := sys(m, 25, fd, 1030, 10); got != 10 {
		t.Fatalf("F_DUPFD_CLOEXEC: %d", got)
	}
	other := m.Clone()
	for i, c := range []*Machine{m, other} {
		sys(c, 63, 10, scratch, 2)
		sys(c, 57, 10)
		if sys(c, 63, fd, scratch, 2); string(c.bytes(scratch, 2)) != "cd" {
			t.Errorf("machine %d reads %q", i, c.bytes(scratch, 2))
		}
	}
	if got := sys(m, 25, fd, 0, 1000); got != -eINVAL {
		t.Errorf("a number that is too high: %d", got)
	}
}

// A file with two numbers that is renamed stays the file under its new name.
func TestAFileWithTwoNumbersIsRenamed(t *testing.T) {
	s := shelf{}
	m := fileMachine(s)
	m.Load(nameAt, []byte("tmp\x00"))
	m.Load(nameAt+64, []byte("final\x00"))
	m.Load(scratch, []byte("onetwo"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0x42))
	sys(m, 23, fd)
	sys(m, callPut, fd, scratch, 3)
	sys(m, 276, atHere, nameAt, atHere, nameAt+64, 0)
	sys(m, callPut, fd, scratch+3, 3)
	if got := sys(m, 82, fd); got != 0 || string(s["final"]) != "onetwo" {
		t.Errorf("fsync %d, the file holds %q", got, s["final"])
	}
	one := m.OpenSize()
	if sys(m, 57, fd); one-m.OpenSize() >= 6 { // the bytes are there as long as one number is
		t.Errorf("it counts for %d bytes, then %d", one, m.OpenSize())
	}
}

// still is a shelf nothing can be written to.
type still struct{ shelf }

func (still) ReadOnly(string) bool { return true }

func TestFilesThatCannotBeWritten(t *testing.T) {
	m := fileMachine(still{shelf{"f": []byte("x")}})
	m.Load(nameAt, []byte("f\x00"))
	m.Load(nameAt+64, []byte("new\x00"))
	for i, c := range [][3]uint64{{56, nameAt, 2}, {56, nameAt + 64, 0x42}, {56, nameAt + 64, 0x40}} {
		if got := sys(m, c[0], atHere, c[1], c[2]); got != -eROFS {
			t.Errorf("call %d: %d", i, got)
		}
	}
	// A folder for later: nothing is kept of it, so nothing is refused.
	if got := sys(m, 34, atHere, nameAt+64); got != 0 {
		t.Errorf("a new folder: %d", got)
	}
	if got := sys(m, 56, atHere, nameAt, 0); got < 3 || m.FilesLost != 0 {
		t.Errorf("reading: %d", got)
	}
}

// The time of a file differs when its content does, and only then.
func TestTheTimeOfAFileFollowsItsContent(t *testing.T) {
	m := fileMachine(shelf{"a": []byte("one"), "b": []byte("two"), "c": []byte("one")})
	at := func(name string) uint64 {
		m.Load(nameAt, []byte(name+"\x00"))
		sys(m, 79, atHere, nameAt, scratch, 0)
		v, _ := m.read(scratch+88, 8)
		return v
	}
	if at("a") == at("b") || at("a") != at("c") || at("a") == 0 {
		t.Errorf("times %d, %d, %d", at("a"), at("b"), at("c"))
	}
}
