package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// played is an app with a small Postgres: it answers as the real one does,
// and forgets a connection when that ends.
type played struct {
	kept, asked [][]byte // what it was told, in entries and without
	at          []string // the containers it was told
	bad         error    // an entry the log does not take
	unpaid      string
	broken      error
	greets      []byte // in place of its greeting
}

func (p *played) Unpaid() string { return p.unpaid }

func (p *played) AskDatabase(container string, said []byte) ([]byte, error) {
	p.at = append(p.at, container)
	p.asked = append(p.asked, said)
	return p.answer(said), p.broken
}

func (p *played) Write(_ context.Context, entry []byte) (state.Result, error) {
	if err := state.Check(entry); err != nil {
		p.bad = err
		return state.Result{}, err
	}
	size, n := binary.Uvarint(entry[1:])
	container, said := string(entry[1+n:][:size]), entry[1+n:][size:]
	_, n = binary.Uvarint(said)
	p.at, p.kept = append(p.at, container), append(p.kept, said[n:])
	return state.Result{Value: p.answer(said[n:]), Found: true}, p.broken
}

func (p *played) answer(said []byte) []byte {
	if p.greets != nil {
		return p.greets
	}
	out := slicesOf(message('R', "\x00\x00\x00\x00"), message('S', "server_version\x0017.12\x00"), message('Z', "I"))
	said = said[binary.BigEndian.Uint32(said):]
	open, made, failed := "I", map[string]bool{}, false
	fail := func(code string) {
		out = append(out, message('E', "SERROR\x00C"+code+"\x00\x00")...)
		failed = true
	}
	for len(said) > 0 {
		kind, body, rest, ok := frame(said)
		if !ok {
			panic("the database is told half a message")
		}
		said = rest
		name, _, _ := strings.Cut(strings.TrimPrefix(string(body), "S"), "\x00")
		switch {
		case kind == 'X':
			return out
		case kind == 'S':
			out, failed = append(out, message('Z', open)...), false
		case failed:
		case kind == 'P' && strings.Contains(string(body), "\x00wrong\x00"):
			fail("42601")
		case kind == 'P':
			made[name] = true
			out = append(out, message('1', "")...)
		case kind == 'B':
			if name = strings.Split(string(body), "\x00")[1]; !made[name] {
				fail("26000")
				continue
			}
			out = append(out, message('2', "")...)
		case kind == 'D':
			out = append(out, message('n', "")...)
		case kind == 'C':
			delete(made, name)
			out = append(out, message('3', "")...)
		case kind == 'E':
			out = append(out, message('C', "INSERT 0 1\x00")...)
		case kind == 'Q':
			switch text := string(body[:len(body)-1]); text {
			case "BEGIN":
				open = "T"
			case "wrong":
				fail("42601")
			case "SET x = 1":
				out = append(out, message('S', "x\x001\x00")...)
			}
			if !failed {
				word, _, _ := strings.Cut(string(body[:len(body)-1]), " ")
				out = append(out, message('C', word+"\x00")...)
			}
			out, failed = append(out, message('Z', open)...), false
		}
	}
	return out
}

func slicesOf(all ...[]byte) []byte { return bytes.Join(all, nil) }

// told is the answer to what a client says, each message by its letter, an
// error or a warning with its code.
func told(t testing.TB, o *Own, s OwnStore, sent ...[]byte) (answer string, last bool) {
	t.Helper()
	var out bytes.Buffer
	all := slicesOf(sent...)
	for len(all) > 0 && !last {
		var used int
		if used, last = o.Answer(context.Background(), s, &out, all); used == 0 {
			t.Fatalf("it waits for more after %q", all)
		}
		all = all[used:]
	}
	var words []string
	for rest := out.Bytes(); len(rest) > 0; {
		if rest[0] == 'N' && len(rest) == 1 {
			words, rest = append(words, "no"), nil
			continue
		}
		kind, body, next, ok := frame(rest)
		if !ok {
			t.Fatalf("half a message: %q", rest)
		}
		word := string(kind)
		if kind == 'E' || kind == 'N' {
			_, code, _ := strings.Cut(string(body), "\x00C")
			word += code[:5]
		}
		if kind == 'Z' {
			word += string(body)
		}
		words, rest = append(words, word), next
	}
	return strings.Join(words, " "), last
}

var ownHello = append(binary.BigEndian.AppendUint32([]byte{0, 0, 0, 20}, pgProtocol3), "user\x00shop\x00\x00\x00"...)

func ownGreeted(t testing.TB, s OwnStore) *Own {
	t.Helper()
	o := NewOwn("db")
	if got, last := told(t, o, s, ownHello); got != "R S ZI" || last {
		t.Fatalf("the greeting: %s, %v", got, last)
	}
	return o
}

