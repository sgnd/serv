package wasm

import (
	"bytes"
	"fmt"

	"github.com/sgnd/serv/internal/state"
)

// stepName is the export that is the migration step of an app: a function
// without parameters and results. The rewrite refuses anything else under this
// name.
const stepName = "serv_migrate"

// HasStep reports whether code is a module with a migration step. It reads the
// names of the exports alone: whether the step can run is for Check, and for
// Migrate.
func HasStep(code []byte) bool {
	if !bytes.HasPrefix(code, header) {
		return false
	}
	r := &reader{b: code, pos: len(header)}
	for r.pos < len(r.b) {
		id, size := r.byte(), r.u32()
		start := r.pos
		r.skip(size)
		if r.err != nil {
			return false
		}
		if id != secExport {
			continue
		}
		p := &reader{b: r.b[start:r.pos]}
		for n := p.u32(); n > 0 && p.err == nil; n-- {
			name := p.name()
			p.byte() // its kind
			p.u32()  // its index
			if p.err == nil && string(name) == stepName {
				return true
			}
		}
	}
	return false
}

// Migrate implements state.Migrator: it runs the step of a module, in an
// instance of its own, with the services of the app, at the second now. There
// is no request: the step finds an empty one, without headers, from the
// account zero. What it answers is dropped, unless it fails: then it is the
// reason. Code without a step is left alone, and is not compiled for this.
// Code that has one and cannot run has a step that failed.
func (r *Runtime) Migrate(hash [32]byte, code []byte, now uint64, store state.Store) error {
	if !HasStep(code) {
		return nil
	}
	c := &call{req: state.Request{Time: now}, store: store, limit: state.MigrateSteps}
	_, err := r.invoke(hash, code, stepName, c)
	if err != nil && len(c.response) > 0 {
		return fmt.Errorf("the step says %.300q: %w", c.response, err)
	}
	return err
}
