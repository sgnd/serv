package rv

import (
	"math/bits"
	"slices"
)

// Signals of a program in Linux mode. They come from the program itself:
// one process sends them to another, and one that ends sends SIGCHLD to who
// started it. Nothing outside the machine sends any.

const (
	signals = 64

	sigKILL = 9
	sigPIPE = 13
	sigALRM = 14
	sigCHLD = 17

	byDefault = 0 // a handler: what Linux does when the program says nothing
	ignored   = 1

	// Signals that do nothing unless the program asks for them: CHLD, CONT,
	// URG and WINCH, and those that would stop a process until another one
	// comes, which is not there.
	harmless = 1<<(17-1) | 1<<(18-1) | 1<<(19-1) | 1<<(20-1) | 1<<(21-1) | 1<<(22-1) | 1<<(23-1) | 1<<(28-1)

	// returnAt is where the machine puts the two instructions a handler
	// returns to: they make the system call rt_sigreturn.
	returnAt = kernelBase + 256

	frameSize = 128 + 704 // what is put on the stack for a handler
	frameInfo = 0
	frameMask = 128 + 40  // in the context, which begins at 128
	frameRegs = 128 + 176 // the program counter, then registers 1 to 31
	frameFree = frameRegs + 256
)

// action is what a process does when a signal comes.
type action struct {
	handler uint64
	flags   uint64
	mask    uint64 // signals that wait while the handler runs
}

const (
	notKept      = 0x2        // SA_NOCLDWAIT: nobody waits for what ends
	onOtherStack = 0x08000000 // SA_ONSTACK
	again        = 0x10000000 // SA_RESTART
	notBlocked   = 0x40000000 // SA_NODEFER
	onlyOnce     = 0x80000000 // SA_RESETHAND
)

func bit(signal uint64) uint64 { return 1 << (signal - 1) }

// send sends a signal to a process, or to one thread of it.
func (m *Machine) send(p *process, t *thread, signal uint64) {
	if p.ended {
		return
	}
	if signal == sigKILL {
		m.end(p, sigKILL)
		return
	}
	if m.drops(p, t, signal) {
		return
	}
	if t != nil {
		t.pending |= bit(signal)
	} else {
		p.pending |= bit(signal)
	}
	if m.signalfds {
		_, socks := m.walk()
		for _, s := range socks {
			if s.kind == sockSignals && s.signals&bit(signal) != 0 {
				s.news++
			}
		}
	}
	m.resched = true // whoever takes it does so when it gets its turn
	m.wakeAll()
}

// drops reports whether a signal is gone as soon as it is sent: it does
// nothing, and nobody holds it back to read it.
func (m *Machine) drops(p *process, t *thread, signal uint64) bool {
	if t == nil {
		t = &m.threads[p.id-1]
	}
	return p.ignores(signal) && t.mask&bit(signal) == 0
}

// ignores reports whether nothing happens when a signal comes.
func (p *process) ignores(signal uint64) bool {
	a := p.actions[signal]
	return a.handler == ignored || a.handler == byDefault && harmless&bit(signal) != 0
}

// comes tells the first signal that is there for a thread to take, or 0.
// One that does nothing does not count.
func (m *Machine) comes(t *thread) uint64 {
	p := m.owner(t)
	for there := (t.pending | p.pending) &^ t.mask; there != 0; there &= there - 1 {
		signal := uint64(bits.TrailingZeros64(there)) + 1
		if !p.ignores(signal) {
			return signal
		}
	}
	return 0
}

