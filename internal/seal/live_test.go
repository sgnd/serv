package seal

import (
	"errors"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/sgnd/serv/internal/chain"
)

// Readers come and go, in any order, while some follow the log as it grows
// and others read it later: each of them reads all up to the newest key it
// was given, and nothing after it.
func TestReadersComeAndGo(t *testing.T) {
	people := []*Private{reader(t), reader(t), reader(t), reader(t)}
	for seed := range uint64(40) {
		r := rand.New(rand.NewPCG(seed, 1))
		var log []chain.Entry
		// follow opens what is new; it gives how much of the log l has read.
		type follower struct {
			l  *Log
			at int
		}
		follow := func(f *follower) {
			for ; f.at < len(log); f.at++ {
				e := log[f.at]
				_, _, err := f.l.Open(e)
				if errors.Is(err, ErrNoKey) {
					f.l.Find(log[f.l.Seen(e.Seq):])
					_, _, err = f.l.Open(e)
				}
				if errors.Is(err, ErrNoKey) {
					return
				} else if err != nil {
					t.Fatalf("seed %d, entry %d: %v", seed, f.at, err)
				}
			}
		}
		live := make([]*follower, len(people))
		for i, p := range people {
			live[i] = &follower{l: For(app, owner, p)}
		}
		until := make([]int, len(people)) // the entries each may read
		in := []int{0}
		for range 25 {
			if len(log) == 0 || r.IntN(2) == 0 {
				in = []int{0}
				var named []Public
				for i := 1; i < len(people); i++ {
					if r.IntN(2) == 0 {
						in = append(in, i)
					}
				}
				for _, i := range in {
					named = append(named, people[i].Public())
				}
				data, err := live[0].l.Readers(named)
				if err != nil {
					t.Fatal(err)
				}
				if data != nil {
					log = append(log, chain.Entry{Seq: uint64(len(log)), Sender: owner, Data: data})
				}
			} else {
				log = append(log, chain.Entry{Seq: uint64(len(log)), Sender: owner, Data: sealed(t, live[0].l, owner, "x")})
			}
			for _, i := range in {
				until[i] = len(log)
			}
			follow(live[0])
			for i := 1; i < len(live); i++ {
				if r.IntN(3) > 0 {
					follow(live[i])
				}
			}
		}
		for i, p := range people {
			late := &follower{l: For(app, owner, p)}
			follow(late)
			follow(live[i])
			if late.at != until[i] || live[i].at != until[i] {
				t.Errorf("seed %d, reader %d: live %d, later %d, want %d of %d", seed, i, live[i].at, late.at, until[i], len(log))
			}
		}
	}
}

// A log that somebody else makes up does not give a reader that runs a key
// of theirs.
func TestAMadeUpKeyIsSeen(t *testing.T) {
	mine, thief := reader(t), reader(t)
	a, theirs := For(app, owner, mine), For(app, owner, thief)
	keys, _ := a.Readers([]Public{mine.Public()})
	take(t, a, keys)
	// They have a log of their own, and turn its second key into one for a.
	for _, who := range [][]Public{{thief.Public(), mine.Public()}, {thief.Public()}} {
		keys, err := theirs.Readers(who)
		if err != nil {
			t.Fatal(err)
		}
		take(t, theirs, keys)
	}
	forged, err := theirs.grant(1, theirs.keys[1], []Public{mine.Public(), thief.Public()})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := a.Open(chain.Entry{Seq: 1, Sender: owner, Data: forged}); !errors.Is(err, ErrNoKey) {
		t.Errorf("it is taken: %v", err)
	}
	if len(a.keys) != 1 {
		t.Error("it seals with their key")
	}
}

// A key that cannot be opened is repaired by naming the reader again.
func TestABrokenGrant(t *testing.T) {
	mine, node := reader(t), reader(t)
	a := For(app, owner, mine)
	one, _ := a.Readers([]Public{mine.Public(), node.Public()})
	one = slices.Clone(one)
	one[len(one)-1] ^= 1
	take(t, a, one)
	again, err := a.grant(0, a.keys[0], []Public{node.Public()})
	if err != nil {
		t.Fatal(err)
	}
	b := For(app, owner, node)
	if _, _, err := b.Open(chain.Entry{Sender: owner, Data: one}); !errors.Is(err, ErrNoKey) {
		t.Fatal(err)
	}
	b.Find([]chain.Entry{{Seq: 0, Sender: owner, Data: one}, {Seq: 1, Sender: owner, Data: again}})
	take(t, b, one)
}

// Nothing but a first entry in the open makes an app a public one.
func TestWhatMakesAnAppPublic(t *testing.T) {
	mine := reader(t)
	a := For(app, owner, mine)
	keys, _ := a.Readers([]Public{mine.Public()})
	for name, e := range map[string]chain.Entry{
		"keys of somebody else": {Sender: other, Data: keys},
		"keys that are cut off": {Sender: owner, Data: keys[:len(keys)-1]},
		"one that is sealed":    {Sender: owner, Data: make([]byte, lost)},
	} {
		if name == "one that is sealed" {
			e.Data[0] = opSealed
		}
		l := For(app, owner, mine)
		if _, _, err := l.Open(e); !errors.Is(err, ErrBad) {
			t.Fatalf("%s: %v", name, err)
		}
		if _, err := l.Seal(other, []byte("\x01secret")); !errors.Is(err, ErrOpen) {
			t.Errorf("%s: what follows goes out in the open: %v", name, err)
		}
	}
	l := For(app, owner, mine)
	if _, _, err := l.Open(chain.Entry{Sender: other, Data: []byte("\x01open")}); err != nil {
		t.Fatal(err)
	}
	if b, err := l.Seal(other, []byte("\x01x")); err != nil || string(b) != "\x01x" {
		t.Errorf("a public app: %q, %v", b, err)
	}
}

// The chain takes back a key that was seen further on, and has another.
func TestAKeyThatIsTakenBack(t *testing.T) {
	mine, node := reader(t), reader(t)
	a, b := For(app, owner, mine), For(app, owner, node)
	only := []Public{mine.Public()}
	both := append(slices.Clone(only), node.Public())
	entry := func(seq uint64, who []Public) chain.Entry {
		t.Helper()
		keys, err := a.Readers(who)
		if err != nil || keys == nil {
			t.Fatal(err)
		}
		return chain.Entry{Seq: seq, Sender: owner, Data: keys}
	}
	first := entry(0, both)
	take(t, a, first.Data)
	take(t, b, first.Data)
	b.Find([]chain.Entry{entry(1, only)}) // this one goes away again
	second := entry(1, only)
	if _, _, err := b.Open(second); !errors.Is(err, ErrNoKey) {
		t.Fatal(err)
	}
	take(t, a, second.Data)
	named := entry(2, both)
	b.Find([]chain.Entry{second, named})
	if _, _, err := b.Open(second); err != nil {
		t.Errorf("it does not go on: %v", err)
	}
}
