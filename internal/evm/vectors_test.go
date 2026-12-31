package evm

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
)

// These tests need no chain. Their expected bytes were not made by this
// package: the signed transaction of EIP-155 is the example of that
// proposal, and the rest was computed apart from this code (Keccak-256,
// RLP and RFC 6979 signatures written anew), from the ABI specification.

// keyOf46 is the private key of the example of EIP-155, 32 bytes of 0x46.
var keyOf46 = strings.Repeat("46", 32)

// addressOf46 is the account of keyOf46, as EIP-155 gives it.
const addressOf46 = "9d8a62f656a8d1615c1294fd71e9cfb3e4855a4f"

// fakeNode is a node of a chain that answers each call with what answer
// gives for its method and parameters; nil answers with an error, and a
// refusal with that one.
func fakeNode(t *testing.T, answer func(method string, params []json.RawMessage) any) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct {
			Method string            `json:"method"`
			Params []json.RawMessage `json:"params"`
		}
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		reply := map[string]any{"jsonrpc": "2.0", "id": 1}
		result := answer(call.Method, call.Params)
		if r, ok := result.(refusal); ok {
			reply["error"] = map[string]any{"code": r.code, "message": r.message}
		} else if result != nil {
			reply["result"] = result
		} else {
			reply["error"] = map[string]any{"code": -32601, "message": "not answered by this test"}
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// hexWord is tail as an ABI word in hex, filled with zeros on the left.
func hexWord(tail string) string { return strings.Repeat("0", 64-len(tail)) + tail }

// sent keeps what a transaction to its node was: the raw bytes, and the
// call data the gas was estimated for.
type sent struct {
	mu        sync.Mutex
	raw, data string
	receipt   func() any // the receipt it answers with instead; nil: one in a block at once
	newest    func() any // the number of its newest block; nil: it does not tell
	call      any        // what it answers every call of a contract with; nil: an error
	silent    bool       // it ends the connection when it is sent a transaction
}

// node is a node of chain 1 that takes a transaction at nonce and answers
// with a receipt that holds logs. base is the base fee of its blocks;
// empty, they have none.
func (s *sent) node(t *testing.T, nonce, base string, logs []any) string {
	return fakeNode(t, func(method string, params []json.RawMessage) any {
		s.mu.Lock()
		defer s.mu.Unlock()
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_getTransactionCount":
			return nonce
		case "eth_estimateGas":
			var call struct{ Data string }
			if err := json.Unmarshal(params[0], &call); err != nil {
				return nil
			}
			s.data = call.Data
			return "0x445c" // 17500; with the margin of a fifth, 21000
		case "eth_getBlockByNumber":
			if base == "" {
				return map[string]any{}
			}
			return map[string]any{"baseFeePerGas": base}
		case "eth_gasPrice":
			return "0x4a817c800" // 20 gwei
		case "eth_maxPriorityFeePerGas":
			return "0x1"
		case "eth_call":
			return s.call
		case "eth_sendRawTransaction":
			if s.silent {
				panic(http.ErrAbortHandler)
			}
			if err := json.Unmarshal(params[0], &s.raw); err != nil {
				return nil
			}
			return "0x" + strings.Repeat("ab", 32)
		case "eth_blockNumber":
			if s.newest != nil {
				return s.newest()
			}
		case "eth_getTransactionReceipt":
			if s.receipt != nil {
				return s.receipt()
			}
			return map[string]any{"status": "0x1", "logs": logs}
		}
		return nil
	})
}

func (s *sent) got() (raw, data string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.raw, s.data
}

var to35 = chain.Address(bytes.Repeat([]byte{0x35}, 20))

