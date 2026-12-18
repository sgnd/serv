package seal

import (
	"bytes"
	"encoding/binary"
	"errors"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/sgnd/serv/internal/chain"
)

var (
	owner = chain.Address{1}
	other = chain.Address{2}
	app   = chain.AppID{3}
)

func reader(t *testing.T) *Private {
	t.Helper()
	p, err := New()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func take(t *testing.T, l *Log, keys []byte) {
	t.Helper()
	if _, ok, err := l.Open(chain.Entry{Sender: owner, Data: keys}); ok || err != nil {
		t.Fatalf("the keys: %v, %v", ok, err)
	}
}

func sealed(t *testing.T, l *Log, sender chain.Address, data string) []byte {
	t.Helper()
	b, err := l.Seal(sender, []byte(data))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestOnlyReadersOpenAnEntry(t *testing.T) {
	mine, node, stranger := reader(t), reader(t), reader(t)
	a, b := For(app, owner, mine), For(app, owner, node)
	if b, err := a.Seal(owner, []byte("\x01x")); !errors.Is(err, ErrOpen) {
		t.Errorf("nobody said it is public: %q, %v", b, err)
	}
	a.Public()
	if got := sealed(t, a, owner, "\x01public"); string(got) != "\x01public" || a.Private() {
		t.Errorf("a public app writes %q", got)
	}
	keys, err := a.Readers([]Public{mine.Public(), node.Public(), node.Public()})
	if err != nil {
		t.Fatal(err)
	}
	take(t, a, keys)
	take(t, b, keys)
	if !a.Private() {
		t.Error("it is not private")
	}
	for _, text := range []string{"", "\x01coffee", strings.Repeat("\x01coffee", 5000), strings.Repeat("x", MaxData)} {
		e := chain.Entry{Sender: other, Data: sealed(t, a, other, text)}
		if len(e.Data) > chain.MaxEntrySize || bytes.Contains(e.Data, []byte("coffee")) {
			t.Errorf("%d bytes, or it can be read", len(e.Data))
		}
		if got, ok, err := b.Open(e); !ok || err != nil || string(got) != text {
			t.Errorf("the node opens %d bytes of %d, %v", len(got), len(text), err)
		}
	}
	if bytes.Equal(sealed(t, a, owner, "same"), sealed(t, a, owner, "same")) {
		t.Error("the same data looks the same")
	}
	if _, err := a.Seal(owner, make([]byte, MaxData+1)); !errors.Is(err, chain.ErrEntryTooLarge) {
		t.Errorf("too much: %v", err)
	}
	for name, l := range map[string]*Log{"a stranger": For(app, owner, stranger), "nobody": For(app, owner, nil)} {
		if _, _, err := l.Open(chain.Entry{Sender: owner, Data: keys}); !errors.Is(err, ErrNoKey) || errors.Is(err, ErrBad) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// What anybody but a writer of the app makes of an entry does nothing.
func TestEntriesThatDoNothing(t *testing.T) {
	mine := reader(t)
	fresh := func() (*Log, []byte) {
		l := For(app, owner, mine)
		keys, err := l.Readers([]Public{mine.Public()})
		if err != nil {
			t.Fatal(err)
		}
		take(t, l, keys)
		return l, keys
	}
	l, keys := fresh()
	good := sealed(t, l, owner, "\x01hello")
	changed := func(at int) []byte {
		b := bytes.Clone(good)
		b[at] ^= 1
		return b
	}
	_, otherKeys := fresh()
	elsewhere := For(chain.AppID{9}, owner, mine)
	moreKeys, _ := elsewhere.Readers([]Public{mine.Public()})
	take(t, elsewhere, moreKeys)
	for name, e := range map[string]chain.Entry{
		"sent again by another account": {Sender: other, Data: good},
		"not sealed":                    {Sender: owner, Data: []byte("\x01hello")},
		"nothing":                       {Sender: owner},
		"another number":                {Sender: owner, Data: changed(4)},
		"other random bytes":            {Sender: owner, Data: changed(6)},
		"a changed byte":                {Sender: owner, Data: changed(len(good) - 20)},
		"cut off":                       {Sender: owner, Data: good[:lost-1]},
		"of another app":                {Sender: owner, Data: sealed(t, elsewhere, owner, "\x01hello")},
		"keys of somebody else":         {Sender: other, Data: keys},
		"another key of that number":    {Sender: owner, Data: otherKeys},
		"keys that are cut off":         {Sender: owner, Data: keys[:len(keys)-1]},
		"keys for nobody":               {Sender: owner, Data: keys[:keysHead]},
	} {
		if _, ok, err := l.Open(e); ok || !errors.Is(err, ErrBad) {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
	}
	if got, ok, err := l.Open(chain.Entry{Sender: owner, Data: good}); !ok || err != nil || string(got) != "\x01hello" {
		t.Errorf("after all that: %q, %v", got, err)
	}
	// Another app that has the same data key does not take it either.
	twin := For(chain.AppID{9}, owner, mine)
	twin.keys = slices.Clone(l.keys)
	if _, ok, err := twin.Open(chain.Entry{Sender: owner, Data: good}); ok || !errors.Is(err, ErrBad) {
		t.Errorf("an entry of another app with the same data key: %v, %v", ok, err)
	}
	if _, ok, err := For(app, owner, mine).Open(chain.Entry{Sender: owner, Data: good}); ok || !errors.Is(err, ErrBad) {
		t.Errorf("before the keys: %v", err)
	}
	if _, _, err := For(app, owner, mine).Open(chain.Entry{Seq: 1, Sender: owner, Data: keys}); !errors.Is(err, ErrBad) {
		t.Errorf("a public app becomes private: %v", err)
	}
	// The check value is one that others would not have.
	wrong := bytes.Clone(keys)
	wrong[10] ^= 1
	if _, _, err := For(app, owner, mine).Open(chain.Entry{Sender: owner, Data: wrong}); !errors.Is(err, ErrNoKey) {
		t.Errorf("another key than the rest: %v", err)
	}
}

// With a new data key, who is left out reads nothing that comes after it.
func TestAReaderIsTakenOff(t *testing.T) {
	mine, node := reader(t), reader(t)
	a, b := For(app, owner, mine), For(app, owner, node)
	one, _ := a.Readers([]Public{mine.Public(), node.Public()})
	take(t, a, one)
	take(t, b, one)
	before := a.Cover()([32]byte{7})
	if b.Cover()([32]byte{7}) != before {
		t.Error("two readers cannot compare")
	}
	late := sealed(t, b, other, "\x01late")
	two, err := a.Readers([]Public{mine.Public()})
	if err != nil {
		t.Fatal(err)
	}
	take(t, a, two)
	if _, _, err := b.Open(chain.Entry{Sender: owner, Data: two}); !errors.Is(err, ErrNoKey) {
		t.Errorf("it goes on: %v", err)
	}
	e := chain.Entry{Sender: owner, Data: sealed(t, a, owner, "\x01after")}
	if _, ok, _ := b.Open(e); ok {
		t.Error("it reads what came after it")
	}
	if _, ok, err := a.Open(chain.Entry{Sender: other, Data: late}); ok || !errors.Is(err, ErrOld) {
		t.Errorf("it writes with the old key: %v", err)
	}
	if a.Cover()([32]byte{7}) == before {
		t.Error("who was taken off can check a guess")
	}
	if before == [32]byte{7} {
		t.Error("the value is told")
	}
}

// Who is named later reads the whole log, also what was written with keys of
// before; who is named in between and taken off again does not go on.
func TestAReaderIsNamedLater(t *testing.T) {
	mine, node, late := reader(t), reader(t), reader(t)
	a := For(app, owner, mine)
	var log []chain.Entry
	add := func(data []byte) {
		t.Helper()
		e := chain.Entry{Seq: uint64(len(log)), Sender: owner, Data: data}
		log = append(log, e)
		if _, _, err := a.Open(e); err != nil {
			t.Fatal(err)
		}
	}
	readers := func(list ...*Private) {
		t.Helper()
		var all []Public
		for _, p := range list {
			all = append(all, p.Public())
		}
		keys, err := a.Readers(all)
		if err != nil || keys == nil {
			t.Fatalf("%d bytes, %v", len(keys), err)
		}
		add(keys)
	}
	readers(mine, node)
	add(sealed(t, a, owner, "\x01one"))
	readers(mine)
	add(sealed(t, a, owner, "\x01two"))
	readers(node, mine)
	add(sealed(t, a, owner, "\x01three"))
	readers(mine, late)
	add(sealed(t, a, owner, "\x01four"))
	if keys, err := a.Readers([]Public{late.Public(), mine.Public()}); keys != nil || err != nil {
		t.Errorf("the same readers again write %d bytes, %v", len(keys), err)
	}
	if n := len(a.keys); n != 3 {
		t.Errorf("%d data keys; only who is taken off makes a new one", n)
	}
	for name, c := range map[string]struct {
		who  *Private
		want string
	}{"the owner": {mine, "\x01one\x01two\x01three\x01four"}, "named last": {late, "\x01one\x01two\x01three\x01four"}, "taken off": {node, "\x01one\x01two\x01three"}, "never": {reader(t), ""}} {
		l, got := For(app, owner, c.who), ""
		for _, e := range log {
			data, ok, err := l.Open(e)
			if errors.Is(err, ErrNoKey) {
				l.Find(log[l.Seen(e.Seq):])
				data, ok, err = l.Open(e)
			}
			if err != nil {
				if !errors.Is(err, ErrNoKey) {
					t.Errorf("%s: %v", name, err)
				}
				break
			}
			if ok {
				got += string(data)
			}
		}
		if got != c.want {
			t.Errorf("%s reads %q, want %q", name, got, c.want)
		}
	}
}

func TestKeysAsText(t *testing.T) {
	p := reader(t)
	secret, err := p.Text()
	if err != nil {
		t.Fatal(err)
	}
	again, err := ParsePrivate(secret + "\n")
	if err != nil || again.Public().id != p.public.id {
		t.Fatalf("the secret one: %v", err)
	}
	pub, err := ParsePublic(p.Public().String())
	if err != nil || pub.id != p.public.id {
		t.Fatalf("the public one: %v", err)
	}
	if _, err := ParsePublic(secret); err == nil || strings.Contains(err.Error(), secret[len(PrivateMark):]) {
		t.Errorf("a secret key as a public one: %v", err)
	}
	for _, text := range []string{"", p.Public().String(), secret[:40], PrivateMark + "zz"} {
		if _, err := ParsePrivate(text); err == nil {
			t.Errorf("%.30q is taken", text)
		}
	}
	if _, err := For(app, owner, p).Readers([]Public{reader(t).Public()}); err == nil {
		t.Error("the owner locks itself out")
	}
	if _, err := For(app, owner, p).Readers(slices.Repeat([]Public{p.Public()}, MaxReaders+1)); err == nil {
		t.Error("too many readers")
	}
}

func TestSizesAreFilledUp(t *testing.T) {
	classes := map[int]bool{}
	for n := range MaxData + 1 {
		p := padded(n)
		if p < n || p > MaxData || n > 256 && p > n+n/16 {
			t.Fatalf("%d is filled up to %d", n, p)
		}
		classes[p] = true
	}
	if len(classes) > 130 {
		t.Errorf("%d sizes tell much", len(classes))
	}
	if padded(300) != padded(301) {
		t.Error("one byte more is seen")
	}
}

func FuzzOpen(f *testing.F) {
	p, err := New()
	if err != nil {
		f.Fatal(err)
	}
	l := For(app, owner, p)
	keys, _ := l.Readers([]Public{p.Public()})
	_, _, _ = l.Open(chain.Entry{Sender: owner, Data: keys})
	good, _ := l.Seal(owner, []byte("data"))
	f.Add(keys)
	f.Add(good)
	f.Fuzz(func(t *testing.T, data []byte) {
		_, ok, err := l.Open(chain.Entry{Sender: owner, Data: data})
		if ok && !bytes.Equal(data, good) || !ok && err == nil && !bytes.Equal(data, keys) {
			t.Errorf("%x is taken", data)
		}
	})
}

// sealedText seals text as it is, without the length and the filling that
// Seal puts in front: what a writer with the data key could send.
func sealedText(t testing.TB, l *Log, sender chain.Address, text []byte) []byte {
	t.Helper()
	l.mu.Lock()
	defer l.mu.Unlock()
	number := uint32(len(l.keys) - 1)
	out := make([]byte, sealHead)
	out[0] = opSealed
	binary.BigEndian.PutUint32(out[1:], number)
	aead, err := chacha20poly1305.NewX(l.keys[number][:])
	if err != nil {
		t.Fatal(err)
	}
	return aead.Seal(out, out[5:], text, l.sentBy(number, sender))
}

// A writer who has the data key says that an entry is longer than it is.
func TestALengthThatIsTooLarge(t *testing.T) {
	mine := reader(t)
	l := For(app, owner, mine)
	keys, err := l.Readers([]Public{mine.Public()})
	if err != nil {
		t.Fatal(err)
	}
	take(t, l, keys)
	for name, text := range map[string][]byte{
		"one byte more": binary.BigEndian.AppendUint32(nil, 257), // and 256 follow
		"the most":      binary.BigEndian.AppendUint32(nil, 1<<32-1),
		"no length":     nil,
		"half a length": {0, 0},
	} {
		if name != "no length" && name != "half a length" {
			text = append(text, make([]byte, 256)...)
		}
		if _, ok, err := l.Open(chain.Entry{Sender: other, Data: sealedText(t, l, other, text)}); ok || !errors.Is(err, ErrBad) {
			t.Errorf("%s: %v, %v", name, ok, err)
		}
	}
	exact := append(binary.BigEndian.AppendUint32(nil, 3), "abc"...)
	if got, ok, err := l.Open(chain.Entry{Sender: other, Data: sealedText(t, l, other, exact)}); !ok || err != nil || string(got) != "abc" {
		t.Errorf("an entry without filling: %q, %v", got, err)
	}
}

// Whatever a writer who has the data key seals, Open does not fall over, and
// gives only bytes that were sealed.
func FuzzOpenSealed(f *testing.F) {
	p, err := New()
	if err != nil {
		f.Fatal(err)
	}
	l := For(app, owner, p)
	keys, _ := l.Readers([]Public{p.Public()})
	_, _, _ = l.Open(chain.Entry{Sender: owner, Data: keys})
	f.Add(append(binary.BigEndian.AppendUint32(nil, 4), "data"...))
	f.Add(binary.BigEndian.AppendUint32(nil, 5))
	f.Add([]byte{})
	f.Fuzz(func(t *testing.T, text []byte) {
		data, ok, err := l.Open(chain.Entry{Sender: owner, Data: sealedText(t, l, owner, text)})
		switch {
		case ok && (err != nil || len(text) < 4 || !bytes.Equal(data, text[4:][:len(data)])):
			t.Errorf("%x gives %x", text, data)
		case !ok && !errors.Is(err, ErrBad):
			t.Errorf("%x: %v", text, err)
		}
	})
}
