// Package evm is the chain.Chain of an EVM chain: it talks JSON-RPC to a node
// and uses the ServLog contract (contracts/ServLog.sol).
package evm

import (
	"bytes"
	"cmp"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math/big"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/decred/dcrd/dcrec/secp256k1/v4"
	"github.com/decred/dcrd/dcrec/secp256k1/v4/ecdsa"
	"golang.org/x/crypto/sha3"

	"github.com/sgnd/serv/internal/chain"
)

// servLogHex is the creation code of ServLog, built by `forge build`.
// TestBytecodeMatchesTheBuild fails when it is older than the contract.
//
//go:embed servlog.hex
var servLogHex string

const (
	maxResponse  = 32 << 20
	maxReadBatch = 64 // seq values in one eth_getLogs filter
	receiptPoll  = 200 * time.Millisecond

	firstPart = 10_000 // blocks a log is read in at first when all of them at once are refused: the limit of many services
	growAfter = 16     // parts of the largest size that are answered before a larger one is tried
	fewParts  = 16     // parts a read asks for before it gives back what it found
	proofDeep = 64     // blocks below the newest one that the proof of a long read is: see cursor
	askTimes  = 5      // times a question in the middle of a read is asked again
)

// askAgainAfter is the first wait before a question is asked again; it
// doubles. A service that was asked too often answers after a while.
var askAgainAfter = time.Second

// Reading is how a client reads the chain. The zero value reads all of it, up
// to its newest block.
type Reading struct {
	// Confirmations is how many blocks have to be on top of a block before
	// what is in it counts: for Owner, Head and Read, and before a
	// transaction is taken as done. A chain that takes back fewer blocks than
	// that takes back nothing a node applied.
	Confirmations uint64
	// FromBlock is a block that no entry of any app is before, such as the
	// one ServLog was put in: older ones are not searched.
	FromBlock uint64
}

// SetReading says how the client reads the chain. It is called before the
// client is used.
func (c *Client) SetReading(r Reading) { c.reading = r }

// CheckFromBlock refuses a first block (see Reading) that the chain has not
// reached: no entry of an app would be found before that block comes.
func (c *Client) CheckFromBlock(ctx context.Context) error {
	if c.reading.FromBlock == 0 {
		return nil
	}
	newest, err := c.newestHeld(ctx)
	if err != nil {
		return err
	}
	if c.reading.FromBlock > newest {
		return fmt.Errorf("from_block (-from-block) is %d, and the newest block of the chain is %d: give the block the log contract was put in, or leave it out", c.reading.FromBlock, newest)
	}
	return nil
}

// FromBlock is the first block this client searches for entries: that of
// Reading, or the block that Deploy put ServLog in.
func (c *Client) FromBlock() uint64 { return c.reading.FromBlock }

// ErrTooCostly means a transaction was not sent because it could cost more
// than the limit set with LimitCost.
var ErrTooCostly = errors.New("transaction not sent: it could cost too much")

// receiptWait is how long a transaction may take to get into a block. The
// transactions of a client go one after the other: without an end to the
// wait, one that no block takes would hold up all that come after it.
var receiptWait = 5 * time.Minute

// ErrNoReceipt means that a transaction was sent, and that no block took it
// within the time a client waits. It comes with chain.ErrSent.
var ErrNoReceipt = errors.New("no block has it yet")

// confirmPoll is how often the chain is asked whether a transaction has the
// confirmations it needs.
var confirmPoll = time.Second

// ErrNotConfirmed means that a transaction was sent, and did not get the
// confirmations asked for (see Reading): for the time of receiptWait no block
// had it, or the chain did not grow. It comes with chain.ErrSent.
var ErrNotConfirmed = errors.New("it does not have the confirmations asked for yet")

// ErrStalled means that a transaction was not sent: while it waited for its
// turn, no block took the one before it for the time a client waits.
var ErrStalled = errors.New("not sent: no block took the transaction before it")

// LimitCost makes the client refuse to send a transaction that could take
// more than max wei from the account.
func (c *Client) LimitCost(max *big.Int) { c.maxCost = max }

// ChainID is the id of the chain the node says it serves. Transactions are
// signed for this chain only.
func (c *Client) ChainID() *big.Int { return new(big.Int).Set(c.chainID) }

// ErrNoKey means a write was asked of a client that has no account.
var ErrNoKey = errors.New("no private key: this client can only read")

// ErrDisagree means that the nodes of the chain a client asks (see Agree)
// do not give the same answer at the same block, or are too far apart for
// one block to be asked about.
var ErrDisagree = errors.New("the nodes of the chain that are asked do not agree")

// MaxBlocksApart is how many blocks the nodes to agree with (see Agree)
// may be apart. They are asked about the newest block all of them hold;
// when one of them holds a block more than this many above it, nothing is
// answered. So what they agree on is at most this many blocks old. Honest
// nodes are a block or two apart while a block goes round.
const MaxBlocksApart = 8

var (
	selCreate   = selector("create(bytes32)")
	selAppend   = selector("append(bytes32,bytes)")
	selApps     = selector("apps(bytes32)")
	topicAppend = keccak([]byte("Appended(bytes32,uint64,address,uint64,bytes)"))
)

// Client is one account on one EVM chain.
type Client struct {
	url      string
	http     *http.Client
	key      *secp256k1.PrivateKey
	from     chain.Address
	chainID  *big.Int
	maxCost  *big.Int // nil: no limit
	contract chain.Address
	reading  Reading
	others   []*Client // nodes of the same chain that must give the same owner and head; see Agree

	send    sync.Mutex // one transaction at a time, so nonces do not collide
	stalled time.Time  // when the last one was given up that no block took; send is held

	mu      sync.Mutex
	cursors map[chain.AppID][]cursor // in the order of next
	agreed  uint64                   // the newest block the nodes to agree with were asked about: never an older one after it
	pins    map[chain.AppID]block    // the block the newest head of each app was read at; a read checks it is still on the chain
	part    uint64                   // the most blocks asked for logs of at once; 0: nothing was refused yet
	full    int                      // how many parts of that size were answered since it was set
}

