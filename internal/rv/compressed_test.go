package rv

import "testing"

// Short instructions as an assembler writes them, and the long instruction
// each one stands for.
func TestShortInstructionsExpand(t *testing.T) {
	for _, c := range []struct {
		name  string
		short uint16
		long  uint32
	}{
		{"c.nop", 0x0001, 0x00000013},
		{"c.addi4spn a0, sp, 8", 0x0028, 0x00810513},
		{"c.ld a0, 0(a1)", 0x6188, 0x0005b503},
		{"c.sd a0, 0(a1)", 0xe188, 0x00a5b023},
		{"c.li a0, 1", 0x4505, 0x00100513},
		{"c.addi sp, -16", 0x1141, 0xff010113},
		{"c.addiw a0, 1", 0x2505, 0x0015051b},
		{"c.lui a0, 1", 0x6505, 0x00001537},
		{"c.sub a0, a1", 0x8d0d, 0x40b50533},
		{"c.j 0", 0xa001, 0x0000006f},
		{"c.beqz a0, 0", 0xc101, 0x00050063},
		{"c.slli a0, 1", 0x0506, 0x00151513},
		{"c.ldsp ra, 8(sp)", 0x60a2, 0x00813083},
		{"c.sdsp ra, 8(sp)", 0xe406, 0x00113423},
		{"c.jr ra", 0x8082, 0x00008067},
		{"c.mv a0, a1", 0x852e, 0x00b00533},
		{"c.add a0, a1", 0x952e, 0x00b50533},
		{"c.ebreak", 0x9002, 0x00100073},
	} {
		got, ok := expand(c.short)
		if !ok || got != c.long {
			t.Errorf("%s (%#04x) = %#08x, %v; want %#08x", c.name, c.short, got, ok, c.long)
		}
	}
	for _, short := range []uint16{0x0000, 0x2001 /* c.addiw to x0 */, 0x6001 /* c.lui of 0 */, 0x8002 /* c.jr x0 */} {
		if got, ok := expand(short); ok {
			t.Errorf("%#04x is not an instruction, but expands to %#08x", short, got)
		}
	}
}

// Outside Linux mode the machine has no short instructions: the judge on
// the chain does not know them.
func TestShortInstructionsAreForLinuxModeOnly(t *testing.T) {
	m := &Machine{PC: 0x1000}
	m.Load(0x1000, []byte{0x05, 0x45, 0, 0}) // c.li a0, 1
	m.Step()
	if m.Halt != FaultInstr {
		t.Errorf("halt %d, want an instruction fault", m.Halt)
	}
}
