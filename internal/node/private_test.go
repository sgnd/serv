package node

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/state"
)

func readingKey(t *testing.T) *seal.Private {
	t.Helper()
	key, err := seal.New()
	if err != nil {
		t.Fatal(err)
	}
	return key
}

// A private app works as a public one, and the chain holds nothing that can
// be read; a node its owner did not name stops.
func TestAPrivateApp(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{}
	owner, second := chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	at := func(sender chain.Address, key *seal.Private) *Node {
		n := New(c, chain.AppID{7}, sender, nil)
		n.Read(owner, key)
		return n
	}
	a, b := at(owner, mine), at(second, hers)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	if !a.Private() || b.Private() {
		t.Errorf("private: %v, and %v before it read that", a.Private(), b.Private())
	}
	if err := b.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.Write(ctx, state.EncodeKVSet("customer", []byte("a name nobody may read"))); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, state.EncodeSQL("CREATE TABLE orders (what TEXT); INSERT INTO orders VALUES ('coffee')", nil)); err != nil {
		t.Fatal(err)
	}
	if _, err := a.DeploySite(ctx, map[string]File{"index.html": {ContentType: "text/html", Data: []byte("<h1>inside only</h1>")}}); err != nil {
		t.Fatal(err)
	}
	// One that does nothing is as bad as it is in a public app.
	if _, err := a.Write(ctx, state.EncodeSitePut("f", "text/plain", [][32]byte{{1}})); !errors.Is(err, state.ErrBadEntry) {
		t.Errorf("a bad entry: %v", err)
	}
	if _, err := a.Write(ctx, state.EncodeSQL("SELECT nonsense", nil)); !errors.Is(err, state.ErrSQL) {
		t.Errorf("bad SQL: %v", err)
	}
	for _, n := range []*Node{a, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		n.View(func(m *state.Machine) {
			if v, _ := m.KV("customer"); string(v) != "a name nobody may read" {
				t.Errorf("the value is %q", v)
			}
		})
	}
	if a.Status() != b.Status() {
		t.Errorf("%+v, %+v", a.Status(), b.Status())
	}
	a.View(func(m *state.Machine) {
		if a.Status().Root == m.Root() {
			t.Error("the root of the state is told, and a guess can be checked with it")
		}
	})

	entries, err := c.Read(ctx, chain.AppID{7}, 0, 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		for _, secret := range []string{"customer", "nobody", "orders", "coffee", "INSERT", "index", "inside", "html"} {
			if bytes.Contains(bytes.ToLower(e.Data), []byte(strings.ToLower(secret))) {
				t.Errorf("entry %d tells %q", e.Seq, secret)
			}
		}
	}

	for name, n := range map[string]*Node{"a stranger": at(owner, readingKey(t)), "no key": at(owner, nil)} {
		if err := n.Sync(ctx); !errors.Is(err, seal.ErrNoKey) || n.Status().Applied != 0 {
			t.Errorf("%s: %v, %d entries", name, err, n.Status().Applied)
		}
		if _, err := n.Write(ctx, state.EncodeKVSet("leak", []byte("in the open"))); err == nil {
			t.Errorf("%s writes", name)
		}
		if count, _, _ := c.Head(ctx, chain.AppID{7}); count != uint64(len(entries)) {
			t.Errorf("%s put something on the chain", name)
		}
	}
}

