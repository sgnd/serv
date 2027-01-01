package rv

import (
	"math"
	"math/bits"
)

// Floating point (the F and D extensions), in Linux mode only. It is worked
// out on the bits, in whole numbers: a result is the exact one rounded once,
// and the exception flags follow from what the rounding cut off. The
// processor of the node is never asked how it rounds or what it noticed, so
// results and flags are the same on every kind of computer. Every NaN that
// comes out is the one canonical NaN. Arithmetic is done in
// round-to-nearest-even only; conversions to and from whole numbers have all
// five rounding modes.

const (
	nan64 = 0x7ff8_0000_0000_0000
	nan32 = 0x7fc0_0000
	boxed = 0xffff_ffff_0000_0000 // a single in a 64-bit register has these bits set
)

// The exception flags, as they are in FCSR.
const (
	flagNX = 1 << iota // inexact: the result was rounded
	flagUF             // underflow: it was rounded, and is below the normal numbers
	flagOF             // overflow: it is beyond the largest number
	flagDZ             // a number divided by zero
	flagNV             // invalid: there is no such result
)

// The rounding modes, as instructions and FCSR have them.
const (
	roundEven = iota // to the nearest, and to the even one of two
	roundZero
	roundDown
	roundUp
	roundAway        // to the nearest, and to the one further from 0 of two
	roundDynamic = 7 // in an instruction: the mode is in FCSR
)

// format is a kind of number. Its methods take and give numbers as bits.
type format struct {
	digits uint   // how many a number has, with the first one, which is not written
	bias   int    // what is added to the exponent
	sign   uint64 // the bit of it
	inf    uint64 // what has no end; above it, without the sign, is NaN
	nan    uint64 // the canonical one
	box    uint64 // what is set around it in a register
}

var (
	single = format{digits: 24, bias: 127, sign: 1 << 31, inf: 0x7f80_0000, nan: nan32, box: boxed}
	double = format{digits: 53, bias: 1023, sign: 1 << 63, inf: 0x7ff0_0000_0000_0000, nan: nan64}
)

// in is the number in a register. What is not a single reads as NaN.
func (f *format) in(register uint64) uint64 {
	if register&f.box != f.box {
		return f.nan
	}
	return register &^ f.box
}

// signals gives the flag for an operation that has a signaling NaN among its
// numbers.
func (f *format) signals(numbers ...uint64) uint64 {
	for _, b := range numbers {
		if b&^f.sign > f.inf && b&(f.nan^f.inf) == 0 {
			return flagNV
		}
	}
	return 0
}

// open takes a number apart that is not 0, and not without an end or NaN: it
// is digits/2^63 * 2^exp, and the top bit of digits is set.
func (f *format) open(b uint64) (negative bool, exp int, digits uint64) {
	size := b &^ f.sign
	exp, digits = int(size>>(f.digits-1)), size<<(64-f.digits)
	if exp == 0 { // below the normal numbers
		zeros := bits.LeadingZeros64(digits)
		return b != size, 1 - f.bias - zeros, digits << zeros
	}
	return b != size, exp - f.bias, digits | 1<<63
}

// jam shifts v to the right. The last bit stands for all that was cut off: it
// is set when any of that was.
func jam(v uint64, by uint) uint64 {
	if by >= 64 {
		return b2u(v != 0)
	}
	return v>>by | b2u(v<<(64-by) != 0)
}

// extra is what is added to digits when its last cut bits (1 to 64) are cut
// off: 1 when it is rounded away from 0.
func extra(negative bool, digits uint64, cut uint, mode uint32) uint64 {
	rest, half := digits&(1<<cut-1), uint64(1)<<(cut-1)
	switch mode {
	case roundEven:
		return b2u(rest > half || rest == half && digits>>cut&1 == 1)
	case roundDown:
		return b2u(negative && rest > 0)
	case roundUp:
		return b2u(!negative && rest > 0)
	case roundAway:
		return b2u(rest >= half)
	}
	return 0
}

// round makes a number of what open gives. The last bit of digits may stand
// for more that is cut off, as jam leaves it.
func (f *format) round(negative bool, exp int, digits uint64, mode uint32) (b, flags uint64) {
	cut := 64 - f.digits
	written := exp + f.bias
	tiny := written <= 0
	if tiny {
		// Whether it is below the normal numbers is told after rounding, as if
		// there were no smallest exponent: the largest of these can become the
		// smallest normal number.
		if written == 0 && digits>>cut+extra(negative, digits, cut, mode) == 1<<f.digits {
			tiny = false
		}
		digits, written = jam(digits, uint(1-written)), 1
	}
	// The first digit counts as 1 in the exponent, and so does a carry.
	b = uint64(written-1)<<(f.digits-1) + digits>>cut + extra(negative, digits, cut, mode)
	switch {
	case b >= f.inf:
		b, flags = f.inf, flagOF|flagNX
		if mode == roundZero || mode == roundDown && !negative || mode == roundUp && negative {
			b-- // the largest number
		}
	case digits<<f.digits != 0:
		flags = flagNX | flagUF*b2u(tiny)
	}
	if negative {
		b |= f.sign
	}
	return b, flags
}

