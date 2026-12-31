package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"math/bits"
	"slices"
)

// Sockets of a program in Linux mode, for a program that is a server: it
// listens, and stays in memory between the requests it answers.
//
// There is no network behind them. A program can make a TCP socket, bind
// and listen. It can connect to a port of its own computer (127.0.0.1)
// where another program of the machine listens (ports.go) or the Service of
// the machine, and nowhere else: what it sends to a Service is answered at once, by the same rule on every node, so nothing of
// the conversation is outside the machine. When every thread sleeps and no
// connection is open, the machine halts with Waiting. Deliver then hands it
// one connection that already holds a request; the program accepts it,
// reads, writes its answer and closes, and the machine waits again. What it
// wrote is Response.
//
// A call that would wait puts its thread to sleep, or answers EAGAIN when
// the program asked for that. A thread can also wait for many sockets at
// once, with poll or through a poller (epoll). Pollers, event files and
// pipes, which a program makes to wake its own threads, are sockets here
// too: things a thread can wait for.

// Waiting is why a machine in Linux mode halted: the program is a server
// with nothing to do. It is not an end: Deliver starts it again.
const Waiting = 7

// patience is how long, on the clock of the machine, a client waits for a
// program that sleeps before it ends its side of the connection.
const patience = 60e9

const (
	pipeSize   = 64 << 10
	pipePiece  = 4 << 10 // what is written in one piece: never mixed with what others write
	maxWatched = 1024    // by one poller

	eAFNOSUPPORT = 97
	eADDRINUSE   = 98
	eNETUNREACH  = 101
	eNOTCONN     = 107
	eISCONN      = 106
	eCONNREFUSED = 111
	ePIPE        = 32
	eNFILE       = 23
	eNOTSOCK     = 88

	pollIn    = 0x1
	pollOut   = 0x4
	pollError = 0x8
	pollEnded = 0x10
	pollHangs = 0x2000 // the other side will send no more
	pollOnce  = 1 << 30
	pollEdge  = 1 << 31 // tell only what is new
	disarmed  = 1 << 32 // told once; not a flag of the program
)

// nonBlocking is the flag of a file or a socket that does not wait.
const nonBlocking = 0x800

const (
	sockPlain = iota
	sockListening
	sockConnection // a connection to the program, with a request
	sockDialed     // a connection the program made, to a Service
	sockDatagram   // of UDP: see names.go
	sockPoller
	sockEvent   // an event file: a number (pos) that is written to and read
	sockPipe    // the end of a pipe that is read
	sockPipeEnd // the end that is written
	sockPair    // one of two that are connected with each other
	sockSignals // where a process reads the signals it holds back
	sockInput   // from here on: the standard three, and what is in /dev
	sockOutput
	sockErrors
	sockNull
	sockZero
	sockRandom
)

// Service is what listens on ports of the program's own computer. What it
// has to remember of a connection is in the Talk of that connection: an
// answer depends on that, on what was sent and on what is stored, nothing
// else, so a machine with open connections can be copied and hashed.
type Service interface {
	// Listens reports whether a program can connect to port.
	Listens(port uint64) bool
	// Dial makes a connection to port: what it remembers, or nil.
	Dial(port uint64) Talk
	// Answer is given the Talk of the connection and everything the program sent and that was not
	// answered yet. It returns how many bytes of it make one request
	// (0: not all of it is there yet), the answer, what the work costs in
	// steps, and whether the service ends the connection after the answer.
	Answer(port uint64, talk Talk, sent []byte) (answer []byte, used int, cost uint64, last bool)
}

// Talk is what a Service remembers of a connection.
type Talk interface {
	Clone() Talk
	Hash() [32]byte // of all of it
	Size() uint64   // about how many bytes it holds
}

type socket struct {
	kind    uint64
	news    uint64    // counts what happened to it, for pollers that tell only what is new
	watch   []watch   // of a poller
	in      []byte    // the request
	pos     uint64    // bytes of it the program has read
	out     []byte    // the answer so far
	watched bool      // by a poller, now or before
	shut    bool      // the program writes no more to it
	noMore  bool      // the program was told that nothing follows the request
	waits   bool      // a call that finds nothing waits for it, as sockets do unless told not to
	port    uint64    // its own, 0 when it has none yet
	peer    uint64    // the one it is connected to
	place   uint64    // of the container it was made in
	signals uint64    // the ones that are read from it
	from    uint64    // of the container at the other end
	shares  bool      // others may listen on the same port
	queue   []*socket // of a listener: the connections nobody has accepted yet
	local   bool      // of the family that has names instead of ports: see local.go
	path    string    // its name, when it has one
	talk    Talk      // of a dialed socket: what is remembered at the other side; or nil
	other   *socket   // the other end of a pipe or a pair, nil when that was closed
	refs    int       // the numbers it has, in all processes

	look, order uint64 // see objects
}