// A node is taken off: it stops, the others go on, and a write sealed at
// that very moment is written again.
func TestAPrivateAppGetsANewKey(t *testing.T) {
	ctx := context.Background()
	c := &chain.Mem{}
	owner, second := chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	a, again, b := New(c, chain.AppID{7}, owner, nil), New(c, chain.AppID{7}, owner, nil), New(c, chain.AppID{7}, second, nil)
	a.Read(owner, mine)
	again.Read(owner, mine)
	b.Read(owner, hers)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	for _, n := range []*Node{again, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil {
		t.Fatal(err)
	}
	if _, err := again.Write(ctx, state.EncodeKVSet("k", []byte("v"))); err != nil { // it did not read the new key yet
		t.Errorf("a write at that moment: %v", err)
	}
	if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("the node that was taken off: %v", err)
	}
	// Named again, it catches up with all it missed.
	if changed, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil || !changed {
		t.Fatalf("%v, %v", changed, err)
	}
	for _, n := range []*Node{a, again, b} {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if a.Status() != b.Status() {
		t.Errorf("%+v, %+v", a.Status(), b.Status())
	}
	if err := a.Sync(ctx); err != nil || a.Status() != again.Status() {
		t.Errorf("%v: %+v, %+v", err, a.Status(), again.Status())
	}
}

// blind is a chain whose node leaves entries out of its answers.
type blind struct {
	chain.Chain
	off   bool
	until time.Time // off up to then
	fewer uint64    // the last entries, which it neither gives nor counts
}

func (b *blind) Head(ctx context.Context, app chain.AppID) (uint64, chain.Hash, error) {
	count, head, err := b.Chain.Head(ctx, app)
	if err != nil || b.fewer == 0 {
		return count, head, err
	}
	entries, err := b.Chain.Read(ctx, app, 0, int(count-b.fewer))
	head = chain.Hash{}
	for _, e := range entries {
		head = chain.Link(head, e)
	}
	return count - b.fewer, head, err
}

func (b *blind) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if b.off || time.Now().Before(b.until) {
		return nil, nil
	}
	entries, err := b.Chain.Read(ctx, app, from, limit)
	if b.fewer > 0 {
		count, _, _ := b.Chain.Head(ctx, app)
		entries = slices.DeleteFunc(entries, func(e chain.Entry) bool { return e.Seq >= count-b.fewer })
	}
	return entries, err
}

// Silence is not taken for "public": nothing goes out in the open unless the
// log or who runs the node says that it may.
func TestNothingGoesOutInTheOpenByMistake(t *testing.T) {
	ctx := t.Context()
	defer func(was time.Duration) { patience = was }(patience)
	patience = 50 * time.Millisecond
	secret := state.EncodeKVSet("k", []byte("a secret"))
	owner, second, app := chain.Address{1}, chain.Address{2}, chain.AppID{7}
	mine := readingKey(t)
	count := func(c chain.Chain) uint64 { n, _, _ := c.Head(ctx, app); return n }

	mem := &chain.Mem{}
	c := &blind{Chain: mem}
	a := New(c, app, owner, nil)
	a.Read(owner, mine)
	early := New(c, app, second, nil) // it sees the log while that is empty
	early.Read(owner, readingKey(t))
	if err := early.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, n := range []*Node{a, early} {
		if _, err := n.Write(ctx, secret); !errors.Is(err, seal.ErrOpen) || count(mem) != 0 {
			t.Errorf("an app with nothing in it: %v, %d entries", err, count(mem))
		}
	}
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil {
		t.Fatal(err)
	}
	if _, err := early.Write(ctx, secret); err == nil || count(mem) != 1 {
		t.Errorf("who saw it empty: %v, %d entries", err, count(mem))
	}

	// The chain says there are entries, and gives none.
	c.off = true
	for name, n := range map[string]*Node{"not told": New(c, app, second, nil), "told it is public": New(c, app, second, nil)} {
		if name == "not told" {
			n.Read(owner, mine)
		}
		if err := n.Sync(ctx); !errors.Is(err, ErrBehind) {
			t.Errorf("%s: it takes that for an empty log: %v", name, err)
		}
		if _, err := n.Write(ctx, secret); err == nil || count(mem) != 1 {
			t.Errorf("%s: %v, %d entries", name, err, count(mem))
		}
	}

	// A public app of somebody else says itself that it is public.
	mem = &chain.Mem{}
	if _, err := New(mem, app, owner, nil).Write(ctx, secret); err != nil {
		t.Fatal(err)
	}
	b := New(mem, app, second, nil)
	b.Read(owner, nil)
	if err := b.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := b.Write(ctx, secret); err != nil {
		t.Error(err)
	}
}

// otherLog is a node of a chain that gives another log than the chain's,
// of size entries, however many it is asked for. Its first entry says that
// the app is public. What it counts, and the head, are those of the chain:
// as when they come from nodes of the chain that agree (see
// evm.Client.Agree).
type otherLog struct {
	chain.Chain
	size uint64
}

