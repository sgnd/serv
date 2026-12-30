package rv

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"strings"
)

const (
	atFolder = 1<<64 - 100 // AT_FDCWD: a name starts where the program is
	// maxArgs is the most bytes of arguments and environment a program hands
	// to another.
	maxArgs = 128 << 10
	// textSteps is what each argument costs beside its bytes: once when it
	// is read, once when it is given to the program.
	textSteps = 60
	// maxScripts is how many times "#!" may lead to another script.
	maxScripts = 4
)

// FindProgram finds what to start for the file name with args (the first is
// the name the program is given for itself): the ELF file, its arguments,
// and the name of that file. As Linux does, a file that begins with "#!" is started by the
// program it names, with at most one argument, and its own name after that.
// read gives a file by its name.
func FindProgram(read func(name string) ([]byte, bool), name string, args []string) (code []byte, its []string, file string, err error) {
	for range maxScripts + 1 {
		code, ok := read(name)
		if !ok {
			return nil, nil, "", fmt.Errorf("%w %q", errNoProgram, name)
		}
		line, script := bytes.CutPrefix(code, []byte("#!"))
		if !script {
			return code, args, name, nil
		}
		line, _, _ = bytes.Cut(line[:min(len(line), 256)], []byte("\n"))
		text := strings.Trim(string(line), " \t\r")
		by, arg := text, ""
		if i := strings.IndexAny(text, " \t"); i >= 0 {
			by, arg = text[:i], strings.Trim(text[i:], " \t")
		}
		if by == "" {
			return nil, nil, "", fmt.Errorf("%q names no program after \"#!\"", name)
		}
		next := []string{by}
		if arg != "" {
			next = append(next, arg)
		}
		next = append(next, name)
		if len(args) > 1 {
			next = append(next, args[1:]...)
		}
		name, args = by, next
	}
	return nil, nil, "", errors.New("a script is started by a script, and that one by another, too many times")
}

var errNoProgram = errors.New("there is no program")

// readProgram reads the file of a program. One that is larger than the room
// for it is none: a file of zeros can be large and cost little.
func readProgram(files Files, name string, room int) ([]byte, bool) {
	if aboveRoom(files, name, room) {
		return nil, false
	}
	return files.Read(name)
}

// aboveRoom reports whether a file that Files keeps in blocks is larger than
// room pages. Room 0 is no limit.
func aboveRoom(files Files, name string, room int) bool {
	b, can := files.(Blocks)
	if !can || room <= 0 {
		return false
	}
	size, _, large := b.ReadBlocks(name)
	return large && size > uint64(room)*PageSize
}

// exec is execve: the program of a process is replaced by another one. The
// process keeps its number, the folder it is in, and the files and sockets
// that are not marked to be closed; its other threads end.
func (m *Machine) exec(nameAt, argsAt, envAt uint64) bool {
	answer := func(wrong uint64) bool {
		m.X[10] = failed(wrong)
		return true
	}
	if m.Files == nil {
		return answer(eNOENT)
	}
	name, wrong := m.fileName(atFolder, nameAt)
	if wrong != 0 {
		return answer(wrong)
	}
	var total uint64
	args, wrong := m.texts(argsAt, &total)
	if wrong != 0 {
		return answer(wrong)
	}
	env, wrong := m.texts(envAt, &total)
	if wrong != 0 {
		return answer(wrong)
	}
	if len(args) == 0 {
		args = []string{m.seen(name)}
	}
	worked := func() {
		if w, ok := m.Files.(Worker); ok {
			m.Cycles += w.Work()
		}
	}
	read := func(file string) ([]byte, bool) {
		if !strings.HasPrefix(file, "/") {
			file = "/" + m.Folder + "/" + file
		}
		data, ok := readProgram(m.Files, m.rooted(strings.TrimPrefix(path.Clean(file), "/")), m.Room)
		m.Cycles += CallSteps
		m.charge(uint64(len(data)))
		return data, ok
	}
	program, args, file, err := FindProgram(read, "/"+m.seen(name), args)
	worked()
	switch {
	case errors.Is(err, errNoProgram):
		return answer(eNOENT)
	case err != nil:
		return answer(eNOEXEC)
	}
	m.flushAll() // what it wrote, the next program can read
	if !strings.HasPrefix(file, "/") {
		file = "/" + m.Folder + "/" + file
	}

	next := &Machine{Linux: true, Files: m.Files, Room: m.Room}
	next.self().root = m.self().root
	err = next.begin(program, args, env)
	worked()
	m.Cycles += next.Cycles
	if err != nil {
		return answer(eNOEXEC)
	}
	p := m.self()
	for fd := range p.numbers {
		if p.numbers[fd].closes {
			m.close(p, uint64(fd))
		}
	}
	m.Cycles += uint64(len(p.numbers)+len(m.threads)) / 4
	for i := range m.threads {
		if t := &m.threads[i]; m.owner(t) == p && i != m.current {
			m.dropThread(i)
		}
	}
	mask, pending := m.threads[m.current].mask, m.threads[m.current].pending
	m.threads[m.current] = thread{dead: true}
	m.current = int(p.id) - 1
	m.threads[m.current] = thread{process: p, mask: mask, pending: pending}
	for i := range p.actions { // its handlers went with it
		if p.actions[i].handler != ignored {
			p.actions[i] = action{}
		}
	}
	m.freeThreads()
	m.leave(p)
	p.runs = path.Clean(file)
	m.pages, m.mine = next.pages, next.mine
	m.X, m.PC, m.F, m.FCSR = next.X, next.PC, next.F, 0
	m.reserved, m.again, m.resched = 0, false, false
	m.recount()
	if m.Room > 0 && m.Pages() > m.Room {
		m.Halt = FaultRoom
	}
	if next.Halt != Running {
		m.Halt = next.Halt
	}
	m.Cycles++
	m.ran = 0
	return false // the step ends here: it does not go on to the next instruction
}

// texts reads a list of texts: addresses, 0 at its end. What is wrong with
// it is told as an error number.
func (m *Machine) texts(list uint64, total *uint64) (texts []string, wrong uint64) {
	for ; list != 0; list += 8 {
		at, ok := m.read(list, 8)
		if !ok {
			return nil, eFAULT
		}
		if at == 0 {
			break
		}
		m.Cycles += textSteps
		var text []byte
		for ; ; at++ {
			b, ok := m.read(at, 1)
			if !ok {
				return nil, eFAULT
			}
			if b == 0 {
				break
			}
			m.Cycles++
			if *total++; *total > maxArgs {
				return nil, eE2BIG
			}
			text = append(text, byte(b))
		}
		if *total += 8; *total > maxArgs {
			return nil, eE2BIG
		}
		texts = append(texts, string(text))
	}
	return texts, 0
}
