package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"maps"
	"math"
	"slices"
)

// Processes of a program in Linux mode: a program starts others, waits for
// them, and talks with them over pipes, as a shell does.
//
// The threads of all processes are in one list, and take turns in its
// order. A process is named by the number of its first thread. The machine
// holds the memory and the folder of the process whose turn it is; those of
// the others are in their process. The first process is the program itself:
// when it ends, the machine does.

const (
	maxProcesses = 64
	maxThreads   = 1024
	// forkSteps is what a page of memory costs when a process is copied. A
	// page that one of them writes to later is paid for then.
	forkSteps = 16

	eSRCH  = 3
	eINTR  = 4
	eCHILD = 10
)

// process is one program that runs, or one that ended and was not waited for.
type process struct {
	id      uint64
	parent  *process // nil: nobody waits for it
	group   uint64
	memory  *memory
	folder  string   // where it is, while it is not its turn; as it calls it
	root    string   // the folder in Files its names are below; see containers.go
	place   uint64   // of its container, from 1; 0: there is only one
	main    bool     // its container was started with it, and ends with it
	after   []uint64 // the containers that have to end well before it starts
	ready   []uint64 // places of those that have to listen, and have nothing more to do, before it starts
	numbers []number // of its files and sockets
	runs    string   // the file of its program, as it calls it; empty when that is not known
	user    uint64   // who it says it is; everyone may do everything
	team    uint64   // the group of users
	holds   int      // the thread, plus one, that sleeps until this process has memory of its own

	ended  bool
	status uint64 // how it ended, as wait tells it

	actions [signals + 1]action // what it does when a signal comes
	pending uint64              // signals that came and were not taken yet

	orphan       uint64 // the signal it wants when its parent ends; 0: none
	alarm, every uint64 // when SIGALRM comes, 0 for never, and again after how long
}

// memory is that of a process while it is not its turn. A process that was
// started with vfork has the memory of its parent until it starts a program.
type memory struct {
	pages map[uint64]*page
	mine  map[uint64]bool
	lent  map[uint64]bool

	common []holding // the pieces of shared memory it has; see common.go
}

// self is the process whose turn it is.
func (m *Machine) self() *process {
	if m.process == nil {
		p := &process{id: 1, group: 1, memory: &memory{}}
		for _, kind := range []uint64{sockInput, sockOutput, sockErrors} {
			p.numbers = append(p.numbers, number{sock: &socket{kind: kind, waits: true, refs: 1}})
		}
		m.process, m.processes = p, []*process{p}
		if len(m.threads) > 0 && m.threads[0].process == nil {
			m.threads[0].process = p // its number stays taken
		}
	}
	return m.process
}

// first is the process that was there from the start.
func (m *Machine) first() *process {
	m.self()
	return m.processes[0]
}

// owner is the process a thread belongs to.
func (m *Machine) owner(t *thread) *process {
	if t.process == nil {
		return m.first()
	}
	return t.process
}

// turn gives p its turn: the machine holds its memory from now on.
func (m *Machine) turn(p *process) {
	was := m.self()
	if p == was {
		return
	}
	was.folder, m.Folder = m.Folder, p.folder
	m.process = p
	if p.memory == was.memory {
		return
	}
	was.memory.pages, was.memory.mine, was.memory.lent = m.pages, m.mine, m.lent
	m.others += len(m.pages) - len(p.memory.pages)
	m.pages, m.mine, m.lent = p.memory.pages, p.memory.mine, p.memory.lent
	clear(m.near[:])
	m.reserved = 0
}

// leave takes the memory of a process away from it: another that has the
// same goes on with it.
func (m *Machine) leave(p *process) {
	shared := slices.ContainsFunc(m.processes, func(o *process) bool { return o != p && o.memory == p.memory })
	if p == m.process {
		p.memory.pages, p.memory.mine, p.memory.lent = m.pages, m.mine, m.lent
		if shared {
			m.others += len(m.pages)
		}
		m.pages, m.mine, m.lent = nil, nil, nil
		clear(m.near[:])
	} else if !shared {
		m.others -= len(p.memory.pages)
	}
	if !shared {
		for len(p.memory.common) > 0 {
			m.gives(p.memory, p.memory.common[0].id, math.MaxUint64)
		}
	}
	p.memory = &memory{}
	if p.holds > 0 {
		t := &m.threads[p.holds-1]
		t.held, t.blocked, p.holds = false, false, 0
	}
}

