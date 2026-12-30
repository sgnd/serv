// Package evm is the chain.Chain of an EVM chain: it talks JSON-RPC to a node
// and uses the ServLog contract (contracts/ServLog.sol).
package evm

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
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
)

// ErrTooCostly means a transaction was not sent because it could cost more
// than the limit set with LimitCost.
var ErrTooCostly = errors.New("transaction not sent: it could cost too much")

// receiptWait is how long a transaction may take to get into a block. The
// transactions of a client go one after the other: without an end to the
// wait, one that no block takes would hold up all that come after it.
var receiptWait = 5 * time.Minute

// ErrNoReceipt means that a transaction was sent, and that no block took it
// within the time a client waits.
var ErrNoReceipt = errors.New("no block has it yet; it was sent and may still get into one, so look for it before you write the same again")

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

// ErrMoved means that the block the head of an app was read at is not on
// the chain any more: the entries just read are not used. The next head is
// read at a block of the chain as it is now.
var ErrMoved = errors.New("the chain moved to another branch while the log was read")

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
	others   []*Client // nodes of the same chain that must give the same owner and head; see Agree

	send sync.Mutex // one transaction at a time, so nonces do not collide

	mu      sync.Mutex
	cursors map[chain.AppID]cursor
	agreed  uint64                // the newest block the nodes to agree with were asked about: never an older one after it
	pins    map[chain.AppID]block // the block the newest head of each app was read at; a read checks it is still on the chain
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

// cursor remembers in which block the entry before next was, so the next read
// does not search the chain from its first block.
type cursor struct {
	next  uint64
	block uint64
}

// Dial connects to the node at url. keyHex is the account's private key as
// hex, or empty for a client that only reads; contract is the address of ServLog, or the zero address before Deploy.
func Dial(ctx context.Context, url, keyHex string, contract chain.Address) (*Client, error) {
	c := &Client{
		url:      url,
		http:     &http.Client{Timeout: 30 * time.Second},
		contract: contract,
		cursors:  make(map[chain.AppID]cursor),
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
	call := slices.Clone(selAppend)
	call = append(call, app[:]...)
	call = append(call, word(0x40)...)
	call = append(call, word(uint64(len(data)))...)
	call = append(call, data...)
	call = append(call, make([]byte, (32-len(data)%32)%32)...)
	r, err := c.transact(ctx, &c.contract, call, nil)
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

// Forget has the next read of an app begin anew: for a node that starts
// with its first entry again. Else every part of the log it reads is looked
// for from the first block.
func (c *Client) Forget(app chain.AppID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.cursors, app)
}

// Read implements chain.Chain.
func (c *Client) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	limit = min(limit, maxReadBatch)
	c.mu.Lock()
	cur := c.cursors[app]
	pin, pinned := c.pins[app]
	c.mu.Unlock()
	fromBlock := uint64(0)
	if cur.next <= from {
		fromBlock = cur.block
	}
	seqs := make([]string, limit)
	for i := range seqs {
		seqs[i] = "0x" + hex.EncodeToString(word(from+uint64(i)))
	}
	filter := map[string]any{
		"address":   c.contract.String(),
		"fromBlock": "0x" + strconv.FormatUint(fromBlock, 16),
		"toBlock":   "latest",
		"topics":    []any{"0x" + hex.EncodeToString(topicAppend), "0x" + hex.EncodeToString(app[:]), seqs},
	}
	var logs []rpcLog
	if err := c.rpc(ctx, &logs, "eth_getLogs", filter); err != nil {
		return nil, err
	}
	// The entries a head counts are all at or below its block: while that
	// block is on the chain, they are what the newest block holds too.
	if pinned {
		now, err := c.blockAt(ctx, "0x"+strconv.FormatUint(pin.number, 16))
		if err != nil {
			return nil, err
		}
		if now.hash != pin.hash {
			return nil, fmt.Errorf("%w: block %d", ErrMoved, pin.number)
		}
	}
	blocks := make(map[uint64]uint64, len(logs))
	entries := make([]chain.Entry, 0, len(logs))
	for _, l := range logs {
		e, ok := c.entryOf(l, app)
		if !ok {
			continue
		}
		b, err := parseQuantity(l.BlockNumber)
		if err != nil {
			return nil, fmt.Errorf("log block number: %w", err)
		}
		blocks[e.Seq] = b.Uint64()
		entries = append(entries, e)
	}
	slices.SortFunc(entries, func(a, b chain.Entry) int { return int(a.Seq) - int(b.Seq) })
	// Keep the unbroken run that starts at from; the node checks the rest.
	n := 0
	for n < len(entries) && entries[n].Seq == from+uint64(n) {
		n++
	}
	entries = entries[:n]
	if n > 0 {
		last := entries[n-1].Seq
		c.mu.Lock()
		if last >= c.cursors[app].next { // else another read got further in the meantime
			c.cursors[app] = cursor{next: last + 1, block: blocks[last]}
		}
		c.mu.Unlock()
	}
	return entries, nil
}

