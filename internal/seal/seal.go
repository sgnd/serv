// Package seal keeps what an app writes to its log from everybody but the
// readers its owner names. An entry is sealed before it goes to the chain
// and opened before it is applied; the state machine knows nothing of it.
//
// Each app has a data key. It is in the log too, sealed for each reader with
// a key exchange that a quantum computer does not break either (ML-KEM-768
// and X25519 together): what is on a chain can be copied today and attacked
// in twenty years.
package seal

import (
	"bytes"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"math/bits"
	"slices"
	"strings"
	"sync"

	"golang.org/x/crypto/chacha20poly1305"

	"github.com/sgnd/serv/internal/chain"
)

// The first byte of an entry of this package. The others are those of the
// state machine, which count up from 1.
const (
	opKeys   = 0xf0 // number of the data key, its check value, the key before it sealed with it, and it sealed for each reader
	opSealed = 0xf1 // number of the data key, random bytes, the sealed entry
)

const (
	keySize   = 32
	idSize    = 32
	grantSize = 1120 + keySize + 16 // what the exchange takes, the key, its tag
	beforeAt  = 1 + 4 + keySize
	keysHead  = beforeAt + chacha20poly1305.NonceSizeX + keySize + chacha20poly1305.Overhead
	sealHead  = 1 + 4 + chacha20poly1305.NonceSizeX
	lost      = sealHead + chacha20poly1305.Overhead + 4 // bytes of an entry that are not its data

	// MaxData is the most an entry holds when it is sealed.
	MaxData = chain.MaxEntrySize - lost
	// MaxReaders is the most readers of one app: their keys fit in one entry.
	MaxReaders = (chain.MaxEntrySize - keysHead) / (idSize + grantSize)
)

var (
	// ErrNoKey means that the app is private and this reader is not among
	// those who may read it. A node stops then: it must not go on as if the
	// entry did nothing, since it did something for the others.
	ErrNoKey = errors.New("the app is private, and this reading key is none of those it is open to")
	// ErrBad means that an entry does nothing, on any node: nobody who may
	// write sealed it.
	ErrBad = errors.New("bad entry")
	// ErrOld is the ErrBad of an entry that was sealed right before the app
	// got a new data key. It can be written again.
	ErrOld = fmt.Errorf("%w: sealed with a data key of before", ErrBad)
	// ErrUnsealed is the ErrBad of an entry that is not sealed in an app that
	// is private: its writer runs a serv older than v0.21.0.
	ErrUnsealed = fmt.Errorf("%w: it is not sealed, and the app is private", ErrBad)
	// ErrOpen means that an entry would go out in the open, and neither the
	// log nor who runs the node says that this app is a public one.
	ErrOpen = errors.New("nothing says yet whether the app is private: its owner writes first")
)

// Private is the key a reader opens data keys with.
type Private struct {
	key    hpke.PrivateKey
	public Public
}

// Public is what others need to make an app readable for somebody.
type Public struct {
	key hpke.PublicKey
	id  [idSize]byte
}

// The texts keys are written as begin with what they are, so that one is
// not taken for the other. Hex digits follow.
const (
	PrivateMark = "serv-read-secret-"
	publicMark  = "serv-read-public-"
)

// New makes a reading key.
func New() (*Private, error) {
	key, err := hpke.MLKEM768X25519().GenerateKey()
	if err != nil {
		return nil, err
	}
	return private(key), nil
}

func private(key hpke.PrivateKey) *Private {
	return &Private{key: key, public: public(key.PublicKey())}
}

func public(key hpke.PublicKey) Public {
	return Public{key: key, id: sha256.Sum256(key.Bytes())}
}

// Public is the part of the key that is no secret.
func (p *Private) Public() Public { return p.public }

// Text is the secret key as it is kept in a file.
func (p *Private) Text() (string, error) {
	b, err := p.key.Bytes()
	if err != nil {
		return "", err
	}
	return PrivateMark + hex.EncodeToString(b), nil
}

// ParsePrivate reads what Text wrote. An error never repeats the text.
func ParsePrivate(text string) (*Private, error) {
	b, err := unmark(text, PrivateMark, "secret")
	if err != nil {
		return nil, err
	}
	key, err := hpke.MLKEM768X25519().NewPrivateKey(b)
	if err != nil {
		return nil, errors.New("this is no secret reading key of serv")
	}
	return private(key), nil
}

