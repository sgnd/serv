package node

import (
	"encoding/hex"
	"encoding/json"
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"

	"github.com/sgnd/serv/internal/state"
)

// output is the newest of what the app printed, in memory and nowhere else:
// it is not in the log or the state. It may hold whatever the app knows of its
// visitors, so only Services gives it out.
type output struct {
	mu    sync.Mutex
	most  int // bytes it keeps, as size counts them; 0: nothing
	lines []OutputLine
	size  int
	last  uint64 // number of the newest line there was
}

// outputLineSize is what a line takes beside its text, in bytes.
const outputLineSize = 200

// Output is what GET /_serv/logs answers with.
type Output struct {
	Lines []OutputLine `json:"lines"` // oldest first
	// First is the number of the oldest line the node still has, 0 when it has
	// none, and Last that of the newest there was. Every line has a number, one
	// more than the line before it, so a number that is not there is a line that
	// was dropped.
	First uint64 `json:"first"`
	Last  uint64 `json:"last"`
}

// OutputLine is a line the app printed. What is in Text is up to the app:
// control characters too.
type OutputLine struct {
	Number uint64  `json:"number"`
	Time   uint64  `json:"time"`            // Unix seconds: of the block, or of the question
	Entry  *uint64 `json:"entry,omitempty"` // the entry of the log it was printed for
	Run    string  `json:"run"`             // request, question, start or migrate
	Trial  bool    `json:"trial,omitempty"` // of code that was tried before a deploy
	Stream string  `json:"stream"`          // stdout, stderr, or serv for what serv says itself
	Text   string  `json:"text"`            // in JSON, bytes that are not UTF-8 are replaced
	Cut    uint64  `json:"cut,omitempty"`   // bytes at the end of the line that are not in Text
}

// KeepOutput makes the node keep the newest of what its app prints, most bytes
// of it, for Services; without it nothing is kept. It is called before the
// first Sync: what the app printed for the entries of the log is then there
// again after a start, as they are applied again.
func (n *Node) KeepOutput(most int) {
	if most <= 0 {
		return
	}
	n.output.most = most
	n.machine.Output = n.printed
	n.empty = n.machine.Picture()
	now := *n.now.Load()
	now.machine = n.machine.Picture()
	n.now.Store(&now)
}

// printed keeps what the app printed in one run. A question may end after the
// node let go of the copy it was asked of: that is not kept.
func (n *Node) printed(p state.Printed) {
	o := &n.output
	o.mu.Lock()
	defer o.mu.Unlock()
	if n.released.Load() {
		return
	}
	var entry *uint64
	if p.Entry {
		seq := p.Seq
		entry = &seq
	}
	o.last += p.Dropped
	for _, l := range p.Lines {
		o.last++
		o.lines = append(o.lines, OutputLine{
			Number: o.last, Time: p.Time, Entry: entry, Run: p.Run, Trial: p.Trial,
			Stream: l.Stream, Text: l.Text, Cut: l.Cut,
		})
		o.size += len(l.Text) + outputLineSize
	}
	gone := 0
	for ; o.size > o.most; gone++ {
		o.size -= len(o.lines[gone].Text) + outputLineSize
	}
	clear(o.lines[:gone]) // lets go of the texts
	o.lines = o.lines[gone:]
}

// forget drops every line. The numbers go on.
func (o *output) forget() {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.lines, o.size = nil, 0
}

// after gives the lines after the one of that number, the newest most of them.
func (o *output) after(number, most uint64) Output {
	o.mu.Lock()
	defer o.mu.Unlock()
	out := Output{Lines: []OutputLine{}, Last: o.last}
	if len(o.lines) == 0 {
		return out
	}
	out.First = o.lines[0].Number
	lines := o.lines[sort.Search(len(o.lines), func(i int) bool { return o.lines[i].Number > number }):]
	if uint64(len(lines)) > most {
		lines = lines[uint64(len(lines))-most:]
	}
	out.Lines = append(out.Lines, lines...)
	return out
}

// logs answers GET /_serv/logs: see Services.
func (n *Node) logs(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if app := q.Get("app"); app != "" && app != hex.EncodeToString(n.app[:]) {
		http.Error(w, "this node runs another app", http.StatusNotFound)
		return
	}
	number, most := uint64(0), uint64(math.MaxUint64)
	for name, value := range map[string]*uint64{"after": &number, "lines": &most} {
		if !q.Has(name) {
			continue
		}
		v, err := strconv.ParseUint(q.Get(name), 10, 64)
		if err != nil {
			http.Error(w, name+" must be a whole number", http.StatusBadRequest)
			return
		}
		*value = v
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(n.output.after(number, most)) // a failed write to the client has no one to report to
}
