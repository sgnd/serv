package rv

import (
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
)

// floatOp is an instruction that takes registers 1, 2 and 3 and writes to 4.
type floatOp struct {
	word     uint32
	from, to *format // nil: integer registers
	rounds   bool    // it has a rounding mode
}

// floatOps are the instructions in testdata/floats.txt.
var floatOps = func() map[string]floatOp {
	ops := map[string]floatOp{
		"fcvt.s.d": {rType(0x20, 1, 1, 0, 4, 0x53), &double, &single, true},
		"fcvt.d.s": {rType(0x21, 0, 1, 0, 4, 0x53), &single, &double, true},
	}
	for name, f := range map[string]*format{".s": &single, ".d": &double} {
		kind := uint32(0)
		if f == &double {
			kind = 1
		}
		for i, op := range []string{"fadd", "fsub", "fmul", "fdiv"} {
			ops[op+name] = floatOp{rType(uint32(i)<<2|kind, 2, 1, 0, 4, 0x53), f, f, true}
		}
		ops["fsqrt"+name] = floatOp{rType(11<<2|kind, 0, 1, 0, 4, 0x53), f, f, true}
		for i, op := range []string{"fmadd", "fmsub", "fnmsub", "fnmadd"} {
			ops[op+name] = floatOp{rType(3<<2|kind, 2, 1, 0, 4, 0x43+4*uint32(i)), f, f, true}
		}
		for i, op := range []string{"fmin", "fmax"} {
			ops[op+name] = floatOp{rType(5<<2|kind, 2, 1, uint32(i), 4, 0x53), f, f, false}
		}
		for i, op := range []string{"fle", "flt", "feq"} {
			ops[op+name] = floatOp{rType(20<<2|kind, 2, 1, uint32(i), 4, 0x53), f, nil, false}
		}
		for i, whole := range []string{".w", ".wu", ".l", ".lu"} {
			ops["fcvt"+whole+name] = floatOp{rType(24<<2|kind, uint32(i), 1, 0, 4, 0x53), f, nil, true}
			ops["fcvt"+name+whole] = floatOp{rType(26<<2|kind, uint32(i), 1, 0, 4, 0x53), nil, f, true}
		}
	}
	return ops
}()

// run gives the result and the flags of op, with field as the rounding mode in
// the instruction and frm as the one in FCSR.
func (op floatOp) run(t *testing.T, args [3]uint64, field, frm uint32) (v, flags uint64) {
	t.Helper()
	m := linuxMachine(op.word | field<<12)
	for i, a := range args {
		if op.from == nil {
			m.X[i+1] = a
		} else {
			m.F[i+1] = a | op.from.box
		}
	}
	m.FCSR = uint64(frm) << 5
	m.Step()
	if m.Halt != Running || m.FCSR>>5 != uint64(frm) {
		t.Fatalf("%#x: halt %d, control register %#x", op.word|field<<12, m.Halt, m.FCSR)
	}
	if op.to == nil {
		return m.X[4], m.FCSR & 0x1f
	}
	if m.F[4]&op.to.box != op.to.box {
		t.Errorf("%#x: the register has %#x, which is not a single", op.word|field<<12, m.F[4])
	}
	return m.F[4] &^ op.to.box, m.FCSR & 0x1f
}

// Results and flags are those that were worked out with exact fractions,
// outside of Go: testdata/floats.txt says how. The mode is taken from the
// instruction, whatever FCSR has, and from FCSR when the instruction says so.
func TestFloatsAreTheExactResultRounded(t *testing.T) {
	table, err := os.ReadFile("testdata/floats.txt")
	if err != nil {
		t.Fatal(err)
	}
	hex := func(text string) uint64 {
		v, err := strconv.ParseUint(text, 16, 64)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	seen := map[string]bool{}
	for line := range strings.Lines(string(table)) {
		row, about, _ := strings.Cut(line, "#")
		if row == "" || row == "\n" {
			continue
		}
		given, wanted, _ := strings.Cut(row, ":")
		words := strings.Fields(given)
		op, known := floatOps[words[0]]
		if !known || len(words) != 4 {
			t.Fatalf("a row that means nothing: %s", line)
		}
		seen[words[0]] = true
		var args [3]uint64
		for i, text := range words[1:] {
			if text != "-" {
				args[i] = hex(text)
			}
		}
		for mode, text := range strings.Fields(wanted) {
			result, flag, _ := strings.Cut(text, "/")
			want, wantFlags := hex(result), hex(flag)
			ways := [][2]uint32{{uint32(mode), uint32(mode+1) % 5}, {roundDynamic, uint32(mode)}}
			if !op.rounds {
				ways = [][2]uint32{{0, roundDown}}
			}
			for _, way := range ways {
				if got, flags := op.run(t, args, way[0], way[1]); got != want || flags != wantFlags {
					t.Errorf("%s, mode %d, %d in the instruction: %x with flags %02x, want %s (%s)", strings.TrimSpace(given), mode, way[0], got, flags, text, strings.TrimSpace(about))
				}
			}
		}
	}
	if len(seen) != len(floatOps) {
		t.Errorf("the table has %d of the %d instructions", len(seen), len(floatOps))
	}
}

// A flag stays until the program takes it away, and frm is left as it is.
func TestFlagsStayUntilTheyAreTaken(t *testing.T) {
	const takeFlags, readAll = 0x001015f3, 0x00302673 // fsflags a1, x0; frcsr a2
	m := linuxMachine(rType(0x0d, 0, 1, 0, 4, 0x53), rType(0x0d, 2, 1, 0, 4, 0x53), rType(0x01, 1, 1, 0, 4, 0x53), takeFlags, readAll)
	m.F[1], m.F[2], m.FCSR = math.Float64bits(1), math.Float64bits(3), roundUp<<5
	for range 5 { // 1/0, 1/3, 1+1
		m.Step()
	}
	if m.Halt != Running || m.X[a1] != flagDZ|flagNX || m.X[a2] != roundUp<<5 {
		t.Errorf("halt %d, flags %#x, want %#x; then the register is %#x, want %#x", m.Halt, m.X[a1], flagDZ|flagNX, m.X[a2], roundUp<<5)
	}
}

// Flags belong to the thread that set them.
func TestEachThreadHasItsOwnFlags(t *testing.T) {
	const stay = 0x6f                                            // j .
	m := linuxMachine(rType(0x0d, 0, 1, 0, 4, 0x53), stay, stay) // fdiv.d f4, f1, f0
	m.F[1] = math.Float64bits(1)
	m.threads = append(m.threads, thread{pc: 0x1008})
	turn := func(to int) {
		for range 4 * quantum {
			if m.Step(); m.current == to {
				return
			}
		}
		t.Fatalf("thread %d gets no turn", to)
	}
	m.Step()
	turn(1)
	if m.FCSR != 0 {
		t.Errorf("the other thread has the flags %#x", m.FCSR)
	}
	turn(0)
	if m.FCSR != flagDZ {
		t.Errorf("the thread that divided has the flags %#x", m.FCSR)
	}
}
