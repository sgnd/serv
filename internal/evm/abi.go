package evm

import (
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/chain"
)

// Arg is one argument of a contract call in ABI form: a single word, or a
// tail that is placed after the words and pointed at.
type Arg struct {
	word []byte
	tail []byte
}

func (a Arg) dynamic() bool { return a.word == nil }

// Word is a value of at most 32 bytes, left-padded (numbers, addresses).
func Word(b []byte) Arg {
	w := make([]byte, 32)
	copy(w[32-len(b):], b)
	return Arg{word: w}
}

// Bytes32 is a fixed 32-byte value.
func Bytes32(b [32]byte) Arg { return Arg{word: b[:]} }

// Bytes is a byte string of any length; String is the same on the wire.
func Bytes(b []byte) Arg {
	t := append(word(uint64(len(b))), b...)
	return Arg{tail: append(t, make([]byte, (32-len(b)%32)%32)...)}
}

func String(s string) Arg { return Bytes([]byte(s)) }

// Bytes32Array is bytes32[].
func Bytes32Array(items [][32]byte) Arg {
	t := word(uint64(len(items)))
	for _, it := range items {
		t = append(t, it[:]...)
	}
	return Arg{tail: t}
}

// Array is an array whose items are dynamic, such as string[] or a tuple[]
// of strings.
func Array(items ...Arg) Arg {
	return Arg{tail: append(word(uint64(len(items))), Encode(items...)...)}
}

// Tuple is a struct with at least one dynamic member.
func Tuple(members ...Arg) Arg { return Arg{tail: Encode(members...)} }

// Encode lays out args as the ABI does: one word per argument, then the tails.
func Encode(args ...Arg) []byte {
	head := make([]byte, 0, len(args)*32)
	var tails []byte
	for _, a := range args {
		if a.dynamic() {
			head = append(head, word(uint64(len(args)*32+len(tails)))...)
			tails = append(tails, a.tail...)
		} else {
			head = append(head, a.word...)
		}
	}
	return append(head, tails...)
}

// CallData is the selector of signature followed by the encoded args.
func CallData(signature string, args ...Arg) []byte {
	return append(slices.Clone(selector(signature)), Encode(args...)...)
}

// Data reads ABI data that came from a chain, which is untrusted: every
// offset and length is checked against the data.
type Data []byte

var errShort = errors.New("answer of the contract is shorter than it says")

// Uint reads the word at off as a number that must fit 32 bits; sizes,
// offsets and status codes all do.
func (d Data) Uint(off uint64) (uint64, error) {
	if off > uint64(len(d)) || uint64(len(d))-off < 32 {
		return 0, errShort
	}
	w := d[off : off+32]
	for _, b := range w[:28] {
		if b != 0 {
			return 0, errors.New("answer of the contract holds a number that is too large")
		}
	}
	return uint64(binary.BigEndian.Uint32(w[28:])), nil
}

// BytesAt reads the byte string that starts at off.
func (d Data) BytesAt(off uint64) ([]byte, error) {
	n, err := d.Uint(off)
	if err != nil {
		return nil, err
	}
	if start := off + 32; uint64(len(d))-start < n {
		return nil, errShort
	}
	return d[off+32 : off+32+n], nil
}

// Call runs a read on the contract at to and returns what it answered. It
// costs nothing and changes nothing.
func (c *Client) Call(ctx context.Context, to chain.Address, data []byte) (Data, error) {
	call := map[string]string{"to": to.String(), "data": "0x" + hex.EncodeToString(data)}
	var out string
	if err := c.rpc(ctx, &out, "eth_call", call, "latest"); err != nil {
		return nil, err
	}
	raw, err := hex.DecodeString(strings.TrimPrefix(out, "0x"))
	if err != nil {
		return nil, fmt.Errorf("eth_call: answer is not hex: %w", err)
	}
	return raw, nil
}

// Send signs and sends a transaction to the contract at to and waits until
// the chain has it.
func (c *Client) Send(ctx context.Context, to chain.Address, data []byte) error {
	_, err := c.transact(ctx, &to, data, nil)
	return err
}

// SendValue is Send with coins of the chain attached, in wei.
func (c *Client) SendValue(ctx context.Context, to chain.Address, data []byte, value *big.Int) error {
	_, err := c.transact(ctx, &to, data, value)
	return err
}

// Create puts a contract with this creation code on the chain.
func (c *Client) Create(ctx context.Context, code []byte) (chain.Address, error) {
	r, err := c.transact(ctx, nil, code, nil)
	if err != nil {
		return chain.Address{}, err
	}
	return ParseAddress(r.ContractAddress)
}

// ParseArg turns text into an argument of the Solidity type typ. It knows
// the types a person types on a command line or a page sends.
func ParseArg(typ, text string) (Arg, error) {
	switch typ {
	case "string":
		return String(text), nil
	case "address":
		a, err := ParseAddress(text)
		return Word(a[:]), err
	case "uint256":
		n, ok := new(big.Int).SetString(text, 10)
		if !ok || n.Sign() < 0 || n.BitLen() > 256 {
			return Arg{}, fmt.Errorf("%q is not a uint256", text)
		}
		return Word(n.Bytes()), nil
	case "bool":
		if text != "true" && text != "false" {
			return Arg{}, fmt.Errorf("%q is not true or false", text)
		}
		return Word([]byte{map[string]byte{"true": 1}[text]}), nil
	default:
		return Arg{}, fmt.Errorf("argument type %q is not supported; use string, address, uint256 or bool", typ)
	}
}
