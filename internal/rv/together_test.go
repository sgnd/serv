package rv

import (
	"bytes"
	"fmt"
	"math/rand"
	"runtime/debug"
	"testing"
)

const asThread = 0x100

// loopMachine puts a jump to itself behind the call at 0x1000: a thread that has
// its answer stays there.
func loopMachine(s shelf) *Machine {
	m := fileMachine(s)
	m.write(0x1000, 4, ecallWord)
	m.write(0x1004, 4, 0x6f)
	m.X[2] = 0x9000
	return m
}

// play gives thread i its turn.
func (m *Machine) play(i int) {
	m.threads[m.current].pc, m.threads[m.current].x = m.PC, m.X
	m.turn(m.owner(&m.threads[i]))
	m.current = i
}

// will has a child make a call at its next turn.
func (m *Machine) will(child int64, number uint64, args ...uint64) {
	t := &m.threads[child-1]
	t.pc, t.x[17] = 0x1000, number
	copy(t.x[10:], args)
}

// A thread that waits for a process it started is taken away by exec: the
// process has nobody to wake when it ends.
func TestExecWhileAThreadWaitsForAChild(t *testing.T) {
	m := loopMachine(shelf{"prog": tiny(0x6f)})
	sys(m, callFork, asThread, 0)
	sys(m, callFork, asThread, 0)
	m.play(1)
	sys(m, 93, 0)
	m.play(2)
	sys(m, callFork, asVfork, 0)
	m.play(0)
	m.toStart("/prog", []string{"prog"})
	m.Step()
	m.play(1)
	sys(m, 94, 0)
	if m.Halt != Running || !m.processes[1].ended || m.process != m.first() {
		t.Errorf("halt %d, %d processes", m.Halt, len(m.processes))
	}
}

// What a machine counts does not depend on copies made before.
func TestACopyCountsTheSame(t *testing.T) {
	run := func(copied bool) *Machine {
		m := loopMachine(nil)
		a := sys(m, callFork, asFork, 0)
		m.threads[a-1].blocked, m.threads[a-1].futex = true, 8
		m.on(a)
		m.on(1)
		c := sys(m, callFork, asFork, 0)
		sys(m, 129, uint64(c), 9)
		if copied {
			m = m.Clone()
		}
		for _, n := range m.pageNumbers() {
			v, _ := m.read(n<<pageBits, 8)
			m.write(n<<pageBits, 8, v)
		}
		sys(m, 129, uint64(a), 9)
		return m
	}
	x, y := run(false), run(true)
	if x.Cycles != y.Cycles || x.Hash() != y.Hash() {
		t.Errorf("without a copy %d steps, with one %d", x.Cycles, y.Cycles)
	}
}

// A server sleeps in another wait, and the last to run was a child that is
// gone: the machine is that of the server, also when it is copied.
func TestAServerGoesOnAfterItsChild(t *testing.T) {
	m := loopMachine(nil)
	s := uint64(sys(m, 198, 2, 1))
	sys(m, 201, s)
	m.handle(sigCHLD, ignored, 0, 0)
	c := sys(m, callFork, asFork, 0)
	m.will(c, 94, 0)
	m.write(scratch, 8, 5)
	m.write(scratch+8, 8, 0)
	sys(m, 101, scratch)
	m.Step()
	if m.Halt != Waiting || m.process != m.first() {
		t.Fatalf("halt %d, process %d", m.Halt, m.process.id)
	}
	k := m.Clone()
	if k.Hash() != m.Hash() {
		t.Error("the copy has another hash")
	}
	for _, o := range []*Machine{m, k} {
		if !o.Deliver([]byte("x"), 100) {
			t.Fatal("not delivered")
		}
		if fd := sys(o, 202, s, 0, 0); fd != 4 {
			t.Errorf("accept answers %d", fd)
		}
	}
	if k.Hash() != m.Hash() {
		t.Error("they end apart")
	}
}

func TestTheFirstNumberIsGivenOnce(t *testing.T) {
	m := loopMachine(nil)
	sys(m, callFork, asThread, 0)
	sys(m, 93, 0)
	if c := sys(m, callFork, asFork, 0); c == 1 {
		t.Error("a child has the number of the first process")
	}
}

