package node

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/state"
)

// A node that asks rent serves its app while the rent is paid, and says so
// when it is not. The status is always served.
func TestANodeServesWhileTheRentIsPaid(t *testing.T) {
	ctx := context.Background()
	n, _, redis := redisServer(t)
	srv := httptest.NewServer(both(n))
	defer srv.Close()
	get := func(path string) (int, string) {
		res, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close() //nolint:errcheck // a test
		body, _ := io.ReadAll(res.Body)
		return res.StatusCode, string(body)
	}
	put := func(path, body string) int {
		req, _ := http.NewRequest(http.MethodPut, srv.URL+path, strings.NewReader(body))
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		return res.StatusCode
	}

	// No rent asked: everything is served.
	if code := put("/_serv/kv/a", "1"); code != 200 {
		t.Fatalf("without rent: %d", code)
	}
	if until, paid := n.Paid(); until != 0 || !paid {
		t.Errorf("a node that asks no rent: %d, %v", until, paid)
	}

	var until atomic.Uint64
	var broken atomic.Bool
	rent := func(context.Context) (uint64, error) {
		if broken.Load() {
			return 0, errors.New("the chain is out of reach")
		}
		return until.Load(), nil
	}

	// Never paid.
	if err := n.SetRent(ctx, rent); err != nil {
		t.Fatal(err)
	}
	applied := n.Status().Applied
	for _, path := range []string{"/_serv/kv/a", "/", "/_serv/s3/b/k", "/_serv/queue/q"} {
		if code, body := get(path); code != 402 || !strings.Contains(body, "never paid") {
			t.Errorf("GET %s unpaid: %d %q", path, code, body)
		}
	}
	if code := put("/_serv/kv/a", "2"); code != 402 {
		t.Errorf("a write unpaid: %d", code)
	}
	if got := redis("SET", "k", "v"); !strings.HasPrefix(got, "-ERR") || !strings.Contains(got, "never paid") {
		t.Errorf("redis unpaid: %q", got)
	}
	for _, words := range [][]string{{"GET", "k"}, {"INFO"}, {"HELLO"}, {"LLEN", "q"}} {
		if got := redis(words...); !strings.HasPrefix(got, "-ERR") {
			t.Errorf("redis %v unpaid: %q", words, got)
		}
	}
	for _, path := range []string{"/_serv/status/", "/_serv/status/x", "//_serv/status", "/_serv/sql?q=select+1", "/_serv/STATUS"} {
		if code, _ := get(path); code == 200 {
			t.Errorf("GET %s unpaid was served", path)
		}
	}
	for _, method := range []string{http.MethodPost, http.MethodHead, http.MethodDelete} {
		req, _ := http.NewRequest(method, srv.URL+"/_serv/status", nil)
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode == 200 && method != http.MethodHead {
			t.Errorf("%s /_serv/status unpaid: %d", method, res.StatusCode)
		}
	}
	if got := redis("PING"); got != "+PONG" {
		t.Errorf("redis PING unpaid: %q", got)
	}
	if n.Status().Applied != applied {
		t.Error("an unpaid app wrote to the log")
	}
	if code, body := get("/_serv/status"); code != 200 || !strings.Contains(body, `"paid":false`) {
		t.Errorf("the status unpaid: %d %q", code, body)
	}

	// Paid: the node learns it when it follows the chain.
	until.Store(uint64(time.Now().Unix()) + 3600)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/_serv/kv/a"); code != 200 || body != "1" {
		t.Errorf("paid: %d %q", code, body)
	}
	if got := redis("SET", "k", "v"); got != "+OK" {
		t.Errorf("redis paid: %q", got)
	}
	if code, body := get("/_serv/status"); code != 200 || !strings.Contains(body, `"paid":true`) {
		t.Errorf("the status paid: %d %q", code, body)
	}

	// A chain out of reach does not end paid hours, and is reported.
	broken.Store(true)
	if err := n.Sync(ctx); err == nil {
		t.Error("a rent that cannot be read was not reported")
	}
	if code, _ := get("/_serv/kv/a"); code != 200 {
		t.Errorf("paid, chain out of reach: %d", code)
	}
	broken.Store(false)

	// Ran out more than three days ago.
	until.Store(uint64(time.Now().Unix()) - 3*86_400 - 1)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := get("/"); code != 402 || !strings.Contains(body, "ran out at ") {
		t.Errorf("ran out: %d %q", code, body)
	}

	// A rent that cannot be read at the start is an error, not a free node.
	broken.Store(true)
	if err := New(&chain.Mem{}, chain.AppID{2}, chain.Address{}, nil).SetRent(ctx, rent); err == nil {
		t.Error("a node started with a rent it could not read")
	}
}

