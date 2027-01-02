package node

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wire"
)

// sqlApp is a runner whose apps run the lines of a request as SQL, in one
// transaction with savepoints. The code of an app is the same for its
// migration step.
type sqlApp struct{}

func (sqlApp) Run(_ [32]byte, _ []byte, req state.Request, store state.Store) ([]byte, error) {
	db := store.(wire.Database)
	image := db.SQLImage()
	saved := image
	for line := range strings.SplitSeq(string(req.Payload), "\n") {
		switch line {
		case "SAVE":
			saved = image
		case "BACK":
			image = saved
		case "FAIL":
			return nil, errors.New("as asked")
		default:
			var err error
			if image, _, err = db.SQLExecOn(image, line, nil); err != nil {
				return nil, err
			}
		}
	}
	db.SetSQLImage(image)
	return []byte("200 text/plain\n"), nil
}

func (a sqlApp) Migrate(sum [32]byte, code []byte, _ uint64, store state.Store) error {
	_, err := a.Run(sum, nil, state.Request{Payload: code}, store)
	return err
}

// askChanges asks for the changes, and gives the status and the entries as text.
func askChanges(t *testing.T, n *Node, query string) (int, string) {
	t.Helper()
	w := httptest.NewRecorder()
	n.Services().ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/_serv/sql/changes"+query, nil))
	if w.Code != http.StatusOK && w.Code != http.StatusGone {
		return w.Code, ""
	}
	var feed SQLFeed
	if err := json.Unmarshal(w.Body.Bytes(), &feed); err != nil {
		t.Fatalf("%v: %s", err, w.Body)
	}
	var lines []string
	if feed.Copy != "" {
		lines = append(lines, "copy")
	}
	for _, e := range feed.Entries {
		line := fmt.Sprint(e.Number, ":")
		if e.Copy != "" {
			line += " copy"
		}
		for _, r := range e.Rows {
			line += fmt.Sprintf(" %s %s %v", r.Change, r.Table, r.Row)
		}
		lines = append(lines, line)
	}
	if feed.Last != nil {
		lines = append(lines, fmt.Sprint("last ", *feed.Last))
	}
	return w.Code, strings.Join(lines, "\n")
}

func TestTheChangesOfTheSQL(t *testing.T) {
	log := &chain.Mem{}
	n := New(log, chain.AppID{1}, chain.Address{1}, sqlApp{})
	n.KeepChanges(1 << 20)
	if code, got := askChanges(t, n, ""); code != http.StatusOK || got != "" {
		t.Errorf("before the first entry: %d %q", code, got)
	}
	code := state.EncodeApp([]byte("INSERT INTO t VALUES ('m')"))
	for i, e := range []struct {
		data  []byte
		fails bool
	}{
		{data: state.EncodeSQL("CREATE TABLE t (a)", nil)},
		{data: state.EncodeSQL("INSERT INTO t VALUES ('x'), ('y')", nil)},
		{data: state.EncodeKVSet("k", []byte("v"))},
		{data: state.EncodeSQL("INSERT INTO t VALUES ('q'); INSERT INTO nowhere VALUES (1)", nil), fails: true},
		{data: code[0]},
		{data: code[1]}, // its step writes
		{data: state.EncodeCall([]byte("UPDATE t SET a='z' WHERE rowid=1\nSAVE\nDELETE FROM t\nBACK\nDELETE FROM t WHERE rowid=2"), nil)},
		{data: state.EncodeCall([]byte("DELETE FROM t\nFAIL"), nil), fails: true},
		{data: state.EncodeCall([]byte("SAVE\nDELETE FROM t\nBACK"), nil)},
		{data: state.EncodeSQL("SELECT 1", nil)},
	} {
		if _, err := n.Write(t.Context(), e.data); (err != nil) != e.fails {
			t.Fatalf("entry %d: %v", i, err)
		}
	}
	want := strings.Join([]string{
		"0: copy",
		"1: insert t 1 insert t 2",
		"5: insert t 3",
		"6: update t 1 delete t 2",
		"last 9",
	}, "\n")
	for _, c := range []struct {
		query string
		code  int
		want  string
	}{
		{"", 200, want},
		{"?after=0", 200, strings.TrimPrefix(want, "0: copy\n")},
		{"?after=5", 200, "6: update t 1 delete t 2\nlast 9"},
		{"?after=9", 200, "last 9"},
		{"?after=10", 503, ""},
		{"?after=18446744073709551615", 400, ""},
		{"?after=-1", 400, ""},
		{"?after=", 400, ""},
	} {
		if code, got := askChanges(t, n, c.query); code != c.code || got != c.want {
			t.Errorf("%q: %d\n%s\nwant %d\n%s", c.query, code, got, c.code, c.want)
		}
	}

	// A node that reads the log later tells the same, and one that keeps
	// nothing has the same state.
	again, without := New(log, chain.AppID{1}, chain.Address{}, sqlApp{}), New(log, chain.AppID{1}, chain.Address{}, sqlApp{})
	again.KeepChanges(1 << 20)
	for _, other := range []*Node{again, without} {
		if err := other.Sync(t.Context()); err != nil {
			t.Fatal(err)
		}
		if other.Status() != n.Status() {
			t.Error("the nodes do not agree")
		}
	}
	one, _ := n.feed(0)
	if two, _ := again.feed(0); !reflect.DeepEqual(one, two) {
		t.Errorf("after a replay: %+v, want %+v", two, one)
	}
	if code, _ := askChanges(t, without, ""); code != http.StatusNotFound {
		t.Errorf("a node that keeps nothing: %d", code)
	}
}

