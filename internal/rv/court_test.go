package rv

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
)

// The second published development key of anvil; it holds no real funds.
const devKey2 = "59c6995e998f97a5a0044966f0945389dc9e86dae88c7a8412f4603b6b78690d"

func creationCode(t *testing.T, name string) []byte {
	t.Helper()
	raw, err := os.ReadFile("../../out/" + name + ".sol/" + name + ".json")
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
	code, err := hex.DecodeString(strings.TrimPrefix(artifact.Bytecode.Object, "0x"))
	if err != nil || len(code) == 0 {
		t.Fatalf("no bytecode in the artifact of %s: %v", name, err)
	}
	return code
}

// TestAWrongNodeLosesItsStakeOnTheChain plays the whole game with the real
// machine, the real judge and the court on a chain: a node posts a wrong
// result of a program, a watcher that ran the same program challenges, the
// two halve the run, and the chain judges the one step left.
func TestAWrongNodeLosesItsStakeOnTheChain(t *testing.T) {
	rpc := os.Getenv("SERV_TEST_RPC")
	if rpc == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	dial := func(key string) *evm.Client {
		c, err := evm.Dial(ctx, rpc, key, chain.Address{})
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	node, watcher := dial(devKey), dial(devKey2)
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	judgeAddr, err := node.Create(ctx, creationCode(t, "ServStep"))
	must(err)
	stake := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	court, err := node.Create(ctx, append(creationCode(t, "ServCourt"),
		evm.Encode(evm.Word(judgeAddr[:]), evm.Word(stake.Bytes()), evm.Word([]byte{0x0e, 0x10}))...)) // window: one hour
	must(err)

	number := func(n uint64) evm.Arg { return evm.Word(new(big.Int).SetUint64(n).Bytes()) }
	read := func(signature string, args ...evm.Arg) evm.Data {
		t.Helper()
		out, err := node.Call(ctx, court, evm.CallData(signature, args...))
		must(err)
		return out
	}
	word := func(d evm.Data, i uint64) uint64 {
		t.Helper()
		v, err := d.Uint(32 * i)
		must(err)
		return v
	}
	owed := func(c *evm.Client) *big.Int {
		a := c.Address()
		return new(big.Int).SetBytes(read("owed(address)", evm.Word(a[:])))
	}

	// The program both ran, and the machine after n steps. A cheat adds one
	// to the sum at one step, as a node that pays itself would.
	const cheatAt = 77
	machineAt := func(n uint64, cheat bool) *Machine {
		m := boot(t, sum(50), "")
		for m.Cycles < n && m.Halt == Running {
			m.Step()
			if cheat && m.Cycles == cheatAt {
				m.X[a0]++
			}
		}
		return m
	}
	end := machineAt(1<<62, false)
	steps := end.Cycles
	start := machineAt(0, false).Hash()

	// play runs one dispute and returns the claim's id.
	play := func(nodeCheats, watcherLies bool) uint64 {
		t.Helper()
		id := word(read("count()"), 0)
		must(node.SendValue(ctx, court, evm.CallData("claim(bytes32,bytes32,uint64)",
			evm.Bytes32(start), evm.Bytes32(machineAt(steps, nodeCheats).Hash()), number(steps)), stake))
		must(watcher.SendValue(ctx, court, evm.CallData("challenge(uint256)", number(id)), stake))
		rounds := 0
		for {
			game := read("gameOf(uint256)", number(id))
			agree, differ := word(game, 2), word(game, 3)
			if differ-agree == 1 {
				// One step is left. The side that is right proves it.
				prover := watcher
				if !nodeCheats {
					prover = node
				}
				state, proof := machineAt(agree, false).Witness()
				must(prover.Send(ctx, court, evm.CallData("prove(uint256,bytes,bytes)", number(id), evm.Bytes(state), evm.Bytes(proof))))
				t.Logf("%d steps settled in %d rounds; the step judged was %d", steps, rounds, differ)
				if nodeCheats && differ != cheatAt {
					t.Errorf("the game ended at step %d, the cheat was at step %d", differ, cheatAt)
				}
				return id
			}
			middle := agree + (differ-agree)/2
			claimed := machineAt(middle, nodeCheats).Hash()
			must(node.Send(ctx, court, evm.CallData("bisect(uint256,bytes32)", number(id), evm.Bytes32(claimed))))
			agrees := !watcherLies && claimed == machineAt(middle, false).Hash()
			flag := []byte{0}
			if agrees {
				flag[0] = 1
			}
			must(watcher.Send(ctx, court, evm.CallData("answer(uint256,bool)", number(id), evm.Word(flag))))
			rounds++
		}
	}

	const open, rejected = 1, 4
	id := play(true, false)
	if got := word(read("statusOf(uint256)", number(id)), 0); got != rejected {
		t.Errorf("a wrong claim has status %d, want rejected", got)
	}
	if got := owed(watcher); got.Cmp(new(big.Int).Lsh(stake, 1)) != 0 {
		t.Errorf("the watcher is owed %s, want both stakes", got)
	}
	if got := owed(node); got.Sign() != 0 {
		t.Errorf("the wrong node is owed %s, want nothing", got)
	}
	must(watcher.Send(ctx, court, evm.CallData("withdraw()")))
	if got := owed(watcher); got.Sign() != 0 {
		t.Errorf("after withdrawing the watcher is still owed %s", got)
	}

	// The other way round: the node is right and the watcher lies at every
	// middle. The node proves its first step and takes the watcher's stake.
	id = play(false, true)
	if got := word(read("statusOf(uint256)", number(id)), 0); got != open {
		t.Errorf("a right claim that won a dispute has status %d, want open again", got)
	}
	if got := owed(node); got.Cmp(stake) != 0 {
		t.Errorf("the right node is owed %s, want the watcher's stake", got)
	}

	// The node that cheats cannot prove its own step: the judge does not
	// give its hash.
	id = word(read("count()"), 0)
	wrong := machineAt(1, true)
	wrong.X[a0] += 5
	must(node.SendValue(ctx, court, evm.CallData("claim(bytes32,bytes32,uint64)", evm.Bytes32(start), evm.Bytes32(wrong.Hash()), number(1)), stake))
	must(watcher.SendValue(ctx, court, evm.CallData("challenge(uint256)", number(id)), stake))
	state, proof := machineAt(0, false).Witness()
	must(node.Send(ctx, court, evm.CallData("prove(uint256,bytes,bytes)", number(id), evm.Bytes(state), evm.Bytes(proof))))
	if got := word(read("statusOf(uint256)", number(id)), 0); got != rejected {
		t.Errorf("a wrong one-step claim proven by its own claimer has status %d, want rejected", got)
	}
}