// The rent runs out by the time of the chain too, when that is ahead of
// this computer's clock.
func TestTheRentRunsOutByTheTimeOfTheChain(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	soon := uint64(time.Now().Unix()) + 3600
	if err := n.SetRent(context.Background(), func(context.Context) (uint64, error) { return soon, nil }); err != nil {
		t.Fatal(err)
	}
	if _, paid := n.Paid(); !paid {
		t.Fatal("paid for an hour, and not served")
	}
	now := *n.now.Load()
	now.clock = soon // an entry of that second was applied
	n.now.Store(&now)
	if _, paid := n.Paid(); paid {
		t.Error("paid at the second the rent ran out")
	}
	if why, _ := n.refused(false); why != "" {
		t.Errorf("refused in the days of grace: %s", why)
	}
	now.clock = soon + 3*86_400
	n.now.Store(&now)
	if why, _ := n.refused(false); why == "" {
		t.Error("served when the grace was over by the time of the chain")
	}
}

// rented is a node whose rent is paid up to what until holds.
func rented(t *testing.T, until *atomic.Uint64) *Node {
	t.Helper()
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{}, nil)
	if err := n.SetRent(t.Context(), func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
		t.Fatal(err)
	}
	return n
}

// ask is one request to a handler of a node, without a network.
func ask(h http.Handler, method, path, body string) (int, string) {
	w := httptest.NewRecorder()
	h.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
	return w.Code, w.Body.String()
}

// statusOf is what the status of the node says, as a program reads it.
func statusOf(t *testing.T, n *Node) map[string]any {
	t.Helper()
	code, body := ask(n.Handler(), http.MethodGet, "/_serv/status", "")
	var status map[string]any
	if err := json.Unmarshal([]byte(body), &status); err != nil || code != http.StatusOK {
		t.Fatalf("the status: %d %q, %v", code, body, err)
	}
	return status
}

func TestTheStagesOfTheRent(t *testing.T) {
	const end = 1_700_000_000
	for _, c := range []struct {
		until, now uint64
		want       RentStage
	}{
		{0, end, RentNever},
		{end, end - 604_801, RentPaid},
		{end, end - 604_800, RentWeek},
		{end, end - 259_201, RentWeek},
		{end, end - 259_200, RentThreeDays},
		{end, end - 86_401, RentThreeDays},
		{end, end - 86_400, RentDay},
		{end, end - 1, RentDay},
		{end, end, RentGrace},
		{end, end + 259_199, RentGrace},
		{end, end + 259_200, RentStopped},
		{end, end + 26*86_400 - 1, RentStopped},
		{end, end + 26*86_400, RentLeaving},
		{end, end + 33*86_400 - 1, RentLeaving},
		{end, end + 33*86_400, RentReleased},
		{math.MaxUint64, end, RentPaid},
	} {
		if got := RentAt(c.until, c.now); got != c.want {
			t.Errorf("paid until %d, now %d: stage %d, want %d", c.until, c.now, got, c.want)
		}
	}
}

