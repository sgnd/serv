package rv

import (
	"bytes"
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"
)

// The blocks of a file hold what a plain list of bytes would, and a copy
// keeps what it had.
func TestBlocksAreAsPlainBytes(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	for range 30 {
		p, plain := inBlocks(nil), []byte(nil)
		var copied *parts
		var was []byte
		for range 200 {
			pos, n := r.Uint64N(3*BlockSize), r.Uint64N(BlockSize+BlockSize/2)
			if r.IntN(2) == 0 { // near an end of a block
				pos, n = (1+r.Uint64N(3))*BlockSize-r.Uint64N(3), r.Uint64N(6)
			}
			switch r.IntN(5) {
			case 0:
				p.resize(pos)
				plain = append(plain, make([]byte, max(int(pos)-len(plain), 0))...)[:pos]
			case 1:
				copied, was = p.clone(), slices.Clone(plain)
			default:
				data := bytes.Repeat([]byte{byte(1 + r.IntN(255))}, int(n))
				if n == 0 {
					continue
				}
				p.write(data, pos)
				if end := int(pos + n); end > len(plain) {
					plain = append(plain, make([]byte, end-len(plain))...)
				}
				copy(plain[pos:], data)
			}
			if p.size != uint64(len(plain)) || !bytes.Equal(p.bytes(), plain) {
				t.Fatal("other bytes than a plain list")
			}
			if copied != nil && !bytes.Equal(copied.bytes(), was) {
				t.Fatal("a copy changed")
			}
		}
	}
}

// cabinet is a Files that keeps blocks, as the store of an app does.
type cabinet struct {
	shelf
	sizes  map[string]uint64
	blocks map[string][]byte
	wrote  int // bytes
}

func (c *cabinet) key(name string, i int) string { return fmt.Sprint(name, i) }

func (c *cabinet) ReadBlocks(name string) (uint64, [][]byte, bool) {
	size, ok := c.sizes[name]
	var blocks [][]byte
	for i := range int((size + BlockSize - 1) / BlockSize) {
		blocks = append(blocks, c.blocks[c.key(name, i)])
	}
	return size, blocks, ok
}

func (c *cabinet) WriteBlocks(name string, size uint64, blocks [][]byte, changed []bool) error {
	_, had := c.sizes[name]
	for i, b := range blocks {
		if changed[i] || !had {
			blocks[i] = slices.Clone(b)
			c.blocks[c.key(name, i)] = blocks[i]
			c.wrote += len(b)
		}
	}
	c.sizes[name] = size
	delete(c.shelf, name)
	return nil
}

func TestALargeFileIsKeptByItsBlocks(t *testing.T) {
	c := &cabinet{shelf: shelf{"db": []byte("small")}, sizes: map[string]uint64{}, blocks: map[string][]byte{}}
	m := fileMachine(c)
	m.Load(nameAt, []byte("db\x00"))
	const readWrite = 2
	fd := uint64(sys(m, 56, atHere, nameAt, readWrite))
	if ret := sys(m, 46, fd, 3<<20); ret != 0 {
		t.Fatalf("making it 3 MiB long: %d", int64(ret))
	}
	m.write(0x9000, 8, 0x1122334455667788)
	at := func(pos uint64) {
		t.Helper()
		if ret := sys(m, 68, fd, 0x9000, 8, pos); ret != 8 {
			t.Fatalf("writing at %d: %d", pos, int64(ret))
		}
	}
	at(2<<20 - 4) // in two blocks
	if ret := sys(m, 82, fd); ret != 0 {
		t.Fatal("not kept")
	}
	all := c.wrote
	if size := c.sizes["db"]; size != 3<<20 || all > 3*BlockSize {
		t.Errorf("%d bytes kept as %d", size, all)
	}
	before := m.Cycles
	at(100)
	sys(m, 82, fd)
	if n := c.wrote - all; n > BlockSize {
		t.Errorf("a change of 8 bytes wrote %d", n)
	}
	if steps := m.Cycles - before; steps > 12000 {
		t.Errorf("a change of 8 bytes cost %d steps", steps)
	}
	// Another machine finds it all, and the beginning that was there.
	o := fileMachine(c)
	o.Load(nameAt, []byte("db\x00"))
	fd = uint64(sys(o, 56, atHere, nameAt, 0))
	for pos, want := range map[uint64]uint64{2<<20 - 4: 0x1122334455667788, 100: 0x1122334455667788, 0: 0x6c6c616d73, 3<<20 - 8: 0} {
		if n := sys(o, 67, fd, 0x9000, 8, pos); n != 8 {
			t.Fatal(n)
		}
		if v, _ := o.read(0x9000, 8); v != want {
			t.Errorf("at %d: %x, want %x", pos, v, want)
		}
	}
	if size := o.OpenSize(); size > 64<<10 {
		t.Errorf("a file that is only read counts for %d bytes", size)
	}
	// Short again, it is one value again.
	m.Load(nameAt, []byte("db\x00"))
	fd = uint64(sys(m, 56, atHere, nameAt, readWrite))
	sys(m, 46, fd, 3)
	sys(m, 82, fd)
	if got := string(c.shelf["db"]); got != "sma" {
		t.Errorf("cut to %q", got)
	}
	if ret := sys(m, 46, fd, MaxFile+1); int64(ret) != -eFBIG {
		t.Errorf("a file above the limit: %d", int64(ret))
	}
}

// Without blocks a file is at most one value.
func TestAFileWithoutBlocksStaysSmall(t *testing.T) {
	m := fileMachine(shelf{"a": nil})
	m.Load(nameAt, []byte("a\x00"))
	fd := uint64(sys(m, 56, atHere, nameAt, 2))
	if ret := sys(m, 46, fd, MaxIO+1); int64(ret) != -eFBIG {
		t.Errorf("got %d", int64(ret))
	}
}

// What was kept and then removed is held by the program alone.
func TestARemovedFileTakesRoom(t *testing.T) {
	c := &cabinet{shelf: shelf{}, sizes: map[string]uint64{}, blocks: map[string][]byte{}}
	m := fileMachine(c)
	fd := uint64(open(m, "f", 0x42))
	m.Load(0x10000, bytes.Repeat([]byte{1}, MaxIO))
	sys(m, 64, fd, 0x10000, MaxIO)
	sys(m, 82, fd)
	if n := m.OpenSize(); n > 64<<10 {
		t.Errorf("a file that was kept counts for %d bytes", n)
	}
	m.file(fd).gone = true
	if n := m.OpenSize(); n < MaxIO {
		t.Errorf("one that was removed counts for %d bytes", n)
	}
}
