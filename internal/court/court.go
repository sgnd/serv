// Package court lets a node answer for its results, and check the results
// of other nodes, on the chain (contracts/ServCourt.sol).
//
// A node that ran a program posts the hash of the machine at the start and
// at the end. A watcher that ran the same program and got another end
// challenges. Defend and Check then make the moves of the two sides by
// themselves until the chain has judged one step and one side has lost its
// stake. No person and no server is asked.
package court

import (
	"context"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/rv"
)

// Status of a claim, as the contract numbers it.
type Status uint64

const (
	None     Status = iota
	Open            // posted, may be challenged
	Disputed        // a game is running
	Final           // nobody proved it wrong
	Rejected        // proven wrong, or its claimer stopped answering
)

// Claim is a posted result.
type Claim struct {
	Claimer    chain.Address
	Start, End [32]byte
	Steps      uint64
	Deadline   uint64 // unix time of the last moment for the next move
	Status     Status
}

// Game is where a dispute stands.
type Game struct {
	Challenger            chain.Address
	ClaimerMoves          bool
	AgreeStep, DifferStep uint64
	MiddleStep            uint64
	MiddleHash            [32]byte // the claimer's hash at MiddleStep
}

// Trace is a run of a machine that can be asked for the machine at any step.
type Trace interface {
	// At is the machine after n steps, or as it halted before that.
	At(n uint64) *rv.Machine
}

// Run gives a fresh machine at step 0: the program and input a claim is
// about. It is the Trace of running that machine honestly.
type Run func() *rv.Machine

func (run Run) At(n uint64) *rv.Machine {
	m := run()
	for m.Cycles < n && m.Halt == rv.Running {
		m.Step()
	}
	return m
}

// Court is one court contract, used with one account.
type Court struct {
	c     *evm.Client
	addr  chain.Address
	stake *big.Int

	// Poll is how long to wait for the other side before looking again.
	Poll time.Duration
}

// The creation code of contracts/ServStep.sol and contracts/ServCourt.sol.
// A test checks that they are the current build.
var (
	//go:embed servstep.hex
	servStepHex string
	//go:embed servcourt.hex
	servCourtHex string
)

// Deploy puts a judge and a court on the chain. stake is what each side of
// a dispute puts up, in wei; window is the seconds each side has to move.
// The court has no owner: these two numbers can never be changed.
func Deploy(ctx context.Context, c *evm.Client, stake *big.Int, window uint64) (*Court, error) {
	stepCode, err1 := hex.DecodeString(strings.TrimSpace(servStepHex))
	courtCode, err2 := hex.DecodeString(strings.TrimSpace(servCourtHex))
	if err := errors.Join(err1, err2); err != nil {
		return nil, err
	}
	judge, err := c.Create(ctx, stepCode)
	if err != nil {
		return nil, fmt.Errorf("deploying the judge: %w", err)
	}
	addr, err := c.Create(ctx, append(courtCode, evm.Encode(evm.Word(judge[:]), evm.Word(stake.Bytes()), number(window))...))
	if err != nil {
		return nil, fmt.Errorf("deploying the court: %w", err)
	}
	return New(ctx, c, addr)
}

// Address is where the court contract is.
func (ct *Court) Address() chain.Address { return ct.addr }

// New connects to the court at addr.
func New(ctx context.Context, c *evm.Client, addr chain.Address) (*Court, error) {
	out, err := c.Call(ctx, addr, evm.CallData("stake()"))
	if err != nil {
		return nil, err
	}
	if len(out) != 32 {
		return nil, fmt.Errorf("%s is not a court contract", addr)
	}
	return &Court{c: c, addr: addr, stake: new(big.Int).SetBytes(out), Poll: 2 * time.Second}, nil
}

func number(n uint64) evm.Arg { return evm.Word(new(big.Int).SetUint64(n).Bytes()) }

func (ct *Court) read(ctx context.Context, words int, signature string, args ...evm.Arg) (evm.Data, error) {
	out, err := ct.c.Call(ctx, ct.addr, evm.CallData(signature, args...))
	if err != nil {
		return nil, err
	}
	if len(out) != 32*words {
		return nil, fmt.Errorf("%s answered %d bytes, want %d", signature, len(out), 32*words)
	}
	return out, nil
}

// word64 reads word i as a number of at most 64 bits.
func word64(d evm.Data, i int) (uint64, error) {
	w := d[32*i : 32*i+32]
	for _, b := range w[:24] {
		if b != 0 {
			return 0, errors.New("the court answered a number that is too large")
		}
	}
	return new(big.Int).SetBytes(w[24:]).Uint64(), nil
}