func (l *otherLog) Read(_ context.Context, _ chain.AppID, from uint64, _ int) ([]chain.Entry, error) {
	var entries []chain.Entry
	for seq := from; seq < l.size; seq++ {
		entries = append(entries, chain.Entry{Seq: seq, Time: 1, Sender: chain.Address{1}, Data: state.EncodeKVSet("made", []byte{byte(seq)})})
	}
	return entries, nil
}

// A node that starts anew goes by nothing it read until that hashes to the
// head of the chain, also when it is given more entries than the head
// counts: until then it writes nothing.
func TestANodeThatStartsAnewDoesNotGoByALog(t *testing.T) {
	ctx := t.Context()
	owner, second, id := chain.Address{1}, chain.Address{2}, chain.AppID{7}
	mem := &chain.Mem{}
	a := New(mem, id, owner, nil)
	mine := readingKey(t)
	a.Read(owner, mine)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil {
		t.Fatal(err)
	}
	count, _, _ := mem.Head(ctx, id)
	for _, more := range []uint64{0, 3} {
		b := New(&otherLog{Chain: mem, size: count + more}, id, second, nil)
		b.Read(owner, readingKey(t))
		if _, err := b.Write(ctx, state.EncodeKVSet("k", []byte("a secret"))); !errors.Is(err, ErrDiverged) {
			t.Errorf("%d more entries than counted: the write gave %v, want ErrDiverged", more, err)
		}
		if after, _, _ := mem.Head(ctx, id); after != count {
			t.Errorf("%d more entries than counted: it wrote to the chain", more)
		}
		if err := b.Sync(ctx); !errors.Is(err, ErrDiverged) {
			t.Errorf("%d more entries than counted: Sync gave %v, want ErrDiverged", more, err)
		}
	}
}

// A node that was taken off pays for nothing that does nothing.
func TestANodeThatWasTakenOffDoesNotWrite(t *testing.T) {
	ctx := t.Context()
	c, app, owner, second := &chain.Mem{}, chain.AppID{7}, chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	a, b := New(c, app, owner, nil), New(c, app, second, nil)
	a.Read(owner, mine)
	b.Read(owner, hers)
	both := []seal.Public{mine.Public(), hers.Public()}
	name := func(who []seal.Public) {
		t.Helper()
		if _, err := a.SetReaders(ctx, who); err != nil {
			t.Fatal(err)
		}
	}
	name(both)
	for range 3 { // again and again: it catches up each time
		if err := b.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		name(both[:1])
		if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
			t.Fatal(err)
		}
		before, _, _ := c.Head(ctx, app)
		if _, err := b.Write(ctx, state.EncodeKVSet("k", nil)); !errors.Is(err, seal.ErrNoKey) {
			t.Errorf("it writes: %v", err)
		}
		if after, _, _ := c.Head(ctx, app); after != before {
			t.Error("it pays for an entry that does nothing")
		}
		name(both)
	}
	if _, err := b.Write(ctx, state.EncodeKVSet("k", []byte("v"))); err != nil {
		t.Errorf("named again: %v", err)
	}
}

// A chain node whose list of entries is a moment behind its count is waited
// for; one that does not show yet why a node stopped does not let it write.
func TestAChainNodeThatIsBehind(t *testing.T) {
	ctx := t.Context()
	c, app, owner, second := &blind{Chain: &chain.Mem{}}, chain.AppID{7}, chain.Address{1}, chain.Address{2}
	mine, hers := readingKey(t), readingKey(t)
	a, b := New(c, app, owner, nil), New(c, app, second, nil)
	a.Read(owner, mine)
	b.Read(owner, hers)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	c.until = time.Now().Add(300 * time.Millisecond)
	if _, err := a.Write(ctx, state.EncodeKVSet("k", []byte("v"))); err != nil {
		t.Errorf("a write while it is behind: %v", err)
	}
	if err := b.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil {
		t.Fatal(err)
	}
	if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
		t.Fatal(err)
	}
	before, _, _ := c.Chain.Head(ctx, app)
	c.fewer = 1
	if _, err := b.Write(ctx, state.EncodeKVSet("k", nil)); !errors.Is(err, seal.ErrNoKey) {
		t.Errorf("it writes: %v", err)
	}
	if after, _, _ := c.Chain.Head(ctx, app); after != before {
		t.Error("it pays for an entry that does nothing")
	}
}

