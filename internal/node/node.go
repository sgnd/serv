// Package node runs one app: it follows the app's log on a chain, keeps the
// state the log produces, serves reads from that state and sends writes to
// the chain. A node holds nothing that cannot be rebuilt from the chain.
package node

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// ErrDiverged means the entries a node read do not hash to the head the chain
// reports: the source of the entries lied or the node skipped one.
var ErrDiverged = errors.New("log does not match the chain head")

// ErrBehind means that the chain says there are more entries than it gives.
// A node of the chain may need a moment; nothing is taken from an answer
// that leaves entries out.
var ErrBehind = errors.New("the chain holds entries that it does not give")

const readBatch = 256

type Node struct {
	chain  chain.Chain
	app    chain.AppID
	sender chain.Address
	seals  *seal.Log   // opens what was read and seals what is written
	shut   atomic.Bool // the log got a key that this node has not: it cannot go on, and what it writes does nothing
	// What it applied hashed to the head of the chain once. Until then it
	// knows nothing of the log it may go by, also not whether the app is
	// private: it writes nothing.
	checked atomic.Bool
	// What it applied does not hash to the head of the chain: the state it
	// built is not that of the log. It serves the app no more and writes
	// nothing; started anew, it replays the log.
	diverged atomic.Bool
	// The rent was not paid for so long that the node has no copy of the app
	// (see keep); and it is paid again, and the log not read to its end yet.
	released, returning atomic.Bool
	// How often the node let go of its copy. What was read for one copy says
	// nothing of the next. It changes with applying and mu held.
	copies atomic.Uint64
	// The most entries the chain counted in one answer, and whether it said
	// that it now counts fewer: see counting.
	counted atomic.Uint64
	stalled atomic.Bool

	// now is what questions are answered from. It is never changed, only
	// replaced: whoever reads needs no lock.
	now atomic.Pointer[moment]

	// applying is held while entries are applied, for as long as the app
	// takes to answer them, and never while the chain is asked.
	applying sync.Mutex
	machine  state.Machine
	empty    *state.Machine // machine before the first entry; never changed

	mu        sync.Mutex // held for moments only
	check     Check      // nil: this node deploys no code
	rent      Rent       // nil: this node asks no rent
	paidUntil uint64     // what rent answered last
	// The stage of the rent that was said last, and up to when it was paid then: see sayRent.
	rentSaid    RentStage
	rentSaidFor uint64
	writers     map[*writer]bool
	unsealed    unsealed
	deploys     map[[32]byte]*deployRun // by the hash of the code; see deployAsked
	unsure      [32]byte                // the code whose commit was sent last without a known outcome

	uploading chan struct{} // holds one while a large blob is written: see PutBlob

	// See Ask: the questions in work, and whether one of them is the first.
	slots, first chan struct{}
	// In a Host: what its apps have together. nil: the node is alone.
	shared, host chan struct{}
}

// moment is the app after some entry.
type moment struct {
	machine *state.Machine
	next    uint64                  // seq of the next entry to apply
	head    chain.Hash              // head of the applied entries
	clock   uint64                  // time of the newest applied entry
	cover   func([32]byte) [32]byte // see seal.Log.Cover
}

// writer is a Write that waits for what its entry gives back.
type writer struct {
	since   uint64 // its entry has this seq or a later one
	known   bool   // since is its entry: the others are of no use
	results map[uint64]applied
}

// applied is what one entry gave back.
type applied struct {
	res state.Result
	err error
}

// perApp is the most questions one app works on at the same time: each may
// take as much memory as the app is allowed.
const perApp = 4

// Rent tells the second up to which the rent of the node's app is paid.
type Rent func(ctx context.Context) (uint64, error)

// codeRefused is the error of code refused by its size, by the check or by the trial:
// nothing of it was written.
type codeRefused struct{ error }

func (r codeRefused) Unwrap() error { return r.error }

// Check says why code is refused as an app before it is written, or nil when
// it passes: what a node does with code before its first call, and fails at
// every call.
type Check func(code []byte) error

// checked runs check on code. Code that makes it panic is refused: it must
// not take the node down. When the panic says that this computer failed, the
// node stops, as it does for the code of an app.
func checked(check Check, code []byte) (err error) {
	defer func() {
		if p := recover(); p != nil {
			state.OfThisComputer(p)
			slog.Error("the check of app code broke", "panic", p)
			err = errors.New("the check of the code broke; nothing was written")
		}
	}()
	return check(code)
}

