package rv

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"math"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
)

// The published development key of anvil; it holds no real funds.
const devKey = "ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80"

// TestContractTakesTheSameSteps runs programs in this package and, for
// every step, asks contracts/ServStep.sol on a chain to take the same step
// from the state and the proofs alone. The two must give the same hash.
//
//	forge build
//	SERV_TEST_RPC=http://127.0.0.1:8545 go test ./internal/rv
func TestContractTakesTheSameSteps(t *testing.T) {
	rpc := os.Getenv("SERV_TEST_RPC")
	if rpc == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	raw, err := os.ReadFile("../../out/ServStep.sol/ServStep.json")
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
		t.Fatalf("no bytecode in the artifact: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	client, err := evm.Dial(ctx, rpc, devKey, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	judge, err := client.Create(ctx, code)
	if err != nil {
		t.Fatal(err)
	}

	// step asks the contract for the hashes before and after the next step.
	step := func(state, proof []byte) (before, after [32]byte, err error) {
		out, err := client.Call(ctx, judge, evm.CallData("step(bytes,bytes)", evm.Bytes(state), evm.Bytes(proof)))
		if err != nil {
			return before, after, err
		}
		if len(out) != 64 {
			t.Fatalf("the contract answered %d bytes", len(out))
		}
		return [32]byte(out[:32]), [32]byte(out[32:]), nil
	}
	// follow runs m to its end, checking every step against the contract.
	follow := func(name string, m *Machine, limit int) {
		t.Helper()
		for i := 0; i <= limit; i++ { // one step past the halt: a halted machine must not move
			state, proof := m.Witness()
			want := m.Hash()
			halted := m.Halt != Running
			m.Step()
			before, after, err := step(state, proof)
			if err != nil {
				t.Fatalf("%s, step %d: %v", name, i, err)
			}
			if before != want {
				t.Fatalf("%s, step %d: the contract hashes the state differently", name, i)
			}
			if after != m.Hash() {
				t.Fatalf("%s, step %d (pc %#x, halt %d): the contract and Go took different steps", name, i, m.PC, m.Halt)
			}
			if halted {
				return
			}
		}
		t.Fatalf("%s did not halt in %d steps", name, limit)
	}

	follow("sum", boot(t, sum(20), ""), 200)
	follow("shout", boot(t, shout, "serv on a chain"), 400)

	// Every instruction, with operands at the edges.
	neg := func(v int64) uint64 { return uint64(v) }
	edges := []uint64{0, 1, 2, 63, 64, neg(-1), neg(-2), 1 << 31, 1<<32 - 1, 1 << 63, 1<<63 - 1, 0x8000_0000_0000_0001, 0xdead_beef_0bad_f00d, math.MaxUint32 + 5}
	var instructions []uint32
	for f3 := uint32(0); f3 < 8; f3++ {
		for _, f7 := range []uint32{0, 1, 0x20, 0x21, 0x7f} {
			instructions = append(instructions, rType(f7, t1, t0, f3, a0, 0x33), rType(f7, t1, t0, f3, a0, 0x3b))
		}
		for _, imm := range []int32{0, 1, 31, 32, 63, -1, 0x400, 0x400 | 63, 0x7ff} {
			instructions = append(instructions, iType(imm, t0, f3, a0, 0x13), iType(imm, t0, f3, a0, 0x1b))
		}
		instructions = append(instructions, bType(16, t1, t0, f3), bType(-16, t1, t0, f3), iType(8, t0, f3, a0, 0x67))
	}
	instructions = append(instructions, lui(a0, 0x80000), lui(a0, 0x7ffff), 0xfffff517 /* auipc a0, -1 */, jal(a0, -4096), jal(zero, 6),
		0x0000000f /* fence */, 0x0000100f /* fence.i */, 0xffff970f /* fence.i, all fields set */, 0x00100073 /* ebreak */, 0x00000053, 0xffffffff, 0, ecall)
	checked := 0
	for _, in := range instructions {
		for i, a := range edges {
			m := boot(t, program(in), "")
			m.X[t0], m.X[t1], m.X[a7] = a, edges[(i*5+3)%len(edges)], uint64(i%2)
			follow("instruction "+hex.EncodeToString([]byte{byte(in >> 24), byte(in >> 16), byte(in >> 8), byte(in)}), m, 3)
			checked++
		}
	}

	// Loads and stores of every size, inside a leaf, across leaves, across
	// pages, at the end of memory and outside it.
	for f3 := uint32(0); f3 < 8; f3++ {
		for _, addr := range []uint64{0x2000, 0x2000 + 29, 0x2fff, 0x2ffd, base + 4, 1<<AddrBits - 8, 1<<AddrBits - 4, 1<<AddrBits - 1, 1 << AddrBits, neg(-1)} {
			for _, in := range []uint32{iType(0, t0, f3, a0, 0x03), sType(0, t1, t0, f3)} {
				m := boot(t, program(in), "")
				m.Load(0x2000, []byte("0123456789abcdefghijklmnopqrstuvwxyz"))
				m.Load(0x2ff8, []byte{0x81, 0x92, 0xa3, 0xb4, 0xc5, 0xd6, 0xe7, 0xf8, 0x09, 0x1a, 0x2b, 0x3c})
				m.X[t0], m.X[t1] = addr, 0x8899_aabb_ccdd_eeff
				follow("memory", m, 3)
				checked++
			}
		}
	}
	t.Logf("%d single instructions checked against the contract", checked)

	// A wrong leaf or a wrong sibling is refused, not judged.
	m := boot(t, shout, "x")
	state, proof := m.Witness()
	for _, at := range []int{0, LeafSize, len(proof) - 1} {
		bad := append([]byte{}, proof...)
		bad[at] ^= 1
		if _, _, err := step(state, bad); err == nil {
			t.Errorf("a proof changed at byte %d was accepted", at)
		}
	}
	if _, _, err := step(state, append(append([]byte{}, proof...), 0)); err == nil {
		t.Error("a proof with a byte too many was accepted")
	}
	impossible := append([]byte{}, state...)
	impossible[8+7] = 1 // x0 = 1
	if _, _, err := step(impossible, proof); err == nil {
		t.Error("a state whose register zero is not zero was judged")
	}
	if _, _, err := step(state, proof[:len(proof)-1]); err == nil {
		t.Error("a short proof was accepted")
	}
	if _, _, err := step(state[:len(state)-1], proof); err == nil {
		t.Error("a short state was accepted")
	}
}