// watch is something a poller watches.
type watch struct {
	fd    uint64 // its number for who asked
	sock  *socket
	asked uint64 // the events, and how they are told
	data  uint64 // what the program wants back with them
	told  uint64 // news of the socket that was told, plus one
}

// Clone returns a machine that goes on from here on its own.
func (m *Machine) Clone() *Machine {
	c := *m
	m.self() // the first thread has its process from here on
	c.threads = slices.Clone(m.threads)
	c.errors, c.output = slices.Clone(m.errors), slices.Clone(m.output)
	c.share(m)
	c.digests = nil
	c.response = slices.Clone(m.response)
	m.cloneProcesses(&c)
	return &c
}

// Deliver hands a waiting server one connection that holds request, and
// sets the program's wall clock to wall (seconds). It reports whether the
// machine was waiting.
func (m *Machine) Deliver(request []byte, wall uint64) bool {
	_, socks := m.objects()
	return m.deliver(request, wall, socks, m.first().place, m.front(m.listeners(socks)))
}

// Listening is the places of the containers in which somebody listens on a
// port, each once and in their order; that of the only container is 0.
func (m *Machine) Listening(port uint64) []uint64 {
	_, socks := m.objects()
	var places []uint64
	for _, s := range socks {
		if s.kind == sockListening && !s.local && s.port == port {
			places = append(places, s.place)
		}
	}
	slices.Sort(places)
	return slices.Compact(places)
}

// DeliverTo is Deliver for a connection to another port than that of the
// front, in the container at a place that Listening gave. For who listens it
// comes from its own computer.
func (m *Machine) DeliverTo(place, port uint64, request []byte, wall uint64) bool {
	_, socks := m.objects()
	return m.deliver(request, wall, socks, place, port)
}

func (m *Machine) deliver(request []byte, wall uint64, socks []*socket, place, port uint64) bool {
	if m.Halt != Waiting || len(request) > MaxIO {
		return false
	}
	// What the program said until now is told to nobody: it begins anew.
	m.response, m.output, m.errors, m.kept = nil, nil, nil, 0
	m.arriving = &socket{kind: sockConnection, in: slices.Clone(request), port: port, peer: 1, place: place}
	for _, s := range socks {
		if s.kind == sockListening && !s.local && s.port == port && s.place == place {
			s.news++
		}
	}
	m.SetTime(wall)
	m.patience = m.now() + patience
	m.wakeAll()
	m.Halt = Running
	m.schedule()
	return true
}

// Signal sends a signal to the first program of a machine that waits, which
// goes on from there.
func (m *Machine) Signal(signal uint64) {
	if m.Halt != Waiting || signal == 0 || signal > signals {
		return
	}
	m.Halt = Running
	m.send(m.first(), nil, signal)
	m.schedule()
}

// SetTime sets the wall clock, in seconds. The other clock, which only
// counts, goes on from where it was.
func (m *Machine) SetTime(wall uint64) {
	m.epoch = 0
	if ns := wall * 1e9; wall < 1<<32 && ns > m.now() {
		m.epoch = ns - m.now()
	}
}

// Pages is the room the memory of all processes takes, in pages. A page
// that processes share counts once, and a little for each that has it.
func (m *Machine) Pages() int { return m.Mapped() - m.saved + m.saved/32 }

// Mapped is the number of pages the processes have, each with its own.
func (m *Machine) Mapped() int { return len(m.pages) + m.others + m.commonPages() }

// Response is what the program wrote to the last connection it closed.
func (m *Machine) Response() []byte { return slices.Clone(m.response) }

// KeepFiles hands the files the program has open and changed to Files, as
// closing them would. A server does this after every request.
func (m *Machine) KeepFiles() { m.flushAll() }

// rest reports what a machine with nothing to run does about its sockets:
// wait for a request (true, and the machine halts), tell the program that
// its request has ended (true, a thread may run now), or nothing (false).
// An alarm is set when a thread will wake up by itself, at that time: a
// machine that was told its front waits for it until somebody listens there.
func (m *Machine) rest(alarm bool, at uint64) bool {
	open := (*socket)(nil)
	_, socks := m.walk()
	if m.letGo(alarm, socks) {
		return true
	}
	front := m.front(m.listeners(socks))
	listening := front != 0 && (m.Front == 0 || front == m.Front || !alarm)
	for _, s := range socks {
		if s == m.arriving {
			continue
		}
		if s.kind == sockConnection && open == nil {
			open = s
		}
	}
	switch {
	case listening && open == nil && m.arriving == nil && !(alarm && m.settling(socks)):
		m.Halt, m.settle = Waiting, 0
		return true
	case open != nil && !open.noMore && (!alarm || at >= m.patience || open.shut):
		// The program sleeps with a connection open: it waits for more of
		// a request that has no more. It is told so, as a client does that
		// has sent everything. Not at once when it will wake up by itself:
		// to some servers a client that ends has gone away. At once when it
		// has said that its answer is whole.
		open.noMore = true
		m.happened(open)
		return true
	}
	return false
}