// Head implements chain.Chain. A read of app after it gives ErrMoved when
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
	return binary.BigEndian.Uint64(raw[56:64]), chain.Hash(raw[64:96]), nil
}

// Owner returns the account that created app; the zero address when nobody has.
func (c *Client) Owner(ctx context.Context, app chain.AppID) (chain.Address, error) {
	raw, _, err := c.app(ctx, app, false)
	if err != nil {
		return chain.Address{}, err
	}
	return chain.Address(raw[12:32]), nil
}

// MayWrite reports whether account may write to the log of app now, as the
// node of this client says.
func (c *Client) MayWrite(ctx context.Context, app chain.AppID, account chain.Address) (bool, error) {
	out, err := c.Call(ctx, c.contract, CallData("writers(bytes32,address)", Bytes32(app), Word(account[:])))
	if err != nil {
		return false, err
	}
	if len(out) != 32 {
		return false, fmt.Errorf("writers() returned %d bytes, want 32: is %s a ServLog contract?", len(out), c.contract)
	}
	return out[31] != 0, nil
}

// Agree has Owner and Head answer only what the nodes of the chain at urls
// answer too, at a block all of them hold and agree on: a wrong answer of
// one node about who owns an app, or about its log, is refused as long as
// another answers right. Else they give ErrDisagree. Reads and
// writes still go to the node of this client; a node of serv checks what
// it reads against the head (see node.Sync). Agree is called before the
// client is used. The block is the newest that all of them hold, at most
// MaxBlocksApart below the newest one of them holds, and never older than
// one asked about before: a node that is behind, or says it is, stops the
// answers until it catches up.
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

