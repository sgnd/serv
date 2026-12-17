package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"slices"
)

// Sockets of a program in Linux mode, for a program that is a server: it
// listens, and stays in memory between the requests it answers.
//
// There is no network behind them. A program can make a TCP socket, bind
// and listen. It can connect to a port of its own computer (127.0.0.1)
// where the Service of the machine listens, and nowhere else: what it sends
// there is answered at once, by the same rule on every node, so nothing of
// the conversation is outside the machine. When every thread sleeps and no
// connection is open, the machine halts with Waiting. Deliver then hands it
// one connection that already holds a request; the program accepts it,
// reads, writes its answer and closes, and the machine waits again. What it
// wrote is Response.
//
// A socket never blocks a thread: a call that would wait answers EAGAIN,
// and the program is told through its poller when to try again. That is
// how the Go runtime, Node.js and most servers use sockets.

// Waiting is why a machine in Linux mode halted: the program is a server
// with nothing to do. It is not an end: Deliver starts it again.
const Waiting = 7

const (
	socketBase = 1 << 20 // file numbers of sockets start here
	maxSockets = 64

	eAFNOSUPPORT = 97
	eNETUNREACH  = 101
	eNOTCONN     = 107
	eISCONN      = 106
	eCONNREFUSED = 111
	ePIPE        = 32
	eNFILE       = 23

	pollIn    = 0x1
	pollOut   = 0x4
	pollHangs = 0x2000 // the other side will send no more
)

// nonBlocking is the flag of a file or a socket that does not wait.
const nonBlocking = 0x800

const (
	sockPlain = iota
	sockListening
	sockConnection // a connection to the program, with a request
	sockDialed     // a connection the program made, to a Service
)

// Service is what listens on ports of the program's own computer. It has
// no memory of a connection: an answer depends on what was sent and on
// what is stored, nothing else, so a machine with open connections can be
// copied and hashed.
type Service interface {
	// Listens reports whether a program can connect to port.
	Listens(port uint64) bool
	// Answer is given everything the program sent and that was not
	// answered yet. It returns how many bytes of it make one request
	// (0: not all of it is there yet), the answer, what the work costs in
	// steps, and whether the service ends the connection after the answer.
	Answer(port uint64, sent []byte) (answer []byte, used int, cost uint64, last bool)
}

type socket struct {
	kind   uint64
	polled bool   // the poller watches it
	data   uint64 // what the program wants back with its events
	events uint64 // events the poller has not told yet
	in     []byte // the request
	pos    uint64 // bytes of it the program has read
	out    []byte // the answer so far
	noMore bool   // the program was told that nothing follows the request
	waits  bool   // a call that finds nothing waits for it, as sockets do unless told not to
	port   uint64 // of a dialed socket: where it is connected to
}

type network struct {
	socks    []*socket // by file number, from socketBase; nil is a free number
	arriving *socket   // the connection Deliver made, until the program accepts it
	response []byte    // what the program wrote to the last connection it closed
}

// Clone returns a machine that goes on from here on its own.
func (m *Machine) Clone() *Machine {
	c := *m
	c.threads = slices.Clone(m.threads)
	c.errors = slices.Clone(m.errors)
	clear(c.near[:]) // they are the pages of m
	c.pages = make(map[uint64]*[PageSize]byte, len(m.pages))
	for number, page := range m.pages {
		copied := *page
		c.pages[number] = &copied
	}
	c.files = make([]*openFile, len(m.files))
	for i, f := range m.files {
		if f != nil {
			copied := *f
			if f.write { // else nothing changes it
				copied.data = slices.Clone(f.data)
			}
			c.files[i] = &copied
		}
	}
	if m.net != nil {
		n := &network{response: slices.Clone(m.net.response), socks: make([]*socket, len(m.net.socks))}
		copySocket := func(s *socket) *socket {
			if s == nil {
				return nil
			}
			copied := *s
			copied.in, copied.out = slices.Clone(s.in), slices.Clone(s.out)
			return &copied
		}
		for i, s := range m.net.socks {
			n.socks[i] = copySocket(s)
		}
		n.arriving = copySocket(m.net.arriving)
		c.net = n
	}
	return &c
}

