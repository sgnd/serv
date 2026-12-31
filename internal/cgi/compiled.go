package cgi

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// compileLimit is the most steps Compiled takes: a few minutes.
const compileLimit = 20_000_000_000

// maxModules is the most bytes of large modules Compiled brings along: a
// file in blocks can be long and hold nothing.
const maxModules = 256 << 20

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
// engine, is empty at first. listens and end tell how the start went.
func Compiled(ctx context.Context, code []byte, engine state.SQLEngine) (modules map[string][]byte, listens bool, end string, err error) {
	p, err := unpack(code)
	if err != nil {
		return nil, false, "", err
	}
	kept := state.Scratch(engine, 0)
	files := &tree{store: kept, pack: p, starts: true, modules: true}
	m, err := p.load(files, DefaultPages)
	if err != nil {
		return nil, false, "", err
	}
	if err := files.fill(); err != nil {
		return nil, false, "", err
	}
	m.Service = services(kept)
	for m.Halt == rv.Running && m.Cycles < compileLimit {
		if err := ctx.Err(); err != nil {
			return nil, false, "", err
		}
		m.RunUntil(m.Cycles + 50_000_000)
	}
	steps := fmt.Sprintf("%d million steps", m.Cycles/1e6)
	switch m.Halt {
	case rv.Waiting:
		end = fmt.Sprintf("it listens after %s, with %d MiB of memory", steps, used(m)*rv.PageSize>>20)
	case rv.Exited:
		end = fmt.Sprintf("it ended with code %d after %s: %s", m.Exit, steps, tail(m.LinuxErrors()))
	case rv.Running:
		end = "it did not finish in " + steps
	default:
		end = fmt.Sprintf("after %s %v: %s", steps, stopped(m), tail(m.LinuxErrors()))
	}
	for i, c := range m.Containers() {
		name := p.runs[i].Container
		switch {
		case c.Ended && c.Code != 0:
			return nil, false, fmt.Sprintf("the container %s ended with code %d: %s", name, c.Code, tail(m.LinuxErrors())), nil
		case c.Held:
			end += fmt.Sprintf("; %s was not started: what it waits for did not end", name)
		case !c.Ended && !c.Listens:
			end += fmt.Sprintf("; %s runs and listens nowhere", name)
		}
	}
	modules = map[string][]byte{}
	isModule := func(name string) bool {
		return path.Base(path.Dir(name)) == "__pycache__" && path.Ext(name) == ".pyc"
	}
	keys, _ := kept.(state.Lister).Keys(filePrefix)
	for _, key := range keys { // also when it failed: what it compiled until then is good
		if name := strings.TrimPrefix(key, filePrefix); isModule(name) {
			modules[name], _ = kept.Get(key)
		}
	}
	large, _ := kept.(state.Lister).Keys(blockPrefix) // those above rv.BlockSize
	total := uint64(0)
	for _, key := range large {
		name := strings.TrimPrefix(key, blockPrefix)
		if !isModule(name) || strings.Contains(name, "\x00") { // with a zero it is one block of a file
			continue
		}
		size, _ := files.blockSize(name)
		if total += size; total > maxModules {
			break
		}
		modules[name], _ = files.Read(name)
	}
	return modules, m.Halt == rv.Waiting, end, nil
}

// Starts reports whether a package is a server on a node, within the limits
// nodes have.
func Starts(code []byte, engine state.SQLEngine) bool {
	return new(Runner).Start(sha256.Sum256(code), code, 0, state.Scratch(engine, 0))
}

// load is the programs of the package, ready to start without a request,
// when one may take each pages of memory.
func (p *pack) load(files *tree, each int) (*rv.Machine, error) {
	m, err := p.machine(p.runs, files, each)
	if err != nil {
		return nil, err
	}
	m.Front = uint64(p.runs[0].Front)
	return m, nil
}

// machine is these programs of the package, ready to start.
func (p *pack) machine(runs []run, files *tree, each int) (*rv.Machine, error) {
	var programs []rv.Program
	for _, r := range runs {
		env := r.environment([]string{"SERVER_SOFTWARE=serv", "SERV_URL=" + InsideURL})
		if r.Container == "" && !slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "PORT=") }) {
			env = append(env, "PORT="+strconv.Itoa(rv.FrontPort))
		}
		programs = append(programs, rv.Program{Code: r.program, Name: r.name, Args: r.args, Env: env, Folder: r.folder, Root: r.Container, After: r.after, Ready: r.ready})
	}
	return rv.Start(programs, files, p.room(each))
}

// maxRooms is for how many containers an app gets memory: those of one app
// share what they get.
const maxRooms = 4

// room is the most memory the machine of the app may take, in pages, when
// one program may take each.
func (p *pack) room(each int) int { return each * min(len(p.runs), maxRooms) }

// stopped says why a machine did not end well.
func stopped(m *rv.Machine) error {
	switch m.Halt {
	case rv.FaultRoom:
		return fmt.Errorf("the program stopped: it needs more than %d KiB of memory", m.Room*rv.PageSize>>10)
	case rv.FaultDeadlock:
		return errors.New("the program stopped: every part of it waits for another")
	}
	return fmt.Errorf("the program stopped with fault %d at %#x", m.Halt, m.PC)
}

// startLimit is the most steps the programs may take until they listen: as
// with memory, those of one app share what they get.
func (p *pack) startLimit() uint64 { return StartLimit * uint64(min(len(p.runs), maxRooms)) }
