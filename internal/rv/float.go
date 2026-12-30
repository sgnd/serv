package rv

import (
	"math"
	"math/bits"
)

// Floating point (the F and D extensions), in Linux mode only. Every result
// is the correctly rounded IEEE 754 result. Every NaN that comes out is the
// one canonical NaN, so the bits are the same on every kind of computer a
// node may run on. Only round-to-nearest-even is there for arithmetic;
// conversions to and from whole numbers have all five rounding modes. The exception
// flags are not kept.

const (
	nan64 = 0x7ff8_0000_0000_0000
	nan32 = 0x7fc0_0000
	boxed = 0xffff_ffff_0000_0000 // a single in a 64-bit register has these bits set
)

func (m *Machine) getD(r uint32) float64 { return math.Float64frombits(m.F[r]) }

func (m *Machine) setD(r uint32, v float64) {
	if v != v {
		m.F[r] = nan64
		return
	}
	m.F[r] = math.Float64bits(v)
}

func (m *Machine) getS(r uint32) float32 {
	if m.F[r]&boxed != boxed { // not a single: reads as NaN
		return math.Float32frombits(nan32)
	}
	return math.Float32frombits(uint32(m.F[r]))
}

func (m *Machine) setS(r uint32, v float32) {
	b := math.Float32bits(v)
	if v != v {
		b = nan32
	}
	m.F[r] = boxed | uint64(b)
}

// round rounds to a whole number in rounding mode rm. ok is false for a mode
// that does not exist.
func round(v float64, rm uint32) (float64, bool) {
	switch rm {
	case 0:
		return math.RoundToEven(v), true
	case 1:
		return math.Trunc(v), true
	case 2:
		return math.Floor(v), true
	case 3:
		return math.Ceil(v), true
	case 4:
		return math.Round(v), true
	}
	return 0, false
}

// fromInt is a whole number as a number of so many binary digits, rounded
// in mode rm (0 to 4).
func fromInt(negative bool, value uint64, digits int, rm uint32) float64 {
	if cut := bits.Len64(value) - digits; cut > 0 {
		rest, half := value&(1<<cut-1), uint64(1)<<(cut-1)
		value >>= cut
		switch rm {
		case 0: // nearest, and the even one of two
			value += b2u(rest > half || rest == half && value&1 == 1)
		case 2:
			value += b2u(negative && rest > 0)
		case 3:
			value += b2u(!negative && rest > 0)
		case 4: // nearest, and the larger one of two
			value += b2u(rest >= half)
		}
		value <<= cut // 0 when it was the largest there is
		if value == 0 {
			if negative {
				return -(1 << 64)
			}
			return 1 << 64
		}
	}
	if negative {
		return -float64(value)
	}
	return float64(value)
}

// toInt converts to a whole number of one of the four kinds (0: int32,
// 1: uint32, 2: int64, 3: uint64). Out of range gives the nearest end of
// the range, and NaN the largest number, as RISC-V says.
func toInt(v float64, kind uint32) uint64 {
	switch kind {
	case 0:
		switch {
		case v != v || v >= 1<<31:
			return sext32(math.MaxInt32)
		case v < -1<<31:
			return sext32(1 << 31)
		}
		return uint64(int64(int32(v)))
	case 1:
		switch {
		case v != v || v >= 1<<32:
			return ^uint64(0)
		case v <= 0:
			return 0
		}
		return sext32(uint64(uint32(v)))
	case 2:
		switch {
		case v != v || v >= 1<<63:
			return math.MaxInt64
		case v < -1<<63:
			return 1 << 63
		}
		return uint64(int64(v))
	default:
		switch {
		case v != v || v >= 1<<64:
			return ^uint64(0)
		case v <= 0:
			return 0
		case v >= 1<<63:
			return uint64(v-(1<<63)) + 1<<63
		}
		return uint64(v)
	}
}

func minmax(a, b float64, wantMax bool) float64 {
	switch {
	case a != a && b != b:
		return math.NaN()
	case a != a:
		return b
	case b != b:
		return a
	case a == 0 && b == 0: // -0 is below +0
		if math.Signbit(a) != wantMax {
			return a
		}
		return b
	case (a < b) != wantMax:
		return a
	}
	return b
}

func classify(sign bool, isInf, isNaN, isZero, isSubnormal, quiet bool) uint64 {
	switch {
	case isNaN && quiet:
		return 1 << 9
	case isNaN:
		return 1 << 8
	case isInf && sign:
		return 1 << 0
	case isInf:
		return 1 << 7
	case isZero && sign:
		return 1 << 3
	case isZero:
		return 1 << 4
	case isSubnormal && sign:
		return 1 << 2
	case isSubnormal:
		return 1 << 5
	case sign:
		return 1 << 1
	}
	return 1 << 6
}

