package cgi

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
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

// Keys implements state.Lister.
func (s scratch) Keys(prefix string) (keys []string, looked int) {
	for key := range s {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, len(s)
}

// sqlScratch is a scratch with a database, empty at first.
type sqlScratch struct {
	scratch
	engine state.SQLEngine
	image  []byte
}

func (s *sqlScratch) SQLSize() int { return len(s.image) }
func (s *sqlScratch) SQLExec(sql string, args []byte) ([]byte, error) {
	image, answer, err := s.engine.Exec(s.image, 0, sql, args)
	if err == nil {
		s.image = image
	}
	return answer, err
}
func (s *sqlScratch) SQLQuery(sql string, args []byte) ([]byte, error) {
	return s.engine.Query(s.image, 0, sql, args)
}

// Compiled starts the program of a package once, here and not on the chain,
// and returns the modules Python compiled for itself while it started. An
// image of Python brings none, and compiling them takes many more steps
// than a start on the nodes may: an app brings them along instead. The
// start is like that on a node of an app without data: its database, of this
// engine, is empty at first. end tells how the start went.
func Compiled(ctx context.Context, code []byte, engine state.SQLEngine) (modules map[string][]byte, end string, err error) {
	p, err := unpack(code)
	if err != nil {
		return nil, "", err
	}
	kept := scratch{}
	m, err := p.load(&tree{store: kept, pack: p, starts: true, modules: true})
	if err != nil {
		return nil, "", err
	}
	m.Room = DefaultPages
	m.Service = services(&sqlScratch{scratch: kept, engine: engine})
	for m.Halt == rv.Running && m.Cycles < compileLimit {
		if err := ctx.Err(); err != nil {
			return nil, "", err
		}
		m.RunUntil(m.Cycles + 50_000_000)
	}
	steps := fmt.Sprintf("%d million steps", m.Cycles/1e6)
	switch m.Halt {
	case rv.Waiting:
		end = "it listens after " + steps
	case rv.Exited:
		end = fmt.Sprintf("it ended with code %d after %s: %s", m.Exit, steps, tail(m.LinuxErrors()))
	case rv.Running:
		end = "it did not finish in " + steps
	default:
		end = fmt.Sprintf("it stopped with fault %d after %s: %s", m.Halt, steps, tail(m.LinuxErrors()))
	}
	modules = map[string][]byte{}
	for key, data := range kept { // also when it failed: what it compiled until then is good
		if path.Base(path.Dir(key)) == "__pycache__" && path.Ext(key) == ".pyc" {
			modules[strings.TrimPrefix(key, filePrefix)] = data
		}
	}
	return modules, end, nil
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