// What files hold outside the memory of the program takes room while it
// runs, not only when it has ended.
func TestFilesTakeRoom(t *testing.T) {
	m := fileMachine(shelf{})
	m.Load(0x10000, bytes.Repeat([]byte{1}, MaxIO))
	m.Room = 8 << 20 / PageSize
	for i := 0; i < 20 && m.Halt == Running; i++ {
		if fd := uint64(open(m, fmt.Sprint("f", i), 0x42)); sys(m, 64, fd, 0x10000, MaxIO) != MaxIO {
			t.Fatal("not written")
		}
	}
	if m.Halt != FaultRoom {
		t.Errorf("halt %d with %d MiB in files", m.Halt, m.OpenSize()>>20)
	}
}

// So do files and folders that are only read: each is a copy of what is stored.
func TestFilesToReadTakeRoom(t *testing.T) {
	m := fileMachine(cloning{shelf{"f": make([]byte, MaxIO)}})
	m.Room = 8 << 20 / PageSize
	for i := 0; i < 20 && m.Halt == Running; i++ {
		m.Files.(cloning).shelf[fmt.Sprint("f", i)] = make([]byte, MaxIO)
		open(m, fmt.Sprint("f", i), 0)
	}
	if m.Halt != FaultRoom {
		t.Errorf("halt %d with %d MiB in files", m.Halt, m.OpenSize()>>20)
	}
}

// A write that did a part and then may not wait any more answers that part,
// and the next write is whole.
func TestAPartWrittenIsToldOnce(t *testing.T) {
	m := loopMachine(nil)
	sys(m, 59, scratch, 0)
	c := sys(m, callFork, asFork, 0)
	m.will(c, 25, 4, 4, 1|noWait) // the child: the pipe does not wait any more
	m.PC = 0x1000
	sys(m, 64, 4, 0x30000, 70000)
	m.Step()
	m.Load(0x1004, []byte{0x73, 0, 0, 0}) // for the child: the same call again, which wakes nobody
	m.wakeAll()
	for i := 0; i < 4*quantum && (m.process.id != 1 || m.PC != 0x1004); i++ {
		m.Step()
	}
	if m.process.id != 1 || m.X[10] != pipeSize || m.threads[0].moved != 0 {
		t.Fatalf("process %d: the write answers %d, %d are left", m.process.id, int64(m.X[10]), m.threads[0].moved)
	}
	sys(m, 59, scratch, 0)
	if n := sys(m, 64, 6, 0x30000, 5); n != 5 {
		t.Errorf("the next write of 5 answers %d", n)
	}
}

// A signal that was let through while nothing was to happen is gone.
func TestAnIgnoredSignalDoesNotComeLater(t *testing.T) {
	m := loopMachine(nil)
	m.write(scratch, 8, bit(sigCHLD))
	sys(m, 135, 0, scratch, 0)
	sys(m, 129, 1, sigCHLD)
	m.handle(sigCHLD, byDefault, 0, 0)
	m.handle(sigCHLD, handlerAt, 0, 0)
	if sys(m, 135, 1, scratch, 0); m.PC != 0x1004 {
		t.Errorf("at %#x after setting it to be ignored", m.PC)
	}
	m.handle(sigCHLD, byDefault, 0, 0)
	sys(m, 135, 0, scratch, 0)
	sys(m, 129, 1, sigCHLD)
	sys(m, 135, 1, scratch, 0)
	m.handle(sigCHLD, handlerAt, 0, 0)
	if sys(m, 124); m.PC != 0x1004 || m.first().pending != 0 {
		t.Errorf("at %#x after letting it through", m.PC)
	}
}

