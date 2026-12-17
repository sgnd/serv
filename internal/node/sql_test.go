package node

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// A database written through one node is the same database on a node that
// only read the log.
func TestSQLThroughTheLog(t *testing.T) {
	mem := &chain.Mem{}
	a := New(mem, app, chain.Address{}, nil)
	srv := httptest.NewServer(a.Services())
	t.Cleanup(srv.Close)
	post := func(path, body string) (int, string) {
		t.Helper()
		res, err := http.Post(srv.URL+path, "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := res.Body.Read(buf)
			out.Write(buf[:n])
			if err != nil {
				break
			}
		}
		return res.StatusCode, strings.TrimSpace(out.String())
	}

	steps := []struct {
		path, body string
		code       int
		want       string
	}{
		{"/_serv/sql", `{"sql":"CREATE TABLE note (id INTEGER PRIMARY KEY, text TEXT NOT NULL)"}`, 200, ""},
		{"/_serv/sql", `{"sql":"INSERT INTO note (text) VALUES (?)","args":["first"]}`, 200, `"last_insert_rowid":1`},
		{"/_serv/sql", `{"sql":"INSERT INTO note (text) VALUES (?)","args":["second"]}`, 200, `"changes":1`},
		{"/_serv/sql/query", `{"sql":"SELECT text FROM note ORDER BY id"}`, 200, `first`},
		// Refused, and nothing changes:
		{"/_serv/sql", `{"sql":"INSERT INTO note (text) VALUES (hex(randomblob(4)))"}`, 400, ""},
		{"/_serv/sql", `{"sql":"INSERT INTO note (text) VALUES (sqlite_version())"}`, 400, ""},
		{"/_serv/sql", `{"sql":"INSERT INTO note (text) VALUES (NULL)"}`, 400, ""},
		{"/_serv/sql/query", `{"sql":"DELETE FROM note"}`, 400, ""},
		{"/_serv/sql", `not json`, 400, ""},
		{"/_serv/sql/query", `{"sql":"SELECT count(*) AS n FROM note"}`, 200, `2`},
	}
	for _, s := range steps {
		code, got := post(s.path, s.body)
		if code != s.code || !strings.Contains(got, s.want) {
			t.Errorf("POST %s %s = %d %q, want %d containing %q", s.path, s.body, code, got, s.code, s.want)
		}
	}

	b := New(mem, app, chain.Address{}, nil)
	if err := b.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	if a.Status().Root != b.Status().Root {
		t.Error("a node that replayed the log has another database than the node that wrote it")
	}
}
