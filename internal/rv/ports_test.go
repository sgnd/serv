package rv

import (
	"fmt"
	"testing"
)

func atPort(port uint64) uint64 { return 2 | port>>8<<16 | port&0xff<<24 | 127<<32 | 1<<56 }

// listenAt makes a listener and returns its number.
func listenAt(t *testing.T, m *Machine, port uint64) uint64 {
	t.Helper()
	s := uint64(sys(m, 198, 2, 1|nonBlocking))
	m.write(scratch, 8, atPort(port))
	if got := sys(m, 200, s, scratch, 16); got != 0 {
		t.Fatalf("bind to %d answers %d", port, got)
	}
	if got := sys(m, 201, s, 5); got != 0 {
		t.Fatalf("listen answers %d", got)
	}
	return s
}

func dial(m *Machine, port uint64) (fd uint64, ret int64) {
	fd = uint64(sys(m, 198, 2, 1|nonBlocking))
	m.write(scratch, 8, atPort(port))
	return fd, sys(m, 203, fd, scratch, 16)
}

func said(m *Machine, fd uint64) string {
	n := sys(m, 63, fd, scratch+512, 64)
	if n < 0 {
		return fmt.Sprint(n)
	}
	return string(m.bytes(scratch+512, uint64(n)))
}

func say(m *Machine, fd uint64, text string) int64 {
	m.Load(scratch+256, []byte(text))
	return sys(m, 64, fd, scratch+256, uint64(len(text)))
}

func TestProgramsReachEachOtherByPort(t *testing.T) {
	m := loopMachine(nil)
	s := listenAt(t, m, 3000)
	if _, got := dial(m, 3001); got != -eCONNREFUSED {
		t.Errorf("a port nobody listens on answers %d", got)
	}
	if got := sys(m, 202, s); got != -eAGAIN {
		t.Errorf("accept without a connection answers %d", got)
	}
	one, got := dial(m, 3000)
	two, again := dial(m, 3000)
	if got != 0 || again != 0 {
		t.Fatalf("connect answers %d and %d", got, again)
	}
	if n := say(m, one, "hello"); n != 5 { // before it is accepted
		t.Errorf("write answers %d", n)
	}
	for _, m := range []*Machine{m.Clone(), m} {
		k := m.Clone()
		if k.Hash() != m.Hash() {
			t.Fatal("the copy has another hash")
		}
		m.write(scratch+40, 4, 16)
		a := uint64(sys(m, 242, s, scratch+64, scratch+40, nonBlocking))
		b := uint64(sys(m, 242, s, 0, 0, nonBlocking))
		if k.Hash() == m.Hash() {
			t.Error("what waits to be accepted is not in the hash")
		}
		if got := said(m, a) + said(m, b); got != fmt.Sprint("hello", -eAGAIN) {
			t.Errorf("read: %q", got)
		}
		say(m, b, "to two")
		say(m, a, "to one")
		if got := said(m, one) + said(m, two); got != "to oneto two" {
			t.Errorf("the answers: %q", got)
		}
		// each is told the port of the other
		peer, _ := m.read(scratch+64, 8)
		m.write(scratch+40, 4, 16)
		sys(m, 204, one, scratch+80, scratch+40)
		own, _ := m.read(scratch+80, 8)
		sys(m, 205, one, scratch+80, scratch+40)
		where, _ := m.read(scratch+80, 8)
		if peer != own || where != atPort(3000) {
			t.Errorf("accept tells %x, getsockname %x, getpeername %x", peer, own, where)
		}
		sys(m, 57, a)
		if got := said(m, one); got != "" {
			t.Errorf("after the other side closed: %q", got)
		}
	}
	three, _ := dial(m, 3000)
	sys(m, 57, s)
	if got := said(m, three); got != "" {
		t.Errorf("a listener that is gone: %q", got)
	}
	if _, got := dial(m, 3000); got != -eCONNREFUSED {
		t.Errorf("after that connect answers %d", got)
	}
}

func TestPorts(t *testing.T) {
	m := loopMachine(nil)
	listenAt(t, m, 3000)
	bind := func(s, port uint64) int64 {
		m.write(scratch, 8, atPort(port))
		return sys(m, 200, s, scratch, 16)
	}
	s := uint64(sys(m, 198, 2, 1))
	if got := bind(s, 3000); got != -eADDRINUSE {
		t.Errorf("a port that is taken: %d", got)
	}
	if got := bind(s, 0); got != 0 {
		t.Errorf("any port: %d", got)
	}
	m.write(scratch+40, 4, 16)
	sys(m, 204, s, scratch, scratch+40)
	if v, _ := m.read(scratch, 8); v != atPort(firstPort) {
		t.Errorf("it got %x", v)
	}
	m.write(scratch+32, 4, 1)
	var both [2]uint64
	for i := range both {
		both[i] = uint64(sys(m, 198, 2, 1|nonBlocking))
		sys(m, 208, both[i], 1, reusePort, scratch+32, 4)
		if got := bind(both[i], 4000); got != 0 {
			t.Errorf("a port that is shared: %d", got)
		}
		sys(m, 201, both[i], 5)
	}
	dial(m, 4000)
	dial(m, 4000)
	for i := range both {
		if got := sys(m, 202, both[i]); got < 0 {
			t.Errorf("listener %d of the port got nothing: %d", i, got)
		}
	}
	last := int64(0)
	for range maxQueue + 1 {
		_, last = dial(m, 3000)
	}
	if last != -eCONNREFUSED {
		t.Errorf("more than may wait: %d", last)
	}
}

// Requests from outside go to one port, whatever else listens.
func TestTheFrontOfAMachine(t *testing.T) {
	for _, c := range []struct {
		name        string
		front, want uint64
		listen      []uint64
	}{
		{"the first", 0, 0, []uint64{3000, 4000}},
		{"the usual port", 0, 1, []uint64{3000, FrontPort}},
		{"the one it was told", 4000, 2, []uint64{FrontPort, 3000, 4000}},
		{"nobody there", 5000, 0, []uint64{3000, 4000}},
	} {
		m := loopMachine(nil)
		m.Front = c.front
		var fds []uint64
		for _, port := range c.listen {
			fds = append(fds, listenAt(t, m, port))
		}
		m.write(scratch, 8, 5)
		m.write(scratch+8, 8, 0)
		sys(m, 101, scratch)
		m.Step()
		if c.name == "nobody there" {
			if m.Halt == Waiting {
				t.Errorf("%s: it does not wait until somebody listens", c.name)
			}
			continue
		}
		if m.Halt != Waiting || !m.Deliver([]byte("x"), 100) {
			t.Fatalf("%s: halt %d", c.name, m.Halt)
		}
		for i, fd := range fds {
			if got := sys(m, 202, fd); (got >= 0) != (uint64(i) == c.want) {
				t.Errorf("%s: listener %d answers %d", c.name, i, got)
			}
		}
	}
}