// Deliver hands a waiting server one connection that holds request, and
// sets the program's wall clock to wall (seconds). It reports whether the
// machine was waiting.
func (m *Machine) Deliver(request []byte, wall uint64) bool {
	if m.Halt != Waiting || m.net == nil || len(request) > MaxIO {
		return false
	}
	m.net.response = nil
	m.net.arriving = &socket{kind: sockConnection, in: slices.Clone(request)}
	for _, s := range m.net.socks {
		if s != nil && s.kind == sockListening {
			s.events |= pollIn
		}
	}
	// The wall clock is the time of the request. The other clock, which
	// only counts, goes on from where it was.
	m.epoch = 0
	if ns := wall * 1e9; wall < 1<<32 && ns > m.now() {
		m.epoch = ns - m.now()
	}
	m.wake(kEventSet, uint64(len(m.threads)))
	m.Halt = Running
	m.schedule()
	return true
}

// Pages is the number of pages of memory the machine has.
func (m *Machine) Pages() int { return len(m.pages) }

// Response is what the program wrote to the last connection it closed.
func (m *Machine) Response() []byte {
	if m.net == nil {
		return nil
	}
	return slices.Clone(m.net.response)
}

// KeepFiles hands the files the program has open and changed to Files, as
// closing them would. A server does this after every request.
func (m *Machine) KeepFiles() { m.flushAll() }

// sock returns the socket with a file number.
func (m *Machine) sock(fd uint64) *socket {
	if m.net == nil || fd < socketBase || fd-socketBase >= uint64(len(m.net.socks)) {
		return nil
	}
	return m.net.socks[fd-socketBase]
}

// rest reports what a machine with nothing to run does about its sockets:
// wait for a request (true, and the machine halts), tell the program that
// its request has ended (true, a thread may run now), or nothing (false).
func (m *Machine) rest() bool {
	if m.net == nil {
		return false
	}
	listening, open := false, (*socket)(nil)
	for _, s := range m.net.socks {
		if s == nil {
			continue
		}
		listening = listening || s.kind == sockListening
		if s.kind == sockConnection && open == nil {
			open = s
		}
	}
	switch {
	case listening && open == nil && m.net.arriving == nil:
		m.Halt = Waiting
		return true
	case open != nil && !open.noMore:
		// The program sleeps with a connection open: it waits for more of
		// a request that has no more. It is told so, as a client does that
		// has sent everything.
		open.noMore = true
		open.events |= pollIn | pollHangs
		m.wake(kEventSet, uint64(len(m.threads)))
		return true
	}
	return false
}

// address writes the address every socket has: 127.0.0.1 and a port.
func (m *Machine) address(addr, lenAddr, port uint64) {
	if addr == 0 || !inMemory(addr, 16) || !inMemory(lenAddr, 4) {
		return
	}
	if room, _ := m.read(lenAddr, 4); room < 16 { // the caller's room: it is told how much there would be
		m.write(lenAddr, 4, 16)
		return
	}
	m.write(addr, 8, 2|(port>>8)<<16|(port&0xff)<<24|127<<32|1<<56) // family 2, port, 127.0.0.1
	m.write(addr+8, 8, 0)
	m.write(lenAddr, 4, 16)
}

