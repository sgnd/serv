package rv

import "strings"

// A socket of the local family has the name of a file instead of a port.
// The name is there as long as the socket is: it is not kept with the files.

const (
	familyLocal = 1
	maxLocal    = 110 // bytes of such an address: the family, and a name
	eDESTADDR   = 89
)

// localName reads the address of a local socket. A name that begins with a
// zero is none of a file: it is one of its container all the same.
func (m *Machine) localName(addr, length uint64) (name string, wrong uint64) {
	family, _ := m.read(addr, 2)
	switch {
	case length <= 2 || length > maxLocal || !inMemory(addr, length):
		return "", eINVAL
	case family != familyLocal:
		return "", eAFNOSUPPORT
	}
	raw := string(m.bytes(addr+2, length-2))
	if raw[0] == 0 {
		return "\x00" + m.rooted(raw[1:]), 0
	}
	raw, _, _ = strings.Cut(raw, "\x00")
	return m.nameOf(atFolder, []byte(raw))
}

// named is the socket of this name, or nil.
func (m *Machine) named(name string) *socket {
	if name == "" || m.locals == 0 {
		return nil
	}
	_, socks := m.walk()
	for _, s := range socks {
		if s.path == name {
			return s
		}
	}
	return nil
}

func (m *Machine) bindLocal(s *socket, addr, length uint64) uint64 {
	name, wrong := m.localName(addr, length)
	switch {
	case wrong != 0:
		return failed(wrong)
	case s.kind != sockPlain || s.path != "":
		return failed(eINVAL)
	case name == "" || m.named(name) != nil || name[0] != 0 && m.exists(name):
		return failed(eADDRINUSE)
	}
	s.path = name
	m.locals++
	return 0
}

func (m *Machine) connectLocal(s *socket, addr, length uint64) uint64 {
	name, wrong := m.localName(addr, length)
	if wrong != 0 {
		return failed(wrong)
	}
	to := m.named(name)
	switch {
	case to == nil && (name == "" || name[0] == 0 || m.exists(name)):
		return failed(eCONNREFUSED)
	case to == nil:
		return failed(eNOENT)
	case to.kind != sockListening:
		return failed(eCONNREFUSED)
	case len(to.queue) >= maxQueue:
		if s.waits {
			m.retry(0)
		}
		return failed(eAGAIN)
	}
	m.join(s, to)
	return 0
}

// localAddress writes the address of a local socket; one without a name has
// the family alone.
func (m *Machine) localAddress(addr, lenAddr uint64, name string) {
	if addr == 0 || !inMemory(lenAddr, 4) {
		return
	}
	address := []byte{familyLocal, 0}
	if name != "" && name[0] != 0 {
		address = append(append(append(address, '/'), m.seen(name)...), 0)
	}
	room, _ := m.read(lenAddr, 4)
	if room = min(room, uint64(len(address))); inMemory(addr, room) {
		m.Load(addr, address[:room])
	}
	m.write(lenAddr, 4, uint64(len(address)))
}