// addressOf is the address of a container for the program whose turn it is,
// as its four bytes.
func (m *Machine) addressOf(place uint64) uint64 {
	if place == 0 || place == m.self().place {
		return 127 | 1<<24
	}
	return 127 | 1<<16 | place<<24
}

// placeOf is the container at an address; ok is false when it is the
// address of another computer.
func (m *Machine) placeOf(address uint64) (place uint64, ok bool) {
	switch {
	case address == 127|1<<24 || address == 0: // 0.0.0.0 leads here too
		return m.self().place, true
	case address&0xffffff == 127|1<<16:
		return address >> 24, true
	}
	return 0, false
}

// address writes the address of a socket: that of a container, and a port.
func (m *Machine) address(addr, lenAddr, port, place uint64) {
	if addr == 0 || !inMemory(addr, 16) || !inMemory(lenAddr, 4) {
		return
	}
	if room, _ := m.read(lenAddr, 4); room < 16 { // the caller's room: it is told how much there would be
		m.write(lenAddr, 4, 16)
		return
	}
	m.write(addr, 8, 2|(port>>8)<<16|(port&0xff)<<24|m.addressOf(place)<<32) // family 2, port, address
	m.write(addr+8, 8, 0)
	m.write(lenAddr, 4, 16)
}

// netCall answers the system calls about sockets.
func (m *Machine) netCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	s := m.sock(a0)
	switch m.X[17] {
	case 198: // socket(family, kind, protocol): of IPv4, or with a name
		const inet, stream, datagram = 2, 1, 2
		switch {
		case a0 == familyLocal && a1&0xf == stream:
			return m.addSocket(&socket{waits: a1&nonBlocking == 0, local: true, place: m.self().place}, a1), true
		case a0 == inet && a1&0xf == datagram: // the C library asks with one whether there is IPv4
			return m.addSocket(&socket{kind: sockDatagram, waits: a1&nonBlocking == 0}, a1), true
		case a0 != inet || a1&0xf != stream:
			return failed(eAFNOSUPPORT), true
		}
		return m.addSocket(&socket{waits: a1&nonBlocking == 0, place: m.self().place}, a1), true
	case 20: // epoll_create1
		return m.addSocket(&socket{kind: sockPoller}, a0), true
	case 19: // eventfd2(number, flags)
		if a1&1 != 0 { // one that is taken by ones (EFD_SEMAPHORE): not there
			return failed(eINVAL), true
		}
		return m.addSocket(&socket{kind: sockEvent, pos: a0 & 0xffffffff, waits: a1&nonBlocking == 0}, a1), true
	case 74: // signalfd4(number or -1, signals, size, flags)
		if a2 != 8 || !inMemory(a1, 8) {
			return failed(eINVAL), true
		}
		which, _ := m.read(a1, 8)
		which &^= bit(sigKILL) | bit(19)
		if int32(a0) == -1 {
			m.signalfds = true
			return m.addSocket(&socket{kind: sockSignals, signals: which, waits: m.X[13]&nonBlocking == 0}, m.X[13]), true
		}
		if s == nil || s.kind != sockSignals {
			return failed(eINVAL), true
		}
		s.signals = which
		m.happened(s)
		return a0, true
	case 59, 199: // pipe2(two numbers, flags), socketpair(family, kind, protocol, two numbers)
		const local, stream = 1, 1
		at, flags, kinds := a0, a1, [2]uint64{sockPipe, sockPipeEnd}
		if m.X[17] == 199 {
			if a0 != local || a1&0xf != stream {
				return failed(eAFNOSUPPORT), true
			}
			at, kinds = m.X[13], [2]uint64{sockPair, sockPair}
		}
		if !inMemory(at, 8) {
			return failed(eINVAL), true
		}
		one := &socket{kind: kinds[0], waits: flags&nonBlocking == 0}
		two := &socket{kind: kinds[1], waits: one.waits, other: one}
		one.other = two
		r := m.addSocket(one, flags)
		if int64(r) < 0 {
			return r, true
		}
		w := m.addSocket(two, flags)
		if int64(w) < 0 {
			m.close(m.self(), r)
			return w, true
		}
		m.write(at, 4, r)
		m.write(at+4, 4, w)
		return 0, true
	case 200, 201, 203, 204, 205, 208, 209, 210, 202, 242, 206, 207, 21, 22:
		if s == nil && m.file(a0) != nil {
			return failed(eNOTSOCK), true
		}
		if s == nil {
			return failed(eBADF), true
		}
		if s.kind == sockPair && (m.X[17] == 206 || m.X[17] == 207) {
			return m.pipeCall(s, m.X[17] == 207), true
		}
		if s.kind == sockDatagram && (m.X[17] == 206 || m.X[17] == 207) {
			return m.datagram(s), true
		}
	case 211, 212: // sendmsg, recvmsg
		if s == nil || s.kind != sockDatagram {
			return 0, false
		}
		return m.datagram(s), true
	case 63, 64, 25, 29, 80:
		if s == nil {
			return 0, false // not a socket: a file
		}
		if s.kind == sockDatagram && (m.X[17] == 63 || m.X[17] == 64) {
			return m.datagram(s), true
		}
		if s.kind >= sockPoller && (m.X[17] == 63 || m.X[17] == 64) {
			return m.pipeCall(s, m.X[17] == 63), true
		}
	default:
		return 0, false
	}

	switch m.X[17] {
	case 21: // epoll_ctl(poller, operation, fd, event)
		ret = m.pollerWatch(s, a1, a2, m.X[13])
	case 22: // epoll_pwait(poller, events, max, timeout in milliseconds)
		ret = m.pollerWait(s, a1, uint64(max(int32(a2), 0)), int32(m.X[13]))
	case 200: // bind(socket, address, length): any address will do, there is no network
		where, ok := m.read(a1, 4)
		switch {
		case s.kind == sockDatagram:
		case s.local:
			ret = m.bindLocal(s, a1, a2)
		case !ok || a2 < 4:
			ret = failed(eINVAL)
		default:
			ret = m.bind(s, where>>16&0xff<<8|where>>24&0xff)
		}
	case 201: // listen
		if s.kind != sockPlain && s.kind != sockListening {
			return failed(eINVAL), true
		}
		if s.local && s.path == "" {
			return failed(eINVAL), true
		}
		if s.port == 0 && !s.local {
			m.bind(s, 0)
		}
		s.kind = sockListening
	case 203: // connect(socket, address, length): to a port of this computer, or nowhere
		const inet = 2
		where, _ := m.read(a1, 8)
		port := where>>16&0xff<<8 | where>>24&0xff
		place, here := m.placeOf(where >> 32)
		switch {
		case s.kind != sockPlain && s.kind != sockDatagram:
			ret = failed(eISCONN)
		case s.local:
			ret = m.connectLocal(s, a1, a2)
		case a2 < 16 || !inMemory(a1, 16):
			ret = failed(eINVAL)
		case where&0xffff != inet || !here:
			ret = failed(eNETUNREACH)
		case s.kind == sockDatagram: // any port: what is sent tells whether anybody is there
			s.peer = port
		default:
			var found bool
			if ret, found = m.connect(s, place, port); found {
				break
			}
			if place != m.self().place || m.Service == nil || !m.Service.Listens(port) {
				ret = failed(eCONNREFUSED)
				break
			}
			s.kind, s.peer, s.talk = sockDialed, port, m.Service.Dial(port)
			m.happened(s)
		}
	case 204: // getsockname
		if s.local {
			m.localAddress(a1, a2, s.path)
			break
		}
		m.address(a1, a2, s.port, s.place)
	case 205: // getpeername
		switch {
		case s.local && s.kind != sockPair:
			ret = failed(eNOTCONN)
		case s.local:
			m.localAddress(a1, a2, "") // who connects has no name; who listens is not told of here
		default:
			m.address(a1, a2, s.peer, s.from)
		}
	case 210: // shutdown(socket, how)
		if a1 == 0 || a1 == 2 {
			if s.kind == sockPair || s.kind == sockConnection || s.kind == sockDialed { // who reads it gets what is there, and then the end
				s.noMore = true
				m.happened(s)
			}
		}
		if (a1 == 1 || a1 == 2) && (s.kind == sockPair || s.kind == sockConnection) {
			s.shut = true
			if s.other != nil {
				s.other.noMore = true
				m.happened(s.other)
			}
		}
	case 208: // setsockopt(socket, level, name, value, length)
		if v, ok := m.read(m.X[13], 4); a1 == 1 && a2 == reusePort && ok {
			s.shares = v != 0
		}
	case 209: // getsockopt(socket, level, name, value, length): no error, nothing set
		if inMemory(m.X[13], 4) && inMemory(m.X[14], 4) {
			m.write(m.X[13], 4, 0)
			m.write(m.X[14], 4, 4)
		}
	case 202, 242: // accept, accept4(socket, address, length, flags)
		if s.kind != sockListening {
			return failed(eINVAL), true
		}
		c := m.accept(s)
		if c == nil {
			if s.waits {
				m.retry(0)
			}
			return failed(eAGAIN), true
		}
		flags := m.X[13] * b2u(m.X[17] == 242)
		c.waits = flags&nonBlocking == 0
		if ret = m.addSocket(c, flags); int64(ret) < 0 {
			m.waitsAgain(s, c)
			return ret, true
		}
		if c.local {
			m.localAddress(a1, a2, "")
			break
		}
		m.address(a1, a2, c.peer, c.from)
	case 63, 207: // read, recvfrom(socket, buffer, length, ...)
		left := uint64(len(s.in)) - min(s.pos, uint64(len(s.in)))
		switch {
		case s.kind != sockConnection && s.kind != sockDialed:
			ret = failed(eNOTCONN)
		case !inMemory(a1, a2):
			ret = failed(eINVAL)
		case left == 0 && !s.noMore:
			if s.waits {
				m.retry(0)
			}
			ret = failed(eAGAIN)
		default:
			n := min(a2, left)
			m.Load(a1, s.in[min(s.pos, uint64(len(s.in))):][:n])
			s.pos += n
			m.charge(n)
			ret = n
		}
	case 64, 206: // write, sendto(socket, buffer, length, ...)
		switch {
		case s.kind != sockConnection && s.kind != sockDialed:
			ret = failed(eNOTCONN)
		case !inMemory(a1, a2):
			ret = failed(eINVAL)
		case s.shut:
			ret = failed(ePIPE)
		case s.kind == sockDialed && (m.Service == nil || s.noMore):
			ret = failed(ePIPE) // whoever listened is gone, or ended the connection
		case uint64(len(s.out))+a2 > MaxIO: // an answer has a size
			ret = failed(ePIPE)
		default:
			s.out = append(s.out, m.bytes(a1, a2)...)
			m.grew(a2)
			m.charge(a2)
			ret = a2
			if s.kind == sockDialed && !m.answer(s) {
				ret = failed(ePIPE)
			}
		}
	case 25: // fcntl(socket, command, value)
		const getFlags, setFlags = 3, 4
		switch a1 {
		case getFlags:
			ret = 2 // read and write
			if !s.waits {
				ret |= nonBlocking
			}
		case setFlags:
			s.waits = a2&nonBlocking == 0
		default:
			ret = failed(eINVAL)
		}
	case 29: // ioctl(socket, command, address): only FIONBIO
		const fionbio = 0x5421
		if v, ok := m.read(a2, 4); a1 == fionbio && ok {
			s.waits = v == 0
		} else {
			ret = failed(eNOTTY)
		}
	case 80: // fstat
		ret = m.stat(a1, "", nil, false)
		if ret == 0 {
			mode := uint64(0o140777) // a socket
			switch s.kind {
			case sockPipe, sockPipeEnd:
				mode = 0o010600
			case sockInput, sockOutput, sockErrors, sockNull, sockZero, sockRandom: // a device
				mode = 0o020666
			case sockPoller, sockEvent, sockSignals:
				mode = 0o600
			}
			m.write(a1+16, 4, mode)
		}
	}
	return ret, true
}

