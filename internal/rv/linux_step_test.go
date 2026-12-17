package rv

import (
	"encoding/binary"
	"testing"
)

// linuxMachine is a machine in Linux mode with one thread and this code at
// address 0x1000.
func linuxMachine(words ...uint32) *Machine {
	m := &Machine{Linux: true, PC: 0x1000, threads: []thread{{}}}
	var code []byte
	for _, w := range words {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	m.Load(0x1000, code)
	m.write(kMmapNext, 8, mmapBase)
	return m
}

const (
	ecallWord = 0x00000073
	faddH     = 0x04000053 // fadd.h: half precision
	faddD     = 0x02000053 // fadd.d f0, f0, f0
	scWord    = 0x18c5a52f // sc.w a0, a2, (a1)
	lrWord    = 0x1005a6af // lr.w a3, (a1)
)

// A store-conditional writes only while the mark of its load-reserved is
// there. The mark goes when another thread gets its turn.
func TestStoreConditionalNeedsItsReservation(t *testing.T) {
	const addr = 0x2000
	start := func() *Machine {
		m := linuxMachine(lrWord, scWord)
		m.write(addr, 4, 5)
		m.X[11], m.X[12] = addr, 9
		return m
	}

	m := start()
	m.Run(2)
	if v, _ := m.read(addr, 4); m.X[10] != 0 || v != 9 || m.X[13] != 5 {
		t.Errorf("undisturbed: answer %d, memory %d, loaded %d; want 0, 9, 5", m.X[10], v, m.X[13])
	}

	m = start()
	m.Step()
	m.schedule() // another thread had its turn
	m.Step()
	if v, _ := m.read(addr, 4); m.X[10] != 1 || v != 5 {
		t.Errorf("after another thread's turn: answer %d, memory %d; want 1 and 5 unchanged", m.X[10], v)
	}

	m = start()
	m.PC = 0x1004 // no load-reserved before it
	m.Step()
	if v, _ := m.read(addr, 4); m.X[10] != 1 || v != 5 {
		t.Errorf("without a reservation: answer %d, memory %d; want 1 and 5 unchanged", m.X[10], v)
	}
}

func TestFloatPrecisionsTheMachineDoesNotHave(t *testing.T) {
	m := linuxMachine(faddH)
	m.Step()
	if m.Halt != FaultInstr {
		t.Errorf("half precision: halt %d, want an instruction fault", m.Halt)
	}
	m = linuxMachine(faddD)
	m.F[0] = 0x3ff8000000000000 // 1.5
	m.Step()
	if m.Halt != Running || m.F[0] != 0x4008000000000000 {
		t.Errorf("1.5 + 1.5: halt %d, bits %#x; want 3.0", m.Halt, m.F[0])
	}
}

// A program can write over the machine's own notes. A system call must not
// trust them: one step may not copy more than the input and output limit.
func TestSystemCallsDoNotTrustTheNotes(t *testing.T) {
	m := linuxMachine(ecallWord, ecallWord)
	m.write(kInputSize, 8, 1<<40) // "a terabyte of input"
	m.X[17], m.X[10], m.X[11], m.X[12] = 63, 0, 0x100000, 1<<30
	m.Step()
	if m.X[10] > MaxIO {
		t.Errorf("read answered %d bytes, above the limit", m.X[10])
	}
	m.write(kOutputLen, 8, 1<<40)
	m.X[17], m.X[10], m.X[11], m.X[12] = 64, 1, 0x100000, 8
	m.Step()
	if int64(m.X[10]) >= 0 {
		t.Errorf("write with a broken output count answered %d, want an error", int64(m.X[10]))
	}
}

// The hash covers what Linux mode adds to the machine.
func TestLinuxHashCoversThreadsAndFloats(t *testing.T) {
	base := linuxMachine(ecallWord).Hash()
	for name, change := range map[string]func(*Machine){
		"a float register":        func(m *Machine) { m.F[3] = 1 },
		"the float control":       func(m *Machine) { m.FCSR = 1 },
		"the reservation":         func(m *Machine) { m.reserved = 9 },
		"the clock":               func(m *Machine) { m.skipped = 1 },
		"steps in this turn":      func(m *Machine) { m.ran = 1 },
		"this thread's exit note": func(m *Machine) { m.threads[0].clearTID = 8 },
		"a second thread":         func(m *Machine) { m.threads = append(m.threads, thread{}) },
		"a sleeping thread":       func(m *Machine) { m.threads = append(m.threads, thread{blocked: true}) },
	} {
		m := linuxMachine(ecallWord)
		change(m)
		if name != "a sleeping thread" && m.Hash() == base {
			t.Errorf("%s is not in the hash", name)
		}
	}
	a, b := linuxMachine(ecallWord), linuxMachine(ecallWord)
	a.threads = append(a.threads, thread{})
	b.threads = append(b.threads, thread{blocked: true})
	if a.Hash() == b.Hash() {
		t.Error("whether a thread sleeps is not in the hash")
	}
}

func TestLoadELFRefusesSizesThatLie(t *testing.T) {
	program := linuxGuest(t)
	// Program headers of 56 bytes follow the 64-byte file header. In the
	// first one that is loaded (type 1), the file size is at offset 32 and
	// the memory size at offset 40.
	load := 64
	for binary.LittleEndian.Uint32(program[load:]) != 1 {
		load += 56
	}
	for name, at := range map[string]int{"file size": load + 32, "memory size": load + 40} {
		bad := append([]byte(nil), program...)
		binary.LittleEndian.PutUint64(bad[at:], 1<<50)
		if _, err := LoadELF(bad, nil, nil, nil, nil); err == nil {
			t.Errorf("a huge %s: loaded", name)
		}
	}
}

// Memory a program gave back reads as zero when it is handed out again.
func TestMemoryGivenBackReadsAsZero(t *testing.T) {
	m := linuxMachine(ecallWord, ecallWord, ecallWord)
	fresh := m.MemoryRoot()
	m.X[17], m.X[11], m.X[13] = 222, 2*PageSize, 0x22 // mmap, private and of no file
	m.Step()
	addr := m.X[10]
	if addr != mmapBase {
		t.Fatalf("mmap answered %#x", addr)
	}
	m.write(addr+8, 8, 0xdeadbeef)
	m.X[17], m.X[10], m.X[11] = 215, addr, 2*PageSize // munmap
	m.Step()
	m.X[17], m.X[10], m.X[11], m.X[13] = 222, 0, PageSize, 0x22
	m.Step()
	if v, _ := m.read(m.X[10]+8, 8); m.X[10] != addr || v != 0 {
		t.Errorf("the same memory again: address %#x, content %#x; want %#x and 0", m.X[10], v, addr)
	}
	m.write(kMmapNext, 8, mmapBase)
	if m.MemoryRoot() != fresh {
		t.Error("memory that was given back is still in the root")
	}
}