// SetCheck gives the node the check that Deploy runs on code before it
// writes any of it. A node without one deploys nothing.
func (n *Node) SetCheck(check Check) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.check = check
}

// SetRent makes the node serve its app only while the rent is paid, and for
// the days of grace after that. It reads the rent once; Sync reads it again.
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

// Paid reports whether the rent of the app is paid now, and the second up to
// which it is (0 for a node that asks no rent). For some days after that
// second the app is still served: see RentGrace.
func (n *Node) Paid() (until uint64, paid bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.rent == nil {
		return 0, true
	}
	return n.paidUntil, n.paidUntil > n.Now()
}

// Now is the second by which this node reads what runs out: its own clock,
// or the time of the newest entry when the chain is ahead of it. Without
// that a value removed a moment ago would still be there.
func (n *Node) Now() uint64 {
	return max(uint64(time.Now().Unix()), n.now.Load().clock)
}

// New returns a node for app on c. runner runs the app's code; nil gives a
// node that serves the built-in services only and refuses calls to an app.
// The node is for a public app, and writes it in the open; see Read.
func New(c chain.Chain, app chain.AppID, sender chain.Address, runner state.Runner) *Node {
	n := &Node{
		chain: c, app: app, sender: sender, seals: seal.For(app, sender, nil),
		machine: state.Machine{Runner: runner, SQL: sqldb.Engine{}},
		writers: map[*writer]bool{},
		slots:   make(chan struct{}, perApp),
		first:   make(chan struct{}, 1),

		uploading: make(chan struct{}, 1),
	}
	n.empty = n.machine.Picture()
	n.seals.Public()
	n.now.Store(&moment{machine: n.machine.Picture(), cover: n.seals.Cover()})
	return n
}

// Read gives the node the key it reads a private app with, before the first
// Sync. owner is the account that created the app. From then on the node
// writes in the open only when the log says that the app is public, or
// Public does.
func (n *Node) Read(owner chain.Address, key *seal.Private) { n.seals = seal.For(n.app, owner, key) }

// Public says that an app that has no entry yet is to be a public one.
func (n *Node) Public() { n.seals.Public() }

// Readers are the names of the keys a private app is open to now.
func (n *Node) Readers() []string { return n.seals.Who() }

// Private reports whether what the app writes is sealed.
func (n *Node) Private() bool { return n.seals.Private() }

// SetReaders makes the app private, before anything else is in its log: only
// these read what it writes. Run again it names them anew: who comes later
// reads all of it, who is taken off reads nothing that comes after. It
// reports whether that changed anything.
func (n *Node) SetReaders(ctx context.Context, readers []seal.Public) (changed bool, err error) {
	keys, err := n.seals.Readers(readers)
	if err != nil || keys == nil {
		return false, err
	}
	_, err = n.send(ctx, keys)
	return err == nil, err
}

// Deploy writes code to the log in parts and makes it the app. Every node
// that follows the log then runs the same code. Code the node's check refuses
// is not written, and neither is any code of a node without a check: on the
// chain it would stay for good.
//
// A deploy of the same code that broke off goes on from where it stopped:
// its parts are paid for. Code that is the app already is deployed anew,
// which starts its program anew; but not when it became the app by what an
// earlier try sent, whose outcome was not known then.
//
// Before anything is written the code is tried on a copy of the data: see Try.
func (n *Node) Deploy(ctx context.Context, code []byte) ([32]byte, error) {
	return n.DeployIf(ctx, code, "")
}

