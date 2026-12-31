package evm

import (
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// chainNode is a node of a chain, faked: its newest block has number, the
// block it is asked for has hash, and apps() answers apps (hex).
type chainNode struct {
	id, number, hash, apps string

	mu      sync.Mutex
	blocks  []string // the numbers of the blocks it was asked for
	appsAts []string // the blocks apps() was asked at
}

func (n *chainNode) url(t *testing.T) string {
	return fakeNode(t, func(method string, params []json.RawMessage) any {
		n.mu.Lock()
		defer n.mu.Unlock()
		switch method {
		case "eth_chainId":
			if n.id == "" {
				return "0x1"
			}
			return n.id
		case "eth_blockNumber":
			return n.number
		case "eth_getBlockByNumber":
			n.blocks = append(n.blocks, string(params[0]))
			var number string
			if err := json.Unmarshal(params[0], &number); err != nil {
				return nil
			}
			return map[string]any{"number": number, "hash": n.hash}
		case "eth_call":
			n.appsAts = append(n.appsAts, string(params[1]))
			return n.apps
		}
		return nil
	})
}

// A client that is told other nodes of the chain answers who owns an app,
// and its head, only when all of them say the same at one block: another
// answer of one node, the one read or one asked, is refused.
func TestNodesOfTheChainAgree(t *testing.T) {
	ctx := t.Context()
	app := chain.AppID{7}
	block := "0x" + strings.Repeat("11", 32)
	truth := "0x" + hexWord(addressOf46) + hexWord("3") + strings.Repeat("ab", 32)
	made := "0x" + hexWord("1234") + hexWord("1") + strings.Repeat("cd", 32) // another owner and another log
	honest := func(number string) *chainNode { return &chainNode{number: number, hash: block, apps: truth} }
	open := func(t *testing.T, nodes ...*chainNode) (*Client, error) {
		t.Helper()
		c, err := Dial(ctx, nodes[0].url(t), "", chain.Address{0xc0})
		if err != nil {
			t.Fatal(err)
		}
		var urls []string
		for _, n := range nodes[1:] {
			urls = append(urls, n.url(t))
		}
		return c, c.Agree(ctx, urls...)
	}

	t.Run("they agree", func(t *testing.T) {
		a, b := honest("0x10"), honest("0xf")
		c, err := open(t, a, b)
		if err != nil {
			t.Fatal(err)
		}
		if owner, err := c.Owner(ctx, app); err != nil || owner.String() != "0x"+addressOf46 {
			t.Errorf("owner = %s, %v", owner, err)
		}
		if count, head, err := c.Head(ctx, app); err != nil || count != 3 || head != chain.Hash([]byte(strings.Repeat("\xab", 32))) {
			t.Errorf("head = %d %x, %v", count, head, err)
		}
		for name, n := range map[string]*chainNode{"the node read": a, "the node to agree with": b} {
			n.mu.Lock()
			if len(n.blocks) == 0 || n.blocks[0] != `"0xf"` {
				t.Errorf("%s was asked for blocks %q, want the newest both hold, 0xf", name, n.blocks)
			}
			if want := `{"blockHash":"` + block + `"}`; len(n.appsAts) == 0 || n.appsAts[0] != want {
				t.Errorf("%s was asked about the app at %q, want %s", name, n.appsAts, want)
			}
			n.mu.Unlock()
		}
	})

	for name, nodes := range map[string][]*chainNode{
		"the node read answers otherwise":        {{number: "0x10", hash: block, apps: made}, honest("0x10")},
		"a node to agree with answers otherwise": {honest("0x10"), honest("0x10"), {number: "0x10", hash: block, apps: made}},
		"they hold another block":                {honest("0x10"), {number: "0x10", hash: "0x" + strings.Repeat("22", 32), apps: truth}},
		"a node gives a block no hash":           {honest("0x10"), {number: "0x10", hash: "", apps: truth}},
		"a node far behind the other":            {honest("0x100"), honest("0x1")},
		"a node far ahead of the other":          {honest("0x1"), honest("0x100")},
	} {
		t.Run(name, func(t *testing.T) {
			c, err := open(t, nodes...)
			if err != nil {
				t.Fatal(err)
			}
			if owner, err := c.Owner(ctx, app); err == nil {
				t.Errorf("owner %s taken", owner)
			} else if name != "a node gives a block no hash" && !errors.Is(err, ErrDisagree) {
				t.Errorf("owner: %v, want ErrDisagree", err)
			}
			if count, _, err := c.Head(ctx, app); err == nil {
				t.Errorf("head of %d entries taken", count)
			}
		})
	}

	t.Run("never a block older than one asked about", func(t *testing.T) {
		a, b := honest("0x10"), honest("0x10")
		c, err := open(t, a, b)
		if err != nil {
			t.Fatal(err)
		}
		if _, _, err := c.Head(ctx, app); err != nil {
			t.Fatal(err)
		}
		b.mu.Lock()
		b.number = "0xe" // within MaxBlocksApart of a, but older than block 0x10
		b.mu.Unlock()
		if count, _, err := c.Head(ctx, app); !errors.Is(err, ErrDisagree) {
			t.Errorf("head of %d entries at an older block, %v; want ErrDisagree", count, err)
		}
	})

	t.Run("another chain", func(t *testing.T) {
		if _, err := open(t, honest("0x10"), &chainNode{id: "0x2", number: "0x10", hash: block, apps: truth}); err == nil {
			t.Error("a node of another chain is taken to agree with")
		}
	})
}

// Who may write is asked of every node of the chain, at the block they agree
// on: an account may not when all of them say so.
func TestAllNodesAreAskedWhoMayWrite(t *testing.T) {
	ctx := t.Context()
	hash := "0x" + strings.Repeat("11", 32)
	for _, tc := range []struct {
		first, second string
		may           bool
	}{{"0", "0", false}, {"0", "1", true}, {"1", "0", true}, {"1", "1", true}} {
		a := &chainNode{number: "0x10", hash: hash, apps: "0x" + hexWord(tc.first)}
		b := &chainNode{number: "0xf", hash: hash, apps: "0x" + hexWord(tc.second)}
		c, err := Dial(ctx, a.url(t), "", chain.Address{0xc0})
		if err != nil {
			t.Fatal(err)
		}
		if err := c.Agree(ctx, b.url(t)); err != nil {
			t.Fatal(err)
		}
		if may, err := c.MayWrite(ctx, chain.AppID{7}, chain.Address{1}); err != nil || may != tc.may {
			t.Errorf("the nodes say %s and %s: %v, %v; want %v", tc.first, tc.second, may, err, tc.may)
		}
		a.mu.Lock()
		if want := `{"blockHash":"` + hash + `"}`; len(a.appsAts) != 1 || a.appsAts[0] != want {
			t.Errorf("asked at %q, want %s", a.appsAts, want)
		}
		a.mu.Unlock()
	}
}

// Up to when the rent is paid is asked of every node of the chain, at the
// block they agree on and below the confirmations; they must say the same.
func TestAllNodesAreAskedForTheRent(t *testing.T) {
	ctx := t.Context()
	hash := "0x" + strings.Repeat("11", 32)
	for _, tc := range []struct {
		second string // what the second node says; the first says 5
		agree  bool
	}{{"5", true}, {"6", false}, {"0", false}} {
		a := &chainNode{number: "0x10", hash: hash, apps: "0x" + hexWord("5")}
		b := &chainNode{number: "0xf", hash: hash, apps: "0x" + hexWord(tc.second)}
		c, err := Dial(ctx, a.url(t), "", chain.Address{0xc0})
		if err != nil {
			t.Fatal(err)
		}
		c.SetReading(Reading{Confirmations: 3})
		if err := c.Agree(ctx, b.url(t)); err != nil {
			t.Fatal(err)
		}
		until, err := c.PaidUntil(ctx, chain.Address{0xee}, chain.Address{0xc0}, chain.AppID{7})
		if tc.agree && (err != nil || until != 5) || !tc.agree && !errors.Is(err, ErrDisagree) {
			t.Errorf("the nodes say 5 and %s: %d, %v", tc.second, until, err)
		}
		for _, n := range []*chainNode{a, b} {
			n.mu.Lock()
			if want := `{"blockHash":"` + hash + `"}`; len(n.appsAts) != 1 || n.appsAts[0] != want {
				t.Errorf("asked at %q, want %s", n.appsAts, want)
			}
			if len(n.blocks) != 1 || n.blocks[0] != `"0xc"` {
				t.Errorf("asked for the blocks %q, want 0xc", n.blocks)
			}
			n.mu.Unlock()
		}
	}
}
