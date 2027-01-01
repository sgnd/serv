package rv

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"
)

// Every kind of computer gives the same results, also for numbers with a
// point: CI runs this on two kinds of processors. The value changes only
// when the machine itself does, and then old logs give another state too. It
// was worked out outside of Go, by the script that testdata/floats.txt tells
// of, which takes the same steps with exact fractions.
func TestTheSameOnEveryComputer(t *testing.T) {
	r := draw(1)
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
		word := uint32(r.Uint64())&^0x7f | op
		if op == 0x53 { // else few of them mean anything
			word = word&0x1ffffff | []uint32{0, 1, 4, 5, 8, 9, 12, 13, 16, 17, 20, 21, 32, 33, 44, 45, 80, 81, 96, 97, 104, 105, 112, 113, 120, 121}[r.IntN(26)]<<25
			if f7 := word >> 25; f7 == 32 || f7 == 33 || f7 == 44 || f7 == 45 || f7 >= 96 { // the second number says what it is
				word = word&^(0x1f<<20) | uint32(r.IntN(4))<<20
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
	if ran < 130_000 {
		t.Errorf("only %d instructions mean something", ran)
	}
	const want = "d5eaeecbae9fbb09329b7910824de787f646d01f387113e1159f73add417a92e"
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("%d instructions give %s, want %s", ran, got, want)
	}
}

// draw gives numbers that look random (splitmix64). It is written out here so
// that another version of Go draws the same ones.
type draw uint64

func (d *draw) Uint64() uint64 {
	*d += 0x9e3779b97f4a7c15
	z := uint64(*d)
	z = (z ^ z>>30) * 0xbf58476d1ce4e5b9
	z = (z ^ z>>27) * 0x94d049bb133111eb
	return z ^ z>>31
}

func (d *draw) IntN(n int) int { return int(d.Uint64() % uint64(n)) }

// Of two zeros the one with the minus is the smaller.
func TestTheSmallerZero(t *testing.T) {
	for _, width := range []struct{ code, minus, high uint64 }{{0x15, 1 << 63, 0}, {0x14, 1 << 31, 0xffffffff << 32}} {
		plus, minus := width.high, width.high|width.minus
		for _, c := range []struct{ a, b uint64 }{{plus, minus}, {minus, plus}} {
			for largest, want := range []uint64{minus, plus} {
				m := linuxMachine(uint32(width.code)<<25 | 2<<20 | 1<<15 | uint32(largest)<<12 | 3<<7 | 0x53)
				m.F[1], m.F[2] = c.a, c.b
				m.Step()
				if m.F[3] != want {
					t.Errorf("%x of %x and %x: %x, want %x", width.code, c.a, c.b, m.F[3], want)
				}
			}
		}
	}
}