// unshare notes that a process has a page for itself, or not any more.
func (m *Machine) unshare(n uint64) {
	if m.lent[n] {
		delete(m.lent, n)
		m.saved = max(m.saved-1, 0) // it can be too few: the last to write had the page alone
	}
}

// recount finds out which pages processes share, after one has gone or has
// new memory.
func (m *Machine) recount() {
	shares := len(m.lent) > 0
	for _, p := range m.processes {
		shares = shares || p.memory != m.process.memory && len(p.memory.lent) > 0
	}
	if !shares {
		return
	}
	m.Cycles += 4 * uint64(m.Mapped())
	all := map[*memory]map[uint64]*page{m.process.memory: m.pages}
	for _, p := range m.processes {
		if p.memory != m.process.memory {
			all[p.memory] = p.memory.pages
		}
	}
	private := m.Mapped() - m.commonPages()
	seen := make(map[*page]bool, private-m.saved)
	for _, pages := range all {
		for _, p := range pages {
			seen[p] = true
		}
	}
	m.saved = private - len(seen)
	if m.saved == 0 { // nobody shares any: it is as if nobody ever did
		m.lent = nil
		for _, p := range m.processes {
			p.memory.lent = nil
		}
	}
}

// addThread puts a thread in the list, in the first free place.
func (m *Machine) addThread(t thread) (tid uint64, ok bool) {
	m.self()
	m.Cycles += uint64(len(m.threads)) / 8
	i := slices.IndexFunc(m.threads, func(t thread) bool { return t.dead && t.process == nil })
	if i < 0 {
		if len(m.threads) >= maxThreads {
			return 0, false
		}
		i = len(m.threads)
		m.threads = append(m.threads, thread{})
	}
	m.threads[i] = t
	return uint64(i) + 1, true
}

// dropThread takes a thread away that did not end by itself. A process it
// waited for, after vfork, has nobody to wake any more.
func (m *Machine) dropThread(i int) {
	if m.threads[i].held {
		for _, p := range m.processes {
			if p.holds == i+1 {
				p.holds = 0
			}
		}
	}
	m.threads[i] = thread{dead: true}
}

// freeThread makes the place of a thread free, and the list shorter when it
// was at the end.
func (m *Machine) freeThread(i int) {
	m.threads[i] = thread{dead: true}
	m.freeThreads()
}

func (m *Machine) freeThreads() {
	for n := len(m.threads); n > 1 && n-1 != m.current && m.threads[n-1].dead && m.threads[n-1].process == nil; n-- {
		m.threads = m.threads[:n-1]
	}
}

// clone starts a thread, or a process when the caller does not share what
// threads share.
func (m *Machine) clone(flags, stack, parentTID, tls, childTID uint64) uint64 {
	const (
		sharedMemory  = 0x100
		untilItStarts = 0x4000 // CLONE_VFORK
		setTLS        = 0x80000
		parentSetTID  = 0x100000
		childClearTID = 0x200000
		childSetTID   = 0x1000000
	)
	me, caller := m.self(), m.current
	t := thread{pc: m.PC + 4, x: m.X, f: m.F, fcsr: m.FCSR, process: me, mask: m.threads[caller].mask} // the call is never a short instruction
	t.x[10] = 0
	if stack != 0 {
		t.x[2] = stack
	}
	if flags&setTLS != 0 {
		t.x[4] = tls
	}
	if flags&childClearTID != 0 {
		t.clearTID = childTID
	}
	if flags&sharedMemory != 0 && flags&untilItStarts == 0 { // a thread
		tid, ok := m.addThread(t)
		if !ok {
			return failed(eAGAIN)
		}
		if flags&parentSetTID != 0 {
			m.write(parentTID, 4, tid)
		}
		if flags&childSetTID != 0 {
			m.write(childTID, 4, tid)
		}
		return tid
	}

	if len(m.processes) >= maxProcesses {
		return failed(eAGAIN)
	}
	borrows := flags&sharedMemory != 0
	if !borrows {
		m.Cycles += uint64(len(m.pages)) * forkSteps
		if m.Room > 0 && m.Pages()+len(m.pages)/32 > m.Room {
			return failed(eNOMEM)
		}
	}
	child := &process{parent: me, group: me.group, memory: me.memory, folder: m.Folder, root: me.root, runs: me.runs, place: me.place, actions: me.actions, numbers: slices.Clone(me.numbers), user: me.user, team: me.team}
	m.Cycles += 1000 + 2*uint64(len(child.numbers))
	t.process = child
	tid, ok := m.addThread(t)
	if !ok {
		return failed(eAGAIN)
	}
	child.id = tid
	m.threads[tid-1].stack, m.threads[tid-1].stackSize = m.threads[caller].stack, m.threads[caller].stackSize
	m.processes = append(m.processes, child)
	for _, n := range child.numbers {
		n.taken()
	}
	if flags&parentSetTID != 0 {
		m.write(parentTID, 4, tid)
	}
	if borrows {
		child.holds = caller + 1
		m.threads[caller].held = true
		m.block(0, 0)
	} else {
		child.memory = &memory{pages: maps.Clone(m.pages), lent: make(map[uint64]bool, len(m.pages))}
		for n := range m.pages {
			child.memory.lent[n] = true
		}
		m.takeCommon(me.memory, child.memory)
		m.mine, m.lent = nil, maps.Clone(child.memory.lent)
		m.saved += len(m.pages)
		clear(m.near[:])
		m.others += len(m.pages)
	}
	if flags&childSetTID != 0 {
		m.turn(child)
		m.write(childTID, 4, tid)
		m.turn(me)
	}
	return tid
}

