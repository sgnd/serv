package court

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/rv"
)

// The published development keys of anvil; they hold no real funds.
const (
	nodeKey    = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"
	watcherKey = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"
)

// The embedded creation code must be what the contracts compile to now.
func TestEmbeddedCodeIsTheCurrentBuild(t *testing.T) {
	for name, embedded := range map[string]string{"ServStep": servStepHex, "ServCourt": servCourtHex} {
		raw, err := os.ReadFile("../../out/" + name + ".sol/" + name + ".json")
		if err != nil {
			t.Skipf("no build output (run forge build): %v", err)
		}
		var artifact struct {
			Bytecode struct {
				Object string `json:"object"`
			} `json:"bytecode"`
		}
		if err := json.Unmarshal(raw, &artifact); err != nil {
			t.Fatal(err)
		}
		// The build is told too, for whoever has no forge to make it.
		if built := strings.TrimPrefix(artifact.Bytecode.Object, "0x"); built != strings.TrimSpace(embedded) {
			t.Errorf("the embedded code of %s is not the current build of %s.sol; that is:\n%s", name, name, built)
		}
	}
}

// sum is a program that adds 1..n and exits with the sum:
//
//	addi t0, zero, n; addi a0, zero, 0
//	loop: add a0, a0, t0; addi t0, t0, -1; bne t0, zero, loop
//	addi a7, zero, 0; ecall
func sum(n uint32) Run {
	words := []uint32{n<<20 | 5<<7 | 0x13, 10<<7 | 0x13, 0x00550533, 0xfff28293, 0xfe029ce3, 17<<7 | 0x13, 0x73}
	var code []byte
	for _, w := range words {
		code = binary.LittleEndian.AppendUint32(code, w)
	}
	return func() *rv.Machine {
		m := &rv.Machine{PC: 0x1000}
		m.Load(0x1000, code)
		return m
	}
}

// cheat is the trace of a node that runs the program right until one step,
// then adds one to register a0 and goes on.
type cheat struct {
	run Run
	at  uint64
}

func (c cheat) At(n uint64) *rv.Machine {
	m := c.run()
	for m.Cycles < n && m.Halt == rv.Running {
		m.Step()
		if m.Cycles == c.at {
			m.X[10]++
		}
	}
	return m
}

// When it is not known whether the chain took a claim, the error says so, and
// how to defend the claim: one that nobody defends can lose its stake.
func TestAClaimThatMayBePosted(t *testing.T) {
	const number = "0x0000000000000000000000000000000000000000000000000000000000000007"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var call struct{ Method string }
		if err := json.NewDecoder(r.Body).Decode(&call); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		var result any = "0x1"
		switch call.Method {
		case "eth_call": // the stake, and how many claims there are
			result = number
		case "eth_getBlockByNumber":
			result = map[string]any{}
		case "eth_sendRawTransaction": // taken or not: it does not say
			panic(http.ErrAbortHandler)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": 1, "result": result})
	}))
	t.Cleanup(srv.Close)
	client, err := evm.Dial(t.Context(), srv.URL, nodeKey, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	ct, err := New(t.Context(), client, chain.Address{1})
	if err != nil {
		t.Fatal(err)
	}
	_, err = ct.PostHashes(t.Context(), [32]byte{1}, [32]byte{2}, 3)
	if !errors.Is(err, chain.ErrSent) || !strings.Contains(err.Error(), "number 7") || !strings.Contains(err.Error(), "serv court defend -id") {
		t.Errorf("%v; want an error that names claim 7 and serv court defend", err)
	}
}

