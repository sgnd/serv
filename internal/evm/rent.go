package evm

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"strings"

	"github.com/sgnd/serv/internal/chain"
)

// servRentHex is the creation code of ServRent, built by `forge build`.
// TestRentBytecodeMatchesTheBuild fails when it is older than the contract.
//
//go:embed servrent.hex
var servRentHex string

// MaxRentHours is the most hours one payment buys (ServRent.MAX_HOURS).
const MaxRentHours = 87_600

// amount is a number of the smallest unit of a token as an argument.
func amount(n *big.Int) (Arg, error) {
	if n == nil || n.Sign() < 0 || n.BitLen() > 256 {
		return Arg{}, errors.New("an amount is a number from 0 that fits 256 bits")
	}
	return Word(n.Bytes()), nil
}

// Big reads the word at off as a number of any size.
func (d Data) Big(off uint64) (*big.Int, error) {
	if off > uint64(len(d)) || uint64(len(d))-off < 32 {
		return nil, errShort
	}
	return new(big.Int).SetBytes(d[off : off+32]), nil
}

// DeployRent puts a new ServRent on the chain: rent is paid in token, at
// rate for an hour, and the rate can never be set below floor. Both are in
// the smallest unit of the token. The client's account becomes the keeper.
func (c *Client) DeployRent(ctx context.Context, token chain.Address, floor, rate *big.Int) (chain.Address, error) {
	code, err := hex.DecodeString(strings.TrimSpace(servRentHex))
	if err != nil {
		return chain.Address{}, fmt.Errorf("embedded bytecode: %w", err)
	}
	f, err := amount(floor)
	if err != nil {
		return chain.Address{}, err
	}
	r, err := amount(rate)
	if err != nil {
		return chain.Address{}, err
	}
	if floor.Sign() == 0 || rate.Cmp(floor) < 0 {
		return chain.Address{}, errors.New("the floor is above 0 and the rate is not below the floor")
	}
	addr, err := c.Create(ctx, append(code, Encode(Word(token[:]), f, r)...))
	if err != nil {
		return chain.Address{}, fmt.Errorf("deploying ServRent (is there a token at %s?): %w", token, err)
	}
	return addr, nil
}

// PaidUntil is the second up to which the rent of app in the log contract
// log is paid; 0 when nobody ever paid for it. The same app id in another
// log is another app. It is asked as Owner is: at the same block, and all the
// nodes to agree with must say the same (see Agree and Reading).
func (c *Client) PaidUntil(ctx context.Context, rent, log chain.Address, app chain.AppID) (uint64, error) {
	tag, _, err := c.askedAt(ctx, false)
	if err != nil {
		return 0, fmt.Errorf("reading the rent: %w", err)
	}
	var out Data
	for i, n := range c.nodes() {
		raw, err := c.callAt(ctx, n, rent, CallData("paidUntil(address,bytes32)", Word(log[:]), Bytes32(app)), tag)
		if err != nil {
			return 0, fmt.Errorf("reading the rent: %w", err)
		}
		if i > 0 && !bytes.Equal(raw, out) {
			return 0, fmt.Errorf("reading the rent: %w: on up to when it is paid", ErrDisagree)
		}
		out = raw
	}
	n, err := out.Big(0)
	if err != nil || len(out) != 32 || !n.IsUint64() {
		return 0, fmt.Errorf("reading the rent: no rent contract at %s", rent)
	}
	return n.Uint64(), nil
}

// RentTerms are the token and the rate for an hour of the rent contract.
func (c *Client) RentTerms(ctx context.Context, rent chain.Address) (token chain.Address, rate *big.Int, err error) {
	out, err := c.Call(ctx, rent, CallData("token()"))
	if err == nil && len(out) != 32 {
		err = fmt.Errorf("no rent contract at %s", rent)
	}
	if err != nil {
		return token, nil, fmt.Errorf("reading the token of the rent: %w", err)
	}
	copy(token[:], out[12:32])
	if out, err = c.Call(ctx, rent, CallData("rate()")); err != nil {
		return token, nil, fmt.Errorf("reading the rate of the rent: %w", err)
	}
	if rate, err = out.Big(0); err != nil {
		return token, nil, fmt.Errorf("reading the rate of the rent: %w", err)
	}
	return token, rate, nil
}

