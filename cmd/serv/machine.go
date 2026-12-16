package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/court"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/rv"
)

// programBase is where a program file is placed in the machine's memory.
const programBase = 0x1000

// machineFlags are the flags of the commands that run a program.
type machineFlags struct {
	fs    *flag.FlagSet
	input *string
	limit *uint64
}

func newMachineFlags(name string, stderr io.Writer) machineFlags {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return machineFlags{
		fs:    fs,
		input: fs.String("input", "", "file whose content is the input of the program"),
		limit: fs.Uint64("limit", 1_000_000_000, "most steps the program may take"),
	}
}

// program reads the program file named after the flags and its input.
func (f machineFlags) program() (court.Run, error) {
	if f.fs.NArg() != 1 {
		return nil, errors.New("name one program file: machine code for RV64IM, placed at address 0x1000")
	}
	code, err := os.ReadFile(f.fs.Arg(0))
	if err != nil {
		return nil, err
	}
	var input []byte
	if *f.input != "" {
		if input, err = os.ReadFile(*f.input); err != nil {
			return nil, err
		}
	}
	probe := &rv.Machine{}
	if !probe.Load(programBase, code) || !probe.SetInput(input) {
		return nil, fmt.Errorf("the program or its input is too large (input: at most %d bytes)", rv.MaxIO)
	}
	return func() *rv.Machine {
		m := &rv.Machine{PC: programBase}
		m.Load(programBase, code) // fits: checked above
		m.SetInput(input)
		return m
	}, nil
}

func describe(stdout io.Writer, m *rv.Machine) {
	hash := m.Hash()
	fmt.Fprintf(stdout, "steps: %d\nhash:  %s\n", m.Cycles, hex.EncodeToString(hash[:]))
	switch m.Halt {
	case rv.Running:
		fmt.Fprintln(stdout, "state: still running (the step limit was reached)")
	case rv.Exited:
		fmt.Fprintf(stdout, "state: exited with code %d\n", m.Exit)
		if out, ok := m.Output(); ok {
			fmt.Fprintf(stdout, "output (%d bytes): %q\n", len(out), out)
		} else {
			fmt.Fprintln(stdout, "output: the program named memory it does not have")
		}
	default:
		fmt.Fprintf(stdout, "state: halted with fault %d at address %#x\n", m.Halt, m.PC)
	}
}

// runMachine runs a program in serv's machine on this computer. Every
// computer prints the same steps and the same hash.
func runMachine(args []string, stdout, stderr io.Writer) error {
	f := newMachineFlags("serv run", stderr)
	if err := f.fs.Parse(args); err != nil {
		return err
	}
	run, err := f.program()
	if err != nil {
		return err
	}
	describe(stdout, run.At(*f.limit))
	return nil
}

// courtCommand posts the result of a program to a court, or watches the
// results other nodes post.
func courtCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) > 0 && args[0] == "deploy" {
		return courtDeploy(ctx, args[1:], stdout, stderr)
	}
	if len(args) == 0 || (args[0] != "post" && args[0] != "watch") {
		return errors.New("use: serv court deploy|post|watch (see serv help)")
	}
	f := newMachineFlags("serv court "+args[0], stderr)
	rpc := f.fs.String("rpc", "", "JSON-RPC address of a node of the chain")
	courtHex := f.fs.String("court", "", "address of the court contract")
	from := f.fs.Uint64("from", 0, "watch: the first claim to check")
	if err := f.fs.Parse(args[1:]); err != nil {
		return err
	}
	if *rpc == "" || *courtHex == "" {
		return errors.New("-rpc and -court are required")
	}
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return errors.New("set SERV_KEY to the private key of the account that puts up the stake")
	}
	run, err := f.program()
	if err != nil {
		return err
	}
	addr, err := evm.ParseAddress(*courtHex)
	if err != nil {
		return err
	}
	client, err := evm.Dial(ctx, *rpc, key, chain.Address{})
	if err != nil {
		return err
	}
	ct, err := court.New(ctx, client, addr)
	if err != nil {
		return err
	}
	if args[0] == "post" {
		id, end, err := ct.Post(ctx, run, *f.limit)
		if err != nil {
			return err
		}
		describe(stdout, end)
		fmt.Fprintf(stdout, "serv: posted as claim %d with a stake; answering challenges until it is final (Ctrl-C stops)\n", id)
		status, err := ct.Defend(ctx, id, run)
		if errors.Is(err, context.Canceled) {
			return nil
		}
		if err != nil {
			return err
		}
		if status == court.Rejected {
			return fmt.Errorf("claim %d was rejected: the chain judged a step of this node wrong, and the stake is lost", id)
		}
		fmt.Fprintf(stdout, "serv: claim %d is final\n", id)
		return ct.Withdraw(ctx)
	}
	fmt.Fprintf(stdout, "serv: watching claims from %d on; a wrong result of this program is challenged (Ctrl-C stops)\n", *from)
	for id := *from; ; {
		count, err := ct.Count(ctx)
		if err != nil {
			return err
		}
		for ; id < count; id++ {
			challenged, status, err := ct.Check(ctx, id, run)
			switch {
			case err != nil:
				return err
			case challenged && status == court.Rejected:
				fmt.Fprintf(stdout, "serv: claim %d was wrong; the chain rejected it and its stake is ours\n", id)
				if err := ct.Withdraw(ctx); err != nil {
					return err
				}
			case challenged:
				fmt.Fprintf(stdout, "serv: claim %d was challenged and stands: this node was wrong and lost its stake\n", id)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(ct.Poll):
		}
	}
}

// courtDeploy puts a new court, with its judge, on a chain.
func courtDeploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv court deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", "JSON-RPC address of a node of the chain")
	stakeText := fs.String("stake", "", "what each side of a dispute puts up, in wei")
	window := fs.Uint64("window", 3600, "seconds each side has for a move, and a claim stays open to challenge")
	if err := fs.Parse(args); err != nil {
		return err
	}
	stake, ok := new(big.Int).SetString(*stakeText, 10)
	if *rpc == "" || !ok || stake.Sign() <= 0 || *window == 0 {
		return errors.New("-rpc, a positive -stake in wei and a positive -window are required")
	}
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return errors.New("set SERV_KEY to the private key of the account that pays for the deployment")
	}
	client, err := evm.Dial(ctx, *rpc, key, chain.Address{})
	if err != nil {
		return err
	}
	ct, err := court.Deploy(ctx, client, stake, *window)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "serv: court at %s (stake %s wei, window %d seconds); it has no owner and these rules cannot change\n", ct.Address(), stake, *window)
	return nil
}