// tail is what comes from a place on, in memory of its own: cut off, what is
// before it would stay, and nothing tells how much that is.
func tail(b []byte, from uint64) []byte {
	if from == 0 {
		return b
	}
	return append(make([]byte, 0, uint64(len(b))-from), b[from:]...)
}

// answer hands what the program sent on a dialed socket to the Service,
// request by request, and puts the answers where the program reads them.
// It reports false when an answer does not fit.
func (m *Machine) answer(s *socket) bool {
	for len(s.out) > 0 && !s.noMore {
		// The service reads the head of what there is every time.
		m.Cycles += 1000 + min(uint64(len(s.out)), 16<<10)
		m.charge(uint64(len(s.out)))
		held := uint64(0)
		if s.talk != nil {
			held = s.talk.Size()
		}
		reply, used, cost, last := m.Service.Answer(s.peer, s.talk, s.out)
		if used <= 0 || used > len(s.out) {
			return true // not a whole request yet
		}
		if s.talk != nil {
			if now := s.talk.Size(); now > held {
				m.grew(now - held)
			}
		}
		s.out = tail(s.out, uint64(used))
		m.Cycles += cost
		if s.pos > 0 {
			m.charge(s.left())
		}
		s.in = tail(s.in, min(s.pos, uint64(len(s.in))))
		s.pos = 0
		if len(s.in)+len(reply) > MaxIO { // the program does not read: the connection ends after what it has
			s.noMore, s.out, s.talk = true, nil, nil
			m.happened(s)
			return false
		}
		s.in = append(s.in, reply...)
		m.grew(uint64(len(reply)))
		if last {
			s.noMore, s.out, s.talk = true, nil, nil
		}
		m.happened(s)
	}
	return true
}

