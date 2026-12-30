package rv

import (
	"os"
	"os/exec"
	"testing"
)

// A program that starts others, talks with them over pipes, signals them
// and waits for them prints in the machine what it prints on this computer.
func TestAProgramAndWhatItStarts(t *testing.T) {
	native := build(t, "family")
	want, err := exec.Command(native, "parent", native).Output()
	if err != nil {
		t.Fatalf("on this computer: %v\n%s", err, want)
	}
	code, err := os.ReadFile(build(t, "family", "GOOS=linux", "GOARCH=riscv64", "CGO_ENABLED=0"))
	if err != nil {
		t.Fatal(err)
	}
	load := func() *Machine {
		m, err := LoadELF(code, []string{"family", "parent", "/family"}, nil, nil, shelf{"family": code}, 0)
		if err != nil {
			t.Fatal(err)
		}
		m.OnUnknownCall = func(n uint64) { t.Logf("unknown call %d", n) }
		return m
	}
	m := load()
	m.RunUntil(guestLimit)
	if m.Halt != Exited || m.Exit != 0 {
		t.Fatalf("halt %d, exit %d after %d steps at %#x; output %q, errors %q", m.Halt, m.Exit, m.Cycles, m.PC, m.LinuxOutput(), m.LinuxErrors())
	}
	if got := string(m.LinuxOutput()); got != string(want) {
		t.Errorf("the machine printed\n%s\nthis computer printed\n%s", got, want)
	}
	if len(m.processes) != 1 || m.others != 0 {
		t.Errorf("%d processes are left, with %d pages", len(m.processes), m.others)
	}
	t.Logf("%d steps", m.Cycles)

	// Copies made on the way end as the same machine.
	a := load()
	for a.Halt == Running {
		a.RunUntil(a.Cycles + 3_000_000)
		b := a.Clone()
		if a.Hash() != b.Hash() {
			t.Fatalf("a copy after %d steps has another hash", a.Cycles)
		}
		a = b
	}
	if a.Hash() != m.Hash() {
		t.Error("a run that was copied on the way ends as another machine")
	}
}

const (
	callFork = 220
	callWait = 260
	asFork   = 17
	asVfork  = 0x4111 // and with the memory of the parent
)

// on gives a process its turn, for a test that plays all of them.
func (m *Machine) on(id int64) {
	for i := range m.processes {
		if m.processes[i].id == uint64(id) {
			m.threads[m.current].pc = m.PC
			m.turn(m.processes[i])
			m.current = int(id) - 1
		}
	}
}

// start is fork; the parent keeps its turn.
func (m *Machine) start(t *testing.T) int64 {
	t.Helper()
	id := sys(m, callFork, asFork, 0)
	if id <= 1 {
		t.Fatalf("fork: %d", id)
	}
	return id
}

func TestAProcessHasItsOwnMemory(t *testing.T) {
	m := linuxMachine(ecallWord)
	m.write(scratch, 8, 1)
	pages := m.Pages()
	id := m.start(t)
	if m.Pages() != pages || m.Mapped() != 2*pages {
		t.Errorf("%d pages became %d, %d mapped", pages, m.Pages(), m.Mapped())
	}
	m.on(id)
	if m.PC != 0x1000 && m.threads[m.current].x[10] != 0 {
		t.Error("the child is told another answer than 0")
	}
	m.write(scratch, 8, 2)
	if m.Pages() != pages+1 {
		t.Errorf("%d pages after one was written to", m.Pages())
	}
	c := m.Clone()
	c.write(scratch, 8, 3)
	m.on(1)
	if v, _ := m.read(scratch, 8); v != 1 {
		t.Errorf("the parent reads %d", v)
	}
	c.on(1)
	if v, _ := c.read(scratch, 8); v != 1 {
		t.Errorf("the parent reads %d in a copy", v)
	}
	m.on(id)
	if v, _ := m.read(scratch, 8); v != 2 {
		t.Errorf("the child reads %d", v)
	}
	// Two that wrote all they share share nothing.
	for _, id := range []int64{1, id} {
		m.on(id)
		for _, n := range m.pageNumbers() {
			m.write(n<<pageBits, 8, uint64(id))
		}
	}
	if m.saved < 0 || m.Pages() > m.Mapped() {
		t.Errorf("%d of %d pages are shared", m.saved, m.Mapped())
	}
}