// interrupt wakes a thread for a signal: the call it sleeps in is made
// again later when the program asked for that, and fails if not.
func (m *Machine) interrupt(t *thread) {
	t.blocked, t.futex, t.deadline = false, 0, 0
	a := m.owner(t).actions[m.comes(t)]
	moved := t.moved
	t.tried, t.moved = false, 0
	if t.again {
		t.waiting = false
		if moved > 0 { // a part was written: that is the answer
			t.pc, t.x[10], t.again = t.pc+4, moved, false
			return
		}
		switch t.x[17] {
		case 22, 72, 73, 133, 137: // a wait for several things, or for a signal, always ends
		default:
			if a.flags&again != 0 {
				return
			}
		}
		t.pc += 4
		t.again = false
	}
	t.x[10] = failed(eINTR)
}

// take has the running thread take the signals that are there. It reports
// false when one ended its process.
func (m *Machine) take() bool {
	p, t := m.self(), &m.threads[m.current]
	for {
		there := (t.pending | p.pending) &^ t.mask
		if there == 0 {
			return true
		}
		signal := uint64(bits.TrailingZeros64(there)) + 1
		if t.pending&bit(signal) != 0 {
			t.pending &^= bit(signal)
		} else {
			p.pending &^= bit(signal)
		}
		a := p.actions[signal]
		switch {
		case a.handler == ignored || a.handler == byDefault && harmless&bit(signal) != 0:
			continue
		case a.handler == byDefault:
			m.end(p, signal)
			return false
		}
		at := m.X[2]
		if a.flags&onOtherStack != 0 && t.stackSize != 0 && at-t.stack > t.stackSize {
			at = t.stack + t.stackSize
		}
		at = (at - frameSize) &^ 15
		if !inMemory(at, frameSize) {
			m.end(p, 11)
			return false
		}
		m.Cycles += 200
		for i := uint64(0); i < frameSize; i += 8 {
			m.write(at+i, 8, 0)
		}
		mask := t.mask
		if t.masked {
			mask, t.masked = t.before, false
		}
		m.write(at+frameInfo, 4, signal)
		m.write(at+128+16, 8, t.stack)
		m.write(at+128+24, 4, b2u(t.stackSize == 0)*2)
		m.write(at+128+32, 8, t.stackSize)
		m.write(at+frameMask, 8, mask)
		m.write(at+frameRegs, 8, m.PC)
		for i := uint64(1); i < 32; i++ {
			m.write(at+frameRegs+8*i, 8, m.X[i])
		}
		for i := range uint64(32) {
			m.write(at+frameFree+8*i, 8, m.F[i])
		}
		m.write(at+frameFree+256, 4, m.FCSR)
		m.write(returnAt, 8, 0x0000007308b00893) // li a7, 139; ecall
		t.mask |= a.mask
		if a.flags&notBlocked == 0 {
			t.mask |= bit(signal)
		}
		if a.flags&onlyOnce != 0 {
			p.actions[signal].handler = byDefault
		}
		m.X[1], m.X[2] = returnAt, at
		m.X[10], m.X[11], m.X[12] = signal, at+frameInfo, at+128
		m.PC = a.handler
	}
}

// back is rt_sigreturn: the thread goes on where the signal found it.
func (m *Machine) back() {
	at, t := m.X[2], &m.threads[m.current]
	if !inMemory(at, frameSize) {
		m.end(m.self(), 11)
		return
	}
	m.Cycles += 100
	t.mask, _ = m.read(at+frameMask, 8)
	m.PC, _ = m.read(at+frameRegs, 8)
	for i := uint64(1); i < 32; i++ {
		m.X[i], _ = m.read(at+frameRegs+8*i, 8)
	}
	for i := range uint64(32) {
		m.F[i], _ = m.read(at+frameFree+8*i, 8)
	}
	m.FCSR, _ = m.read(at+frameFree+256, 4)
	m.FCSR &= 0xff
	m.resched = true // a signal that waited can come now
}

