package node

import (
	"bytes"
	"io"
	"testing"
	"testing/iotest"
)

func TestPiecesReadAsOneFile(t *testing.T) {
	for _, parts := range [][][]byte{nil, {nil}, {[]byte("one"), nil, []byte("two"), []byte("3")}, {bytes.Repeat([]byte("ab"), 5000), []byte("c")}} {
		if err := iotest.TestReader(newPieces(parts), bytes.Join(parts, nil)); err != nil {
			t.Errorf("%d parts: %v", len(parts), err)
		}
	}
	p := newPieces([][]byte{[]byte("abc"), []byte("def")})
	if _, err := p.Seek(-1, io.SeekStart); err == nil {
		t.Error("a place before the file is taken")
	}
}
