package rv

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"testing"
	"time"
)

// withRace tells whether the race detector is in this program.
func withRace() bool {
	info, _ := debug.ReadBuildInfo()
	return info != nil && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
}

func newCabinet() *cabinet {
	return &cabinet{shelf: shelf{}, sizes: map[string]uint64{}, blocks: map[string][]byte{}}
}

func heap() uint64 {
	runtime.GC()
	var s runtime.MemStats
	runtime.ReadMemStats(&s)
	return s.HeapAlloc
}

// newMemory is how long this computer takes, right now, for the memory that
// "a byte is left of each block" below makes and lets go, in ns for each step
// such a call pays. It is written out here and does not use the code of the
// machine, and its price is a fixed number: a machine that became slower or
// too cheap does not move what it is measured by.
func newMemory() int64 {
	const times, price = 16 << 10, 1900 // of 1928 steps a call, seen in CI
	kept := make([]*block, times)       // the bytes that are left stay, as in the files
	runtime.GC()
	began := time.Now()
	for i := range kept {
		b := &block{}
		b.data = append(b.data, make([]byte, BlockSize)...)
		b.data[BlockSize-1] = 1
		kept[i] = b
		left := make([]byte, 1)
		copy(left, b.data)
		b.data = left
	}
	took := time.Since(began)
	runtime.KeepAlive(kept)
	return took.Nanoseconds() / (times * price)
}