// Count is the number of claims ever posted; ids run from 0.
func (ct *Court) Count(ctx context.Context) (uint64, error) {
	out, err := ct.read(ctx, 1, "count()")
	if err != nil {
		return 0, err
	}
	return word64(out, 0)
}

// Claim reads a posted result.
func (ct *Court) Claim(ctx context.Context, id uint64) (Claim, error) {
	out, err := ct.read(ctx, 5, "claimOf(uint256)", number(id))
	if err != nil {
		return Claim{}, err
	}
	st, err := ct.read(ctx, 1, "statusOf(uint256)", number(id))
	if err != nil {
		return Claim{}, err
	}
	steps, err1 := word64(out, 3)
	deadline, err2 := word64(out, 4)
	status, err3 := word64(st, 0)
	c := Claim{Start: [32]byte(out[32:64]), End: [32]byte(out[64:96]), Steps: steps, Deadline: deadline, Status: Status(status)}
	copy(c.Claimer[:], out[12:32])
	return c, errors.Join(err1, err2, err3)
}

// Game reads where the dispute about a claim stands.
func (ct *Court) Game(ctx context.Context, id uint64) (Game, error) {
	out, err := ct.read(ctx, 6, "gameOf(uint256)", number(id))
	if err != nil {
		return Game{}, err
	}
	mid, err := ct.read(ctx, 2, "middleOf(uint256)", number(id))
	if err != nil {
		return Game{}, err
	}
	turn, err1 := word64(out, 1)
	agree, err2 := word64(out, 2)
	differ, err3 := word64(out, 3)
	middle, err4 := word64(mid, 0)
	g := Game{ClaimerMoves: turn == 0, AgreeStep: agree, DifferStep: differ, MiddleStep: middle, MiddleHash: [32]byte(mid[32:])}
	copy(g.Challenger[:], out[12:32])
	return g, errors.Join(err1, err2, err3, err4)
}

// Owed is what the court holds for an account to withdraw, in wei.
func (ct *Court) Owed(ctx context.Context, who chain.Address) (*big.Int, error) {
	out, err := ct.read(ctx, 1, "owed(address)", evm.Word(who[:]))
	if err != nil {
		return nil, err
	}
	return new(big.Int).SetBytes(out), nil
}

// Withdraw takes out what the court owes this account.
func (ct *Court) Withdraw(ctx context.Context) error {
	return ct.c.Send(ctx, ct.addr, evm.CallData("withdraw()"))
}

// Post runs the program to its end and posts the result with the stake. It
// returns the id of the claim and the machine at its end.
func (ct *Court) Post(ctx context.Context, run Run, limit uint64) (uint64, *rv.Machine, error) {
	end := run.At(limit)
	if end.Halt == rv.Running {
		return 0, nil, fmt.Errorf("the program did not halt in %d steps", limit)
	}
	id, err := ct.PostHashes(ctx, run().Hash(), end.Hash(), end.Cycles)
	return id, end, err
}

// PostHashes posts a claim from its hashes and returns its id.
func (ct *Court) PostHashes(ctx context.Context, start, end [32]byte, steps uint64) (uint64, error) {
	id, err := ct.Count(ctx)
	if err != nil {
		return 0, err
	}
	call := evm.CallData("claim(bytes32,bytes32,uint64)", evm.Bytes32(start), evm.Bytes32(end), number(steps))
	if err := ct.c.SendValue(ctx, ct.addr, call, ct.stake); err != nil {
		return 0, fmt.Errorf("posting the claim: %w", err)
	}
	// Someone else may have posted at the same moment: find ours.
	for ; ; id++ {
		c, err := ct.Claim(ctx, id)
		if err != nil {
			return 0, fmt.Errorf("the claim was posted but not found again: %w", err)
		}
		if c.Claimer == ct.c.Address() && c.Start == start && c.End == end && c.Steps == steps {
			return id, nil
		}
	}
}

func (ct *Court) wait(ctx context.Context) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(ct.Poll):
		return nil
	}
}

// prove asks the chain to judge the one step left, from the machine this
// side has at the step both agreed on.
func (ct *Court) prove(ctx context.Context, id uint64, run Trace, g Game) error {
	state, proof := run.At(g.AgreeStep).Witness()
	return ct.c.Send(ctx, ct.addr, evm.CallData("prove(uint256,bytes,bytes)", number(id), evm.Bytes(state), evm.Bytes(proof)))
}