// fmaS is a*b+c of singles, rounded once. The product is exact in a double.
// The sum may not be: then it is made the odd one of the two doubles around
// it, which is never half way between two singles, so that rounding it to a
// single gives what rounding the exact sum gives.
func fmaS(a, b, c float32) float32 {
	product, addend := float64(a)*float64(b), float64(c)
	sum := product + addend
	if math.IsInf(sum, 0) || sum != sum {
		return float32(sum)
	}
	// What the sum left out, exactly (Knuth's TwoSum).
	added := sum - product
	rest := (product - (sum - added)) + (addend - added)
	if near := math.Float64bits(sum); rest != 0 && near&1 == 0 {
		if (rest > 0) == (sum > 0) {
			near++ // the exact sum is further from 0
		} else {
			near--
		}
		sum = math.Float64frombits(near)
	}
	return float32(sum)
}

// float runs one floating point instruction. x is the value for the integer
// register rd, when toX is set.
func (m *Machine) float(in uint32, rs1x uint64) (x uint64, toX bool, why uint64) {
	var (
		opcode = in & 0x7f
		rd     = in >> 7 & 0x1f
		f3     = in >> 12 & 7
		r1     = in >> 15 & 0x1f
		r2     = in >> 20 & 0x1f
		f7     = in >> 25
		double = f7&1 == 1
	)
	nearest := func() bool { // arithmetic is done in round-to-nearest-even only
		return f3 == 0 || (f3 == 7 && m.FCSR>>5&7 == 0)
	}
	mode := func() uint32 {
		if f3 == 7 {
			return uint32(m.FCSR >> 5 & 7)
		}
		return f3
	}
	switch opcode {
	case 0x07, 0x27: // loads and stores
		if f3 != 2 && f3 != 3 {
			return 0, false, FaultInstr
		}
		size := uint64(1) << f3
		if opcode == 0x07 {
			v, ok := m.read(rs1x+sext(uint64(in>>20), 12), size)
			if !ok {
				return 0, false, FaultMemory
			}
			if size == 4 {
				v |= boxed
			}
			m.F[rd] = v
			return 0, false, Running
		}
		if !m.write(rs1x+sext(uint64(in>>25<<5|in>>7&0x1f), 12), size, m.F[r2]) {
			return 0, false, FaultMemory
		}
		return 0, false, Running
	case 0x43, 0x47, 0x4b, 0x4f: // a*b+c and its three relatives
		if f7&3 > 1 || !nearest() {
			return 0, false, FaultInstr
		}
		r3 := in >> 27
		negProduct, negAddend := opcode == 0x4b || opcode == 0x4f, opcode == 0x47 || opcode == 0x4f
		if double {
			a, b, c := m.getD(r1), m.getD(r2), m.getD(r3)
			if negProduct {
				a = -a
			}
			if negAddend {
				c = -c
			}
			m.setD(rd, math.FMA(a, b, c))
		} else {
			a, b, c := m.getS(r1), m.getS(r2), m.getS(r3)
			if negProduct {
				a = -a
			}
			if negAddend {
				c = -c
			}
			m.setS(rd, fmaS(a, b, c))
		}
		return 0, false, Running
	case 0x53:
	default:
		return 0, false, FaultInstr
	}

	if f7&3 > 1 { // half and quad precision: not there
		return 0, false, FaultInstr
	}
	switch f7 >> 2 {
	case 0, 1, 2, 3, 11: // add, sub, mul, div, sqrt
		if !nearest() || (f7>>2 == 11 && r2 != 0) {
			return 0, false, FaultInstr
		}
		var a, b float64
		if double {
			a, b = m.getD(r1), m.getD(r2)
		} else {
			a, b = float64(m.getS(r1)), float64(m.getS(r2))
		}
		var v float64
		switch f7 >> 2 {
		case 0:
			v = a + b
		case 1:
			v = a - b
		case 2:
			v = a * b
		case 3:
			v = a / b
		default:
			v = math.Sqrt(a)
		}
		if double {
			m.setD(rd, v)
		} else {
			m.setS(rd, float32(v)) // rounding twice is exact for these five
		}
	case 4: // sign injection, on the bits
		if f3 > 2 {
			return 0, false, FaultInstr
		}
		a, b := m.F[r1], m.F[r2]
		top := uint64(1) << 63
		if !double {
			a, b = uint64(math.Float32bits(m.getS(r1))), uint64(math.Float32bits(m.getS(r2)))
			top = 1 << 31
		}
		sign := b & top
		switch f3 {
		case 1:
			sign ^= top
		case 2:
			sign ^= a & top
		}
		v := a&^top | sign
		if !double {
			v |= boxed
		}
		m.F[rd] = v
	case 5: // min, max
		if f3 > 1 {
			return 0, false, FaultInstr
		}
		if double {
			m.setD(rd, minmax(m.getD(r1), m.getD(r2), f3 == 1))
		} else {
			m.setS(rd, float32(minmax(float64(m.getS(r1)), float64(m.getS(r2)), f3 == 1)))
		}
	case 8: // single to double and back
		switch {
		case double && r2 == 0:
			m.setD(rd, float64(m.getS(r1)))
		case !double && r2 == 1 && nearest():
			m.setS(rd, float32(m.getD(r1)))
		default:
			return 0, false, FaultInstr
		}
	case 20: // compare
		var a, b float64
		if double {
			a, b = m.getD(r1), m.getD(r2)
		} else {
			a, b = float64(m.getS(r1)), float64(m.getS(r2))
		}
		switch f3 {
		case 0:
			return b2u(a <= b), true, Running
		case 1:
			return b2u(a < b), true, Running
		case 2:
			return b2u(a == b), true, Running
		}
		return 0, false, FaultInstr
	case 24: // to a whole number
		v := float64(m.getS(r1))
		if double {
			v = m.getD(r1)
		}
		whole, ok := round(v, mode())
		if !ok || r2 > 3 {
			return 0, false, FaultInstr
		}
		return toInt(whole, r2), true, Running
	case 26: // from a whole number
		rm := mode()
		if r2 > 3 || rm > 4 {
			return 0, false, FaultInstr
		}
		value := rs1x
		switch r2 {
		case 0:
			value = sext32(value)
		case 1:
			value = uint64(uint32(value))
		}
		negative := r2&1 == 0 && int64(value) < 0
		if negative {
			value = -value
		}
		if double {
			m.setD(rd, fromInt(negative, value, 53, rm))
		} else {
			m.setS(rd, float32(fromInt(negative, value, 24, rm))) // exact: it has 24 bits
		}
	case 28: // the bits to an integer register, or the class of the number
		if r2 != 0 || f3 > 1 {
			return 0, false, FaultInstr
		}
		if f3 == 0 {
			if double {
				return m.F[r1], true, Running
			}
			return sext32(m.F[r1]), true, Running
		}
		if double {
			b := m.F[r1]
			exp, frac := b>>52&0x7ff, b&(1<<52-1)
			return classify(b>>63 == 1, exp == 0x7ff && frac == 0, exp == 0x7ff && frac != 0, exp == 0 && frac == 0, exp == 0 && frac != 0, frac>>51 == 1), true, Running
		}
		b := math.Float32bits(m.getS(r1))
		exp, frac := b>>23&0xff, b&(1<<23-1)
		return classify(b>>31 == 1, exp == 0xff && frac == 0, exp == 0xff && frac != 0, exp == 0 && frac == 0, exp == 0 && frac != 0, frac>>22 == 1), true, Running
	case 30: // the bits from an integer register
		if r2 != 0 || f3 != 0 {
			return 0, false, FaultInstr
		}
		if double {
			m.F[rd] = rs1x
		} else {
			m.F[rd] = boxed | uint64(uint32(rs1x))
		}
	default:
		return 0, false, FaultInstr
	}
	return 0, false, Running
}

// csr runs a control register instruction. The machine has the floating
// point control register and its two parts, and read-only counters that
// give the steps taken.
func (m *Machine) csr(in uint32, rs1x uint64) (old uint64, why uint64) {
	f3, number, field := in>>12&7, in>>20, in>>15&0x1f
	operand := rs1x
	if f3 >= 5 {
		operand = uint64(field) // the constant forms carry it in the register field
	}
	writes := f3&3 == 1 || field != 0
	var shift, mask uint64
	switch number {
	case 0x001: // fflags
		shift, mask = 0, 0x1f
	case 0x002: // frm
		shift, mask = 5, 7
	case 0x003: // fcsr
		shift, mask = 0, 0xff
	case 0xc00, 0xc01, 0xc02: // cycle, time, instret
		if writes {
			return 0, FaultInstr
		}
		return m.Cycles, Running
	default:
		return 0, FaultInstr
	}
	old = m.FCSR >> shift & mask
	value := old
	switch f3 & 3 {
	case 1:
		value = operand
	case 2:
		value |= operand
	case 3:
		value &^= operand
	default:
		return 0, FaultInstr
	}
	if writes {
		m.FCSR = m.FCSR&^(mask<<shift) | value&mask<<shift
	}
	return old, Running
}