// The example of EIP-155: nonce 9, 20 gwei, 21000 gas, 1 ether to
// 0x3535…35, no data, chain 1.
func TestSigningMatchesEIP155(t *testing.T) {
	const want = "0xf86c098504a817c800825208943535353535353535353535353535353535353535880de0b6b3a76400008025a028ef61340bd939bc2195fe537567866003e1a15d3c71ff63e1590620aa636276a067cbe9d8997f761aecb703304b3800ccf555c9f3dc64214b297fb1966a3b6d83"
	var s sent
	c, err := Dial(t.Context(), s.node(t, "0x9", "", nil), keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if got := c.Address().String(); got != "0x"+addressOf46 {
		t.Errorf("the account of the key = %s, want 0x%s", got, addressOf46)
	}
	if err := c.SendValue(t.Context(), to35, nil, big.NewInt(1e18)); err != nil {
		t.Fatal(err)
	}
	if raw, _ := s.got(); raw != want {
		t.Errorf("signed\n got %s\nwant %s", raw, want)
	}
}

// A transaction of EIP-1559 on chain 1, at a base fee of 1 and a tip of 1:
// its ceiling is twice the base fee and the tip, 3. What is signed is
// 0x02 ‖ rlp([1, 0, 1, 3, 21000, 0x3535…35, 0, "", []]), that is
// 02df018001038252089435353535353535353535353535353535353535358080c0.
func TestSigningAnEIP1559Transaction(t *testing.T) {
	const want = "0x02f862018001038252089435353535353535353535353535353535353535358080c001a081d573ac35d49183a5960b81b62e615a9d719451470e6f29e85b981934bf8d7aa04e2b512b630a44726eab503dfd67b8d695edc68193da7edee68ff5904882a4d7"
	var s sent
	c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", nil), keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Send(t.Context(), to35, nil); err != nil {
		t.Fatal(err)
	}
	if raw, _ := s.got(); raw != want {
		t.Errorf("signed\n got %s\nwant %s", raw, want)
	}
}

// A transaction that no block takes ends in an error that says so, and does
// not hold up the one after it.
func TestTheWaitForAReceiptEnds(t *testing.T) {
	defer func(was time.Duration) { receiptWait = was }(receiptWait)
	receiptWait = 50 * time.Millisecond
	var taken atomic.Bool
	s := sent{receipt: func() any {
		if taken.Load() {
			return map[string]any{"status": "0x1"}
		}
		return json.RawMessage("null") // as a node of a chain answers while no block has it
	}}
	c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", nil), keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	err = c.Send(ctx, to35, nil)
	if !errors.Is(err, ErrNoReceipt) || !errors.Is(err, chain.ErrSent) || !strings.Contains(err.Error(), "0x"+strings.Repeat("ab", 32)) {
		t.Errorf("no block takes the transaction: %v; want ErrNoReceipt and the hash of the transaction", err)
	}
	receiptWait = time.Minute
	taken.Store(true)
	if err := c.Send(ctx, to35, nil); err != nil {
		t.Errorf("the transaction after it: %v", err)
	}

	// Who asked went away: that is another error.
	taken.Store(false)
	gone, leave := context.WithTimeout(ctx, 300*time.Millisecond)
	defer leave()
	if err := c.Send(gone, to35, nil); !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, ErrNoReceipt) {
		t.Errorf("who asked went away: %v, want its own deadline", err)
	}
}

// While no block comes, the writes that wait for their turn end with the one
// before them: each would wait as long again, and hold its client.
func TestWritesInLineEndTogether(t *testing.T) {
	defer func(was time.Duration) { receiptWait = was }(receiptWait)
	receiptWait = 2 * time.Second
	first := make(chan struct{})
	var once sync.Once
	s := sent{receipt: func() any {
		once.Do(func() { close(first) })
		return json.RawMessage("null")
	}}
	c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", nil), keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	ended := make(chan error, 3)
	send := func() { ended <- c.Send(t.Context(), to35, nil) }
	go send()
	<-first // it is sent, and waits for its block
	go send()
	go send()
	var sent, inLine int // they may end in any order
	for range 3 {
		switch err := <-ended; {
		case errors.Is(err, ErrNoReceipt) && errors.Is(err, chain.ErrSent):
			sent++
		case errors.Is(err, ErrStalled) && !errors.Is(err, chain.ErrSent):
			inLine++
		default:
			t.Errorf("a write ended with %v", err)
		}
	}
	if sent != 1 || inLine != 2 {
		t.Errorf("%d were sent and %d were not, want 1 and 2", sent, inLine)
	}
}