// nothing is a sum of 0 whose parts are not both the same zero.
func (f *format) nothing(mode uint32) uint64 { return f.sign * b2u(mode == roundDown) }

// fused is a*b+c, rounded once.
func (f *format) fused(a, b, c uint64, mode uint32) (v, flags uint64) {
	sign := (a ^ b) & f.sign
	sizeA, sizeB, sizeC := a&^f.sign, b&^f.sign, c&^f.sign
	switch {
	case sizeA == f.inf && sizeB == 0 || sizeA == 0 && sizeB == f.inf:
		return f.nan, flagNV // also when c is NaN
	case sizeA > f.inf || sizeB > f.inf || sizeC > f.inf:
		return f.nan, f.signals(a, b, c)
	case sizeA == f.inf || sizeB == f.inf:
		if sizeC == f.inf && c&f.sign != sign {
			return f.nan, flagNV
		}
		return sign | f.inf, 0
	case sizeC == f.inf:
		return c, 0
	case sizeA == 0 || sizeB == 0:
		if sizeC == 0 && c != sign {
			return f.nothing(mode), 0
		}
		return c, 0
	}

	// The product is exact in 128 bits: at least 22 of them are free.
	_, expA, digitsA := f.open(a)
	_, expB, digitsB := f.open(b)
	negative, exp := sign != 0, expA+expB+1
	high, low := bits.Mul64(digitsA, digitsB)
	if high>>63 == 0 {
		high, low, exp = high<<1|low>>63, low<<1, exp-1
	}
	if sizeC == 0 {
		return f.round(negative, exp, high|b2u(low != 0), mode)
	}

	// Both move one bit to the right, to have room for a carry, and the one
	// with the smaller exponent as far as it takes to stand under the other.
	// What it loses is so far below the last digit that one bit says it all.
	otherNegative, otherExp, otherHigh := f.open(c)
	otherLow := uint64(0)
	if otherExp > exp {
		negative, otherNegative = otherNegative, negative
		exp, otherExp = otherExp, exp
		high, low, otherHigh, otherLow = otherHigh, otherLow, high, low
	}
	high, low = jam128(high, low, 1)
	otherHigh, otherLow = jam128(otherHigh, otherLow, uint(exp-otherExp)+1)
	var carry uint64
	if negative == otherNegative {
		low, carry = bits.Add64(low, otherLow, 0)
		high, _ = bits.Add64(high, otherHigh, carry)
	} else {
		low, carry = bits.Sub64(low, otherLow, 0)
		high, carry = bits.Sub64(high, otherHigh, carry)
		if carry != 0 { // the other one was larger
			low, carry = bits.Sub64(0, low, 0)
			high, _ = bits.Sub64(0, high, carry)
			negative = otherNegative
		}
	}
	exp++
	if high == 0 {
		if low == 0 {
			return f.nothing(mode), 0
		}
		high, low, exp = low, 0, exp-64
	}
	zeros := uint(bits.LeadingZeros64(high))
	high, low = high<<zeros|low>>(64-zeros), low<<zeros
	return f.round(negative, exp-int(zeros), high|b2u(low != 0), mode)
}

// jam128 is jam for a number of two parts.
func jam128(high, low uint64, by uint) (uint64, uint64) {
	if by >= 64 {
		high, low, by = 0, high|b2u(low != 0), by-64
	}
	if by >= 64 {
		return 0, b2u(high|low != 0)
	}
	return high >> by, jam(low, by) | high<<(64-by)
}

// add is a+b, as a*1+b.
func (f *format) add(a, b uint64, mode uint32) (v, flags uint64) {
	return f.fused(a, uint64(f.bias)<<(f.digits-1), b, mode)
}

// multiply is a*b: the zero that is added has the sign of the product.
func (f *format) multiply(a, b uint64, mode uint32) (v, flags uint64) {
	return f.fused(a, b, (a^b)&f.sign, mode)
}

