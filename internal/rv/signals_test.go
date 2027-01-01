package rv

import "testing"

const handlerAt = 0x2000

// handle sets what the process does when a signal comes.
func (m *Machine) handle(signal, handler, flags, mask uint64) int64 {
	m.write(bufAt, 8, handler)
	m.write(bufAt+8, 8, flags)
	m.write(bufAt+16, 8, mask)
	return sys(m, 134, signal, bufAt, 0)
}

// A handler runs with the number of the signal, and then the program goes
// on as it was.
func TestAHandlerRunsAndReturns(t *testing.T) {
	m := linuxMachine(ecallWord)
	m.X[2] = 0x9000
	m.handle(10, handlerAt, 0, 1<<11)
	m.X[9], m.F[3], m.FCSR = 77, 5, roundUp<<5|flagDZ
	if got := sys(m, 129, 1, 10); got != 10 || m.PC != handlerAt || m.X[1] != returnAt || m.X[2] >= 0x9000 || m.X[2]%16 != 0 {
		t.Fatalf("a0 %d at %#x, returns to %#x, stack %#x", got, m.PC, m.X[1], m.X[2])
	}
	if mask := m.threads[0].mask; mask != 1<<11|1<<9 {
		t.Errorf("mask %#x", mask)
	}
	stack := m.X[2]
	m.X[9], m.F[3], m.FCSR = 1, 1, flagNV
	// The same signal waits while its handler runs.
	m.PC = 0x1000
	if sys(m, 129, 1, 10); m.PC != 0x1004 {
		t.Errorf("it runs again at %#x", m.PC)
	}
	m.X[2] = stack
	m.PC = returnAt
	m.Step()
	m.Step()
	if m.PC != handlerAt || m.X[10] != 10 {
		t.Fatalf("the one that waited does not come: at %#x", m.PC)
	}
	m.PC = returnAt
	m.Step()
	m.Step()
	if m.PC != 0x1004 || m.X[9] != 77 || m.F[3] != 5 || m.FCSR != roundUp<<5|flagDZ || m.X[2] != 0x9000 || m.X[10] != 0 || m.threads[0].mask != 0 {
		t.Errorf("it goes on at %#x with %d, %d, %#x, stack %#x, answer %d", m.PC, m.X[9], m.F[3], m.FCSR, m.X[2], int64(m.X[10]))
	}
}

func TestAHandlerHasItsOwnStack(t *testing.T) {
	m := linuxMachine(ecallWord)
	m.write(bufAt, 8, 0xa000)
	m.write(bufAt+8, 8, 0)
	m.write(bufAt+16, 8, 0x1000)
	sys(m, 132, bufAt, 0)
	m.handle(10, handlerAt, onOtherStack, 0)
	m.X[2] = 0x9000
	if sys(m, 129, 1, 10); m.X[2] < 0xa000 || m.X[2] > 0xb000 {
		t.Errorf("stack %#x", m.X[2])
	}
}

// A signal ends a wait, or has it made again when the program asked so.
func TestASignalEndsAWait(t *testing.T) {
	for name, c := range map[string]struct {
		flags uint64
		pc    uint64
		want  int64
	}{"ends": {0, 0x1004, -eINTR}, "goes on": {again, 0x1000, 0}} {
		m := linuxMachine(ecallWord)
		m.X[2] = 0x9000
		sys(m, 59, scratch, 0)
		r, _ := m.read(scratch, 4)
		m.handle(sigCHLD, handlerAt, c.flags, 0)
		id := m.start(t)
		sys(m, 63, r, scratch, 1) // waits: the turn is of the child
		if m.process.id != uint64(id) {
			t.Fatalf("%s: the turn is of %d", name, m.process.id)
		}
		sys(m, 94, 0)
		m.Step() // it makes its call once more: there may be an answer by now
		if m.process.id != 1 || m.PC != handlerAt {
			t.Fatalf("%s: the turn is of %d at %#x", name, m.process.id, m.PC)
		}
		m.PC = returnAt
		m.Step()
		m.back()
		if m.PC != c.pc || c.want != 0 && int64(m.X[10]) != c.want {
			t.Errorf("%s: at %#x, answer %d", name, m.PC, int64(m.X[10]))
		}
	}
}

func TestSignalsThatDoNothing(t *testing.T) {
	m := linuxMachine(ecallWord)
	m.handle(15, ignored, 0, 0)
	for _, signal := range []uint64{0, 15, sigCHLD, 18, 23, 28} {
		if got := sys(m, 129, 1, signal); got != 0 || m.Halt != Running || m.PC != 0x1004 {
			t.Errorf("signal %d: %d, halt %d", signal, got, m.Halt)
		}
	}
	if got := sys(m, 129, 99, 15); got != -eSRCH {
		t.Errorf("to nobody: %d", got)
	}
	if got := sys(m, 129, 1, 65); got != -eINVAL {
		t.Errorf("signal 65: %d", got)
	}
	if got := m.handle(sigKILL, handlerAt, 0, 0); got != -eINVAL {
		t.Errorf("a handler for KILL: %d", got)
	}
	if sys(m, 131, 1, 1, 6); m.Halt != Exited || m.Exit != 134 {
		t.Errorf("abort: halt %d, exit %d", m.Halt, m.Exit)
	}
}

// A program that holds signals back asks for them: an init does.
func TestSignalsThatAreWaitedFor(t *testing.T) {
	m := linuxMachine(ecallWord)
	m.write(scratch, 8, 1<<(sigCHLD-1)|1<<9)
	sys(m, 135, 0, scratch, 0)
	m.write(scratch+8, 8, 0)
	m.write(scratch+16, 8, 1000)
	if sys(m, 137, scratch, 0, scratch+8); int64(m.X[10]) != -eAGAIN {
		t.Errorf("none came: %d", int64(m.X[10]))
	}
	id := m.start(t)
	m.on(id)
	sys(m, 94, 0)
	m.on(1)
	if got := sys(m, 137, scratch, bufAt, 0); got != sigCHLD {
		t.Errorf("a child ended: %d", got)
	}
	// With another mask for the wait, and the old one after it.
	m.X[2] = 0x9000
	m.handle(10, handlerAt, 0, 0)
	m.write(scratch+8, 8, 0)
	sys(m, 129, 1, 10)
	if m.PC != 0x1004 {
		t.Fatal("it was held back")
	}
	if sys(m, 133, scratch+8); m.PC != handlerAt {
		t.Fatalf("sigsuspend: at %#x", m.PC)
	}
	m.PC = returnAt
	m.Step()
	m.back()
	if m.PC != 0x1004 || int64(m.X[10]) != -eINTR || m.threads[0].mask != 1<<(sigCHLD-1)|1<<9 {
		t.Errorf("at %#x, answer %d, mask %#x", m.PC, int64(m.X[10]), m.threads[0].mask)
	}
}
