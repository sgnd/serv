package cgi

import (
	"path"
	"strings"

	"github.com/sgnd/serv/internal/rv"
)

// compileLimit is the most steps Compiled takes: a few minutes.
const compileLimit = 20_000_000_000

// scratch is a store that is thrown away.
type scratch map[string][]byte

func (s scratch) Get(key string) ([]byte, bool)      { v, ok := s[key]; return v, ok }
func (s scratch) Set(key string, value []byte) error { s[key] = value; return nil }
func (s scratch) Del(key string) error               { delete(s, key); return nil }

// HoldsPython reports whether code is a package with Python in it.
func HoldsPython(code []byte) bool {
	p, err := unpack(code)
	if err != nil {
		return false
	}
	for name := range p.files {
		if path.Ext(name) == ".py" {
			return true
		}
	}
	return false
}

// Compiled starts the program of a package once, here and not on the chain,
// and returns the modules Python compiled for itself while it started. An
// image of Python brings none, and compiling them takes many more steps
// than a start on the nodes may: an app brings them along instead. It also
// returns how many steps the start took.
func Compiled(code []byte) (map[string][]byte, uint64, error) {
	p, err := unpack(code)
	if err != nil {
		return nil, 0, err
	}
	kept := scratch{}
	m, err := p.load(&tree{store: kept, pack: p})
	if err != nil {
		return nil, 0, err
	}
	m.RunUntil(compileLimit) // it may also end or fail: what it compiled until then is good
	out := map[string][]byte{}
	for key, data := range kept {
		if path.Ext(key) == ".pyc" {
			out[strings.TrimPrefix(key, filePrefix)] = data
		}
	}
	return out, m.Cycles, nil
}

// load is the program of the package, ready to start without a request.
func (p *pack) load(files *tree) (*rv.Machine, error) {
	env := p.environment([]string{"SERVER_SOFTWARE=serv", "SERV_URL=" + InsideURL})
	port := false
	for _, e := range env {
		port = port || strings.HasPrefix(e, "PORT=")
	}
	if !port {
		env = append(env, "PORT=8080")
	}
	m, err := rv.LoadELF(p.program, p.args, env, nil, files)
	if err != nil {
		return nil, err
	}
	m.Folder = p.folder
	return m, nil
}
