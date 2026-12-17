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
// the name the program is given for itself): the ELF file, and its
// arguments. As Linux does, a file that begins with "#!" is started by the
// program it names, with at most one argument, and its own name after that.
// read gives a file by its name.
func FindProgram(read func(name string) ([]byte, bool), name string, args []string) ([]byte, []string, error) {
	for range maxScripts + 1 {
		code, ok := read(name)
		if !ok {
			return nil, nil, fmt.Errorf("%w %q", errNoProgram, name)
		}
		line, script := bytes.CutPrefix(code, []byte("#!"))
		if !script {
			return code, args, nil
		}
		line, _, _ = bytes.Cut(line[:min(len(line), 256)], []byte("\n"))
		text := strings.Trim(string(line), " \t\r")
		by, arg := text, ""
		if i := strings.IndexAny(text, " \t"); i >= 0 {
			by, arg = text[:i], strings.Trim(text[i:], " \t")
		}
		if by == "" {
			return nil, nil, fmt.Errorf("%q names no program after \"#!\"", name)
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
	return nil, nil, errors.New("a script is started by a script, and that one by another, too many times")
}

var errNoProgram = errors.New("there is no program")

// exec is execve: the program is replaced by another one. It keeps its
// number, its standard files and the folder it is in; other files and
// connections are closed, as fcntl told, and its other threads end.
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
		args = []string{name}
	}
	worked := func() {
		if w, ok := m.Files.(Worker); ok {
			m.Cycles += w.Work()
		}
	}
	read := func(file string) ([]byte, bool) {
		if !strings.HasPrefix(file, "/") {
			file = m.Folder + "/" + file
		}
		data, ok := m.Files.Read(strings.TrimPrefix(path.Clean("/"+file), "/"))
		m.Cycles += callSteps
		m.charge(uint64(len(data)))
		return data, ok
	}
	program, args, err := FindProgram(read, "/"+name, args)
	worked()
	switch {
	case errors.Is(err, errNoProgram):
		return answer(eNOENT)
	case err != nil:
		return answer(eNOEXEC)
	}
	for _, f := range m.files { // what it wrote, the next program can read
		if f != nil {
			m.flush(f)
		}
	}

	next := &Machine{Linux: true, Files: m.Files, Room: m.Room}
	err = next.begin(program, args, env)
	worked()
	m.Cycles += next.Cycles
	if err != nil {
		return answer(eNOEXEC)
	}
	// What was read and written so far stays, in the memory of the machine.
	for n, p := range m.pages {
		at := n << pageBits
		if at >= InputBase && at < InputBase+MaxIO || at >= OutputBase && at < OutputBase+MaxIO {
			next.pages[n] = p
			if m.mine[n] {
				next.mine[n] = true
			}
		}
	}
	for _, note := range []uint64{kInputRead, kInputSize, kOutputLen, kRandomCount} {
		next.write(note, 8, m.kernel(note))
	}
	m.pages, m.mine = next.pages, next.mine
	clear(m.near[:])
	m.X, m.PC, m.F, m.FCSR = next.X, next.PC, next.F, 0
	m.threads, m.current, m.reserved, m.again, m.resched = next.threads, 0, 0, false, false
	m.files, m.net = nil, nil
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