// end ends a process: its files are kept and closed, and whoever started it
// is told. status is as wait tells it. With the first process the machine
// ends.
func (m *Machine) end(p *process, status uint64) {
	if p == m.first() {
		m.flushAll()
		m.Halt, m.Exit = Exited, status>>8
		if status&0x7f != 0 {
			m.Exit = 128 + status&0x7f
		}
		return
	}
	m.Cycles += uint64(len(m.threads)+len(p.numbers)) / 4
	for fd := range p.numbers {
		m.close(p, uint64(fd))
	}
	p.numbers = nil
	for i := range m.threads {
		if m.threads[i].process == p {
			m.dropThread(i)
		}
	}
	m.threads[p.id-1].process = p // its number stays taken until it was waited for
	m.leave(p)
	m.recount()
	p.ended, p.status = true, status
	if p.main {
		m.contained(p)
	}
	for _, o := range slices.Clone(m.processes) {
		if o.parent == p { // it goes on, and nobody waits for it
			o.parent = nil
			if o.ended {
				m.forget(o)
			} else if o.orphan != 0 {
				m.send(o, nil, o.orphan)
			}
		}
	}
	m.resched = m.resched || p == m.process
	if p.parent == nil || p.parent.actions[sigCHLD].handler == ignored || p.parent.actions[sigCHLD].flags&notKept != 0 {
		m.forget(p)
	} else {
		m.send(p.parent, nil, sigCHLD)
	}
	m.wakeAll()
}

// forget takes a process that ended out of the list.
func (m *Machine) forget(p *process) {
	m.processes = slices.DeleteFunc(m.processes, func(o *process) bool { return o == p })
	m.freeThread(int(p.id) - 1)
	if p == m.process { // the machine is always that of a process that is there
		m.turn(m.first())
	}
}

// child finds a process wait was asked for: which is -1 for any, 0 for the
// group of the caller, a number, or a group, negated. It is nil with found when there are such
// processes and none has ended.
func (m *Machine) child(which int64) (p *process, found bool) {
	me := m.self()
	m.Cycles += uint64(len(m.processes))
	for _, o := range m.processes {
		if o.parent != me || which > 0 && o.id != uint64(which) || which < -1 && o.group != uint64(-which) || which == 0 && o.group != me.group {
			continue
		}
		found = true
		if o.ended {
			return o, true
		}
	}
	return nil, found
}

