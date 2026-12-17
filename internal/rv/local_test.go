package rv

import "testing"

// local puts the address of a local socket in memory.
func local(m *Machine, name string) (addr, length uint64) {
	address := append([]byte{familyLocal, 0}, name...)
	m.Load(0x5000, append(address, 0))
	return 0x5000, uint64(len(address)) + 1
}

func TestALocalSocketHasAName(t *testing.T) {
	m := fileMachine(shelf{"tmp/file": nil})
	dial := func() uint64 { return uint64(sys(m, 198, familyLocal, 1|nonBlocking, 0)) }
	addr, n := local(m, "/tmp/.s")
	if ret := sys(m, 203, dial(), addr, n); ret != -eNOENT {
		t.Errorf("connecting to nobody answers %d", ret)
	}
	l := dial()
	if ret := sys(m, 201, l, 5); ret != -eINVAL {
		t.Errorf("listening without a name answers %d", ret)
	}
	if ret := sys(m, 200, l, addr, n); ret != 0 {
		t.Fatalf("bind answers %d", ret)
	}
	if ret := sys(m, 203, dial(), addr, n); ret != -eCONNREFUSED {
		t.Errorf("connecting before it listens answers %d", ret)
	}
	if ret := sys(m, 200, dial(), addr, n); ret != -eADDRINUSE {
		t.Errorf("a second one of the name answers %d", ret)
	}
	sys(m, 201, l, 5)
	if _, socks := m.walk(); m.front(m.listeners(socks)) != 0 {
		t.Error("requests from outside go to a local socket")
	}

	// Its name is seen as that of a file.
	m.Load(nameAt, []byte("/tmp/.s\x00"))
	if ret := sys(m, 79, atHere, nameAt, 0x6000, 0); ret != 0 {
		t.Errorf("stat answers %d", ret)
	}
	if mode, _ := m.read(0x6010, 4); mode&0o170000 != 0o140000 {
		t.Errorf("mode %o", mode)
	}

	before := m.Hash()
	c := m.Clone()
	s := dial()
	if ret := sys(m, 203, s, addr, n); ret != 0 {
		t.Fatalf("connect answers %d", ret)
	}
	if m.Hash() == before || c.Hash() != before {
		t.Error("the hash does not tell the connection, or the copy has it")
	}
	m.write(0x6100, 4, 100)
	a := uint64(sys(m, 202, l, 0x6000, 0x6100))
	if family, _ := m.read(0x6000, 2); family != familyLocal {
		t.Errorf("the family of who connects is %d", family)
	}
	if size, _ := m.read(0x6100, 4); size != 2 {
		t.Errorf("its address has %d bytes", size)
	}
	m.write(0x6100, 4, 100)
	sys(m, 204, l, 0x6000, 0x6100)
	if got := string(m.bytes(0x6002, 8)); got != "/tmp/.s\x00" {
		t.Errorf("the listener is told the name %q", got)
	}
	put(m, int64(s), "hello")
	if got := get(m, int64(a), 10); got != "hello" {
		t.Errorf("read %q", got)
	}

	// Without its name nobody finds it, and who is connected stays so.
	if ret := sys(m, 35, atHere, nameAt, 0); ret != 0 {
		t.Errorf("unlink answers %d", ret)
	}
	addr, n = local(m, "/tmp/.s")
	if ret := sys(m, 203, dial(), addr, n); ret != -eNOENT {
		t.Errorf("connecting to a removed name answers %d", ret)
	}
	put(m, int64(a), "bye")
	if got := get(m, int64(s), 10); got != "bye" {
		t.Errorf("read %q", got)
	}
	addr, n = local(m, "/tmp/file")
	if ret := sys(m, 200, dial(), addr, n); ret != -eADDRINUSE {
		t.Errorf("the name of a file answers %d", ret)
	}
}

// A name without a file begins with a zero.
func TestALocalNameWithoutAFile(t *testing.T) {
	m := fileMachine(shelf{})
	l := uint64(sys(m, 198, familyLocal, 1, 0))
	addr, n := local(m, "\x00here")
	if ret := sys(m, 200, l, addr, n); ret != 0 {
		t.Fatal(ret)
	}
	sys(m, 201, l, 5)
	if ret := sys(m, 203, uint64(sys(m, 198, familyLocal, 1, 0)), addr, n); ret != 0 {
		t.Errorf("connect answers %d", ret)
	}
	addr, n = local(m, "here")
	if ret := sys(m, 203, uint64(sys(m, 198, familyLocal, 1, 0)), addr, n); ret != -eNOENT {
		t.Errorf("the file of that name answers %d", ret)
	}
}

// Zeros that are written take no room, and are there all the same.
func TestZerosTakeNoRoom(t *testing.T) {
	p := inBlocks(nil)
	p.write(make([]byte, 3*BlockSize), 5)
	if n := p.held(true); n != 0 || p.size != 3*BlockSize+5 {
		t.Errorf("%d bytes held of %d", n, p.size)
	}
	p.write([]byte{1, 2}, BlockSize)
	p.write([]byte{0}, BlockSize)
	if got := p.bytes(); got[BlockSize] != 0 || got[BlockSize+1] != 2 {
		t.Error("a zero over something is not there")
	}
}