// Reading a pipe costs what is read, not what is in it; and a write that
// waits is written whole, small ones in one piece.
func TestAPipeInParts(t *testing.T) {
	m := loopMachine(nil)
	sys(m, 59, scratch, 0)
	sys(m, 64, 4, 0x30000, pipeSize)
	before := m.Cycles
	for i := range pipeSize {
		if n := sys(m, 63, 3, scratch, 1); n != 1 {
			t.Fatalf("byte %d: %d", i, n)
		}
	}
	if cost := m.Cycles - before; cost > 100*pipeSize {
		t.Errorf("%d bytes one by one took %d steps", pipeSize, cost)
	}

	sys(m, 124) // a new turn: else the child has it right after the fork
	c := sys(m, callFork, asFork, 0)
	m.will(c, 64, 4, 0x30000, 70000)
	sys(m, 124) // the child fills the pipe and waits
	for m.process.id != 1 {
		m.Step()
	}
	sys(m, 63, 3, 0x50000, 60000)
	for i := 0; i < 4*quantum && (m.process.id == 1 || m.PC != 0x1004); i++ {
		m.Step()
	}
	if m.process.id != uint64(c) || m.X[10] != 70000 {
		t.Errorf("the write of 70000 answers %d to process %d", int64(m.X[10]), m.process.id)
	}

	m = fileMachine(nil)
	sys(m, 59, scratch, noWait)
	sys(m, 64, 4, 0x30000, 65000)
	if n := sys(m, 64, 4, 0x30000, 4096); n != -eAGAIN {
		t.Errorf("a small write with too little room answers %d", n)
	}
	if n := sys(m, 64, 4, 0x30000, 5000); n != 536 {
		t.Errorf("a large one answers %d", n)
	}
}

// A child that has ended is told to who waits for it, before the signal
// that tells the same.
func TestWaitAnswersBeforeTheSignal(t *testing.T) {
	m := loopMachine(nil)
	m.handle(sigCHLD, handlerAt, 0, 0)
	c := sys(m, callFork, asFork, 0)
	m.will(c, 94, 0)
	sys(m, callWait, ^uint64(0), 0, 0)
	for i := 0; i < 4*quantum && m.PC != handlerAt; i++ {
		m.Step()
	}
	if v, _ := m.read(m.X[2]+frameRegs+80, 8); m.PC != handlerAt || int64(v) != c {
		t.Errorf("at %#x; wait4 answers %d, not %d", m.PC, int64(v), c)
	}
}

// A signal nobody has a handler for does not end a wait, and the mask of
// the wait goes with it.
func TestAnIgnoredSignalEndsNoWait(t *testing.T) {
	m := loopMachine(nil)
	m.write(scratch, 8, bit(sigCHLD))
	sys(m, 135, 0, scratch, 0)
	c := sys(m, callFork, asFork, 0)
	m.will(c, 94, 0)
	m.write(scratch+8, 8, 0)
	m.write(scratch+16, 8, 5)
	m.write(scratch+24, 8, 0)
	sys(m, 73, 0, 0, scratch+16, scratch+8)
	for i := 0; i < 4*quantum && (m.process.id != 1 || m.PC != 0x1004); i++ {
		m.Step()
	}
	if m.X[10] != 0 || m.threads[0].mask != bit(sigCHLD) {
		t.Errorf("ppoll answers %d, mask %#x", int64(m.X[10]), m.threads[0].mask)
	}
}

// A handler that runs before a call is made again waits by its own clock.
func TestAHandlerWaitsForItself(t *testing.T) {
	m := loopMachine(nil)
	m.handle(10, handlerAt, again, 0)
	sys(m, 59, scratch, 0)
	c := sys(m, callFork, asFork, 0)
	m.will(c, 129, 1, 10)
	sys(m, 63, 3, scratch+64, 1)
	for i := 0; i < 4*quantum && m.PC != handlerAt; i++ {
		m.Step()
	}
	m.write(scratch, 8, 1)
	m.write(scratch+8, 8, 0)
	sys(m, 73, 0, 0, scratch, 0)
	if m.threads[0].until == 0 && m.threads[0].deadline == 0 {
		t.Error("a poll of a second in a handler has no end")
	}
}