// app asks apps(app) of the contract, and says at which block. With nodes
// to agree with, all of them at the block they agree on. Alone, the node
// of this client: at the newest block it holds, by its hash, when pin is
// set; else at "latest", and the block is not known.
func (c *Client) app(ctx context.Context, app chain.AppID, pin bool) (raw []byte, at block, err error) {
	switch {
	case len(c.others) > 0:
		at, err = c.agreedBlock(ctx)
	case pin:
		at, err = c.blockAt(ctx, "latest")
	}
	if err != nil {
		return nil, block{}, err
	}
	var tag any = "latest"
	if at.hash != "" {
		tag = map[string]string{"blockHash": at.hash} // EIP-1898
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
// block at.
func (c *Client) appsAt(ctx context.Context, n *Client, app chain.AppID, at any) ([]byte, error) {
	call := map[string]string{
		"to":   c.contract.String(),
		"data": "0x" + hex.EncodeToString(append(slices.Clone(selApps), app[:]...)),
	}
	var out string
	if err := n.rpc(ctx, &out, "eth_call", call, at); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(out, "0x"))
	if err != nil || len(raw) != 96 {
		return nil, fmt.Errorf("apps() returned %d bytes, want 96: is %s a ServLog contract?", len(raw), c.contract)
	}
	return raw, nil
}

// agreedBlock is the block to ask the nodes to agree with about an app at:
// the newest that the node of this client and all the others hold, whose
// hash they must agree on (see Agree for its bounds).
func (c *Client) agreedBlock(ctx context.Context) (block, error) {
	nodes := append([]*Client{c}, c.others...)
	lowest, highest := ^uint64(0), uint64(0)
	for _, n := range nodes {
		var number string
		if err := n.rpc(ctx, &number, "eth_blockNumber"); err != nil {
			return block{}, err
		}
		b, err := parseQuantity(number)
		if err != nil || !b.IsUint64() {
			return block{}, fmt.Errorf("eth_blockNumber: %q is not a block number", number)
		}
		lowest, highest = min(lowest, b.Uint64()), max(highest, b.Uint64())
	}
	if highest-lowest > MaxBlocksApart {
		return block{}, fmt.Errorf("%w: their newest blocks are %d and %d, more than %d apart", ErrDisagree, lowest, highest, MaxBlocksApart)
	}
	c.mu.Lock()
	before := c.agreed
	c.mu.Unlock()
	if lowest < before {
		return block{}, fmt.Errorf("%w: one holds block %d, and block %d was asked about before", ErrDisagree, lowest, before)
	}
	var agreed block
	for i, n := range nodes {
		b, err := n.blockAt(ctx, "0x"+strconv.FormatUint(lowest, 16))
		switch {
		case err != nil:
			return block{}, err
		case b.number != lowest:
			return block{}, fmt.Errorf("eth_getBlockByNumber: asked for block %d, given %d", lowest, b.number)
		case i == 0:
			agreed = b
		case b.hash != agreed.hash:
			return block{}, fmt.Errorf("%w: on block %d", ErrDisagree, lowest)
		}
	}
	c.mu.Lock()
	c.agreed = max(c.agreed, lowest)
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
	Logs            []rpcLog `json:"logs"`
}

type rpcLog struct {
	Address     string   `json:"address"`
	Topics      []string `json:"topics"`
	Data        string   `json:"data"`
	BlockNumber string   `json:"blockNumber"`
}

// transact signs a transaction with data to the address to (nil creates a
// contract), sends it and waits for its receipt.
func (c *Client) transact(ctx context.Context, to *chain.Address, data []byte, value *big.Int) (*receipt, error) {
	if c.key == nil {
		return nil, ErrNoKey
	}
	c.send.Lock()
	defer c.send.Unlock()

	call := map[string]string{"from": c.from.String(), "data": "0x" + hex.EncodeToString(data)}
	if to != nil {
		call["to"] = to.String()
	}
	if value == nil {
		value = new(big.Int)
	} else {
		call["value"] = "0x" + value.Text(16)
	}
	var nonceHex, gasHex string
	if err := c.rpc(ctx, &nonceHex, "eth_getTransactionCount", c.from.String(), "pending"); err != nil {
		return nil, err
	}
	// The node runs the call here, so a revert is reported before any gas is spent.
	if err := c.rpc(ctx, &gasHex, "eth_estimateGas", call); err != nil {
		return nil, fmt.Errorf("the chain refused the call: %w", err)
	}
	nonce, err1 := parseQuantity(nonceHex)
	gas, err2 := parseQuantity(gasHex)
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	gas.Mul(gas, big.NewInt(12)).Div(gas, big.NewInt(10)) // margin for state that moves before inclusion

	raw, cost, err := c.price(ctx, nonce, gas, to, data, value)
	if err != nil {
		return nil, err
	}
	cost.Add(cost, value)
	// The gas and the price come from the RPC node, which may lie.
	if c.maxCost != nil && cost.Cmp(c.maxCost) > 0 {
		return nil, fmt.Errorf("%w: up to %s wei, the limit is %s wei", ErrTooCostly, cost, c.maxCost)
	}
	var txHash string
	if err := c.rpc(ctx, &txHash, "eth_sendRawTransaction", "0x"+hex.EncodeToString(raw)); err != nil {
		return nil, fmt.Errorf("sending the transaction: %w", err)
	}
	r, err := c.receiptOf(ctx, txHash)
	if err != nil {
		return nil, err
	}
	if r.Status != "0x1" {
		return nil, fmt.Errorf("transaction %s failed on the chain", txHash)
	}
	return r, nil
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
			return nil, fmt.Errorf("waiting for transaction %s: %w", txHash, context.Cause(ctx))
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

func (c *Client) rpc(ctx context.Context, out any, method string, params ...any) error {
	if params == nil {
		params = []any{}
	}
	body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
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
		return fmt.Errorf("%s: %s (code %d)", method, answer.Error.Message, answer.Error.Code)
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
