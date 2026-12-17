package rv

import "testing"

// A copy of a machine goes its own way: what one does, the other does not see.
func TestACopyOfAMachineIsItsOwn(t *testing.T) {
	m := &Machine{Linux: true, pages: map[uint64]*page{}, threads: make([]thread, 1)}
	m.write(0x1000, 8, 7)
	f := m.addFile(&openFile{stored: &stored{name: "a", parts: inBlocks([]byte("one"))}, write: true}, 0)
	l := m.addSocket(&socket{kind: sockListening}, 0)
	m.response = []byte("r")
	before := m.Hash()

	c := m.Clone()
	if c.Hash() != before {
		t.Fatal("a copy has another hash")
	}
	c.write(0x1000, 8, 9)
	c.file(f).parts.write([]byte("X"), 0)
	c.threads[0].pc = 4
	c.sock(l).news++
	c.response[0] = 'X'
	c.errors = append(c.errors, 'e')
	if m.Hash() != before {
		t.Error("changing the copy changed the machine")
	}
	if v, _ := m.read(0x1000, 8); v != 7 || string(m.file(f).piece(0, 9)) != "one" || string(m.response) != "r" {
		t.Error("the machine sees what its copy wrote")
	}
	if c.Hash() == before {
		t.Error("the hash does not cover what changed")
	}
}

// Every part of a socket is in the hash.
func TestSocketsAreInTheHash(t *testing.T) {
	fresh := func() *Machine {
		m := &Machine{Linux: true, pages: map[uint64]*page{}, threads: make([]thread, 1)}
		m.addSocket(&socket{kind: sockConnection, in: []byte("in"), out: []byte("out")}, 0)
		return m
	}
	base := fresh().Hash()
	for name, change := range map[string]func(*Machine){
		"the kind":          func(m *Machine) { m.sock(3).kind = sockPlain },
		"what happened":     func(m *Machine) { m.sock(3).news = 1 },
		"what is watched":   func(m *Machine) { m.sock(3).watch = []watch{{}} },
		"the poller's data": func(m *Machine) { m.sock(3).watch = []watch{{data: 1}} },
		"a call that waits": func(m *Machine) { m.threads[0].again = true },
		"the request":       func(m *Machine) { m.sock(3).in = []byte("iN") },
		"how much was read": func(m *Machine) { m.sock(3).pos = 1 },
		"the answer":        func(m *Machine) { m.sock(3).out = []byte("ouT") },
		"no more":           func(m *Machine) { m.sock(3).noMore = true },
		"a second socket":   func(m *Machine) { m.addSocket(&socket{}, 0) },
		"one arriving":      func(m *Machine) { m.arriving = &socket{} },
		"the last answer":   func(m *Machine) { m.response = []byte("x") },
		"the wall clock":    func(m *Machine) { m.epoch = 1 },
	} {
		m := fresh()
		change(m)
		if m.Hash() == base {
			t.Errorf("%s is not in the hash", name)
		}
	}
}

// Only a server that waits takes a request.
func TestDeliverNeedsAWaitingServer(t *testing.T) {
	m := &Machine{Linux: true, pages: map[uint64]*page{}, threads: make([]thread, 1)}
	if m.Deliver([]byte("x"), 1) {
		t.Error("a machine without sockets took a request")
	}
	m.addSocket(&socket{kind: sockListening}, 0)
	if m.Deliver([]byte("x"), 1) {
		t.Error("a machine that runs took a request")
	}
	m.Halt = Waiting
	if m.Deliver(make([]byte, MaxIO+1), 1) {
		t.Error("a request above the limit was taken")
	}
}