// late shows entries a while after it counts them.
type late struct {
	chain.Chain
	mu   sync.Mutex
	seen map[uint64]time.Time
}

func (l *late) Head(ctx context.Context, app chain.AppID) (uint64, chain.Hash, error) {
	count, head, err := l.Chain.Head(ctx, app)
	l.mu.Lock()
	defer l.mu.Unlock()
	for seq := count; seq > 0 && l.seen[seq-1].IsZero(); seq-- {
		l.seen[seq-1] = time.Now()
	}
	return count, head, err
}

func (l *late) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	entries, err := l.Chain.Read(ctx, app, from, limit)
	l.mu.Lock()
	defer l.mu.Unlock()
	for i, e := range entries {
		if t := l.seen[e.Seq]; t.IsZero() || time.Since(t) < 150*time.Millisecond {
			return entries[:i], err
		}
	}
	return entries, err
}

// Each of several writers waits for its own entry, not for that of another.
func TestManyWritersAndAChainNodeThatIsBehind(t *testing.T) {
	n := New(&late{Chain: &chain.Mem{}, seen: map[uint64]time.Time{}}, chain.AppID{8}, chain.Address{1}, nil)
	var all sync.WaitGroup
	for w := range 8 {
		all.Go(func() {
			for i := range 4 {
				if _, err := n.Write(t.Context(), state.EncodeKVSet(string(rune('a'+w)), []byte{byte(i)})); err != nil {
					t.Errorf("writer %d: %v", w, err)
				}
			}
		})
	}
	all.Wait()
}

// A private app keeps the rules of a public one: the same entries give the
// same state, also for what is counted in parts (the code of an app, the
// files of a site) and for entries that do nothing.
func TestAPrivateAppKeepsTheRulesOfAPublicOne(t *testing.T) {
	ctx := context.Background()
	at := func() uint64 { return 1_700_000_000 }
	owner := chain.Address{1}
	open := New(&chain.Mem{Now: at}, chain.AppID{9}, owner, nil)
	sealed := New(&chain.Mem{Now: at}, chain.AppID{9}, owner, nil)
	open.SetCheck(anyCode)
	sealed.SetCheck(anyCode)
	key := readingKey(t)
	sealed.Read(owner, key)
	if _, err := sealed.SetReaders(ctx, []seal.Public{key.Public()}); err != nil {
		t.Fatal(err)
	}
	if open.Private() || !sealed.Private() {
		t.Fatalf("private: %v and %v", open.Private(), sealed.Private())
	}
	// The first entry of the private log holds its keys. The public one gets an
	// entry that changes nothing, so that the others have the same number: a
	// queue begins where that says.
	if _, err := open.Write(ctx, state.EncodeKVDel("none")); err != nil {
		t.Fatal(err)
	}
	code := make([]byte, 3*state.MaxValue+5) // four parts, the last one small
	for i := range code {
		code[i] = byte(i * 7)
	}
	page := bytes.Repeat([]byte("<p>serv</p>"), 20_000)
	for name, n := range map[string]*Node{"public": open, "private": sealed} {
		for _, entry := range [][]byte{
			state.EncodeKVSet("customer", []byte("a name")),
			state.EncodeSQL("CREATE TABLE orders (what TEXT, price REAL); INSERT INTO orders VALUES ('coffee', 2.5)", nil),
			state.EncodeQueuePush("q", []byte("job")),
		} {
			if _, err := n.Write(ctx, entry); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
		}
		if _, err := n.Write(ctx, state.EncodeAppChunk([32]byte{}, 0, nil)); !errors.Is(err, state.ErrBadEntry) {
			t.Errorf("%s: an empty part of the code: %v", name, err)
		}
		if _, err := n.Write(ctx, state.EncodeSQL("SELECT nonsense", nil)); !errors.Is(err, state.ErrSQL) {
			t.Errorf("%s: bad SQL: %v", name, err)
		}
		if _, err := n.Deploy(ctx, code); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := n.DeploySite(ctx, map[string]File{"index.html": {ContentType: "text/html", Data: page}}); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
	root := func(n *Node) (r chain.Hash) {
		n.View(func(m *state.Machine) { r = m.Root() })
		return r
	}
	if root(open) != root(sealed) {
		t.Errorf("the same entries give another state: %x and %x", root(open), root(sealed))
	}
	public, ok := open.AppHash()
	private, alsoOK := sealed.AppHash()
	if !ok || !alsoOK || public != private {
		t.Errorf("the code of the app: %x (%v) and %x (%v)", public, ok, private, alsoOK)
	}
}

// lines is a log that a test reads; nodes write to it from their own goroutines.
type lines struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lines) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// logged makes the default log of the process a text that the test reads.
func logged(t *testing.T) *lines {
	t.Helper()
	was, out := slog.Default(), &lines{}
	slog.SetDefault(slog.New(slog.NewTextHandler(out, nil)))
	t.Cleanup(func() { slog.SetDefault(was) })
	return out
}