// block is one block of the chain.
type block struct {
	number uint64
	hash   string // 0x and 64 hex characters
}

// blockAt asks the node of this client for the block at, a number in hex or
// "latest".
func (c *Client) blockAt(ctx context.Context, at string) (block, error) {
	var b struct {
		Number string `json:"number"`
		Hash   string `json:"hash"`
	}
	if err := c.rpc(ctx, &b, "eth_getBlockByNumber", at, false); err != nil {
		return block{}, err
	}
	number, err := parseQuantity(b.Number)
	raw, err2 := hex.DecodeString(strings.TrimPrefix(b.Hash, "0x"))
	if err != nil || !number.IsUint64() || err2 != nil || len(raw) != 32 {
		return block{}, fmt.Errorf("eth_getBlockByNumber: block %s has no number or hash", at)
	}
	return block{number.Uint64(), "0x" + hex.EncodeToString(raw)}, nil
}

// cursor remembers where the entries of an app from next on begin, so that a
// read does not search the chain from its first block.
type cursor struct {
	next  uint64
	block uint64 // the block of the entry before next: no later one is in an older block. 0: not known
	// No entry from next on is in the block clear or an older one. That holds
	// while proof is on the chain, a block that is not older than clear. No
	// hash: nothing of it is known.
	clear uint64
	proof block
}

// find is where the cursor of next is among those of app, or would be. c.mu
// is held.
func (c *Client) find(app chain.AppID, next uint64) (i int, there bool) {
	return slices.BinarySearchFunc(c.cursors[app], next, func(cur cursor, next uint64) int { return cmp.Compare(cur.next, next) })
}

// cursorOf is the newest cursor of app that helps to read from entry from on.
func (c *Client) cursorOf(app chain.AppID, from uint64) cursor {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, there := c.find(app, from)
	switch {
	case there:
		return c.cursors[app][i]
	case i > 0:
		return c.cursors[app][i-1]
	}
	return cursor{}
}

// learn adds what cur says to what is known of its next. It keeps about two
// cursors for as many entries as one read gives.
func (c *Client) learn(app chain.AppID, cur cursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, there := c.find(app, cur.next)
	all := c.cursors[app]
	if there {
		old := all[i]
		if cur.block == 0 {
			cur.block = old.block
		}
		if cur.proof.hash == "" || old.proof.hash != "" && old.clear >= cur.clear {
			cur.clear, cur.proof = old.clear, old.proof
		}
		all[i] = cur
		return
	}
	all = slices.Insert(all, i, cur)
	if i >= 2 && cur.next-all[i-2].next <= maxReadBatch {
		all = slices.Delete(all, i-1, i)
	}
	c.cursors[app] = all
}

// unlearn takes back what cur says about clear: its proof left the chain, or
// nothing was found after it.
func (c *Client) unlearn(app chain.AppID, cur cursor) {
	c.mu.Lock()
	defer c.mu.Unlock()
	i, there := c.find(app, cur.next)
	if !there || c.cursors[app][i].proof != cur.proof {
		return // another read knows better by now
	}
	c.cursors[app][i].clear, c.cursors[app][i].proof = 0, block{}
	if c.cursors[app][i].block == 0 {
		c.cursors[app] = slices.Delete(c.cursors[app], i, i+1)
	}
}

// Dial connects to the node at url. keyHex is the account's private key as
// hex, or empty for a client that only reads; contract is the address of ServLog, or the zero address before Deploy.
func Dial(ctx context.Context, url, keyHex string, contract chain.Address) (*Client, error) {
	c := &Client{
		url:      url,
		http:     &http.Client{Timeout: 30 * time.Second, Transport: redirects{}},
		contract: contract,
		cursors:  make(map[chain.AppID][]cursor),
	}
	if keyHex != "" { // without a key the client can read but not send
		raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(keyHex), "0x"))
		if err != nil || len(raw) != 32 {
			return nil, errors.New("private key must be 64 hex characters") // never echo the key
		}
		// Taken modulo the order, a larger key would sign as another
		// account than the one written; zero signs as none.
		var scalar secp256k1.ModNScalar
		if overflow := scalar.SetByteSlice(raw); overflow || scalar.IsZero() {
			return nil, errors.New("private key must be above 0 and below the order of secp256k1")
		}
		c.key = secp256k1.NewPrivateKey(&scalar)
		copy(c.from[:], keccak(c.key.PubKey().SerializeUncompressed()[1:])[12:])
	}
	var err error
	var id string
	if err := c.rpc(ctx, &id, "eth_chainId"); err != nil {
		return nil, fmt.Errorf("asking the chain id: %w", err)
	}
	if c.chainID, err = parseQuantity(id); err != nil {
		return nil, fmt.Errorf("chain id: %w", err)
	}
	return c, nil
}

// Address is the account this client signs with.
func (c *Client) Address() chain.Address { return c.from }

// Contract is the address of ServLog this client uses.
func (c *Client) Contract() chain.Address { return c.contract }

// Deploy puts a new ServLog on the chain and makes the client use it.
func (c *Client) Deploy(ctx context.Context) (chain.Address, error) {
	code, err := hex.DecodeString(strings.TrimSpace(servLogHex))
	if err != nil {
		return chain.Address{}, fmt.Errorf("embedded bytecode: %w", err)
	}
	r, err := c.transact(ctx, nil, code, nil)
	if err != nil {
		return chain.Address{}, fmt.Errorf("deploying ServLog: %w", err)
	}
	addr, err := ParseAddress(r.ContractAddress)
	if err != nil {
		return chain.Address{}, fmt.Errorf("receipt has no contract address: %w", err)
	}
	c.contract = addr
	if at, err := parseQuantity(r.BlockNumber); err == nil && at.IsUint64() {
		c.reading.FromBlock = at.Uint64()
	}
	return addr, nil
}

// CreateApp registers app with this account as its owner and first writer.
func (c *Client) CreateApp(ctx context.Context, app chain.AppID) error {
	if _, err := c.transact(ctx, &c.contract, append(slices.Clone(selCreate), app[:]...), nil); err != nil {
		return fmt.Errorf("creating the app: %w", err)
	}
	return nil
}

