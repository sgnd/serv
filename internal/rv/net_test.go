package rv

import "testing"

// A copy of a machine goes its own way: what one does, the other does not see.
func TestACopyOfAMachineIsItsOwn(t *testing.T) {
	m := &Machine{Linux: true, pages: map[uint64]*[PageSize]byte{}, threads: make([]thread, 1)}
	m.write(0x1000, 8, 7)
	m.files = []*openFile{{name: "a", data: []byte("one"), write: true}}
	m.net = &network{socks: []*socket{{kind: sockListening}}, response: []byte("r")}
	before := m.Hash()

	c := m.Clone()
	if c.Hash() != before {
		t.Fatal("a copy has another hash")
	}
	c.write(0x1000, 8, 9)
	c.files[0].data[0] = 'X'
	c.threads[0].pc = 4
	c.net.socks[0].news++
	c.net.response[0] = 'X'
	c.errors = append(c.errors, 'e')
	if m.Hash() != before {
		t.Error("changing the copy changed the machine")
	}
	if v, _ := m.read(0x1000, 8); v != 7 || string(m.files[0].data) != "one" || string(m.net.response) != "r" {
		t.Error("the machine sees what its copy wrote")
	}
	if c.Hash() == before {
		t.Error("the hash does not cover what changed")
	}
}

// Every part of a socket is in the hash.
func TestSocketsAreInTheHash(t *testing.T) {
	fresh := func() *Machine {
		m := &Machine{Linux: true, pages: map[uint64]*[PageSize]byte{}, threads: make([]thread, 1)}
		m.net = &network{socks: []*socket{{kind: sockConnection, in: []byte("in"), out: []byte("out")}}}
		return m
	}
	base := fresh().Hash()
	for name, change := range map[string]func(*Machine){
		"the kind":          func(m *Machine) { m.net.socks[0].kind = sockPlain },
		"what happened":     func(m *Machine) { m.net.socks[0].news = 1 },
		"what is watched":   func(m *Machine) { m.net.socks[0].watch = []watch{{}} },
		"the poller's data": func(m *Machine) { m.net.socks[0].watch = []watch{{data: 1}} },
		"a call that waits": func(m *Machine) { m.threads[0].again = true },
		"the request":       func(m *Machine) { m.net.socks[0].in = []byte("iN") },
		"how much was read": func(m *Machine) { m.net.socks[0].pos = 1 },
		"the answer":        func(m *Machine) { m.net.socks[0].out = []byte("ouT") },
		"no more":           func(m *Machine) { m.net.socks[0].noMore = true },
		"a second socket":   func(m *Machine) { m.net.socks = append(m.net.socks, nil) },
		"one arriving":      func(m *Machine) { m.net.arriving = &socket{} },
		"the last answer":   func(m *Machine) { m.net.response = []byte("x") },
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
	m := &Machine{Linux: true, pages: map[uint64]*[PageSize]byte{}, threads: make([]thread, 1)}
	if m.Deliver([]byte("x"), 1) {
		t.Error("a machine without sockets took a request")
	}
	m.net = &network{socks: []*socket{{kind: sockListening}}}
	if m.Deliver([]byte("x"), 1) {
		t.Error("a machine that runs took a request")
	}
	m.Halt = Waiting
	if m.Deliver(make([]byte, MaxIO+1), 1) {
		t.Error("a request above the limit was taken")
	}
}
