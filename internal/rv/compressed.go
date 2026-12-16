package rv

// expand turns a 16-bit instruction of the C extension (RV64C) into the
// 32-bit instruction it stands for. It reports false for an encoding the
// machine does not have.
func expand(c uint16) (uint32, bool) {
	var (
		x    = uint32(c)
		bit  = func(n uint) uint32 { return x >> n & 1 }
		bits = func(hi, lo uint) uint32 { return x >> lo & (1<<(hi-lo+1) - 1) }
		rdP  = 8 + bits(4, 2) // the three-bit register fields name x8 to x15
		rs1P = 8 + bits(9, 7)
		rd   = bits(11, 7)
		rs2  = bits(6, 2)
		imm6 = uint32(int32(bit(12)<<5|bits(6, 2)) << 26 >> 26) // sign-extended
	)
	const sp = 2
	iType := func(imm, rs1, f3, rd, op uint32) uint32 { return imm&0xfff<<20 | rs1<<15 | f3<<12 | rd<<7 | op }
	sType := func(imm, rs2, rs1, f3, op uint32) uint32 {
		return imm>>5&0x7f<<25 | rs2<<20 | rs1<<15 | f3<<12 | imm&0x1f<<7 | op
	}
	rType := func(f7, rs2, rs1, f3, rd, op uint32) uint32 {
		return f7<<25 | rs2<<20 | rs1<<15 | f3<<12 | rd<<7 | op
	}
	bType := func(imm, rs2, rs1, f3 uint32) uint32 {
		return imm>>12&1<<31 | imm>>5&0x3f<<25 | rs2<<20 | rs1<<15 | f3<<12 | imm>>1&0xf<<8 | imm>>11&1<<7 | 0x63
	}
	jType := func(imm, rd uint32) uint32 {
		return imm>>20&1<<31 | imm>>1&0x3ff<<21 | imm>>11&1<<20 | imm>>12&0xff<<12 | rd<<7 | 0x6f
	}

	switch x&3 | x>>13<<2 {
	// ---- quadrant 0 ----
	case 0 | 0<<2: // c.addi4spn
		imm := bits(12, 11)<<4 | bits(10, 7)<<6 | bit(6)<<2 | bit(5)<<3
		return iType(imm, sp, 0, rdP, 0x13), imm != 0
	case 0 | 1<<2: // c.fld
		return iType(bits(12, 10)<<3|bits(6, 5)<<6, rs1P, 3, rdP, 0x07), true
	case 0 | 2<<2: // c.lw
		return iType(bits(12, 10)<<3|bit(6)<<2|bit(5)<<6, rs1P, 2, rdP, 0x03), true
	case 0 | 3<<2: // c.ld
		return iType(bits(12, 10)<<3|bits(6, 5)<<6, rs1P, 3, rdP, 0x03), true
	case 0 | 5<<2: // c.fsd
		return sType(bits(12, 10)<<3|bits(6, 5)<<6, rdP, rs1P, 3, 0x27), true
	case 0 | 6<<2: // c.sw
		return sType(bits(12, 10)<<3|bit(6)<<2|bit(5)<<6, rdP, rs1P, 2, 0x23), true
	case 0 | 7<<2: // c.sd
		return sType(bits(12, 10)<<3|bits(6, 5)<<6, rdP, rs1P, 3, 0x23), true

	// ---- quadrant 1 ----
	case 1 | 0<<2: // c.addi (c.nop when rd is x0)
		return iType(imm6, rd, 0, rd, 0x13), true
	case 1 | 1<<2: // c.addiw
		return iType(imm6, rd, 0, rd, 0x1b), rd != 0
	case 1 | 2<<2: // c.li
		return iType(imm6, 0, 0, rd, 0x13), true
	case 1 | 3<<2:
		if rd == sp { // c.addi16sp
			imm := uint32(int32(bit(12)<<9|bit(6)<<4|bit(5)<<6|bits(4, 3)<<7|bit(2)<<5) << 22 >> 22)
			return iType(imm, sp, 0, sp, 0x13), imm != 0
		}
		return imm6<<12 | rd<<7 | 0x37, imm6 != 0 // c.lui
	case 1 | 4<<2:
		shamt := bit(12)<<5 | bits(6, 2)
		switch bits(11, 10) {
		case 0: // c.srli
			return iType(shamt, rs1P, 5, rs1P, 0x13), true
		case 1: // c.srai
			return iType(0x400|shamt, rs1P, 5, rs1P, 0x13), true
		case 2: // c.andi
			return iType(imm6, rs1P, 7, rs1P, 0x13), true
		}
		switch bit(12)<<2 | bits(6, 5) {
		case 0: // c.sub
			return rType(0x20, rdP, rs1P, 0, rs1P, 0x33), true
		case 1: // c.xor
			return rType(0, rdP, rs1P, 4, rs1P, 0x33), true
		case 2: // c.or
			return rType(0, rdP, rs1P, 6, rs1P, 0x33), true
		case 3: // c.and
			return rType(0, rdP, rs1P, 7, rs1P, 0x33), true
		case 4: // c.subw
			return rType(0x20, rdP, rs1P, 0, rs1P, 0x3b), true
		case 5: // c.addw
			return rType(0, rdP, rs1P, 0, rs1P, 0x3b), true
		}
		return 0, false
	case 1 | 5<<2: // c.j
		imm := bit(12)<<11 | bit(11)<<4 | bits(10, 9)<<8 | bit(8)<<10 | bit(7)<<6 | bit(6)<<7 | bits(5, 3)<<1 | bit(2)<<5
		return jType(uint32(int32(imm)<<20>>20), 0), true
	case 1 | 6<<2, 1 | 7<<2: // c.beqz, c.bnez
		imm := bit(12)<<8 | bits(11, 10)<<3 | bits(6, 5)<<6 | bits(4, 3)<<1 | bit(2)<<5
		return bType(uint32(int32(imm)<<23>>23), 0, rs1P, x>>13&1), true

	// ---- quadrant 2 ----
	case 2 | 0<<2: // c.slli
		return iType(bit(12)<<5|bits(6, 2), rd, 1, rd, 0x13), true
	case 2 | 1<<2: // c.fldsp
		return iType(bit(12)<<5|bits(6, 5)<<3|bits(4, 2)<<6, sp, 3, rd, 0x07), true
	case 2 | 2<<2: // c.lwsp
		return iType(bit(12)<<5|bits(6, 4)<<2|bits(3, 2)<<6, sp, 2, rd, 0x03), rd != 0
	case 2 | 3<<2: // c.ldsp
		return iType(bit(12)<<5|bits(6, 5)<<3|bits(4, 2)<<6, sp, 3, rd, 0x03), rd != 0
	case 2 | 4<<2:
		switch {
		case bit(12) == 0 && rs2 == 0: // c.jr
			return iType(0, rd, 0, 0, 0x67), rd != 0
		case bit(12) == 0: // c.mv
			return rType(0, rs2, 0, 0, rd, 0x33), true
		case rs2 == 0 && rd == 0: // c.ebreak
			return 0x00100073, true
		case rs2 == 0: // c.jalr
			return iType(0, rd, 0, 1, 0x67), true
		}
		return rType(0, rs2, rd, 0, rd, 0x33), true // c.add
	case 2 | 5<<2: // c.fsdsp
		return sType(bits(12, 10)<<3|bits(9, 7)<<6, rs2, sp, 3, 0x27), true
	case 2 | 6<<2: // c.swsp
		return sType(bits(12, 9)<<2|bits(8, 7)<<6, rs2, sp, 2, 0x23), true
	case 2 | 7<<2: // c.sdsp
		return sType(bits(12, 10)<<3|bits(9, 7)<<6, rs2, sp, 3, 0x23), true
	}
	return 0, false
}