// ready are the events of poll that are there on a socket now.
func (m *Machine) ready(s *socket) uint64 {
	switch s.kind {
	case sockListening:
		return b2u(len(s.queue) > 0 || m.arriving != nil && m.arriving.port == s.port && s.place == m.arriving.place) * pollIn
	case sockConnection, sockDialed:
		switch {
		case s.noMore:
			return pollIn | pollOut | pollHangs
		case s.pos < uint64(len(s.in)):
			return pollIn | pollOut
		}
		return pollOut
	case sockEvent:
		return pollOut | b2u(s.pos > 0)*pollIn
	case sockPipe:
		return b2u(s.left() > 0)*pollIn | b2u(s.noMore)*pollEnded
	case sockPipeEnd:
		if s.other == nil {
			return pollOut | pollError
		}
		return b2u(s.other.left() <= pipeSize-pipePiece) * pollOut
	case sockPair:
		events := b2u(s.left() > 0 || s.noMore)*pollIn | b2u(s.noMore)*pollHangs
		if s.other == nil {
			return events | pollOut | pollEnded
		}
		return events | b2u(s.other.left() <= pipeSize-pipePiece)*pollOut
	case sockSignals: // those of who asks
		return b2u((m.threads[m.current].pending|m.self().pending)&s.signals != 0) * pollIn
	case sockPoller, sockPlain:
		return 0
	case sockDatagram:
		return pollOut | b2u(len(s.in) > 0)*pollIn
	}
	return pollIn | pollOut // a device never waits
}