// Append implements chain.Chain. The sender is always the client's account.
func (c *Client) Append(ctx context.Context, app chain.AppID, _ chain.Address, data []byte) (chain.Entry, error) {
	if len(data) == 0 {
		return chain.Entry{}, chain.ErrEmptyEntry
	}
	if len(data) > chain.MaxEntrySize {
		return chain.Entry{}, fmt.Errorf("%w: %d bytes, limit %d", chain.ErrEntryTooLarge, len(data), chain.MaxEntrySize)
	}
	r, err := c.transact(ctx, &c.contract, appendCall(app, data), nil)
	if err != nil {
		return chain.Entry{}, err
	}
	for _, l := range r.Logs {
		if e, ok := c.entryOf(l, app); ok {
			return e, nil
		}
	}
	return chain.Entry{}, errors.New("transaction succeeded without an Appended event")
}

// appendCall is the call that adds data to the log of app.
func appendCall(app chain.AppID, data []byte) []byte {
	call := slices.Clone(selAppend)
	call = append(call, app[:]...)
	call = append(call, word(0x40)...)
	call = append(call, word(uint64(len(data)))...)
	call = append(call, data...)
	return append(call, make([]byte, (32-len(data)%32)%32)...)
}

// AppendCost is the most, in wei, that Append of size bytes would take from
// the account for gas at the price of now. What some chains take for data
// beside the gas is not in it. It sends nothing. An account that may not
// write to app gets the error of the chain.
func (c *Client) AppendCost(ctx context.Context, app chain.AppID, size int) (*big.Int, error) {
	if c.key == nil {
		return nil, ErrNoKey
	}
	data := appendCall(app, bytes.Repeat([]byte{0xff}, size)) // a byte of zero would cost less
	gas, err := c.gas(ctx, map[string]string{"from": c.from.String(), "to": c.contract.String(), "data": "0x" + hex.EncodeToString(data)})
	if err != nil {
		return nil, err
	}
	_, cost, err := c.price(ctx, new(big.Int), gas, &c.contract, data, new(big.Int))
	return cost, err
}

// gas is the gas for a call with a margin for state that moves before a block
// takes it. The node runs the call, so one that the contract refuses is an
// error here.
func (c *Client) gas(ctx context.Context, call map[string]string) (*big.Int, error) {
	var hexGas string
	if err := c.rpc(ctx, &hexGas, "eth_estimateGas", call); err != nil {
		return nil, fmt.Errorf("the chain refused the call: %w", err)
	}
	gas, err := parseQuantity(hexGas)
	if err != nil {
		return nil, err
	}
	return gas.Mul(gas, big.NewInt(12)).Div(gas, big.NewInt(10)), nil
}

// Forget has the next read of an app begin anew: for a node that starts
// with its first entry again. It keeps what the chain can prove, since a long
// search is not to be made twice.
func (c *Client) Forget(app chain.AppID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var proven []cursor
	for _, cur := range c.cursors[app] {
		if cur.proof.hash != "" {
			cur.block = 0
			proven = append(proven, cur)
		}
	}
	c.cursors[app] = proven
}

// Read implements chain.Chain. It asks for the logs of all blocks at once,
// and when the node of the chain refuses that, in parts (see readParts). It
// may give fewer entries than there are: the next read goes on after them.
func (c *Client) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	limit = min(limit, maxReadBatch)
	cur := c.cursorOf(app, from)
	c.mu.Lock()
	pin, pinned := c.pins[app]
	part := c.part
	c.mu.Unlock()
	first := max(c.reading.FromBlock, cur.block)
	seqs := make([]string, limit)
	for i := range seqs {
		seqs[i] = "0x" + hex.EncodeToString(word(from+uint64(i)))
	}
	filter := map[string]any{
		"address": c.contract.String(),
		"topics":  []any{"0x" + hex.EncodeToString(topicAppend), "0x" + hex.EncodeToString(app[:]), seqs},
	}
	var got search
	var failed error
	inParts, skipped := part > 0 || c.reading.Confirmations > 0, false
	if !inParts {
		got.logs, failed = c.logs(ctx, filter, first, "latest")
		if tooMuch(failed) {
			inParts, part = true, firstPart
		} else if failed != nil {
			return nil, failed
		}
	}
	if inParts {
		for !skipped && cur.proof.hash != "" && cur.clear >= first {
			now, err := c.blockAt(ctx, quantity(cur.proof.number))
			if err != nil {
				return nil, err
			}
			if skipped = now.hash == cur.proof.hash; skipped {
				first = cur.clear + 1
			} else {
				c.unlearn(app, cur)
				cur = c.cursorOf(app, from)
				first = max(c.reading.FromBlock, cur.block)
			}
		}
		got, failed = c.readParts(ctx, filter, first, part, limit)
	}
	blocks := make(map[uint64]uint64, len(got.logs))
	entries := make([]chain.Entry, 0, len(got.logs))
	clear := got.upTo // the last block without an entry from from on, as far as it was searched
	for _, l := range got.logs {
		e, ok := c.entryOf(l, app)
		if !ok {
			continue
		}
		b, err := parseQuantity(l.BlockNumber)
		if err != nil || !b.IsUint64() {
			return nil, fmt.Errorf("the log of entry %d has no block number", e.Seq)
		}
		blocks[e.Seq] = b.Uint64()
		clear = min(clear, max(b.Uint64(), 1)-1)
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b chain.Entry) int { return cmp.Compare(a.Seq, b.Seq) })
	// Keep the unbroken run that starts at from; the node checks the rest.
	n := 0
	for n < len(entries) && entries[n].Seq == from+uint64(n) {
		n++
	}
	// What was searched is remembered, also when the read fails.
	proven := got.proof.hash != ""
	if proven && clear >= first && (n > 0 || failed != nil || !skipped) {
		c.learn(app, cursor{next: from, block: cur.block, clear: min(clear, got.proof.number), proof: got.proof})
	}
	if n == 0 && failed != nil {
		return nil, failed
	}
	// The entries a head counts are all at or below its block: while that
	// block is on the chain, they are what the newest block holds too.
	if pinned {
		now, err := c.blockAt(ctx, quantity(pin.number))
		if err != nil {
			return nil, err
		}
		if now.hash != pin.hash {
			return nil, fmt.Errorf("%w: block %d", chain.ErrMoved, pin.number)
		}
	}
	if n == 0 {
		if skipped { // maybe what was skipped was not empty: the next read looks there too
			c.unlearn(app, cur)
		}
		return nil, nil
	}
	last := entries[n-1].Seq
	after := cursor{next: last + 1, block: blocks[last]}
	if up := min(got.upTo, got.proof.number); proven && n == len(entries) && n < limit && up > after.block {
		after.clear, after.proof = up, got.proof // it was searched for the entries after last too
	}
	c.learn(app, after)
	return entries[:n], nil // what failed after them, the next read finds
}

