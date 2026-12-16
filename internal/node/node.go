// Package node runs one app: it follows the app's log on a chain, keeps the
// state the log produces, serves reads from that state and sends writes to
// the chain. A node holds nothing that cannot be rebuilt from the chain.
package node

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/sqldb"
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
	clock   uint64     // time of the newest applied entry

	rent      Rent   // nil: this node asks no rent
	paidUntil uint64 // what rent answered last
}

// Rent tells the second up to which the rent of the node's app is paid.
type Rent func(ctx context.Context) (uint64, error)

// SetRent makes the node serve its app only while the rent is paid. It
// reads the rent once; Sync reads it again.
func (n *Node) SetRent(ctx context.Context, rent Rent) error {
	until, err := rent(ctx)
	if err != nil {
		return err
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.rent, n.paidUntil = rent, until
	return nil
}

// Paid reports whether the node serves its app now, and the second up to
// which the rent is paid (0 for a node that asks no rent).
func (n *Node) Paid() (until uint64, paid bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.rent == nil {
		return 0, true
	}
	return n.paidUntil, n.paidUntil > max(uint64(time.Now().Unix()), n.clock)
}

// Now is the second by which this node reads what runs out: its own clock,
// or the time of the newest entry when the chain is ahead of it. Without
// that a value removed a moment ago would still be there.
func (n *Node) Now() uint64 {
	n.mu.Lock()
	defer n.mu.Unlock()
	return max(uint64(time.Now().Unix()), n.clock)
}

// New returns a node for app on c. runner runs the app's code; nil gives a
// node that serves the built-in services only and refuses calls to an app.
func New(c chain.Chain, app chain.AppID, sender chain.Address, runner state.Runner) *Node {
	return &Node{chain: c, app: app, sender: sender, machine: state.Machine{Runner: runner, SQL: sqldb.Engine{}}}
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

// File is one file of a site to deploy.
type File struct {
	ContentType string
	Data        []byte
}

// DeploySite makes the site exactly files: it writes the blobs and files
// that are missing or changed and removes paths that are not in files. A
// second run with the same files writes nothing. It returns how many
// entries it wrote.
func (n *Node) DeploySite(ctx context.Context, files map[string]File) (int, error) {
	if err := n.syncLog(ctx); err != nil {
		return 0, err
	}
	written := 0
	write := func(data []byte) error {
		written++
		_, err := n.Write(ctx, data)
		return err
	}
	for path := range files { // before the first write, so a refused site is not half deployed
		if strings.HasPrefix(path, ObjectPrefix) {
			return 0, fmt.Errorf("a site cannot have files under %q: that is where objects are", ObjectPrefix)
		}
	}
	for _, path := range slices.Sorted(maps.Keys(files)) {
		f := files[path]
		var parts [][32]byte
		for chunk := range slices.Chunk(f.Data, state.MaxValue) {
			sum := sha256.Sum256(chunk)
			parts = append(parts, sum)
			var have bool
			n.View(func(m *state.Machine) { have = m.HasBlob(sum) })
			if !have {
				if err := write(state.EncodeBlobPut(chunk)); err != nil {
					return written, fmt.Errorf("storing %s: %w", path, err)
				}
			}
		}
		var cur state.SiteFile
		var exists bool
		n.View(func(m *state.Machine) { cur, exists = m.Site(path) })
		if exists && cur.ContentType == f.ContentType && slices.Equal(cur.Parts, parts) {
			continue
		}
		if err := write(state.EncodeSitePut(path, f.ContentType, parts)); err != nil {
			return written, fmt.Errorf("publishing %s: %w", path, err)
		}
	}
	var old []string
	n.View(func(m *state.Machine) { old = m.SitePaths() })
	for _, path := range old {
		if strings.HasPrefix(path, ObjectPrefix) {
			continue // an object of the S3 API, not a file of the site
		}
		if _, keep := files[path]; !keep {
			if err := write(state.EncodeSiteDel(path)); err != nil {
				return written, fmt.Errorf("removing %s: %w", path, err)
			}
		}
	}
	return written, nil
}

// AppHash returns the hash of the app code the node runs.
func (n *Node) AppHash() (sum [32]byte, ok bool) {
	n.View(func(m *state.Machine) { sum, ok = m.AppHash() })
	return sum, ok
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
	return errors.Join(n.syncLog(ctx), n.readRent(ctx))
}

func (n *Node) syncLog(ctx context.Context) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	_, _, err := n.syncLocked(ctx, 0, false)
	return err
}

// readRent asks the chain again until when the rent is paid. The chain is
// asked without the lock: requests are not held up by it. A rent that
// cannot be read stays what it was: paid hours do not end because the
// chain was out of reach for a moment, and they still end by the clock.
func (n *Node) readRent(ctx context.Context) error {
	n.mu.Lock()
	rent := n.rent
	n.mu.Unlock()
	if rent == nil {
		return nil
	}
	until, err := rent(ctx)
	if err != nil {
		return fmt.Errorf("reading the rent: %w", err)
	}
	n.mu.Lock()
	n.paidUntil = until
	n.mu.Unlock()
	return nil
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
	if n.next <= e.Seq {
		// The chain took the entry, but the node we read from does not show it yet.
		return state.Result{}, fmt.Errorf("entry %d is on the chain but cannot be read back yet", e.Seq)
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
			n.clock = max(n.clock, e.Time)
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
