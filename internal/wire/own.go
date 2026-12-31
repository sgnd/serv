package wire

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// The Postgres an app brought itself, for a client outside the app. No
// connection stays open in the machine of the app: it would be state that
// only one node has a client for. Instead the client talks to the node, and
// what it says up to the point where it waits for an answer (a simple query,
// or the messages up to a Sync) is one request: the node puts the greeting
// of the client before it and an end after it, and the database sees a whole
// connection. That request is an entry of the log, so every node gives it to
// its own copy of the database. What a session keeps from one message to the
// next is therefore not there, and a transaction that is still open at the
// end of a message is rolled back by the database; the client is told.
//
// Prepared statements are the exception, since most drivers live by them:
// the node remembers how each was made, and says it again before it is used.

// OwnStore is what such a client works on. container names the database, as
// for state.EncodeDatabase. What it is given is all that one
// connection says, and it gives all that the database answers.
type OwnStore interface {
	// Unpaid says why the app is not served now, or nothing.
	Unpaid() string
	// AskDatabase keeps nothing of what the connection changes.
	AskDatabase(container string, said []byte) ([]byte, error)
	// Write carries out an entry of the log: see state.EncodeDatabase.
	Write(ctx context.Context, entry []byte) (state.Result, error)
}

const (
	ownMaxNamed = 256     // prepared statements the node remembers for one connection
	ownMaxBytes = 1 << 20 // and what they are long together

	ownOpen = "the transaction was still open at the end of the message, so the database rolled it back: from outside the app a transaction is one message; send BEGIN, the statements and COMMIT together, or turn autocommit on"
	ownSet  = "from outside the app a setting holds for the message it is in only"
)

var ownEnd = []byte{'X', 0, 0, 0, 4} // Terminate

// Own is one connection of a client to the Postgres of an app.
type Own struct {
	container string // where the database is

	hello []byte            // what the client said first, once it was greeted
	batch []byte            // the messages since the last answer
	uses  []string          // the statements named in batch that were made before it
	steps []step            // what batch makes and closes
	runs  bool              // something in batch is executed
	named map[string][]byte // the statements that are there: the message that made each
	size  int               // bytes in named
}

// step is a message that makes a statement, or closes one or a portal. The
// database answers each with one message, in their order.
type step struct {
	name   string // of the statement; empty is a name too
	makes  []byte // the message, when it makes one
	portal bool   // it closes a portal: there is nothing to remember
}

// NewOwn is a connection that was just made, to the database in a container.
func NewOwn(container string) *Own {
	return &Own{container: container, named: map[string][]byte{}}
}

// Greeted reports whether the client has said what it is.
func (o *Own) Greeted() bool { return o.hello != nil }

// Answer answers the first whole message of sent. It returns how many bytes
// that took (0: it is not all there yet), and whether the connection ends
// after the answer.
func (o *Own) Answer(ctx context.Context, s OwnStore, out Writer, sent []byte) (used int, last bool) {
	if !o.Greeted() {
		if len(sent) < 8 {
			return 0, false
		}
		size, code := binary.BigEndian.Uint32(sent), binary.BigEndian.Uint32(sent[4:])
		if size < 8 || size > 10_000 {
			return len(sent), true
		}
		if uint64(len(sent)) < uint64(size) {
			return 0, false
		}
		switch code {
		case pgSSLRequest, pgGSSRequest:
			_ = out.WriteByte('N')
			return int(size), false
		case pgCancel: // a message is answered before the next one is read
			return int(size), true
		}
		return int(size), !o.greet(s, out, sent[:size])
	}
	if len(sent) < 5 {
		return 0, false
	}
	size := binary.BigEndian.Uint32(sent[1:])
	if size < 4 || size > state.MaxValue {
		inform(out, 'E', "FATAL", "08P01", fmt.Sprintf("%v: a message of %d bytes; the most is %d", ErrPostgres, size, state.MaxValue))
		return len(sent), true
	}
	used = int(size) + 1
	if len(sent) < used {
		return 0, false
	}
	return used, o.message(ctx, s, out, sent[:used])
}