// The end of the rent is said 7, 3 and 1 days before, once each however
// often the node looks, and the status says the same to a program.
func TestTheEndOfTheRentIsSaidBefore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := logged(t)
		var until atomic.Uint64
		until.Store(uint64(time.Now().Unix()) + 10*86_400)
		n := rented(t, &until)
		lines := 0
		at := func(say string, warning any) {
			t.Helper()
			for range 3 {
				if err := n.Sync(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if say != "" {
				lines++
				if strings.Count(out.String(), say) != 1 {
					t.Errorf("%q is not said once: %s", say, out)
				}
			}
			if got := strings.Count(out.String(), "the rent of the app"); got != lines {
				t.Errorf("%d lines about the rent, want %d: %s", got, lines, out)
			}
			status := statusOf(t, n)
			if status["rent_warning_days"] != warning || status["paid"] != true {
				t.Errorf("the status says %v, want a warning of %v days", status, warning)
			}
		}
		at("", nil)
		time.Sleep(4 * 24 * time.Hour) // 6 days are left
		at("ends in 7 days or less", 7.0)
		time.Sleep(4 * 24 * time.Hour) // 2
		at("ends in 3 days or less", 3.0)
		time.Sleep(36 * time.Hour) // half a day
		at("ends in a day or less", 1.0)
		if !strings.Contains(out.String(), "paid_until="+time.Unix(int64(until.Load()), 0).UTC().Format(time.RFC3339)) {
			t.Errorf("the lines do not say when: %s", out)
		}

		// An hour more is still less than a day: nothing new to say.
		until.Add(3600)
		at("", 1.0)

		// Paid for long again, the warnings begin anew.
		until.Add(30 * 86_400)
		at("", nil)
		time.Sleep(29 * 24 * time.Hour)
		if err := n.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if got := strings.Count(out.String(), "ends in 3 days or less"); got != 2 {
			t.Errorf("after a payment the warning is said %d times, want 2: %s", got, out)
		}
	})
}

// For three days after the paid hours the app answers and takes writes as
// before, and the log and the status say that it is in grace.
func TestTheAppGoesOnInGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := logged(t)
		var until atomic.Uint64
		until.Store(uint64(time.Now().Unix()) + 3600)
		n := rented(t, &until)
		h := both(n)
		at := func(code int, stage, line string) {
			t.Helper()
			for range 2 {
				if err := n.Sync(t.Context()); err != nil {
					t.Fatal(err)
				}
			}
			if got, body := ask(h, http.MethodPut, "/_serv/kv/a", stage); got != code {
				t.Errorf("a write in stage %s: %d %q, want %d", stage, got, body, code)
			}
			status := statusOf(t, n)
			if status["rent"] != stage || status["served_until"] != float64(until.Load()+3*86_400) {
				t.Errorf("the status says %v, want stage %s", status, stage)
			}
			if strings.Count(out.String(), line) != 1 {
				t.Errorf("%q is not said once: %s", line, out)
			}
		}
		at(http.StatusOK, "ending", "ends in a day or less")
		time.Sleep(time.Hour)
		at(http.StatusOK, "grace", "3 days of grace")
		if status := statusOf(t, n); status["paid"] != false {
			t.Errorf("in grace the status says it is paid: %v", status)
		}
		time.Sleep(3*24*time.Hour - time.Second)
		at(http.StatusOK, "grace", "3 days of grace")
		time.Sleep(time.Second)
		at(http.StatusPaymentRequired, "stopped", "the app is stopped")
	})
}