// PayRent pays for hours more hours of app in log from the client's account,
// at the rate the contract has now and at no more than max (nil: whatever
// the rate is). It lets the contract take exactly the cost from the
// account, then pays. It returns the cost and the second the rent is then
// paid until. Nothing is sent when the account does not hold the cost.
func (c *Client) PayRent(ctx context.Context, rent, log chain.Address, app chain.AppID, hours uint64, max *big.Int) (cost *big.Int, until uint64, err error) {
	if hours == 0 || hours > MaxRentHours {
		return nil, 0, fmt.Errorf("hours are 1 to %d", MaxRentHours)
	}
	token, rate, err := c.RentTerms(ctx, rent)
	if err != nil {
		return nil, 0, err
	}
	cost = new(big.Int).Mul(rate, new(big.Int).SetUint64(hours))
	if max != nil && cost.Cmp(max) > 0 {
		return cost, 0, fmt.Errorf("%d hours cost %s, more than the %s allowed; nothing was paid", hours, cost, max)
	}
	arg, err := amount(cost)
	if err != nil {
		return nil, 0, err
	}
	held, err := c.tokenNumber(ctx, token, CallData("balanceOf(address)", Word(c.from[:])))
	if err != nil {
		return cost, 0, err
	}
	if held.Cmp(cost) < 0 {
		return cost, 0, fmt.Errorf("%d hours cost %s of token %s and account %s holds %s; nothing was paid", hours, cost, token, c.from, held)
	}
	// Some tokens refuse a new allowance over one that is not 0, so one left
	// by a payment that failed is taken back first.
	allowed, err := c.tokenNumber(ctx, token, CallData("allowance(address,address)", Word(c.from[:]), Word(rent[:])))
	if err != nil {
		return cost, 0, err
	}
	approve := func(n Arg) error { return c.Send(ctx, token, CallData("approve(address,uint256)", Word(rent[:]), n)) }
	if allowed.Sign() != 0 && allowed.Cmp(cost) != 0 {
		if err := approve(Word(nil)); err != nil {
			return cost, 0, fmt.Errorf("taking back what the rent contract was allowed before: %w", err)
		}
	}
	if allowed.Cmp(cost) != 0 {
		if err := approve(arg); err != nil {
			return cost, 0, fmt.Errorf("allowing the rent contract to take %s of the token: %w", cost, err)
		}
	}
	err = c.Send(ctx, rent, CallData("pay(address,bytes32,uint64,uint256)", Word(log[:]), Bytes32(app), Word(word(hours)), arg))
	switch {
	case errors.Is(err, chain.ErrSent):
		return cost, 0, fmt.Errorf("the payment of the rent is not known to have arrived; serv rent status says up to when the rent is paid: %w", err)
	case err != nil:
		return cost, 0, fmt.Errorf("paying the rent (the rate may have changed; try again): %w", err)
	}
	if until, err = c.PaidUntil(ctx, rent, log, app); err != nil {
		return cost, 0, fmt.Errorf("the rent was paid; up to when is not known: %w", err)
	}
	return cost, until, nil
}

// tokenNumber reads one number from the token.
func (c *Client) tokenNumber(ctx context.Context, token chain.Address, call []byte) (*big.Int, error) {
	out, err := c.Call(ctx, token, call)
	if err == nil && len(out) != 32 {
		err = fmt.Errorf("no token at %s", token)
	}
	if err != nil {
		return nil, fmt.Errorf("reading the token: %w", err)
	}
	return out.Big(0)
}