// ppoll tells which of a list of sockets and files can be used now, and
// waits until one can. An entry is a number (4 bytes), the events asked for
// and those that are there (2 bytes each).
func (m *Machine) ppoll(list, count, time uint64) uint64 {
	if count > 1024 || !inMemory(list, 8*count) {
		return failed(eINVAL)
	}
	m.Cycles += 2 * count
	var found uint64
	for i := range count {
		at := list + 8*i
		fd, _ := m.read(at, 4)
		asked, _ := m.read(at+4, 2)
		var events uint64
		if s := m.sock(fd); s != nil {
			events = m.ready(s) & (asked | pollError | pollEnded)
		} else if m.file(fd) != nil {
			events = (pollIn | pollOut) & asked // a file is always ready
		} else if int32(fd) >= 0 {
			events = 0x20 // POLLNVAL
		}
		m.write(at+6, 2, events)
		found += b2u(events != 0)
	}
	if found > 0 {
		return found
	}
	if time != 0 {
		sec, _ := m.read(time, 8)
		nsec, _ := m.read(time+8, 8)
		if sec == 0 && nsec == 0 {
			return 0
		}
	}
	m.waitMask(m.X[13])
	m.retry(m.timeout(time))
	return list // the first argument again, for the call that follows
}

// pselect is ppoll with its numbers as bits of three sets: to read, to
// write, and what is out of the ordinary, which nothing ever is.
func (m *Machine) pselect(count, reads, writes, errs, time, mask uint64) uint64 {
	if count > 1024 {
		return failed(eINVAL)
	}
	words := (count + 63) / 64
	m.Cycles += 2 * count
	var found uint64
	var there [2][16]uint64
	for i, set := range []uint64{reads, writes} {
		for w := range words {
			if set == 0 {
				break
			}
			asked, ok := m.read(set+8*w, 8)
			if !ok {
				return failed(eFAULT)
			}
			for asked != 0 {
				fd := 64*w + uint64(bits.TrailingZeros64(asked))
				asked &= asked - 1
				if fd >= count {
					break
				}
				e := m.entry(fd)
				if e.free() {
					return failed(eBADF)
				}
				events := uint64(pollIn | pollOut)
				if e.sock != nil {
					events = m.ready(e.sock)
				}
				if i == 0 && events&(pollIn|pollEnded|pollError) != 0 || i == 1 && events&(pollOut|pollError) != 0 {
					there[i][w] |= 1 << (fd % 64)
					found++
				}
			}
		}
	}
	answer := func() {
		for w := range words {
			for i, set := range []uint64{reads, writes, errs} {
				if set != 0 && i < 2 {
					m.write(set+8*w, 8, there[i][w])
				} else if set != 0 {
					m.write(set+8*w, 8, 0)
				}
			}
		}
	}
	now := false
	if time != 0 {
		sec, _ := m.read(time, 8)
		nsec, _ := m.read(time+8, 8)
		now = sec == 0 && nsec == 0
	}
	t := &m.threads[m.current]
	if found > 0 || now || t.waiting && t.until != 0 && m.now() >= t.until {
		answer()
		return found
	}
	if mask != 0 { // where the mask is, and its size
		mask, _ = m.read(mask, 8)
	}
	m.waitMask(mask)
	m.retry(m.timeout(time))
	return 0
}

