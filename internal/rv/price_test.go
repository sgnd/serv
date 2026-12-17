package rv

import (
	"fmt"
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
		for i := uint64(0); i < maxSockets-1; i++ {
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
		"watch among 255": func(m *Machine) func(uint64) {
			p := full(m)
			last := m.sock(p).watch[len(m.sock(p).watch)-1].fd
			return func(uint64) { m.watchFor(p, 3, last, pollIn) }
		},
		"wait on 255": func(m *Machine) func(uint64) {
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
