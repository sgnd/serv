package rv

import (
	"encoding/binary"
	"strings"
	"testing"
)

const (
	noWait   = 0x800
	scratch  = 0x20000
	epollIn  = pollIn
	callRead = 63
	callPut  = 64
)

// waiter is a machine with a poller, and a pipe that does not wait.
func waiter(t *testing.T) (m *Machine, poller, r, w uint64) {
	t.Helper()
	m = linuxMachine(ecallWord)
	poller = uint64(sys(m, 20, 0))
	if got := sys(m, 59, scratch, noWait); got != 0 {
		t.Fatalf("pipe2: %d", got)
	}
	r, _ = m.read(scratch, 4)
	w, _ = m.read(scratch+4, 4)
	return m, poller, r, w
}

func (m *Machine) watchFor(poller, operation, fd, asked uint64) int64 {
	m.write(scratch+64, 8, asked)
	m.write(scratch+72, 8, fd*10)
	return sys(m, 21, poller, operation, fd, scratch+64)
}

func TestAPipeCarriesBytesAndEnds(t *testing.T) {
	m, _, r, w := waiter(t)
	m.Load(scratch+128, []byte("hello"))
	if got := sys(m, callRead, r, scratch+256, 10); got != -eAGAIN {
		t.Errorf("an empty pipe: %d", got)
	}
	if got := sys(m, callPut, w, scratch+128, 5); got != 5 {
		t.Errorf("write: %d", got)
	}
	if got := sys(m, callRead, r, scratch+256, 2); got != 2 {
		t.Errorf("read: %d", got)
	}
	if got := sys(m, callRead, r, scratch+258, 10); got != 3 || m.text(scratch+256, 5) != "hello" {
		t.Errorf("the rest: %d, %q", got, m.text(scratch+256, 5))
	}
	if got := sys(m, callRead, w, scratch, 1); got != -eBADF {
		t.Errorf("reading the end that is written: %d", got)
	}
	full := 0
	for n := sys(m, callPut, w, 0x40000, 40<<10); n > 0; n = sys(m, callPut, w, 0x40000, 40<<10) {
		full += int(n)
	}
	if full != pipeSize {
		t.Errorf("a pipe took %d bytes", full)
	}
	other := m.Clone()
	sys(m, 57, w)
	if n := sys(m, callRead, r, 0x40000, pipeSize); n != pipeSize || sys(m, callRead, r, 0x40000, 1) != 0 {
		t.Errorf("after the writer closed: %d bytes, then no end", n)
	}
	sys(other, 57, r)
	if got := sys(other, callPut, w, scratch, 1); got != -ePIPE {
		t.Errorf("writing with no reader: %d", got)
	}
}

func (m *Machine) text(addr uint64, n int) string {
	out := make([]byte, n)
	for i := range out {
		b, _ := m.read(addr+uint64(i), 1)
		out[i] = byte(b)
	}
	return string(out)
}

// A poller tells what can be read as long as it can, or with pollEdge once
// for each thing that happens.
func TestAPollerTellsLevelsAndEdges(t *testing.T) {
	m, poller, r, w := waiter(t)
	wait := func() int64 { return sys(m, 22, poller, scratch+512, 8, 0) }
	if got := m.watchFor(poller, 1, r, epollIn); got != 0 {
		t.Fatalf("watch: %d", got)
	}
	if got := m.watchFor(poller, 1, r, epollIn); got != -eEXIST {
		t.Errorf("watching it twice: %d", got)
	}
	if got := wait(); got != 0 {
		t.Errorf("nothing happened: %d", got)
	}
	sys(m, callPut, w, scratch, 1)
	for range 2 { // a level stays
		if got := wait(); got != 1 {
			t.Errorf("a byte is there: %d", got)
		}
	}
	if data, _ := m.read(scratch+520, 8); data != r*10 {
		t.Errorf("the program's data: %d", data)
	}
	m.watchFor(poller, 3, r, epollIn|pollEdge)
	for i, want := range []int64{1, 0} {
		if got := wait(); got != want {
			t.Errorf("edge, look %d: %d", i, got)
		}
	}
	sys(m, callPut, w, scratch, 1)
	if got := wait(); got != 1 {
		t.Errorf("edge, after another byte: %d", got)
	}
	if got := m.watchFor(poller, 2, r, 0); got != 0 || wait() != 0 {
		t.Error("it is watched still")
	}
	m.watchFor(poller, 1, r, epollIn)
	sys(m, 57, r)
	if got := m.watchFor(poller, 2, r, 0); got != -eBADF || wait() != 0 {
		t.Error("what was closed is watched still")
	}
	if got := m.watchFor(poller, 1, 1, epollIn); got != -ePERM {
		t.Errorf("watching standard output: %d", got)
	}
}

