package evm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// The first two accounts every anvil dev chain starts with. They are published
// in anvil's own output and hold no value anywhere.
const (
	anvilKey0  = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	anvilAddr0 = "0xf39fd6e51aad88f6f4ce6ab8827279cfffb92266"
	anvilKey1  = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
)

func TestRLP(t *testing.T) {
	cases := []struct {
		name string
		got  []byte
		want string
	}{
		{"empty string", rlpBytes(nil), "80"},
		{"single low byte", rlpBytes([]byte{0x7f}), "7f"},
		{"single high byte", rlpBytes([]byte{0x80}), "8180"},
		{"dog", rlpBytes([]byte("dog")), "83646f67"},
		{"zero", rlpInt(big.NewInt(0)), "80"},
		{"1024", rlpInt(big.NewInt(1024)), "820400"},
		{"empty list", rlpList(), "c0"},
		{"cat dog", rlpList(rlpBytes([]byte("cat")), rlpBytes([]byte("dog"))), "c88363617483646f67"},
		{"56 bytes", rlpBytes(make([]byte, 56)), "b838" + strings.Repeat("00", 56)},
	}
	for _, c := range cases {
		if got := hex.EncodeToString(c.got); got != c.want {
			t.Errorf("%s = %s, want %s", c.name, got, c.want)
		}
	}
}

func TestKeccakAndSelector(t *testing.T) {
	if got := hex.EncodeToString(keccak(nil)); got != "c5d2460186f7233c927e7db2dcc703c0e500b653ca82273b7bfad8045d85a470" {
		t.Fatalf("keccak of nothing = %s", got)
	}
	if got := hex.EncodeToString(selector("transfer(address,uint256)")); got != "a9059cbb" {
		t.Fatalf("selector = %s, want a9059cbb", got)
	}
}

func TestBadKeyIsRefusedWithoutEchoingIt(t *testing.T) {
	_, err := Dial(context.Background(), "http://127.0.0.1:1", "not-a-key-s3cret", chain.Address{})
	if err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Fatalf("Dial error = %v; want an error that does not hold the key", err)
	}
}

// A key of 0, or of the order of the curve or above, is no key: it is
// refused before the chain is asked anything.
func TestAKeyOutsideTheCurveIsRefused(t *testing.T) {
	const order = "fffffffffffffffffffffffffffffffebaaedce6af48a03bbfd25e8cd0364141"
	for name, key := range map[string]string{
		"zero":      strings.Repeat("0", 64),
		"the order": order,
		"above it":  order[:63] + "2",
		"all ones":  strings.Repeat("f", 64),
	} {
		_, err := Dial(context.Background(), "http://127.0.0.1:1", key, chain.Address{})
		if err == nil || !strings.Contains(err.Error(), "private key") {
			t.Errorf("%s: %v, want the key refused", name, err)
		}
	}
	below := order[:63] + "0"
	if _, err := Dial(context.Background(), "http://127.0.0.1:1", below, chain.Address{}); err == nil || strings.Contains(err.Error(), "private key") {
		t.Errorf("the largest key: %v, want it taken and the chain asked", err)
	}
}

func TestBytecodeMatchesTheBuild(t *testing.T) {
	raw, err := os.ReadFile("../../out/ServLog.sol/ServLog.json")
	if err != nil {
		t.Skip("no forge build output; run forge build to check the embedded bytecode")
	}
	var artifact struct {
		Bytecode struct {
			Object string `json:"object"`
		} `json:"bytecode"`
	}
	if err := json.Unmarshal(raw, &artifact); err != nil {
		t.Fatal(err)
	}
	if strings.TrimPrefix(artifact.Bytecode.Object, "0x") != strings.TrimSpace(servLogHex) {
		t.Fatal("servlog.hex is not the bytecode of the current build of ServLog.sol")
	}
}

func TestRentBytecodeMatchesTheBuild(t *testing.T) {
	if _, err := os.Stat("../../out"); err != nil {
		t.Skip("no forge build output; run forge build to check the embedded bytecode")
	}
	for file, have := range map[string]string{"ServRent.sol/ServRent": servRentHex, "TestToken.sol/TestToken": testToken(t)} {
		raw, err := os.ReadFile("../../out/" + file + ".json")
		if err != nil {
			t.Fatal(err)
		}
		var artifact struct {
			Bytecode struct {
				Object string `json:"object"`
			} `json:"bytecode"`
		}
		if err := json.Unmarshal(raw, &artifact); err != nil {
			t.Fatal(err)
		}
		if strings.TrimPrefix(artifact.Bytecode.Object, "0x") != strings.TrimSpace(have) {
			t.Errorf("the embedded bytecode of %s is not that of the current build", file)
		}
	}
}