// ring sends the alarms whose time has come, and tells the next one that
// changes something, or 0. One whose signal is dropped, or is there already,
// wakes nobody: the clock does not stop for it, and one that comes again and
// again does not keep a machine going in which everybody sleeps.
func (m *Machine) ring() (next uint64) {
	if !m.alarms {
		return 0
	}
	m.alarms = false
	for _, p := range m.processes {
		if p.alarm == 0 || p.ended {
			continue
		}
		if now := m.now(); now >= p.alarm {
			p.alarm = b2u(p.every > 0) * (now + p.every)
			m.send(p, nil, sigALRM)
		}
		if p.alarm != 0 {
			m.alarms = true
			if (next == 0 || p.alarm < next) && p.pending&bit(sigALRM) == 0 && !m.drops(p, nil, sigALRM) {
				next = p.alarm
			}
		}
	}
	m.resched = false // the turn is given out right after this
	return next
}

// waitMask has the running thread let through other signals while it
// waits; the mask at addr is the one for the wait.
func (m *Machine) waitMask(addr uint64) {
	t := &m.threads[m.current]
	if mask, ok := m.read(addr, 8); ok && addr != 0 && !t.masked {
		t.before, t.masked, t.mask = t.mask, true, mask
	}
}

// unmask ends waitMask, when the wait is over.
func (t *thread) unmask() {
	if t.masked {
		t.mask, t.masked = t.before, false
	}
}