// logs asks for the logs of filter in the blocks first to last, a number in
// hex or "latest".
func (c *Client) logs(ctx context.Context, filter map[string]any, first uint64, last string) ([]rpcLog, error) {
	filter = maps.Clone(filter)
	filter["fromBlock"], filter["toBlock"] = quantity(first), last
	var logs []rpcLog
	err := c.rpc(ctx, &logs, "eth_getLogs", filter)
	return logs, err
}

// tooMuch reports whether err may be the answer of a service that limits how
// many blocks or logs one call asks for. There is no code for it that all of
// them use, so it is any error the service gives itself, other than that it
// was asked too often or does not know the call.
func tooMuch(err error) bool {
	var e *rpcError
	return errors.As(err, &e) && e.status != http.StatusTooManyRequests && e.code != http.StatusTooManyRequests && e.code != -32601
}

// search is what readParts found.
type search struct {
	logs  []rpcLog
	upTo  uint64 // every block from the first one to this was searched
	proof block  // a block that was on the chain before the search: see cursor. No hash: the search was short
}

// readParts reads the logs of filter from block first on, up to the newest
// block that has the confirmations asked for, until it has limit of them, or
// some after fewParts parts. It asks for at most part blocks at once (0: all
// of them), and for fewer when that is refused. What was answered is
// remembered for the next read. After growAfter parts twice as many blocks
// are tried: a refusal may have had another reason, and must not make every
// later read slow. A question that fails after others were answered is asked
// again a few times. What was found is given also with an error.
func (c *Client) readParts(ctx context.Context, filter map[string]any, first, part uint64, limit int) (got search, err error) {
	last, err := c.newestHeld(ctx)
	if err != nil {
		return got, err
	}
	if last < c.reading.Confirmations {
		return got, nil
	}
	last -= c.reading.Confirmations
	asked, again := 0, 0
	for first <= last && len(got.logs) < limit && (asked < fewParts || len(got.logs) == 0) {
		to := last
		if part > 0 && last-first >= part {
			to = first + part - 1
			if asked == 0 && got.proof.hash == "" && last-first >= proofDeep {
				if got.proof, err = c.blockAt(ctx, quantity(last-proofDeep)); err != nil {
					return search{}, err
				}
			}
		}
		some, err := c.logs(ctx, filter, first, quantity(to))
		if tooMuch(err) && to > first {
			if part == 0 && to-first >= firstPart {
				part = firstPart
			} else {
				part = (to - first + 1) / 2
			}
			continue
		}
		if err != nil {
			if asked == 0 || again == askTimes {
				return got, err
			}
			select {
			case <-ctx.Done():
				return got, err
			case <-time.After(askAgainAfter << again):
			}
			again++
			continue
		}
		asked, again = asked+1, 0
		got.logs, got.upTo = append(got.logs, some...), to
		part = c.answered(part, to-first+1)
		if to == last {
			break
		}
		first = to + 1
	}
	return got, nil
}

// answered remembers that logs were given for a number of blocks at once,
// when at most part were asked for, and gives the most to ask for next.
func (c *Client) answered(part, blocks uint64) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	switch {
	case part == 0: // nothing was refused
	case part != c.part:
		c.part, c.full = part, 0
	case blocks == part:
		if c.full++; c.full == growAfter && part < 1<<62 {
			c.part, c.full = 2*part, 0
		}
	}
	return c.part
}

// Head implements chain.Chain. A read of app after it gives chain.ErrMoved when
// the block the head was read at is not on the chain any more: the entries
// it read may not be those the head counts.
func (c *Client) Head(ctx context.Context, app chain.AppID) (uint64, chain.Hash, error) {
	raw, at, err := c.app(ctx, app, true)
	if err != nil {
		return 0, chain.Hash{}, err
	}
	c.mu.Lock()
	if c.pins == nil {
		c.pins = make(map[chain.AppID]block)
	}
	if old, ok := c.pins[app]; !ok || at.number >= old.number { // a head that comes later may have been read earlier
		c.pins[app] = at
	}
	c.mu.Unlock()
	count := binary.BigEndian.Uint64(raw[56:64])
	// The entries it does not count are in later blocks. An app that nobody
	// wrote to for long is not searched for from its last entry on. That is of
	// use where reading stands; a cursor for each head that is ahead of it
	// would take the place of the one the next read needs.
	c.mu.Lock()
	_, there := c.find(app, count)
	c.mu.Unlock()
	if there || count == 0 {
		c.learn(app, cursor{next: count, clear: at.number, proof: at})
	}
	return count, chain.Hash(raw[64:96]), nil
}

// Owner returns the account that created app; the zero address when nobody has.
func (c *Client) Owner(ctx context.Context, app chain.AppID) (chain.Address, error) {
	raw, _, err := c.app(ctx, app, false)
	if err != nil {
		return chain.Address{}, err
	}
	return chain.Address(raw[12:32]), nil
}