// netCall answers the system calls about sockets.
func (m *Machine) netCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	s := m.sock(a0)
	switch m.X[17] {
	case 198: // socket(family, kind, protocol): TCP over IPv4 only
		const inet, stream = 2, 1
		if a0 != inet || a1&0xf != stream {
			return failed(eAFNOSUPPORT), true
		}
		if m.net == nil {
			m.net = &network{}
		}
		slot := slices.Index(m.net.socks, nil)
		if slot < 0 {
			if len(m.net.socks) >= maxSockets {
				return failed(eNFILE), true
			}
			slot = len(m.net.socks)
			m.net.socks = append(m.net.socks, nil)
		}
		m.net.socks[slot] = &socket{waits: a1&nonBlocking == 0}
		return socketBase + uint64(slot), true
	case 200, 201, 203, 204, 205, 208, 209, 210, 202, 242, 206, 207:
		if s == nil {
			return failed(eBADF), true
		}
	case 63, 64, 57, 25, 29, 80:
		if s == nil {
			return 0, false // not a socket: a file, or the standard three
		}
	case 21: // epoll_ctl(poller, operation, fd, event)
		s = m.sock(a2)
		if s == nil {
			return 0, false // the event file
		}
		const add, remove, change = 1, 2, 3
		switch a1 {
		case remove:
			s.polled = false
		case add, change:
			if !inMemory(m.X[13], 16) {
				return failed(eINVAL), true
			}
			s.polled = true
			s.data, _ = m.read(m.X[13]+8, 8)
			switch {
			case s.kind == sockListening && m.net.arriving != nil:
				s.events |= pollIn
			case s.kind == sockConnection || s.kind == sockDialed:
				s.events |= pollOut
				if s.pos < uint64(len(s.in)) || s.noMore {
					s.events |= pollIn
				}
			}
			if s.events != 0 {
				m.wake(kEventSet, uint64(len(m.threads)))
			}
		default:
			return failed(eINVAL), true
		}
		return 0, true
	default:
		return 0, false
	}

	switch m.X[17] {
	case 200: // bind: any address will do, there is no network
	case 201: // listen
		s.kind = sockListening
	case 203: // connect(socket, address, length): to a port of this computer, or nowhere
		const inet, local = 2, 127 | 1<<24 // 127.0.0.1 as its four bytes
		where, _ := m.read(a1, 8)
		port := where>>16&0xff<<8 | where>>24&0xff
		switch {
		case s.kind != sockPlain:
			ret = failed(eISCONN)
		case a2 < 16 || !inMemory(a1, 16):
			ret = failed(eINVAL)
		case where&0xffff != inet || where>>32 != local:
			ret = failed(eNETUNREACH)
		case m.Service == nil || !m.Service.Listens(port):
			ret = failed(eCONNREFUSED)
		default:
			s.kind, s.port = sockDialed, port
			if s.polled {
				s.events |= pollOut
				m.wake(kEventSet, uint64(len(m.threads)))
			}
		}
	case 204: // getsockname
		m.address(a1, a2, 8080+b2u(s.kind == sockDialed)) // a connection out leaves from another port
	case 205: // getpeername
		m.address(a1, a2, max(s.port, 1))
	case 208, 210: // setsockopt, shutdown
	case 209: // getsockopt(socket, level, name, value, length): no error, nothing set
		if inMemory(m.X[13], 4) && inMemory(m.X[14], 4) {
			m.write(m.X[13], 4, 0)
			m.write(m.X[14], 4, 4)
		}
	case 202, 242: // accept, accept4(socket, address, length, flags)
		if s.kind != sockListening {
			return failed(eINVAL), true
		}
		c := m.net.arriving
		if c == nil {
			if s.waits {
				m.retry(0)
			}
			return failed(eAGAIN), true
		}
		c.waits = m.X[17] == 202 || m.X[13]&nonBlocking == 0
		slot := slices.Index(m.net.socks, nil)
		if slot < 0 {
			if len(m.net.socks) >= maxSockets {
				return failed(eNFILE), true
			}
			slot = len(m.net.socks)
			m.net.socks = append(m.net.socks, nil)
		}
		m.net.socks[slot], m.net.arriving = c, nil
		m.address(a1, a2, 1)
		ret = socketBase + uint64(slot)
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
			for i := range n {
				m.write(a1+i, 1, uint64(s.in[s.pos+i]))
			}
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
		case s.kind == sockDialed && (m.Service == nil || s.noMore):
			ret = failed(ePIPE) // whoever listened is gone, or ended the connection
		case uint64(len(s.out))+a2 > MaxIO: // an answer has a size
			ret = failed(ePIPE)
		default:
			for i := range a2 {
				b, _ := m.read(a1+i, 1)
				s.out = append(s.out, byte(b))
			}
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
		}
	case 29: // ioctl(socket, command, address): only FIONBIO
		const fionbio = 0x5421
		if v, ok := m.read(a2, 4); a1 == fionbio && ok {
			s.waits = v == 0
		} else {
			ret = failed(eNOTTY)
		}
	case 80: // fstat
		ret = m.stat(a1, "", 0, false)
		if ret == 0 {
			m.write(a1+16, 4, 0o140777)
		}
	case 57: // close
		if s.kind == sockConnection {
			m.net.response = s.out
		}
		m.net.socks[a0-socketBase] = nil
	}
	return ret, true
}

