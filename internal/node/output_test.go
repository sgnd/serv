package node

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// talking is an app that prints the payload of each request.
type talking struct{}

func (talking) Run(_ [32]byte, _ []byte, req state.Request, store state.Store) ([]byte, error) {
	if say := state.PrintsTo(store); say != nil {
		say(true, req.Payload)
	}
	return []byte("200 text/plain\nok"), nil
}

// talks is a node whose app prints, and that keeps most bytes of it.
func talks(t *testing.T, c chain.Chain, most int) *Node {
	t.Helper()
	n := New(c, app, chain.Address{1}, talking{})
	n.KeepOutput(most)
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	return n
}

// deploys makes some code the app, without a trial of it.
func deploys(t *testing.T, n *Node) {
	t.Helper()
	for _, e := range state.EncodeApp([]byte("code")) {
		if _, err := n.Write(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
}

func calls(t *testing.T, n *Node, payloads ...string) {
	t.Helper()
	for _, p := range payloads {
		if _, err := n.Write(t.Context(), state.EncodeCall([]byte(p), nil)); err != nil {
			t.Fatal(err)
		}
	}
}

// logsOf is what the services of n answer for the query.
func logsOf(t *testing.T, n *Node, query string) Output {
	t.Helper()
	code, body := ask(n.Services(), http.MethodGet, "/_serv/logs"+query, "")
	var out Output
	if err := json.Unmarshal([]byte(body), &out); code != http.StatusOK || err != nil {
		t.Fatalf("logs%s: %d %q, %v", query, code, body, err)
	}
	return out
}

// said is the lines of out in short: number, entry or question, text.
func said(out Output) []string {
	var lines []string
	for _, l := range out.Lines {
		what := l.Run
		if l.Entry != nil {
			what = fmt.Sprintf("entry %d", *l.Entry)
		}
		lines = append(lines, fmt.Sprintf("%d %s %s", l.Number, what, l.Text))
	}
	return lines
}

// What an app prints may be about its visitors. Only the local address of the
// services gives it out: never the address for visitors, never a host of many
// apps, and not to a page of another site.
func TestVisitorsDoNotReadWhatAnAppPrints(t *testing.T) {
	n := talks(t, &chain.Mem{}, 1<<20)
	deploys(t, n)
	calls(t, n, "inside")
	if got := said(logsOf(t, n, "")); !slices.Equal(got, []string{"1 entry 2 inside"}) {
		t.Fatalf("the owner reads %q", got)
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	h := &Host{Follow: time.Hour, Open: func(context.Context, App) (*Node, func(), error) { return n, func() {}, nil }}
	h.Set(ctx, apps("a"))
	until(t, "a serves", func() bool { return h.Apps()["a"] })
	for _, path := range []string{"/_serv/logs", "/_serv/logs?lines=1", "/_serv/logs/", "//_serv/logs", "/x/../_serv/logs"} {
		if code, body := ask(n.Handler(), http.MethodGet, path, ""); code == http.StatusOK && !strings.HasSuffix(body, "ok") || strings.Contains(body, "inside") {
			t.Errorf("a visitor asks for %s: %d %q", path, code, body)
		}
		if code, body := askHost(h, "a.localhost", path); code == http.StatusOK && !strings.HasSuffix(body, "ok") || strings.Contains(body, "inside") {
			t.Errorf("a visitor of a host asks for %s: %d %q", path, code, body)
		}
	}
	if code, _ := ask(n.Handler(), http.MethodGet, "/_serv/logs", ""); code != http.StatusNotFound {
		t.Errorf("a visitor asks for the logs: %d", code)
	}
	r := httptest.NewRequest(http.MethodGet, "/_serv/logs", nil)
	r.Header.Set("Sec-Fetch-Site", "cross-site")
	w := httptest.NewRecorder()
	if n.Services().ServeHTTP(w, r); w.Code != http.StatusForbidden || strings.Contains(w.Body.String(), "inside") {
		t.Errorf("a page of another site: %d %q", w.Code, w.Body)
	}
	h.Set(ctx, nil)
	gone(t, h)
}

// A node that starts later has the lines of the entries again, with the same
// numbers of entries and times, and none of the questions. What is kept is no
// part of the state: a node that keeps nothing agrees.
func TestAReplayPrintsAgain(t *testing.T) {
	now := uint64(1000)
	c := &chain.Mem{Now: func() uint64 { now++; return now }}
	n := talks(t, c, 1<<20)
	deploys(t, n)
	calls(t, n, "one")
	if code, _ := ask(n.Handler(), http.MethodGet, "/", ""); code != http.StatusOK {
		t.Fatalf("a question: %d", code)
	}
	calls(t, n, "two")
	if got, want := said(logsOf(t, n, "")), []string{"1 entry 2 one", "2 question GET /", "3 entry 3 two"}; !slices.Equal(got, want) {
		t.Errorf("the first node has %q, want %q", got, want)
	}
	late, without := talks(t, c, 1<<20), talks(t, c, 0)
	out := logsOf(t, late, "")
	if got, want := said(out), []string{"1 entry 2 one", "2 entry 3 two"}; !slices.Equal(got, want) {
		t.Fatalf("a node that replays the log has %q, want %q", got, want)
	}
	if out.Lines[0].Time != 1003 || out.Lines[1].Time != 1004 || out.Lines[0].Stream != "stderr" {
		t.Errorf("the lines are %+v; want the times of their blocks, 1003 and 1004, and stderr", out.Lines)
	}
	if n.Status() != late.Status() || n.Status() != without.Status() {
		t.Errorf("the nodes differ: %+v, %+v, %+v", n.Status(), late.Status(), without.Status())
	}
	if got := logsOf(t, without, ""); len(got.Lines) != 0 || got.Last != 0 {
		t.Errorf("a node that keeps nothing has %+v", got)
	}
}

// A node keeps the newest lines, as many as fit, and the numbers tell how many
// went. What is asked for is a part of them.
func TestTheNewestLinesAreKept(t *testing.T) {
	// A line of 100 bytes counts as 300, so three of them fit.
	n := talks(t, &chain.Mem{}, 1000)
	deploys(t, n)
	for _, letter := range []string{"a", "b", "c", "d", "e"} {
		calls(t, n, strings.Repeat(letter, 100))
	}
	for query, want := range map[string][]uint64{
		"": {3, 4, 5}, "?lines=2": {4, 5}, "?lines=0": {}, "?lines=9": {3, 4, 5}, "?after=4": {5}, "?after=5": {}, "?after=1": {3, 4, 5},
		"?after=18446744073709551615": {}, "?after=3&lines=1": {5}, "?app=" + hex.EncodeToString(app[:]): {3, 4, 5},
	} {
		out := logsOf(t, n, query)
		got := []uint64{}
		for _, l := range out.Lines {
			got = append(got, l.Number)
		}
		if !slices.Equal(got, want) || out.First != 3 || out.Last != 5 {
			t.Errorf("%q: lines %v, first %d, last %d; want %v, 3 and 5", query, got, out.First, out.Last, want)
		}
	}
	for query, code := range map[string]int{"?lines=x": 400, "?lines=-1": 400, "?after=": 400, "?app=00": 404} {
		if got, body := ask(n.Services(), http.MethodGet, "/_serv/logs"+query, ""); got != code {
			t.Errorf("%q: %d %q, want %d", query, got, body, code)
		}
	}
}

// The lines go with the copy of an app nobody pays for.
func TestTheLinesGoWithTheCopy(t *testing.T) {
	logged(t)
	n := talks(t, &chain.Mem{}, 1<<20)
	deploys(t, n)
	calls(t, n, "one")
	old := n.now.Load().machine
	paid := uint64(1) // long ago
	if err := n.SetRent(t.Context(), func(context.Context) (uint64, error) { return paid, nil }); err != nil {
		t.Fatal(err)
	}
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := old.Query([]byte("late"), nil, 1); err != nil { // a question that began before
		t.Fatal(err)
	}
	if got := n.output.after(0, math.MaxUint64); len(got.Lines) != 0 {
		t.Errorf("a node that let go of the app still has %q", said(got))
	}
	paid = uint64(time.Now().Unix()) + 3600
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, want := said(logsOf(t, n, "")), []string{"2 entry 2 one"}; !slices.Equal(got, want) {
		t.Errorf("paid again, the node has %q, want %q", got, want)
	}
}