// closed is for a socket whose last number was closed.
func (m *Machine) closed(s *socket) {
	if s.kind == sockConnection {
		m.response = s.out
	}
	if s.kind == sockListening { // who waits for a place in its queue waits for nothing
		m.wakeAll()
	}
	for _, c := range s.queue { // nobody will accept them
		m.closed(c)
	}
	s.queue = nil
	if s.watched { // what is closed is watched no more
		_, socks := m.walk()
		for _, p := range socks {
			if p.kind == sockPoller {
				m.Cycles += uint64(len(p.watch))
				p.watch = fit(slices.DeleteFunc(p.watch, func(w watch) bool { return w.sock == s }))
			}
		}
	}
	if other := s.other; other != nil {
		other.other, other.noMore, s.other = nil, true, nil
		m.happened(other)
	}
}

// happened notes that something changed on a socket and wakes the threads
// that wait for any: each looks whether it was for it.
func (m *Machine) happened(s *socket) {
	s.news++
	m.wakeAll()
}

func (m *Machine) wakeAll() { m.wake(anySocket, uint64(len(m.threads))) }

// pollerWatch is epoll_ctl.
func (m *Machine) pollerWatch(p *socket, operation, fd, event uint64) uint64 {
	const add, remove, change = 1, 2, 3
	s := m.sock(fd)
	switch {
	case p.kind != sockPoller || s == p:
		return failed(eINVAL)
	case s == nil && m.file(fd) != nil, s != nil && s.kind >= sockInput:
		return failed(ePERM) // a file or a device: it is always ready
	case s == nil:
		return failed(eBADF)
	case operation != remove && !inMemory(event, 16):
		return failed(eINVAL)
	}
	i := slices.IndexFunc(p.watch, func(w watch) bool { return w.fd == fd && w.sock == s })
	switch {
	case operation == add && i >= 0:
		return failed(eEXIST)
	case operation != add && i < 0:
		return failed(eNOENT)
	case operation == remove:
		p.watch = fit(slices.Delete(p.watch, i, i+1))
		return 0
	case operation != add && operation != change:
		return failed(eINVAL)
	case operation == add:
		if len(p.watch) >= maxWatched {
			return failed(eNFILE)
		}
		i = len(p.watch)
		p.watch = append(p.watch, watch{})
	}
	asked, _ := m.read(event, 4)
	data, _ := m.read(event+8, 8)
	s.watched = true
	p.watch[i] = watch{fd: fd, sock: s, asked: asked, data: data}
	m.wakeAll()
	return 0
}

// pollerWait is epoll_pwait: it tells the events of at most most sockets,
// and waits for the first.
func (m *Machine) pollerWait(p *socket, addr, most uint64, timeout int32) uint64 {
	if p.kind != sockPoller || most == 0 || !inMemory(addr, 16) {
		return failed(eINVAL)
	}
	var count uint64
	for i := range p.watch {
		w := &p.watch[i]
		if w.asked&disarmed != 0 {
			continue
		}
		s := w.sock
		events := m.ready(s) & (w.asked | pollError | pollEnded)
		if events == 0 || w.asked&pollEdge != 0 && w.told == s.news+1 {
			continue
		}
		if count >= most || !inMemory(addr+16*count, 16) {
			break
		}
		m.write(addr+16*count, 8, events)
		m.write(addr+16*count+8, 8, w.data)
		w.told = s.news + 1
		if w.asked&pollOnce != 0 {
			w.asked |= disarmed // until the program asks again
		}
		count++
	}
	m.Cycles += uint64(len(p.watch))
	switch {
	case count > 0 || timeout == 0:
		return count
	case timeout < 0:
		m.retry(0)
	default:
		m.retry(m.now() + uint64(timeout)*1e6)
	}
	return 0
}

// left is how much of what was written to a pipe or a pair was not read yet.
func (s *socket) left() uint64 { return uint64(len(s.in)) - s.pos }