// greet lets the database greet the client, or refuse it.
func (o *Own) greet(s OwnStore, out Writer, hello []byte) bool {
	if why := s.Unpaid(); why != "" {
		inform(out, 'E', "FATAL", "53400", why)
		return false
	}
	answer, err := s.AskDatabase(o.container, slices.Concat(hello, ownEnd))
	if err != nil {
		inform(out, 'E', "FATAL", "08006", err.Error())
		return false
	}
	greeting, _, greeted := greetingOf(answer)
	if !greeted {
		if kind, body, _, ok := frame(answer); ok && kind == 'R' && len(body) >= 4 && binary.BigEndian.Uint32(body) != 0 {
			inform(out, 'E', "FATAL", "28000", "the database asks for a password, and it would be written to the log with every message: have pg_hba.conf trust 127.0.0.1, as that of the official image does")
			return false
		}
		_, _ = out.Write(answer) // it says why: no such user, no such database
		return false
	}
	_, _ = out.Write(greeting)
	o.hello = bytes.Clone(hello)
	return true
}

// message takes one message, and answers when the client waits for that. It
// reports whether the connection ends.
func (o *Own) message(ctx context.Context, s OwnStore, out Writer, m []byte) (last bool) {
	body := m[5:]
	switch m[0] {
	case 'X':
		return true
	case 'd', 'c', 'f': // of a COPY that the database ended already
		return false
	case 'P':
		name, _, _ := bytes.Cut(body, []byte{0})
		o.steps = append(o.steps, step{name: string(name), makes: bytes.Clone(m)})
	case 'B':
		if _, rest, ok := bytes.Cut(body, []byte{0}); ok {
			o.use(rest)
		}
	case 'D':
		if len(body) > 0 && body[0] == 'S' {
			o.use(body[1:])
		}
	case 'C':
		closes := step{portal: true}
		if len(body) > 0 && body[0] == 'S' {
			name, _, _ := bytes.Cut(body[1:], []byte{0})
			closes = step{name: string(name)}
		}
		o.steps = append(o.steps, closes)
	case 'E':
		o.runs = true
	case 'Q':
		o.runs = true
		o.batch = append(o.batch, m...)
		last = o.send(ctx, s, out)
		o.keep(step{}) // a simple query ends the statement without a name
		return last
	case 'S':
		if len(o.batch) == 0 {
			frameTo(out, 'Z', []byte{'I'})
			return false
		}
		o.batch = append(o.batch, m...)
		return o.send(ctx, s, out)
	default: // 'H' asks for an answer in the middle of a request; 'F' is a call no driver makes
		inform(out, 'E', "FATAL", "0A000", fmt.Sprintf("the message %q of the Postgres protocol is not there for a client outside the app", m[0]))
		return true
	}
	o.batch = append(o.batch, m...)
	if len(o.batch) > state.MaxValue {
		inform(out, 'E', "FATAL", "54000", fmt.Sprintf("the messages up to a Sync are more than %d bytes", state.MaxValue))
		return true
	}
	return false
}

// use notes that the batch needs the statement whose name begins text.
func (o *Own) use(text []byte) {
	raw, _, _ := bytes.Cut(text, []byte{0})
	name := string(raw)
	made := slices.ContainsFunc(o.steps, func(s step) bool { return s.name == name && !s.portal })
	if o.named[name] != nil && !made && !slices.Contains(o.uses, name) {
		o.uses = append(o.uses, name)
	}
}

// send makes the batch one request and tells the client its answer. It
// reports whether the connection ends.
func (o *Own) send(ctx context.Context, s OwnStore, out Writer) (last bool) {
	said := bytes.Clone(o.hello)
	for _, name := range o.uses {
		said = append(said, o.named[name]...)
	}
	said = slices.Concat(said, o.batch, ownEnd)
	again, steps, runs := len(o.uses), o.steps, o.runs
	o.batch, o.uses, o.steps, o.runs = nil, nil, nil, false
	if slices.ContainsFunc(steps, func(s step) bool { return s.name == "" && s.makes != nil }) {
		o.keep(step{}) // the one before is gone, also when the new one is refused
	}

	answer, code, err := o.ask(ctx, s, said, runs)
	if err != nil {
		inform(out, 'E', "ERROR", code, err.Error())
		frameTo(out, 'Z', []byte{'I'})
		return false
	}
	_, rest, greeted := greetingOf(answer)
	if !greeted { // it was greeted before: the user or the database is gone
		_, _ = out.Write(answer)
		return true
	}
	for len(rest) > 0 {
		kind, body, next, ok := frame(rest)
		if !ok {
			break // not so: see AnsweredWhole
		}
		whole := rest[:len(rest)-len(next)]
		rest = next
		switch {
		case kind == '1' && again > 0: // of a statement the client made before
			again--
		case kind == 'S': // a setting that is gone with this connection
		case kind == 'Z':
			if len(body) == 1 && body[0] != 'I' {
				inform(out, 'E', "ERROR", "0A000", ownOpen)
			}
			frameTo(out, 'Z', []byte{'I'})
			return false
		default:
			if (kind == '1' || kind == '3') && len(steps) > 0 {
				o.keep(steps[0])
				steps = steps[1:]
			}
			if kind == 'C' && string(body) == "SET\x00" {
				inform(out, 'N', "WARNING", "01000", ownSet)
			}
			_, _ = out.Write(whole)
		}
	}
	return true // the database ended the connection, and said why
}

