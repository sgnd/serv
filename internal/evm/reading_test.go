package evm

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
)

// refusal is an error a faked node answers with (see fakeNode).
type refusal struct {
	code    int
	message string
}

// ledger is a node of a chain with the log of one app, faked. Entry i is in
// block at[i]. It answers as a node does: about the block it is asked for,
// and with the logs of the blocks and entries it is asked for.
type ledger struct {
	mu     sync.Mutex
	newest uint64
	at     []uint64
	branch string // two hex digits; another one makes all blocks from fork on other blocks
	fork   uint64
	most   uint64   // the most blocks it gives logs of at once; 0: any number
	refuse *refusal // its answer to every question for logs, when set
	tired  int      // once it answered as many it says that it was asked too often, naps times; 0: never
	naps   int
	during func() // runs at each question for logs, when set

	answered [][2]uint64 // the first and the last block of each question for logs it answered
	refused  int         // how many it refused
}

var (
	ledgerApp      = chain.AppID{7}
	ledgerContract = chain.Address{0xc0}
)

func (l *ledger) url(t *testing.T) string {
	c := &Client{contract: ledgerContract}
	return fakeNode(t, func(method string, params []json.RawMessage) any {
		l.mu.Lock()
		defer l.mu.Unlock()
		number := func(text string) uint64 {
			if text == "latest" {
				return l.newest
			}
			n, err := parseQuantity(text)
			if err != nil {
				t.Errorf("%s: %v", method, err)
				return 0
			}
			return n.Uint64()
		}
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_blockNumber":
			return quantity(l.newest)
		case "eth_getBlockByNumber":
			var text string
			if err := json.Unmarshal(params[0], &text); err != nil {
				return nil
			}
			return map[string]any{"number": quantity(number(text)), "hash": l.hash(number(text))}
		case "eth_call":
			block := l.newest
			var by struct{ BlockHash string }
			if json.Unmarshal(params[1], &by) == nil {
				block = number("0x" + by.BlockHash[4:])
				if by.BlockHash != l.hash(block) {
					return nil
				}
			}
			var count uint64
			var head chain.Hash
			for i, at := range l.at {
				if at <= block {
					e, _ := c.entryOf(logFor(c, ledgerApp, uint64(i), at), ledgerApp)
					count, head = count+1, chain.Link(head, e)
				}
			}
			return "0x" + hexWord(addressOf46) + hex.EncodeToString(word(count)) + hex.EncodeToString(head[:])
		case "eth_getLogs":
			var filter struct {
				FromBlock, ToBlock string
				Topics             []json.RawMessage
			}
			var seqs []string
			if json.Unmarshal(params[0], &filter) != nil || len(filter.Topics) != 3 || json.Unmarshal(filter.Topics[2], &seqs) != nil {
				return nil
			}
			first, last := number(filter.FromBlock), number(filter.ToBlock)
			if l.during != nil {
				l.during()
			}
			if l.tired > 0 && len(l.answered) >= l.tired && l.naps > 0 {
				l.naps--
				return refusal{429, "too many requests"}
			}
			if l.refuse != nil {
				l.refused++
				return *l.refuse
			}
			if l.most > 0 && last >= first && last-first >= l.most {
				l.refused++
				return refusal{-32005, "query exceeds the limit of blocks"}
			}
			l.answered = append(l.answered, [2]uint64{first, last})
			logs := []rpcLog{}
			for _, text := range seqs {
				seq := number(text)
				if seq < uint64(len(l.at)) && l.at[seq] >= first && l.at[seq] <= last {
					logs = append(logs, logFor(c, ledgerApp, seq, l.at[seq]))
				}
			}
			return logs
		}
		return nil
	})
}

// hash is the hash of a block of the branch the chain is on.
func (l *ledger) hash(number uint64) string {
	if number < l.fork {
		return fmt.Sprintf("0x%064x", number)
	}
	return fmt.Sprintf("0x%s%062x", l.branch, number)
}

// change changes the chain, and forgets what it was asked.
func (l *ledger) change(f func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	f()
	l.answered, l.refused = nil, 0
}