// DeployIf is Deploy for code that has to answer a request for path first.
func (n *Node) DeployIf(ctx context.Context, code []byte, path string) ([32]byte, error) {
	if len(code) == 0 || len(code) > state.MaxApp {
		return [32]byte{}, codeRefused{fmt.Errorf("app code must be 1 to %d bytes", state.MaxApp)}
	}
	n.mu.Lock()
	check := n.check
	n.mu.Unlock()
	if check == nil {
		return [32]byte{}, errors.New("this node has no check of app code, so it deploys none")
	}
	if err := checked(check, code); err != nil {
		return [32]byte{}, codeRefused{err}
	}
	sum := sha256.Sum256(code)
	before, _ := n.AppHash()
	if err := n.settle(ctx); err != nil {
		return [32]byte{}, err
	}
	if err := n.syncLog(ctx, nil); err != nil {
		return [32]byte{}, err
	}
	n.mu.Lock()
	unsure := n.unsure == sum
	n.unsure = [32]byte{}
	n.mu.Unlock()
	if now, ok := n.AppHash(); ok && now == sum && (unsure || before != sum) {
		return sum, nil
	}
	if err := n.Try(ctx, code, path); err != nil {
		return [32]byte{}, err
	}
	if committed, err := n.writeApp(ctx, code); err != nil {
		if committed && errors.Is(err, chain.ErrSent) {
			n.mu.Lock()
			n.unsure = sum
			n.mu.Unlock()
		}
		if errors.Is(err, state.ErrMigration) {
			err = fmt.Errorf("%w. It worked when it was tried, so the data changed since. The parts of the code are dropped: the next deploy writes and pays for all of them again", err)
		}
		return [32]byte{}, err
	}
	return sum, nil
}

// writeApp writes the entries that make code the app, but for those that are
// there: a deploy of it that began last may have broken off. committed reports
// whether it came to the last one, the commit.
func (n *Node) writeApp(ctx context.Context, code []byte) (committed bool, err error) {
	entries := state.EncodeApp(code)
	n.View(func(m *state.Machine) { entries = entries[m.PartsOf(code):] })
	for i, e := range entries {
		if _, err := n.Write(ctx, e); err != nil {
			if i == len(entries)-1 {
				return true, fmt.Errorf("committing the code: %w", err)
			}
			return false, fmt.Errorf("writing the code: %w", err)
		}
	}
	return true, nil
}

// RollbackEntries is how many entries Rollback writes: one part, and the commit.
const RollbackEntries = 2

// Before tells the code that Rollback brings back: its hash and its size. ok
// is false when the app ran no other code before.
func (n *Node) Before() (hash [32]byte, size int, ok bool) {
	n.View(func(m *state.Machine) { hash, size, ok = m.Before() })
	return hash, size, ok
}

// Rollback makes the code of hash to the app again, which ran before the one
// that is. It writes the hash and not the code, and nothing at all when that
// code is the app already: so it can be run again when its outcome is not
// known. The data stays as the newer code left it, and before anything is
// written the code is tried on it as new code is: see Try.
func (n *Node) Rollback(ctx context.Context, to [32]byte, path string) error {
	if err := n.settle(ctx); err != nil {
		return err
	}
	if err := n.syncLog(ctx, nil); err != nil {
		return err
	}
	if now, ok := n.AppHash(); ok && now == to {
		return nil
	}
	if before, _, ok := n.Before(); !ok || before != to {
		return fmt.Errorf("%w: nothing was written", state.ErrNotBefore)
	}
	back := state.BackTo(to)
	if err := n.Try(ctx, back, path); err != nil {
		return err
	}
	_, err := n.writeApp(ctx, back)
	return err
}

// CheckPath says why path is none that new code can be asked for before it
// becomes the app. An empty one asks for nothing.
func CheckPath(path string) error {
	if path == "" {
		return nil
	}
	if len(path) > maxCheckPath || path[0] != '/' || strings.ContainsFunc(path, func(r rune) bool { return r <= ' ' || r == 0x7f }) {
		return fmt.Errorf("the request new code has to answer is a path such as /health, not %.80q", path)
	}
	return nil
}

const maxCheckPath = 1024

// Try says why code would not do as the app, with the data as this node has
// it now: it is started on a copy of the data, which is thrown away, and
// writes nothing. Code does not do when it does not start, or when path is
// given and the code does not answer a GET for it with a status from 200 to
// 399. The site is not looked at. Between a trial and a deploy others may
// write: what the code does then, a trial cannot tell.
func (n *Node) Try(ctx context.Context, code []byte, path string) error {
	if err := CheckPath(path); err != nil {
		return codeRefused{err}
	}
	var payload, answer []byte
	if path != "" {
		payload = []byte(http.MethodGet + " " + path + "\n")
	}
	var failed error
	if err := n.Ask(ctx, func(m *state.Machine) { answer, failed = m.Try(code, payload, n.Now()) }); err != nil {
		return fmt.Errorf("trying the code: %w", err)
	}
	const said = "the code was tried on a copy of the data and is refused; nothing of the code was written, and the app goes on as it is"
	if failed != nil {
		return codeRefused{fmt.Errorf("%s: %w", said, failed)}
	}
	if status := answeredWith(answer); path != "" && (status < 200 || status > 399) {
		return codeRefused{fmt.Errorf("%s: it answers GET %s with status %d, and has to with one from 200 to 399", said, path, status)}
	}
	return nil
}