// ask hands the database what was said. What executes nothing changes
// nothing: it is no entry of the log.
func (o *Own) ask(ctx context.Context, s OwnStore, said []byte, runs bool) (answer []byte, code string, err error) {
	if why := s.Unpaid(); why != "" {
		return nil, "53400", errors.New(why)
	}
	if len(said) > state.MaxValue {
		return nil, "54000", fmt.Errorf("the message is %d bytes with what goes with it; the most is %d", len(said), state.MaxValue)
	}
	if !runs {
		answer, err = s.AskDatabase(o.container, said)
		return answer, "58000", err
	}
	res, err := s.Write(ctx, state.EncodeDatabase(o.container, said))
	var refused Refused
	switch {
	case errors.As(err, &refused): // the app is stopped: a question of SQL is an entry too
		return nil, "53400", refused
	case err == nil:
		return res.Value, "", nil
	case errors.Is(err, state.ErrAppFailed):
		return nil, "58000", fmt.Errorf("nothing was changed: %w", err)
	case errors.Is(err, chain.ErrSent): // the code that says so to a driver
		return nil, "08007", fmt.Errorf("the outcome of the write is not known: %w", err)
	}
	return nil, "58000", fmt.Errorf("the write failed: %w", err)
}

// keep remembers a statement the database made, or forgets one it closed.
// What is too much is not remembered: the database says then that there is
// no such statement.
func (o *Own) keep(s step) {
	if s.portal {
		return
	}
	o.size -= len(o.named[s.name])
	delete(o.named, s.name)
	if s.makes != nil && len(o.named) < ownMaxNamed && o.size+len(s.makes) <= ownMaxBytes {
		o.named[s.name] = s.makes
		o.size += len(s.makes)
	}
}

// frame is the first message of what a server says.
func frame(b []byte) (kind byte, body, rest []byte, ok bool) {
	if len(b) < 5 {
		return 0, nil, b, false
	}
	size := binary.BigEndian.Uint32(b[1:])
	if size < 4 || uint64(size)+1 > uint64(len(b)) {
		return 0, nil, b, false
	}
	return b[0], b[5 : size+1], b[size+1:], true
}

// greetingOf divides what a server says after its first ReadyForQuery; ok
// is false when it did not come to that.
func greetingOf(b []byte) (greeting, rest []byte, ok bool) {
	for rest = b; ; {
		kind, _, next, whole := frame(rest)
		if !whole {
			return nil, b, false
		}
		if rest = next; kind == 'Z' {
			return b[:len(b)-len(rest)], rest, true
		}
	}
}

// AnsweredWhole reports whether what a server said on one connection is
// whole: messages, the last of which says that it is ready for more, or the
// error it ended the connection with.
func AnsweredWhole(b []byte) bool {
	last := byte(0)
	for len(b) > 0 {
		kind, _, rest, ok := frame(b)
		if !ok {
			return false
		}
		last, b = kind, rest
	}
	return last == 'Z' || last == 'E'
}

func frameTo(out Writer, kind byte, body []byte) {
	_ = out.WriteByte(kind) // an error of out shows at the flush
	_, _ = out.Write(binary.BigEndian.AppendUint32(nil, uint32(len(body)+4)))
	_, _ = out.Write(body)
}

func inform(out Writer, kind byte, severity, code, text string) {
	frameTo(out, kind, note(severity, code, text))
}
