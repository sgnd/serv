// Package node runs one app: it follows the app's log on a chain, keeps the
// state the log produces, serves reads from that state and sends writes to
// the chain. A node holds nothing that cannot be rebuilt from the chain.
package node

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// ErrDiverged means the entries a node read do not hash to the head the chain
// reports: the source of the entries lied or the node skipped one.
var ErrDiverged = errors.New("log does not match the chain head")

const readBatch = 256

type Node struct {
	chain  chain.Chain
	app    chain.AppID
	sender chain.Address

	mu      sync.Mutex
	machine state.Machine
	next    uint64     // seq of the next entry to apply
	head    chain.Hash // head of the applied entries
}

// New returns a node for app on c. runner runs the app's code; nil gives a
// node that serves the built-in services only and refuses calls to an app.
func New(c chain.Chain, app chain.AppID, sender chain.Address, runner state.Runner) *Node {
	return &Node{chain: c, app: app, sender: sender, machine: state.Machine{Runner: runner}}
}

// Deploy writes code to the log in parts and makes it the app. Every node
// that follows the log then runs the same code.
func (n *Node) Deploy(ctx context.Context, code []byte) ([32]byte, error) {
	if len(code) == 0 || len(code) > state.MaxApp {
		return [32]byte{}, fmt.Errorf("app code must be 1 to %d bytes", state.MaxApp)
	}
	for part := range slices.Chunk(code, state.MaxValue) {
		if _, err := n.Write(ctx, state.EncodeAppChunk(part)); err != nil {
			return [32]byte{}, fmt.Errorf("writing the code: %w", err)
		}
	}
	sum := sha256.Sum256(code)
	if _, err := n.Write(ctx, state.EncodeAppCommit(sum)); err != nil {
		return [32]byte{}, fmt.Errorf("committing the code: %w", err)
	}
	return sum, nil
}

// Status is where a node stands.
type Status struct {
	Applied uint64     // entries applied
	Head    chain.Hash // head of the applied log
	Root    chain.Hash // root of the state
}

func (n *Node) Status() Status {
	n.mu.Lock()
	defer n.mu.Unlock()
	return Status{Applied: n.next, Head: n.head, Root: n.machine.Root()}
}

// Sync applies every entry the chain holds that the node has not applied yet.
func (n *Node) Sync(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, _, err := n.syncLocked(ctx, 0, false)
	return err
}

// Write appends data to the app's log, applies the log up to that entry and
// returns what the entry gave back.
func (n *Node) Write(ctx context.Context, data []byte) (state.Result, error) {
	// The lock is held across the chain call so the result of this entry is
	// captured when it is applied. A real chain needs a result table instead.
	n.mu.Lock()
	defer n.mu.Unlock()
	e, err := n.chain.Append(ctx, n.app, n.sender, data)
	if err != nil {
		return state.Result{}, fmt.Errorf("appending to the log: %w", err)
	}
	res, applyErr, err := n.syncLocked(ctx, e.Seq, true)
	if err != nil {
		return state.Result{}, err
	}
	return res, applyErr
}

// View runs read against the current state.
func (n *Node) View(read func(m *state.Machine)) {
	n.mu.Lock()
	defer n.mu.Unlock()
	read(&n.machine)
}

// syncLocked applies new entries. With capture set it also returns the result
// and the apply error of the entry at seq want.
func (n *Node) syncLocked(ctx context.Context, want uint64, capture bool) (res state.Result, applyErr, err error) {
	for {
		entries, err := n.chain.Read(ctx, n.app, n.next, readBatch)
		if err != nil {
			return res, nil, fmt.Errorf("reading the log: %w", err)
		}
		if len(entries) == 0 {
			break
		}
		for _, e := range entries {
			if e.Seq != n.next {
				return res, nil, fmt.Errorf("%w: got entry %d, want %d", ErrDiverged, e.Seq, n.next)
			}
			r, aerr := n.machine.Apply(e) // a bad entry is a no-op on every node
			if capture && e.Seq == want {
				res, applyErr = r, aerr
			}
			n.head = chain.Link(n.head, e)
			n.next++
		}
	}
	count, head, err := n.chain.Head(ctx, n.app)
	if err != nil {
		return res, nil, fmt.Errorf("reading the chain head: %w", err)
	}
	if count == n.next && head != n.head {
		return res, nil, ErrDiverged
	}
	return res, applyErr, nil
}