// What a program makes the computer do and hold is bounded by its steps and
// its room, whatever series of calls it makes.
func TestHostileCalls(t *testing.T) {
	const create = 0x42
	file := func(m *Machine, name string, size uint64) uint64 {
		fd := uint64(open(m, name, create))
		sys(m, 46, fd, size)
		return fd
	}
	must := func(n int64) { // else the series tests nothing
		if n < 0 {
			t.Errorf("a call fails with %d", n)
		}
	}
	for name, start := range map[string]func(m *Machine) func(i uint64){
		"one byte at the end of each block": func(m *Machine) func(uint64) {
			var fd uint64
			return func(i uint64) {
				if i%4096 == 0 {
					fd = uint64(open(m, fmt.Sprint("f", i), create))
				}
				sys(m, 68, fd, 0x9000, 1, (i%4096+1)*BlockSize-1)
			}
		},
		"long files of nothing": func(m *Machine) func(uint64) {
			return func(i uint64) { file(m, fmt.Sprint("f", i), MaxFile) }
		},
		"long and short again": func(m *Machine) func(uint64) {
			fd := file(m, "f", MaxFile)
			return func(i uint64) { sys(m, 46, fd, i%2*MaxFile) }
		},
		"a file in memory, at a wrong address": func(m *Machine) func(uint64) {
			fd := file(m, "f", MaxFile)
			return func(uint64) { sys(m, 222, 1, MaxFile, 1, 0x12, fd, 0) }
		},
		"a file in memory": func(m *Machine) func(uint64) {
			fd := file(m, "f", MaxFile)
			return func(uint64) { sys(m, 222, 0, MaxFile, 1, 2, fd, 0) }
		},
		"a large file kept again and again": func(m *Machine) func(uint64) {
			fd := file(m, "f", MaxFile)
			return func(i uint64) { sys(m, 68, fd, 0x9000, 1, i%4096*BlockSize); sys(m, 82, fd) }
		},
		"a large file gets another name": func(m *Machine) func(uint64) {
			sys(m, 57, file(m, "a", MaxFile))
			m.Load(0x3100, []byte("a\x00b\x00"))
			return func(i uint64) { sys(m, 38, atHere, 0x3100+i%2*2, atHere, 0x3102-i%2*2) }
		},
		"a byte is left of each block": func(m *Machine) func(uint64) {
			fd := file(m, "f", 0)
			return func(i uint64) {
				end := (i%4095 + 1) * BlockSize
				if i%4095 == 0 {
					fd = file(m, fmt.Sprint("f", i), 0)
				}
				sys(m, 68, fd, 0x9000, 1, end-1)
				sys(m, 46, fd, end-BlockSize+1)
			}
		},
		"long files that are cut": func(m *Machine) func(uint64) {
			return func(i uint64) { sys(m, 46, file(m, fmt.Sprint("f", i), MaxFile), 1) }
		},
		"a large read": func(m *Machine) func(uint64) {
			fd := file(m, "f", MaxFile)
			return func(uint64) { sys(m, 62, fd, 0, 0); must(sys(m, 63, fd, mmapBase, MaxFile)) }
		},
		"many large reads in one call": func(m *Machine) func(uint64) {
			for i := range uint64(1024) {
				m.write(0x200000+16*i, 8, mmapBase+i<<20)
				m.write(0x200008+16*i, 8, 1<<20)
			}
			m.Load(0x3100, []byte("dev/zero\x00"))
			fd := uint64(sys(m, 56, atHere, 0x3100, 0))
			return func(uint64) { must(sys(m, 65, fd, 0x200000, 1024)) }
		},
		"a large write of little": func(m *Machine) func(uint64) {
			for i := range uint64(MaxFile / BlockSize) {
				m.write(mmapBase+i*BlockSize, 1, 1)
			}
			return func(i uint64) { must(sys(m, 64, file(m, fmt.Sprint("f", i), 0), mmapBase, MaxFile)) }
		},
		"pipes that were full": func(m *Machine) func(uint64) {
			return func(uint64) {
				sys(m, 59, 0x6000, 0)
				r, _ := m.read(0x6000, 4)
				w, _ := m.read(0x6004, 4)
				sys(m, 64, w, 0x100000, pipeSize)
				sys(m, 63, r, 0x100000, pipeSize)
			}
		},
		"shared memory taken again and again": func(m *Machine) func(uint64) {
			id := uint64(sys(m, 194, 0, PageSize, 0o1600))
			return func(uint64) { sys(m, 196, id, 0, 0) }
		},
		"shared memory made and given back beside much of it": func(m *Machine) func(uint64) {
			at := uint64(sys(m, 222, 0, 64<<20, 3, 0x21, 0, 0))
			for i := range uint64(64 << 20 / PageSize) {
				m.write(at+i*PageSize, 1, 1)
			}
			return func(uint64) { sys(m, 215, uint64(sys(m, 222, 0, PageSize, 3, 0x21, 0, 0)), PageSize) }
		},
		"an alarm every microsecond": func(m *Machine) func(uint64) {
			m.write(0x6000, 8, bit(sigALRM)) // held back: the first one would end the program
			sys(m, 135, 0, 0x6000, 0)
			alarm(m, 1, 1)
			return func(uint64) { sys(m, 124) }
		},
	} {
		run := func(t *testing.T) (ns int64, told string) {
			m := fileMachine(drawers{newCabinet()})
			m.Room = 128 << 20 / PageSize
			m.write(0x9000, 1, 1)
			turn := start(m)
			before, steps, began, calls := heap(), m.Cycles, time.Now(), uint64(0)
			for ; m.Cycles < steps+30_000_000 && m.Halt == Running; calls++ {
				turn(calls)
			}
			took, steps := time.Since(began), m.Cycles-steps
			if m.Halt != FaultRoom && steps < 30_000_000 {
				t.Errorf("it ends early, with %d after %d calls and %d steps", m.Halt, calls, steps)
			}
			if held := int64(heap()) - int64(before); held > 2*128<<20 {
				t.Errorf("it holds %d MiB, with room for 128", held>>20)
			}
			runtime.KeepAlive(m)
			ns = took.Nanoseconds() / int64(steps+2_000_000)
			return ns, fmt.Sprintf("a step takes %d ns: %d calls, %d steps, %v", ns, calls, steps, took)
		}
		t.Run(name, func(t *testing.T) {
			// A step is meant to be 10 ns. Up to enough ns is right on every
			// computer. Above it the computer may be the slow one, so it is asked
			// at once how long it takes for new memory alone (newMemory), and a
			// step may take twice that, but never more than tooMuch.
			//
			// The numbers: "a byte is left of each block" took 105, 101 and 117 ns
			// in three tries on a runner of CI with other test programs beside it,
			// and passes at 100 on others. Such a call makes and clears a block of
			// 64 KiB for one byte, so it does all that newMemory does, and little
			// more: where memory is slow it stays below twice newMemory. For the
			// same reason a call three times as dear for its steps is well above
			// twice newMemory, and fails wherever it is above enough. On that
			// runner it would take 303 ns or more: above tooMuch, whatever
			// newMemory says.
			//
			// That call is the dearest here: its three tries took 10.5 s on that
			// runner, all other cases together 8.1 s. If it is above enough on
			// computers that are not busy too, the price of new memory is too low
			// (grewFile: a step for 64 bytes), and not this limit.
			//
			// A computer that stands still for a moment is asked again: what is
			// too cheap is slow every time. The race detector makes memory many
			// times slower, and says nothing about what a node needs.
			const enough, tooMuch = 100, 300
			for try := 1; ; try++ {
				ns, told := run(t)
				if ns <= enough || withRace() {
					t.Log(told)
					return
				}
				memory := newMemory()
				told += fmt.Sprintf("; new memory alone takes %d ns", memory)
				if ns <= min(2*memory, tooMuch) {
					t.Log(told)
					return
				}
				if try == 3 {
					t.Error(told)
					return
				}
				t.Log(told)
			}
		})
	}
}