// When the app is stopped the data can still be read at the local addresses
// of the node, and nowhere else; nothing is written.
func TestTheDataOfAStoppedAppCanBeTakenOut(t *testing.T) {
	ctx := t.Context()
	n, _, redis := redisServer(t)
	h := n.Services()
	for path, body := range map[string]string{"/_serv/kv/a": "1", "/_serv/s3/pictures/cat": "meow", "/_serv/cache/c?ttl=3600": "2"} {
		if code, got := ask(h, http.MethodPut, path, body); code != http.StatusOK {
			t.Fatalf("PUT %s: %d %q", path, code, got)
		}
	}
	for _, sql := range []string{"CREATE TABLE notes (body TEXT)", "INSERT INTO notes VALUES ('buy milk')"} {
		if code, got := ask(h, http.MethodPost, "/_serv/sql", `{"sql":"`+sql+`"}`); code != http.StatusOK {
			t.Fatalf("%s: %d %q", sql, code, got)
		}
	}
	if got := redis("SET", "k", "v"); got != "+OK" {
		t.Fatalf("SET: %q", got)
	}
	stopped := uint64(time.Now().Unix()) - 4*86_400
	if err := n.SetRent(ctx, func(context.Context) (uint64, error) { return stopped, nil }); err != nil {
		t.Fatal(err)
	}
	applied := n.Status().Applied

	for _, c := range []struct{ method, path, body, want string }{
		{http.MethodGet, "/_serv/kv/a", "", "1"},
		{http.MethodGet, "/_serv/cache/c", "", "2"},
		{http.MethodGet, "/_serv/queue/q", "", "0"},
		{http.MethodGet, "/_serv/s3/pictures", "", "<Key>cat</Key>"},
		{http.MethodGet, "/_serv/s3/pictures/cat", "", "meow"},
		{http.MethodPost, "/_serv/sql/query", `{"sql":"SELECT body FROM notes"}`, "buy milk"},
	} {
		if code, got := ask(h, c.method, c.path, c.body); code != http.StatusOK || !strings.Contains(got, c.want) {
			t.Errorf("the owner: %s %s = %d %q, want %q", c.method, c.path, code, got, c.want)
		}
		if code, got := ask(n.Handler(), c.method, c.path, c.body); code != http.StatusPaymentRequired {
			t.Errorf("a visitor: %s %s = %d %q, want 402", c.method, c.path, code, got)
		}
	}
	for _, c := range []struct{ method, path, body string }{
		{http.MethodPut, "/_serv/kv/a", "2"},
		{http.MethodDelete, "/_serv/kv/a", ""},
		{http.MethodPut, "/_serv/cache/c?ttl=9", "2"},
		{http.MethodPost, "/_serv/queue/q", "m"},
		{http.MethodPost, "/_serv/queue/q/pop", ""},
		{http.MethodPost, "/_serv/blob", "b"},
		{http.MethodPost, "/_serv/sql", `{"sql":"DELETE FROM notes"}`},
		{http.MethodPost, "/_serv/deploy", "code"},
		{http.MethodPut, "/_serv/s3/pictures/dog", "woof"},
		{http.MethodDelete, "/_serv/s3/pictures/cat", ""},
	} {
		if code, got := ask(h, c.method, c.path, c.body); code != http.StatusPaymentRequired || !strings.Contains(got, "ran out at ") {
			t.Errorf("a write: %s %s = %d %q, want 402", c.method, c.path, code, got)
		}
	}
	// A question that writes is no way around it.
	if code, got := ask(h, http.MethodPost, "/_serv/sql/query", `{"sql":"DELETE FROM notes"}`); code == http.StatusOK {
		t.Errorf("a question that writes: %d %q", code, got)
	}
	if got := redis("GET", "k"); got != `"v"` {
		t.Errorf("redis GET: %q", got)
	}
	for _, words := range [][]string{{"SET", "k", "w"}, {"DEL", "k"}, {"LPUSH", "q", "m"}, {"GETDEL", "k"}, {"GETEX", "k", "EX", "9"}} {
		if got := redis(words...); !strings.HasPrefix(got, "-ERR") || !strings.Contains(got, "ran out at ") {
			t.Errorf("redis %v: %q", words, got)
		}
	}
	redis("MULTI")
	redis("SET", "k", "w")
	if got := redis("EXEC"); !strings.HasPrefix(got, "-ERR") || !strings.Contains(got, "ran out at ") {
		t.Errorf("redis EXEC of a write: %q", got)
	}
	if n.Status().Applied != applied {
		t.Error("a stopped app wrote to the log")
	}
}