// answer hands what the program sent on a dialed socket to the Service,
// request by request, and puts the answers where the program reads them.
// It reports false when an answer does not fit.
func (m *Machine) answer(s *socket) bool {
	for len(s.out) > 0 && !s.noMore {
		m.charge(uint64(len(s.out))) // the service reads all of it, every time
		reply, used, cost, last := m.Service.Answer(s.port, s.out)
		if used <= 0 || used > len(s.out) {
			return true // not a whole request yet
		}
		s.out = s.out[used:]
		m.Cycles += cost
		s.in = s.in[min(s.pos, uint64(len(s.in))):]
		s.pos = 0
		if len(s.in)+len(reply) > MaxIO { // the program does not read: the connection ends after what it has
			s.noMore, s.out = true, nil
			s.events |= pollIn | pollHangs
			m.wake(kEventSet, uint64(len(m.threads)))
			return false
		}
		s.in = append(s.in, reply...)
		s.events |= pollIn
		if last {
			s.noMore, s.out = true, nil
			s.events |= pollHangs
		}
		m.wake(kEventSet, uint64(len(m.threads)))
	}
	return true
}

// ready are the events of poll that are there on a socket now.
func (m *Machine) ready(s *socket) uint64 {
	switch s.kind {
	case sockListening:
		if m.net.arriving != nil {
			return pollIn
		}
	case sockConnection, sockDialed:
		if s.pos < uint64(len(s.in)) || s.noMore {
			return pollIn | pollOut
		}
		return pollOut
	}
	return 0
}

// ppoll tells which of a list of sockets and files can be used now, and
// waits until one can. An entry is a number (4 bytes), the events asked for
// and those that are there (2 bytes each).
func (m *Machine) ppoll(list, count, time uint64) uint64 {
	if count > 1024 || !inMemory(list, 8*count) {
		return failed(eINVAL)
	}
	var found uint64
	for i := range count {
		at := list + 8*i
		fd, _ := m.read(at, 4)
		asked, _ := m.read(at+4, 2)
		var events uint64
		if s := m.sock(fd); s != nil {
			events = m.ready(s) & asked
		} else if fd < firstFile && fd != fdPoller && fd != fdEvent || m.file(fd) != nil {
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
	m.retry(m.timeout(time))
	return list // the first argument again, for the call that follows
}

// pollSockets writes the events of sockets the poller has not told yet, at
// most max of them, and returns how many.
func (m *Machine) pollSockets(addr, max uint64) uint64 {
	if m.net == nil {
		return 0
	}
	var count uint64
	for _, s := range m.net.socks {
		if s == nil || !s.polled || s.events == 0 || count >= max || !inMemory(addr+16*count, 16) {
			continue
		}
		m.write(addr+16*count, 8, s.events)
		m.write(addr+16*count+8, 8, s.data)
		s.events = 0
		count++
	}
	return count
}

// hashNet adds the sockets to what Hash covers.
func (m *Machine) hashNet(state []byte) []byte {
	state = binary.BigEndian.AppendUint64(state, m.epoch)
	if m.net == nil {
		return state
	}
	one := func(s *socket) {
		if s == nil {
			state = append(state, 0)
			return
		}
		state = append(state, 1)
		for _, v := range []uint64{s.kind, b2u(s.polled), s.data, s.events, s.pos, b2u(s.noMore), b2u(s.waits), s.port} {
			state = binary.BigEndian.AppendUint64(state, v)
		}
		for _, b := range [][]byte{s.in, s.out} {
			sum := sha256.Sum256(b)
			state = append(state, sum[:]...)
		}
	}
	state = binary.BigEndian.AppendUint64(state, uint64(len(m.net.socks)))
	for _, s := range m.net.socks {
		one(s)
	}
	one(m.net.arriving)
	sum := sha256.Sum256(m.net.response)
	return append(state, sum[:]...)
}