// alarm sets an alarm in microseconds, and every so many after that.
func alarm(m *Machine, first, every uint64) int64 {
	for i, v := range []uint64{0, every, 0, first} {
		m.write(0x6100+8*uint64(i), 8, v)
	}
	return sys(m, 103, 0, 0x6100, 0)
}

// An alarm that wakes nobody does not keep the machine busy for ever.
func TestAnAlarmThatWakesNobody(t *testing.T) {
	sleep := map[string]func(m *Machine){
		"rt_sigsuspend": func(m *Machine) { sys(m, 133, 0) },
		"a futex":       func(m *Machine) { m.write(0x7000, 4, 5); sys(m, 98, 0x7000, 0, 5, 0) },
	}
	for how, wait := range sleep {
		for _, masked := range []bool{false, true} {
			m := fileMachine(nil)
			if masked { // held back, and nobody reads it
				m.write(0x6000, 8, bit(sigALRM))
				sys(m, 135, 0, 0x6000, 0)
				if how == "rt_sigsuspend" {
					continue // it lets the signal through
				}
			} else {
				m.write(0x6000, 8, ignored)
				sys(m, 134, sigALRM, 0x6000, 0)
			}
			if alarm(m, 1, 1) != 0 {
				t.Fatal("no alarm")
			}
			done := make(chan bool)
			go func() { wait(m); close(done) }()
			select {
			case <-done:
				if m.Halt != FaultDeadlock {
					t.Errorf("%s: it ends with %d", how, m.Halt)
				}
			case <-time.After(20 * time.Second):
				t.Fatalf("%s: one step does not end", how)
			}
		}
	}
	// It still comes to who waits for it, as often as it should.
	m := fileMachine(nil)
	m.write(0x6000, 8, bit(sigALRM))
	sys(m, 135, 0, 0x6000, 0)
	fd := uint64(sys(m, 74, ^uint64(0), 0x6000, 8, 0))
	alarm(m, 500, 500)
	for range 3 {
		if n := sys(m, 63, fd, 0x7000, 128); n != 128 {
			m.Step() // the call is made again when it wakes
			if n = int64(m.X[10]); n != 128 {
				t.Fatalf("the alarm reads as %d, halt %d", n, m.Halt)
			}
		}
	}
}

// What was cut off a file does not come back, however it grows again.
func TestWhatIsCutOffStaysAway(t *testing.T) {
	for name, grow := range map[string]func(m *Machine, fd uint64){
		"ftruncate": func(m *Machine, fd uint64) { sys(m, 46, fd, 3*BlockSize) },
		"fallocate": func(m *Machine, fd uint64) { sys(m, 47, fd, 0, 0, 3*BlockSize) },
		"a write":   func(m *Machine, fd uint64) { sys(m, 68, fd, 0x8000, 1, 3*BlockSize-1) },
	} {
		m := fileMachine(newCabinet())
		fd := uint64(open(m, "f", 0x42))
		m.Load(0x100000, bytes.Repeat([]byte{7}, 3*BlockSize))
		sys(m, 64, fd, 0x100000, 3*BlockSize)
		sys(m, 82, fd)
		sys(m, 46, fd, 10)
		grow(m, fd)
		sys(m, 57, fd)
		fd = uint64(open(m, "f", 0))
		for at := range uint64(3) {
			sys(m, 67, fd, 0x9000, 1, at*BlockSize+20)
			if v, _ := m.read(0x9000, 1); v != 0 {
				t.Errorf("%s: block %d is back", name, at)
			}
		}
	}
}

func TestTheRootIsNoNameOfASocket(t *testing.T) {
	for call, want := range map[uint64]int64{200: -eADDRINUSE, 203: -eCONNREFUSED} {
		m := fileMachine(shelf{})
		s := uint64(sys(m, 198, familyLocal, 1, 0))
		addr, n := local(m, "/")
		if got := sys(m, call, s, addr, n); got != want {
			t.Errorf("call %d answers %d, want %d", call, got, want)
		}
	}
}

