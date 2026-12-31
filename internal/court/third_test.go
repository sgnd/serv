package court

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/rv"
)

// ether is what each side of a dispute puts up in these tests.
var ether = new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)

// testChain is the address of the development chain; without one the test is
// skipped (see TestNodesSettleByThemselves for how to start one).
func testChain(t *testing.T) string {
	t.Helper()
	rpc := os.Getenv("SERV_TEST_RPC")
	if rpc == "" {
		t.Skip("SERV_TEST_RPC is not set")
	}
	return rpc
}

func dialAs(ctx context.Context, t *testing.T, rpc, key string) *evm.Client {
	t.Helper()
	c, err := evm.Dial(ctx, rpc, key, chain.Address{})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

// courtAt is the court at addr, used with the account of c.
func courtAt(ctx context.Context, t *testing.T, c *evm.Client, addr chain.Address) *Court {
	t.Helper()
	ct, err := New(ctx, c, addr)
	if err != nil {
		t.Fatal(err)
	}
	ct.Poll = 50 * time.Millisecond
	return ct
}

// owes checks how many stakes the court holds for the account of ct.
func owes(ctx context.Context, t *testing.T, ct *Court, who string, stakes int64) {
	t.Helper()
	got, err := ct.Owed(ctx, ct.c.Address())
	if err != nil {
		t.Fatal(err)
	}
	if want := new(big.Int).Mul(ether, big.NewInt(stakes)); got.Cmp(want) != 0 {
		t.Errorf("the court owes %s %s wei, want %s", who, got, want)
	}
}

// Somebody else disputed a wrong claim before the watcher saw it. The watcher
// leaves that game alone and keeps its stake. When the claim comes out of the
// game alive, because the other lost on purpose, the watcher challenges it
// and wins; when the other wins, there is nothing left for it to do.
func TestAThirdPartyDisputedFirst(t *testing.T) {
	rpc := testChain(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Minute)
	defer cancel()
	nodeClient := dialAs(ctx, t, rpc, nodeKey)
	var secret [32]byte
	_, _ = rand.Read(secret[:]) // it never fails
	thirdClient := dialAs(ctx, t, rpc, hex.EncodeToString(secret[:]))
	if err := nodeClient.SendValue(ctx, thirdClient.Address(), nil, new(big.Int).Mul(ether, big.NewInt(10))); err != nil {
		t.Fatal(err)
	}

	program := sum(40)
	const steps = 124
	if end := program.At(steps + 1); end.Halt != rv.Exited || end.Cycles != steps {
		t.Fatalf("the program took %d steps and halted with %d, want %d and an exit", end.Cycles, end.Halt, steps)
	}
	liar := cheat{run: program, at: 61}

	for _, c := range []struct {
		name       string
		onPurpose  bool // the third party agrees with all the liar says
		challenges bool // whether the watcher has to challenge
		watcherOwed,
		thirdOwed int64 // stakes, in the end
	}{
		{"and loses on purpose", true, true, 2, 0},
		{"and wins", false, false, 0, 2},
	} {
		t.Run(c.name, func(t *testing.T) {
			deployed, err := Deploy(ctx, nodeClient, ether, 3600)
			if err != nil {
				t.Fatal(err)
			}
			node := courtAt(ctx, t, nodeClient, deployed.Address())
			third := courtAt(ctx, t, thirdClient, deployed.Address())
			watcher := courtAt(ctx, t, dialAs(ctx, t, rpc, watcherKey), deployed.Address())
			id, err := node.PostHashes(ctx, program().Hash(), liar.At(steps).Hash(), steps)
			if err != nil {
				t.Fatal(err)
			}
			if err := third.c.SendValue(ctx, third.addr, evm.CallData("challenge(uint256)", number(id)), ether); err != nil {
				t.Fatal(err)
			}

			// thirdMoves makes at most one move of the third party.
			honest := third.Watch(program, id, 10_000)
			thirdMoves := func() error {
				if !c.onPurpose {
					_, err := honest.Tick(ctx)
					return err
				}
				g, err := third.Game(ctx, id)
				if err != nil || g.ClaimerMoves || g.Challenger != third.c.Address() {
					return err
				}
				return third.c.Send(ctx, third.addr, evm.CallData("answer(uint256,bool)", number(id), evm.Word([]byte{1})))
			}

			w := watcher.Watch(program, id, 10_000)
			challenged, won := false, false
			for !won {
				if err := ctx.Err(); err != nil {
					t.Fatal(err)
				}
				before, err := watcher.Claim(ctx, id)
				if err != nil {
					t.Fatal(err)
				}
				if before.Status == Rejected && !challenged {
					break // the third party won
				}
				events, err := w.Tick(ctx)
				if err != nil {
					t.Fatal(err)
				}
				for _, e := range events {
					switch {
					case e.Kind == Challenged && before.Status == Open && !challenged:
						challenged = true
					case e.Kind == Won && challenged:
						won = true
					default:
						t.Fatalf("event %d (%v) while the claim had status %d", e.Kind, e.Err, before.Status)
					}
				}
				if won {
					break
				}
				if _, err := node.defend(ctx, id, liar); err != nil {
					t.Fatal(err)
				}
				if !challenged {
					if err := thirdMoves(); err != nil {
						t.Fatal(err)
					}
				}
			}

			if challenged != c.challenges {
				t.Errorf("the watcher challenged: %v, want %v", challenged, c.challenges)
			}
			if events, err := w.Tick(ctx); err != nil || len(events) != 0 || len(w.wrong) != 0 {
				t.Errorf("after the end the watcher has %d events and %d claims left, %v", len(events), len(w.wrong), err)
			}
			if last, err := watcher.Claim(ctx, id); err != nil || last.Status != Rejected {
				t.Errorf("the wrong claim has status %d, want rejected; %v", last.Status, err)
			}
			owes(ctx, t, watcher, "the watcher", c.watcherOwed)
			owes(ctx, t, third, "the third party", c.thirdOwed)
		})
	}
}

// flaky stands before a node of the chain and loses calls: as many of each
// method as lose says. A lost receipt is that of a move that was made.
type flaky struct {
	mu   sync.Mutex
	lose map[string]int
}

func (f *flaky) set(lose map[string]int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.lose = lose
}

// left is how many calls are still to be lost.
func (f *flaky) left() (n int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, k := range f.lose {
		n += k
	}
	return n
}

func (f *flaky) loses(method string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.lose[method] == 0 {
		return false
	}
	f.lose[method]--
	return true
}

// before gives the address to use in place of rpc.
func (f *flaky) before(t *testing.T, rpc string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		var call struct {
			Method string `json:"method"`
		}
		if err != nil || json.Unmarshal(body, &call) != nil {
			http.Error(w, "no call", http.StatusBadRequest)
			return
		}
		if f.loses(call.Method) {
			http.Error(w, "lost by this test", http.StatusServiceUnavailable)
			return
		}
		resp, err := http.Post(rpc, "application/json", bytes.NewReader(body))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close() //nolint:errcheck // read only
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// A node that stops answering loses its stake. So a call that fails while it
// defends a right claim, a read or a move, is told and tried again, and the
// node wins the game all the same.
func TestDefendTriesAgain(t *testing.T) {
	rpc := testChain(t)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	var bad flaky
	nodeClient := dialAs(ctx, t, bad.before(t, rpc), nodeKey)
	deployed, err := Deploy(ctx, nodeClient, ether, 3600)
	if err != nil {
		t.Fatal(err)
	}
	node := courtAt(ctx, t, nodeClient, deployed.Address())
	watcher := courtAt(ctx, t, dialAs(ctx, t, rpc, watcherKey), deployed.Address())
	var notes []string // written by Defend, and read when it is over
	node.Note = func(err error) { notes = append(notes, err.Error()) }
	program := sum(40)
	id, _, err := node.Post(ctx, program, 10_000)
	if err != nil {
		t.Fatal(err)
	}

	bad.set(map[string]int{"eth_call": 2, "eth_sendRawTransaction": 2, "eth_getTransactionReceipt": 1})
	defending, stop := context.WithCancel(ctx)
	defer stop()
	ended := make(chan error, 1)
	go func() {
		_, err := node.Defend(defending, id, program)
		ended <- err
	}()
	// Here the watcher is the one that is wrong: Check ends when it has lost.
	challenged, status, err := watcher.Check(ctx, id, cheat{run: program, at: 30}, 100_000)
	stop()
	if err := <-ended; !errors.Is(err, context.Canceled) {
		t.Errorf("Defend ended before it was told to: %v", err)
	}
	if err != nil || !challenged || status != Open {
		t.Errorf("challenged %v, claim status %d, %v; want a claim that is open again", challenged, status, err)
	}
	if n := bad.left(); n != 0 {
		t.Errorf("%d calls that were to be lost were never made", n)
	}
	told := strings.Join(notes, "\n")
	for _, method := range []string{"eth_call", "eth_sendRawTransaction"} {
		if got := strings.Count(told, method+": answer is not JSON (HTTP 503)"); got != 2 {
			t.Errorf("Note was told of %d lost calls of %s, want 2:\n%s", got, method, told)
		}
	}
	owes(ctx, t, node, "the node", 1)
	owes(ctx, t, watcher, "the watcher", 0)
}
