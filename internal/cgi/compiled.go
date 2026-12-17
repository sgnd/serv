package cgi

import (
	"context"
	"fmt"
	"path"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// compileLimit is the most steps Compiled takes: a few minutes.
const compileLimit = 20_000_000_000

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
// than a start on the nodes may: an app brings them along instead. The
// start is like that on a node of an app without data: its database, of this
// engine, is empty at first. end tells how the start went.
func Compiled(ctx context.Context, code []byte, engine state.SQLEngine) (modules map[string][]byte, end string, err error) {
	p, err := unpack(code)
	if err != nil {
		return nil, "", err
	}
	kept := state.Scratch(engine, 0)
	m, err := p.load(&tree{store: kept, pack: p, starts: true, modules: true})
	if err != nil {
		return nil, "", err
	}
	m.Room = DefaultPages
	m.Service = services(kept)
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
	keys, _ := kept.(state.Lister).Keys(filePrefix)
	for _, key := range keys { // also when it failed: what it compiled until then is good
		if path.Base(path.Dir(key)) == "__pycache__" && path.Ext(key) == ".pyc" {
			modules[strings.TrimPrefix(key, filePrefix)], _ = kept.Get(key)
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