// What a program reads does not depend on what the machine remembers.
func TestSharedMemoryBeginsEmpty(t *testing.T) {
	for _, hashed := range []bool{false, true} {
		m := fileMachine(nil)
		m.write(commonBase, 8, 42)
		if hashed {
			m.Hash()
		}
		at := uint64(sys(m, 196, uint64(sys(m, 194, 0, PageSize, 0o1600)), 0, 0))
		if v, _ := m.read(at, 8); v != 0 {
			t.Errorf("hashed before %v: it reads %d", hashed, v)
		}
	}
}

func TestNewSharedMemoryIsEmpty(t *testing.T) {
	m := fileMachine(nil)
	one := uint64(sys(m, 222, 0, PageSize, 3, 0x21, 0, 0))
	m.write(one+PageSize, 8, 42) // no piece is there yet
	two := uint64(sys(m, 222, 0, PageSize, 3, 0x21, 0, 0))
	if v, _ := m.read(two, 8); two != one+PageSize || v != 0 {
		t.Errorf("the piece at %x after %x reads %d", two, one, v)
	}
}

// A poller that tells changes only tells every signal.
func TestAPollerTellsEverySignal(t *testing.T) {
	m := fileMachine(nil)
	m.write(0x6000, 8, bit(10))
	sys(m, 135, 0, 0x6000, 0)
	fd := uint64(sys(m, 74, ^uint64(0), 0x6000, 8, nonBlocking))
	p := uint64(sys(m, 20, 0))
	m.write(0x6100, 4, 1|1<<31)
	sys(m, 21, p, 1, fd, 0x6100)
	for i := range 3 {
		sys(m, 129, 1, 10)
		if n := sys(m, 22, p, 0x6200, 4, 0, 0); n != 1 {
			t.Errorf("signal %d: it tells %d", i, n)
		}
		sys(m, 63, fd, 0x7000, 128)
	}
}

// drawers is a cabinet from which files can be taken.
type drawers struct{ *cabinet }

func (d drawers) Remove(name string) bool {
	_, large := d.sizes[name]
	delete(d.sizes, name)
	return large || d.shelf.Remove(name)
}

// A large file gets another name with all that is in it, and one that is
// too large to be kept again stays as it is.
func TestALargeFileGetsAnotherName(t *testing.T) {
	d := drawers{newCabinet()}
	m := fileMachine(d)
	m.write(0x9000, 1, 9)
	m.Load(0x3100, []byte("a\x00b\x00"))
	fd := uint64(open(m, "a", 0x42))
	sys(m, 46, fd, MaxFile) // zeros, and one byte
	sys(m, 68, fd, 0x9000, 1, 5*BlockSize)
	sys(m, 57, fd)
	if n := sys(m, 38, atHere, 0x3100, atHere, 0x3102); n != 0 || m.FilesLost != 0 {
		t.Fatalf("it answers %d, %d files lost", n, m.FilesLost)
	}
	if size, blocks, ok := d.ReadBlocks("b"); !ok || size != MaxFile || blocks[4] != nil || len(blocks[5]) != 1 || blocks[5][0] != 9 {
		t.Errorf("%v: %d bytes", ok, size)
	}
	if _, _, ok := d.ReadBlocks("a"); ok {
		t.Error("the old name is there still")
	}
	m.Keeps = m.kept + fileSize // no room for one byte more
	if n := sys(m, 38, atHere, 0x3102, atHere, 0x3100); n != -eNOSPC || m.FilesLost != 0 {
		t.Errorf("without room: %d, %d files lost", n, m.FilesLost)
	}
	if _, _, ok := d.ReadBlocks("b"); !ok {
		t.Error("it is gone")
	}
}

// What is left of a cut holds at most about twice its length.
func TestCutsLetGo(t *testing.T) {
	for left := range 101 {
		b := make([]byte, 100)
		for i := range b {
			b[i] = byte(i)
		}
		if got := fit(b[:left]); !bytes.Equal(got, b[:left]) || cap(got) > 2*left {
			t.Errorf("the first %d: %d of %d", left, len(got), cap(got))
		}
		// The tail of a slice holds what is before it too.
		if got := tail(b, uint64(100-left)); !bytes.Equal(got, b[100-left:]) || left > 0 && left < 100 && &got[0] == &b[100-left] {
			t.Errorf("the last %d: %d, in the old memory", left, len(got))
		}
	}
}

