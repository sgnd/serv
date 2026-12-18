package node

import (
	"errors"
	"io"
	"sort"
)

// pieces reads parts one after another as one file, without putting them
// together in memory.
type pieces struct {
	parts [][]byte
	ends  []int64 // where each part ends in the file
	at    int64
}

func newPieces(parts [][]byte) *pieces {
	p := &pieces{parts: parts, ends: make([]int64, len(parts))}
	size := int64(0)
	for i, part := range parts {
		size += int64(len(part))
		p.ends[i] = size
	}
	return p
}

func (p *pieces) size() int64 {
	if len(p.ends) == 0 {
		return 0
	}
	return p.ends[len(p.ends)-1]
}

func (p *pieces) Read(b []byte) (n int, err error) {
	if len(b) == 0 {
		return 0, nil
	}
	i := sort.Search(len(p.ends), func(i int) bool { return p.ends[i] > p.at })
	if i == len(p.ends) {
		return 0, io.EOF
	}
	from := int64(len(p.parts[i])) - (p.ends[i] - p.at)
	n = copy(b, p.parts[i][from:])
	p.at += int64(n)
	return n, nil
}

func (p *pieces) Seek(offset int64, whence int) (int64, error) {
	switch whence {
	case io.SeekCurrent:
		offset += p.at
	case io.SeekEnd:
		offset += p.size()
	}
	if offset < 0 {
		return 0, errors.New("a place before the file")
	}
	p.at = offset
	return offset, nil
}