// MayWrite reports whether account may write to the log of app: it may not
// only when all the nodes of the chain that are asked (see Agree) say so, at
// the block that Owner is asked at.
func (c *Client) MayWrite(ctx context.Context, app chain.AppID, account chain.Address) (bool, error) {
	tag, _, err := c.askedAt(ctx, false)
	if err != nil {
		return false, err
	}
	for _, n := range c.nodes() {
		raw, err := c.callAt(ctx, n, c.contract, CallData("writers(bytes32,address)", Bytes32(app), Word(account[:])), tag)
		if err != nil {
			return false, err
		}
		if len(raw) != 32 {
			return false, fmt.Errorf("writers() returned %d bytes, want 32: is %s a ServLog contract?", len(raw), c.contract)
		}
		if raw[31] != 0 {
			return true, nil
		}
	}
	return false, nil
}

// Agree has Owner, Head and PaidUntil answer only what the nodes of the chain at urls
// answer too, at a block all of them hold and agree on: a wrong answer of
// one node about who owns an app, its log or its rent is refused as long as
// another answers right. Else they give ErrDisagree. Reads and
// writes still go to the node of this client; a node of serv checks what
// it reads against the head (see node.Sync). Agree is called before the
// client is used. The block is the newest that all of them hold, at most
// MaxBlocksApart below the newest one of them holds, and never older than
// one asked about before: a node that is behind, or says it is, stops the
// answers until it catches up. With confirmations (see Reading) it is that
// many blocks below the newest that all of them hold.
func (c *Client) Agree(ctx context.Context, urls ...string) error {
	for _, url := range urls {
		other, err := Dial(ctx, url, "", c.contract)
		if err != nil {
			return fmt.Errorf("a node of the chain to agree with: %w", err)
		}
		if other.chainID.Cmp(c.chainID) != 0 {
			return fmt.Errorf("a node of the chain to agree with is of chain %s, not %s", other.chainID, c.chainID)
		}
		c.others = append(c.others, other)
	}
	return nil
}

// Near checks that the nodes of the chain that are asked (see Agree) answer
// and are at most MaxBlocksApart blocks apart: for who has no contract to ask
// them about yet, and pays for one next.
func (c *Client) Near(ctx context.Context) error {
	_, err := c.newest(ctx)
	return err
}

// askedAt is the block to ask the contract at, and the tag that names it in
// a call. With nodes to agree with, it is the block they agree on. Alone, the
// newest block that has the confirmations asked for; when that is none, the
// newest block the node of this client holds, by its hash, when pin is set;
// else "latest", and the block is not known.
func (c *Client) askedAt(ctx context.Context, pin bool) (tag any, at block, err error) {
	switch {
	case len(c.others) > 0 || c.reading.Confirmations > 0:
		at, err = c.agreedBlock(ctx)
	case pin:
		at, err = c.blockAt(ctx, "latest")
	}
	if err != nil {
		return nil, block{}, err
	}
	if at.hash == "" {
		return "latest", at, nil
	}
	return map[string]string{"blockHash": at.hash}, at, nil // EIP-1898
}

// app asks apps(app) of the contract, and says at which block (see askedAt).
// The nodes to agree with must give the same answer.
func (c *Client) app(ctx context.Context, app chain.AppID, pin bool) (raw []byte, at block, err error) {
	tag, at, err := c.askedAt(ctx, pin)
	if err != nil {
		return nil, block{}, err
	}
	if raw, err = c.appsAt(ctx, c, app, tag); err != nil {
		return nil, block{}, err
	}
	for _, other := range c.others {
		theirs, err := c.appsAt(ctx, other, app, tag)
		if err != nil {
			return nil, block{}, fmt.Errorf("a node of the chain to agree with: %w", err)
		}
		if !bytes.Equal(theirs, raw) {
			return nil, block{}, fmt.Errorf("%w: on who owns the app or its log", ErrDisagree)
		}
	}
	return raw, at, nil
}

// appsAt asks the node of n for apps(app) of this client's contract, at the
// block that tag names.
func (c *Client) appsAt(ctx context.Context, n *Client, app chain.AppID, tag any) ([]byte, error) {
	raw, err := c.callAt(ctx, n, c.contract, append(slices.Clone(selApps), app[:]...), tag)
	if err != nil {
		return nil, err
	}
	if len(raw) != 96 {
		return nil, fmt.Errorf("apps() returned %d bytes, want 96: is %s a ServLog contract?", len(raw), c.contract)
	}
	return raw, nil
}

// callAt runs a read on the contract at to on the node of n, at the block that
// tag names.
func (c *Client) callAt(ctx context.Context, n *Client, to chain.Address, data []byte, tag any) ([]byte, error) {
	call := map[string]string{"to": to.String(), "data": "0x" + hex.EncodeToString(data)}
	var out string
	if err := n.rpc(ctx, &out, "eth_call", call, tag); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(out, "0x"))
	if err != nil {
		return nil, fmt.Errorf("eth_call: answer is not hex: %w", err)
	}
	return raw, nil
}

// newestHeld is the number of the newest block that the node of this client
// holds.
func (c *Client) newestHeld(ctx context.Context) (uint64, error) {
	var number string
	if err := c.rpc(ctx, &number, "eth_blockNumber"); err != nil {
		return 0, err
	}
	b, err := parseQuantity(number)
	if err != nil || !b.IsUint64() {
		return 0, fmt.Errorf("eth_blockNumber: %q is not a block number", number)
	}
	return b.Uint64(), nil
}

// nodes are the node of this client and those to agree with.
func (c *Client) nodes() []*Client { return append([]*Client{c}, c.others...) }

// newest is the number of the newest block that all the nodes hold; none may
// hold one more than MaxBlocksApart above it.
func (c *Client) newest(ctx context.Context) (uint64, error) {
	lowest, highest := ^uint64(0), uint64(0)
	for _, n := range c.nodes() {
		number, err := n.newestHeld(ctx)
		if err != nil {
			return 0, err
		}
		lowest, highest = min(lowest, number), max(highest, number)
	}
	if highest-lowest > MaxBlocksApart {
		return 0, fmt.Errorf("%w: their newest blocks are %d and %d, more than %d apart", ErrDisagree, lowest, highest, MaxBlocksApart)
	}
	return lowest, nil
}