// was tells which blocks were asked for logs of, and how often that was
// refused.
func (l *ledger) was() (answered [][2]uint64, refused int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.answered, l.refused
}

// open is a client of the ledger that reads it so.
func (l *ledger) open(t *testing.T, r Reading) *Client {
	t.Helper()
	c, err := Dial(t.Context(), l.url(t), "", ledgerContract)
	if err != nil {
		t.Fatal(err)
	}
	c.SetReading(r)
	return c
}

// reads checks that a head counts count entries, and that those from entry
// from on are read.
func reads(t *testing.T, c *Client, from, count uint64) {
	t.Helper()
	got, _, err := c.Head(t.Context(), ledgerApp)
	if err != nil || got != count {
		t.Fatalf("head: %d entries, %v; want %d", got, err, count)
	}
	for from < count {
		entries, err := c.Read(t.Context(), ledgerApp, from, int(count-from))
		if err != nil || len(entries) == 0 {
			t.Fatalf("read from entry %d: %d entries, %v; want some of %d", from, len(entries), err, count-from)
		}
		for _, e := range entries {
			if e.Seq != from {
				t.Fatalf("read entry %d, want %d", e.Seq, from)
			}
			from++
		}
	}
}

// A service that gives the logs of 1,000 blocks at once is asked for no more
// than it gives, once it refused; every block is asked for, and none twice.
func TestALogIsReadInParts(t *testing.T) {
	l := &ledger{newest: 100_000, at: []uint64{5, 40_000, 40_001, 99_990}, branch: "11", most: 1000}
	c := l.open(t, Reading{})
	// from checks that the questions follow each other from block first on, up
	// to block last at least.
	from := func(first, last uint64) {
		t.Helper()
		answered, _ := l.was()
		next := first
		for _, part := range answered {
			if part[0] != next {
				t.Fatalf("asked from block %d on, want %d", part[0], next)
			}
			next = part[1] + 1
		}
		if next <= last {
			t.Errorf("asked up to block %d, want %d", next-1, last)
		}
	}
	reads(t, c, 0, 4)
	from(0, 99_990)
	_, refused := l.was()
	if refused == 0 || refused > 20 {
		t.Errorf("%d questions were refused, want a few: the size that works is remembered", refused)
	}

	// Nobody writes for long, and a head says so: what is older than that
	// head is not searched again. That holds too when more heads come before
	// the next read, and the search goes on past its first part.
	head := func() {
		t.Helper()
		if _, _, err := c.Head(t.Context(), ledgerApp); err != nil {
			t.Fatal(err)
		}
	}
	head()
	l.change(func() { l.newest, l.at = 100_600, append(l.at, 100_500) })
	reads(t, c, 4, 5)
	from(100_001, 100_500)

	head()
	for _, at := range []uint64{102_000, 103_500, 104_900} {
		l.change(func() { l.newest, l.at = at+50, append(l.at, at) })
		head()
	}
	reads(t, c, 5, 8)
	from(100_601, 104_900)
}

// What a head said about a block does not count when the chain moved to
// another branch: the entry is found in a block that was empty before.
func TestABlockThatLeftTheChainIsSearchedAgain(t *testing.T) {
	l := &ledger{newest: 5000, at: []uint64{4000}, branch: "11", most: 1000}
	c := l.open(t, Reading{})
	reads(t, c, 0, 1)
	if _, _, err := c.Head(t.Context(), ledgerApp); err != nil {
		t.Fatal(err)
	}
	l.change(func() { l.newest, l.branch, l.at = 5010, "22", append(l.at, 4990) })
	reads(t, c, 1, 2)
}

// quick makes questions that failed be asked again at once.
func quick(t *testing.T) {
	t.Helper()
	was := askAgainAfter
	askAgainAfter = time.Millisecond
	t.Cleanup(func() { askAgainAfter = was })
}

