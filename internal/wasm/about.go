package wasm

import (
	"bytes"
	"slices"
	"strings"
)

// serviceNames are the services an app reaches through the imports of module
// "serv": what stands before the first "_" in the name of the import.
var serviceNames = []string{"blob", "cache", "kv", "queue", "sql"}

// About tells what a module says it needs: the most bytes its memory may
// grow to, and the services it imports a function of, in order. It reads the
// module as it was written and does not judge it: see Check for that.
func About(code []byte) (memory uint64, services []string, err error) {
	if !bytes.HasPrefix(code, header) {
		return 0, nil, malformed("it does not start with the header of version 1")
	}
	r := &reader{b: code, pos: len(header)}
	for r.pos < len(r.b) {
		id := r.byte()
		size := r.u32()
		start := r.pos
		r.skip(size)
		if r.err != nil {
			return 0, nil, r.err
		}
		p := &reader{b: r.b[start:r.pos]}
		switch id {
		case secImport:
			for n := p.u32(); n > 0 && p.err == nil; n-- {
				module, name := string(p.name()), string(p.name())
				if kind := p.byte(); kind != 0 && p.err == nil {
					return 0, nil, refused("an import other than a function: serv gives an app functions only")
				}
				p.u32() // its type
				service, _, _ := strings.Cut(name, "_")
				if module == "serv" && slices.Contains(serviceNames, service) && !slices.Contains(services, service) {
					services = append(services, service)
				}
			}
		case secMemory:
			if p.u32() == 0 {
				break
			}
			limited := p.byte()&1 != 0
			p.u32() // what it starts with
			most := uint32(memoryPages)
			if limited {
				most = min(most, p.u32())
			}
			memory = uint64(most) * (64 << 10)
		}
		if p.err != nil {
			return 0, nil, p.err
		}
	}
	slices.Sort(services)
	return memory, services, nil
}
