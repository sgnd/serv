package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"math/rand/v2"
	"testing"
)

// Every kind of computer gives the same results, also for numbers with a
// point: CI runs this on two kinds of processors. The value changes only
// when the machine itself does, and then old logs give another state too.
func TestTheSameOnEveryComputer(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	opcodes := []uint32{0x53, 0x53, 0x53, 0x53, 0x43, 0x47, 0x4b, 0x4f, 0x33, 0x3b, 0x13, 0x1b}
	special := []uint64{0, 1 << 63, math.Float64bits(math.Inf(1)), math.Float64bits(math.Inf(-1)), 0x7ff8000000000000, 0x7ff0000000000001, 1,
		math.MaxUint64, 0xffffffff7fc00000, 0xffffffff7f800001, 0xffffffff00000001, 0xffffffff3f800000, math.Float64bits(1), math.Float64bits(1 << 63), math.Float64bits(-0.5)}
	value := func() uint64 {
		switch r.IntN(4) {
		case 0:
			return special[r.IntN(len(special))]
		case 1:
			return 0xffffffff<<32 | r.Uint64()>>32 // a number of 32 bits in a place for 64
		}
		return r.Uint64() >> r.IntN(64)
	}
	h := sha256.New()
	ran := 0
	for range 300_000 {
		op := opcodes[r.IntN(len(opcodes))]
		word := r.Uint32()&^0x7f | op
		if op == 0x53 { // else few of them mean anything
			word = word&0x1ffffff | []uint32{0, 1, 4, 5, 8, 9, 12, 13, 16, 17, 20, 21, 32, 33, 44, 45, 80, 81, 96, 97, 104, 105, 112, 113, 120, 121}[r.IntN(26)]<<25
			if f7 := word >> 25; f7 == 32 || f7 == 33 || f7 == 44 || f7 == 45 || f7 >= 96 { // the second number says what it is
				word = word&^(0x1f<<20) | r.Uint32N(4)<<20
			}
		}
		if op == 0x33 || op == 0x3b {
			word = word&0x1ffffff | []uint32{0, 1, 32}[r.IntN(3)]<<25
		}
		m := linuxMachine(word)
		for i := 1; i < 32; i++ {
			m.X[i], m.F[i] = value(), value()
		}
		m.F[0], m.FCSR = value(), uint64(r.IntN(5))<<5
		m.Step()
		if m.Halt != Running {
			continue
		}
		ran++
		all := binary.BigEndian.AppendUint64(nil, m.PC)
		for i := range m.X {
			all = binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(all, m.X[i]), m.F[i])
		}
		h.Write(binary.BigEndian.AppendUint64(all, m.FCSR))
	}
	if ran < 80_000 {
		t.Errorf("only %d instructions mean something", ran)
	}
	const want = "025a79e03b8a9a7fc71cdb64801db8655bc88ead1ac36a621c9bd041a5bb337b"
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("%d instructions give %s, want %s", ran, got, want)
	}
}