// agreedBlock is the block to ask the nodes about an app at: the newest that
// the node of this client and all the others hold and that has the
// confirmations asked for, whose hash they must agree on (see Agree for its
// bounds).
func (c *Client) agreedBlock(ctx context.Context) (block, error) {
	number, err := c.newest(ctx)
	if err != nil {
		return block{}, err
	}
	if number < c.reading.Confirmations {
		return block{}, fmt.Errorf("the newest block of the chain is %d: none has the %d confirmations asked for yet", number, c.reading.Confirmations)
	}
	number -= c.reading.Confirmations
	c.mu.Lock()
	before := c.agreed
	c.mu.Unlock()
	if len(c.others) > 0 && number < before {
		return block{}, fmt.Errorf("%w: they all hold block %d, and block %d was asked about before", ErrDisagree, number, before)
	}
	var agreed block
	for i, n := range c.nodes() {
		b, err := n.blockAt(ctx, quantity(number))
		switch {
		case err != nil:
			return block{}, err
		case b.number != number:
			return block{}, fmt.Errorf("eth_getBlockByNumber: asked for block %d, given %d", number, b.number)
		case i == 0:
			agreed = b
		case b.hash != agreed.hash:
			return block{}, fmt.Errorf("%w: on block %d", ErrDisagree, number)
		}
	}
	c.mu.Lock()
	c.agreed = max(c.agreed, number)
	c.mu.Unlock()
	return agreed, nil
}

// entryOf decodes an Appended event of app from this client's contract.
func (c *Client) entryOf(l rpcLog, app chain.AppID) (chain.Entry, bool) {
	addr, err := ParseAddress(l.Address)
	if err != nil || addr != c.contract || len(l.Topics) != 4 {
		return chain.Entry{}, false
	}
	var topics [4][]byte
	for i, t := range l.Topics {
		b, err := hex.DecodeString(strings.TrimPrefix(t, "0x"))
		if err != nil || len(b) != 32 {
			return chain.Entry{}, false
		}
		topics[i] = b
	}
	if !bytes.Equal(topics[0], topicAppend) || !bytes.Equal(topics[1], app[:]) {
		return chain.Entry{}, false
	}
	data, err := hex.DecodeString(strings.TrimPrefix(l.Data, "0x"))
	// time, offset of the bytes (always 0x40), length, then the bytes.
	if err != nil || len(data) < 96 {
		return chain.Entry{}, false
	}
	size := binary.BigEndian.Uint64(data[88:96])
	if size > uint64(len(data)-96) {
		return chain.Entry{}, false
	}
	e := chain.Entry{
		Seq:  binary.BigEndian.Uint64(topics[2][24:]),
		Time: binary.BigEndian.Uint64(data[24:32]),
		Data: bytes.Clone(data[96 : 96+size]),
	}
	copy(e.Sender[:], topics[3][12:])
	return e, true
}

type receipt struct {
	Status          string   `json:"status"`
	ContractAddress string   `json:"contractAddress"`
	BlockNumber     string   `json:"blockNumber"`
	Logs            []rpcLog `json:"logs"`
}

type rpcLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
}

// transact signs a transaction with data to the address to (nil creates a
// contract), sends it and waits for its receipt, and for the confirmations
// asked for. Others are sent while it waits for those. An error after it was
// sent is a chain.ErrSent, unless the chain says that the transaction failed.
func (c *Client) transact(ctx context.Context, to *chain.Address, data []byte, value *big.Int) (*receipt, error) {
	txHash, r, err := c.sendOne(ctx, to, data, value)
	if err == nil && c.reading.Confirmations > 0 {
		r, err = c.confirmed(ctx, txHash)
	}
	switch {
	case err != nil && txHash != "":
		return nil, fmt.Errorf("transaction %s: %w: %w", txHash, chain.ErrSent, err)
	case err != nil:
		return nil, err
	}
	if r.Status != "0x1" {
		return nil, fmt.Errorf("transaction %s failed on the chain", txHash)
	}
	return r, nil
}

// sendOne sends a transaction and waits until a block has it. One is sent
// after the other, so that nonces do not collide; those that wait for their
// turn while no block comes end together, with ErrStalled. The hash is empty
// when the transaction was not sent.
func (c *Client) sendOne(ctx context.Context, to *chain.Address, data []byte, value *big.Int) (txHash string, r *receipt, err error) {
	if c.key == nil {
		return "", nil, ErrNoKey
	}
	asked := time.Now()
	c.send.Lock()
	defer c.send.Unlock()
	if c.stalled.After(asked) {
		return "", nil, ErrStalled
	}

	call := map[string]string{"from": c.from.String(), "data": "0x" + hex.EncodeToString(data)}
	if to != nil {
		call["to"] = to.String()
	}
	if value == nil {
		value = new(big.Int)
	} else {
		call["value"] = "0x" + value.Text(16)
	}
	var nonceHex string
	if err := c.rpc(ctx, &nonceHex, "eth_getTransactionCount", c.from.String(), "pending"); err != nil {
		return "", nil, err
	}
	gas, err := c.gas(ctx, call) // a revert is reported here, before any gas is spent
	if err != nil {
		return "", nil, err
	}
	nonce, err := parseQuantity(nonceHex)
	if err != nil {
		return "", nil, err
	}

	raw, cost, err := c.price(ctx, nonce, gas, to, data, value)
	if err != nil {
		return "", nil, err
	}
	cost.Add(cost, value)
	// The gas and the price come from the RPC node, which may lie.
	if c.maxCost != nil && cost.Cmp(c.maxCost) > 0 {
		return "", nil, fmt.Errorf("%w: up to %s wei, the limit is %s wei", ErrTooCostly, cost, c.maxCost)
	}
	if err := c.rpc(ctx, &txHash, "eth_sendRawTransaction", "0x"+hex.EncodeToString(raw)); err != nil {
		var refused *rpcError
		if !errors.As(err, &refused) { // no answer: the node of the chain may have taken it
			err = fmt.Errorf("%w: %w", chain.ErrSent, err)
		}
		return "", nil, fmt.Errorf("sending the transaction: %w", err)
	}
	r, err = c.receiptOf(ctx, txHash)
	if errors.Is(err, ErrNoReceipt) {
		c.stalled = time.Now()
	}
	return txHash, r, err
}

