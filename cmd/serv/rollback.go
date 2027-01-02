package main

import (
	"context"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/wasm"
)

// rollback brings back the code an app ran before. Without -to it only says
// which code that is and what it costs: a run that writes names the code it
// means, so that the same command given twice does not bring the newer back.
func rollback(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv rollback", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", rpcHelp)
	contractHex := fs.String("contract", "", "address of the log contract the app lives in")
	name := fs.String("app", "", "app name")
	toHex := fs.String("to", "", "hash of the code to bring back, as serv rollback without it prints; empty: write nothing, and say what would be done")
	check := fs.String("check", "", "path the code has to answer with a status from 200 to 399, on a copy of the data, before it is brought back; empty: it only has to start")
	ownerHex := fs.String("owner", "", "the account the app belongs to, when it is not this one; empty: this one")
	reading := readingFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := noneEmpty(fs); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%q is not understood; everything is given with a flag", fs.Arg(0))
	}
	if *rpc == "" || *contractHex == "" || *name == "" {
		return errors.New("-rpc, -contract and -app are required")
	}
	var to [32]byte
	if *toHex != "" {
		raw, err := hex.DecodeString(*toHex)
		if err != nil || len(raw) != len(to) {
			return errors.New("-to is the hash of the code to bring back: 64 hex digits, as serv rollback without -to prints it")
		}
		to = [32]byte(raw)
	}
	if err := node.CheckPath(*check); err != nil {
		return fmt.Errorf("-check: %w", err)
	}
	must, err := ownerFrom(*ownerHex)
	if err != nil {
		return fmt.Errorf("-owner: %w", err)
	}
	client, err := dialEVM(ctx, *rpc, *contractHex, *reading, stdout)
	if err != nil {
		return err
	}
	if must == (chain.Address{}) {
		must = client.Address()
	}
	id, where := appID(*name), whereOf(client)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return err
	}
	if owner == (chain.Address{}) { // openApp would create it
		return fmt.Errorf("there is no app %q on %s", *name, where)
	}
	if err := belongs(*name, owner, client.Address(), must); err != nil {
		return err
	}
	if err := client.Settle(ctx); err != nil { // an earlier run may have brought it back
		return fmt.Errorf("waiting for what this account sent before: %w", err)
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	n, _, err := openApp(ctx, client, *name, runner(rt), nil, must, false, stdout)
	if err != nil {
		return err
	}
	now, ok := n.AppHash()
	if !ok {
		return fmt.Errorf("app %q has no code on %s", *name, where)
	}
	if *toHex != "" && now == to {
		fmt.Fprintf(stdout, "serv: app %q runs the code of hash %x already; nothing was written\n", *name, to)
		return nil
	}
	before, size, ok := n.Before()
	if !ok {
		return fmt.Errorf("app %q ran no other code before the one of hash %x: there is nothing to go back to", *name, now)
	}
	cost, err := client.AppendCost(ctx, id, sealedEntry)
	if err != nil {
		return fmt.Errorf("asking what an entry costs: %w", err)
	}
	cost.Mul(cost, big.NewInt(node.RollbackEntries))
	fmt.Fprintf(stdout, "serv: app %q on %s runs the code of hash %x; before it ran that of hash %x, %d bytes\n", *name, where, now, before, size)
	fmt.Fprintf(stdout, "serv: to bring that back costs %d entries in the log, at most %s wei for gas at the price of now, and what the chain takes for data beside the gas, if it does, paid by %s; the code is not written again\n", node.RollbackEntries, cost, client.Address())
	fmt.Fprintln(stdout, "serv: every node of the app has to run a serv that knows serv rollback first: an older one fails every request until the next deploy, and after that answers from other data than the other nodes, without a word")
	fmt.Fprintln(stdout, "serv: only the code goes back. What the newer code wrote stays as it is: stored values, files, the database, and what a migration step changed; so does the site. What the program held in memory is lost, as at every deploy")
	if *toHex == "" {
		fmt.Fprintf(stdout, "serv: nothing was written. To do it, run the same command with -to %x\n", before)
		return nil
	}
	if err := n.Rollback(ctx, to, *check); err != nil {
		if errors.Is(err, chain.ErrSent) {
			return fmt.Errorf("%w. For a rollback, run the same command again: it waits for what was sent, and writes only what is missing", err)
		}
		return fmt.Errorf("%s: %w", *name, err)
	}
	fmt.Fprintf(stdout, "serv: app %q runs the code of hash %x again, %d entries. The newer code comes back with -to %x, or with the next deploy of it, by serv up too\n", *name, to, n.Status().Applied, now)
	return nil
}

// sealedEntry is the size of the smallest entry of a private app. Those of a
// rollback fit it, and are smaller in a public one.
const sealedEntry = 305
