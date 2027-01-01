package rv

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"
)

// BenchmarkPrice tells what a step of each kind of work takes, in ns/step.
// No kind may take much longer than plain instructions do: the limit of
// steps of a request is also its limit of time. Run it before a release.
//
//	go test -run xxx -bench Price ./internal/rv
func BenchmarkPrice(b *testing.B) {
	long := strings.Repeat("n", MaxFileName-1)
	deep := strings.Repeat("a/", 99) + "b"
	ready := func() *Machine {
		m := fileMachine(shelf{long: nil, "big": make([]byte, MaxIO)})
		m.Load(nameAt, []byte(long+"\x00"))
		m.Load(nameAt+256, []byte(deep+"\x00"))
		m.Load(nameAt+512, []byte("big\x00"))
		return m
	}
	full := func(m *Machine) uint64 {
		p := uint64(sys(m, 20, 0))
		for i := uint64(0); i < maxNumbers-4; i++ {
			if fd := sys(m, 19, 0, noWait); fd > 0 {
				m.watchFor(p, 1, uint64(fd), pollIn)
			}
		}
		return p
	}
	for name, set := range map[string]func(*Machine) func(i uint64){
		"instructions": func(m *Machine) func(uint64) {
			m.Load(0x3000, []byte{0x13, 0x05, 0x15, 0x00, 0x6f, 0xf0, 0xdf, 0xff}) // addi a0, a0, 1; j back
			m.PC = 0x3000
			return func(uint64) { m.RunUntil(m.Cycles + 1000) }
		},
		"floating point": func(m *Machine) func(uint64) {
			m.Load(0x3000, program(
				rType(0x2d, 0, 1, 7, 4, 0x53), // fsqrt.d f4, f1
				rType(0x0d, 2, 1, 7, 5, 0x53), // fdiv.d f5, f1, f2
				rType(0x0d, 2, 1, 7, 6, 0x43), // fmadd.d f6, f1, f2, f3
				rType(0x01, 2, 1, 7, 7, 0x53), // fadd.d f7, f1, f2
				jal(zero, -16)))
			m.PC = 0x3000
			for i, v := range []float64{2, 3, 0.1} {
				m.F[i+1] = math.Float64bits(v)
			}
			return func(uint64) { m.RunUntil(m.Cycles + 1000) }
		},
		"map a page and touch it": func(m *Machine) func(uint64) {
			return func(uint64) { sys(m, 222, mmapBase, PageSize, 3, 0x32, 0, 0); m.write(mmapBase, 8, 1) }
		},
		"map 600 pages and touch them": func(m *Machine) func(uint64) {
			return func(uint64) {
				sys(m, 222, mmapBase, 600*PageSize, 3, 0x32, 0, 0)
				for p := range uint64(600) {
					m.write(mmapBase+p*PageSize, 8, 1)
				}
			}
		},
		"unmap nothing": func(m *Machine) func(uint64) { return func(uint64) { sys(m, 215, mmapBase, 0) } },
		"stat of a long name": func(m *Machine) func(uint64) {
			return func(uint64) { sys(m, 79, atHere, nameAt, scratch, 0) }
		},
		"mkdir far below": func(m *Machine) func(uint64) { return func(uint64) { sys(m, 34, atHere, nameAt+256) } },
		"grow a file, keep it, empty it": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt, 2))
			return func(uint64) { m.kept = 0; sys(m, 46, fd, MaxIO); sys(m, 82, fd); sys(m, 46, fd, 0) }
		},
		"grow a file in memory, write to it, empty it": func(m *Machine) func(uint64) {
			fd := uint64(open(m, "/dev/shm/a", oCreate|2))
			return func(uint64) { sys(m, 62, fd, 0, 0); sys(m, 64, fd, mmapBase, MaxIO); sys(m, 46, fd, 0) }
		},
		"move a file in memory": func(m *Machine) func(uint64) {
			return func(uint64) {
				a := uint64(open(m, "/dev/shm/a", oCreate|2))
				sys(m, 35, atHere, nameAt, 0)
				sys(m, 64, a, mmapBase, MaxIO)
				b := uint64(open(m, "/dev/shm/b", oCreate|2)) // stands behind it
				sys(m, 35, atHere, nameAt, 0)
				sys(m, 46, a, MaxIO+PageSize)
				sys(m, 57, a)
				sys(m, 57, b)
			}
		},
		"open one of 250 files in memory": func(m *Machine) func(uint64) {
			for i := range 250 {
				m.close(m.self(), uint64(open(m, fmt.Sprint("/dev/shm/", i), oCreate|2)))
			}
			return func(uint64) { sys(m, 57, uint64(sys(m, 56, atHere, nameAt, 0))) }
		},
		"read a file": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt+512, 0))
			return func(uint64) { sys(m, 62, fd, 0, 0); sys(m, 63, fd, mmapBase, MaxIO) }
		},
		"write memory never touched": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt, 2))
			return func(uint64) { sys(m, 62, fd, 0, 0); sys(m, 64, fd, 0xa0000000, MaxIO) }
		},
		"open and close a file": func(m *Machine) func(uint64) {
			return func(uint64) { sys(m, 57, uint64(sys(m, 56, atHere, nameAt, 0))) }
		},
		"one socket too many": func(m *Machine) func(uint64) {
			full(m)
			return func(uint64) { sys(m, 19, 0, noWait) }
		},
		"watch among all": func(m *Machine) func(uint64) {
			p := full(m)
			last := m.sock(p).watch[len(m.sock(p).watch)-1].fd
			return func(uint64) { m.watchFor(p, 3, last, pollIn) }
		},
		"wait on all": func(m *Machine) func(uint64) {
			p := full(m)
			return func(uint64) { sys(m, 22, p, scratch, 8, 0) }
		},
		"read 1024 empty pieces": func(m *Machine) func(uint64) {
			return func(uint64) { sys(m, 65, 0, 0x50000, 1024) }
		},
		"write 1024 pieces": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt, 2))
			for i := range uint64(1024) {
				m.write(0x60000+16*i+8, 8, 1)
			}
			return func(uint64) { sys(m, 62, fd, 0, 0); sys(m, 66, fd, 0x60000, 1024) }
		},
		"poll 1024": func(m *Machine) func(uint64) { return func(uint64) { sys(m, 73, 0x50000, 1024, 0x70000) } },
		"a pipe, byte by byte": func(m *Machine) func(uint64) {
			sys(m, 59, scratch, noWait)
			r, _ := m.read(scratch, 4)
			w, _ := m.read(scratch+4, 4)
			full(m)
			return func(uint64) { sys(m, 64, w, scratch, 1); sys(m, 63, r, scratch+64, 1) }
		},
		"start a program with 16000 empty arguments": func(m *Machine) func(uint64) {
			m.Files = cloning{shelf{"prog": tiny(0x6f), "text": make([]byte, MaxIO)}}
			return func(uint64) { m.toStart("/prog", make([]string, 16000)); m.Step() }
		},
		"start what is not there, 16000 arguments": func(m *Machine) func(uint64) {
			m.toStart("/none", make([]string, 16000))
			return func(uint64) { m.PC, m.X[10] = 0x1000, nameAt; m.Step() }
		},
		"start a large file that is no program": func(m *Machine) func(uint64) {
			m.Files = cloning{shelf{"text": make([]byte, MaxIO)}}
			m.toStart("/text", nil)
			return func(uint64) { m.PC, m.X[10] = 0x1000, nameAt; m.Step() }
		},
		"start a small program": func(m *Machine) func(uint64) {
			m.Files = cloning{shelf{"prog": tiny(0x6f)}}
			return func(uint64) { m.toStart("/prog", []string{"x"}); m.Step() }
		},
		"the name of the system": func(m *Machine) func(uint64) { return func(uint64) { sys(m, 160, scratch) } },
		"yield among 1000 that sleep": func(m *Machine) func(uint64) {
			for range 1000 {
				m.threads = append(m.threads, thread{blocked: true, futex: 8})
			}
			return func(uint64) { sys(m, 124) }
		},
		"start a process of 600 pages that ends": func(m *Machine) func(uint64) {
			for p := range uint64(600) {
				m.write(mmapBase+p*PageSize, 8, 1)
			}
			return func(uint64) {
				id := sys(m, callFork, asFork, 0)
				m.on(id)
				sys(m, 94, 0)
				m.on(1)
				sys(m, callWait, ^uint64(0), 0, 0)
			}
		},
		"start one, and both write to all": func(m *Machine) func(uint64) {
			for p := range uint64(600) {
				m.write(mmapBase+p*PageSize, 8, 1)
			}
			return func(uint64) {
				id := sys(m, callFork, asFork, 0)
				for _, who := range []int64{1, id} {
					m.on(who)
					for p := range uint64(600) {
						m.write(mmapBase+p*PageSize, 8, 1)
					}
				}
				sys(m, 94, 0)
				m.on(1)
				sys(m, callWait, ^uint64(0), 0, 0)
			}
		},
		"start a small one with all numbers taken": func(m *Machine) func(uint64) {
			full(m)
			return func(uint64) {
				id := sys(m, callFork, asFork, 0)
				m.on(id)
				sys(m, 94, 0)
				m.on(1)
				sys(m, callWait, ^uint64(0), 0, 0)
			}
		},
		"turns of two processes": func(m *Machine) func(uint64) {
			m.threads[sys(m, callFork, asFork, 0)-1].pc = 0x1000
			m.write(0x1004, 4, 0xffdff06f) // j back
			return func(uint64) { m.PC = 0x1000; m.X[17] = 124; m.Step() }
		},
		"sleep among 64 with all numbers taken": func(m *Machine) func(uint64) {
			full(m)
			for range maxProcesses - 1 {
				id := sys(m, callFork, asFork, 0)
				m.threads[id-1].blocked = true
			}
			m.write(scratch, 8, 0)
			m.write(scratch+8, 8, 10)
			return func(uint64) { sys(m, 101, scratch) }
		},
		"open among 64 with all numbers taken": func(m *Machine) func(uint64) {
			full(m)
			for range maxProcesses - 1 {
				id := sys(m, callFork, asFork, 0)
				m.threads[id-1].blocked = true
			}
			return func(uint64) { sys(m, 48, atHere, nameAt) }
		},
		"signal and handler": func(m *Machine) func(uint64) {
			m.handle(10, handlerAt, 0, 0)
			return func(uint64) {
				m.X[2] = 0x9000
				sys(m, 129, 1, 10)
				m.PC = returnAt
				m.Step()
				m.Step()
			}
		},
		"select 1024": func(m *Machine) func(uint64) {
			full(m)
			for i := range uint64(6) {
				m.write(scratch+256+8*i, 8, ^uint64(0)<<(4*b2u(i == 0)))
			}
			m.Load(scratch, make([]byte, 16))
			return func(uint64) {
				m.Load(scratch+128, m.bytes(scratch+256, 48))
				sys(m, 72, 384, scratch+128, 0, 0, scratch, 0)
			}
		},
		"lock among 256": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt, 2))
			for i := range uint64(maxLocks - 1) {
				lockFile(m, 6, fd, 1, 2*i, 1)
			}
			return func(uint64) { lockFile(m, 6, fd, 1, 10, 1) }
		},
		"close what is watched among many": func(m *Machine) func(uint64) {
			sys(m, 20, 0)
			for range maxNumbers - 5 {
				sys(m, 23, 0)
			}
			for range maxProcesses - 1 {
				id := sys(m, callFork, asFork, 0)
				m.threads[id-1].blocked = true
			}
			return func(uint64) {
				fd := uint64(sys(m, 19, 0, noWait))
				m.watchFor(3, 1, fd, pollIn)
				sys(m, 57, fd)
			}
		},
		"a child with 500 numbers of a locked file": func(m *Machine) func(uint64) {
			fd := uint64(sys(m, 56, atHere, nameAt, 2))
			for i := range uint64(maxLocks - 1) {
				lockFile(m, 6, fd, 1, 2*i, 1)
			}
			for range 500 {
				sys(m, 23, fd)
			}
			return func(uint64) {
				id := sys(m, callFork, asFork, 0)
				m.on(id)
				sys(m, 94, 0)
				m.on(1)
				sys(m, callWait, ^uint64(0), 0, 0)
			}
		},
		"a pair, byte by byte": func(m *Machine) func(uint64) {
			sys(m, 199, 1, 1|noWait, 0, scratch)
			return func(uint64) { sys(m, 64, 3, scratch, 1); sys(m, 63, 4, scratch+64, 1) }
		},
		"yield alone": func(m *Machine) func(uint64) { return func(uint64) { sys(m, 124) } },
	} {
		b.Run(strings.ReplaceAll(name, " ", "_"), func(b *testing.B) {
			m := ready()
			work := set(m)
			before := m.Cycles
			for i := 0; b.Loop(); i++ {
				work(uint64(i))
				if m.Halt != Running {
					b.Fatal(fmt.Sprint("halted: ", m.Halt))
				}
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(m.Cycles-before), "ns/step")
		})
	}
}

// cloning gives copies of its files, as what an app stored is given.
type cloning struct{ shelf }

func (s cloning) Read(name string) ([]byte, bool) {
	data, ok := s.shelf.Read(name)
	return slices.Clone(data), ok
}
