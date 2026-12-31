package wasm

import (
	"slices"
	"testing"
)

// aboutSection is a section of a module: its id, its size and its content.
func aboutSection(id byte, content ...byte) []byte {
	return append([]byte{id, byte(len(content))}, content...)
}

// What a module says it needs is read from its imports and its memory: a
// service once, whatever it imports of it; and no more memory than a node
// gives.
func TestAboutAModule(t *testing.T) {
	imports := []byte{5}
	for _, i := range [][2]string{{"serv", "sql_result"}, {"serv", "kv_get"}, {"serv", "kv_set"}, {"serv", "now"}, {"other", "queue_push"}} {
		imports = append(append(imports, byte(len(i[0]))), i[0]...)
		imports = append(append(imports, byte(len(i[1]))), i[1]...)
		imports = append(imports, 0, 0) // a function of type 0
	}
	module := func(sections ...[]byte) []byte { return append(slices.Clone(header), slices.Concat(sections...)...) }
	for _, c := range []struct {
		name     string
		code     []byte
		memory   uint64
		services []string
	}{
		{"nothing", module(), 0, nil},
		{"a memory with a limit", module(aboutSection(secMemory, 1, 1, 2, 3)), 3 << 16, nil},
		{"a memory without one", module(aboutSection(secMemory, 1, 0, 2)), 128 << 20, nil},
		{"a limit above that of a node", module(aboutSection(secMemory, 1, 1, 2, 0x80, 0x80, 0x04)), 128 << 20, nil},
		{"services", module(aboutSection(secImport, imports...)), 0, []string{"kv", "sql"}},
	} {
		memory, services, err := About(c.code)
		if err != nil || memory != c.memory || !slices.Equal(services, c.services) {
			t.Errorf("%s: %d bytes, %q, %v; want %d, %q", c.name, memory, services, err, c.memory, c.services)
		}
	}

	// One that ends too early is an error wherever it ends, but between two
	// sections, where it is a module.
	first := aboutSection(secImport, imports...)
	whole := module(first, aboutSection(secMemory, 1, 1, 2, 3))
	for n := range len(whole) {
		_, _, err := About(whole[:n])
		if between := n == len(header) || n == len(header)+len(first); (err == nil) != between {
			t.Errorf("the first %d bytes: %v", n, err)
		}
	}
	if _, _, err := About(module(aboutSection(secImport, 1, 0, 0, 2, 0, 1))); err == nil {
		t.Error("the import of a memory is taken")
	}
}
