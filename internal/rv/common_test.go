package rv

import "testing"

// shared is memory that a process shares with those it starts.
func shared(m *Machine, length uint64) uint64 {
	const read, write, share, anonymous = 1, 2, 1, 0x20
	return uint64(sys(m, 222, 0, length, read|write, share|anonymous, ^uint64(0), 0))
}

// What one process writes to shared memory the others read; a copy of the
// machine has its own.
func TestMemoryThatProcessesShare(t *testing.T) {
	m := linuxMachine(ecallWord)
	at := shared(m, 3*PageSize)
	if at != commonBase {
		t.Fatalf("it is at %#x", at)
	}
	m.write(at, 8, 1)
	child := m.start(t)
	m.on(child)
	if v, _ := m.read(at, 8); v != 1 {
		t.Errorf("the child reads %d", v)
	}
	m.write(at, 8, 2)
	m.on(1)
	if v, _ := m.read(at, 8); v != 2 {
		t.Errorf("the parent reads %d", v)
	}
	before := m.Hash()
	c := m.Clone()
	if c.Hash() != before {
		t.Error("a copy has another hash")
	}
	c.write(at, 8, 3)
	if m.Hash() != before || c.Hash() == before {
		t.Error("the hash does not tell what is in it, or it is that of the copy")
	}
	m.write(at+PageSize, 8, 4)
	if v, _ := c.read(at+PageSize, 8); v != 0 {
		t.Errorf("the copy reads %d", v)
	}

	// It is there until the last one gives it back.
	m.on(child)
	if got := sys(m, 215, at, 3*PageSize); got != 0 {
		t.Errorf("munmap answers %d", got)
	}
	if m.commonPages() == 0 {
		t.Error("it is gone while the parent has it")
	}
	m.on(1)
	sys(m, 215, at, 3*PageSize)
	if m.commonPages() != 0 || len(m.common.pieces) != 0 {
		t.Errorf("%d pages stay", m.commonPages())
	}
	if again := shared(m, PageSize); again != at {
		t.Errorf("the next one is at %#x", again)
	} else if v, _ := m.read(again, 8); v != 0 {
		t.Errorf("new memory holds %d", v)
	}
}

func TestSharedMemoryByKey(t *testing.T) {
	const get, control, attach, detach = 194, 195, 196, 197
	const create, alone = 0o1000, 0o2000
	m := linuxMachine(ecallWord)
	if got := sys(m, get, 7, 100, 0); got != -eNOENT {
		t.Errorf("one that is not there: %d", got)
	}
	id := uint64(sys(m, get, 7, 100, create|alone|0o600))
	for name, c := range map[string]struct {
		size, flags uint64
		want        int64
	}{
		"found":         {100, 0, int64(id)},
		"not new":       {100, create | alone, -eEXIST},
		"larger":        {101, create, -eINVAL},
		"smaller is ok": {10, create, int64(id)},
	} {
		if got := sys(m, get, 7, c.size, c.flags); got != c.want {
			t.Errorf("%s: %d, want %d", name, got, c.want)
		}
	}
	if sys(m, get, 0, 100, 0) == sys(m, get, 0, 100, 0) {
		t.Error("two without a key are one")
	}
	if got := sys(m, get, 8, 0, create); got != -eINVAL {
		t.Errorf("an empty one: %d", got)
	}

	at := uint64(sys(m, attach, id, 0, 0))
	m.write(at, 8, 5)
	if got := sys(m, control, id, 2, 0x6000); got != 0 {
		t.Fatalf("stat answers %d", got)
	}
	if size, _ := m.read(0x6030, 8); size != 100 {
		t.Errorf("it has %d bytes", size)
	}
	if has, _ := m.read(0x6058, 8); has != 1 {
		t.Errorf("%d have it", has)
	}
	sys(m, detach, at)
	if got := sys(m, detach, at); got != -eINVAL {
		t.Errorf("given back twice: %d", got)
	}
	if again := uint64(sys(m, attach, id, 0, 0)); again != at {
		t.Errorf("it is at %#x now", again)
	} else if v, _ := m.read(at, 8); v != 5 {
		t.Errorf("it holds %d", v)
	}

	// Removed, it is not found any more, and stays for who has it.
	sys(m, control, id, 0, 0)
	if got := sys(m, get, 7, 100, 0); got != -eNOENT {
		t.Errorf("a removed one: %d", got)
	}
	if v, _ := m.read(at, 8); v != 5 {
		t.Errorf("who has it reads %d", v)
	}
	pieces := len(m.common.pieces)
	sys(m, detach, at)
	if len(m.common.pieces) != pieces-1 {
		t.Error("it stays though nobody has it")
	}
}

// Who ends gives back what it has, also when it is killed.
func TestSharedMemoryOfWhoEnded(t *testing.T) {
	m := linuxMachine(ecallWord)
	child := m.start(t)
	m.on(child)
	m.write(shared(m, PageSize), 8, 1)
	m.on(1)
	sys(m, 129, uint64(child), sigKILL)
	if m.commonPages() != 0 || len(m.common.pieces) != 0 {
		t.Errorf("%d pages and %d pieces stay", m.commonPages(), len(m.common.pieces))
	}
}