func (f *format) divide(a, b uint64, mode uint32) (v, flags uint64) {
	sign := (a ^ b) & f.sign
	sizeA, sizeB := a&^f.sign, b&^f.sign
	switch {
	case sizeA > f.inf || sizeB > f.inf:
		return f.nan, f.signals(a, b)
	case sizeA == sizeB && (sizeA == 0 || sizeA == f.inf):
		return f.nan, flagNV
	case sizeA == f.inf:
		return sign | f.inf, 0
	case sizeB == 0:
		return sign | f.inf, flagDZ
	case sizeA == 0 || sizeB == f.inf:
		return sign, 0
	}
	_, expA, digitsA := f.open(a)
	_, expB, digitsB := f.open(b)
	exp, high, low := expA-expB, digitsA>>1, digitsA<<63
	if digitsA < digitsB { // the quotient is below 1
		exp, high, low = exp-1, digitsA, 0
	}
	quotient, rest := bits.Div64(high, low, digitsB)
	return f.round(sign != 0, exp, quotient|b2u(rest != 0), mode)
}

func (f *format) root(a uint64, mode uint32) (v, flags uint64) {
	switch {
	case a&^f.sign > f.inf:
		return f.nan, f.signals(a)
	case a&^f.sign == 0 || a == f.inf:
		return a, 0
	case a&f.sign != 0:
		return f.nan, flagNV
	}
	// The root of a number from 1 to 4, to the nearest double: IEEE 754 has one
	// answer for that. Its square, in whole numbers, tells whether the true
	// root is that, a little more or a little less. It never lies half way
	// between two numbers.
	const point = 52 // digits of a double behind the first
	_, exp, digits := f.open(a)
	odd := uint(exp & 1)
	digits >>= 63 - point
	near := math.Sqrt(math.Float64frombits(uint64(1023+odd)<<point | digits&(1<<point-1)))
	root := math.Float64bits(near)&(1<<point-1) | 1<<point
	squareHigh, squareLow := bits.Mul64(root, root)
	high, low := digits>>(64-point-odd), digits<<(point+odd)
	root <<= 63 - point
	switch {
	case squareHigh < high || squareHigh == high && squareLow < low:
		root++
	case squareHigh != high || squareLow != low:
		root--
	}
	return f.round(false, exp>>1, root, mode)
}

// from makes a number of kind f of b, which is one of kind g.
func (f *format) from(g *format, b uint64, mode uint32) (v, flags uint64) {
	sign := f.sign * b2u(b&g.sign != 0)
	switch size := b &^ g.sign; {
	case size > g.inf:
		return f.nan, g.signals(b)
	case size == g.inf:
		return sign | f.inf, 0
	case size == 0:
		return sign, 0
	}
	negative, exp, digits := g.open(b)
	return f.round(negative, exp, digits, mode)
}

// fromInt makes a number of a whole number.
func (f *format) fromInt(negative bool, value uint64, mode uint32) (v, flags uint64) {
	if value == 0 {
		return 0, 0
	}
	zeros := bits.LeadingZeros64(value)
	return f.round(negative, 63-zeros, value<<zeros, mode)
}

// toInt rounds to a whole number of one of the four kinds (0: int32,
// 1: uint32, 2: int64, 3: uint64). Out of range gives the nearest end of
// the range, and NaN the largest number, as RISC-V says.
func (f *format) toInt(b uint64, kind, mode uint32) (v, flags uint64) {
	size := b &^ f.sign
	negative := b != size && size <= f.inf
	limit := uint64(math.MaxUint64) // the largest size there is on this side of 0
	if kind < 2 {
		limit = math.MaxUint32
	}
	if kind&1 == 0 {
		limit = limit>>1 + b2u(negative)
	} else if negative {
		limit = 0
	}
	v, flags = limit, flagNV
	if size == 0 {
		v, flags = 0, 0
	} else if size < f.inf {
		if _, exp, digits := f.open(b); exp <= 63 {
			whole, rounded := digits, uint64(0)
			if exp < 63 {
				cut := uint(63 - exp)
				if cut > 64 { // less than a half, however small it is
					digits, cut = 1, 64
				}
				whole = digits>>cut + extra(negative, digits, cut, mode)
				rounded = flagNX * b2u(digits&(1<<cut-1) != 0)
			}
			if whole <= limit {
				v, flags = whole, rounded
			}
		}
	}
	if negative {
		v = -v
	}
	if kind < 2 {
		v = sext32(v)
	}
	return v, flags
}

// rank orders numbers that are not NaN; both zeros have the same.
func (f *format) rank(b uint64) int64 {
	if b&f.sign != 0 {
		return -int64(b &^ f.sign)
	}
	return int64(b)
}

// compare is a<=b, a<b or a==b, by the field f3 of the instruction. The first
// two are invalid with any NaN, the last with a signaling one.
func (f *format) compare(a, b uint64, f3 uint32) (v, flags uint64) {
	if a&^f.sign > f.inf || b&^f.sign > f.inf {
		if f3 == 2 {
			return 0, f.signals(a, b)
		}
		return 0, flagNV
	}
	switch f3 {
	case 0:
		return b2u(f.rank(a) <= f.rank(b)), 0
	case 1:
		return b2u(f.rank(a) < f.rank(b)), 0
	}
	return b2u(f.rank(a) == f.rank(b)), 0
}