// IsPrivate reports whether text is meant to be a secret key: it must not be
// shown then.
func IsPrivate(text string) bool { return strings.HasPrefix(strings.TrimSpace(text), PrivateMark) }

// String is the public key as text.
func (p Public) String() string { return publicMark + hex.EncodeToString(p.key.Bytes()) }

// Name is short, to tell keys apart.
func (p Public) Name() string { return hex.EncodeToString(p.id[:6]) }

// ParsePublic reads what String wrote.
func ParsePublic(text string) (Public, error) {
	b, err := unmark(text, publicMark, "public")
	if err != nil {
		return Public{}, err
	}
	key, err := hpke.MLKEM768X25519().NewPublicKey(b)
	if err != nil {
		return Public{}, errors.New("this is no public reading key of serv")
	}
	return public(key), nil
}

func unmark(text, mark, kind string) ([]byte, error) {
	digits, ok := strings.CutPrefix(strings.TrimSpace(text), mark)
	b, err := hex.DecodeString(digits)
	if !ok || err != nil {
		return nil, fmt.Errorf("this is no %s reading key of serv: one begins with %s", kind, mark)
	}
	return b, nil
}

// Log opens the entries of one app's log, in their order, and seals new
// ones. Its zero value is not ready; see For.
type Log struct {
	app    chain.AppID
	owner  chain.Address // only what this account says about keys counts
	reader *Private      // nil: this node reads public apps only

	mu      sync.Mutex
	public  bool                  // it may be written in the open: its first entry was, or Open was told so
	keys    [][keySize]byte       // by number; those of before stay, for who replays
	readers map[[idSize]byte]bool // who has the newest one

	// What Find saw further on in the log, for a reader that was named later
	// than at the start.
	found map[uint32]key
	seen  uint64 // up to this entry
}

// key is what the log says about a data key further on.
type key struct {
	check  []byte
	before []byte         // the key before it, sealed with it
	value  *[keySize]byte // nil: not known
}

// For returns what reads the log of app. owner is the account that created
// the app; reader may be nil for a node that has no reading key.
func For(app chain.AppID, owner chain.Address, reader *Private) *Log {
	return &Log{app: app, owner: owner, reader: reader}
}

// Public says that what the app writes may go out in the open, for as long as
// its log does not make it private.
func (l *Log) Public() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.public = true
}

// Forget has the log begin anew, for a node that reads it from its first
// entry again. Whether it may be written in the open stays as it was.
func (l *Log) Forget() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.keys, l.readers, l.found, l.seen = nil, nil, nil, 0
}

// Private reports whether the entries read so far made the app private.
func (l *Log) Private() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.keys) > 0
}

// Who are the names of the readers that have the newest data key.
func (l *Log) Who() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var names []string
	for id := range l.readers {
		names = append(names, hex.EncodeToString(id[:6]))
	}
	slices.Sort(names)
	return names
}

