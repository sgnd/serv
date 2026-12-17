package rv

import (
	"bytes"
	"testing"
)

const (
	here53    = 2 | 53<<24 | 127<<32 | 1<<56 // 127.0.0.1:53 as its eight bytes
	elsewhere = 2 | 53<<24 | 8<<32 | 8<<40 | 8<<48 | 8<<56
)

// question asks for the address of a name.
func question(id byte) []byte {
	return []byte("\x00" + string(id) + "\x01\x00\x00\x01\x00\x00\x00\x00\x00\x01" +
		"\x07example\x03com\x00\x00\x01\x00\x01" + "\x00\x00\x29\x04\xd0\x00\x00\x00\x00\x00\x00")
}

// A name nobody knows is told so at once, over every call there is for it.
func TestANameServerKnowsNoNames(t *testing.T) {
	m := loopMachine(nil)
	s := sys(m, 198, 2, 2|nonBlocking)
	if s < 0 {
		t.Fatalf("socket answers %d", s)
	}
	fd := uint64(s)
	const where, from, room, text, message, list = scratch, scratch + 16, scratch + 32, scratch + 64, scratch + 1024, scratch + 1200
	if got := sys(m, 200, fd, where, 16); got != 0 {
		t.Errorf("bind answers %d", got)
	}
	m.write(where, 8, elsewhere)
	if got := sys(m, 203, fd, where, 16); got != -eNETUNREACH {
		t.Errorf("connect to another computer answers %d", got)
	}
	m.Load(text, question(1))
	n := uint64(len(question(1)))
	if got := sys(m, 206, fd, text, n, 0, where, 16); got != -eNETUNREACH {
		t.Errorf("sendto another computer answers %d", got)
	}
	m.write(where, 8, 2|54<<24|127<<32|1<<56)
	if got := sys(m, 206, fd, text, n, 0, where, 16); got != -eCONNREFUSED {
		t.Errorf("sendto another port answers %d", got)
	}
	if got := sys(m, 207, fd, text, 512); got != -eAGAIN {
		t.Errorf("recvfrom without an answer gives %d", got)
	}
	m.write(where, 8, here53)
	want := append([]byte("\x00\x01\x81\x83\x00\x01\x00\x00\x00\x00\x00\x00"), question(1)[12:29]...)
	for i := range byte(2) { // two questions, then two answers
		m.Load(text, question(i+1))
		if got := sys(m, 206, fd, text, n, 0, where, 16); got != int64(n) {
			t.Fatalf("sendto answers %d", got)
		}
	}
	if m.ready(m.sock(fd))&pollIn == 0 {
		t.Error("the answers are not told to a poll")
	}
	k := m.Clone()
	if k.Hash() != m.Hash() {
		t.Error("the copy has another hash")
	}
	for _, m := range []*Machine{m, k} {
		m.write(room, 4, 16)
		if got := sys(m, 207, fd, text, 512, 0, from, room); got != int64(len(want)) || !bytes.Equal(m.bytes(text, uint64(len(want))), want) {
			t.Errorf("recvfrom: %d, %x", got, m.bytes(text, 64))
		}
		if v, _ := m.read(from, 8); v != here53 {
			t.Errorf("it comes from %x", v)
		}
		// recvmsg, into two pieces
		m.write(message, 8, from)
		m.write(message+8, 8, 16)
		m.write(message+16, 8, list)
		m.write(message+24, 8, 2)
		m.write(list, 8, text)
		m.write(list+8, 8, 2)
		m.write(list+16, 8, text+100)
		m.write(list+24, 8, 500)
		if got := sys(m, 212, fd, message, 0); got != int64(len(want)) || !bytes.Equal(m.bytes(text, 2), []byte{0, 2}) || !bytes.Equal(m.bytes(text+100, uint64(len(want)-2)), want[2:]) {
			t.Errorf("recvmsg: %d", got)
		}
		if got := sys(m, 212, fd, message, 0); got != -eAGAIN {
			t.Errorf("recvmsg without an answer gives %d", got)
		}
	}
	// connected, with write and read
	if got := sys(m, 203, fd, where, 16); got != 0 {
		t.Errorf("connect answers %d", got)
	}
	m.Load(text, question(1))
	if got := sys(m, 64, fd, text, n); got != int64(n) {
		t.Errorf("write answers %d", got)
	}
	if got := sys(m, 63, fd, text, 512); got != int64(len(want)) {
		t.Errorf("read answers %d", got)
	}
	last := int64(0)
	for range 1000 {
		m.Load(text, question(1))
		if last = sys(m, 64, fd, text, n); last < 0 {
			break
		}
	}
	if last != -eAGAIN || len(m.sock(fd).in) > maxDatagrams {
		t.Errorf("a socket holds %d bytes, then answers %d", len(m.sock(fd).in), last)
	}
}

func FuzzNoSuchName(f *testing.F) {
	f.Add(question(1))
	f.Add([]byte("\x00\x01\x01\x00\x00\x01\x00\x00\x00\x00\x00\x00\xff"))
	f.Fuzz(func(t *testing.T, b []byte) {
		if a := noSuchName(b); a != nil && (len(a) > len(b) || a[2]&0x80 == 0) {
			t.Errorf("%x is answered with %x", b, a)
		}
	})
}