// A call that waits is made again when something happens, and gives up when
// the time it named first is over, however often it was woken.
func TestACallThatWaitsIsMadeAgain(t *testing.T) {
	m := linuxMachine(ecallWord)
	event := uint64(sys(m, 19, 0, 0))
	m.threads = append(m.threads, thread{pc: 0x2000}) // a second thread, which writes
	spin := []byte{0x6f, 0, 0, 0}                     // jal x0, 0
	m.Load(0x2000, spin)
	m.PC, m.X[17], m.X[10], m.X[11], m.X[12] = 0x1000, callRead, event, scratch, 8
	m.Step()
	if m.current != 1 || !m.threads[0].blocked {
		t.Fatal("reading an event file that was not written to did not wait")
	}
	m.write(scratch+8, 8, 7)
	m.Load(0x2000, ecallWord4())
	m.PC, m.X[17], m.X[10], m.X[11], m.X[12] = 0x2000, callPut, event, scratch+8, 8
	m.Step()
	m.threads[1].dead = true
	m.resched = true
	m.schedule()
	m.Step()
	if got, _ := m.read(scratch, 8); m.X[10] != 8 || got != 7 || m.PC != 0x1004 {
		t.Errorf("the read that waited: answer %d, value %d, at %#x", m.X[10], got, m.PC)
	}

	// Two milliseconds, woken in between by something else.
	m = linuxMachine(ecallWord)
	poller := uint64(sys(m, 20, 0))
	start := m.now()
	m.PC, m.X[17], m.X[10], m.X[11], m.X[12], m.X[13] = 0x1000, 22, poller, scratch, 4, 2
	m.arriving = nil
	m.Step() // everyone sleeps: the clock jumps to the end
	if waited := m.now() - start; m.X[10] != 0 || m.PC != 0x1004 || waited < 2e6 || waited > 2e6+100 {
		t.Errorf("a wait of 2 ms: answer %d after %d ns, at %#x", int64(m.X[10]), waited, m.PC)
	}
	m.current = 0
	m.retry(100)
	m.wakeAll()
	m.retry(900)
	if m.threads[0].deadline != 100 {
		t.Errorf("a wait that was woken now ends at %d", m.threads[0].deadline)
	}
}

func ecallWord4() []byte {
	b := make([]byte, 4)
	binary.LittleEndian.PutUint32(b, ecallWord)
	return b
}

func TestPollLooksAtEachFile(t *testing.T) {
	m, _, r, w := waiter(t)
	for i, fd := range []uint64{r, w, 1, 400, ^uint64(0)} {
		m.write(scratch+300+8*uint64(i), 4, fd)
		m.write(scratch+304+8*uint64(i), 4, pollIn|pollOut)
	}
	got := sys(m, 73, scratch+300, 5, scratch) // scratch holds the numbers of the pipe: a long time
	var events []uint64
	for i := range uint64(5) {
		e, _ := m.read(scratch+306+8*i, 2)
		events = append(events, e)
	}
	if want := []uint64{0, pollOut, pollIn | pollOut, 0x20, 0}; got != 3 || !equal(events, want) {
		t.Errorf("poll: %d, %v; want 3, %v", got, events, want)
	}
}

func equal(a, b []uint64) bool {
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return len(a) == len(b)
}

// A file can be the content of memory, from any page of it on.
func TestAFileIsMappedIntoMemory(t *testing.T) {
	big := strings.Repeat("x", PageSize) + "second page"
	m := fileMachine(shelf{"lib": []byte(big)})
	m.Load(nameAt, []byte("lib\x00"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0))
	const private, shared = 2, 1
	at := sys(m, 222, 0, 2*PageSize, 1, private, fd, PageSize)
	if at < 0 || m.text(uint64(at), 12) != "second page\x00" {
		t.Fatalf("mapped at %#x: %q", at, m.text(uint64(at), 12))
	}
	m.write(uint64(at), 1, 'S')
	if again := sys(m, 222, uint64(at), PageSize, 1, private|0x10, fd, 0); again != at || m.text(uint64(at), 2) != "xx" {
		t.Errorf("over it: %#x, %q", again, m.text(uint64(at), 2))
	}
	for name, got := range map[string]int64{
		"memory that is written back": sys(m, 222, 0, PageSize, 3, shared, fd, 0),
		"half a page in":              sys(m, 222, 0, PageSize, 1, private, fd, 100),
		"no such file":                sys(m, 222, 0, PageSize, 1, private, 60, 0),
		"fixed at half a page":        sys(m, 222, 0x100, PageSize, 1, 0x32, 0, 0),
	} {
		if got >= 0 {
			t.Errorf("%s: %#x", name, got)
		}
	}
}

