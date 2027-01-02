package node

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// both is what visitors and what the owner of an app reach, at one address.
func both(n *Node) http.Handler {
	app, services := n.Handler(), n.Services()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/_serv/") {
			services.ServeHTTP(w, r)
			return
		}
		app.ServeHTTP(w, r)
	})
}

// A visitor of the app reaches none of its services: not to read what it
// holds, and not to give it other code.
func TestVisitorsDoNotReachTheServices(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	for _, entry := range [][]byte{
		state.EncodeKVSet("secret", []byte("inside")),
		state.EncodeCacheSet("secret", []byte("inside"), 1000),
		state.EncodeQueuePush("secret", []byte("inside")),
		state.EncodeSQL("CREATE TABLE secret (t TEXT); INSERT INTO secret VALUES ('inside')", nil),
	} {
		if _, err := n.Write(t.Context(), entry); err != nil {
			t.Fatal(err)
		}
	}
	before := n.Status()
	for _, request := range []string{
		"GET /_serv/kv/secret", "PUT /_serv/kv/secret", "DELETE /_serv/kv/secret", "GET /_serv/cache/secret",
		"GET /_serv/queue/secret", "POST /_serv/queue/secret/pop", "POST /_serv/blob", "POST /_serv/deploy",
		"POST /_serv/sql", "POST /_serv/sql/query", "GET /_serv/sql/changes", "GET /_serv/s3", "GET /_serv/s3/", "PUT /_serv/s3/bucket", "POST /_serv/status",
	} {
		method, path, _ := strings.Cut(request, " ")
		w := httptest.NewRecorder()
		n.Handler().ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(`{"sql":"SELECT * FROM secret"}`)))
		if w.Code != http.StatusNotFound || strings.Contains(w.Body.String(), "inside") {
			t.Errorf("%s: %d %s", request, w.Code, w.Body)
		}
	}
	if n.Status() != before {
		t.Error("a visitor wrote something")
	}
	w := httptest.NewRecorder()
	if n.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_serv/status", nil)); w.Code != http.StatusOK {
		t.Errorf("the status: %d", w.Code)
	}
	w = httptest.NewRecorder()
	if n.Services().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_serv/kv/secret", nil)); w.Body.String() != "inside" {
		t.Errorf("the owner reads %d %s", w.Code, w.Body)
	}
}

// A page of another site in a browser on this computer reads nothing of the
// services, not even whether something is there; the user's own tools do.
func TestAnotherSiteReadsNoServices(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	if _, err := n.Write(t.Context(), state.EncodeKVSet("x", []byte("inside"))); err != nil {
		t.Fatal(err)
	}
	for site, code := range map[string]int{"cross-site": http.StatusForbidden, "same-site": http.StatusForbidden, "same-origin": http.StatusOK, "none": http.StatusOK, "": http.StatusOK} {
		r := httptest.NewRequest(http.MethodGet, "/_serv/kv/x", nil)
		if site != "" {
			r.Header.Set("Sec-Fetch-Site", site)
		}
		w := httptest.NewRecorder()
		n.Services().ServeHTTP(w, r)
		if w.Code != code || code != http.StatusOK && strings.Contains(w.Body.String(), "inside") {
			t.Errorf("%q: %d %s", site, w.Code, w.Body)
		}
	}
}
