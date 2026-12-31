package state

import (
	"crypto/sha256"
	"errors"
	"fmt"
)

// Reporter is a Starter that can say how the start of an app went.
type Reporter interface {
	// Unready says why the code that was started last does not wait for
	// requests: it ended with an error, stopped, or took too long. It is nil
	// for code that waits, and for code that ended well, which is started for
	// every request.
	Unready(codeHash [32]byte, code []byte) error
}

// become makes code, whose SHA-256 is sum, the app at the second now, and
// starts it.
func (m *Machine) become(sum [32]byte, code []byte, now uint64) {
	m.set(pApp+"code", code)
	m.set(pApp+"hash", sum[:])
	m.data.del(pApp + "process") // of the code that was the app before
	if s, ok := m.Runner.(Starter); ok {
		tx := &overlay{m: m, writes: make(map[string][]byte), now: now}
		if start(s, sum, code, now, tx) {
			tx.commit()
		}
	}
}

// Try says what would come of code as the app, at the second now, with the
// data as it is: it becomes the app of a picture of this machine, which is
// thrown away. The machine stays as it is.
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
	p.become(sha256.Sum256(code), code, now)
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
