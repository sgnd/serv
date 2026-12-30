package rv

import (
	"fmt"
	"slices"
	"strings"
)

// One machine can run the programs of several containers, as one computer
// does under docker compose. Each has its own files, below a folder of its
// own, and its own ports, at an address of its own: 127.0.1.1 is the first.
// 127.0.0.1 is the container a program is in. All have one clock, take
// turns in one order and share the room of the machine.

// Shared is the folder at the top of Files that every container has too,
// under the same name: what they share is there.
const Shared = ".volumes"

// MaxContainers is the most containers of one machine.
const MaxContainers = 32

// settleTime is how long, on the clock of the machine, the containers may
// take to start before the first request is let in, in nanoseconds. Time in
// which all sleep takes no steps.
const settleTime = 30e9

// settling reports whether the machine starts and a container is there that
// neither listens nor has ended: it may do so when its alarm goes.
func (m *Machine) settling(socks []*socket) bool {
	if m.settle == 0 || m.now() >= m.settle {
		return false
	}
	return slices.ContainsFunc(m.processes, func(p *process) bool {
		return p.main && !p.ended && !slices.ContainsFunc(socks, func(s *socket) bool { return s.kind == sockListening && !s.local && s.place == p.place })
	})
}

// Program is a program as a machine starts it.
type Program struct {
	Code   []byte // an ELF file
	Name   string // of that file, from "/"; empty: the program cannot ask for it
	Args   []string
	Env    []string
	Folder string // where it is started: a clean name, below Root
	Root   string // the folder of its container; empty: all files are its own
	// After are the places, from 1, of the programs in the list that have to
	// end well before this one starts.
	After []int
	// Ready are the places of those that have to listen first, and to have
	// nothing more to do. One that never does is not waited for longer than
	// settleTime.
	Ready []int
}

// Start is a machine that runs these programs, each in a container. Requests
// from outside go to the first; when that ends, all end. room is the most
// pages of memory they may take together; 0 is no limit.
func Start(programs []Program, files Files, room int) (*Machine, error) {
	if len(programs) == 0 || len(programs) > MaxContainers {
		return nil, fmt.Errorf("a machine runs 1 to %d programs, not %d", MaxContainers, len(programs))
	}
	m := &Machine{Linux: true, Files: files, Room: room}
	for i, p := range programs {
		if i == 0 {
			me := m.self()
			me.root, me.runs = p.Root, p.Name
			if err := m.begin(p.Code, p.Args, p.Env); err != nil {
				return nil, err
			}
			m.threads[0].process = me
			m.Folder = p.Folder
		} else if err := m.add(p); err != nil {
			return nil, err
		}
		if room > 0 && m.Pages() > room { // before the next one is read
			return nil, fmt.Errorf("the programs alone take more than %d MiB of memory", room*PageSize>>20)
		}
		if len(programs) > 1 {
			c := m.processes[i]
			c.place, c.main = uint64(i)+1, true
			for _, n := range p.After {
				c.after = append(c.after, uint64(n))
			}
			for _, n := range p.Ready {
				c.ready = append(c.ready, uint64(n))
			}
			m.threads[c.id-1].held = c.waits()
		}
	}
	if len(programs) > 1 {
		m.settle = settleTime
	}
	if m.threads[0].held {
		m.schedule()
	}
	return m, nil
}

// add starts one more program beside those that are there.
func (m *Machine) add(p Program) error {
	next := &Machine{Linux: true, Files: m.Files, Room: m.Room} // for the loader it reads
	next.self().root = p.Root
	if err := next.begin(p.Code, p.Args, p.Env); err != nil {
		return err
	}
	child := &process{root: p.Root, runs: p.Name, folder: p.Folder, numbers: next.process.numbers, memory: &memory{pages: next.pages, mine: next.mine, lent: map[uint64]bool{}}}
	id, ok := m.addThread(thread{process: child, pc: next.PC, x: next.X, f: next.F})
	if !ok {
		return fmt.Errorf("more than %d threads", maxThreads)
	}
	child.id, child.group = id, id
	m.processes = append(m.processes, child)
	m.others += len(next.pages)
	m.Cycles += next.Cycles
	return nil
}

// State is how a container of a machine is at this moment.
type State struct {
	Listens bool
	Held    bool // it waits for another to end well
	Ended   bool
	Code    int // when it ended
}

// Containers is how each container is, in the order of Start; of a machine
// with one program it is nil.
func (m *Machine) Containers() []State {
	_, socks := m.walk()
	mains := slices.DeleteFunc(slices.Clone(m.processes), func(p *process) bool { return !p.main || p.ended })
	all := make([]State, len(mains)+len(m.exits))
	for _, e := range m.exits {
		all[e.place-1] = State{Ended: true, Code: int(e.status >> 8 & 0xff)}
		if signal := e.status & 0x7f; signal != 0 {
			all[e.place-1].Code = 128 + int(signal)
		}
	}
	for _, p := range mains {
		all[p.place-1] = State{
			Listens: slices.ContainsFunc(socks, func(s *socket) bool { return s.kind == sockListening && !s.local && s.place == p.place }),
			Held:    p.waits(),
		}
	}
	return all
}

// waits reports whether a container waits for others before it starts.
func (p *process) waits() bool { return len(p.after)+len(p.ready) > 0 }

// letGo starts the containers that waited for others to be ready: nothing
// runs at this moment, so who listens is. alarm says whether somebody will
// wake up. It reports whether one starts.
func (m *Machine) letGo(alarm bool, socks []*socket) bool {
	if m.settle == 0 {
		return false
	}
	going := false
	for _, p := range m.processes {
		if len(p.ready) == 0 {
			continue
		}
		m.Cycles += uint64(len(m.processes) + len(p.ready)*(1+len(socks)+len(m.exits)))
		rest := slices.DeleteFunc(slices.Clone(p.ready), func(place uint64) bool { // copies of the machine have the old list
			return !alarm || m.now() >= m.settle ||
				slices.ContainsFunc(m.exits, func(e exit) bool { return e.place == place }) ||
				slices.ContainsFunc(socks, func(s *socket) bool { return s.kind == sockListening && !s.local && s.place == place })
		})
		if len(rest) == len(p.ready) {
			continue
		}
		p.ready = rest
		if !p.waits() {
			m.threads[p.id-1].held, going = false, true
		}
	}
	return going
}

// exit is how the container at a place ended, as wait tells it.
type exit struct{ place, status uint64 }

// contained is the end of the program a container was started with: what
// else runs in it ends, and those start that waited for it to end well.
func (m *Machine) contained(p *process) {
	m.exits = append(slices.Clone(m.exits), exit{p.place, p.status})
	for _, o := range slices.Clone(m.processes) {
		if o != p && !o.ended && o.place == p.place {
			m.end(o, 9)
		}
	}
	if p.status != 0 {
		return
	}
	for _, o := range m.processes {
		if i := slices.Index(o.after, p.place); i >= 0 {
			o.after = slices.Delete(slices.Clone(o.after), i, i+1)
			m.threads[o.id-1].held = o.waits()
		}
	}
}

// rooted is the name in Files of what a program calls name.
func (m *Machine) rooted(name string) string {
	root := m.self().root
	switch {
	case root == "" || name == Shared || strings.HasPrefix(name, Shared+"/"):
		return name
	case name == "":
		return root
	}
	return root + "/" + name
}

// seen is what the program calls the file that has this name in Files.
func (m *Machine) seen(name string) string {
	root := m.self().root
	if root == "" || name == root {
		return name[len(root):]
	}
	return strings.TrimPrefix(name, root+"/")
}