// What vfork starts has the memory of its parent, which sleeps until then.
func TestVforkLendsTheMemory(t *testing.T) {
	m := fileMachine(shelf{"prog": tiny(0x6f)})
	m.write(scratch, 8, 1)
	mapped := m.Mapped()
	id := sys(m, callFork, asVfork, 0)
	if m.process.id != 2 || !m.threads[0].held || m.Mapped() != mapped {
		t.Fatalf("answer %d, the turn is of %d, %d pages", id, m.process.id, m.Mapped())
	}
	m.write(scratch, 8, 5)
	m.toStart("/prog", []string{"prog"})
	mapped = m.Mapped()
	m.Step()
	if m.process.id != 2 || m.threads[0].held || m.others != mapped {
		t.Errorf("the turn is of %d, the parent has %d pages, not %d", m.process.id, m.others, mapped)
	}
	m.on(1)
	if v, _ := m.read(scratch, 8); v != 5 {
		t.Errorf("the parent reads %d", v)
	}
}

func TestWaitForAProcess(t *testing.T) {
	const noHang = 1
	m := linuxMachine(ecallWord)
	if got := sys(m, callWait, ^uint64(0), scratch, 0); got != -eCHILD {
		t.Errorf("without any: %d", got)
	}
	a, b := m.start(t), m.start(t)
	if got := sys(m, callWait, ^uint64(0), scratch, noHang); got != 0 {
		t.Errorf("none has ended: %d", got)
	}
	m.on(b)
	sys(m, 94, 7)
	m.on(1)
	if got := sys(m, callWait, uint64(a), scratch, noHang); got != 0 {
		t.Errorf("the other has not: %d", got)
	}
	if got := sys(m, 95, 1, uint64(b), scratch, 4|0x1000000); got != 0 {
		t.Errorf("waitid: %d", got)
	}
	for at, want := range map[uint64]uint64{0: 17, 8: 1, 16: uint64(b), 24: 7} {
		if v, _ := m.read(scratch+at, 4); v != want {
			t.Errorf("waitid tells %d at %d, want %d", v, at, want)
		}
	}
	if got := sys(m, callWait, ^uint64(0), scratch, 0); got != b {
		t.Errorf("it ended: %d", got)
	}
	if v, _ := m.read(scratch, 4); v != 7<<8 {
		t.Errorf("status %#x", v)
	}
	if got := sys(m, callWait, uint64(b), scratch, 0); got != -eCHILD {
		t.Errorf("a second time: %d", got)
	}
	// A signal ends one, and its number is used again after it was waited for.
	sys(m, 129, uint64(a), 15)
	m.on(a)
	m.schedule()
	if m.process.id != 1 {
		t.Fatalf("the turn is of %d", m.process.id)
	}
	if got := sys(m, callWait, uint64(a), scratch, 0); got != a {
		t.Errorf("wait: %d", got)
	}
	if v, _ := m.read(scratch, 4); v != 15 {
		t.Errorf("status %#x", v)
	}
	if got := m.start(t); got != a || len(m.threads) != int(a) {
		t.Errorf("the next is %d of %d", got, len(m.threads))
	}
}

// A process that ends leaves nothing behind: whoever it started goes on,
// and is forgotten when it ends.
func TestNobodyWaitsForTheChildOfWhoEnded(t *testing.T) {
	m := linuxMachine(ecallWord)
	a := m.start(t)
	m.on(a)
	b, c := m.start(t), m.start(t)
	m.on(c)
	sys(m, 94, 0)
	m.on(a)
	sys(m, 94, 0)
	if len(m.processes) != 3 {
		t.Errorf("%d processes, want the first, what ended, and its child", len(m.processes))
	}
	m.on(b)
	sys(m, 94, 0)
	m.on(1)
	sys(m, callWait, ^uint64(0), 0, 0)
	if len(m.processes) != 1 || len(m.threads) != 1 || m.Mapped() != m.Pages() {
		t.Errorf("%d processes, %d threads, %d pages for %d", len(m.processes), len(m.threads), m.Mapped(), m.Pages())
	}
}