// A node older than v0.21.0 knows nothing of sealing, and its account writes in
// the open to a private app. Nothing in code can stop it, but a new node says
// so, once for each account, and what it says changes nothing it computes.
func TestAnOldWriterIsSaidOnce(t *testing.T) {
	ctx := t.Context()
	out := logged(t)
	c, app := &chain.Mem{}, chain.AppID{7}
	owner, old, other := chain.Address{1}, chain.Address{2}, chain.Address{3}
	key := readingKey(t)
	a := New(c, app, owner, nil)
	a.Read(owner, key)
	if _, err := a.SetReaders(ctx, []seal.Public{key.Public()}); err != nil {
		t.Fatal(err)
	}
	inTheOpen := func(who chain.Address) {
		t.Helper()
		if _, err := c.Append(ctx, app, who, state.EncodeKVSet("k", []byte("in the open"))); err != nil {
			t.Fatal(err)
		}
	}
	for _, who := range []chain.Address{old, old, other, old} {
		inTheOpen(who)
	}
	if _, err := a.Write(ctx, state.EncodeKVSet("sealed", []byte("v"))); err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	said := func(who chain.Address) int { return strings.Count(out.String(), "account="+who.String()) }
	if said(old) != 1 || said(other) != 1 || said(owner) != 0 {
		t.Errorf("once for each account that writes in the open, and for none that seals: %s", out)
	}
	for _, want := range []string{"level=WARN", "older than v0.21.0", "off as a writer"} {
		if !strings.Contains(out.String(), want) {
			t.Errorf("the line does not say %q: %s", want, out)
		}
	}
	a.View(func(m *state.Machine) {
		if v, ok := m.KV("k"); ok {
			t.Errorf("what was written in the open is kept: %q", v)
		}
		if v, _ := m.KV("sealed"); string(v) != "v" {
			t.Errorf("what was sealed is lost: %q", v)
		}
	})

	// Again later: the same account is not said again, a new one is.
	inTheOpen(old)
	inTheOpen(chain.Address{4})
	if err := a.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if said(old) != 1 || said(chain.Address{4}) != 1 {
		t.Errorf("later: %s", out)
	}
}

// listed is a chain that tells who may write.
type listed struct {
	chain.Chain
	off map[chain.Address]bool // who may not any more
	err error                  // what it answers instead, when set
}

func (l *listed) MayWrite(_ context.Context, _ chain.AppID, account chain.Address) (bool, error) {
	return !l.off[account], l.err
}