// A long search that ends in an error is not begun anew: the next read goes
// on at the block where it ended, also for a node that starts anew.
func TestALongReadKeepsItsProgress(t *testing.T) {
	quick(t)
	l := &ledger{newest: 100_000, at: []uint64{90_000}, branch: "11", most: 1000, tired: 40, naps: 1000}
	c := l.open(t, Reading{})
	if _, _, err := c.Head(t.Context(), ledgerApp); err != nil {
		t.Fatal(err)
	}
	if entries, err := c.Read(t.Context(), ledgerApp, 0, 1); err == nil || !strings.Contains(err.Error(), "too many requests") {
		t.Fatalf("read: %d entries, %v; want the error of the service", len(entries), err)
	}
	answered, _ := l.was()
	if len(answered) != 40 {
		t.Fatalf("%d questions were answered, want 40", len(answered))
	}
	next := answered[39][1] + 1
	l.change(func() { l.tired = 0 })
	c.Forget(ledgerApp)
	reads(t, c, 0, 1)
	if answered, _ := l.was(); len(answered) == 0 || answered[0][0] != next {
		t.Errorf("the next read asked for blocks %v, want from block %d on", answered[:min(1, len(answered))], next)
	}
}

// A question that fails once in a long search is asked again.
func TestAQuestionThatFailsIsAskedAgain(t *testing.T) {
	quick(t)
	l := &ledger{newest: 100_000, at: []uint64{90_000}, branch: "11", most: 1000, tired: 40, naps: 2}
	reads(t, l.open(t, Reading{}), 0, 1)
}

// What was found before the error is given.
func TestEntriesBeforeAnErrorAreRead(t *testing.T) {
	quick(t)
	l := &ledger{newest: 100_000, at: []uint64{5000, 90_000}, branch: "11", most: 1000, tired: 10, naps: 1000}
	c := l.open(t, Reading{})
	if _, _, err := c.Head(t.Context(), ledgerApp); err != nil {
		t.Fatal(err)
	}
	if entries, err := c.Read(t.Context(), ledgerApp, 0, 2); err != nil || len(entries) != 1 || entries[0].Seq != 0 {
		t.Errorf("read: %v, %v; want entry 0", entries, err)
	}
}

// The newest blocks leave the chain while the log is searched: what was found
// is not used, and the next read begins at the block it was found in.
func TestAReadWhileTheChainMoves(t *testing.T) {
	l := &ledger{newest: 100_000, at: []uint64{90_000}, branch: "11", fork: 99_990, most: 1000}
	l.during = func() {
		if len(l.answered) == 40 {
			l.branch = "22"
		}
	}
	c := l.open(t, Reading{})
	if _, _, err := c.Head(t.Context(), ledgerApp); err != nil {
		t.Fatal(err)
	}
	if entries, err := c.Read(t.Context(), ledgerApp, 0, 1); !errors.Is(err, chain.ErrMoved) {
		t.Fatalf("read: %d entries, %v; want ErrMoved", len(entries), err)
	}
	l.change(func() { l.during = nil })
	reads(t, c, 0, 1)
	if answered, _ := l.was(); len(answered) != 1 || answered[0][0] != 90_000 {
		t.Errorf("the next read asked for blocks %v, want one question from block 90000 on", answered)
	}
}

// What is remembered of a long log does not grow with each entry.
func TestCursorsDoNotPileUp(t *testing.T) {
	c := &Client{cursors: map[chain.AppID][]cursor{}}
	for next := range uint64(6400) {
		c.learn(ledgerApp, cursor{next: next, block: next + 1})
	}
	if n := len(c.cursors[ledgerApp]); n > 300 {
		t.Errorf("%d cursors for 6400 entries, want about 200", n)
	}
	for _, from := range []uint64{0, 100, 6399, 9000} {
		if cur := c.cursorOf(ledgerApp, from); cur.next > from || from-cur.next > 2*maxReadBatch && from < 6400 {
			t.Errorf("the cursor for entry %d is that of %d", from, cur.next)
		}
	}
}