// A transaction that the node of the chain refused was not sent; one it gave
// no answer about may have been.
func TestWhatMayHaveBeenSent(t *testing.T) {
	refused := fakeNode(t, func(method string, _ []json.RawMessage) any {
		switch method {
		case "eth_chainId", "eth_gasPrice", "eth_getTransactionCount", "eth_estimateGas":
			return "0x1"
		case "eth_getBlockByNumber":
			return map[string]any{}
		}
		return nil // also to the transaction
	})
	silent := sent{silent: true}
	for url, want := range map[string]bool{refused: false, silent.node(t, "0x0", "0x1", nil): true} {
		c, err := Dial(t.Context(), url, keyOf46, chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Send(t.Context(), to35, nil); err == nil || errors.Is(err, chain.ErrSent) != want {
			t.Errorf("%v: may have been sent: %v, want %v", err, !want, want)
		}
	}
}

// A payment of rent that may still arrive is not to be made again: the error
// says where to look instead.
func TestARentThatMayStillArrive(t *testing.T) {
	defer func(was time.Duration) { receiptWait = was }(receiptWait)
	receiptWait = 500 * time.Millisecond
	// Every number is 5: the rate, what the account holds, what it allowed.
	s := sent{call: "0x" + hexWord("5"), receipt: func() any { return json.RawMessage("null") }}
	c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", nil), keyOf46, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = c.PayRent(t.Context(), chain.Address{1}, chain.Address{2}, chain.AppID{3}, 1, nil)
	if !errors.Is(err, chain.ErrSent) || !strings.Contains(err.Error(), "serv rent status") || strings.Contains(err.Error(), "try again") {
		t.Errorf("%v; want an error that says to look at serv rent status, not to try again", err)
	}
}

// The selectors and the event of ServLog: Keccak-256 of their signatures.
func TestTheSelectorsOfServLog(t *testing.T) {
	for signature, c := range map[string]struct {
		got  []byte
		want string
	}{
		"create(bytes32)":       {selCreate, "7368a8ce"},
		"append(bytes32,bytes)": {selAppend, "039d31e9"},
		"apps(bytes32)":         {selApps, "38bb6def"},
		"Appended(bytes32,uint64,address,uint64,bytes)": {topicAppend, "472e295b62b9ec90c8145fdd6040bec59ee861b32a138b5a5a8e19b9a70e435c"},
	} {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("%s = %s, want %s", signature, got, c.want)
		}
	}
}

// An append as the contract is called with it, and the entry read from the
// event in its receipt, both written out by hand from the ABI.
func TestAnAppendInTheFormOfTheABI(t *testing.T) {
	contract := chain.Address{0xc0}
	app := "07" + strings.Repeat("00", 31)
	hi := "6869" + strings.Repeat("00", 30) // "hi", filled up to a word
	wantCall := "0x039d31e9" + app +
		hexWord("40") + // where the bytes begin
		hexWord("2") + // how many there are
		hi
	event := map[string]any{
		"address": contract.String(),
		"topics": []string{
			"0x472e295b62b9ec90c8145fdd6040bec59ee861b32a138b5a5a8e19b9a70e435c",
			"0x" + app,
			"0x" + hexWord("5"),         // seq
			"0x" + hexWord(addressOf46), // sender
		},
		"data":        "0x" + hexWord("64") + hexWord("40") + hexWord("2") + hi, // time 100, the bytes
		"blockNumber": "0x10",
	}
	var s sent
	c, err := Dial(t.Context(), s.node(t, "0x0", "0x1", []any{event}), keyOf46, contract)
	if err != nil {
		t.Fatal(err)
	}
	e, err := c.Append(t.Context(), chain.AppID{7}, chain.Address{}, []byte("hi"))
	if err != nil {
		t.Fatal(err)
	}
	if _, data := s.got(); data != wantCall {
		t.Errorf("call data\n got %s\nwant %s", data, wantCall)
	}
	if e.Seq != 5 || e.Time != 100 || e.Sender.String() != "0x"+addressOf46 || string(e.Data) != "hi" {
		t.Errorf("entry = %+v; want seq 5, time 100, sender 0x%s, data hi", e, addressOf46)
	}
}

// What apps() answers, written out by hand: the owner, the count and the
// head, one word each.
func TestTheAnswerOfApps(t *testing.T) {
	head := strings.Repeat("ab", 32)
	var mu sync.Mutex
	var asked string
	url := fakeNode(t, func(method string, params []json.RawMessage) any {
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_getBlockByNumber":
			return map[string]any{"number": "0x10", "hash": "0x" + strings.Repeat("11", 32)}
		case "eth_call":
			var call struct{ Data string }
			if err := json.Unmarshal(params[0], &call); err != nil {
				return nil
			}
			mu.Lock()
			asked = call.Data
			mu.Unlock()
			return "0x" + hexWord(addressOf46) + hexWord("3") + head
		}
		return nil
	})
	c, err := Dial(t.Context(), url, "", chain.Address{0xc0})
	if err != nil {
		t.Fatal(err)
	}
	owner, err := c.Owner(t.Context(), chain.AppID{7})
	if err != nil || owner.String() != "0x"+addressOf46 {
		t.Errorf("owner = %s, %v", owner, err)
	}
	count, got, err := c.Head(t.Context(), chain.AppID{7})
	if err != nil || count != 3 || hex.EncodeToString(got[:]) != head {
		t.Errorf("head = %d %x, %v; want 3 %s", count, got, err, head)
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "0x38bb6def07" + strings.Repeat("00", 31); asked != want {
		t.Errorf("call data %s, want %s", asked, want)
	}
}