// Random calls of several processes and threads: one machine goes on by
// itself, the other is copied now and then, and both stay the same machine.
func TestRandomCallsWithCopies(t *testing.T) {
	const base, seeds = 0, 400
	calls := []uint64{220, 220, 220, 220, 93, 94, 260, 260, 95, 129, 129, 130, 131, 134, 134, 135, 133, 136, 137, 132, 139, 59, 59, 199, 63, 63, 64, 64, 57, 23, 24, 25, 436, 56, 56, 62, 46, 82, 80, 35, 38, 98, 98, 124, 101, 72, 73, 20, 21, 21, 22, 19, 198, 198, 201, 202, 203, 206, 207, 211, 212, 221, 222, 215, 154, 172, 178, 157, 65, 66, 67, 68, 210, 48, 49, 61, 96}
	bad := map[string]int{}
	stats := map[uint64]int{}
	for seed := base; seed < base+seeds; seed++ {
		func() {
			var log []string
			defer func() {
				if r := recover(); r != nil {
					key := fmt.Sprint(r)
					if bad[key]++; bad[key] == 1 {
						st := string(debug.Stack())
						if len(st) > 2600 {
							st = st[:2600]
						}
						t.Errorf("seed %d: PANIC %v after %v\n%s", seed, r, log[max(0, len(log)-12):], st)
					}
				}
			}()
			r := rand.New(rand.NewSource(int64(seed)))
			make1 := func() *Machine {
				m := fileMachine(shelf{"prog": tiny(0x73, 0x73, 0x6f), "f": []byte("text")})
				for i := range uint64(40) {
					m.write(0x1000+4*i, 4, ecallWord)
				}
				m.X[2] = 0x9000
				return m
			}
			a, b := make1(), make1()
			b.Files = shelf{"prog": tiny(0x73, 0x73, 0x6f), "f": []byte("text")}
			for i := 0; i < 600; i++ {
				if a.Halt == Waiting {
					a.Deliver([]byte("hi"), 5)
					b.Deliver([]byte("hi"), 5)
				}
				if a.Halt != Running {
					stats[a.Halt]++
					break
				}
				if r.Intn(6) == 0 {
					b = b.Clone()
				}
				if !a.threads[a.current].waiting && r.Intn(8) > 0 {
					num := calls[r.Intn(len(calls))]
					var args [6]uint64
					for k := range args {
						switch r.Intn(9) {
						case 0, 1, 2:
							args[k] = uint64(r.Intn(8))
						case 3:
							args[k] = scratch + 8*uint64(r.Intn(8))
						case 4:
							args[k] = nameAt
						case 5:
							args[k] = -uint64(r.Intn(4))
						case 6:
							args[k] = 0
						case 7:
							args[k] = uint64(r.Intn(70))
						case 8:
							args[k] = []uint64{1 << 32, 1<<32 - 8, 0x4000, 1 << 63, 0xfffffff8, mmapBase, 17, 9}[r.Intn(8)]
						}
					}
					if num == 220 {
						args[0] = []uint64{asFork, asFork, asVfork, asThread, asThread, 0x1200011}[r.Intn(6)]
						args[1] = 0
					}
					if num == 221 || num == 56 && r.Intn(2) == 0 {
						args = [6]uint64{nameAt, 0, 0}
						if num == 56 {
							args = [6]uint64{atHere, nameAt, []uint64{0x42, 2, 0, 0x80000}[r.Intn(4)]}
						}
					}
					if num == 94 && a.process != nil && a.process.id == 1 && r.Intn(10) > 0 || (num >= 129 && num <= 131) && args[0] <= 1 && r.Intn(5) > 0 {
						num = 124
					}
					w, v, name := r.Uint64()>>uint(r.Intn(64)), scratch+8*uint64(r.Intn(8)), []string{"f\x00", "prog\x00", "g\x00"}[r.Intn(3)]
					log = append(log, fmt.Sprintf("[t%d %d %x]", a.current, num, args))
					for _, m := range []*Machine{a, b} {
						m.Load(nameAt, []byte(name))
						m.write(v, 8, w)
						m.PC, m.X[17] = 0x1000, num
						copy(m.X[10:], args[:])
					}
				}
				if a.Halt == Running {
					a.Step()
					b.Step()
				}
				if a.Cycles != b.Cycles || a.Halt != b.Halt || i%7 == 0 && a.Hash() != b.Hash() {
					if bad["apart"]++; bad["apart"] <= 3 {
						t.Errorf("seed %d: apart at %d: steps %d %d halt %d %d, %v", seed, i, a.Cycles, b.Cycles, a.Halt, b.Halt, log[max(0, len(log)-8):])
					}
					return
				}
				// what must hold
				if a.process == nil {
					continue
				}
				others := 0
				seen := map[*memory]bool{a.process.memory: true}
				for _, p := range a.processes {
					if !seen[p.memory] {
						seen[p.memory] = true
						others += len(p.memory.pages)
					}
				}
				if others != a.others {
					if bad["others"]++; bad["others"] <= 3 {
						t.Errorf("seed %d at %d: others %d, counted %d, %v", seed, i, a.others, others, log[max(0, len(log)-6):])
					}
					return
				}
			}
			stats[100]++
		}()
	}
	t.Log(bad, stats)
}