func TestProcessesHaveALimit(t *testing.T) {
	m := linuxMachine(ecallWord)
	for range maxProcesses - 1 {
		m.start(t)
	}
	if got := sys(m, callFork, asFork, 0); got != -eAGAIN {
		t.Errorf("one too many: %d", got)
	}
	m = linuxMachine(ecallWord)
	for i := range uint64(64) {
		m.write(scratch+i*PageSize, 1, 1)
	}
	m.Room = m.Pages() + 1
	if got := sys(m, callFork, asFork, 0); got != -eNOMEM {
		t.Errorf("without room: %d", got)
	}
}

// A program that fails ends alone when it is not the first.
func TestAFaultEndsOneProcess(t *testing.T) {
	m := linuxMachine(ecallWord)
	id := m.start(t)
	m.on(id)
	m.PC = 1 << AddrBits
	m.Step()
	if m.Halt != Running || m.process.id != 1 {
		t.Fatalf("halt %d, the turn is of %d", m.Halt, m.process.id)
	}
	if got := sys(m, callWait, uint64(id), scratch, 0); got != id {
		t.Errorf("wait: %d", got)
	}
	if v, _ := m.read(scratch, 4); v != 11 {
		t.Errorf("status %#x", v)
	}
}

// Files that are open when a process starts are shared with it, and one
// that is opened twice has one content.
func TestProcessesShareFiles(t *testing.T) {
	s := shelf{}
	m := fileMachine(s)
	m.Load(nameAt, []byte("f\x00"))
	m.Load(scratch, []byte("onetwo"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0x42))
	id := m.start(t)
	sys(m, callPut, fd, scratch, 3)
	m.on(id)
	m.Load(scratch, []byte("onetwo"))
	sys(m, callPut, fd, scratch+3, 3)
	if got := string(m.file(fd).piece(0, 99)); got != "onetwo" {
		t.Errorf("both wrote %q", got)
	}
	again := uint64(sys(m, 56, atHere, nameAt, 0))
	m.on(1)
	sys(m, callPut, fd, scratch, 3)
	m.on(id)
	if n := sys(m, 63, again, bufAt, 100); n != 9 || string(m.bytes(bufAt, 9)) != "onetwoone" {
		t.Errorf("who opened it reads %q", m.bytes(bufAt, uint64(max(n, 0))))
	}
	before := m.Hash()
	c := m.Clone()
	if c.Hash() != before {
		t.Error("a copy has another hash")
	}
	c.file(fd).parts.write([]byte("X"), 0)
	if string(c.file(again).piece(0, 1)) != "X" || string(m.file(again).piece(0, 1)) != "o" {
		t.Error("in a copy the file is not one, or that of the machine")
	}
}

// lockFile asks for a lock on the bytes from to from+length.
func lockFile(m *Machine, command, fd, kind, from, length uint64) int64 {
	m.write(bufAt, 8, kind)
	m.write(bufAt+8, 8, from)
	m.write(bufAt+16, 8, length)
	return sys(m, 25, fd, command, bufAt)
}