func TestAPostgresClientReadsAStoppedApp(t *testing.T) {
	n, addr := pgServer(t)
	p := pgDial(t, addr)
	p.query("CREATE TABLE notes (body TEXT)")
	p.query("INSERT INTO notes VALUES ('buy milk')")
	stopped := uint64(time.Now().Unix()) - 4*86_400
	if err := n.SetRent(t.Context(), func(context.Context) (uint64, error) { return stopped, nil }); err != nil {
		t.Fatal(err)
	}
	applied := n.Status().Applied
	if got := p.query("SELECT body FROM notes"); !strings.Contains(got, "D(buy milk)") {
		t.Errorf("a question: %s", got)
	}
	if got := p.query("DELETE FROM notes"); !strings.Contains(got, "E(ERROR") || !strings.Contains(got, "ran out at ") || n.Status().Applied != applied {
		t.Errorf("a write: %s", got)
	}
}

// cut is a chain that gives no entries while it is cut off, and tells
// whether the node had it begin anew. With hold set, the next read has its
// entries at once and gives them when hold is closed.
type cut struct {
	chain.Mem
	off    atomic.Bool
	forgot atomic.Int32
	hold   atomic.Pointer[chan struct{}]
}

func (c *cut) Read(ctx context.Context, app chain.AppID, from uint64, limit int) ([]chain.Entry, error) {
	if hold := c.hold.Swap(nil); hold != nil {
		entries, err := c.Mem.Read(ctx, app, from, limit)
		<-*hold
		return entries, err
	}
	if c.off.Load() {
		return nil, errors.New("the chain is out of reach")
	}
	return c.Mem.Read(ctx, app, from, limit)
}

func (c *cut) Forget(chain.AppID) { c.forgot.Add(1) }

// 30 days after the app stopped the node lets go of its copy, and says so a
// week before. Paid before that, the app is back at once; paid after it, the
// node reads the log again and comes to the same state. Both for a public
// app and for a private one, whose keys go with the copy.
func TestANodeLetsGoOfAnAppNobodyPaysFor(t *testing.T) {
	for _, private := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, out, c := t.Context(), logged(t), &cut{}
			n := New(c, chain.AppID{1}, chain.Address{1}, nil)
			if private {
				key := readingKey(t)
				n.Read(chain.Address{1}, key)
				if _, err := n.SetReaders(ctx, []seal.Public{key.Public()}); err != nil {
					t.Fatal(err)
				}
			}
			var until atomic.Uint64
			pay := func() { until.Store(uint64(time.Now().Unix()) + 3600) }
			pay()
			if err := n.SetRent(ctx, func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
				t.Fatal(err)
			}
			h := n.Services()
			sync := func() {
				t.Helper()
				if err := n.Sync(ctx); err != nil {
					t.Fatal(err)
				}
			}
			reads := func(code int) {
				t.Helper()
				if got, body := ask(h, http.MethodGet, "/_serv/kv/a", ""); got != code || code == http.StatusOK && body != "1" {
					t.Errorf("private %v: GET = %d %q, want %d", private, got, body, code)
				}
			}
			if code, body := ask(h, http.MethodPut, "/_serv/kv/a", "1"); code != http.StatusOK {
				t.Fatalf("PUT: %d %q", code, body)
			}
			before := n.Status()

			// Paid on the last day: nothing was let go of.
			const leaving, gone = "lets go of its copy in 7 days or less", "let go of its copy of the app"
			time.Sleep(time.Hour + 33*24*time.Hour - time.Second)
			sync()
			sync()
			reads(http.StatusOK)
			if strings.Count(out.String(), leaving) != 1 || strings.Contains(out.String(), gone) {
				t.Errorf("before it lets go: %s", out)
			}
			pay()
			sync()
			if code, body := ask(h, http.MethodPut, "/_serv/kv/b", "2"); code != http.StatusOK {
				t.Errorf("paid in time: %d %q", code, body)
			}
			if c.forgot.Load() != 0 || n.Status().Applied != before.Applied+1 {
				t.Error("paid in time, and the log was read anew")
			}
			before = n.Status()

			// Not paid: the copy goes.
			time.Sleep(time.Hour + 33*24*time.Hour)
			sync()
			sync()
			reads(http.StatusPaymentRequired)
			if strings.Count(out.String(), gone) != 1 || c.forgot.Load() != 1 {
				t.Errorf("let go of %d times: %s", c.forgot.Load(), out)
			}
			status := statusOf(t, n)
			if status["rent"] != "released" || status["applied"] != 0.0 {
				t.Errorf("the status says %v", status)
			}
			n.View(func(m *state.Machine) {
				if _, ok := m.KV("a"); ok {
					t.Error("the copy is still there")
				}
			})
			if _, err := n.Write(ctx, state.EncodeKVSet("a", []byte("3"))); !errors.Is(err, errReleased) {
				t.Errorf("a write without a copy: %v", err)
			}

			// A question that waited for its turn meanwhile is not told that
			// there is nothing.
			if err := n.Ask(ctx, func(*state.Machine) {}); !errors.Is(err, errReleased) {
				t.Errorf("a question without a copy: %v", err)
			}

			// Paid again: nothing is served of a log that is half read.
			pay()
			c.off.Store(true)
			if err := n.Sync(ctx); err == nil {
				t.Error("the chain is out of reach, and nothing is said")
			}
			reads(http.StatusServiceUnavailable)
			c.off.Store(false)
			sync()
			reads(http.StatusOK)
			if after := n.Status(); after != before {
				t.Errorf("private %v: after reading the log again %v, before %v", private, after, before)
			}
			if n.Private() != private {
				t.Errorf("private is %v, want %v", n.Private(), private)
			}
			if code, body := ask(h, http.MethodPut, "/_serv/kv/b", "4"); code != http.StatusOK {
				t.Errorf("a write after the app is back: %d %q", code, body)
			}
		})
	}
}