func TestRenameAndRemove(t *testing.T) {
	s := shelf{"a": []byte("1"), "b": []byte("2")}
	m := fileMachine(s)
	m.Load(nameAt, []byte("a\x00"))
	m.Load(nameAt+64, []byte("b\x00"))
	if got := sys(m, 276, atHere, nameAt, atHere, nameAt+64, 0); got != 0 || string(s["b"]) != "1" || len(s) != 1 {
		t.Errorf("rename: %d, %q", got, s)
	}
	if got := sys(m, 276, atHere, nameAt, atHere, nameAt+64, 0); got != -eNOENT {
		t.Errorf("rename of nothing: %d", got)
	}
	s["a"] = nil
	if got := sys(m, 276, atHere, nameAt, atHere, nameAt+64, 1); got != -eEXIST {
		t.Errorf("rename over a file that may not go: %d", got)
	}
	if got := sys(m, 56, 60, nameAt, 0); got >= 0 {
		t.Errorf("a name in a folder that is not open: %d", got)
	}
}

// elfImage is a program of one segment that starts at entry, and names a
// loader when loader is not empty.
func elfImage(entry uint64, loader string) []byte {
	le := binary.LittleEndian
	b := make([]byte, 64+2*56)
	copy(b, "\x7fELF\x02\x01")
	le.PutUint16(b[16:], 3)
	le.PutUint16(b[18:], 243)
	le.PutUint64(b[24:], entry)
	le.PutUint64(b[32:], 64)
	le.PutUint16(b[54:], 56)
	le.PutUint16(b[56:], 1)
	if loader != "" {
		le.PutUint16(b[56:], 2)
		le.PutUint32(b[64+56:], 3)
		le.PutUint64(b[64+56+8:], uint64(len(b)))
		le.PutUint64(b[64+56+32:], uint64(len(loader)+1))
		b = append(b, loader+"\x00"...)
	}
	le.PutUint32(b[64:], 1)
	le.PutUint64(b[64+32:], uint64(len(b)))
	le.PutUint64(b[64+40:], uint64(len(b)))
	return b
}