// At the limit of locks a program can still give one back.
func TestALockIsGivenBackAtTheLimit(t *testing.T) {
	m := fileMachine(shelf{})
	fd := uint64(open(m, "f", 0x42))
	lockAt := func(kind, from, length uint64) int64 {
		m.write(0x6000, 8, kind)
		m.write(0x6008, 8, from)
		m.write(0x6010, 8, length)
		return sys(m, 25, fd, 6, 0x6000)
	}
	for i := range uint64(maxLocks) {
		if n := lockAt(1, 10*i, 5); n != 0 {
			t.Fatalf("lock %d: %d", i, n)
		}
	}
	for _, c := range []struct {
		kind, from, length uint64
		want               int64
	}{{1, 9000, 1, -eNOLCK}, {2, 11, 1, -eNOLCK}, {2, 10, 5, 0}, {1, 9000, 1, 0}} {
		if n := lockAt(c.kind, c.from, c.length); n != c.want {
			t.Errorf("%+v answers %d", c, n)
		}
	}
}

// Once there is no more room nothing makes a page, whatever still writes.
func TestNoPageWithoutRoom(t *testing.T) {
	m := fileMachine(nil)
	m.Room = m.Pages() + 1
	for i := range uint64(100) {
		m.write(mmapBase+i*PageSize, 8, 1)
	}
	if m.Halt != FaultRoom || m.Pages() > m.Room+1 {
		t.Errorf("halt %d, %d pages with room for %d", m.Halt, m.Pages(), m.Room)
	}
}

// What was kept is there once, not in Files and in the machine.
func TestWhatIsKeptIsThereOnce(t *testing.T) {
	c := newCabinet()
	m := fileMachine(c)
	fd := uint64(open(m, "f", 0x42))
	m.Load(mmapBase, bytes.Repeat([]byte{7}, 3*BlockSize))
	sys(m, 64, fd, mmapBase, 3*BlockSize)
	sys(m, 82, fd)
	_, blocks, _ := c.ReadBlocks("f")
	for i, s := range m.file(fd).parts.slots {
		if s.mine || &s.data[0] != &blocks[i][0] {
			t.Errorf("block %d is there twice", i)
		}
	}
	// It is not changed through the machine before it is kept again.
	m.write(0x9000, 1, 9)
	sys(m, 68, fd, 0x9000, 1, 5)
	if blocks[0][5] != 7 {
		t.Error("the block in Files changed")
	}
	// A small file is there twice, and counts.
	before := m.OpenSize()
	fd = uint64(open(m, "g", 0x42))
	sys(m, 64, fd, mmapBase, 1000)
	sys(m, 82, fd)
	if n := m.OpenSize() - before; n < 1000 {
		t.Errorf("a small file counts for %d", n)
	}
}

// Looking for what is not there has its price too.
func TestThePriceOfNothing(t *testing.T) {
	cost := func(m *Machine, call uint64, args ...uint64) uint64 {
		before := m.Cycles
		sys(m, call, args...)
		return m.Cycles - before
	}
	m := fileMachine(drawers{newCabinet()})
	m.Load(0x3100, append(bytes.Repeat([]byte("a/"), 90), 'b', 0))
	if n := cost(m, 34, atHere, 0x3100, 0); n < 90*fetchSteps { // mkdirat
		t.Errorf("a folder below 90 others costs %d", n)
	}
	m.Load(0x5000, bytes.Repeat([]byte("a"), 2*maxPath))
	if n := cost(m, 48, atHere, 0x5000, 0); n < maxPath { // faccessat
		t.Errorf("a path that is too long costs %d", n)
	}
	few := cost(m, 48, atHere, 0x3100, 0)
	const files = 200
	for i := range files {
		open(m, fmt.Sprint("f", i), 0x42)
	}
	m.Load(0x3100, append(bytes.Repeat([]byte("a/"), 90), 'b', 0))
	if n := cost(m, 48, atHere, 0x3100, 0); n < few+2*files {
		t.Errorf("a look at %d open files costs %d, at none %d", files, n, few)
	}
}

func TestAProgramLargerThanTheRoom(t *testing.T) {
	c := newCabinet()
	c.sizes["f"] = MaxFile
	if _, ok := readProgram(c, "f", 100); ok {
		t.Error("it is read")
	}
	if b, ok := readProgram(c, "f", 0); !ok && len(b) != 0 {
		t.Error("without a limit it is not")
	}
}