// What was dropped is said, and not passed over.
func TestChangesThatWereDropped(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	n.KeepChanges(500) // an entry with one row of t counts 201
	for _, sql := range []string{"CREATE TABLE t (a)", "INSERT INTO t VALUES (1)", "INSERT INTO t VALUES (2)", "INSERT INTO t VALUES (3)", "INSERT INTO t VALUES (4)"} {
		if _, err := n.Write(t.Context(), state.EncodeSQL(sql, nil)); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"":         "410 copy\nlast 4",
		"?after=1": "410 copy\nlast 4",
		"?after=2": "200 3: insert t 3\n4: insert t 4\nlast 4",
	} {
		if code, got := askChanges(t, n, query); fmt.Sprint(code, " ", got) != want {
			t.Errorf("%q: %d %s, want %s", query, code, got, want)
		}
	}
}

// A node that let go of the app and reads it again tells its changes once.
func TestChangesOfAnAppThatCameBack(t *testing.T) {
	n := New(&chain.Mem{}, chain.AppID{1}, chain.Address{1}, nil)
	n.KeepChanges(1 << 20)
	for _, sql := range []string{"CREATE TABLE t (a)", "INSERT INTO t VALUES (1)"} {
		if _, err := n.Write(t.Context(), state.EncodeSQL(sql, nil)); err != nil {
			t.Fatal(err)
		}
	}
	before, _ := n.feed(0)
	now := uint64(time.Now().Unix())
	var until atomic.Uint64
	until.Store(now - 60*86_400)
	if err := n.SetRent(t.Context(), func(context.Context) (uint64, error) { return until.Load(), nil }); err != nil {
		t.Fatal(err)
	}
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, ok := n.feed(0); !ok || len(got.Entries) != 0 || got.Last != nil {
		t.Errorf("without a copy of the app: %+v", got)
	}
	if _, ok := n.feed(2); ok {
		t.Error("a node without a copy says that nothing came after an entry")
	}
	until.Store(now + 60*86_400)
	if err := n.Sync(t.Context()); err != nil {
		t.Fatal(err)
	}
	if got, _ := n.feed(0); len(before.Entries) != 2 || !reflect.DeepEqual(got, before) {
		t.Errorf("after it came back: %+v, want %+v", got, before)
	}
}