func (ct *Court) timeout(ctx context.Context, id uint64) error {
	return ct.c.Send(ctx, ct.addr, evm.CallData("timeout(uint256)", number(id)))
}

// Defend makes the claimer's moves for a claim this account posted: it
// answers every challenge with the machine it really ran, and makes the
// claim final when its time is up. It returns the last status of the claim:
// Final, or Rejected when this node was wrong.
func (ct *Court) Defend(ctx context.Context, id uint64, run Trace) (Status, error) {
	for {
		c, err := ct.Claim(ctx, id)
		if err != nil {
			return None, err
		}
		switch c.Status {
		case Final, Rejected:
			return c.Status, nil
		case Open:
			if uint64(time.Now().Unix()) > c.Deadline {
				if err := ct.timeout(ctx, id); err == nil {
					continue
				} // the chain's clock may be behind ours: look again later
			}
		case Disputed:
			g, err := ct.Game(ctx, id)
			if err != nil {
				return None, err
			}
			if g.ClaimerMoves {
				if g.DifferStep-g.AgreeStep == 1 {
					err = ct.prove(ctx, id, run, g)
				} else {
					hash := run.At(g.MiddleStep).Hash()
					err = ct.c.Send(ctx, ct.addr, evm.CallData("bisect(uint256,bytes32)", number(id), evm.Bytes32(hash)))
				}
				if err != nil && !ct.moved(ctx, id, c, g) {
					return None, fmt.Errorf("defending claim %d: %w", id, err)
				}
				continue
			}
			if uint64(time.Now().Unix()) > c.Deadline {
				if err := ct.timeout(ctx, id); err == nil {
					continue
				}
			}
		default:
			return c.Status, fmt.Errorf("claim %d does not exist", id)
		}
		if err := ct.wait(ctx); err != nil {
			return c.Status, err
		}
	}
}

// Check is the watcher: it compares a claim with the machine this node ran.
// A right claim, and a claim about another program, are left alone. A wrong
// claim is challenged and the game is played to its end. It reports whether
// it challenged, and the status of the claim when it stopped.
func (ct *Court) Check(ctx context.Context, id uint64, run Trace) (challenged bool, status Status, err error) {
	c, err := ct.Claim(ctx, id)
	if err != nil {
		return false, None, err
	}
	if c.Status != Open || c.Start != run.At(0).Hash() || c.End == run.At(c.Steps).Hash() {
		return false, c.Status, nil
	}
	if err := ct.c.SendValue(ctx, ct.addr, evm.CallData("challenge(uint256)", number(id)), ct.stake); err != nil {
		return false, c.Status, fmt.Errorf("challenging claim %d: %w", id, err)
	}
	for {
		if c, err = ct.Claim(ctx, id); err != nil {
			return true, None, err
		}
		if c.Status != Disputed {
			return true, c.Status, nil // settled: rejected, or open again because this watcher was wrong
		}
		g, err := ct.Game(ctx, id)
		if err != nil {
			return true, c.Status, err
		}
		if g.Challenger != ct.c.Address() {
			return true, c.Status, nil // our game ended and another challenger began one
		}
		switch {
		case !g.ClaimerMoves:
			flag := []byte{0}
			if g.MiddleHash == run.At(g.MiddleStep).Hash() {
				flag[0] = 1
			}
			err = ct.c.Send(ctx, ct.addr, evm.CallData("answer(uint256,bool)", number(id), evm.Word(flag)))
		case g.DifferStep-g.AgreeStep == 1:
			err = ct.prove(ctx, id, run, g) // anyone may ask for the judgment; do not wait for the claimer
		case uint64(time.Now().Unix()) > c.Deadline:
			if ct.timeout(ctx, id) != nil { // the chain's clock may be behind ours
				err = ct.wait(ctx)
			}
		default:
			err = ct.wait(ctx)
		}
		if err != nil && !ct.moved(ctx, id, c, g) {
			return true, c.Status, fmt.Errorf("challenging claim %d: %w", id, err)
		}
	}
}

// moved reports whether the claim or its game changed since they were read.
// A move that the chain refused is not an error when the other side, or
// anyone, moved first.
func (ct *Court) moved(ctx context.Context, id uint64, c Claim, g Game) bool {
	c2, err := ct.Claim(ctx, id)
	if err != nil {
		return false
	}
	g2, err := ct.Game(ctx, id)
	return err == nil && (c2 != c || g2 != g)
}