// wait is wait4 and waitid: it tells how a process ended.
func (m *Machine) wait() uint64 {
	const noHang, noWait, errorNone = 1, 0x1000000, 0
	which, answer, options := int64(int32(m.X[10])), m.X[11], m.X[12]
	id := m.X[17] == 95
	if id { // waitid(kind, number, answer, options)
		kind, n := m.X[10], int64(int32(m.X[11]))
		answer, options = m.X[12], m.X[13]
		switch kind {
		case 0:
			which = -1
		case 1:
			which = n
		case 2:
			which = -n
		default:
			return failed(eINVAL)
		}
	}
	if answer != 0 && !inMemory(answer, 4+b2u(id)*124) {
		return failed(eFAULT)
	}
	p, found := m.child(which)
	switch {
	case !found:
		return failed(eCHILD)
	case p == nil && options&noHang != 0:
		if id && answer != 0 {
			m.write(answer, 4, 0)
			m.write(answer+16, 4, 0)
		}
		return 0
	case p == nil:
		m.retry(0)
		return 0
	}
	if answer != 0 && id {
		code, status := uint64(1), p.status>>8 // it ended itself
		if p.status&0x7f != 0 {
			code, status = 2, p.status&0x7f // a signal ended it
		}
		for i, v := range []uint64{sigCHLD, errorNone, code, 0, p.id, 0, status} {
			m.write(answer+4*uint64(i), 4, v)
		}
	} else if answer != 0 {
		m.write(answer, 4, p.status)
	}
	if used := m.X[13]; !id && used != 0 && inMemory(used, 144) { // what it used is not told
		m.Load(used, make([]byte, 144))
	}
	if !id || options&noWait == 0 {
		m.forget(p)
	}
	if id {
		return 0
	}
	return p.id
}

// processCall answers the system calls about processes.
func (m *Machine) processCall() (ret uint64, handled bool) {
	a0, a1 := m.X[10], m.X[11]
	me := m.self()
	named := func(id uint64) *process {
		if id == 0 {
			return me
		}
		for _, p := range m.processes {
			if p.id == id && p.place == me.place { // another container is another world
				return p
			}
		}
		return nil
	}
	switch m.X[17] {
	case 172: // getpid
		return me.id, true
	case 173: // getppid
		if me.parent == nil {
			return 0, true
		}
		return me.parent.id, true
	case 178: // gettid
		return uint64(m.current) + 1, true
	case 95, 260: // waitid, wait4
		return m.wait(), true
	case 167: // prctl: only the signal for when the parent ends
		const set, get = 1, 2
		switch {
		case a0 == set && a1 <= signals:
			me.orphan = a1
			return 0, true
		case a0 == get && inMemory(a1, 4):
			m.write(a1, 4, me.orphan)
			return 0, true
		case a0 == set || a0 == get:
			return failed(eINVAL), true
		}
		return failed(eNOSYS), true
	case 154: // setpgid(process, group)
		p := named(a0)
		if p == nil {
			return failed(eSRCH), true
		}
		if p.group = a1 & 0xffffffff; p.group == 0 {
			p.group = p.id
		}
		return 0, true
	case 155, 156: // getpgid, getsid
		p := named(a0)
		if p == nil {
			return failed(eSRCH), true
		}
		return p.group, true
	case 157: // setsid
		me.group = me.id
		return me.id, true
	case 174, 175: // getuid, geteuid
		return me.user, true
	case 176, 177: // getgid, getegid
		return me.team, true
	case 144, 146, 145, 147: // setgid, setuid, setreuid, setresuid
		if m.X[17] == 144 {
			me.team = a0 & 0xffffffff
		} else if id := a0 & 0xffffffff; id != 0xffffffff {
			me.user = id
		}
		return 0, true
	case 143, 149: // setregid, setresgid
		if id := a0 & 0xffffffff; id != 0xffffffff {
			me.team = id
		}
		return 0, true
	case 158: // getgroups: none beside its own
		return 0, true
	case 159: // setgroups
		return 0, true
	}
	return 0, false
}

// hashSignals adds what a thread has beside its registers and its sleep.
func (m *Machine) hashSignals(state []byte, t *thread) []byte {
	for _, v := range []uint64{m.owner(t).id, b2u(t.held), b2u(t.tried), t.moved, t.mask, t.before, b2u(t.masked), t.pending, t.stack, t.stackSize} {
		state = binary.BigEndian.AppendUint64(state, v)
	}
	return state
}