// settler is a chain.Chain that can wait until all that its account sent
// counts, or is known not to.
type settler interface {
	Settle(ctx context.Context) error
}

// settle waits for what this account sent before, by this process or an
// earlier one: only then does the log tell what is written already.
func (n *Node) settle(ctx context.Context) error {
	if c, ok := n.chain.(settler); ok {
		if err := c.Settle(ctx); err != nil {
			return fmt.Errorf("waiting for what this account sent before: %w", err)
		}
	}
	return nil
}

// PutBlob keeps data as a blob of the app and returns its SHA-256, by which it
// is found. Data that is larger than one entry goes over several, and is there
// from the last one on. An upload that stopped goes on from there when the same
// data is given again: its parts are paid for. A large blob that is there
// already is not written again.
//
// An account has one blob in parts at a time, so this node writes one after the
// other. Once its turn came an upload goes on when who asked for it goes away,
// as a deploy does: the next one would drop its parts.
func (n *Node) PutBlob(ctx context.Context, data []byte) (sum [32]byte, err error) {
	if len(data) > state.MaxBlob {
		return sum, fmt.Errorf("a blob is at most %d bytes", state.MaxBlob)
	}
	sum = sha256.Sum256(data)
	if len(data) <= state.MaxValue {
		_, err := n.Write(ctx, state.EncodeBlobPut(data))
		return sum, err
	}
	select {
	case n.uploading <- struct{}{}:
		defer func() { <-n.uploading }()
	case <-ctx.Done():
		return sum, fmt.Errorf("waiting for the blobs before this one: %w", ctx.Err())
	}
	ctx = context.WithoutCancel(ctx)
	if err := n.settle(ctx); err != nil {
		return sum, err
	}
	if err := n.syncLog(ctx, nil); err != nil {
		return sum, err
	}
	entries := state.EncodeBlob(data)
	n.View(func(m *state.Machine) { entries = entries[m.BlobPartsOf(n.sender, data, n.Now()):] })
	for _, e := range entries {
		var have bool // from before, or another account was faster
		n.View(func(m *state.Machine) { have = m.HasBlob(sum) })
		if have {
			break
		}
		if _, err := n.Write(ctx, e); err != nil {
			return sum, fmt.Errorf("writing a blob in parts: %w", err)
		}
	}
	return sum, nil
}

// File is one file of a site to deploy.
type File struct {
	ContentType string
	Data        []byte
}

// CheckSite says why files cannot be a site, on any node and whatever is in
// the log.
func CheckSite(files map[string]File) error {
	for _, path := range slices.Sorted(maps.Keys(files)) {
		if strings.HasPrefix(path, ObjectPrefix) {
			return fmt.Errorf("a site cannot have files under %q: that is where objects are", ObjectPrefix)
		}
		f := files[path]
		parts := make([][32]byte, (len(f.Data)+state.MaxValue-1)/state.MaxValue)
		if err := state.Check(state.EncodeSitePut(path, f.ContentType, parts)); err != nil {
			return fmt.Errorf("the file %.300q of the site: %w", path, err)
		}
	}
	return nil
}