// confirmed waits until the block that has the transaction has the
// confirmations asked for, on all nodes of the chain that are asked, and
// gives the receipt of that block: when the chain moves to another branch,
// that may be another block than the one that had it first. An error of a
// node does not end the wait, since the transaction is sent already.
// ErrNotConfirmed does, when for the time of receiptWait no block had the
// transaction or the chain did not grow.
func (c *Client) confirmed(ctx context.Context, txHash string) (*receipt, error) {
	var r *receipt
	err := c.await(ctx, func(newest uint64) (inBlock, done bool, err error) {
		r = nil
		if err := c.rpc(ctx, &r, "eth_getTransactionReceipt", txHash); err != nil || r == nil {
			return false, false, err
		}
		at, err := parseQuantity(r.BlockNumber)
		if err != nil || !at.IsUint64() {
			return false, false, errors.New("the receipt names no block")
		}
		return true, newest >= c.reading.Confirmations && at.Uint64() <= newest-c.reading.Confirmations, nil
	})
	return r, err
}

// Settle waits until every transaction this account sent before, by this
// client or another, is in a block that has the confirmations asked for.
// What it wrote is then in the log, or never comes. It gives ErrNotConfirmed
// when that does not happen: see confirmed.
func (c *Client) Settle(ctx context.Context) error {
	if c.key == nil {
		return nil
	}
	sent, err := c.sentUpTo(ctx, "pending")
	if err != nil {
		return err
	}
	return c.await(ctx, func(newest uint64) (inBlock, done bool, err error) {
		if in, err := c.sentUpTo(ctx, "latest"); err != nil || in < sent {
			return false, false, err
		}
		if c.reading.Confirmations == 0 {
			return true, true, nil
		}
		if newest < c.reading.Confirmations {
			return true, false, nil
		}
		in, err := c.sentUpTo(ctx, quantity(newest-c.reading.Confirmations))
		return true, in >= sent, err
	})
}

// sentUpTo is how many transactions of this account there are at a block: a
// number in hex, "latest", or "pending" for those with no block too.
func (c *Client) sentUpTo(ctx context.Context, at string) (uint64, error) {
	var count string
	if err := c.rpc(ctx, &count, "eth_getTransactionCount", c.from.String(), at); err != nil {
		return 0, err
	}
	n, err := parseQuantity(count)
	if err != nil || !n.IsUint64() {
		return 0, fmt.Errorf("eth_getTransactionCount: %q is not a count", count)
	}
	return n.Uint64(), nil
}

// await asks look again and again, with the number of the newest block that
// all nodes of the chain hold, until it says done. It gives ErrNotConfirmed
// when for the time of receiptWait what is waited for was in no block, or the
// chain did not grow. An error of look is no end: what is waited for was sent.
func (c *Client) await(ctx context.Context, look func(newest uint64) (inBlock, done bool, err error)) error {
	tick := time.NewTicker(confirmPoll)
	defer tick.Stop()
	highest, grew := uint64(0), time.Now()
	for {
		// The number is asked for before the look: a block that is found then
		// has at least the blocks on top that the number says.
		newest, err := c.newest(ctx)
		if err == nil {
			var inBlock, done bool
			inBlock, done, err = look(newest)
			if err == nil && done {
				return nil
			}
			if inBlock && newest > highest {
				highest, grew = newest, time.Now()
			}
		}
		if time.Since(grew) > receiptWait {
			if err != nil {
				return fmt.Errorf("%w: %w", ErrNotConfirmed, err)
			}
			return ErrNotConfirmed
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-tick.C:
		}
	}
}

// receiptOf waits until a block has the transaction, for at most receiptWait:
// then it gives ErrNoReceipt.
func (c *Client) receiptOf(ctx context.Context, txHash string) (*receipt, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, receiptWait, ErrNoReceipt)
	defer cancel()
	tick := time.NewTicker(receiptPoll)
	defer tick.Stop()
	for {
		var r *receipt
		err := c.rpc(ctx, &r, "eth_getTransactionReceipt", txHash)
		if err == nil && r != nil {
			return r, nil
		}
		if err != nil && ctx.Err() == nil {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		case <-tick.C:
		}
	}
}

// price picks the fee and returns the signed transaction.
//
// On a chain with a base fee (EIP-1559) the transaction names a ceiling of
// twice the base fee and pays only what the block asks. On any other chain it
// is a legacy transaction at the node's gas price. A legacy transaction pays
// its whole gas price, so that price is never raised here: nodes derive their
// next suggestion from what was paid, and a raise would feed itself.
// price builds and signs the transaction. cost is the most it can take from
// the account.
func (c *Client) price(ctx context.Context, nonce, gas *big.Int, to *chain.Address, data []byte, value *big.Int) (raw []byte, cost *big.Int, err error) {
	var block struct {
		BaseFee string `json:"baseFeePerGas"`
	}
	if err := c.rpc(ctx, &block, "eth_getBlockByNumber", "latest", false); err != nil {
		return nil, nil, err
	}
	var toBytes []byte
	if to != nil {
		toBytes = to[:]
	}
	if block.BaseFee == "" {
		var priceHex string
		if err := c.rpc(ctx, &priceHex, "eth_gasPrice"); err != nil {
			return nil, nil, err
		}
		price, err := parseQuantity(priceHex)
		if err != nil {
			return nil, nil, err
		}
		// EIP-155: the chain id is signed, so the transaction cannot be replayed elsewhere.
		fields := [][]byte{rlpInt(nonce), rlpInt(price), rlpInt(gas), rlpBytes(toBytes), rlpInt(value), rlpBytes(data)}
		recovery, r, s := c.sign(rlpList(append(slices.Clone(fields), rlpInt(c.chainID), rlpBytes(nil), rlpBytes(nil))...))
		v := new(big.Int).Lsh(c.chainID, 1)
		v.Add(v, big.NewInt(35+recovery))
		return rlpList(append(fields, rlpInt(v), rlpInt(r), rlpInt(s))...), new(big.Int).Mul(gas, price), nil
	}
	var tipHex string
	if err := c.rpc(ctx, &tipHex, "eth_maxPriorityFeePerGas"); err != nil {
		return nil, nil, err
	}
	base, err1 := parseQuantity(block.BaseFee)
	tip, err2 := parseQuantity(tipHex)
	if err := errors.Join(err1, err2); err != nil {
		return nil, nil, err
	}
	ceiling := new(big.Int).Lsh(base, 1)
	ceiling.Add(ceiling, tip)
	fields := [][]byte{
		rlpInt(c.chainID), rlpInt(nonce), rlpInt(tip), rlpInt(ceiling), rlpInt(gas),
		rlpBytes(toBytes), rlpInt(value), rlpBytes(data), rlpList(), // no access list
	}
	recovery, r, s := c.sign(append([]byte{2}, rlpList(fields...)...))
	return append([]byte{2}, rlpList(append(fields, rlpInt(big.NewInt(recovery)), rlpInt(r), rlpInt(s))...)...), new(big.Int).Mul(gas, ceiling), nil
}

