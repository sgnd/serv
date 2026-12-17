package rv

import "slices"

// Programs of one machine reach each other by port, as on any computer: a
// connection to a port somebody listens on is a connected pair of sockets,
// and its other end waits in the queue of the listener until that accepts
// it. A listener comes before a Service at the same port, so a program can
// bring its own database.

const (
	// FrontPort is where requests from outside go when the machine was not
	// told another port and somebody listens there.
	FrontPort = 8080

	maxQueue  = 128   // connections that wait at one listener
	firstPort = 32768 // of those nobody asked for by number
	ports     = 28232

	reusePort = 15 // the option that lets several sockets listen on one port
)

// listeners are the sockets somebody listens on.
func listeners(socks []*socket) []*socket {
	return slices.DeleteFunc(slices.Clone(socks), func(s *socket) bool { return s.kind != sockListening })
}

// front is the port requests from outside go to: the one the machine was
// told, else FrontPort when somebody listens there, else that of the first
// listener. It is 0 when nobody listens.
func (m *Machine) front(listen []*socket) uint64 {
	for _, port := range []uint64{m.Front, FrontPort} {
		if slices.ContainsFunc(listen, func(s *socket) bool { return s.port == port }) {
			return port
		}
	}
	if len(listen) == 0 {
		return 0
	}
	return listen[0].port
}

// bind gives a socket its port; 0 stands for any that is free.
func (m *Machine) bind(s *socket, port uint64) uint64 {
	if s.kind != sockPlain || s.port != 0 {
		return failed(eINVAL)
	}
	_, socks := m.walk()
	taken := func(port uint64) bool {
		return slices.ContainsFunc(socks, func(o *socket) bool {
			return (o.kind == sockListening || o.kind == sockPlain) && o.port == port && !(o.shares && s.shares)
		})
	}
	if port != 0 && taken(port) {
		return failed(eADDRINUSE)
	}
	if port == 0 {
		for port = firstPort; taken(port); port++ {
			m.Cycles += uint64(len(socks))
		}
	}
	s.port = port
	return 0
}

// connect connects s to the program that listens on port; found is false
// when there is none.
func (m *Machine) connect(s *socket, port uint64) (ret uint64, found bool) {
	_, socks := m.walk()
	var to *socket
	for _, l := range socks { // of several that share a port: the one with the least to do
		if l.kind == sockListening && l.port == port && (to == nil || len(l.queue) < len(to.queue)) {
			to = l
		}
	}
	if to == nil {
		return 0, false
	}
	if len(to.queue) >= maxQueue {
		return failed(eCONNREFUSED), true
	}
	if s.port == 0 {
		s.port = firstPort + m.dialed%ports
		m.dialed++
	}
	end := &socket{kind: sockPair, port: port, peer: s.port, other: s}
	s.kind, s.peer, s.other = sockPair, port, end
	to.queue = append(to.queue, end)
	m.grew(1024)
	m.happened(to)
	m.happened(s)
	return 0, true
}

// accept takes the next connection of a listener; nil when there is none.
func (m *Machine) accept(l *socket) *socket {
	if len(l.queue) > 0 {
		s := l.queue[0]
		l.queue = slices.Delete(l.queue, 0, 1)
		return s
	}
	if m.arriving != nil && m.arriving.port == l.port {
		s := m.arriving
		m.arriving = nil
		return s
	}
	return nil
}

// waitsAgain puts back what accept took.
func (m *Machine) waitsAgain(l, s *socket) {
	if s.kind == sockConnection {
		m.arriving = s
		return
	}
	l.queue = slices.Insert(l.queue, 0, s)
}