func TestProcessesLockFiles(t *testing.T) {
	const get, set, setWait, read, write, free = 5, 6, 7, 0, 1, 2
	m := fileMachine(shelf{"f": []byte("text")})
	m.Load(nameAt, []byte("f\x00"))
	fd := uint64(sys(m, 56, atHere, nameAt, 2))
	id := m.start(t)
	for i, c := range []struct {
		who                         int64
		command, kind, from, length uint64
		want                        int64
	}{
		{1, set, write, 0, 100, 0},
		{id, set, read, 50, 1, -eAGAIN},
		{id, set, read, 100, 0, 0},
		{1, set, read, 200, 5, 0},
		{1, set, write, 200, 5, -eAGAIN},
		{1, set, free, 40, 20, 0}, // a hole
		{id, set, write, 40, 20, 0},
		{id, set, write, 39, 1, -eAGAIN},
		{id, set, write, 60, 1, -eAGAIN},
		{1, set, 3, 0, 1, -eINVAL},
	} {
		m.on(c.who)
		if got := lockFile(m, c.command, fd, c.kind, c.from, c.length); got != c.want {
			t.Errorf("step %d: %d, want %d", i, got, c.want)
		}
	}
	m.on(1)
	if lockFile(m, get, fd, write, 45, 1); true {
		kind, _ := m.read(bufAt, 2)
		who, _ := m.read(bufAt+24, 4)
		if kind != write || who != uint64(id) {
			t.Errorf("kind %d, of %d", kind, who)
		}
	}
	if m.Clone().Hash() != m.Hash() {
		t.Error("a copy with locks has another hash")
	}
	// Who waits for a lock gets it when the other closes the file.
	lockFile(m, setWait, fd, write, 45, 1)
	if m.process.id != uint64(id) || !m.threads[0].blocked {
		t.Fatal("it does not wait")
	}
	sys(m, 57, fd)
	m.schedule()
	m.Step()
	if l := m.file(fd).locks; m.X[10] != 0 || len(l) == 0 || l[len(l)-1].from != 45 {
		t.Errorf("answer %d, locks %+v", int64(m.X[10]), l)
	}
}

func TestNumbersOfFiles(t *testing.T) {
	m := fileMachine(shelf{"f": []byte("abc")})
	m.Load(nameAt, []byte("f\x00"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0x80000))
	if fd != 3 || sys(m, 25, fd, 1) != 1 {
		t.Errorf("number %d, marked %d", fd, sys(m, 25, fd, 1))
	}
	// 0 is what is read from now on.
	if got := sys(m, 24, fd, 0, 0); got != 0 || sys(m, 63, 0, scratch, 3) != 3 || sys(m, 25, 0, 1) != 0 {
		t.Errorf("dup3: %d", got)
	}
	sys(m, 57, fd)
	if got := sys(m, 23, 0); got != 3 {
		t.Errorf("the lowest free number: %d", got)
	}
	for i, c := range [][4]int64{{24, 0, 0, -eINVAL}, {24, 0, maxNumbers, -eBADF}, {24, 99, 1, -eBADF}, {57, 99, 0, -eBADF}, {23, 99, 0, -eBADF}, {62, 1, 0, -eSPIPE}} {
		if got := sys(m, uint64(c[0]), uint64(c[1]), uint64(c[2])); got != c[3] {
			t.Errorf("call %d: %d, want %d", i, got, c[3])
		}
	}
	if got := sys(m, 436, 3, ^uint64(0), 0); got != 0 || m.file(3) != nil || m.entry(2).free() {
		t.Errorf("close_range: %d", got)
	}
	for i := range uint64(maxNumbers) {
		if got := sys(m, 23, 0); i+3 < maxNumbers && got != int64(i+3) || i+3 >= maxNumbers && got != -eMFILE {
			t.Fatalf("number %d: %d", i+3, got)
		}
	}
}

func TestDevices(t *testing.T) {
	m := fileMachine(shelf{})
	open := func(name string, flags uint64) uint64 {
		m.Load(nameAt, []byte(name+"\x00"))
		return uint64(sys(m, 56, atHere, nameAt, flags))
	}
	m.Load(scratch, []byte("text"))
	if fd := open("/dev/null", 0x241); sys(m, 64, fd, scratch, 4) != 4 || sys(m, 63, fd, scratch, 4) != 0 {
		t.Error("/dev/null")
	}
	if got := sys(m, 79, atHere, nameAt, bufAt, 0); got != 0 {
		t.Errorf("stat of it: %d", got)
	}
	if fd := open("/dev/stdout", 1); sys(m, 64, fd, scratch, 4) != 4 || string(m.LinuxOutput()) != "text" {
		t.Errorf("/dev/stdout: %q", m.LinuxOutput())
	}
	if fd := open("/dev/zero", 0); sys(m, 63, fd, scratch, 4) != 4 || m.bytes(scratch, 1)[0] != 0 {
		t.Error("/dev/zero")
	}
	if fd := int64(open("/dev/fd/99", 0)); fd != -eNOENT {
		t.Errorf("a number that is free: %d", fd)
	}
	if len(m.Files.(shelf)) != 0 {
		t.Errorf("files were made: %v", m.Files)
	}
}