// A node that cannot read the rent keeps its copy, however late it is: the
// rent may be paid by now. It lets go once the chain says that it is not.
func TestACopyStaysWhileTheRentCannotBeRead(t *testing.T) {
	for _, paid := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			ctx, c := t.Context(), &cut{}
			n := New(c, chain.AppID{1}, chain.Address{1}, nil)
			var until atomic.Uint64
			var away atomic.Bool
			until.Store(uint64(time.Now().Unix()) + 3600)
			if err := n.SetRent(ctx, func(context.Context) (uint64, error) {
				if away.Load() {
					return 0, errors.New("the chain is out of reach")
				}
				return until.Load(), nil
			}); err != nil {
				t.Fatal(err)
			}
			h := n.Services()
			if code, body := ask(h, http.MethodPut, "/_serv/kv/a", "1"); code != http.StatusOK {
				t.Fatalf("PUT: %d %q", code, body)
			}

			away.Store(true)
			time.Sleep(40 * 24 * time.Hour)
			for range 2 {
				if err := n.Sync(ctx); err == nil {
					t.Error("a rent that cannot be read was not reported")
				}
			}
			if code, body := ask(h, http.MethodGet, "/_serv/kv/a", ""); code != http.StatusOK || body != "1" {
				t.Errorf("the owner reads the copy: %d %q", code, body)
			}
			if code, _ := ask(h, http.MethodPut, "/_serv/kv/a", "2"); code != http.StatusPaymentRequired {
				t.Errorf("a write: %d, want 402", code)
			}
			if code, _ := ask(n.Handler(), http.MethodGet, "/", ""); code != http.StatusPaymentRequired {
				t.Errorf("a visitor: %d, want 402", code)
			}
			if status := statusOf(t, n); status["rent"] != "stopped" || c.forgot.Load() != 0 {
				t.Errorf("let go of %d times; the status says %v", c.forgot.Load(), status)
			}

			away.Store(false)
			want, forgot := http.StatusPaymentRequired, int32(1)
			if paid {
				until.Store(uint64(time.Now().Unix()) + 3600)
				want, forgot = http.StatusOK, 0
			}
			if err := n.Sync(ctx); err != nil {
				t.Fatal(err)
			}
			if code, body := ask(h, http.MethodGet, "/_serv/kv/a", ""); code != want || c.forgot.Load() != forgot {
				t.Errorf("paid meanwhile %v: %d %q, let go of %d times", paid, code, body, c.forgot.Load())
			}
		})
	}
}

