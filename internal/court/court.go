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
	"slices"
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
	// Note, when set, is told of failures that are tried again.
	Note func(error)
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
	id, err := ct.PostHashes(ctx, run().Hash(), end.Hash(), Steps(end))
	return id, end, err
}

// Steps is the number of steps that took a halted machine to where it is.
// The step that ends in a fault is a step, although the machine does not
// count it.
func Steps(end *rv.Machine) uint64 {
	if end.Halt > rv.Exited && end.Halt != rv.FaultDeadlock && end.Halt != rv.Waiting { // both are found after a counted step
		return end.Cycles + 1
	}
	return end.Cycles
}

// PostHashes posts a claim from its hashes and returns its id. When it cannot
// tell whether the chain took the claim, or which one it is, the error says
// how to defend it: a claim that nobody defends can lose its stake.
func (ct *Court) PostHashes(ctx context.Context, start, end [32]byte, steps uint64) (uint64, error) {
	id, err := ct.Count(ctx)
	if err != nil {
		return 0, err
	}
	call := evm.CallData("claim(bytes32,bytes32,uint64)", evm.Bytes32(start), evm.Bytes32(end), number(steps))
	first := id
	defend := func(err error) error {
		return fmt.Errorf("%w; the claim would have number %d or one soon after it: once it is there, defend it with serv court defend -id and that number, or its stake can be lost", err, first)
	}
	err = ct.c.SendValue(ctx, ct.addr, call, ct.stake)
	switch {
	case errors.Is(err, chain.ErrSent):
		return 0, defend(fmt.Errorf("the claim is not known to be posted: %w", err))
	case err != nil:
		return 0, fmt.Errorf("posting the claim: %w", err)
	}
	// Someone else may have posted at the same moment: find ours.
	for ; ; id++ {
		c, err := ct.Claim(ctx, id)
		if err != nil {
			return 0, defend(fmt.Errorf("the claim was posted but not found again: %w", err))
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
// Final, or Rejected when this node was wrong. A read or a move that fails
// is tried again, because a node that stops answering loses its stake; the
// failure goes to Note. Defend ends early only with the context.
func (ct *Court) Defend(ctx context.Context, id uint64, run Trace) (Status, error) {
	last := None
	for {
		status, err := ct.defend(ctx, id, run)
		switch {
		case err != nil:
			ct.note(fmt.Errorf("defending claim %d: %w", id, err))
		case status == Final || status == Rejected:
			return status, nil
		case status == None:
			return None, fmt.Errorf("claim %d does not exist", id)
		default:
			last = status
		}
		if err := ct.wait(ctx); err != nil {
			return last, err
		}
	}
}

// defend makes at most one move.
func (ct *Court) defend(ctx context.Context, id uint64, run Trace) (Status, error) {
	c, err := ct.Claim(ctx, id)
	if err != nil {
		return None, err
	}
	late := uint64(time.Now().Unix()) > c.Deadline
	switch c.Status {
	case Open:
		if late {
			_ = ct.timeout(ctx, id) // refused while the chain's clock is behind ours: tried again
		}
	case Disputed:
		g, err := ct.Game(ctx, id)
		if err != nil {
			return c.Status, err
		}
		switch {
		case g.ClaimerMoves && g.DifferStep-g.AgreeStep == 1:
			err = ct.prove(ctx, id, run, g)
		case g.ClaimerMoves:
			hash := run.At(g.MiddleStep).Hash()
			err = ct.c.Send(ctx, ct.addr, evm.CallData("bisect(uint256,bytes32)", number(id), evm.Bytes32(hash)))
		case late:
			_ = ct.timeout(ctx, id)
		}
		if err != nil && !ct.moved(ctx, id, c, g) {
			return c.Status, err
		}
	}
	return c.Status, nil
}

func (ct *Court) note(err error) {
	if ct.Note != nil {
		ct.Note(err)
	}
}

// What a Watcher reports.
const (
	Challenged = iota + 1 // a wrong claim was challenged with a stake
	Won                   // the chain rejected a claim this watcher challenged
	Lost                  // a claim this watcher challenged stands: the watcher was wrong, or too slow
	WrongFinal            // a wrong claim became final: nobody stopped it in time
	Unchecked             // a claim of more steps than this watcher may run
	Trouble               // a move failed; it is tried again
)

// Event is one thing a Watcher did or saw.
type Event struct {
	ID   uint64
	Kind int
	Err  error // for Trouble
}

// Watcher checks every claim about one program against the machine this
// node ran, and plays the games of all wrong claims at the same time: one
// move a claim on every Tick, so that a slow game cannot hide another claim.
type Watcher struct {
	ct    *Court
	run   Trace
	limit uint64
	next  uint64 // the first claim not looked at yet
	end   uint64 // claims from here on are not looked at

	// wrong holds the wrong claims that are not settled, with what this
	// account did about each.
	wrong map[uint64]int
	// ends holds the hash of this node's machine after a number of steps,
	// so that many claims about one run cost one run.
	ends map[uint64][32]byte
}

// What a watcher did about a wrong claim.
const (
	seen       = iota // nothing yet
	challenged        // this account is, or was, in a game about it
	lost              // the game is over and the claim stands; only watched now
)

// newClaims is the most new claims looked at in one Tick, so that checking
// them cannot make the watcher late in a game.
const newClaims = 8

// Watch makes a watcher for the claims from an id on. It runs the program
// for at most limit steps to check a claim.
func (ct *Court) Watch(run Trace, from, limit uint64) *Watcher {
	return &Watcher{ct: ct, run: run, limit: limit, next: from, end: ^uint64(0), wrong: map[uint64]int{}, ends: map[uint64][32]byte{}}
}

// Tick looks at the claims posted since the last Tick and makes one move in
// every game. An error is a failure to read the chain; calling Tick again is
// the way to go on.
func (w *Watcher) Tick(ctx context.Context) ([]Event, error) {
	count, err := w.ct.Count(ctx)
	if err != nil {
		return nil, err
	}
	var events []Event
	// The games first: a move must not wait for the check of new claims.
	ids := make([]uint64, 0, len(w.wrong))
	for id := range w.wrong {
		ids = append(ids, id)
	}
	slices.Sort(ids)
	for _, id := range ids {
		kind, err := w.move(ctx, id)
		if kind != 0 {
			events = append(events, Event{ID: id, Kind: kind, Err: err})
		} else if err != nil {
			return events, err
		}
	}
	start := w.run.At(0).Hash()
	for looked := 0; w.next < min(count, w.end) && looked < newClaims; w.next++ {
		looked++
		c, err := w.ct.Claim(ctx, w.next)
		if err != nil {
			return events, err
		}
		if c.Start != start || c.Status == Final || c.Status == Rejected {
			continue // another program, or settled before this watcher came
		}
		steps := min(c.Steps, w.limit)
		mine, known := w.ends[steps]
		if !known {
			m := w.run.At(steps)
			if m.Halt == rv.Running && c.Steps > w.limit {
				events = append(events, Event{ID: w.next, Kind: Unchecked})
				continue
			}
			mine = m.Hash()
			if len(w.ends) < 1024 {
				w.ends[steps] = mine
			}
		}
		if mine != c.End {
			w.wrong[w.next] = seen
		}
	}
	return events, nil
}

// move makes at most one move for a wrong claim.
func (w *Watcher) move(ctx context.Context, id uint64) (kind int, err error) {
	ct := w.ct
	c, err := ct.Claim(ctx, id)
	if err != nil {
		return 0, err
	}
	late := uint64(time.Now().Unix()) > c.Deadline
	switch c.Status {
	case Final:
		delete(w.wrong, id)
		return WrongFinal, nil
	case Rejected:
		state := w.wrong[id]
		delete(w.wrong, id)
		if state == challenged {
			return Won, nil
		}
	case Open:
		switch w.wrong[id] {
		case lost: // another watcher may still stop it
			return 0, nil
		case challenged: // this watcher's game is over and the claim stands
			w.wrong[id] = lost
			return Lost, nil
		}
		call := evm.CallData("challenge(uint256)", number(id))
		if err := ct.c.SendValue(ctx, ct.addr, call, ct.stake); err != nil {
			return Trouble, fmt.Errorf("challenging claim %d: %w", id, err) // someone may have been first: looked at again
		}
		w.wrong[id] = challenged
		return Challenged, nil
	case Disputed:
		g, err := ct.Game(ctx, id)
		if err != nil {
			return 0, err
		}
		if g.Challenger != ct.c.Address() {
			if w.wrong[id] == challenged { // this watcher's game is over and another began
				w.wrong[id] = lost
				return Lost, nil
			}
			if late { // end a game that stalls, so that the claim can be challenged
				_ = ct.timeout(ctx, id)
			}
			return 0, nil
		}
		w.wrong[id] = challenged // also after a restart of this watcher
		switch {
		case !g.ClaimerMoves:
			flag := []byte{0}
			if g.MiddleHash == w.run.At(g.MiddleStep).Hash() {
				flag[0] = 1
			}
			err = ct.c.Send(ctx, ct.addr, evm.CallData("answer(uint256,bool)", number(id), evm.Word(flag)))
			if err != nil && !ct.moved(ctx, id, c, g) {
				return Trouble, fmt.Errorf("answering in the game of claim %d: %w", id, err)
			}
		case late: // the claimer did not move in time
			_ = ct.timeout(ctx, id)
		case g.DifferStep-g.AgreeStep == 1:
			_ = ct.prove(ctx, id, w.run, g) // anyone may ask for the judgment; refused when this watcher is the one that is wrong
		}
	}
	return 0, nil
}

// Check watches one claim to its end: a right claim, and a claim about
// another program, are left alone; a wrong claim is challenged and the game
// is played. It reports whether it challenged, and the status of the claim
// when it stopped.
func (ct *Court) Check(ctx context.Context, id uint64, run Trace, limit uint64) (didChallenge bool, status Status, err error) {
	w := ct.Watch(run, id, limit)
	w.end = id + 1
	for {
		events, err := w.Tick(ctx)
		if err != nil {
			return didChallenge, None, err
		}
		for _, e := range events {
			switch e.Kind {
			case Challenged:
				didChallenge = true
			case Trouble:
				ct.note(e.Err)
			}
		}
		settled := w.next > id
		for _, state := range w.wrong {
			settled = settled && state == lost
		}
		if settled {
			c, err := ct.Claim(ctx, id)
			return didChallenge, c.Status, err
		}
		if err := ct.wait(ctx); err != nil {
			return didChallenge, None, err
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