// A simple query is one entry, and the database sees a whole connection.
func TestAMessageIsOneConnection(t *testing.T) {
	p := &played{}
	o := ownGreeted(t, p)
	if len(p.kept) != 0 || len(p.asked) != 1 {
		t.Fatalf("the greeting is %d entries and %d questions", len(p.kept), len(p.asked))
	}
	if got, _ := told(t, o, p, message('Q', "INSERT 1\x00")); got != "C ZI" {
		t.Errorf("answer: %s", got)
	}
	want := slicesOf(ownHello, message('Q', "INSERT 1\x00"), message('X', ""))
	if len(p.kept) != 1 || !bytes.Equal(p.kept[0], want) {
		t.Errorf("entries: %q, want %q", p.kept, want)
	}
	if strings.Join(p.at, " ") != "db db" {
		t.Errorf("the greeting and the query go to %q", p.at)
	}
	if got, _ := told(t, o, p, message('Q', "wrong\x00")); got != "E42601 ZI" {
		t.Errorf("an error of the database: %s", got)
	}
}

// What a session would keep is not there, and the client hears it.
func TestWhatASessionDoesNotKeep(t *testing.T) {
	p := &played{}
	o := ownGreeted(t, p)
	for sql, want := range map[string]string{
		"BEGIN":     "C E0A000 ZI", // never T: the client would take what follows for a transaction
		"SET x = 1": "N01000 C ZI", // and no word of the setting, which is gone
	} {
		if got, last := told(t, o, p, message('Q', sql+"\x00")); got != want || last {
			t.Errorf("%s: %s, want %s", sql, got, want)
		}
	}
}

// A driver prepares a statement in one message and uses it in later ones.
func TestPreparedStatementsAreSaidAgain(t *testing.T) {
	p := &played{}
	o := ownGreeted(t, p)
	parse, sync := message('P', "s1\x00INSERT\x00\x00\x00"), message('S', "")
	use := slicesOf(message('B', "\x00s1\x00\x00\x00\x00\x00\x00\x00"), message('E', "\x00\x00\x00\x00\x00"), sync)
	if got, _ := told(t, o, p, parse, message('D', "Ss1\x00"), sync); got != "1 n ZI" {
		t.Fatalf("prepared: %s", got)
	}
	if len(p.kept) != 0 {
		t.Error("what executes nothing is an entry")
	}
	for range 2 {
		if got, _ := told(t, o, p, use); got != "2 C ZI" { // no word of the statement that was said again
			t.Errorf("used: %s", got)
		}
	}
	if want := slicesOf(ownHello, parse, use, message('X', "")); len(p.kept) != 2 || !bytes.Equal(p.kept[1], want) {
		t.Errorf("entries: %q", p.kept)
	}
	if got, _ := told(t, o, p, message('C', "Ss1\x00"), sync); got != "3 ZI" {
		t.Errorf("closed: %s", got)
	}
	if got, _ := told(t, o, p, use); got != "E26000 ZI" {
		t.Errorf("used after it was closed: %s", got)
	}
	// One that was made stays, though what followed it failed.
	if got, _ := told(t, o, p, parse, message('B', "\x00none\x00"), sync); got != "1 E26000 ZI" {
		t.Errorf("made before an error: %s", got)
	}
	if got, _ := told(t, o, p, use); got != "2 C ZI" {
		t.Errorf("used after that: %s", got)
	}
}