// DeploySite makes the site exactly files: it writes the blobs and files
// that are missing or changed and removes paths that are not in files. A
// second run with the same files writes nothing. It returns how many
// entries it wrote.
func (n *Node) DeploySite(ctx context.Context, files map[string]File) (int, error) {
	if err := CheckSite(files); err != nil { // before the first write, so a refused site is not half deployed
		return 0, err
	}
	if err := n.settle(ctx); err != nil {
		return 0, err
	}
	if err := n.syncLog(ctx, nil); err != nil {
		return 0, err
	}
	written := 0
	write := func(data []byte) error {
		written++
		_, err := n.Write(ctx, data)
		return err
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

// AppCode returns the app code the node runs, nil when there is none. It is
// not to be changed.
func (n *Node) AppCode() (code []byte) {
	n.View(func(m *state.Machine) { code, _ = m.AppCode() })
	return code
}

// Status is where a node stands.
type Status struct {
	Applied uint64     // entries applied
	Head    chain.Hash // head of the applied log
	Root    chain.Hash // root of the state; of a private app one that only its readers can make
}

func (n *Node) Status() Status {
	now := n.now.Load()
	return Status{Applied: now.next, Head: now.head, Root: now.cover(now.machine.Root())}
}

// Sync applies every entry the chain holds that the node has not applied yet,
// and reads the rent.
func (n *Node) Sync(ctx context.Context) error {
	noRent := n.readRent(ctx)
	has := n.keep(noRent == nil)
	n.sayRent() // also when the chain is out of reach: the rent ends by the clock
	if !has {
		return noRent
	}
	err := n.syncLog(ctx, nil)
	if err == nil {
		n.sayUnsealed(ctx)
		n.returning.Store(false)
	}
	return errors.Join(err, noRent)
}

// syncLog applies the entries of the chain up to its end, or until enough:
// while others go on writing the end may never come. Several callers may
// read the same entries at the same time; each is applied once.
//
// Each round asks the chain for its head first, and reads no entry that
// head does not count: once the node has them all, what it applied must
// hash to that head. Entries that are not those of the chain are found so,
// also when more come than the head counts. A node that was never checked
// (see Node.checked) goes on until it is, also while others write.
func (n *Node) syncLog(ctx context.Context, enough func() bool) (err error) {
	copied := n.copies.Load() // before released is read: it changes after that
	defer func() {
		if errors.Is(err, ErrDiverged) && !n.found(copied, &n.diverged) {
			err = errReleased
		}
	}()
	if n.released.Load() {
		return errReleased
	}
	moves := 0
	for began, tries := time.Now(), 0; ; tries++ {
		before := n.counted.Load() // of answers that came before this one was asked for
		count, head, err := n.chain.Head(ctx, n.app)
		if err != nil {
			return fmt.Errorf("reading the chain head: %w", err)
		}
		n.counting(before, count)
		from := n.now.Load().next
		err = n.readLog(ctx, copied, enough, count)
		if errors.Is(err, chain.ErrMoved) && moves < maxMoves {
			moves++
			continue // to a head of the chain as it is now; what was applied and searched before stays
		}
		if err != nil {
			return err
		}
		now := n.now.Load()
		if now.next > from {
			began = time.Now() // patience is for a node of the chain that shows nothing new
		}
		if count == now.next {
			if head != now.head {
				return ErrDiverged
			}
			if !n.found(copied, &n.checked) {
				return errReleased
			}
			if enough == nil || enough() {
				return nil
			}
			// What is waited for is not counted yet: a node of the chain
			// may be a block behind the one that took the entry.
		}
		checked := n.checked.Load()
		switch {
		case count < now.next && checked && enough == nil: // others applied more meanwhile, or this node of the chain is behind the one before
			return nil
		case enough != nil && enough():
			return nil
		case tries > 0 && now.next > from && enough == nil && checked:
			return nil // others go on writing
		case tries > 0 && time.Since(began) > patience:
			return fmt.Errorf("%w: %d of %d", ErrBehind, now.next, count)
		case tries > 0: // the list of entries of a chain node can be later than its count
			select {
			case <-ctx.Done():
				return fmt.Errorf("reading the log: %w", ctx.Err())
			case <-time.After(patience / 30):
			}
		}
	}
}

// found sets what a read of the log found out about the copy it began with. It
// does nothing, and reports false, when the node let go of that copy since.
func (n *Node) found(copied uint64, what *atomic.Bool) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.copies.Load() != copied {
		return false
	}
	what.Store(true)
	return true
}

// counting keeps the most entries the chain has counted. When the chain
// counts fewer than an answer that came before (a node of the chain that is
// behind, or says it is), the node does not move on, and says so once until
// the chain counts as many again.
func (n *Node) counting(before, count uint64) {
	if count < before {
		if !n.stalled.Swap(true) {
			slog.Warn("the chain counts fewer entries of the app than it did before; this node does not move on until it counts them again",
				"app", hex.EncodeToString(n.app[:]), "count", count, "before", before)
		}
		return
	}
	n.stalled.Store(false)
	for {
		was := n.counted.Load()
		if count <= was || n.counted.CompareAndSwap(was, count) {
			return
		}
	}
}

// maxMoves is how often one sync begins with another head because the chain
// moved to another branch. A long read outlasts many of the newest blocks.
const maxMoves = 10

// patience is how long a node of the chain may take to show the entries it
// counts.
var patience = 3 * time.Second

// readLog applies what the chain gives before entry upto, until that is
// nothing or enough. copied is the copy it reads for: see Node.copies.
func (n *Node) readLog(ctx context.Context, copied uint64, enough func() bool, upto uint64) error {
	for enough == nil || !enough() {
		next := n.now.Load().next
		if next >= upto {
			return nil
		}
		entries, err := n.chain.Read(ctx, n.app, next, int(min(upto-next, readBatch)))
		if err != nil {
			return fmt.Errorf("reading the log: %w", err)
		}
		entries = before(entries, upto)
		if len(entries) == 0 {
			return nil
		}
		err = n.apply(copied, entries)
		if errors.Is(err, seal.ErrNoKey) { // it may have been named as a reader later
			if err := n.findKeys(ctx, copied, upto); err != nil {
				return err
			}
			err = n.apply(copied, entries)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// findKeys reads on, up to entry upto, for what the log says about keys.
func (n *Node) findKeys(ctx context.Context, copied, upto uint64) error {
	for {
		next := n.now.Load().next
		from := n.seals.Seen(next)
		if from >= upto {
			return nil
		}
		entries, err := n.chain.Read(ctx, n.app, from, int(min(upto-from, readBatch)))
		if err != nil {
			return fmt.Errorf("reading the log: %w", err)
		}
		entries = before(entries, upto)
		if len(entries) == 0 {
			return nil
		}
		n.applying.Lock()
		same := n.copies.Load() == copied
		if same {
			n.seals.Find(entries)
		}
		n.applying.Unlock()
		if !same {
			return errReleased
		}
		if n.seals.Seen(next) <= from {
			return fmt.Errorf("%w: asked for entry %d, got others", ErrDiverged, from)
		}
	}
}

// before is entries without those from entry upto on: a node of the chain
// may give more than it is asked for, and no head that is checked counts
// them.
func before(entries []chain.Entry, upto uint64) []chain.Entry {
	for i, e := range entries {
		if e.Seq >= upto {
			return entries[:i]
		}
	}
	return entries
}

// apply applies entries that follow each other, without those another
// caller applied in the meantime. copied is the copy they were read for.
func (n *Node) apply(copied uint64, entries []chain.Entry) error {
	n.applying.Lock()
	defer n.applying.Unlock()
	if n.copies.Load() != copied {
		return errReleased
	}
	for _, e := range entries {
		was := n.now.Load()
		if e.Seq < was.next {
			continue
		}
		if e.Seq != was.next {
			return fmt.Errorf("%w: got entry %d, want %d", ErrDiverged, e.Seq, was.next)
		}
		data, ok, err := n.seals.Open(e)
		var res state.Result
		switch {
		case ok:
			opened := e
			opened.Data = data
			res, err = n.machine.Apply(opened) // a bad entry is a no-op on every node
		case errors.Is(err, seal.ErrBad): // so is one that nobody who may write sealed
			if errors.Is(err, seal.ErrUnsealed) {
				n.noteUnsealed(e)
			}
			err = fmt.Errorf("%w: %w", state.ErrBadEntry, err)
		case err != nil: // this node cannot go on; the others do
			n.shut.Store(errors.Is(err, seal.ErrNoKey))
			return fmt.Errorf("entry %d: %w", e.Seq, err)
		}
		now := &moment{
			machine: n.machine.Picture(),
			next:    e.Seq + 1,
			head:    chain.Link(was.head, e),
			clock:   max(was.clock, e.Time),
			cover:   n.seals.Cover(),
		}
		// Both at once: who has the result of an entry also reads what it
		// did, and a writer that comes later does not wait for its result.
		n.mu.Lock()
		if e.Sender == n.sender {
			n.told(e.Seq, applied{res, err})
		}
		n.now.Store(now)
		n.mu.Unlock()
		n.shut.Store(false)
	}
	return nil
}

// maxUnsealed is how many accounts a node remembers that it said something
// about: what a log can make a node hold is limited.
const maxUnsealed = 64

// unsealed is what a node knows of the accounts that sent entries in the open
// to a private app.
type unsealed struct {
	accounts map[chain.Address]bool // at most maxUnsealed
	unsaid   []chain.Entry          // the first entry of each account that Sync has yet to look at, without its data
	full     bool                   // there were more accounts than are remembered
	saidFull bool
}

// noteUnsealed keeps for sayUnsealed that the entry e is not sealed in a
// private app. Such an entry does nothing on any node, so this changes
// nothing a node computes.
func (n *Node) noteUnsealed(e chain.Entry) {
	n.mu.Lock()
	defer n.mu.Unlock()
	u := &n.unsealed
	switch {
	case u.accounts[e.Sender] || u.full:
		return
	case len(u.accounts) == maxUnsealed:
		u.full = true
		return
	case u.accounts == nil:
		u.accounts = map[chain.Address]bool{}
	}
	u.accounts[e.Sender] = true
	e.Data = nil
	u.unsaid = append(u.unsaid, e)
}

// writerList is a chain.Chain that can tell whether an account may write to
// an app now.
type writerList interface {
	MayWrite(ctx context.Context, app chain.AppID, account chain.Address) (bool, error)
}

// sayUnsealed tells the owner what to do about the accounts that sent entries
// in the open to a private app, once for each. Entries stay in the log for
// good, and every start reads them again: so it is called when the log was
// read to its end, not at each try, and says nothing of an account that the
// chain says is no writer any more. Past maxUnsealed accounts it says once
// that it says no more.
func (n *Node) sayUnsealed(ctx context.Context) {
	n.mu.Lock()
	u := &n.unsealed
	unsaid, full := u.unsaid, u.full && !u.saidFull
	u.unsaid, u.saidFull = nil, u.full
	n.mu.Unlock()
	for _, e := range unsaid {
		if list, ok := n.chain.(writerList); ok {
			// A chain that does not answer leaves it open: then it is said.
			if may, err := list.MayWrite(ctx, n.app, e.Sender); err == nil && !may {
				n.mu.Lock()
				delete(u.accounts, e.Sender) // it is noted anew should it be a writer again
				n.mu.Unlock()
				continue
			}
		}
		slog.Warn("an account sent an entry that is not sealed to a private app: it ran a serv older than v0.21.0 then, which writes in the open; the node leaves the entry out; unless that account runs a newer serv by now, the owner of the app takes it off as a writer (setWriter in the log contract)",
			"account", e.Sender.String(), "app", hex.EncodeToString(n.app[:]), "entry", e.Seq)
	}
	if full {
		slog.Warn("more accounts sent entries in the open to a private app than this node remembers; no more accounts are said", "limit", maxUnsealed)
	}
}

// told keeps what an entry gave back for the writers it may be of. n.mu is held.
func (n *Node) told(seq uint64, a applied) {
	for w := range n.writers {
		if seq == w.since || seq > w.since && !w.known {
			w.results[seq] = a
		}
	}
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
// returns what the entry gave back. Every entry is paid for: one that does
// nothing on any node, whatever is in the log, is refused before it is sent.
// That is one of a form no node takes (see state.Check), and a call to the
// app while no code is the app. An error that is chain.ErrSent says that the
// entry may count all the same.
func (n *Node) Write(ctx context.Context, data []byte) (state.Result, error) {
	if err := state.Check(data); err != nil {
		return state.Result{}, err
	}
	if data[0] == state.OpCall || data[0] == state.OpDatabase {
		if err := n.hasApp(ctx); err != nil {
			return state.Result{}, err
		}
	}
	return n.send(ctx, data)
}

// hasApp says state.ErrNoApp when no code is the app, also after the node
// read what is new on the chain: another node may have deployed it.
func (n *Node) hasApp(ctx context.Context) error {
	if _, ok := n.AppHash(); ok {
		return nil
	}
	if err := n.syncLog(ctx, nil); err != nil {
		return err
	}
	if _, ok := n.AppHash(); !ok {
		return state.ErrNoApp
	}
	return nil
}

// send is Write without the checks of state: for an entry that is not one
// of state, such as the keys of a private app.
func (n *Node) send(ctx context.Context, data []byte) (state.Result, error) {
	res, err := n.append(ctx, data)
	if errors.Is(err, seal.ErrOld) { // the app got a new key at that moment: the entry did nothing
		res, err = n.append(ctx, data)
	}
	return res, err
}

func (n *Node) append(ctx context.Context, data []byte) (state.Result, error) {
	if n.diverged.Load() { // what it would be told back is of a state that is not the log's
		return state.Result{}, ErrDiverged
	}
	if !n.checked.Load() { // it does not know yet whether the app is private: nothing may go out in the open
		if err := n.syncLog(ctx, n.checked.Load); err != nil && !n.checked.Load() {
			return state.Result{}, err
		}
	}
	if n.shut.Load() { // what it seals does nothing and is paid for; maybe it was named again
		if err := n.syncLog(ctx, nil); err != nil {
			return state.Result{}, err
		}
		if n.shut.Load() {
			return state.Result{}, seal.ErrNoKey
		}
	}
	w := &writer{results: map[uint64]applied{}}
	n.mu.Lock()
	w.since = n.now.Load().next
	n.writers[w] = true
	n.mu.Unlock()
	defer func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		delete(n.writers, w)
	}()
	if n.diverged.Load() { // another round found it meanwhile
		return state.Result{}, ErrDiverged
	}
	data, err := n.seals.Seal(n.sender, data)
	if err != nil {
		return state.Result{}, err
	}
	e, err := n.chain.Append(ctx, n.app, n.sender, data)
	if err != nil {
		return state.Result{}, fmt.Errorf("appending to the log: %w", err)
	}
	n.mu.Lock()
	w.since, w.known = e.Seq, true
	maps.DeleteFunc(w.results, func(seq uint64, _ applied) bool { return seq != e.Seq })
	n.mu.Unlock()
	result := func() (applied, bool) {
		n.mu.Lock()
		defer n.mu.Unlock()
		a, ok := w.results[e.Seq]
		return a, ok
	}
	syncErr := n.syncLog(ctx, func() bool { _, ok := result(); return ok })
	a, ok := result()
	switch {
	case ok && !errors.Is(syncErr, ErrDiverged): // also when the chain went away after it: the entry counts
		return a.res, a.err
	case syncErr != nil:
		return state.Result{}, fmt.Errorf("entry %d: %w: %w", e.Seq, chain.ErrSent, syncErr)
	default:
		// The chain took the entry, but the node we read from does not show it yet.
		return state.Result{}, fmt.Errorf("entry %d: %w: it cannot be read back yet", e.Seq, chain.ErrSent)
	}
}

// View runs read on the app as it is now. It waits for nothing: not for the
// chain, and not for an entry that is being applied. It is for what costs
// little; a question that makes the app or the database work goes to Ask.
func (n *Node) View(read func(m *state.Machine)) { read(n.now.Load().machine) }

// Ask is View for a question that takes work and memory: only so many are
// worked on at the same time, and the others wait for their turn or for the
// end of ctx. In a Host an app that has no question in work gets its turn
// before those that have some: half of the turns are for such apps only.
func (n *Node) Ask(ctx context.Context, read func(m *state.Machine)) error {
	for _, turn := range [][2]chan struct{}{{n.slots}, {n.first, n.shared}, {n.host}} {
		either, or := turn[0], turn[1]
		if either == nil || either == n.first && n.host == nil {
			continue // the node is alone
		}
		select { // the first one when it is free
		case either <- struct{}{}:
			defer func() { <-either }()
			continue
		default:
		}
		select {
		case either <- struct{}{}:
			defer func() { <-either }()
		case or <- struct{}{}:
			defer func() { <-or }()
		case <-ctx.Done():
			return fmt.Errorf("waiting for other questions: %w", ctx.Err())
		}
	}
	n.View(read)
	if n.released.Load() || n.returning.Load() {
		return errReleased // the copy went while it waited: what it read may be of none
	}
	return nil
}