func testToken(t *testing.T) string {
	t.Helper()
	raw, err := os.ReadFile("testdata/testtoken.hex")
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// TestRentOnAChain pays the rent of an app with a token on a real EVM node.
func TestRentOnAChain(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	keeper, err := Dial(ctx, url, anvilKey0, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	code, err := hex.DecodeString(strings.TrimSpace(testToken(t)))
	if err != nil {
		t.Fatal(err)
	}
	token, err := keeper.Create(ctx, code) // the keeper holds all of it
	if err != nil {
		t.Fatal(err)
	}
	floor, rate := big.NewInt(1000), big.NewInt(2500)
	if _, err := keeper.DeployRent(ctx, token, floor, big.NewInt(999)); err == nil {
		t.Error("a rate below the floor was deployed")
	}
	if _, err := keeper.DeployRent(ctx, keeper.Address(), floor, rate); err == nil {
		t.Error("a rent without a token was deployed")
	}
	rent, err := keeper.DeployRent(ctx, token, floor, rate)
	if err != nil {
		t.Fatal(err)
	}
	app, log := chain.AppID{4}, chain.Address{0x10, 0x61}
	if until, err := keeper.PaidUntil(ctx, rent, log, app); err != nil || until != 0 {
		t.Fatalf("before any payment: %d, %v", until, err)
	}
	if _, err := keeper.PaidUntil(ctx, keeper.Address(), log, app); err == nil {
		t.Error("an address without a contract answered as a rent")
	}
	gotToken, gotRate, err := keeper.RentTerms(ctx, rent)
	if err != nil || gotToken != token || gotRate.Cmp(rate) != 0 {
		t.Fatalf("terms: %s %v, %v", gotToken, gotRate, err)
	}

	// More than the payer allows: nothing is sent.
	if _, _, err := keeper.PayRent(ctx, rent, log, app, 2, big.NewInt(4999)); err == nil {
		t.Error("paid more than the most allowed")
	}
	if _, _, err := keeper.PayRent(ctx, rent, log, app, 0, nil); err == nil {
		t.Error("paid for no hours")
	}
	now := uint64(time.Now().Unix())
	cost, until, err := keeper.PayRent(ctx, rent, log, app, 2, big.NewInt(5000))
	if err != nil || cost.Cmp(big.NewInt(5000)) != 0 {
		t.Fatalf("paying: %v, %v", cost, err)
	}
	if until < now+7200-60 || until > now+7200+600 {
		t.Errorf("paid until %d, want about %d", until, now+7200)
	}
	_, more, err := keeper.PayRent(ctx, rent, log, app, 1, nil)
	if err != nil || more != until+3600 {
		t.Errorf("a third hour: %d, %v; want %d", more, err, until+3600)
	}
	balance, err := keeper.Call(ctx, token, CallData("balanceOf(address)", Word(rent[:])))
	if err != nil {
		t.Fatal(err)
	}
	if held, err := balance.Big(0); err != nil || held.Cmp(big.NewInt(7500)) != 0 {
		t.Errorf("the rent contract holds %v, %v; want 7500", held, err)
	}

	// The same app id in another log is another app: it rides on nothing.
	if got, err := keeper.PaidUntil(ctx, rent, chain.Address{0xbe, 0xef}, app); err != nil || got != 0 {
		t.Errorf("another log with the same app id: %d, %v", got, err)
	}

	// An allowance left by a payment that failed does not block the next one.
	if err := keeper.Send(ctx, token, CallData("approve(address,uint256)", Word(rent[:]), Word([]byte{7}))); err != nil {
		t.Fatal(err)
	}
	if _, again, err := keeper.PayRent(ctx, rent, log, app, 1, nil); err != nil || again != more+3600 {
		t.Errorf("paying over an old allowance: %d, %v", again, err)
	}
	more += 3600

	// An account without the token cannot pay, and gets no hours.
	poor, err := Dial(ctx, url, anvilKey1, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	other := chain.AppID{5}
	if _, _, err := poor.PayRent(ctx, rent, log, other, 1, nil); err == nil {
		t.Error("an account without the token paid")
	}
	if until, err := poor.PaidUntil(ctx, rent, log, other); err != nil || until != 0 {
		t.Errorf("hours without payment: %d, %v", until, err)
	}

	// A client without a key reads the rent.
	reader, err := Dial(ctx, url, "", chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := reader.PaidUntil(ctx, rent, log, app); err != nil || got != more {
		t.Errorf("read without a key: %d, %v", got, err)
	}
}

// TestOnAChain runs against a real EVM node. Start one with
// `anvil` and set SERV_TEST_RPC=http://127.0.0.1:8545.
func TestOnAChain(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	writer, err := Dial(ctx, url, anvilKey0, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if got := writer.Address().String(); got != anvilAddr0 {
		t.Fatalf("address of the key = %s, want %s", got, anvilAddr0)
	}
	contract, err := writer.Deploy(ctx)
	if err != nil {
		t.Fatal(err)
	}
	app := chain.AppID{7}
	if err := writer.CreateApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	if err := writer.CreateApp(ctx, app); err == nil {
		t.Fatal("creating the same app twice succeeded")
	}

	a := node.New(writer, app, writer.Address(), nil)
	large := make([]byte, state.MaxValue)
	for i := range large {
		large[i] = byte(i)
	}
	writes := [][]byte{
		state.EncodeKVSet("name", []byte("serv")),
		state.EncodeCacheSet("session", []byte("tok"), 3600),
		state.EncodeQueuePush("jobs", []byte("one")),
		state.EncodeQueuePush("jobs", []byte("two")),
		state.EncodeBlobPut(large),
	}
	for i, w := range writes {
		if _, err := a.Write(ctx, w); err != nil {
			t.Fatalf("write %d: %v", i, err)
		}
	}
	// A bad entry is still part of the log. A node does not send one; who
	// sends it to the contract itself can.
	if _, err := writer.Append(ctx, app, writer.Address(), []byte{250, 1, 2}); err != nil {
		t.Fatal(err)
	}
	res, err := a.Write(ctx, state.EncodeQueuePop("jobs"))
	if err != nil || string(res.Value) != "one" {
		t.Fatalf("pop = %q, %v; want one", res.Value, err)
	}

	// Fees must not climb with our own writes. A legacy transaction that
	// raises the suggested price feeds the next suggestion; seen 2026-12-17,
	// when 30 writes took 9000 of the dev account's 10000 coins.
	var priceHex string
	if err := writer.rpc(ctx, &priceHex, "eth_gasPrice"); err != nil {
		t.Fatal(err)
	}
	if price, _ := parseQuantity(priceHex); price == nil || price.Cmp(big.NewInt(100e9)) > 0 {
		t.Fatalf("gas price after the writes is %s; want at most 100 gwei", priceHex)
	}

	// A second account that never wrote anything rebuilds the state from the
	// chain alone. Sync also proves the contract's head equals chain.Link.
	reader, err := Dial(ctx, url, anvilKey1, contract)
	if err != nil {
		t.Fatal(err)
	}
	b := node.New(reader, app, reader.Address(), nil)
	if err := b.Sync(ctx); err != nil {
		t.Fatalf("fresh node: %v", err)
	}
	if got, want := b.Status(), a.Status(); got != want || got.Applied != 7 {
		t.Fatalf("fresh node = %+v, writer node = %+v; want equal with 7 entries", got, want)
	}
	count, head, err := reader.Head(ctx, app)
	if err != nil || count != 7 || head != b.Status().Head {
		t.Fatalf("contract head = %d %x, %v; node head = %x", count, head, err, b.Status().Head)
	}
	b.View(func(m *state.Machine) {
		if v, ok := m.KV("name"); !ok || string(v) != "serv" {
			t.Errorf("KV(name) on the fresh node = %q, %v", v, ok)
		}
		if m.QueueLen("jobs", 0) != 1 {
			t.Errorf("queue length on the fresh node = %d, want 1", m.QueueLen("jobs", 0))
		}
	})

	// With two confirmations the last two entries, each in a block of its
	// own, do not count yet. Read in parts of three blocks it is the same log.
	early, err := Dial(ctx, url, "", contract)
	if err != nil {
		t.Fatal(err)
	}
	early.SetReading(Reading{Confirmations: 2, FromBlock: writer.FromBlock()})
	early.part = 3
	if early.FromBlock() == 0 {
		t.Error("the block of the new contract is not known")
	}
	c := node.New(early, app, reader.Address(), nil)
	if err := c.Sync(ctx); err != nil {
		t.Fatalf("a node that waits for confirmations: %v", err)
	}
	if got := c.Status().Applied; got != 5 {
		t.Errorf("with two confirmations %d entries are applied, want 5", got)
	}

	for account, want := range map[chain.Address]bool{writer.Address(): true, reader.Address(): false} {
		if may, err := reader.MayWrite(ctx, app, account); err != nil || may != want {
			t.Errorf("may %s write: %v, %v; want %v", account, may, err, want)
		}
	}

	// The reader is not a writer of the app: the chain must refuse it.
	if _, err := b.Write(ctx, state.EncodeKVSet("name", []byte("intruder"))); err == nil {
		t.Fatal("an account that is not a writer appended to the log")
	}
}

// TestTheGasOfABlob keeps 1 MiB as a node does, prints the gas that took, and
// gives the blob again, which takes none. The data has no pattern: a byte of
// zero costs a quarter of another one. docs/design.md says how the cost is
// worked out; the bounds here are the rules from before and after EIP-7623,
// with room for the work of the contract.
func TestTheGasOfABlob(t *testing.T) {
	url := os.Getenv("SERV_TEST_RPC")
	if url == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	c, err := Dial(ctx, url, anvilKey0, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.Deploy(ctx); err != nil {
		t.Fatal(err)
	}
	app := chain.AppID(keccak([]byte("blob")))
	if err := c.CreateApp(ctx, app); err != nil {
		t.Fatal(err)
	}
	blob := make([]byte, 1<<20)
	_, _ = rand.NewChaCha8([32]byte{1}).Read(blob) // it never fails
	n := node.New(c, app, c.Address(), nil)
	// put keeps the blob, and adds up the blocks that came meanwhile: this
	// chain makes one for each transaction, and nobody else writes to it.
	put := func() (gas uint64, transactions int) {
		t.Helper()
		before, err := c.newestHeld(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := n.PutBlob(ctx, blob); err != nil {
			t.Fatal(err)
		}
		after, err := c.newestHeld(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for number := before + 1; number <= after; number++ {
			var b struct {
				GasUsed      string   `json:"gasUsed"`
				Transactions []string `json:"transactions"`
			}
			if err := c.rpc(ctx, &b, "eth_getBlockByNumber", quantity(number), false); err != nil {
				t.Fatal(err)
			}
			used, err := parseQuantity(b.GasUsed)
			if err != nil {
				t.Fatal(err)
			}
			gas += used.Uint64()
			transactions += len(b.Transactions)
		}
		return gas, transactions
	}
	gas, transactions := put()
	t.Logf("a blob of 1 MiB took %d gas in %d transactions", gas, transactions)
	if transactions != 22 || gas < 25_000_000 || gas > 45_000_000 {
		t.Errorf("want 22 transactions, and 25 to 45 million gas")
	}
	if gas, transactions := put(); gas != 0 || transactions != 0 {
		t.Errorf("the same blob again took %d gas in %d transactions", gas, transactions)
	}
	var there bool
	n.View(func(m *state.Machine) { there = m.HasBlob(sha256.Sum256(blob)) })
	if !there {
		t.Error("the blob is not there")
	}
}

// Two reads of one app at the same time: the one that ends last was behind.
func TestTheReadCursorOnlyGoesForward(t *testing.T) {
	c := &Client{contract: chain.Address{1}, cursors: map[chain.AppID][]cursor{}}
	app := chain.AppID{1}
	var from []string
	entries := func(seqs ...uint64) (logs []rpcLog) {
		for _, seq := range seqs {
			logs = append(logs, logFor(c, app, seq, seq+100))
		}
		return logs
	}
	var during func()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Params []struct{ FromBlock string }
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		from = append(from, req.Params[0].FromBlock)
		logs := entries(0)
		if next := during; next != nil {
			during = nil
			next()
		} else if len(from) == 2 {
			logs = entries(0, 1, 2)
		} else {
			logs = nil
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": logs})
	}))
	defer srv.Close()
	c.url, c.http = srv.URL, srv.Client()
	during = func() {
		if e, err := c.Read(t.Context(), app, 0, 10); err != nil || len(e) != 3 {
			t.Error(e, err)
		}
	}
	if e, err := c.Read(t.Context(), app, 0, 10); err != nil || len(e) != 1 {
		t.Fatal(e, err)
	}
	if _, err := c.Read(t.Context(), app, 3, 10); err != nil {
		t.Fatal(err)
	}
	c.Forget(app)
	if _, err := c.Read(t.Context(), app, 1, 10); err != nil {
		t.Fatal(err)
	}
	if want := []string{"0x0", "0x0", "0x66", "0x0"}; !slices.Equal(from, want) {
		t.Errorf("asked from blocks %q, want %q", from, want)
	}
}

// logFor is the log of an entry without data, as a chain tells it.
func logFor(c *Client, app chain.AppID, seq, block uint64) rpcLog {
	return rpcLog{
		Address: c.contract.String(),
		Topics: []string{"0x" + hex.EncodeToString(topicAppend), "0x" + hex.EncodeToString(app[:]),
			"0x" + hex.EncodeToString(word(seq)), "0x" + hex.EncodeToString(word(1))},
		Data:        "0x" + hex.EncodeToString(slices.Concat(word(1), word(0x40), word(0))),
		BlockNumber: "0x" + strconv.FormatUint(block, 16),
	}
}
