package rv

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

// buildGuest builds the program in testdata/guest for a target; build does
// so for any in testdata, with the Go compiler that runs the tests.
func buildGuest(t *testing.T, env ...string) string {
	t.Helper()
	return build(t, "guest", env...)
}

func build(t *testing.T, name string, env ...string) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a program: skipped in short mode")
	}
	out := filepath.Join(t.TempDir(), name)
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./testdata/"+name)
	cmd.Env = append(os.Environ(), env...)
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the guest: %v\n%s", err, text)
	}
	return out
}

func linuxGuest(t *testing.T) []byte {
	t.Helper()
	program, err := os.ReadFile(buildGuest(t, "GOOS=linux", "GOARCH=riscv64", "CGO_ENABLED=0"))
	if err != nil {
		t.Fatal(err)
	}
	return program
}

const guestInput = "the quick brown fox\njumps over the lazy dog\nThe End\n"

const guestLimit = 2_000_000_000

func runGuest(t *testing.T, program []byte, args []string, input string) *Machine {
	t.Helper()
	m, err := LoadELF(program, args, nil, []byte(input), nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	unknown := map[uint64]int{}
	m.OnUnknownCall = func(n uint64) { unknown[n]++ }
	m.Run(guestLimit)
	if len(unknown) > 0 {
		t.Logf("system calls the machine does not know, with how often: %v", unknown)
	}
	return m
}

// An ordinary Go program, built for Linux, prints in the machine what it
// prints on this computer.
func TestLinuxProgramRunsAsOnARealComputer(t *testing.T) {
	native := exec.Command(buildGuest(t), "one", "two")
	native.Stdin = bytes.NewReader([]byte(guestInput))
	want, err := native.Output()
	if err != nil {
		t.Fatalf("running the guest on this computer: %v", err)
	}

	m := runGuest(t, linuxGuest(t), []string{"guest", "one", "two"}, guestInput)
	if m.Halt != Exited || m.Exit != 0 {
		t.Fatalf("halt %d, exit %d after %d steps at pc %#x; output %q", m.Halt, m.Exit, m.Cycles, m.PC, m.LinuxOutput())
	}
	if got := m.LinuxOutput(); !bytes.Equal(got, want) {
		t.Errorf("the machine printed\n%s\nthis computer printed\n%s", got, want)
	}
	t.Logf("%d steps", m.Cycles)
}

func TestLinuxProgramExitCode(t *testing.T) {
	m := runGuest(t, linuxGuest(t), []string{"guest", "fail"}, "")
	if m.Halt != Exited || m.Exit != 3 {
		t.Errorf("halt %d, exit %d; want an exit with code 3", m.Halt, m.Exit)
	}
}

// Two runs of the same program on the same input are the same machine at
// every point compared, although the program has threads and reads the
// clock. Another input gives another machine.
func TestLinuxRunsAreTheSameEveryTime(t *testing.T) {
	program := linuxGuest(t)
	start := func(input string) *Machine {
		m, err := LoadELF(program, []string{"guest"}, nil, []byte(input), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	a, b := start(guestInput), start(guestInput)
	if a.Hash() != b.Hash() {
		t.Fatal("two fresh machines differ")
	}
	for a.Halt == Running && a.Cycles < guestLimit {
		a.Run(250_000)
		b.Run(250_000)
		if a.Hash() != b.Hash() {
			t.Fatalf("the runs differ after %d steps", a.Cycles)
		}
	}
	if a.Halt != Exited {
		t.Fatalf("halt %d after %d steps", a.Halt, a.Cycles)
	}
	c := start(guestInput + "x\n")
	c.Run(guestLimit)
	if c.Hash() == a.Hash() {
		t.Error("another input ended in the same machine")
	}
}

func TestLoadELFRefusesWhatItCannotRun(t *testing.T) {
	self, err := os.ReadFile(os.Args[0]) // a program for this computer
	if err != nil {
		t.Fatal(err)
	}
	for name, program := range map[string][]byte{
		"not a program":        []byte("#!/bin/sh\necho hi\n"),
		"empty":                nil,
		"for another computer": self,
	} {
		if _, err := LoadELF(program, nil, nil, nil, nil, 0); err == nil {
			t.Errorf("%s: loaded", name)
		}
	}
	if _, err := LoadELF(linuxGuest(t), nil, nil, make([]byte, MaxIO+1), nil, 0); err == nil {
		t.Error("input above the limit: loaded")
	}
}

// The prices of work that is not an instruction are fixed numbers. Another
// runtime charges the same for the same work, and a node that has other
// numbers comes to another state.
func TestThePricesOfTheMachineAreFixed(t *testing.T) {
	if CallSteps != 50 || PageSteps != 128 || BytesAStep != 16 {
		t.Errorf("a system call costs %d steps, a page %d, and a step moves %d bytes", uint64(CallSteps), uint64(PageSteps), uint64(BytesAStep))
	}
	m := &Machine{}
	m.charge(1600)
	m.charge(15) // less than a step, cut off
	if m.Cycles != 100 {
		t.Errorf("1615 bytes cost %d steps, want 100", m.Cycles)
	}
}

// A machine in Linux mode has more state than the judge on the chain knows.
func TestLinuxModeHasNoWitness(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("Witness answered for a machine in Linux mode")
		}
	}()
	(&Machine{Linux: true}).Witness()
}