// Readers is the entry that opens the app to these readers and nobody else;
// nil when that is so already. The first one is the first entry of the log:
// an app that has been public stays so, since what was written can be read
// for good. When somebody is taken off the app gets a new data key. Who
// writes the entry must be a reader too: else it could not read its own app.
func (l *Log) Readers(readers []Public) ([]byte, error) {
	if l.reader == nil || !slices.ContainsFunc(readers, func(p Public) bool { return p.id == l.reader.public.id }) {
		return nil, errors.New("the one who says who may read an app must be able to read it")
	}
	if len(readers) > MaxReaders {
		return nil, fmt.Errorf("an app has at most %d readers", MaxReaders)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	named := map[[idSize]byte]bool{}
	var all, added []Public
	for _, p := range readers {
		if !named[p.id] {
			named[p.id] = true
			all = append(all, p)
			if !l.readers[p.id] {
				added = append(added, p)
			}
		}
	}
	kept := len(all) - len(added)
	if len(l.keys) > 0 && kept == len(l.readers) { // nobody is taken off
		if len(added) == 0 {
			return nil, nil
		}
		number := uint32(len(l.keys) - 1)
		return l.grant(number, l.keys[number], added)
	}
	var key [keySize]byte
	_, _ = rand.Read(key[:]) // it never fails
	return l.grant(uint32(len(l.keys)), key, all)
}

// grant is the entry that gives readers the data key of that number. l.mu is held.
func (l *Log) grant(number uint32, key [keySize]byte, readers []Public) ([]byte, error) {
	out := binary.BigEndian.AppendUint32([]byte{opKeys}, number)
	out = append(out, l.check(number, key)...)
	var before [keySize]byte // of the first one: nothing, which nobody else can see
	if number > 0 {
		before = l.keys[number-1]
	}
	aead, err := chacha20poly1305.NewX(l.derive("before", number, key))
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, chacha20poly1305.NonceSizeX)
	_, _ = rand.Read(nonce) // it never fails
	out = aead.Seal(append(out, nonce...), nonce, before[:], nil)
	for _, p := range readers {
		sealed, err := hpke.Seal(p.key, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), l.about("data key", number), key[:])
		if err != nil {
			return nil, fmt.Errorf("sealing the data key for %s: %w", p.Name(), err)
		}
		out = append(append(out, p.id[:]...), sealed...)
	}
	return out, nil
}

// Seal makes the entry that goes to the chain of data. For a public app
// that is data itself; it is ErrOpen when nothing says that it is one.
func (l *Log) Seal(sender chain.Address, data []byte) ([]byte, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case len(data) > 0 && data[0] == opKeys, len(l.keys) == 0 && l.public:
		return data, nil
	case len(l.keys) == 0:
		return nil, ErrOpen
	}
	if len(data) > MaxData {
		return nil, fmt.Errorf("%w: %d bytes, limit %d in a private app", chain.ErrEntryTooLarge, len(data), MaxData)
	}
	number := uint32(len(l.keys) - 1)
	text := make([]byte, 4+padded(len(data)))
	binary.BigEndian.PutUint32(text, uint32(len(data)))
	copy(text[4:], data)
	out := make([]byte, sealHead, lost+len(text))
	out[0] = opSealed
	binary.BigEndian.PutUint32(out[1:], number)
	_, _ = rand.Read(out[5:]) // it never fails
	aead, err := chacha20poly1305.NewX(l.keys[number][:])
	if err != nil {
		return nil, err
	}
	return aead.Seal(out, out[5:], text, l.sentBy(number, sender)), nil
}

// Open gives the data of the next entry of the log. ok is false for an entry
// that is about keys and says nothing to the app. An error that is ErrBad
// means that the entry does nothing on any node; another, that this node
// cannot go on.
func (l *Log) Open(e chain.Entry) (data []byte, ok bool, err error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	defer func() {
		// An app is private from its first entry on, or never. One that is
		// sealed or about keys, and bad, is not how a public app begins.
		if e.Seq == 0 && len(l.keys) == 0 && err == nil {
			l.public = true
		}
	}()
	first := byte(0)
	if len(e.Data) > 0 {
		first = e.Data[0]
	}
	switch {
	case first == opKeys:
		return nil, false, l.take(e)
	case first == opSealed && len(l.keys) == 0:
		return nil, false, fmt.Errorf("%w: it is sealed, and the app is public", ErrBad)
	case first == opSealed:
		data, err := l.open(e)
		return data, err == nil, err
	case len(l.keys) > 0:
		return nil, false, ErrUnsealed
	}
	return e.Data, true, nil
}

// read checks an entry about keys and gives its number. next is the number
// of the next data key; the entry may also name more readers of the one
// before it, whose check value is newest. l.mu is held.
func (l *Log) read(e chain.Entry, next uint32, newest []byte) (number uint32, err error) {
	if e.Sender != l.owner {
		return 0, fmt.Errorf("%w: only the owner says who may read an app", ErrBad)
	}
	const each = idSize + grantSize
	if n := len(e.Data) - keysHead; n < each || n%each != 0 {
		return 0, fmt.Errorf("%w: keys of %d bytes", ErrBad, len(e.Data))
	}
	number = binary.BigEndian.Uint32(e.Data[1:])
	switch {
	case number == 0 && next == 0 && e.Seq != 0: // an app is private from its first entry on, or never
		return 0, fmt.Errorf("%w: the app has been public", ErrBad)
	case number != next && number+1 != next:
		return 0, fmt.Errorf("%w: data key %d, the next one is %d", ErrBad, number, next)
	case number != next && !bytes.Equal(newest, e.Data[5:beforeAt]):
		return 0, fmt.Errorf("%w: another data key %d", ErrBad, number)
	}
	return number, nil
}