// Who may write to an app is asked of the contract, and its answer is one
// word, 1 or 0. An answer of another size is none.
func TestWhoMayWrite(t *testing.T) {
	var mu sync.Mutex
	var asked, answer string
	url := fakeNode(t, func(method string, params []json.RawMessage) any {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_call":
			var call struct{ Data string }
			if err := json.Unmarshal(params[0], &call); err != nil {
				return nil
			}
			asked = call.Data
			return answer
		}
		return nil
	})
	c, err := Dial(t.Context(), url, "", chain.Address{0xc0})
	if err != nil {
		t.Fatal(err)
	}
	account, err := ParseAddress(addressOf46)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		answer    string
		may, fail bool
	}{
		{answer: "0x" + hexWord("1"), may: true},
		{answer: "0x" + hexWord("0")},
		{answer: "0x", fail: true}, // no contract there
	} {
		mu.Lock()
		answer = tc.answer
		mu.Unlock()
		may, err := c.MayWrite(t.Context(), chain.AppID{7}, account)
		if may != tc.may || (err != nil) != tc.fail {
			t.Errorf("the answer %s: %v, %v; want %v, an error: %v", tc.answer, may, err, tc.may, tc.fail)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if want := "0xc5cc599307" + strings.Repeat("00", 31) + hexWord(addressOf46); asked != want {
		t.Errorf("call data %s, want %s", asked, want)
	}
}

// Read takes the entries the chain holds now, also those a head read
// before does not count, and none when the block that head was read at is
// not on the chain any more.
func TestEntriesAreReadWhileTheBlockOfTheHeadHolds(t *testing.T) {
	ctx := t.Context()
	contract, app := chain.Address{0xc0}, chain.AppID{7}
	logs := []rpcLog{logFor(&Client{contract: contract}, app, 0, 0x10), logFor(&Client{contract: contract}, app, 1, 0x11)}
	var mu sync.Mutex
	hash, checked := "0x"+strings.Repeat("11", 32), []string(nil)
	url := fakeNode(t, func(method string, params []json.RawMessage) any {
		mu.Lock()
		defer mu.Unlock()
		switch method {
		case "eth_chainId":
			return "0x1"
		case "eth_getBlockByNumber":
			var at string
			if err := json.Unmarshal(params[0], &at); err != nil {
				return nil
			}
			checked = append(checked, at)
			return map[string]any{"number": "0x10", "hash": hash}
		case "eth_call":
			return "0x" + hexWord(addressOf46) + hexWord("1") + strings.Repeat("ab", 32)
		case "eth_getLogs": // up to toBlock, as a node of a chain does
			var filter struct{ ToBlock string }
			if err := json.Unmarshal(params[0], &filter); err != nil {
				return nil
			}
			if filter.ToBlock == "latest" {
				return logs
			}
			to, err := parseQuantity(filter.ToBlock)
			if err != nil {
				return nil
			}
			var upTo []rpcLog
			for _, l := range logs {
				if b, err := parseQuantity(l.BlockNumber); err == nil && b.Cmp(to) <= 0 {
					upTo = append(upTo, l)
				}
			}
			return upTo
		}
		return nil
	})
	c, err := Dial(ctx, url, "", contract)
	if err != nil {
		t.Fatal(err)
	}
	if count, _, err := c.Head(ctx, app); err != nil || count != 1 {
		t.Fatalf("head: %d, %v", count, err)
	}
	// Entry 1 came after the head: a read sees it all the same.
	if entries, err := c.Read(ctx, app, 0, 10); err != nil || len(entries) != 2 {
		t.Fatalf("read: %v, %v; want 2 entries", entries, err)
	}
	mu.Lock()
	if len(checked) != 2 || checked[1] != "0x10" {
		t.Errorf("blocks asked for: %q, want the newest, then 0x10 (that of the head) after the read", checked)
	}
	hash = "0x" + strings.Repeat("22", 32) // block 0x10 is another one now
	mu.Unlock()
	if entries, err := c.Read(ctx, app, 0, 10); !errors.Is(err, chain.ErrMoved) {
		t.Errorf("read after the block of the head left the chain: %v, %v; want ErrMoved", entries, err)
	}
}