// hashProcesses adds the processes, with all they have open, to what Hash
// covers.
func (m *Machine) hashProcesses(state []byte) []byte {
	add := func(values ...uint64) {
		for _, v := range values {
			state = binary.BigEndian.AppendUint64(state, v)
		}
	}
	me := m.self()
	files, socks := m.objects() // gives each its place in the order
	add(uint64(len(m.processes)), me.id, uint64(m.others), uint64(m.saved), uint64(len(m.lent)))
	memories := map[*memory]uint64{me.memory: 0}
	for _, p := range m.processes {
		parent := uint64(0)
		if p.parent != nil {
			parent = p.parent.id
		}
		add(p.id, parent, p.group, uint64(p.holds), b2u(p.ended), p.status, p.pending, p.place, b2u(p.main), uint64(len(p.after)), uint64(len(p.ready)), p.user, p.team, p.orphan, p.alarm, p.every)
		add(p.after...)
		add(p.ready...)
		state = append(append(append(append(state, p.root...), 0), p.runs...), 0)
		for _, a := range p.actions {
			add(a.handler, a.flags, a.mask)
		}
		if p != me {
			state = append(append(state, p.folder...), 0)
		}
		place, known := memories[p.memory]
		if !known {
			place = uint64(len(memories))
			memories[p.memory] = place
		}
		add(place)
		if !known {
			other := Machine{pages: p.memory.pages}
			root := other.MemoryRoot()
			state = append(state, root[:]...)
			add(uint64(len(p.memory.lent)))
		}
		if !known || place == 0 {
			add(uint64(len(p.memory.common)))
			for _, h := range p.memory.common {
				add(h.id, h.times)
			}
		}
		add(uint64(len(p.numbers)))
		for _, n := range p.numbers {
			switch {
			case n.file != nil:
				add(1, n.file.order, b2u(n.closes))
			case n.sock != nil:
				add(2, n.sock.order, b2u(n.closes))
			default:
				add(0)
			}
		}
	}
	state = m.hashCommon(state)
	state = m.hashFiles(state, files)
	state = m.hashSockets(state, socks)
	add(m.settle, m.patience, m.grown, m.inputRead, m.randoms, uint64(len(m.input)))
	for _, b := range [][]byte{m.input, m.output, m.errors} {
		sum := sha256.Sum256(b)
		state = append(state, sum[:]...)
	}
	return state
}

// cloneProcesses gives c, a copy of m, processes of its own.
func (m *Machine) cloneProcesses(c *Machine) {
	me := m.self()
	files, socks := m.objects()
	newFiles, newSocks := make([]*openFile, len(files)), make([]*socket, len(socks))
	contents := map[*stored]*stored{}
	for i, f := range files {
		copied := *f
		kept, ok := contents[f.stored]
		if !ok {
			k := *f.stored
			k.parts = k.parts.clone()
			k.locks = slices.Clone(k.locks)
			kept = &k
			contents[f.stored] = kept
		}
		copied.stored = kept
		newFiles[i] = &copied
	}
	for i, s := range socks {
		copied := *s
		copied.in, copied.out, copied.watch, copied.queue = slices.Clone(s.in), slices.Clone(s.out), slices.Clone(s.watch), slices.Clone(s.queue)
		if s.talk != nil {
			copied.talk = s.talk.Clone()
		}
		newSocks[i] = &copied
	}
	for _, s := range newSocks {
		if s.other != nil {
			s.other = newSocks[s.other.order-1]
		}
		for i, c := range s.queue {
			s.queue[i] = newSocks[c.order-1]
		}
		for i := range s.watch {
			if w := &s.watch[i]; w.sock != nil {
				w.sock = newSocks[w.sock.order-1]
			}
		}
	}
	if m.arriving != nil {
		c.arriving = newSocks[m.arriving.order-1]
	}

	made := map[*process]*process{}
	memories := map[*memory]*memory{me.memory: {common: slices.Clone(me.memory.common)}}
	c.processes = make([]*process, len(m.processes))
	for i, p := range m.processes {
		copied := *p
		if memories[p.memory] == nil {
			memories[p.memory] = &memory{pages: maps.Clone(p.memory.pages), lent: maps.Clone(p.memory.lent), common: slices.Clone(p.memory.common)}
			p.memory.mine = nil
		}
		copied.memory = memories[p.memory]
		copied.numbers = slices.Clone(p.numbers)
		for k := range copied.numbers {
			switch n := &copied.numbers[k]; {
			case n.file != nil:
				n.file = newFiles[n.file.order-1]
			case n.sock != nil:
				n.sock = newSocks[n.sock.order-1]
			}
		}
		c.processes[i], made[p] = &copied, &copied
	}
	for _, p := range c.processes {
		p.parent = made[p.parent]
	}
	for _, kept := range contents {
		for i := range kept.locks {
			kept.locks[i].process = made[kept.locks[i].process]
		}
	}
	for i := range c.threads {
		c.threads[i].process = made[c.threads[i].process]
	}
	c.process = made[me]
	c.lent = maps.Clone(m.lent)
	c.looks = m.looks // what is copied was marked with it
}
