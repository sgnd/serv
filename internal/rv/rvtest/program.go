// Package rvtest makes small programs for serv's machine, for tests of the
// code that takes them: packages, images, deploys.
package rvtest

import "encoding/binary"

// RISCV is the machine of 64-bit RISC-V in the header of an ELF file.
const RISCV = 243

// Program is a Linux program of one segment, the whole file, for the
// processor named by machine (RISCV for serv's). It exits with code 0. When
// loader is not empty, it names that program to link it.
func Program(machine uint16, loader string) []byte {
	le := binary.LittleEndian
	b := make([]byte, 64)
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 3) // it can be anywhere
	le.PutUint16(b[18:], machine)
	le.PutUint32(b[20:], 1)
	le.PutUint64(b[24:], 64) // it starts right after this header
	le.PutUint16(b[52:], 64)
	le.PutUint16(b[54:], 56)
	b = le.AppendUint32(b, 0x05d00893) // li a7, 93 (exit)
	b = le.AppendUint32(b, 0x00000513) // li a0, 0
	b = le.AppendUint32(b, 0x00000073) // ecall
	segments := [][3]uint64{{1, 0, 0}} // its kind, where it is and its size: load the whole file
	if loader != "" {
		segments = append(segments, [3]uint64{3, uint64(len(b)), uint64(len(loader) + 1)}) // the name of its loader
		b = append(b, loader+"\x00"...)
	}
	le.PutUint64(b[32:], uint64(len(b))) // the list of segments is at the end
	le.PutUint16(b[56:], uint16(len(segments)))
	size := uint64(len(b) + 56*len(segments))
	for _, s := range segments {
		segment := make([]byte, 56)
		le.PutUint32(segment, uint32(s[0]))
		le.PutUint32(segment[4:], 5) // read and run
		le.PutUint64(segment[8:], s[1])
		if s[0] == 1 {
			s[2] = size
		}
		le.PutUint64(segment[32:], s[2])
		le.PutUint64(segment[40:], s[2])
		b = append(b, segment...)
	}
	return b
}