// sign signs the Keccak-256 of payload with the account's key.
func (c *Client) sign(payload []byte) (recovery int64, r, s *big.Int) {
	sig := ecdsa.SignCompact(c.key, keccak(payload), false) // 27+recovery id, r, s
	return int64(sig[0] - 27), new(big.Int).SetBytes(sig[1:33]), new(big.Int).SetBytes(sig[33:65])
}

// errNoAddress means that what was given as the address of a node of the chain
// is none. It does not repeat what was given.
var errNoAddress = errors.New("the address of a node of the chain has to begin with http:// or https:// and name a host")

// origin is the scheme, the host and the port of address: what messages and
// logs call a node of the chain.
func origin(address string) string {
	u, err := url.Parse(address)
	if err != nil || u.Host == "" { // the end of too many redirects may name a path alone
		return "a node of the chain"
	}
	return u.Scheme + "://" + u.Host
}

// redirects is the transport of a client. An answer that sends the client on
// to something that is no address is an error here: that of net/http would
// repeat what the answer named.
type redirects struct{}

func (redirects) RoundTrip(req *http.Request) (*http.Response, error) {
	resp, err := http.DefaultTransport.RoundTrip(req)
	if err != nil || resp.StatusCode/100 != 3 {
		return resp, err
	}
	if _, err := req.URL.Parse(resp.Header.Get("Location")); err != nil {
		_ = resp.Body.Close() // nothing of it is read
		return nil, errors.New("it sends the question on to something that is no address")
	}
	return resp, nil
}

// rpcError is an error that a node of the chain answered with.
type rpcError struct {
	method, message string
	code, status    int // of JSON-RPC, and of HTTP
}

func (e *rpcError) Error() string {
	return fmt.Sprintf("%s: %s (code %d)", e.method, e.message, e.code)
}

func (c *Client) rpc(ctx context.Context, out any, method string, params ...any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil || req.URL.Host == "" || req.URL.Scheme != "http" && req.URL.Scheme != "https" {
		return errNoAddress
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		var failed *url.Error
		if errors.As(err, &failed) {
			failed.URL = origin(failed.URL) // after a redirect it is the address the question went to last
		}
		return fmt.Errorf("%s: %w", method, err)
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxResponse))
	if err != nil {
		return fmt.Errorf("%s: reading the answer: %w", method, err)
	}
	var answer struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &answer); err != nil {
		return fmt.Errorf("%s: answer is not JSON (HTTP %d)", method, resp.StatusCode)
	}
	if answer.Error != nil {
		return &rpcError{method: method, message: answer.Error.Message, code: answer.Error.Code, status: resp.StatusCode}
	}
	if err := json.Unmarshal(answer.Result, out); err != nil {
		return fmt.Errorf("%s: unexpected result: %w", method, err)
	}
	return nil
}

// ParseAddress reads a 20-byte address written as hex.
func ParseAddress(s string) (chain.Address, error) {
	raw, err := hex.DecodeString(strings.TrimPrefix(strings.TrimSpace(s), "0x"))
	if err != nil || len(raw) != 20 {
		return chain.Address{}, fmt.Errorf("address %q is not 40 hex characters", s)
	}
	return chain.Address(raw), nil
}

// quantity is n as JSON-RPC writes a number.
func quantity(n uint64) string { return "0x" + strconv.FormatUint(n, 16) }

func parseQuantity(s string) (*big.Int, error) {
	n, ok := new(big.Int).SetString(strings.TrimPrefix(s, "0x"), 16)
	if !ok {
		return nil, fmt.Errorf("%q is not a hex number", s)
	}
	return n, nil
}

func keccak(b []byte) []byte {
	h := sha3.NewLegacyKeccak256()
	h.Write(b)
	return h.Sum(nil)
}

func selector(signature string) []byte { return keccak([]byte(signature))[:4] }

// word is n as a 32-byte ABI word.
func word(n uint64) []byte {
	w := make([]byte, 32)
	binary.BigEndian.PutUint64(w[24:], n)
	return w
}

func rlpInt(n *big.Int) []byte { return rlpBytes(n.Bytes()) }

func rlpBytes(b []byte) []byte {
	if len(b) == 1 && b[0] < 0x80 {
		return []byte{b[0]}
	}
	return append(rlpHeader(0x80, len(b)), b...)
}

// rlpList wraps items that are already encoded.
func rlpList(items ...[]byte) []byte {
	body := bytes.Join(items, nil)
	return append(rlpHeader(0xc0, len(body)), body...)
}

func rlpHeader(base byte, n int) []byte {
	if n < 56 {
		return []byte{base + byte(n)}
	}
	size := big.NewInt(int64(n)).Bytes()
	return append([]byte{base + 55 + byte(len(size))}, size...)
}