// mine is the data key as an entry gives it to this reader; nil when it
// gives none. l.mu is held.
func (l *Log) mine(number uint32, data []byte) (*[keySize]byte, error) {
	if l.reader == nil {
		return nil, nil
	}
	for grant := range slices.Chunk(data[keysHead:], idSize+grantSize) {
		if !bytes.Equal(grant[:idSize], l.reader.public.id[:]) {
			continue
		}
		b, err := hpke.Open(l.reader.key, hpke.HKDFSHA256(), hpke.ChaCha20Poly1305(), l.about("data key", number), grant[idSize:])
		if err != nil || len(b) != keySize {
			return nil, fmt.Errorf("%w: what is there for it cannot be opened", ErrNoKey)
		}
		key := [keySize]byte(b)
		if !hmac.Equal(l.check(number, key), data[5:beforeAt]) { // the others have another one
			return nil, fmt.Errorf("%w: it was given another data key than the rest", ErrNoKey)
		}
		return &key, nil
	}
	return nil, nil
}

// take notes what an entry says about who may read. l.mu is held.
func (l *Log) take(e chain.Entry) error {
	next := uint32(len(l.keys))
	var newest []byte
	if next > 0 {
		newest = l.check(next-1, l.keys[next-1])
	}
	number, err := l.read(e, next, newest)
	if err != nil {
		return err
	}
	if number == next {
		if f, seen := l.found[number]; seen && !bytes.Equal(f.check, e.Data[5:beforeAt]) { // the chain took back what it showed
			l.found, l.seen = nil, 0
		}
		key := l.found[number].value
		if key == nil {
			if key, err = l.mine(number, e.Data); err != nil {
				return err
			}
		}
		if key == nil {
			return ErrNoKey
		}
		if number > 0 { // only who has the key before it can have made this one
			before, err := l.before(number, *key, e.Data[beforeAt:keysHead])
			if err != nil || before != l.keys[number-1] {
				return fmt.Errorf("%w: data key %d does not come from the one before it; the chain may show a log that is not the real one", ErrNoKey, number)
			}
		}
		l.keys = append(l.keys, *key)
		delete(l.found, number)
		l.readers = map[[idSize]byte]bool{}
	}
	for grant := range slices.Chunk(e.Data[keysHead:], idSize+grantSize) {
		l.readers[[idSize]byte(grant)] = true
	}
	return nil
}

// before opens the data key that came before that number. l.mu is held.
func (l *Log) before(number uint32, key [keySize]byte, sealed []byte) (before [keySize]byte, err error) {
	aead, err := chacha20poly1305.NewX(l.derive("before", number, key))
	if err != nil {
		return before, err
	}
	b, err := aead.Open(nil, sealed[:chacha20poly1305.NonceSizeX], sealed[chacha20poly1305.NonceSizeX:], nil)
	if err != nil {
		return before, err
	}
	return [keySize]byte(b), nil
}

// Find looks further on in the log for the keys of a reader that Open
// answered with ErrNoKey: it may have been named later. entries follow each
// other, the first one is at Seen or before it. Then Open
// may be asked again. It does not look twice: when the chain replaces an entry
// it has seen, and no key before that one, the node has to start again.
func (l *Log) Find(entries []chain.Entry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.found == nil {
		l.found = map[uint32]key{}
	}
	for _, e := range entries {
		if e.Seq < l.seen {
			continue
		}
		l.seen = e.Seq + 1
		if len(e.Data) == 0 || e.Data[0] != opKeys {
			continue
		}
		next := uint32(len(l.keys) + len(l.found))
		var newest []byte
		switch {
		case len(l.found) > 0:
			newest = l.found[next-1].check
		case next > 0:
			newest = l.check(next-1, l.keys[next-1])
		}
		number, err := l.read(e, next, newest)
		if err != nil {
			continue
		}
		if int(number) < len(l.keys) { // more readers of a key that is known
			continue
		}
		k := l.found[number]
		if number == next {
			k = key{check: bytes.Clone(e.Data[5:beforeAt]), before: bytes.Clone(e.Data[beforeAt:keysHead])}
		}
		if k.value == nil {
			k.value, _ = l.mine(number, e.Data) // one that cannot be opened is none
		}
		l.found[number] = k
		// Who has a key has those before it.
		for k.value != nil && number > uint32(len(l.keys)) && l.found[number-1].value == nil {
			before, err := l.before(number, *k.value, k.before)
			number--
			k = l.found[number]
			if err != nil || !hmac.Equal(l.check(number, before), k.check) {
				break
			}
			k.value = &before
			l.found[number] = k
		}
	}
}