// pick is the smaller or the larger of two numbers, and of a number and NaN
// the number.
func (f *format) pick(a, b uint64, larger bool) (v, flags uint64) {
	flags = f.signals(a, b)
	noA, noB := a&^f.sign > f.inf, b&^f.sign > f.inf
	switch {
	case noA && noB:
		return f.nan, flags
	case noA:
		return b, flags
	case noB:
		return a, flags
	case f.rank(a) == f.rank(b): // -0 is below +0
		if larger {
			return a & b, flags
		}
		return a | b, flags
	case (f.rank(a) < f.rank(b)) != larger:
		return a, flags
	}
	return b, flags
}

// class is what fclass tells of a number: one bit.
func (f *format) class(b uint64) uint64 {
	size := b &^ f.sign
	kind := 6
	switch {
	case size > f.inf:
		if f.signals(b) != 0 {
			return 1 << 8
		}
		return 1 << 9
	case size == f.inf:
		kind = 7
	case size == 0:
		kind = 4
	case size < 1<<(f.digits-1): // below the normal numbers
		kind = 5
	}
	if b != size {
		kind = 7 - kind
	}
	return 1 << kind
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
	)
	if opcode == 0x07 || opcode == 0x27 { // loads and stores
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
	}

	if f7&3 > 1 { // half and quad precision: not there
		return 0, false, FaultInstr
	}
	f := &single
	if f7&1 == 1 {
		f = &double
	}
	a, b := f.in(m.F[r1]), f.in(m.F[r2])
	mode := f3
	if mode == roundDynamic {
		mode = uint32(m.FCSR >> 5 & 7)
	}
	rounds := mode <= roundAway  // such a mode exists
	nearest := mode == roundEven // arithmetic is done in this one only
	var v, flags uint64

	if opcode != 0x53 { // a*b+c and its three relatives: -(a*b)+c, and both with -c
		if !nearest {
			return 0, false, FaultInstr
		}
		c := f.in(m.F[in>>27])
		if opcode == 0x4b || opcode == 0x4f {
			a ^= f.sign
		}
		if opcode == 0x47 || opcode == 0x4f {
			c ^= f.sign
		}
		v, flags = f.fused(a, b, c, mode)
		m.F[rd] = v | f.box
		m.FCSR |= flags
		return 0, false, Running
	}

	switch f7 >> 2 {
	case 0, 1, 2, 3, 11:
		if !nearest || f7>>2 == 11 && r2 != 0 {
			return 0, false, FaultInstr
		}
		switch f7 >> 2 {
		case 0:
			v, flags = f.add(a, b, mode)
		case 1:
			v, flags = f.add(a, b^f.sign, mode)
		case 2:
			v, flags = f.multiply(a, b, mode)
		case 3:
			v, flags = f.divide(a, b, mode)
		default:
			v, flags = f.root(a, mode)
		}
	case 4: // sign injection, on the bits
		sign := b & f.sign
		switch f3 {
		case 0:
		case 1:
			sign ^= f.sign
		case 2:
			sign ^= a & f.sign
		default:
			return 0, false, FaultInstr
		}
		v = a&^f.sign | sign
	case 5: // min, max
		if f3 > 1 {
			return 0, false, FaultInstr
		}
		v, flags = f.pick(a, b, f3 == 1)
	case 8: // single to double and back
		switch {
		case f == &double && r2 == 0:
			v, flags = f.from(&single, single.in(m.F[r1]), mode) // exact
		case f == &single && r2 == 1 && nearest:
			v, flags = f.from(&double, m.F[r1], mode)
		default:
			return 0, false, FaultInstr
		}
	case 20:
		if f3 > 2 {
			return 0, false, FaultInstr
		}
		v, flags = f.compare(a, b, f3)
		toX = true
	case 24: // to a whole number
		if !rounds || r2 > 3 {
			return 0, false, FaultInstr
		}
		v, flags = f.toInt(a, r2, mode)
		toX = true
	case 26: // from a whole number
		if !rounds || r2 > 3 {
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
		v, flags = f.fromInt(negative, value, mode)
	case 28: // the bits to an integer register, or the class of the number
		switch {
		case r2 != 0 || f3 > 1:
			return 0, false, FaultInstr
		case f3 == 1:
			v = f.class(a)
		case f == &double:
			v = a
		default:
			v = sext32(m.F[r1])
		}
		toX = true
	case 30: // the bits from an integer register
		if r2 != 0 || f3 != 0 {
			return 0, false, FaultInstr
		}
		v = rs1x &^ f.box
	default:
		return 0, false, FaultInstr
	}
	m.FCSR |= flags
	if toX {
		return v, true, Running
	}
	m.F[rd] = v | f.box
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