// The statement without a name lasts until the next one or a simple query,
// as in Postgres itself.
func TestTheStatementWithoutAName(t *testing.T) {
	p := &played{}
	o := ownGreeted(t, p)
	sync := message('S', "")
	parse := func(sql string) []byte { return message('P', "\x00"+sql+"\x00\x00\x00") }
	use := slicesOf(message('B', "\x00\x00\x00\x00\x00\x00\x00\x00"), message('E', "\x00\x00\x00\x00\x00"), sync)
	for _, c := range []struct {
		name string
		sent []byte
		want string
	}{
		{"none yet", use, "E26000 ZI"},
		{"made", slicesOf(parse("INSERT"), message('D', "S\x00"), sync), "1 n ZI"},
		{"used", use, "2 C ZI"},
		{"a portal is closed", slicesOf(message('C', "P\x00"), sync), "3 ZI"},
		{"used again", use, "2 C ZI"},
		{"made and used at once", slicesOf(parse("INSERT"), use), "1 2 C ZI"},
		{"another is refused", slicesOf(parse("wrong"), sync), "E42601 ZI"},
		{"the one before is gone", use, "E26000 ZI"},
		{"made again", slicesOf(parse("INSERT"), sync), "1 ZI"},
		{"a simple query", message('Q', "INSERT 1\x00"), "C ZI"},
		{"gone after it", use, "E26000 ZI"},
		{"made once more", slicesOf(parse("INSERT"), sync), "1 ZI"},
		{"closed", slicesOf(message('C', "S\x00"), sync), "3 ZI"},
		{"gone after that", use, "E26000 ZI"},
	} {
		if got, _ := told(t, o, p, c.sent); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
	if o.size != 0 || len(o.named) != 0 {
		t.Errorf("%d statements of %d bytes stay", len(o.named), o.size)
	}
}

func TestStatementsRememberedAreBounded(t *testing.T) {
	p := &played{}
	o := ownGreeted(t, p)
	long := strings.Repeat("x", 40_000)
	for i := range 300 {
		text := ""
		if i >= 200 {
			text = long
		}
		told(t, o, p, message('P', fmt.Sprintf("s%d\x00%s\x00\x00\x00", i, text)), message('S', ""))
		size := 0
		for _, m := range o.named {
			size += len(m)
		}
		if size != o.size || size > ownMaxBytes || len(o.named) > ownMaxNamed {
			t.Fatalf("%d statements of %d bytes, counted %d", len(o.named), size, o.size)
		}
	}
}

func TestWhoIsNotGreeted(t *testing.T) {
	tls := binary.BigEndian.AppendUint32([]byte{0, 0, 0, 8}, pgSSLRequest)
	o := NewOwn("db")
	if got, last := told(t, o, &played{}, tls); got != "no" || last {
		t.Errorf("asked for TLS: %s", got)
	}
	if got, last := told(t, o, &played{}, ownHello); got != "R S ZI" || last {
		t.Errorf("after that: %s", got)
	}
	for name, c := range map[string]struct {
		p    *played
		want string
	}{
		"unpaid":        {&played{unpaid: "pay"}, "E53400"},
		"no database":   {&played{broken: errors.New("none")}, "E08006"},
		"a password":    {&played{greets: slicesOf(message('R', "\x00\x00\x00\x0a"), message('E', "C08P01\x00\x00"))}, "E28000"},
		"no such user":  {&played{greets: message('E', "SFATAL\x00C28000\x00\x00")}, "E28000"},
		"it says so":    {&played{greets: message('E', "SFATAL\x00C3D000\x00\x00")}, "E3D000"},
		"not a message": {&played{}, ""},
	} {
		hello := ownHello
		if name == "not a message" {
			hello = []byte("GET / HTTP/1.1\r\n\r\n")
		}
		o := NewOwn("db")
		if got, last := told(t, o, c.p, hello); got != c.want || !last || o.Greeted() {
			t.Errorf("%s: %q, ends %v, want %q", name, got, last, c.want)
		}
	}
}

func TestWhatEndsOrFailsAMessage(t *testing.T) {
	query := message('Q', "INSERT 1\x00")
	for name, c := range map[string]struct {
		err  error
		sent []byte
		want string
		last bool
	}{
		"the app failed":   {fmt.Errorf("%w: x", state.ErrAppFailed), query, "E58000 ZI", false},
		"it is stopped":    {Refused("pay"), query, "E53400 ZI", false},
		"not known":        {chain.ErrSent, query, "E08007 ZI", false},
		"a flush":          {nil, message('H', ""), "E0A000", true},
		"too long":         {nil, []byte{'Q', 0xff, 0, 0, 0}, "E08P01", true},
		"a sync alone":     {nil, message('S', ""), "ZI", false},
		"the rest of COPY": {nil, slicesOf(message('d', "1"), message('c', "")), "", false},
		"the end":          {nil, message('X', ""), "", true},
		"with its hello":   {nil, message('Q', strings.Repeat("x", state.MaxValue-10)+"\x00"), "E54000 ZI", false},
	} {
		p := &played{}
		o := ownGreeted(t, p)
		p.broken = c.err
		if got, last := told(t, o, p, c.sent); got != c.want || last != c.last {
			t.Errorf("%s: %q, ends %v, want %q, %v", name, got, last, c.want, c.last)
		}
	}
	p := &played{}
	o := ownGreeted(t, p)
	p.unpaid = "pay"
	if got, _ := told(t, o, p, query); got != "E53400 ZI" || len(p.kept) != 0 {
		t.Errorf("unpaid: %s, %d entries", got, len(p.kept))
	}
}

func TestAnsweredWhole(t *testing.T) {
	ready, fails := message('Z', "I"), message('E', "SFATAL\x00\x00")
	for name, c := range map[string]struct {
		said []byte
		want bool
	}{
		"nothing": {nil, false}, "ready": {ready, true}, "an error at the end": {slicesOf(ready, fails), true},
		"cut off": {slicesOf(ready, fails[:7]), false}, "rows alone": {slicesOf(ready, message('D', "\x00\x00")), false},
	} {
		if got := AnsweredWhole(c.said); got != c.want {
			t.Errorf("%s: %v", name, got)
		}
	}
}

// Whatever a client sends, nothing breaks, and an entry is a form the log takes.
func FuzzOwn(f *testing.F) {
	f.Add(slicesOf(message('P', "a\x00b\x00\x00\x00"), message('B', "\x00a\x00"), message('C', "Sa\x00"), message('S', "")))
	f.Add(slicesOf(message('D', ""), message('C', ""), message('B', ""), message('Q', "BEGIN\x00")))
	f.Fuzz(func(t *testing.T, data []byte) {
		p := &played{greets: slicesOf(message('Z', "I"), message('1', ""), message('Z', "T"))}
		o, out := NewOwn("db"), &bytes.Buffer{}
		for all := slicesOf(ownHello, data); len(all) > 0; {
			used, last := o.Answer(context.Background(), p, out, all)
			if p.bad != nil {
				t.Fatalf("an entry the log does not take: %v", p.bad)
			}
			if used == 0 || last {
				return
			}
			all = all[used:]
		}
	})
}