// Entries that are not sealed stay in the log for good, and every start reads
// them again. An account that is no writer any more is not said then: there
// is nothing left to do about it. One that may still write is, and so is one
// the chain does not answer about.
func TestAnOldWriterThatWasTakenOffIsNotSaid(t *testing.T) {
	ctx := t.Context()
	c, app := &listed{Chain: &chain.Mem{}, off: map[chain.Address]bool{}}, chain.AppID{7}
	owner, gone, still := chain.Address{1}, chain.Address{2}, chain.Address{3}
	key := readingKey(t)
	start := func() *Node {
		n := New(c, app, owner, nil)
		n.Read(owner, key)
		return n
	}
	if _, err := start().SetReaders(ctx, []seal.Public{key.Public()}); err != nil {
		t.Fatal(err)
	}
	inTheOpen := func(who chain.Address) {
		t.Helper()
		if _, err := c.Append(ctx, app, who, state.EncodeKVSet("k", nil)); err != nil {
			t.Fatal(err)
		}
	}
	inTheOpen(gone)
	inTheOpen(still)
	c.off[gone] = true

	out := logged(t)
	said := func(who chain.Address) int { return strings.Count(out.String(), "account="+who.String()) }
	n := start()
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if said(gone) != 0 || said(still) != 1 {
		t.Errorf("a start says the account taken off %d times, want 0, and the other %d times, want 1: %s", said(gone), said(still), out)
	}

	// Made a writer again, and still in the open: now it is said.
	delete(c.off, gone)
	inTheOpen(gone)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if said(gone) != 1 || said(still) != 1 {
		t.Errorf("a writer again: said %d and %d times, want once each: %s", said(gone), said(still), out)
	}

	c.off[gone], c.err = true, errors.New("no answer")
	if err := start().Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if said(gone) != 2 {
		t.Errorf("the chain does not answer who may write: said %d times, want 2: %s", said(gone), out)
	}
}

// A host tries an app that does not start again and again, each time with a
// new node that reads the log from its beginning: the tries say nothing of
// the accounts that write in the open.
func TestAnOldWriterIsNotSaidAtEachTry(t *testing.T) {
	ctx := t.Context()
	c, app := &chain.Mem{}, chain.AppID{7}
	owner, second, old := chain.Address{1}, chain.Address{2}, chain.Address{3}
	mine, hers := readingKey(t), readingKey(t)
	a := New(c, app, owner, nil)
	a.Read(owner, mine)
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public(), hers.Public()}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Append(ctx, app, old, state.EncodeKVSet("k", nil)); err != nil {
		t.Fatal(err)
	}
	if err := a.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := a.SetReaders(ctx, []seal.Public{mine.Public()}); err != nil { // she cannot read on
		t.Fatal(err)
	}
	out := logged(t)
	for range 3 {
		b := New(c, app, second, nil)
		b.Read(owner, hers)
		if err := b.Sync(ctx); !errors.Is(err, seal.ErrNoKey) {
			t.Fatalf("Sync gave %v, want ErrNoKey", err)
		}
		if b.Status().Applied < 2 {
			t.Fatalf("it stopped at entry %d, before the one in the open", b.Status().Applied)
		}
	}
	if n := strings.Count(out.String(), "account="); n != 0 {
		t.Errorf("three tries said %d lines, want none: %s", n, out)
	}
}

// What a log can make a node hold is limited: accounts that write in the open
// are remembered up to a number, and the node says so once when that is reached.
func TestOldWritersAreNotRememberedWithoutLimit(t *testing.T) {
	ctx := t.Context()
	out := logged(t)
	c, app, owner := &chain.Mem{}, chain.AppID{7}, chain.Address{1}
	key := readingKey(t)
	a := New(c, app, owner, nil)
	a.Read(owner, key)
	if _, err := a.SetReaders(ctx, []seal.Public{key.Public()}); err != nil {
		t.Fatal(err)
	}
	for i := range 3 * maxUnsealed {
		if _, err := c.Append(ctx, app, chain.Address{byte(i), byte(i >> 8), 9}, state.EncodeKVSet("k", nil)); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if n := len(a.unsealed.accounts); n != maxUnsealed {
		t.Errorf("%d accounts are remembered, at most %d", n, maxUnsealed)
	}
	if n, want := strings.Count(out.String(), "level=WARN"), maxUnsealed+1; n != want {
		t.Errorf("%d lines, want %d: one for each account that is remembered, and one that says the rest is not", n, want)
	}
	if !strings.Contains(out.String(), "no more accounts are said") {
		t.Error("the node does not say that it stops")
	}
}