// The loader a program names is weighed against the room before it is read,
// for the first program of a machine and for each container beside it.
func TestALoaderLargerThanTheRoomIsNotRead(t *testing.T) {
	c := &countedReads{cabinet: newCabinet(), reads: map[string]int{}}
	c.sizes["lib/ld.so"] = MaxFile
	c.shelf["lib/ld.so"] = elfImage(0x50, "") // what a read of it gives: a loader that starts
	const room = 1000                         // pages: far less than the loader
	program := elfImage(0x40, "/lib/ld.so")
	const why = `the loader "/lib/ld.so" is larger than the memory of the app`
	if _, err := LoadELF(program, nil, nil, nil, c, room); err == nil || err.Error() != why {
		t.Errorf("a program with a loader larger than the room: %v", err)
	}
	if _, err := Start([]Program{{Code: elfImage(0x40, "")}, {Code: program}}, c, room); err == nil || err.Error() != why {
		t.Errorf("a container with a loader larger than the room: %v", err)
	}
	if n := c.reads["lib/ld.so"]; n != 0 {
		t.Errorf("the loader was read whole %d times", n)
	}
}

// countedReads counts the whole reads of each file.
type countedReads struct {
	*cabinet
	reads map[string]int
}

func (c *countedReads) Read(name string) ([]byte, bool) {
	c.reads[name]++
	return c.cabinet.Read(name)
}

// A file that gets another name while it is open holds the blocks Files keeps
// under the new name, and not a second copy, which nothing would count.
func TestAnOpenFileThatGetsAnotherNameIsThereOnce(t *testing.T) {
	c := removable{newCabinet()}
	m := fileMachine(c)
	fd := uint64(open(m, "a", 0x42))
	m.write(0x9000, 1, 7)
	for i := range uint64(8) {
		if n := sys(m, 68, fd, 0x9000, 1, i*BlockSize+BlockSize-1); n != 1 {
			t.Fatalf("writing block %d: %d", i, n)
		}
	}
	if n := sys(m, 82, fd); n != 0 || c.sizes["a"] != 8*BlockSize {
		t.Fatalf("keeping it: %d, %d bytes kept", n, c.sizes["a"])
	}
	before := m.OpenSize()
	m.Load(0x3100, []byte("a\x00b\x00"))
	if n := sys(m, 38, atHere, 0x3100, atHere, 0x3102); n != 0 {
		t.Fatalf("renaming it: %d", n)
	}
	f := m.file(fd)
	if f.name != "b" || f.parts == nil || len(f.parts.slots) != 8 {
		t.Fatalf("the open file is %q", f.name)
	}
	for i, s := range f.parts.slots {
		kept := c.blocks[c.key("b", i)]
		if s.block == nil || len(kept) == 0 || &s.data[0] != &kept[0] {
			t.Errorf("block %d of the open file is not the one kept under the new name", i)
		}
	}
	if after := m.OpenSize(); after != before {
		t.Errorf("it counts for %d bytes, and did for %d", after, before)
	}
}

// removable is a cabinet whose files in blocks can be removed.
type removable struct{ *cabinet }

func (r removable) Remove(name string) bool {
	size, had := r.sizes[name]
	for i := range int((size + BlockSize - 1) / BlockSize) {
		delete(r.blocks, r.key(name, i))
	}
	delete(r.sizes, name)
	return r.shelf.Remove(name) || had
}

// A large file of the package is there once for all, also for who may write
// to it: what changes of it counts, until it is kept and counts as its own.
func TestALargeFileOfThePackageOpenToWrite(t *testing.T) {
	c := newCabinet()
	c.shelf["f"] = bytes.Repeat([]byte{7}, 40<<20)
	m := fileMachine(c)
	m.Room = 32 << 20 / PageSize
	fd := uint64(open(m, "f", 2))
	before := m.OpenSize()
	if before > 1<<20 {
		t.Errorf("opening it counts for %d bytes", before)
	}
	m.write(0x9000, 1, 9)
	for i := range uint64(70) {
		sys(m, 68, fd, 0x9000, 1, i*BlockSize)
	}
	if n := m.OpenSize() - before; m.Halt != Running || n < 70*BlockSize || n > 71*BlockSize {
		t.Errorf("halt %d, 70 blocks of it count for %d bytes", m.Halt, n)
	}
	if other := m.Clone(); other.Hash() != m.Hash() || other.OpenSize() != m.OpenSize() {
		t.Error("a copy differs")
	}
	if n := sys(m, 82, fd); n != 0 || m.file(fd).parts.lent {
		t.Errorf("keeping it answers %d", n)
	}
}