// signalCall answers the system calls about signals.
func (m *Machine) signalCall() (ret uint64, handled bool) {
	a0, a1, a2 := m.X[10], m.X[11], m.X[12]
	p, t := m.self(), &m.threads[m.current]
	switch m.X[17] {
	case 102, 103: // getitimer(which, answer), setitimer(which, new, old): the one of the wall clock
		old := a1
		if m.X[17] == 103 {
			old = a2
		}
		switch {
		case a0 != 0 || m.X[17] == 103 && a1 == 0:
			return failed(eINVAL), true
		case old != 0 && !inMemory(old, 32), m.X[17] == 103 && !inMemory(a1, 32):
			return failed(eFAULT), true
		}
		left := uint64(0)
		if p.alarm != 0 {
			left = max(p.alarm, m.now()+1000) - m.now()
		}
		var set [4]uint64
		if m.X[17] == 103 {
			for i := range set {
				set[i], _ = m.read(a1+8*uint64(i), 8)
			}
			if set[0] > 1<<32 || set[2] > 1<<32 || set[1] >= 1e6 || set[3] >= 1e6 {
				return failed(eINVAL), true
			}
		}
		if old != 0 {
			for i, v := range [4]uint64{p.every / 1e9, p.every % 1e9 / 1000, left / 1e9, left % 1e9 / 1000} {
				m.write(old+8*uint64(i), 8, v)
			}
		}
		if m.X[17] == 103 {
			p.every, p.alarm = set[0]*1e9+set[1]*1000, 0
			if in := set[2]*1e9 + set[3]*1000; in > 0 {
				p.alarm, m.alarms = m.now()+in, true
			}
		}
		return 0, true
	case 134: // rt_sigaction(signal, new, old): handler, flags and mask
		if a0 == 0 || a0 > signals || a1 != 0 && (a0 == sigKILL || a0 == 19) {
			return failed(eINVAL), true
		}
		if a1 != 0 && !inMemory(a1, 24) || a2 != 0 && !inMemory(a2, 24) {
			return failed(eFAULT), true
		}
		was := p.actions[a0]
		if a1 != 0 {
			a := &p.actions[a0]
			a.handler, _ = m.read(a1, 8)
			a.flags, _ = m.read(a1+8, 8)
			a.mask, _ = m.read(a1+16, 8)
			if p.ignores(a0) { // also what waits already
				m.Cycles += uint64(len(m.threads)) / 4
				p.pending &^= bit(a0)
				for i := range m.threads {
					if o := &m.threads[i]; m.owner(o) == p {
						o.pending &^= bit(a0)
					}
				}
			}
		}
		if a2 != 0 {
			m.write(a2, 8, was.handler)
			m.write(a2+8, 8, was.flags)
			m.write(a2+16, 8, was.mask)
		}
	case 135: // rt_sigprocmask(how, new, old)
		was := t.mask
		if a1 != 0 {
			set, ok := m.read(a1, 8)
			if !ok {
				return failed(eFAULT), true
			}
			switch a0 {
			case 0:
				t.mask |= set
			case 1:
				t.mask &^= set
			case 2:
				t.mask = set
			default:
				return failed(eINVAL), true
			}
			t.mask &^= bit(sigKILL)
			for there := (t.pending | p.pending) &^ t.mask; there != 0; there &= there - 1 {
				if signal := uint64(bits.TrailingZeros64(there)) + 1; p.ignores(signal) { // let through, and nothing happens
					t.pending &^= bit(signal)
					p.pending &^= bit(signal)
				}
			}
			m.resched = m.resched || m.comes(t) != 0
		}
		if a2 != 0 {
			m.write(a2, 8, was)
		}
	case 136: // rt_sigpending(answer)
		m.write(a0, 8, (t.pending|p.pending)&t.mask)
	case 132: // sigaltstack(new, old): address, flags, size
		const off = 2
		if a1 != 0 {
			m.write(a1, 8, t.stack)
			m.write(a1+8, 8, b2u(t.stackSize == 0)*off)
			m.write(a1+16, 8, t.stackSize)
		}
		if a0 != 0 {
			flags, _ := m.read(a0+8, 4)
			t.stack, _ = m.read(a0, 8)
			t.stackSize, _ = m.read(a0+16, 8)
			if flags&off != 0 {
				t.stack, t.stackSize = 0, 0
			}
		}
	case 133: // rt_sigsuspend(mask): until a signal comes
		m.waitMask(a0)
		m.retry(0)
	case 137: // rt_sigtimedwait(set, answer, time)
		set, _ := m.read(a0, 8)
		there := (t.pending | p.pending) & set
		if there == 0 {
			if m.threads[m.current].waiting || a2 == 0 {
				m.retry(0)
				break
			}
			deadline := m.timeout(a2)
			if sec, _ := m.read(a2, 8); sec == 0 {
				if nsec, _ := m.read(a2+8, 8); nsec == 0 {
					return failed(eAGAIN), true
				}
			}
			m.retry(deadline)
			break
		}
		signal := uint64(bits.TrailingZeros64(there)) + 1
		t.pending &^= bit(signal)
		p.pending &^= bit(signal)
		if a1 != 0 && inMemory(a1, 128) {
			m.write(a1, 4, signal)
		}
		return signal, true
	case 129, 130, 131: // kill, tkill, tgkill
		signal, to := a1, int64(int32(a0))
		if m.X[17] == 131 {
			signal, to = a2, int64(int32(a1))
		}
		if signal > signals {
			return failed(eINVAL), true
		}
		m.Cycles += uint64(len(m.processes))
		if m.X[17] != 129 { // one thread
			if to <= 0 || to > int64(len(m.threads)) || m.threads[to-1].dead || m.owner(&m.threads[to-1]).place != p.place {
				return failed(eSRCH), true
			}
			if signal != 0 {
				one := &m.threads[to-1]
				m.send(m.owner(one), one, signal)
			}
			break
		}
		group := uint64(-to)
		if to == 0 {
			group = p.group
		}
		found := false
		for _, o := range slices.Clone(m.processes) {
			if o.place != p.place { // of another container
				continue
			}
			if to == 1 && o.main { // what a container was started with is its first process
				to = int64(o.id)
			}
			if to > 0 && o.id != uint64(to) || to <= 0 && to != -1 && o.group != group || to == -1 && (o == p || o.id == 1 || o.main) {
				continue
			}
			found = true
			if signal != 0 && m.Halt == Running {
				m.send(o, nil, signal)
			}
		}
		if !found {
			return failed(eSRCH), true
		}
	default:
		return 0, false
	}
	return ret, true
}