// A program that is not linked yet is started through its loader, which is
// told where the program is.
func TestAProgramIsStartedThroughItsLoader(t *testing.T) {
	program := elfImage(0x40, "/lib/ld.so")
	m, err := LoadELF(program, []string{"app"}, nil, nil, shelf{"lib/ld.so": elfImage(0x50, "")}, 0)
	if err != nil {
		t.Fatal(err)
	}
	if m.PC != loaderBase+0x50 {
		t.Errorf("it starts at %#x", m.PC)
	}
	told := map[uint64]uint64{}
	for at := m.X[2] + 8*5; ; at += 16 { // after the count, "app", 0, GODEBUG, 0
		key, _ := m.read(at, 8)
		if key == 0 {
			break
		}
		told[key], _ = m.read(at+8, 8)
	}
	if told[3] != programBase+64 || told[5] != 2 || told[7] != loaderBase || told[9] != programBase+0x40 {
		t.Errorf("the loader is told %#x", told)
	}
	for name, files := range map[string]Files{"no files": nil, "no loader": shelf{}, "a loader that needs one": shelf{"lib/ld.so": program}} {
		if _, err := LoadELF(program, nil, nil, nil, files, 0); err == nil || !strings.Contains(err.Error(), "ld.so") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// A read into pieces that waits is made again as it was: on the same file.
func TestAReadIntoPiecesWaits(t *testing.T) {
	m := linuxMachine(ecallWord)
	event := uint64(sys(m, 19, 0, 0))
	m.write(scratch, 8, scratch+64)
	m.write(scratch+8, 8, 8)
	m.threads = append(m.threads, thread{pc: 0x1000})
	m.PC, m.X[17], m.X[10], m.X[11], m.X[12] = 0x1000, 65, event, scratch, 1
	m.Step()
	m.sock(event).pos = 7
	m.happened(m.sock(event))
	m.threads[1].dead = true
	m.schedule()
	m.Step()
	if got, _ := m.read(scratch+64, 8); m.X[10] != 8 || got != 7 {
		t.Errorf("it answered %d, value %d", int64(m.X[10]), got)
	}
}

// A pipe cannot become something else, and a writer whose reader is not
// there has none, whatever took its number.
func TestAPipeStaysAPipe(t *testing.T) {
	m, poller, r, w := waiter(t)
	m.self().actions[sigPIPE].handler = ignored
	if got := sys(m, 201, r); got != -eINVAL {
		t.Errorf("listen on a pipe: %d", got)
	}
	m.watchFor(poller, 1, w, pollOut)
	sys(m, 57, r)
	if got := sys(m, callPut, w, scratch, 1); got != -ePIPE {
		t.Errorf("no reader: %d", got)
	}
	m.self().numbers[r].sock = &socket{kind: sockConnection, in: make([]byte, 2*pipeSize), refs: 1}
	if got := sys(m, callPut, w, scratch, 1<<30); got != -ePIPE {
		t.Errorf("another socket has its number: %d", got)
	}
	if got := sys(m, 22, poller, scratch+512, 8, 0); got != 1 {
		t.Errorf("the poller: %d", got)
	}
}

func TestAPollerTellsOnceWhenAsked(t *testing.T) {
	m, poller, r, w := waiter(t)
	m.watchFor(poller, 1, r, pollIn|pollOnce)
	sys(m, 57, w)
	for i, want := range []int64{1, 0} {
		if got := sys(m, 22, poller, scratch+512, 8, 0); got != want {
			t.Errorf("look %d: %d", i, got)
		}
	}
	m.watchFor(poller, 3, r, pollIn|pollOnce)
	if got := sys(m, 22, poller, scratch+512, 8, 0); got != 1 {
		t.Errorf("asked again: %d", got)
	}
}

// Programs write a file beside the old one and put it in its place while it
// is open, and remove files they go on using.
func TestOpenFilesAreRenamedAndRemoved(t *testing.T) {
	s := shelf{}
	m := fileMachine(s)
	m.Load(nameAt, []byte("new\x00"))
	m.Load(nameAt+64, []byte("old\x00"))
	m.Load(scratch, []byte("text"))
	const create = 0x42
	fd := uint64(sys(m, 56, atHere, nameAt, create))
	sys(m, callPut, fd, scratch, 4)
	if got := sys(m, 82, fd); got != 0 || string(s["new"]) != "text" {
		t.Errorf("fsync: %d, %q", got, s)
	}
	sys(m, callPut, fd, scratch, 4)
	if got := sys(m, 276, atHere, nameAt, atHere, nameAt+64, 0); got != 0 || string(s["old"]) != "texttext" || s["new"] != nil {
		t.Errorf("rename: %d, %q", got, s)
	}
	sys(m, 57, fd)
	fd = uint64(sys(m, 56, atHere, nameAt, create))
	sys(m, callPut, fd, scratch, 4)
	if got := sys(m, 35, atHere, nameAt, 0); got != 0 {
		t.Errorf("remove what is only open: %d", got)
	}
	if sys(m, 57, fd); s["new"] != nil {
		t.Error("a file that was removed is back")
	}
	m.write(nameAt, 1, 0)
	if got := sys(m, 79, atHere, nameAt, scratch, 0); got != -eNOENT {
		t.Errorf("an empty name: %d", got)
	}
}

// New memory never lies over memory that was asked for at an address.
func TestMemoryAtAnAddressIsNotHandedOutAgain(t *testing.T) {
	m := linuxMachine(ecallWord)
	const at = mmapBase + 4*PageSize
	if got := sys(m, 222, at, PageSize, 3, 0x32, 0, 0); got != at {
		t.Fatalf("fixed: %#x", got)
	}
	if got := sys(m, 222, 0, 8*PageSize, 3, 0x22, 0, 0); got < at+PageSize {
		t.Errorf("new memory at %#x", got)
	}
}

// Work a program asks for has its price, and memory a limit.
func TestWorkIsCharged(t *testing.T) {
	steps := func(m *Machine, number uint64, args ...uint64) uint64 {
		before := m.Cycles
		sys(m, number, args...)
		return m.Cycles - before
	}
	m, _, r, _ := waiter(t)
	if got := steps(m, 65, r, 0x40000, 1024); got < 1024 {
		t.Errorf("1024 empty pieces cost %d steps", got)
	}
	if got := steps(m, 73, 0x40000, 1024, scratch); got < 1024 {
		t.Errorf("poll of 1024 cost %d steps", got)
	}
	for i := range uint64(1000) {
		m.write(mmapBase+i*PageSize, 1, 1)
	}
	if got := steps(m, 222, 0xc0000000, 0x20000000, 3, 0x32, 0, 0); got < 1000 {
		t.Errorf("looking at 1000 pages cost %d steps", got)
	}
	m.Room = m.Pages() + 1
	m.write(0x3000_0000, 1, 1)
	if m.Halt != Running {
		t.Error("halted within its room")
	}
	if m.write(0x3100_0000, 1, 1); m.Halt != FaultRoom {
		t.Errorf("halt %d after taking too much", m.Halt)
	}
	// A file that is only read is hashed once, however often it is open.
	m = fileMachine(shelf{"lib": make([]byte, 1000)})
	m.Load(nameAt, []byte("lib\x00"))
	for range 3 {
		sys(m, 56, atHere, nameAt, 0)
	}
	m.Hash()
	if len(m.digests) != 1 || !m.file(5).known || m.OpenSize() > 8<<10 {
		t.Errorf("%d digests", len(m.digests))
	}
}

// Copies of a machine share memory until one writes, and never see each
// other's writes; the hash is that of a machine that was never copied.
func TestCopiesShareMemory(t *testing.T) {
	a, plain := linuxMachine(ecallWord), linuxMachine(ecallWord)
	set := func(m *Machine, addr, v uint64) { m.write(addr, 8, v) }
	for i := range uint64(600) { // more pages than places in near
		set(a, scratch+i*PageSize, i)
		set(plain, scratch+i*PageSize, i)
	}
	a.Hash()
	b := a.Clone()
	set(b, scratch, 99)
	set(a, scratch+8, 1)
	c := b.Clone()
	set(b, scratch, 100)
	set(plain, scratch+8, 1)
	for name, got := range map[string][2]uint64{"a": {first(a), 0}, "b": {first(b), 100}, "c": {first(c), 99}} {
		if got[0] != got[1] {
			t.Errorf("%s holds %d, want %d", name, got[0], got[1])
		}
	}
	if a.Hash() != plain.Hash() {
		t.Error("the hash of a machine that was copied differs")
	}
	set(a, scratch, 5) // after a hash, the root of the page is made anew
	set(plain, scratch, 5)
	if a.Hash() != plain.Hash() {
		t.Error("a write after a hash is not in the next one")
	}
}

func first(m *Machine) uint64 { v, _ := m.read(scratch, 8); return v }

// linked is a shelf where the folder l is another name of the folder d.
type linked struct{ shelf }

func (linked) Follow(name string) string {
	if rest, ok := strings.CutPrefix(name, "l/"); ok {
		return "d/" + rest
	}
	return name
}

// A file has one name, also when it was opened through a link.
func TestAFileOpenedThroughALinkIsRemoved(t *testing.T) {
	s := linked{shelf{}}
	m := fileMachine(s)
	m.Load(nameAt, []byte("l/a\x00"))
	m.Load(nameAt+64, []byte("d/a\x00"))
	m.Load(scratch, []byte("text"))
	fd := uint64(sys(m, 56, atHere, nameAt, 0x42))
	sys(m, callPut, fd, scratch, 4)
	sys(m, 82, fd)
	sys(m, callPut, fd, scratch, 4)
	if got := sys(m, 35, atHere, nameAt+64, 0); got != 0 {
		t.Errorf("remove: %d", got)
	}
	if sys(m, 57, fd); len(s.shelf) != 0 {
		t.Errorf("it is back: %q", s.shelf)
	}
}

// One run keeps only so much, however cheap it would be to make.
func TestOneRunKeepsALimitedAmount(t *testing.T) {
	s := shelf{}
	m := fileMachine(s)
	kept := 0
	for i := range 100 {
		m.Load(nameAt, []byte{'a' + byte(i/10), '0' + byte(i%10), 0})
		fd := uint64(sys(m, 56, atHere, nameAt, 0x42))
		sys(m, 46, fd, MaxIO)
		if got := sys(m, 57, fd); got == 0 {
			kept++
		} else if got != -eIO {
			t.Fatalf("close: %d", got)
		}
	}
	if kept != MaxKept/(MaxIO+fileSize) || len(s) != kept || m.FilesLost != uint64(100-kept) {
		t.Errorf("%d files of 1 MiB were kept, %d lost", kept, m.FilesLost)
	}
}

// A root that a proof made is forgotten by the next write too.
func TestAWriteAfterAProof(t *testing.T) {
	m, plain := linuxMachine(ecallWord), linuxMachine(ecallWord)
	m.write(scratch, 8, 1)
	m.Proof(scratch >> leafBits)
	m.write(scratch, 8, 2)
	plain.write(scratch, 8, 2)
	if m.MemoryRoot() != plain.MemoryRoot() {
		t.Error("the root is the one before the write")
	}
}
