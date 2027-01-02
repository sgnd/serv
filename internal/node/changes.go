package node

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"sync"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// changes is what the newest entries changed in the SQL database, in memory and
// nowhere else: it is not in the log or the state.
type changes struct {
	mu      sync.Mutex
	most    int        // bytes it keeps, as size counts them; 0: nothing. Set once, before the first Sync
	entries []SQLEntry // oldest first
	size    int
	from    uint64 // of the entries before this one, some were dropped
}

// SQLFeed is what GET /_serv/sql/changes answers with.
type SQLFeed struct {
	// Entries are the entries of the log that changed the database, oldest
	// first.
	Entries []SQLEntry `json:"entries"`
	// Last is the number of the newest entry the node applied, whatever it
	// changed: what to go on after. It is null before the first one.
	Last *uint64 `json:"last"`
	// Copy says why what is asked for cannot be told. Who reads has to read the
	// tables anew and then go on after Last.
	Copy string `json:"copy,omitempty"`
}

// SQLEntry is what one entry of the log changed.
type SQLEntry struct {
	Number uint64 `json:"number"`
	Time   uint64 `json:"time"` // Unix seconds, of the block
	state.SQLChanges
}

func (e SQLEntry) bytes() int {
	n := 100 + len(e.Copy)
	for _, r := range e.Rows {
		n += r.Size()
	}
	return n
}

// KeepChanges makes the node keep what the newest entries change in the SQL
// database, most bytes of it, for Services; without it nothing is kept. The node
// then carries out each write to that database twice. It is called before the
// first Sync: what was kept is then there again after a start, as the entries
// of the log are applied again.
func (n *Node) KeepChanges(most int) {
	if most <= 0 {
		return
	}
	n.changes.most = most
	n.machine.TellSQL = true
	n.empty = n.machine.Picture()
}

// keep adds what an entry changed. It is called before the node says that the
// entry is applied.
func (c *changes) keep(e chain.Entry, what state.SQLChanges) {
	if c.most == 0 || len(what.Rows) == 0 && what.Copy == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := SQLEntry{Number: e.Seq, Time: e.Time, SQLChanges: what}
	c.entries = append(c.entries, entry)
	c.size += entry.bytes()
	gone := 0
	for ; c.size > c.most; gone++ {
		c.size -= c.entries[gone].bytes()
		c.from = c.entries[gone].Number + 1
	}
	clear(c.entries[:gone]) // lets go of the rows
	c.entries = c.entries[gone:]
}

// forget drops everything, for a node that begins with the first entry again.
// It is called after the node says so: see feed.
func (c *changes) forget() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries, c.size, c.from = nil, 0, 0
}

// feed gives what the entries from that number on changed. ok is false when the
// node has not applied the one before it.
func (n *Node) feed(from uint64) (out SQLFeed, ok bool) {
	c := &n.changes
	c.mu.Lock()
	defer c.mu.Unlock()
	// Read with the lock held: every entry before next is kept by now, and none
	// of them forgotten. One that is kept and not applied yet is left for the
	// next time, or it would be told twice.
	next := n.now.Load().next
	out.Entries = []SQLEntry{}
	if from > next {
		return out, false
	}
	if next > 0 {
		last := next - 1
		out.Last = &last
	}
	if from < c.from && next > 0 {
		out.Copy = fmt.Sprintf("the node does not keep all changes of the entries before %d any more", c.from)
		return out, true
	}
	at := func(number uint64) int {
		return sort.Search(len(c.entries), func(i int) bool { return c.entries[i].Number >= number })
	}
	if first, end := at(from), at(next); first < end {
		out.Entries = append(out.Entries, c.entries[first:end]...)
	}
	return out, true
}

// sqlChanges answers GET /_serv/sql/changes: see Services.
func (n *Node) sqlChanges(w http.ResponseWriter, r *http.Request) {
	if n.changes.most == 0 {
		http.Error(w, "this node does not keep what changes in the SQL database; start it with -sql-changes, or sql_changes: true in the file", http.StatusNotFound)
		return
	}
	from := uint64(0)
	if q := r.URL.Query(); q.Has("after") {
		after, err := strconv.ParseUint(q.Get("after"), 10, 64)
		if err != nil || after+1 == 0 {
			http.Error(w, "after must be the number of an entry", http.StatusBadRequest)
			return
		}
		from = after + 1
	}
	out, ok := n.feed(from)
	if !ok {
		http.Error(w, "this node has not read the log as far as that entry yet; ask again later", http.StatusServiceUnavailable)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if out.Copy != "" {
		w.WriteHeader(http.StatusGone)
	}
	_ = json.NewEncoder(w).Encode(out) // a failed write to the client has no one to report to
}
