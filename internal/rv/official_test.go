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

// otherRounding is how many divisions of a test ask for another rounding than
// to the nearest even number.
var otherRounding = map[string]int{"rv64uf-fdiv": 9, "rv64ud-fdiv": 9}

// TestOfficialInstructionTests runs the official instruction tests, built by
// scripts/riscv-tests.sh into the folder SERV_TEST_RISCV names, on the bare
// machine and in Linux mode. One thing the machine does not have is held to
// exactly that (github.com/sgnd/serv/issues/108): arithmetic rounds to the
// nearest even number only. A division that asks for another rounding ends in
// the fault of an unknown instruction, as many times as otherRounding says,
// and the test goes on after it with the result and the flag it wants. Those
// results are not tested.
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
			for _, file := range files {
				t.Run(mode.name+"/"+filepath.Base(file), func(t *testing.T) {
					program, err := os.ReadFile(file)
					if err != nil {
						t.Fatal(err)
					}
					m := mode.load(t, program)
					if roundings, want := runOfficial(t, m), otherRounding[filepath.Base(file)]; roundings != want {
						t.Errorf("%d divisions with another rounding ended in a fault, want %d; if the machine has the roundings now, take this exception out", roundings, want)
					}
					if m.Halt != Exited || m.Exit != 0 || m.X[3] != 1 {
						t.Errorf("case %d failed: halt %d, exit %d, pc %#x, a0 %#x, a1 %#x, a2 %#x, a3 %#x", m.X[3], m.Halt, m.Exit, m.PC, m.X[10], m.X[11], m.X[12], m.X[13])
					}
				})
			}
			t.Logf("%s: %d tests of %s", mode.name, len(files), suite)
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

// runOfficial runs m to its end, and tells how many times a rounding was
// wanted that the machine does not have.
func runOfficial(t *testing.T, m *Machine) (noRounding int) {
	t.Helper()
	const limit = 10_000_000 // far more than any of them takes
	for m.Halt == Running && m.Cycles < limit {
		in, _ := m.read(m.PC, 4)
		m.Step()
		if m.Halt == FaultInstr && dividesOtherwise(in) {
			// The result the test wants is in a3, and it compares it next.
			rd := in >> 7 & 0x1f
			if m.F[rd] = m.X[13]; in>>25&1 == 0 {
				m.F[rd] |= boxed
			}
			m.FCSR |= flagNX
			m.Halt, m.PC = Running, m.PC+4
			noRounding++
		}
	}
	return noRounding
}

// dividesOtherwise reports whether in is fdiv.s or fdiv.d with a rounding of
// its own that is not to the nearest even number: rtz, rdn, rup or rmm.
func dividesOtherwise(in uint64) bool {
	rounding := in >> 12 & 7
	return in&0x7f == 0x53 && in>>26 == 0x0c>>1 && rounding >= 1 && rounding <= 4
}