func TestSharedMemoryIsBounded(t *testing.T) {
	m := linuxMachine(ecallWord)
	if got := int64(shared(m, commonEnd-commonBase+1)); got != -eNOMEM && got != -eINVAL {
		t.Errorf("more than there is: %d", got)
	}
	for range maxPieces {
		if got := int64(shared(m, 1)); got < 0 {
			t.Fatalf("a piece: %d", got)
		}
	}
	if got := int64(shared(m, 1)); got != -eNOMEM {
		t.Errorf("one too many: %d", got)
	}
}

// setitimer sends SIGALRM when its time has come, and again.
func TestAnAlarm(t *testing.T) {
	const get, set = 102, 103
	m := linuxMachine(ecallWord)
	m.X[2] = 0x9000
	m.handle(sigALRM, handlerAt, 0, 0)
	for i, v := range []uint64{2, 0, 1, 500_000} { // again after 2 seconds, first after 1.5
		m.write(scratch+8*uint64(i), 8, v)
	}
	if got := sys(m, set, 0, scratch, 0); got != 0 {
		t.Fatalf("setitimer answers %d", got)
	}
	before := m.now()
	sys(m, get, 0, scratch+64)
	if every, _ := m.read(scratch+64, 8); every != 2 {
		t.Errorf("it comes again after %d seconds", every)
	}
	if left, _ := m.read(scratch+80, 8); left != 1 {
		t.Errorf("%d whole seconds are left", left)
	}
	for _, want := range []uint64{1_500_000_000, 3_500_000_000} {
		m.write(scratch+128, 8, 10)
		m.write(scratch+136, 8, 0)
		sys(m, 101, scratch+128, 0) // sleeps
		for range 5 {
			if m.PC != handlerAt {
				m.Step()
			}
		}
		if passed := m.now() - before; m.PC != handlerAt || passed < want || passed > want+50_000_000 {
			t.Fatalf("at %#x after %d ns, want %d", m.PC, passed, want)
		}
		m.PC = returnAt
		m.Step()
		m.back()
		if int64(m.X[10]) != -eINTR {
			t.Errorf("the sleep answers %d", int64(m.X[10]))
		}
	}
	for i := range uint64(4) {
		m.write(scratch+8*i, 8, 0)
	}
	sys(m, set, 0, scratch, 0)
	if m.process.alarm != 0 {
		t.Error("it is not taken back")
	}
	if got := sys(m, set, 1, scratch, 0); got != -eINVAL {
		t.Errorf("a clock that is not there: %d", got)
	}
}

// signalfd: signals that are held back are read from a file.
func TestSignalsAreRead(t *testing.T) {
	const signalfd = 74
	m := linuxMachine(ecallWord)
	m.write(scratch, 8, bit(10)|bit(12))
	sys(m, 135, 0, scratch, 0)
	fd := sys(m, signalfd, ^uint64(0), scratch, 8, nonBlocking)
	if fd < 0 {
		t.Fatalf("signalfd answers %d", fd)
	}
	if got := sys(m, 63, uint64(fd), bufAt, 128); got != -eAGAIN {
		t.Errorf("none came: %d", got)
	}
	sys(m, 129, 1, 12)
	sys(m, 129, 1, 10)
	if got := sys(m, 63, uint64(fd), bufAt, 127); got != -eINVAL {
		t.Errorf("too little room: %d", got)
	}
	for _, want := range []uint64{10, 12} {
		if got := sys(m, 63, uint64(fd), bufAt, 128); got != 128 {
			t.Fatalf("%d bytes", got)
		}
		if signal, _ := m.read(bufAt, 4); signal != want {
			t.Errorf("signal %d, want %d", signal, want)
		}
	}
	if got := sys(m, 63, uint64(fd), bufAt, 128); got != -eAGAIN {
		t.Errorf("a signal is read twice: %d", got)
	}
	if got := sys(m, signalfd, ^uint64(0), scratch, 4, 0); got != -eINVAL {
		t.Errorf("a set of another size: %d", got)
	}
}

func TestWhoAProgramSaysItIs(t *testing.T) {
	m := linuxMachine(ecallWord)
	sys(m, 144, 70)
	sys(m, 146, 71)
	child := m.start(t)
	m.on(child)
	if user, team := sys(m, 175), sys(m, 177); user != 71 || team != 70 {
		t.Errorf("the child is %d of %d", user, team)
	}
	sys(m, 147, ^uint64(0), ^uint64(0), ^uint64(0))
	if user := sys(m, 174); user != 71 {
		t.Errorf("-1 changes it to %d", user)
	}
	sys(m, 146, 5)
	m.on(1)
	if user := sys(m, 174); user != 71 {
		t.Errorf("the parent is %d now", user)
	}
}

// A child asks for a signal when its parent ends. What it starts did not ask.
func TestASignalWhenTheParentEnds(t *testing.T) {
	m := linuxMachine(ecallWord)
	parent := m.start(t)
	m.on(parent)
	child := m.start(t)
	m.on(child)
	if got := sys(m, 167, 1, 99); got != -eINVAL {
		t.Errorf("signal 99: %d", got)
	}
	sys(m, 167, 1, sigKILL)
	asked := m.process
	m.on(m.start(t))
	if sys(m, 167, 2, scratch); m.process.orphan != 0 {
		t.Error("what it started asks too")
	}
	m.on(parent)
	sys(m, 94, 0)
	if !asked.ended {
		t.Error("it goes on without its parent")
	}
	if m.Halt != Running {
		t.Errorf("halt %d: the first process goes on", m.Halt)
	}
}