// A service that was asked too often, or that does not know the call, is not
// asked for less and less: that would make it worse.
func TestARefusalThatIsNotAboutTheSize(t *testing.T) {
	for _, r := range []refusal{{429, "too many requests"}, {-32601, "the method does not exist"}} {
		l := &ledger{newest: 100_000, at: []uint64{5}, branch: "11", refuse: &r}
		if _, err := l.open(t, Reading{}).Read(t.Context(), ledgerApp, 0, 1); err == nil || !strings.Contains(err.Error(), r.message) {
			t.Errorf("%s: %v", r.message, err)
		}
		if _, refused := l.was(); refused != 1 {
			t.Errorf("%s: asked %d times, want once", r.message, refused)
		}
	}
	// One that refuses everything ends in its error.
	l := &ledger{newest: 100_000, at: []uint64{5}, branch: "11", refuse: &refusal{-32000, "no logs here"}}
	if _, err := l.open(t, Reading{}).Read(t.Context(), ledgerApp, 0, 1); err == nil || !strings.Contains(err.Error(), "no logs here") {
		t.Errorf("a service without logs: %v", err)
	}
}

// Blocks before the one the reading begins at are not searched.
func TestTheLogIsReadFromItsBlock(t *testing.T) {
	l := &ledger{newest: 5000, at: []uint64{4200}, branch: "11"}
	reads(t, l.open(t, Reading{FromBlock: 4100}), 0, 1)
	if answered, _ := l.was(); len(answered) != 1 || answered[0] != [2]uint64{4100, 5000} {
		t.Errorf("asked for blocks %v, want 4100 to 5000", answered)
	}
}

// A node applies an entry once its block has the confirmations asked for, and
// asks for no block that has fewer.
func TestAnEntryWaitsForItsConfirmations(t *testing.T) {
	l := &ledger{newest: 20, at: []uint64{5, 10, 18}, branch: "11"}
	c := l.open(t, Reading{Confirmations: 6})
	n := node.New(c, ledgerApp, chain.Address{1}, nil)
	for _, step := range []struct{ newest, applied uint64 }{{20, 2}, {23, 2}, {24, 3}} {
		l.change(func() { l.newest = step.newest })
		if err := n.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := n.Status().Applied; got != step.applied {
			t.Errorf("at block %d the node applied %d entries, want %d", step.newest, got, step.applied)
		}
		answered, _ := l.was()
		for _, part := range answered {
			if part[1] > step.newest-6 {
				t.Errorf("at block %d it asked for logs up to block %d", step.newest, part[1])
			}
		}
	}

	l.change(func() { l.newest = 3 })
	young := l.open(t, Reading{Confirmations: 6})
	if _, _, err := young.Head(t.Context(), ledgerApp); err == nil || !strings.Contains(err.Error(), "6 confirmations") {
		t.Errorf("a chain of 3 blocks: %v, want an error that names the confirmations", err)
	}
	if _, err := young.Owner(t.Context(), ledgerApp); err == nil {
		t.Error("a chain of 3 blocks: an owner is taken without the confirmations")
	}
}

// Confirmations are counted from the newest block that all nodes of the chain
// hold, and the nodes must agree on the block below them too.
func TestNodesAgreeBelowTheConfirmations(t *testing.T) {
	a := &ledger{newest: 20, at: []uint64{5, 10, 13}, branch: "11"}
	b := &ledger{newest: 18, at: []uint64{5, 10, 13}, branch: "11"}
	c := a.open(t, Reading{Confirmations: 6})
	if err := c.Agree(t.Context(), b.url(t)); err != nil {
		t.Fatal(err)
	}
	reads(t, c, 0, 2) // at block 12
	b.change(func() { b.newest = 19 })
	reads(t, c, 2, 3) // at block 13
	b.change(func() { b.branch = "22" })
	if count, _, err := c.Head(t.Context(), ledgerApp); !errors.Is(err, ErrDisagree) {
		t.Errorf("another block below the confirmations: %d entries, %v; want ErrDisagree", count, err)
	}
}

