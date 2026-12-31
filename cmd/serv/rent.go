package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"math/big"
	"os"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
)

// hoursOfAMonth is what -months counts with: 30 days.
const hoursOfAMonth = 720

func rentCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 || (args[0] != "deploy" && args[0] != "pay" && args[0] != "status") {
		return errors.New("use: serv rent deploy|pay|status (see serv help)")
	}
	fs := flag.NewFlagSet("serv rent "+args[0], flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", "JSON-RPC address of a node of the chain")
	rentHex := fs.String("rent", "", "pay, status: address of the rent contract")
	logHex := fs.String("contract", "", "pay, status: address of the log contract the app lives in")
	app := fs.String("app", "", "pay, status: app name")
	tokenHex := fs.String("token", "", "deploy: address of the token the rent is paid in")
	floorText := fs.String("floor", "", "deploy: the least rate for an hour, in the smallest unit of the token")
	rateText := fs.String("rate", "", "deploy: the rate for an hour, in the smallest unit of the token")
	hours := fs.Uint64("hours", 0, "pay: hours to pay for")
	months := fs.Uint64("months", 0, "pay: months of 30 days to pay for")
	maxText := fs.String("max", "", "pay: the most to pay, in the smallest unit of the token; empty: whatever the rate is")
	if err := fs.Parse(args[1:]); err != nil {
		return err
	}
	if fs.NArg() != 0 {
		return fmt.Errorf("%q is not understood; everything is given with a flag", fs.Arg(0))
	}
	if *rpc == "" {
		return errors.New("-rpc is required")
	}
	key := os.Getenv("SERV_KEY")
	if key == "" && args[0] != "status" {
		return errors.New("set SERV_KEY to the private key of the account that pays")
	}
	client, err := evm.Dial(ctx, *rpc, key, chain.Address{})
	if err != nil {
		return err
	}

	if args[0] == "deploy" {
		token, err := evm.ParseAddress(*tokenHex)
		floor, okFloor := new(big.Int).SetString(*floorText, 10)
		rate, okRate := new(big.Int).SetString(*rateText, 10)
		if err != nil || !okFloor || !okRate {
			return errors.New("-token, -floor and -rate are required; floor and rate are whole numbers of the smallest unit of the token")
		}
		at, err := client.DeployRent(ctx, token, floor, rate)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: rent contract at %s (token %s, %s an hour, never below %s); keeper %s\n", at, token, rate, floor, client.Address())
		return nil
	}

	rent, err := evm.ParseAddress(*rentHex)
	if err != nil {
		return fmt.Errorf("-rent: %w", err)
	}
	// An app is the log contract it lives in and its name there. Paying for
	// a name in another log would be money for nothing: it is not paid back.
	log, err := evm.ParseAddress(*logHex)
	if err != nil {
		return fmt.Errorf("-contract (the log contract of the app, as serv node prints it): %w", err)
	}
	if *app == "" {
		return errors.New("-app is required: the name of the app the rent is for")
	}
	id := appID(*app)
	if args[0] == "status" {
		until, err := client.PaidUntil(ctx, rent, log, id)
		if err != nil {
			return err
		}
		token, rate, err := client.RentTerms(ctx, rent)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: app %q: %s; %s an hour of token %s\n", *app, paidText(until, time.Now()), rate, token)
		return nil
	}

	if (*hours == 0) == (*months == 0) || *months > evm.MaxRentHours/hoursOfAMonth {
		return fmt.Errorf("give -hours or -months, one of them; at most %d hours", evm.MaxRentHours)
	}
	if *months > 0 {
		*hours = *months * hoursOfAMonth
	}
	var most *big.Int
	if *maxText != "" {
		var ok bool
		if most, ok = new(big.Int).SetString(*maxText, 10); !ok || most.Sign() < 0 {
			return errors.New("-max is a whole number of the smallest unit of the token")
		}
	}
	// Anybody may pay for any app, so the owner is told, not checked: a wrong
	// name shows here, before the money moves.
	reader, err := evm.Dial(ctx, *rpc, "", log)
	if err != nil {
		return err
	}
	who, err := reader.Owner(ctx, id)
	if err != nil || who == (chain.Address{}) {
		return fmt.Errorf("there is no app %q in the log contract %s; nothing was paid", *app, log)
	}
	fmt.Fprintf(stdout, "serv: app %q belongs to %s (log contract %s); paying for it\n", *app, who, log)
	cost, until, err := client.PayRent(ctx, rent, log, id, *hours, most)
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "serv: paid %s for %d hours of app %q: %s\n", cost, *hours, *app, paidText(until, time.Now()))
	return nil
}

// paidText says up to when a rent is paid, as a person reads it.
func paidText(until uint64, now time.Time) string {
	utc := func(second uint64) string { return time.Unix(int64(second), 0).UTC().Format(time.RFC3339) }
	at := utc(until)
	switch stage := node.RentAt(until, uint64(now.Unix())); {
	case stage == node.RentNever:
		return "rent never paid"
	case stage < node.RentGrace:
		return "rent paid until " + at
	case stage == node.RentGrace:
		return "rent ran out at " + at + "; in grace, served until " + utc(node.ServedUntil(until))
	case stage < node.RentReleased:
		return "rent ran out at " + at + "; stopped until it is paid, nodes keep their copy until " + utc(node.KeptUntil(until))
	default:
		return "rent ran out at " + at + "; stopped, nodes let go of their copy at " + utc(node.KeptUntil(until)) + "; paying brings the app back from the chain"
	}
}

// rentFrom reads the address of a rent contract; nobody when it is empty.
func rentFrom(text string) (chain.Address, error) {
	if text == "" {
		return chain.Address{}, nil
	}
	a, err := evm.ParseAddress(text)
	if err != nil {
		return a, fmt.Errorf("the address of the rent contract: %w", err)
	}
	return a, nil
}

// checkRent says why the rent of app cannot be read from the contract rentHex.
func checkRent(ctx context.Context, client *evm.Client, rentHex, app string) error {
	rent, err := rentFrom(rentHex)
	if err != nil {
		return err
	}
	_, err = client.PaidUntil(ctx, rent, client.Contract(), appID(app))
	return err
}

// askRent makes n serve its app only while its rent at the contract rentHex
// is paid, and in the grace after that.
func askRent(ctx context.Context, n *node.Node, client *evm.Client, rentHex, app string, stdout io.Writer) error {
	rent, err := rentFrom(rentHex)
	if err != nil {
		return err
	}
	id := appID(app)
	log := client.Contract()
	if err := n.SetRent(ctx, func(ctx context.Context) (uint64, error) { return client.PaidUntil(ctx, rent, log, id) }); err != nil {
		return err
	}
	until, _ := n.Paid()
	fmt.Fprintf(stdout, "serv: app %q: %s (rent contract %s)\n", app, paidText(until, time.Now()), rent)
	return nil
}