// TestNodesSettleByThemselves needs a development chain and the built contracts:
//
//	forge build
//	SERV_TEST_RPC=http://127.0.0.1:8545 go test ./internal/court
func TestNodesSettleByThemselves(t *testing.T) {
	rpc := os.Getenv("SERV_TEST_RPC")
	if rpc == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	dial := func(key string) *evm.Client {
		c, err := evm.Dial(ctx, rpc, key, chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	nodeClient, watcherClient := dial(nodeKey), dial(watcherKey)
	stake := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	deployed, err := Deploy(ctx, nodeClient, stake, 3600)
	if err != nil {
		t.Fatal(err)
	}
	addr := deployed.Address()
	open := func(c *evm.Client) *Court {
		ct, err := New(ctx, c, addr)
		if err != nil {
			t.Fatal(err)
		}
		ct.Poll = 50 * time.Millisecond
		return ct
	}
	node, watcher := open(nodeClient), open(watcherClient)
	owed := func(ct *Court, c *evm.Client) *big.Int {
		t.Helper()
		v, err := ct.Owed(ctx, c.Address())
		if err != nil {
			t.Fatal(err)
		}
		return v
	}
	program := sum(40)

	// 1. A right result: the watcher runs the program, agrees and does nothing.
	id, end, err := node.Post(ctx, program, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	if end.Exit != 820 {
		t.Fatalf("the program exited with %d, want 820", end.Exit)
	}
	if challenged, status, err := watcher.Check(ctx, id, program, 100_000); err != nil || challenged || status != Open {
		t.Errorf("a right claim: challenged %v, status %d, %v", challenged, status, err)
	}
	// A claim about another program is not this watcher's to judge.
	if challenged, _, err := watcher.Check(ctx, id, sum(41), 100_000); err != nil || challenged {
		t.Errorf("a claim about another program: challenged %v, %v", challenged, err)
	}

	// play lets the two sides run at the same time, each on its own.
	play := func(id uint64, nodeTrace, watcherTrace Trace) (nodeStatus, watcherStatus Status, challenged bool) {
		t.Helper()
		defending, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			nodeStatus, _ = node.Defend(defending, id, nodeTrace) // ends by status, or when the watcher is done
		}()
		var err error
		challenged, watcherStatus, err = watcher.Check(ctx, id, watcherTrace, 100_000)
		if err != nil {
			t.Error(err)
		}
		if watcherStatus == Open { // the node has no more to do until the window is over
			stop()
		}
		wg.Wait()
		stop()
		return nodeStatus, watcherStatus, challenged
	}

	// 2. A node that cheats at step 61: found, judged, and it loses its stake.
	liar := cheat{run: program, at: 61}
	id, err = node.PostHashes(ctx, program().Hash(), liar.At(end.Cycles).Hash(), end.Cycles)
	if err != nil {
		t.Fatal(err)
	}
	nodeStatus, watcherStatus, challenged := play(id, liar, program)
	if !challenged || nodeStatus != Rejected || watcherStatus != Rejected {
		t.Errorf("a wrong claim: challenged %v, node sees %d, watcher sees %d, want rejected", challenged, nodeStatus, watcherStatus)
	}
	if got := owed(watcher, watcherClient); got.Cmp(new(big.Int).Lsh(stake, 1)) != 0 {
		t.Errorf("the watcher is owed %s, want both stakes", got)
	}
	if err := watcher.Withdraw(ctx); err != nil {
		t.Error(err)
	}

	// 3. A right node against a watcher that is wrong: the watcher loses.
	id, _, err = node.Post(ctx, program, 10_000)
	if err != nil {
		t.Fatal(err)
	}
	before := owed(node, nodeClient)
	_, watcherStatus, challenged = play(id, program, cheat{run: program, at: 30})
	if !challenged || watcherStatus != Open {
		t.Errorf("a wrong watcher: challenged %v, claim status %d, want open again", challenged, watcherStatus)
	}
	if got := new(big.Int).Sub(owed(node, nodeClient), before); got.Cmp(stake) != 0 {
		t.Errorf("the right node won %s, want the watcher's stake", got)
	}

	// 4. A program that ends in a fault: the faulting step is a step, the
	// claim is right and the watcher leaves it alone.
	broken := Run(func() *rv.Machine {
		m := &rv.Machine{PC: 0x1000}
		m.Load(0x1000, []byte{0x13, 0x05, 0x70, 0x00, 0, 0, 0, 0}) // addi a0, zero, 7; then no instruction
		return m
	})
	id, end, err = node.Post(ctx, broken, 100)
	if err != nil {
		t.Fatal(err)
	}
	if end.Halt != rv.FaultInstr || Steps(end) != 2 {
		t.Fatalf("the broken program: halt %d after %d steps, want a fault in step 2", end.Halt, Steps(end))
	}
	if challenged, status, err := watcher.Check(ctx, id, broken, 100_000); err != nil || challenged || status != Open {
		t.Errorf("a right claim about a program that faults: challenged %v, status %d, %v", challenged, status, err)
	}
	// And a node that lies about where it faulted loses.
	id, err = node.PostHashes(ctx, broken().Hash(), broken.At(1).Hash(), 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, watcherStatus, challenged = play(id, broken, broken); !challenged || watcherStatus != Rejected {
		t.Errorf("a wrong claim about a program that faults: challenged %v, status %d, want rejected", challenged, watcherStatus)
	}

	// 5. Two wrong claims at the same time, one of them already in a game
	// with a challenger that never answers: the watcher loses sight of neither.
	first, err := node.PostHashes(ctx, program().Hash(), liar.At(end.Cycles).Hash(), 124)
	if err != nil {
		t.Fatal(err)
	}
	second, err := node.PostHashes(ctx, program().Hash(), cheat{run: program, at: 9}.At(124).Hash(), 124)
	if err != nil {
		t.Fatal(err)
	}
	all := watcher.Watch(program, first, 10_000)
	won := map[uint64]bool{}
	for len(won) < 2 {
		if ctx.Err() != nil {
			t.Fatalf("the watcher won %v of claims %d and %d", won, first, second)
		}
		for _, claim := range []uint64{first, second} {
			if _, err := node.defend(ctx, claim, liar); err != nil {
				t.Log(err) // the liar's proof is refused: expected
			}
		}
		events, err := all.Tick(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range events {
			switch e.Kind {
			case Won:
				won[e.ID] = true
			case Lost, WrongFinal, Unchecked:
				t.Fatalf("claim %d: event %d", e.ID, e.Kind)
			}
		}
	}
}
