package main

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/state"
)

// talking is an app that prints the payload of each request.
type talking struct{}

func (talking) Run(_ [32]byte, _ []byte, req state.Request, store state.Store) ([]byte, error) {
	if say := state.PrintsTo(store); say != nil {
		say(false, req.Payload)
	}
	return []byte("200 text/plain\nok"), nil
}

// shopNode is a node of the app shop, which printed what the calls say.
func shopNode(t *testing.T, calls ...string) *node.Node {
	t.Helper()
	n := newNode(&chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, appID("shop"), chain.Address{}, talking{})
	n.KeepOutput(outputFor("127.0.0.1:7377", 1))
	for _, e := range state.EncodeApp([]byte("code")) {
		if _, err := n.Write(t.Context(), e); err != nil {
			t.Fatal(err)
		}
	}
	for _, c := range calls {
		prints(t, n, c)
	}
	return n
}

func prints(t *testing.T, n *node.Node, text string) {
	t.Helper()
	if _, err := n.Write(t.Context(), state.EncodeCall([]byte(text), nil)); err != nil {
		t.Fatal(err)
	}
}

// What an app prints is up to its visitors too, so nothing of it reaches the
// terminal but what shows: no control characters, and no line that the app
// did not end.
func TestLogsShowWhatAnAppPrinted(t *testing.T) {
	n := shopNode(t, "first", "\x1b[2Jhi\tyou\r\n\u009b1m\u202eabc\u2028caf\u00e9\x00\x7f\na\ufe0f\U000e0100\u3164\u034f\u2800b\n")
	services, visitors := httptest.NewServer(n.Services()), httptest.NewServer(n.Handler())
	t.Cleanup(services.Close)
	t.Cleanup(visitors.Close)
	const all = "2023-11-14T22:13:20Z entry 2 stdout: first\n" +
		"2023-11-14T22:13:20Z entry 3 stdout: \\x1b[2Jhi\tyou\n" +
		"2023-11-14T22:13:20Z entry 3 stdout: \\u009b1m\\u202eabc\\u2028caf\u00e9\\x00\\x7f\n" +
		"2023-11-14T22:13:20Z entry 3 stdout: a\\ufe0f\\U000e0100\\u3164\\u034f\\u2800b\n"
	for lines, want := range map[string]string{"100": all, "1": all[strings.LastIndex(all, "2023"):], "0": ""} {
		var out bytes.Buffer
		if err := run(t.Context(), []string{"logs", "-node", services.URL + "/", "-lines", lines, "shop"}, &out, io.Discard); err != nil || out.String() != want {
			t.Errorf("-lines %s: %v\n%q, want\n%q", lines, err, out.String(), want)
		}
	}
	for _, c := range []struct{ name, url, app, says string }{
		{"another app", services.URL, "blog", "this node runs another app"},
		{"the address for visitors", visitors.URL, "shop", "it has to be the one of its services"},
	} {
		var out bytes.Buffer
		err := run(t.Context(), []string{"logs", "-node", c.url, c.app}, &out, io.Discard)
		if err == nil || !strings.Contains(err.Error(), c.says) || out.Len() > 0 {
			t.Errorf("%s: %v, printed %q; want %q", c.name, err, out.String(), c.says)
		}
	}
}

// serv logs -follow goes on with what is printed later, until it is stopped.
func TestLogsFollow(t *testing.T) {
	n := shopNode(t, "first")
	srv := httptest.NewServer(n.Services())
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var out lockedBuffer
	ended := make(chan error, 1)
	go func() { ended <- run(ctx, []string{"logs", "-node", srv.URL, "-follow", "shop"}, &out, io.Discard) }()
	for _, text := range []string{"first", "second"} {
		if text == "second" {
			prints(t, n, text)
		}
		for !strings.Contains(out.String(), "stdout: "+text+"\n") {
			select {
			case err := <-ended:
				t.Fatalf("it ended before %q: %v, printed %q", text, err, out.String())
			case <-time.After(10 * time.Millisecond):
			}
		}
	}
	cancel()
	if err := <-ended; err != nil {
		t.Errorf("stopped, it ends with %v", err)
	}
	if got := strings.Count(out.String(), "\n"); got != 2 {
		t.Errorf("printed %q, want each line once", out.String())
	}
}

// Lines that were dropped are said where they are missing, and a node that was
// started anew is not followed as if it were the same.
func TestLogsSayWhatIsMissing(t *testing.T) {
	answers := []string{
		`{"lines":[{"number":5,"time":0,"run":"question","stream":"stderr","text":"a"},` +
			`{"number":8,"time":0,"entry":0,"run":"start","trial":false,"stream":"stdout","text":"b","cut":9},` +
			`{"number":9,"time":0,"run":"migrate","trial":true,"stream":"stdout","text":"c"}],"first":5,"last":9}`,
		`{"lines":[{"number":12,"time":0,"run":"question","stream":"stdout","text":"d"}],"first":12,"last":12}`,
		`{"lines":[],"first":1,"last":3}`,
	}
	var asked []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		asked = append(asked, "lines="+q.Get("lines")+" after="+q.Get("after"))
		_, _ = io.WriteString(w, answers[min(len(asked), len(answers))-1])
	}))
	t.Cleanup(srv.Close)
	var out bytes.Buffer
	err := run(t.Context(), []string{"logs", "-node", srv.URL, "-follow", "shop"}, &out, io.Discard)
	if err == nil || !strings.Contains(err.Error(), "started anew") {
		t.Errorf("a node that was started anew: %v", err)
	}
	const want = "serv: 4 lines dropped\n" +
		"1970-01-01T00:00:00Z question stderr: a\n" +
		"serv: 2 lines dropped\n" +
		"1970-01-01T00:00:00Z entry 0 start stdout: b (and 9 bytes more)\n" +
		"1970-01-01T00:00:00Z trial migrate stdout: c\n" +
		"serv: 2 lines dropped\n" +
		"1970-01-01T00:00:00Z question stdout: d\n"
	if out.String() != want {
		t.Errorf("printed\n%s\nwant\n%s", out.String(), want)
	}
	srv.Close() // no request is in work from here on
	if got := strings.Join(asked, ", "); got != "lines=100 after=, lines= after=9, lines= after=12" {
		t.Errorf("the node was asked %s", got)
	}
}

// Nodes of one process share the room for what their apps print, and a node
// without an address for its services keeps nothing.
func TestTheRoomForOutputIsShared(t *testing.T) {
	for _, c := range []struct {
		services string
		nodes    int
		want     int
	}{{"", 1, 0}, {"127.0.0.1:1", 1, 1 << 20}, {"127.0.0.1:1", 16, 1 << 20}, {"127.0.0.1:1", 64, 256 << 10}} {
		if got := outputFor(c.services, c.nodes); got != c.want {
			t.Errorf("%q, %d nodes: %d bytes, want %d", c.services, c.nodes, got, c.want)
		}
	}
}
