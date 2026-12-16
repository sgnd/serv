package node

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

func TestHeadersAnAppIsGiven(t *testing.T) {
	r := httptest.NewRequest("POST", "http://example.org/x", nil)
	r.Header.Add("Cookie", "a=b")
	r.Header.Add("Cookie", "c=d")
	r.Header.Set("Authorization", "Bearer t")
	r.Header.Set("User-Agent", "a browser") // not passed on
	r.Header.Set("X-Forwarded-For", "10.0.0.1")
	r.Header.Set("Accept", "text/html\x00") // a control character: dropped
	got, ok := requestHeaders(r)
	if want := "host: example.org\nauthorization: Bearer t\ncookie: a=b; c=d\n"; !ok || string(got) != want || !state.ValidHeaders(got) {
		t.Errorf("headers %q, %v; want %q", got, ok, want)
	}
	r.Header.Set("Cookie", strings.Repeat("x", state.MaxHeaders))
	if _, ok := requestHeaders(r); ok {
		t.Error("headers above the limit were passed on")
	}
}

func TestAnswersOfAnApp(t *testing.T) {
	for name, c := range map[string]struct {
		out, body string
		status    int
		headers   map[string]string
	}{
		"the short form": {"201 text/plain\nhi", "hi", 201, map[string]string{"Content-Type": "text/plain"}},
		"the full form": {"302\ncontent-type: a/b\nlocation: /x\nset-cookie: a=b\nset-cookie: c=d\n\nhi\n\nmore", "hi\n\nmore", 302,
			map[string]string{"Content-Type": "a/b", "Location": "/x", "Set-Cookie": "a=b|c=d"}},
		"the full form without headers": {"204\n\n", "", 204, map[string]string{"Content-Type": "application/octet-stream"}},
		"what an app cannot set": {"200\ncontent-length: 99\ntransfer-encoding: chunked\nconnection: close\nx-content-type-options: off\nx-mine: 1\n\nhi", "hi", 200,
			map[string]string{"X-Mine": "1", "X-Content-Type-Options": "nosniff", "Transfer-Encoding": "", "Connection": ""}},
		"no form":               {"just bytes", "just bytes", 200, map[string]string{"Content-Type": "application/octet-stream"}},
		"a header in capitals":  {"200\nLocation: /x\n\nhi", "the app's answer has header lines the node cannot pass on\n", 502, nil},
		"no end of the headers": {"200\nlocation: /x\nhi", "the app's answer has header lines the node cannot pass on\n", 502, nil},
		"a control character":   {"200\nlocation: /x\x01\n\nhi", "the app's answer has header lines the node cannot pass on\n", 502, nil},
	} {
		w := httptest.NewRecorder()
		appAnswer(w, []byte(c.out))
		res := w.Result()
		if res.StatusCode != c.status || w.Body.String() != c.body {
			t.Errorf("%s: %d %q", name, res.StatusCode, w.Body.String())
		}
		for h, want := range c.headers {
			if got := strings.Join(res.Header.Values(h), "|"); got != want {
				t.Errorf("%s: header %s is %q, want %q", name, h, got, want)
			}
		}
	}
	_ = http.StatusOK
}
