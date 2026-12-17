package rv

import (
	"encoding/binary"
	"slices"
)

// A socket of UDP reaches nobody but a name server of this computer, and
// that one knows no names: those there are stand in /etc/hosts. So a program
// that looks up a name of another computer is told at once that there is no
// such name, and does not wait for an answer until its time is up.

const (
	namesPort    = 53
	maxQuestion  = 512
	maxDatagrams = 8 << 10 // bytes that wait to be read on one socket
)

// datagram is every way to send and to receive on a socket of UDP. What
// waits in s.in is each datagram behind its length.
func (m *Machine) datagram(s *socket) uint64 {
	const read, write, sendto, recvfrom, recvmsg = 63, 64, 206, 207, 212
	const flagAtOnce = 0x40 // MSG_DONTWAIT
	call, addr, n := m.X[17], m.X[11], m.X[12]
	pieces := [][2]uint64{{addr, n}}
	var name, nameLen, flags uint64
	switch call {
	case sendto, recvfrom:
		name, nameLen, flags = m.X[14], m.X[15], m.X[13]
	case read, write:
	default: // recvmsg, sendmsg(socket, message, flags)
		if !inMemory(addr, 56) {
			return failed(eINVAL)
		}
		flags = n
		name, _ = m.read(addr, 8)
		list, _ := m.read(addr+16, 8)
		count, _ := m.read(addr+24, 8)
		if count > 16 || !inMemory(list, 16*count) {
			return failed(eINVAL)
		}
		pieces = nil
		for i := range count {
			at, _ := m.read(list+16*i, 8)
			size, _ := m.read(list+16*i+8, 8)
			pieces = append(pieces, [2]uint64{at, size})
		}
		nameLen, _ = m.read(addr+8, 4)
	}
	for _, p := range pieces {
		if !inMemory(p[0], p[1]) {
			return failed(eINVAL)
		}
	}

	if call == read || call == recvfrom || call == recvmsg {
		if len(s.in) == 0 {
			if s.waits && flags&flagAtOnce == 0 {
				m.retry(0)
			}
			return failed(eAGAIN)
		}
		size := int(binary.BigEndian.Uint16(s.in))
		answer := s.in[2 : 2+size]
		s.in = append([]byte{}, s.in[2+size:]...)
		m.charge(uint64(size + len(s.in)))
		var got uint64
		for _, p := range pieces { // what does not fit is lost, as on Linux
			part := min(p[1], uint64(len(answer)))
			m.Load(p[0], answer[:part])
			answer = answer[part:]
			got += part
		}
		switch call {
		case recvfrom:
			m.address(name, nameLen, namesPort, 0)
		case recvmsg:
			m.address(name, addr+8, namesPort, 0)
			m.write(addr+40, 8, 0) // nothing beside it
			m.write(addr+48, 4, 0)
		}
		return got
	}

	port := s.peer
	if name != 0 {
		to, ok := m.read(name, 8)
		if !ok || nameLen < 16 {
			return failed(eINVAL)
		}
		if to&0xffff != 2 || to>>32 != 127|1<<24 {
			return failed(eNETUNREACH)
		}
		port = to>>16&0xff<<8 | to>>24&0xff
	}
	var question []byte
	for _, p := range pieces {
		if uint64(len(question))+p[1] > maxQuestion {
			return failed(eCONNREFUSED)
		}
		question = append(question, m.bytes(p[0], p[1])...)
	}
	answer := noSuchName(question)
	if port != namesPort || answer == nil {
		return failed(eCONNREFUSED)
	}
	if len(s.in)+2+len(answer) > maxDatagrams {
		return failed(eAGAIN)
	}
	m.charge(uint64(len(question)))
	m.grew(uint64(2 + len(answer)))
	s.in = append(binary.BigEndian.AppendUint16(s.in, uint16(len(answer))), answer...)
	m.happened(s)
	return uint64(len(question))
}

// noSuchName is the answer of a name server that does not know the name in
// question, or nil when that is no question.
func noSuchName(question []byte) []byte {
	const head = 12
	if len(question) < head || question[2]&0x80 != 0 || binary.BigEndian.Uint16(question[4:]) != 1 {
		return nil
	}
	end := head
	for end < len(question) && question[end] != 0 {
		end += int(question[end]) + 1
	}
	end += 1 + 4 // the empty label; kind and class
	if end > len(question) {
		return nil
	}
	answer := slices.Clone(question[:end])
	answer[2] = answer[2]&0x79 | 0x80 // an answer, whole, to the same kind of question
	answer[3] = 0x80 | 3              // it looked everywhere; there is no such name
	clear(answer[6:head])             // no records
	return answer
}
