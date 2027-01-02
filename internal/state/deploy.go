package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
)

// version is code that was the app, and its SHA-256. No code: there was none.
type version struct {
	hash [32]byte
	code []byte
}

// ErrNotBefore means that the code a rollback names is not the one that was
// the app before the one that is. It changes nothing.
var ErrNotBefore = errors.New("the code to go back to is not the one that ran before the code of now")

// backMark begins what is deployed to bring back the code before. It is
// deployed as code is, in a part and a commit, so that it is no new kind of
// entry: a node that does not know it takes it for the code of the app, which
// it cannot run, and fails every request instead of going on with other code
// than the other nodes. That holds until the next deploy only: from then on
// such a node answers again, from data that lacks those requests, and does not
// say so. So every node of an app has to know it before it is used.
const backMark = "serv-back 1\n"

// BackTo is what is deployed to bring back the code of this hash, when that
// ran before the code that is the app.
func BackTo(hash [32]byte) []byte { return fmt.Appendf(nil, "%s%x\n", backMark, hash) }

// backTo reads what BackTo wrote. Other bytes, also when only a letter
// differs, are code.
func backTo(code []byte) (hash [32]byte, ok bool) {
	if len(code) != len(backMark)+2*len(hash)+1 {
		return hash, false
	}
	if _, err := hex.Decode(hash[:], code[len(backMark):len(code)-1]); err != nil {
		return hash, false
	}
	return hash, bytes.Equal(code, BackTo(hash))
}

// Before tells the code that was the app before the one that is: its hash and
// its size. ok is false when there was no other.
func (m *Machine) Before() (hash [32]byte, size int, ok bool) {
	return m.before.hash, len(m.before.code), m.before.code != nil
}

// take makes what a deploy wrote the app at the second now: code of this
// SHA-256, once its migration step did its work, or the code before when it is
// what BackTo writes. That one runs no step: it had its own when it was new.
func (m *Machine) take(sum [32]byte, code []byte, now uint64) error {
	if back, ok := backTo(code); ok {
		if m.before.code == nil || m.before.hash != back {
			return ErrNotBefore
		}
		sum, code = back, m.before.code
	} else if err := m.migrate(sum, code, now); err != nil {
		return err
	}
	m.become(sum, code, now)
	return nil
}

// Reporter is a Starter that can say how the start of an app went.
type Reporter interface {
	// Unready says why the code that was started last does not wait for
	// requests: it ended with an error, stopped, or took too long. It is nil
	// for code that waits, and for code that ended well, which is started for
	// every request.
	Unready(codeHash [32]byte, code []byte) error
}

// Migrator is a Runner whose apps can bring a step that changes what is
// stored, for code that wants it in another shape. Migrate runs it, before the
// code becomes the app; it does nothing for code without one. What the step
// wrote to store is kept when Migrate gives no error. Like Run it must do the
// same on every node.
type Migrator interface {
	Migrate(codeHash [32]byte, code []byte, now uint64, store Store) error
}

// ErrMigration means that the migration step of the code that was deployed
// failed: the code did not become the app, and nothing the step did was kept.
var ErrMigration = errors.New("the migration step of the code failed; the code before goes on with its data as it was")

// migrate runs the step of code, all of it or nothing.
func (m *Machine) migrate(sum [32]byte, code []byte, now uint64) error {
	s, ok := m.Runner.(Migrator)
	if !ok {
		return nil
	}
	tx := &overlay{m: m, writes: make(map[string][]byte), now: now, printing: m.listen()}
	err := step(s, sum, code, now, tx)
	m.heard(tx.printing, RunMigrate, now)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrMigration, err)
	}
	tx.commit()
	return nil
}

// step runs the step of code. One that makes the runner panic has failed.
func step(s Migrator, sum [32]byte, code []byte, now uint64, store Store) (err error) {
	defer func() {
		if p := recover(); p != nil {
			OfThisComputer(p)
			err = errors.New("the step broke the runner")
		}
	}()
	return s.Migrate(sum, code, now, store)
}

// become makes code, whose SHA-256 is sum, the app at the second now, and
// starts it.
func (m *Machine) become(sum [32]byte, code []byte, now uint64) {
	if was, ok := m.AppHash(); ok && was != sum { // the same code again leaves the one before as it is
		m.before = version{was, m.data.at(pApp + "code")}
	}
	m.set(pApp+"code", code)
	m.set(pApp+"hash", sum[:])
	m.data.del(pApp + "process") // of the code that was the app before
	if s, ok := m.Runner.(Starter); ok {
		tx := &overlay{m: m, writes: make(map[string][]byte), now: now, printing: m.listen()}
		keep := start(s, sum, code, now, tx)
		m.heard(tx.printing, RunStart, now)
		if keep {
			tx.commit()
		}
	}
}

// Try says what would come of code as the app, at the second now, with the
// data as it is: it becomes the app of a picture of this machine, which is
// thrown away. The machine stays as it is. What BackTo writes is taken for
// the code it brings back.
//
// payload is a question for the code, in the form of a call, and answer what
// it says. Without one, code is asked for "/" when it does not wait for
// requests after its start, since a program that is started for every request
// may end with an error when there is none.
func (m *Machine) Try(code, payload []byte, now uint64) (answer []byte, err error) {
	if m.Runner == nil {
		if len(payload) > 0 {
			return nil, errors.New("this machine has no runner, so the code cannot be asked anything")
		}
		return nil, nil
	}
	p := m.Picture()
	p.trial = true
	if err := p.take(sha256.Sum256(code), code, now); err != nil {
		return nil, err
	}
	hash, _ := p.AppHash()
	running, _ := p.AppCode()
	var unready error
	if r, ok := p.Runner.(Reporter); ok {
		unready = r.Unready(hash, running)
	}
	if len(payload) == 0 {
		if unready == nil {
			return nil, nil
		}
		payload = []byte("GET /\n")
	}
	answer, err = p.Query(payload, nil, now)
	if err != nil && unready != nil {
		err = fmt.Errorf("it does not start: %w; and a request fails: %w", unready, err)
	}
	return answer, err
}
