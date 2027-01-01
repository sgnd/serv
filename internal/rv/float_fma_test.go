package rv

import (
	"math"
	"math/big"
	"testing"
)

// runFMA runs one fused multiply-add of singles: opcode 0x43 is a*b+c, 0x47
// a*b-c, 0x4b -(a*b)+c and 0x4f -(a*b)-c.
func runFMA(t *testing.T, opcode uint32, a, b, c float32) float32 {
	t.Helper()
	m := linuxMachine(3<<27 | 2<<20 | 1<<15 | 4<<7 | opcode) // f4 from f1, f2 and f3
	for i, v := range []float32{a, b, c} {
		m.F[i+1] = boxed | uint64(math.Float32bits(v))
	}
	m.Step()
	if m.Halt != Running {
		t.Fatalf("%x stopped: %d", opcode, m.Halt)
	}
	return math.Float32frombits(uint32(m.F[4]))
}

// The exact result lies so close to the middle of two singles that a double
// cannot tell it from the middle: rounded to a double first, it goes to the
// wrong one. The values are worked out by hand:
//
//	24929 * 673 = 16777217, half way between 16777216 (even) and 16777218
//	4097 * 4099 = 16793603, half way between 16793602 and 16793604 (even)
//	(1 + 2^-20) * (1 - 2^-20) * 2^-24 = 2^-24 - 2^-64, just under half of
//	the distance from 1 + 2^-23 to 1 + 2^-22 (even)
func TestFusedSinglesRoundOnce(t *testing.T) {
	for _, c := range []struct {
		opcode        uint32
		a, b, c, want float32
	}{
		{0x43, 24929, 673, 0x1p-40, 16777218},
		{0x43, 4097, 4099, -0x1p-40, 16793602},
		{0x43, 0x1.00001p0, 0x1.ffffep-25, 0x1.000002p0, 0x1.000002p0},
		{0x47, 24929, 673, -0x1p-40, 16777218},
		{0x47, 4097, 4099, 0x1p-40, 16793602},
		{0x4b, 24929, 673, -0x1p-40, -16777218},
		{0x4b, 4097, 4099, 0x1p-40, -16793602},
		{0x4f, 24929, 673, 0x1p-40, -16777218},
		{0x4f, 4097, 4099, -0x1p-40, -16793602},
		// Exactly in the middle: the even one, as before.
		{0x43, 24929, 673, 0, 16777216},
		{0x4f, 4097, 4099, 0, -16793604},
	} {
		if got := runFMA(t, c.opcode, c.a, c.b, c.c); got != c.want {
			t.Errorf("%x of %v, %v and %v: %v, want %v", c.opcode, c.a, c.b, c.c, got, c.want)
		}
	}
}

// What has no end, and the sign of 0, are as IEEE 754 says.
func TestFusedSinglesAtTheEdges(t *testing.T) {
	inf, zero := float32(math.Inf(1)), float32(0)
	minus := float32(math.Copysign(0, -1))
	for _, c := range []struct{ a, b, c, want float32 }{
		{math.MaxFloat32, 2, 0, inf},
		{math.MaxFloat32, 2, -math.MaxFloat32, math.MaxFloat32},
		{math.MaxFloat32, 2, -inf, -inf},
		{inf, -1, 5, -inf},
		{1, 1, -1, zero},
		{minus, 1, minus, minus},
		{minus, 1, zero, zero},
		{math.SmallestNonzeroFloat32, 0.5, 0, zero},
		{math.SmallestNonzeroFloat32, 0.5, math.SmallestNonzeroFloat32, 2 * math.SmallestNonzeroFloat32},
	} {
		if got := runFMA(t, 0x43, c.a, c.b, c.c); math.Float32bits(got) != math.Float32bits(c.want) {
			t.Errorf("%v * %v + %v: %v, want %v", c.a, c.b, c.c, got, c.want)
		}
	}
	for _, c := range [][3]float32{{inf, 0, 1}, {inf, 1, -inf}, {float32(math.NaN()), 1, 1}} {
		if got := runFMA(t, 0x43, c[0], c[1], c[2]); math.Float32bits(got) != nan32 {
			t.Errorf("%v: %x, want the one NaN", c, math.Float32bits(got))
		}
	}
}

// Big numbers, which hold every sum exactly, say the same.
func TestFusedSinglesAgreeWithBigNumbers(t *testing.T) {
	r := draw(7)
	drawn := func() float32 {
		// Few digits set make sums that lie in the middle or next to it.
		digits := uint32(r.Uint64()) & uint32(r.Uint64()) & (1<<23 - 1)
		if r.IntN(2) == 0 {
			digits = 1<<r.IntN(23) | 1<<r.IntN(23)
		}
		exponent := uint32(r.IntN(255))
		if r.IntN(4) > 0 {
			exponent = uint32(127 - 30 + r.IntN(60))
		}
		return math.Float32frombits(uint32(r.IntN(2))<<31 | exponent<<23 | digits)
	}
	exact := func(v float32) *big.Float { return new(big.Float).SetPrec(1000).SetFloat64(float64(v)) }
	for range 200_000 {
		a, b, c := drawn(), drawn(), drawn()
		sum := exact(a)
		sum.Mul(sum, exact(b))
		want, _ := sum.Add(sum, exact(c)).Float32()
		v, _ := single.fused(uint64(math.Float32bits(a)), uint64(math.Float32bits(b)), uint64(math.Float32bits(c)), roundEven)
		if got := math.Float32frombits(uint32(v)); got != want {
			t.Fatalf("%x * %x + %x: %x, want %x", a, b, c, got, want)
		}
	}
}