// Settle waits until all that the account sent has the confirmations asked
// for, and does not wait for ever for what no block takes.
func TestSettleWaitsForWhatWasSent(t *testing.T) {
	defer func(poll, wait time.Duration) { confirmPoll, receiptWait = poll, wait }(confirmPoll, receiptWait)
	confirmPoll = time.Millisecond
	var mu sync.Mutex
	newest, takenAt := uint64(9), uint64(12) // the block that takes the last of 7 transactions; 0: none does
	url := fakeNode(t, func(method string, params []json.RawMessage) any {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_blockNumber":
			newest++
			return quantity(newest)
		case "eth_getTransactionCount":
			var at string
			if err := json.Unmarshal(params[1], &at); err != nil {
				return nil
			}
			block := newest
			if at == "pending" {
				return "0x7"
			}
			if at != "latest" {
				n, err := parseQuantity(at)
				if err != nil {
					return nil
				}
				block = n.Uint64()
			}
			if takenAt == 0 || block < takenAt {
				return "0x6"
			}
			return "0x7"
		}
		return nil
	})
	for _, tc := range []struct{ confirmations, until uint64 }{{0, 12}, {3, 15}} {
		mu.Lock()
		newest = 9
		mu.Unlock()
		c, err := Dial(t.Context(), url, keyOf46, chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		c.SetReading(Reading{Confirmations: tc.confirmations})
		if err := c.Settle(t.Context()); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		if newest != tc.until {
			t.Errorf("with %d confirmations settled at block %d, want %d", tc.confirmations, newest, tc.until)
		}
		mu.Unlock()
	}
	mu.Lock()
	takenAt = 0
	mu.Unlock()
	receiptWait = 200 * time.Millisecond
	c, err := Dial(t.Context(), url, keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Settle(t.Context()); !errors.Is(err, ErrNotConfirmed) {
		t.Errorf("no block takes it: %v, want ErrNotConfirmed", err)
	}
}

// A write is done when its block has the confirmations asked for. When the
// chain moves to another branch meanwhile, what counts is the block that has
// the transaction then, and the entry in it.
func TestAWriteWaitsForItsConfirmations(t *testing.T) {
	defer func(poll, wait time.Duration) { confirmPoll, receiptWait = poll, wait }(confirmPoll, receiptWait)
	confirmPoll = time.Millisecond
	in := func(block, seq uint64) any {
		return map[string]any{
			"status": "0x1", "blockNumber": quantity(block),
			"logs": []rpcLog{logFor(&Client{contract: ledgerContract}, ledgerApp, seq, block)},
		}
	}
	nowhere := json.RawMessage("null")
	open := func(t *testing.T, s *sent) *Client {
		t.Helper()
		c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", nil), keyOf46, ledgerContract)
		if err != nil {
			t.Fatal(err)
		}
		c.SetReading(Reading{Confirmations: 3})
		return c
	}

	number := uint64(9) // each question for the newest block finds one more
	s := &sent{
		newest: func() any { number++; return quantity(number) },
		receipt: func() any {
			switch {
			case number < 12:
				return in(10, 5)
			case number < 14: // the chain moved to a branch without it
				return nowhere
			}
			return in(14, 6)
		},
	}
	e, err := open(t, s).Append(t.Context(), ledgerApp, chain.Address{}, []byte("hi"))
	if err != nil || e.Seq != 6 {
		t.Errorf("entry %d, %v; want entry 6, that of the block that stayed", e.Seq, err)
	}
	s.mu.Lock()
	if number != 17 {
		t.Errorf("the write was done at block %d, want 17: 3 above its own", number)
	}
	s.mu.Unlock()

	receiptWait = time.Second
	seen, grown := false, uint64(9)
	for name, s := range map[string]*sent{
		"the chain does not grow": {newest: func() any { return quantity(10) }, receipt: func() any { return in(10, 5) }},
		"no block has it any more": {
			newest: func() any { grown++; return quantity(grown) },
			receipt: func() any {
				if !seen {
					seen = true
					return in(10, 5)
				}
				return nowhere
			},
		},
	} {
		if _, err := open(t, s).Append(t.Context(), ledgerApp, chain.Address{}, []byte("hi")); !errors.Is(err, ErrNotConfirmed) {
			t.Errorf("%s: %v, want ErrNotConfirmed", name, err)
		}
	}
}
