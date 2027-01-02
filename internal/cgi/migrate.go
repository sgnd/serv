package cgi

import (
	"fmt"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// HasStep reports whether code is a package with a migration step: see
// Start.Migrate.
func HasStep(code []byte) bool {
	if !IsProgram(code) {
		return false
	}
	p, err := unpack(code)
	return err == nil && p.runs[0].step != nil
}

// Migrate implements state.Migrator: it runs the step of the package, with the
// files, the services and the variables its server gets, to its end. Code
// without a step is left alone, and so is a package that cannot be read: that
// becomes the app and fails every request.
func (r *Runner) Migrate(_ [32]byte, code []byte, now uint64, store state.Store) error {
	p, err := unpack(code)
	if err != nil || p.runs[0].step == nil {
		return nil
	}
	files := &tree{store: store, pack: p, starts: true}
	m, err := p.machine([]run{*p.runs[0].step}, files, r.pages())
	if err != nil {
		return err
	}
	if s := services(store); s != nil {
		m.Service = s
	}
	if err := files.fill(); err != nil { // the step may be the first to see a volume
		return err
	}
	m.Printed = state.PrintsTo(store)
	m.SetTime(now)
	limit := r.StepLimit
	if limit == 0 {
		limit = state.MigrateSteps
	}
	m.RunUntil(limit)
	m.KeepFiles()
	switch {
	case m.FilesLost > 0:
		return fmt.Errorf("%d files of the program could not be kept", m.FilesLost)
	case m.Halt == rv.Running:
		return fmt.Errorf("the program did not end in %d steps", limit)
	case m.Halt == rv.Waiting:
		return fmt.Errorf("the program listens on a port, and a step has to end: %s", tail(m.LinuxErrors()))
	case m.Halt != rv.Exited:
		return stopped(m)
	case m.Exit != 0:
		return fmt.Errorf("the program ended with code %d: %s", m.Exit, tail(m.LinuxErrors()))
	}
	return nil
}

// Migrate implements state.Migrator with the runner the code is for.
func (e Either) Migrate(hash [32]byte, code []byte, now uint64, store state.Store) error {
	r := e.Other
	if IsProgram(code) {
		r = e.Program
	}
	if s, ok := r.(state.Migrator); ok {
		return s.Migrate(hash, code, now, store)
	}
	return nil
}