// Two ends that are connected: both read and write, and the end of one is
// told to the other.
func TestAPairOfSockets(t *testing.T) {
	m := linuxMachine(ecallWord)
	if got := sys(m, 199, 1, 1|noWait, 0, scratch); got != 0 {
		t.Fatalf("socketpair: %d", got)
	}
	a, _ := m.read(scratch, 4)
	b, _ := m.read(scratch+4, 4)
	m.Load(bufAt, []byte("one"))
	for _, ends := range [][2]uint64{{a, b}, {b, a}} {
		if sys(m, 64, ends[0], bufAt, 3) != 3 || sys(m, 63, ends[1], bufAt+16, 10) != 3 {
			t.Errorf("%d does not reach %d", ends[0], ends[1])
		}
	}
	if got := sys(m, 63, a, bufAt, 3); got != -eAGAIN {
		t.Errorf("nothing there: %d", got)
	}
	sys(m, 210, a, 1) // it writes no more
	if got := sys(m, 63, b, bufAt, 3); got != 0 {
		t.Errorf("after shutdown: %d", got)
	}
	if got := sys(m, 64, b, bufAt, 3); got != 3 {
		t.Errorf("the other way: %d", got)
	}
	sys(m, 57, b)
	if got := sys(m, 64, a, bufAt, 3); got != -ePIPE {
		t.Errorf("after close: %d", got)
	}
	if got := sys(m, 63, a, bufAt+32, 3); got != 3 {
		t.Errorf("what was sent before: %d", got)
	}
}

// A pipe ends when the last number of its writer is closed, in any process.
func TestAPipeEndsWithItsLastWriter(t *testing.T) {
	m, _, r, w := waiter(t)
	id := m.start(t)
	sys(m, 57, w)
	if got := sys(m, 63, r, bufAt, 1); got != -eAGAIN {
		t.Errorf("the child has it: %d", got)
	}
	m.on(id)
	sys(m, 94, 0)
	m.on(1)
	if got := sys(m, 63, r, bufAt, 1); got != 0 {
		t.Errorf("nobody has it: %d", got)
	}
}

func TestSelect(t *testing.T) {
	m, _, r, w := waiter(t)
	ask := func(read, write, time uint64) int64 {
		m.write(bufAt, 8, read)
		m.write(bufAt+8, 8, write)
		return sys(m, 72, 10, bufAt, bufAt+8, 0, time, 0)
	}
	m.write(bufAt+64, 8, 0)
	m.write(bufAt+72, 8, 0)
	sets := func() [2]uint64 {
		a, _ := m.read(bufAt, 8)
		b, _ := m.read(bufAt+8, 8)
		return [2]uint64{a, b}
	}
	if got := ask(1<<r, 1<<w, bufAt+64); got != 1 || sets() != [2]uint64{0, 1 << w} {
		t.Errorf("room to write: %d, %v", got, sets())
	}
	sys(m, 64, w, scratch, 1)
	if got := ask(1<<r, 0, 0); got != 1 || sets() != [2]uint64{1 << r, 0} {
		t.Errorf("a byte to read: %d, %v", got, sets())
	}
	sys(m, 63, r, scratch, 1)
	m.write(bufAt+72, 8, 1000)
	ask(1<<r, 0, bufAt+64)
	m.Step() // the time is over: the call is made again and answers
	if m.X[10] != 0 || sets() != [2]uint64{} || m.PC != 0x1004 {
		t.Errorf("nothing came: %d, %v", int64(m.X[10]), sets())
	}
	if got := ask(1<<9, 0, bufAt+64); got != -eBADF {
		t.Errorf("a number that is free: %d", got)
	}
}
