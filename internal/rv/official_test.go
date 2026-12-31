package rv

import (
	"bytes"
	"debug/elf"
	"io"
	"os"
	"path/filepath"
	"testing"
)

// The official RISC-V instruction tests, by suite, and how many each has: a
// test that was not built must not pass for one that ran.
var (
	bareSuites  = map[string]int{"rv64ui": 55, "rv64um": 13}
	linuxSuites = map[string]int{"rv64ui": 55, "rv64um": 13, "rv64ua": 19, "rv64uc": 1, "rv64uf": 11, "rv64ud": 12}
)

const (
	fenceI = 0x0000100f // fence.i
	// The tests of floating point have these two after most operations: take
	// the exception flags and clear them, and what they should be.
	takeFlags = 0x001015f3 // fsflags a1, x0
	wantFlags = 0x00000613 // li a2, flags; without the flags
)

// otherRounding is how many divisions of a test ask for another rounding than
// to the nearest even number.
var otherRounding = map[string]int{"rv64uf-fdiv": 9, "rv64ud-fdiv": 9}

// TestOfficialInstructionTests runs the official instruction tests, built by
// scripts/riscv-tests.sh into the folder SERV_TEST_RISCV names, on the bare
// machine and in Linux mode. Three things the machine does not have are held
// to exactly that (the first two are github.com/sgnd/serv/issues/108):
//
//   - fence.i is no instruction of it: the one test of it ends in that fault;
//   - the exception flags of floating point are not kept: where a test wants
//     one set, the machine must give none, and the test goes on as if it had
//     been there. The result of the operation is compared all the same;
//   - arithmetic rounds to the nearest even number only: a division that
//     asks for another rounding ends in the fault of an unknown instruction,
//     as many times as otherRounding says, and the test goes on after it with
//     the result it wants. Those results are not tested.
func TestOfficialInstructionTests(t *testing.T) {
	dir := os.Getenv("SERV_TEST_RISCV")
	if dir == "" {
		t.Skip("SERV_TEST_RISCV names no folder of built tests")
	}
	for _, mode := range []struct {
		name   string
		suites map[string]int
		load   func(t *testing.T, program []byte) *Machine
	}{
		{"bare", bareSuites, loadBare},
		{"linux", linuxSuites, func(t *testing.T, program []byte) *Machine {
			t.Helper()
			m, err := LoadELF(program, []string{"test"}, nil, nil, nil, 0)
			if err != nil {
				t.Fatal(err)
			}
			return m
		}},
	} {
		for suite, want := range mode.suites {
			files, err := filepath.Glob(filepath.Join(dir, mode.name, suite+"-*"))
			if err != nil {
				t.Fatal(err)
			}
			if len(files) != want {
				t.Errorf("%s: %d tests of %s were built, want %d", mode.name, len(files), suite, want)
			}
			noFlags := 0
			for _, file := range files {
				t.Run(mode.name+"/"+filepath.Base(file), func(t *testing.T) {
					program, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					m := mode.load(t, program)
					flags, roundings := runOfficial(t, m)
					noFlags += flags
					if want := otherRounding[filepath.Base(file)]; roundings != want {
						t.Errorf("%d divisions with another rounding ended in a fault, want %d; if the machine has the roundings now, take this exception out", roundings, want)
					}
					if filepath.Base(file) == "rv64ui-fence_i" {
						if in, _ := m.read(m.PC, 4); m.Halt != FaultInstr || in != fenceI {
							t.Errorf("halt %d at instruction %#08x, want a fault at fence.i; if the machine has it now, take this exception out", m.Halt, in)
						}
						return
					}
					if m.Halt != Exited || m.Exit != 0 || m.X[3] != 1 {
						t.Errorf("case %d failed: halt %d, exit %d, pc %#x, a0 %#x, a1 %#x, a2 %#x, a3 %#x", m.X[3], m.Halt, m.Exit, m.PC, m.X[10], m.X[11], m.X[12], m.X[13])
					}
				})
			}
			t.Logf("%s: %d tests of %s; a floating point flag the machine does not keep was wanted %d times", mode.name, len(files), suite, noFlags)
		}
	}
}

// loadBare puts a program in the memory of a bare machine.
func loadBare(t *testing.T, program []byte) *Machine {
	t.Helper()
	f, err := elf.NewFile(bytes.NewReader(program))
	if err != nil {
		t.Fatal(err)
	}
	m := &Machine{PC: f.Entry}
	for _, p := range f.Progs {
		if p.Type != elf.PT_LOAD {
			continue
		}
		data, err := io.ReadAll(p.Open())
		if err != nil {
			t.Fatal(err)
		}
		if !m.Load(p.Vaddr, data) {
			t.Fatalf("a part of the test is at %#x, outside of memory", p.Vaddr)
		}
	}
	return m
}

// runOfficial runs m to its end, and tells how many times a flag was wanted
// that the machine does not keep, and a rounding that it does not have.
func runOfficial(t *testing.T, m *Machine) (noFlags, noRounding int) {
	t.Helper()
	const limit = 10_000_000 // far more than any of them takes
	for m.Halt == Running && m.Cycles < limit {
		in, _ := m.read(m.PC, 4)
		next, _ := m.read(m.PC+4, 4)
		m.Step()
		if m.Halt == FaultInstr && dividesOtherwise(in) {
			// The result the test wants is in a3, and it compares it next.
			rd := in >> 7 & 0x1f
			if m.F[rd] = m.X[13]; in>>25&1 == 0 {
				m.F[rd] |= boxed
			}
			m.Halt, m.PC = Running, m.PC+4
			noRounding++
			continue
		}
		if in != takeFlags || next&^(0xfff<<20) != wantFlags || next>>20 == 0 {
			continue
		}
		if m.X[11] != 0 {
			t.Errorf("case %d: the machine gave the flags %#x; if it keeps them now, take this exception out", m.X[3], m.X[11])
			continue
		}
		m.X[11] = next >> 20
		noFlags++
	}
	return noFlags, noRounding
}

// dividesOtherwise reports whether in is fdiv.s or fdiv.d with a rounding of
// its own that is not to the nearest even number: rtz, rdn, rup or rmm.
func dividesOtherwise(in uint64) bool {
	rounding := in >> 12 & 7
	return in&0x7f == 0x53 && in>>26 == 0x0c>>1 && rounding >= 1 && rounding <= 4
}