// A read of the log that was in work while the copy went and the app came
// back changes nothing: its entries are for the copy that is gone.
func TestAReadForACopyThatIsGone(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, c := t.Context(), &cut{}
		n := New(c, chain.AppID{1}, chain.Address{1}, nil)
		var until atomic.Uint64
		pay := func() { until.Store(uint64(time.Now().Unix()) + 3600) }
		pay()
		if err := n.SetRent(ctx, func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
			t.Fatal(err)
		}
		h := n.Services()
		if code, body := ask(h, http.MethodPut, "/_serv/kv/a", "1"); code != http.StatusOK {
			t.Fatalf("PUT: %d %q", code, body)
		}
		if _, err := c.Append(ctx, chain.AppID{1}, chain.Address{2}, state.EncodeKVSet("b", []byte("2"))); err != nil {
			t.Fatal(err)
		}

		hold := make(chan struct{})
		c.hold.Store(&hold)
		late := make(chan error, 1)
		go func() { late <- n.syncLog(ctx, nil) }()
		synctest.Wait() // it has the second entry, and has not applied it

		until.Store(uint64(time.Now().Unix()) - 34*86_400)
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if !n.released.Load() {
			t.Fatal("the copy is still there")
		}
		pay()
		c.off.Store(true) // the app comes back, and nothing is read yet
		if err := n.Sync(ctx); err == nil {
			t.Fatal("the chain is out of reach, and nothing is said")
		}
		close(hold)
		if err := <-late; !errors.Is(err, errReleased) {
			t.Errorf("the read for the copy that is gone: %v, want errReleased", err)
		}
		if n.diverged.Load() || n.checked.Load() || n.Status().Applied != 0 {
			t.Errorf("it changed the new copy: diverged %v, checked %v, %d entries", n.diverged.Load(), n.checked.Load(), n.Status().Applied)
		}

		c.off.Store(false)
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
		if code, body := ask(h, http.MethodGet, "/_serv/kv/b", ""); code != http.StatusOK || body != "2" {
			t.Errorf("after the app is back: %d %q", code, body)
		}
	})
}

// noted is a runner that notes which code it was told to let go of.
type noted struct{ dropped [][32]byte }

func (*noted) Run([32]byte, []byte, state.Request, state.Store) ([]byte, error) {
	return []byte("200 text/plain\nhi"), nil
}

func (r *noted) Drop(code [32]byte) { r.dropped = append(r.dropped, code) }

// With the copy goes what the runner made of the code, and the app answers
// again after it came back.
func TestTheCodeGoesWithTheCopy(t *testing.T) {
	ctx, r := t.Context(), &noted{}
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, r)
	n.SetCheck(func([]byte) error { return nil })
	code := []byte("code")
	if _, err := n.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	var until atomic.Uint64
	until.Store(uint64(time.Now().Unix()) - 34*86_400)
	if err := n.SetRent(ctx, func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := n.Sync(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if len(r.dropped) != 1 || r.dropped[0] != sha256.Sum256(code) {
		t.Errorf("let go of the code %x, want %x once", r.dropped, sha256.Sum256(code))
	}
	until.Store(uint64(time.Now().Unix()) + 3600)
	if err := n.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if code, body := ask(n.Handler(), http.MethodGet, "/", ""); code != http.StatusOK || body != "hi" {
		t.Errorf("after the app is back: %d %q", code, body)
	}
}
