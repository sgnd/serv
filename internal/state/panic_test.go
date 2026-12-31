package state

import (
	"errors"
	"fmt"
	"syscall"
	"testing"
)

type broken struct{ with any }

func (b broken) Run([32]byte, []byte, Request, Store) ([]byte, error) { panic(b.with) }

// A mistake of the app's code is a failed call; a computer without memory
// is not: it stops.
func TestAPanicOfThisComputerIsNoAnswer(t *testing.T) {
	if _, err := run(broken{"index"}.Run, [32]byte{}, nil, Request{}, nil); err == nil {
		t.Error("a runner that broke answered")
	}
	defer func() {
		if recover() != syscall.ENOMEM {
			t.Error("a computer without memory went on")
		}
	}()
	_, _ = run(broken{syscall.ENOMEM}.Run, [32]byte{}, nil, Request{}, nil)
}

// A runner that says this computer failed it stops the node too.
func TestARunnerThatSaysThisComputerFailedStops(t *testing.T) {
	failed := fmt.Errorf("%w: no runtime: %w", ErrThisComputer, errors.New("out of maps"))
	defer func() {
		if recover() != failed {
			t.Error("a node whose computer failed the runner went on")
		}
	}()
	_, _ = run(broken{failed}.Run, [32]byte{}, nil, Request{}, nil)
}
