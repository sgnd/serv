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

// TestOfficialInstructionTests runs the official instruction tests, built by
// scripts/riscv-tests.sh into the folder SERV_TEST_RISCV names, on the bare
// machine and in Linux mode. None of them is an exception.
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
					m.RunUntil(10_000_000) // far more than any of them takes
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