// pipeCall is read and write on what is no connection.
func (m *Machine) pipeCall(s *socket, reads bool) uint64 {
	addr, n := m.X[11], m.X[12]
	if s.kind >= sockInput {
		return m.deviceCall(s, reads, addr, n)
	}
	if !inMemory(addr, n) {
		return failed(eINVAL)
	}
	wait := func() uint64 {
		if t := &m.threads[m.current]; !s.waits && t.moved > 0 { // it waited until somebody changed that
			return t.moved
		}
		if s.waits {
			m.retry(0)
		}
		return failed(eAGAIN)
	}
	switch {
	case s.kind == sockSignals:
		const size = 128 // of what is told about a signal
		if !reads || n < size {
			return failed(eINVAL)
		}
		p, t := m.self(), &m.threads[m.current]
		told := uint64(0)
		for told+size <= n {
			there := (t.pending | p.pending) & s.signals
			if there == 0 {
				break
			}
			signal := uint64(bits.TrailingZeros64(there)) + 1
			if t.pending&bit(signal) != 0 {
				t.pending &^= bit(signal)
			} else {
				p.pending &^= bit(signal)
			}
			for i := uint64(0); i < size; i += 8 {
				m.write(addr+told+i, 8, 0)
			}
			m.write(addr+told, 4, signal)
			told += size
		}
		if told == 0 {
			return wait()
		}
		return told
	case s.kind == sockEvent && n < 8:
		return failed(eINVAL)
	case s.kind == sockEvent && reads:
		if s.pos == 0 {
			return wait()
		}
		m.write(addr, 8, s.pos)
		s.pos = 0
		m.happened(s)
		return 8
	case s.kind == sockEvent:
		v, _ := m.read(addr, 8)
		if v > ^uint64(1)-s.pos {
			return wait()
		}
		s.pos += v
		m.happened(s)
		return 8
	case (s.kind == sockPipe || s.kind == sockPair) && reads:
		if n == 0 {
			return 0
		}
		if s.left() == 0 {
			if s.noMore {
				return 0
			}
			return wait()
		}
		n = min(n, s.left())
		m.Load(addr, s.in[s.pos:][:n])
		m.charge(n)
		if s.pos += n; 2*s.pos >= uint64(len(s.in)) { // what was read goes when it is most of it
			m.charge(s.left())
			s.in, s.pos = tail(s.in, s.pos), 0
		}
		if s.other != nil { // there is room again
			m.happened(s.other)
		}
		return n
	case (s.kind == sockPipeEnd || s.kind == sockPair) && !reads:
		r := s.other
		if r == nil || s.shut {
			if t := &m.threads[m.current]; t.moved > 0 {
				n, t.moved = t.moved, 0
				return n
			}
			if s.kind == sockPipeEnd {
				m.send(m.self(), &m.threads[m.current], sigPIPE)
			}
			return failed(ePIPE)
		}
		// All of it is written, in one piece when it is small: who waits has
		// written a part before, and goes on after it.
		t := &m.threads[m.current]
		addr, n = addr+t.moved, n-min(t.moved, n)
		room := pipeSize - r.left()
		if n > 0 && (room == 0 || n <= pipePiece && room < n && t.moved == 0) {
			return wait()
		}
		part := min(n, room)
		r.in = append(r.in, m.bytes(addr, part)...) // in range: checked above
		m.grew(part)
		m.charge(part)
		m.happened(r)
		t.moved += part
		if part < n && s.waits {
			return wait()
		}
		n, t.moved = t.moved, 0
		return n
	}
	return failed(eBADF)
}

// hashSockets adds the sockets to what Hash covers.
func (m *Machine) hashSockets(state []byte, socks []*socket) []byte {
	place := func(s *socket) uint64 {
		if s == nil {
			return 0
		}
		return s.order
	}
	state = binary.BigEndian.AppendUint64(state, uint64(len(socks)))
	for _, s := range socks {
		for _, v := range []uint64{s.kind, s.news, s.pos, b2u(s.noMore), b2u(s.shut), b2u(s.waits), b2u(s.watched), s.port, s.peer, s.place, s.from, s.signals, b2u(s.shares), b2u(s.local), place(s.other), uint64(len(s.watch)), uint64(len(s.queue))} {
			state = binary.BigEndian.AppendUint64(state, v)
		}
		for _, c := range s.queue {
			state = binary.BigEndian.AppendUint64(state, place(c))
		}
		for _, w := range s.watch {
			for _, v := range []uint64{w.fd, place(w.sock), w.asked, w.data, w.told} {
				state = binary.BigEndian.AppendUint64(state, v)
			}
		}
		for _, b := range [][]byte{s.in, s.out, []byte(s.path)} {
			sum := sha256.Sum256(b)
			state = append(state, sum[:]...)
		}
		if s.talk != nil {
			sum := s.talk.Hash()
			state = append(state, sum[:]...)
		}
	}
	state = binary.BigEndian.AppendUint64(state, place(m.arriving))
	state = binary.BigEndian.AppendUint64(state, m.dialed)
	state = binary.BigEndian.AppendUint64(state, m.epoch)
	sum := sha256.Sum256(m.response)
	return append(state, sum[:]...)
}