// Seen is the entry that Find has not seen yet, at from or after it.
func (l *Log) Seen(from uint64) uint64 {
	l.mu.Lock()
	defer l.mu.Unlock()
	return max(l.seen, from)
}

func (l *Log) open(e chain.Entry) ([]byte, error) {
	if len(e.Data) < lost {
		return nil, fmt.Errorf("%w: a sealed entry of %d bytes", ErrBad, len(e.Data))
	}
	number := binary.BigEndian.Uint32(e.Data[1:])
	switch newest := uint32(len(l.keys) - 1); {
	case number < newest: // who may not read any more knows it
		return nil, ErrOld
	case number > newest:
		return nil, fmt.Errorf("%w: sealed with data key %d, the app has %d", ErrBad, number, newest)
	}
	aead, err := chacha20poly1305.NewX(l.keys[number][:])
	if err != nil {
		return nil, err
	}
	text, err := aead.Open(nil, e.Data[5:sealHead], e.Data[sealHead:], l.sentBy(number, e.Sender))
	if err != nil {
		return nil, fmt.Errorf("%w: it was not sealed for this app by who sent it", ErrBad)
	}
	n := binary.BigEndian.Uint32(text)
	if uint64(n) > uint64(len(text)-4) {
		return nil, fmt.Errorf("%w: it says it has %d bytes", ErrBad, n)
	}
	return text[4:][:n], nil
}

// Cover gives what makes a value that is told to everybody, such as the root
// of the state, one that nobody can check a guess with, as the log is now:
// who was taken off cannot either. Readers at the same entry can still
// compare two of them. For a public app it is the value itself.
func (l *Log) Cover() func(value [32]byte) [32]byte {
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(l.keys) == 0 {
		return func(value [32]byte) [32]byte { return value }
	}
	number := uint32(len(l.keys) - 1)
	key := l.derive("what is told", number, l.keys[number])
	return func(value [32]byte) [32]byte {
		h := hmac.New(sha256.New, key)
		h.Write(value[:])
		return [32]byte(h.Sum(nil))
	}
}

// about binds a sealed key to what it is for.
func (l *Log) about(what string, number uint32) []byte {
	return binary.BigEndian.AppendUint32(append([]byte("serv "+what+"\x00"), l.app[:]...), number)
}

// sentBy binds an entry to its app, its key and who sends it: nobody can
// send it again as an entry of their own, or to another app.
func (l *Log) sentBy(number uint32, sender chain.Address) []byte {
	return append(l.about("entry", number), sender[:]...)
}

// check is told in the open, so that a reader sees that all have one key.
func (l *Log) check(number uint32, key [keySize]byte) []byte {
	return l.derive("check", number, key)
}

func (l *Log) derive(what string, number uint32, key [keySize]byte) []byte {
	b, err := hkdf.Key(sha256.New, key[:], nil, string(l.about(what, number)), sha256.Size)
	if err != nil {
		panic(err) // the sizes are those of this file
	}
	return b
}

// padded is the size an entry of n bytes is filled up to: at least 256
// bytes, and above that a number whose binary form has few digits that
// count. It costs at most 6.25%, and tells little about n.
func padded(n int) int {
	if n <= 256 {
		return 256
	}
	e := bits.Len(uint(n)) - 1
	low := e - bits.Len(uint(e)) // how many of the last digits are zero
	mask := 1<<low - 1
	return min((n+mask)&^mask, MaxData)
}
