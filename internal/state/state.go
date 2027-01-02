// Package state is the deterministic machine behind every serv service.
// Key-value store, cache, queue and blob store are all views of one flat map
// that is changed only by log entries. Two machines that apply the same
// entries hold the same map and report the same root.
package state

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"slices"
	"strings"
	"syscall"

	"github.com/sgnd/serv/internal/chain"
)

// Operations. The first byte of an entry names the operation; the fields
// follow, each as a uvarint length and its bytes. A TTL is a bare uvarint.
const (
	OpKVSet     byte = 1  // key, value
	OpKVDel     byte = 2  // key
	OpCacheSet  byte = 3  // key, value, ttl seconds
	OpQueuePush byte = 4  // queue name, message
	OpQueuePop  byte = 5  // queue name
	OpBlobPut   byte = 6  // data
	OpAppChunk  byte = 7  // SHA-256 of the whole code, where in it the part begins (uvarint), the part
	OpAppCommit byte = 8  // SHA-256 of the whole code, its size (uvarint); makes it the app
	OpCall      byte = 9  // request for the app
	OpSitePut   byte = 10 // path, content type, SHA-256 of each blob the file is made of
	OpSiteDel   byte = 11 // path
	OpSQL       byte = 12 // SQL statements, arguments as a JSON array (may be empty)
	OpRedis     byte = 13 // how many commands of Redis; for each how many words, and the words
	OpDatabase  byte = 14 // the container of a Postgres the app brought (may be empty), all that one connection to it says
)

const (
	MaxKey      = 256
	MaxValue    = 48 << 10
	MaxApp      = 128 << 20 // code of one app
	MaxAppValue = 1 << 20   // one value an app stores
)

var (
	ErrBadEntry  = errors.New("bad entry")
	ErrBadApp    = errors.New("app code does not match its hash")
	ErrNoApp     = errors.New("no app is deployed")
	ErrAppFailed = errors.New("app failed")
	ErrSQL       = errors.New("SQL failed")
)

// ErrOtherDeploy is a part or a commit of a deploy that is not the one being
// written: another deploy began after it, or it never began. It changes
// nothing.
var ErrOtherDeploy = errors.New("another deploy began after this one, or this one was not begun")

// SQLEngine is the SQL service: a database that is one image of bytes. Like
// a Runner it must be deterministic. On an error Exec changes nothing.
type SQLEngine interface {
	// work is how much the statements took, in thousands of steps of the
	// database: the same on every node.
	Exec(image []byte, now uint64, sql string, args []byte) (newImage, answer []byte, work uint64, err error)
	Query(image []byte, now uint64, sql string, args []byte) (answer []byte, work uint64, err error)
	// Columns tells the columns one statement answers with, without
	// running it. reads is false for a statement that would write.
	Columns(image []byte, now uint64, sql string) (columns []string, reads bool, work uint64, err error)
}

// Runner runs the code of an app for one request. It must be deterministic:
// the same code, request and stored values give the same answer and the same
// writes on every node.
type Runner interface {
	Run(codeHash [32]byte, code []byte, req Request, store Store) ([]byte, error)
}

// Request is what an app is told about one call.
type Request struct {
	Time    uint64        // block time of the entry, or the node's clock for a query
	Sender  chain.Address // account that sent the entry; zero for a query
	Payload []byte
	// Container is where the database is that a connection goes to: see
	// Connector.
	Container string
	// Headers are the headers of the request the node passes on, one
	// "name: value" line each, names in lower case (see ValidHeaders).
	Headers []byte
	// Query is set for a question: what the app changes while it answers
	// is not kept, in its stored values or anywhere else.
	Query bool
}

// Starter is a Runner that wants to know when code becomes the app, to
// start it once and keep it running. now is the block time. It reports
// whether what it changed in store is to be kept; like Run it must do the
// same on every node.
type Starter interface {
	Start(codeHash [32]byte, code []byte, now uint64, store Store) bool
}

// Connector is a Runner whose apps can bring a database of their own. Connect
// is Run for one connection to it: the payload of the request is all the
// client says, and the answer all the database says until it ends the
// connection. The request names the container of the database; a name that is
// empty stands for the only one there is, and fails when there are more.
type Connector interface {
	Connect(codeHash [32]byte, code []byte, req Request, store Store) ([]byte, error)
}

// Keeper is a Runner that keeps the app running between calls. Process is
// a hash of all that is kept, or nil when nothing is. It is stored after
// every call that counts, so that nodes whose apps differ in memory differ
// in their state root.
type Keeper interface {
	Process() []byte
}

// Store is the key-value service as an app sees it during one call. Writes
// take effect only when the call succeeds.
type Store interface {
	Get(key string) ([]byte, bool)
	Set(key string, value []byte) error
	Del(key string) error
}

// Lister is a Store that can tell which keys there are. The Store of a
// call is one.
type Lister interface {
	// Keys returns the keys that start with prefix, in order, and how
	// many keys were looked at to find them.
	Keys(prefix string) (keys []string, looked int)
}

// Services is a Store with the other services an app of WebAssembly reaches.
// The Store of a call is one. What is written takes effect only when the call
// succeeds, and the time is that of the call.
type Services interface {
	Store
	// Shared is Get for who does not change the value: it is not copied.
	// CacheGet, QueuePop and BlobGet give what is held in the same way.
	Shared(key string) ([]byte, bool)
	// List calls yield with the keys that start with prefix and come after
	// the key after, in order, until it returns false. It returns how many
	// keys were looked at for that, the same on every node.
	List(prefix, after string, yield func(key string) bool) (looked int)
	// CacheGet gives the cached value of key until it runs out.
	CacheGet(key string) ([]byte, bool)
	// CacheSet keeps value under key for ttl seconds.
	CacheSet(key string, value []byte, ttl uint64) error
	// QueuePush puts a message at the end of a queue.
	QueuePush(name string, message []byte) error
	// QueuePop takes the first message of a queue; ok is false when there is
	// none. A message longer than room is given and stays in the queue.
	QueuePop(name string, room int) (message []byte, ok bool, err error)
	// BlobGet gives the data whose SHA-256 is sum.
	BlobGet(sum [32]byte) ([]byte, bool)
	// BlobPut keeps data and gives its SHA-256.
	BlobPut(data []byte) (sum [32]byte, err error)
}

// SQLStore is the SQL service as an app sees it during one call. The Store
// of a call is one; on a machine without a SQL service every statement
// fails. What Exec writes
// takes effect only when the call succeeds.
type SQLStore interface {
	Store
	SQLQuery(sql string, args []byte) (answer []byte, err error)
	SQLExec(sql string, args []byte) (answer []byte, err error)
	// SQLSize is the size of the database in bytes, as the call sees it.
	SQLSize() int
	// SQLWork is the work of the statements since it was asked last.
	SQLWork() uint64
}

// Prefixes of the flat map. A NUL separates the prefix from the key, and a
// queue name from its index, so names must not contain NUL.
const (
	pKV    = "k\x00"
	pCache = "c\x00" // value: expiry (8 bytes) ‖ data
	pQueue = "q\x00" // key: name ‖ NUL ‖ index (8 bytes)
	pMeta  = "m\x00" // value: head index (8 bytes) ‖ tail index (8 bytes) ‖ expiry (8 bytes, when it has one)
	pBlob  = "b\x00" // key: sha256 of the data
	pApp   = "a\x00" // keys: parts (the code being written: its hash ‖ how many parts ‖ their size), part and a number, code, hash
	pSite  = "s\x00" // key: path; value: length of the content type (1 byte) ‖ content type ‖ blob hashes
	pRedis = "r\x00" // hashes, sets and sorted sets: kind (1 byte) ‖ expiry (8 bytes) ‖ items as two fields each
	pSQL   = "d\x00" // key: "main"; value: the image of the database
)

// Machine holds the state of one app. The zero value is an empty machine.
// It is not safe for concurrent use.
type Machine struct {
	// Runner runs app code. A machine without one refuses OpCall.
	Runner Runner
	// SQL is the SQL service. A machine without one refuses OpSQL.
	SQL SQLEngine
	// TellSQL is set when somebody wants to know what an entry changes in the
	// SQL database: see Changes. Each write to it is then carried out twice. It
	// changes nothing else of what comes of an entry.
	TellSQL bool

	data flat
	// seq is the number of the entry that is carried out, or was last.
	seq uint64
	// before is the code that was the app before the one that is. It follows
	// from the log as data does, and is not in the root: a log from before
	// there was a rollback keeps its root.
	before version
	// changes is for who runs the machine, and no part of the state.
	changes SQLChanges
}

// Pictured is a Runner that keeps something between calls. Picture is a
// Runner that answers questions as this one would now, at the same time as
// this one goes on.
type Pictured interface {
	Picture() Runner
}

// Picture is the machine as it is now, for questions: it stays as it is
// while the machine goes on. It is made at once, however much there is.
func (m *Machine) Picture() *Machine {
	p := *m
	if r, ok := m.Runner.(Pictured); ok {
		p.Runner = r.Picture()
	}
	return &p
}

// Result is what an applied entry gave back to its sender.
type Result struct {
	Value []byte // popped message, or blob hash
	Found bool   // false when a pop found the queue empty
}

func EncodeKVSet(key string, value []byte) []byte {
	return field(field([]byte{OpKVSet}, []byte(key)), value)
}

func EncodeKVDel(key string) []byte { return field([]byte{OpKVDel}, []byte(key)) }

func EncodeCacheSet(key string, value []byte, ttl uint64) []byte {
	return binary.AppendUvarint(field(field([]byte{OpCacheSet}, []byte(key)), value), ttl)
}

func EncodeQueuePush(name string, msg []byte) []byte {
	return field(field([]byte{OpQueuePush}, []byte(name)), msg)
}

func EncodeQueuePop(name string) []byte { return field([]byte{OpQueuePop}, []byte(name)) }

func EncodeBlobPut(data []byte) []byte { return field([]byte{OpBlobPut}, data) }

// EncodeApp gives the entries that make code the app, in the order they are
// written: its parts, then the commit.
func EncodeApp(code []byte) [][]byte {
	sum := sha256.Sum256(code)
	var entries [][]byte
	for i, part := range slices.Collect(slices.Chunk(code, MaxValue)) {
		entries = append(entries, EncodeAppChunk(sum, uint64(i)*MaxValue, part))
	}
	return append(entries, EncodeAppCommit(sum, uint64(len(code))))
}

// EncodeAppChunk is the part of the code of hash sum that begins at offset.
// A part at offset 0 begins a deploy.
func EncodeAppChunk(sum [32]byte, offset uint64, part []byte) []byte {
	return field(binary.AppendUvarint(field([]byte{OpAppChunk}, sum[:]), offset), part)
}

// EncodeAppCommit makes the code of hash sum and size bytes the app, once
// all its parts came.
func EncodeAppCommit(sum [32]byte, size uint64) []byte {
	return binary.AppendUvarint(field([]byte{OpAppCommit}, sum[:]), size)
}

func EncodeCall(payload, headers []byte) []byte {
	return field(field([]byte{OpCall}, payload), headers)
}

// EncodeDatabase is one connection to the Postgres an app brought, in the
// container of this name (see Connector): all that the client says, from its
// greeting to its end.
func EncodeDatabase(container string, said []byte) []byte {
	return field(field([]byte{OpDatabase}, []byte(container)), said)
}

// MaxHeaders is the most bytes of headers a request carries.
const MaxHeaders = 8 << 10

// ValidHeaders reports whether headers are lines "name: value\n", with a
// name of lower-case letters, digits and hyphens that starts with a letter,
// and a value without control characters and without a space at either end.
func ValidHeaders(headers []byte) bool {
	return validHeaders(headers, false)
}

// ValidRequestHeaders is ValidHeaders for the headers of a request, which
// anyone who can write the log can write: no name comes twice, and none is
// a name the node itself gives an app (serv-sender, serv-time), one that
// says how the request is framed, or one a program would take for a
// setting (proxy). An app is only ever given headers that pass.
func ValidRequestHeaders(headers []byte) bool {
	return validHeaders(headers, true)
}

func validHeaders(headers []byte, ofRequest bool) bool {
	if len(headers) > MaxHeaders {
		return false
	}
	seen := map[string]bool{}
	for len(headers) > 0 {
		line, rest, found := bytes.Cut(headers, []byte("\n"))
		name, value, ok := bytes.Cut(line, []byte(": "))
		if !found || !ok || len(name) == 0 || name[0] < 'a' || name[0] > 'z' {
			return false
		}
		if len(value) > 0 && (value[0] == ' ' || value[len(value)-1] == ' ') {
			return false
		}
		if ofRequest {
			n := string(name)
			if seen[n] || strings.HasPrefix(n, "serv-") || n == "content-length" || n == "transfer-encoding" || n == "connection" || n == "proxy" {
				return false
			}
			seen[n] = true
		}
		for _, c := range name {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return false
			}
		}
		for _, c := range value {
			if c < ' ' || c == 0x7f {
				return false
			}
		}
		headers = rest
	}
	return true
}

// EncodeSitePut makes path a file of the site. The file is the blobs named
// by parts, one after another; they must be in the blob store already.
func EncodeSitePut(path, contentType string, parts [][32]byte) []byte {
	hashes := make([]byte, 0, len(parts)*32)
	for _, p := range parts {
		hashes = append(hashes, p[:]...)
	}
	return field(field(field([]byte{OpSitePut}, []byte(path)), []byte(contentType)), hashes)
}

// EncodeSQL runs SQL statements that may write. args is a JSON array bound to
// the parameters of the statement, or empty.
func EncodeSQL(sql string, args []byte) []byte {
	return field(field([]byte{OpSQL}, []byte(sql)), args)
}

func EncodeSiteDel(path string) []byte { return field([]byte{OpSiteDel}, []byte(path)) }

func field(b, f []byte) []byte {
	return append(binary.AppendUvarint(b, uint64(len(f))), f...)
}

// Apply changes the state by one log entry. An entry that cannot be decoded
// changes nothing and returns ErrBadEntry: the log may hold anything, and
// every machine must treat a bad entry the same way.
//
// An entry that was carried out then takes values out of the state that ran
// out by its time: expireEach at most, and as many more as it added that will
// run out. So what ran out goes faster than it comes, and no entry does much
// more work than it is paid for. Only the log says what goes and when. An entry
// that was refused or failed takes out nothing.
func (m *Machine) Apply(e chain.Entry) (Result, error) {
	had := m.data.ends.len
	m.changes = SQLChanges{}
	res, err := m.carryOut(e)
	if err == nil {
		m.data.expire(e.Time, expireEach+max(0, m.data.ends.len-had))
	}
	return res, err
}

func (m *Machine) carryOut(e chain.Entry) (Result, error) {
	m.seq = e.Seq
	if len(e.Data) == 0 {
		return Result{}, fmt.Errorf("%w: empty", ErrBadEntry)
	}
	r := reader{b: e.Data[1:]}
	switch e.Data[0] {
	case OpKVSet, OpKVDel, OpCacheSet, OpQueuePush, OpQueuePop, OpBlobPut:
		return serve(m, e.Time, e.Data)
	case OpRedis:
		return m.applyRedis(e)
	case OpSitePut:
		path, ctype, hashes := r.name(), r.bytes(255, "content type"), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		if len(hashes)%32 != 0 {
			return Result{}, fmt.Errorf("%w: blob hashes are not a multiple of 32 bytes", ErrBadEntry)
		}
		for h := range slices.Chunk(hashes, 32) {
			if _, ok := m.data.get(pBlob + string(h)); !ok {
				return Result{}, fmt.Errorf("%w: site file names a blob that is not stored", ErrBadEntry)
			}
		}
		m.set(pSite+path, append(append([]byte{byte(len(ctype))}, ctype...), hashes...))
	case OpSiteDel:
		path := r.name()
		if !r.done() {
			return Result{}, r.fail()
		}
		m.data.del(pSite + path)
	case OpSQL:
		sql, args := r.value(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		if m.SQL == nil {
			return Result{}, fmt.Errorf("%w: this machine has no SQL service", ErrSQL)
		}
		was := m.data.at(pSQL + "main")
		image, answer, _, err := m.SQL.Exec(was, e.Time, string(sql), args)
		if err != nil {
			return Result{}, fmt.Errorf("%w: %v", ErrSQL, err)
		}
		if m.TellSQL && !bytes.Equal(was, image) {
			m.changes = m.rows(was, e.Time, string(sql), args, maxTold)
		}
		m.set(pSQL+"main", image)
		return Result{Value: answer, Found: true}, nil
	case OpAppChunk:
		sum, offset, part := r.hash(), r.uvarint(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		if len(part) == 0 {
			return Result{}, fmt.Errorf("%w: a part of the app code is empty", ErrBadEntry)
		}
		d, _ := m.deploying()
		if offset == 0 { // a deploy begins: what an earlier one left is dropped
			m.dropParts()
			d = deploying{sum: sum}
		} else if d.sum != sum || d.size != offset {
			return Result{}, ErrOtherDeploy
		}
		if d.size+uint64(len(part)) > MaxApp {
			return Result{}, fmt.Errorf("%w: app code above %d bytes", ErrBadEntry, MaxApp)
		}
		m.set(partKey(d.many), part)
		d.many, d.size = d.many+1, d.size+uint64(len(part))
		m.set(pApp+"parts", binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(d.sum[:], d.many), d.size))
	case OpAppCommit:
		want, size := r.hash(), r.uvarint()
		if !r.done() {
			return Result{}, r.fail()
		}
		d, ok := m.deploying()
		if !ok || d.sum != want || d.size != size {
			return Result{}, ErrOtherDeploy
		}
		code := make([]byte, 0, d.size)
		for i := range d.many {
			code = append(code, m.data.at(partKey(i))...)
		}
		m.dropParts()
		sum := sha256.Sum256(code)
		if sum != want {
			return Result{}, ErrBadApp
		}
		if err := m.take(sum, code, e.Time); err != nil {
			return Result{}, err
		}
		sum, _ = m.AppHash()
		return Result{Value: sum[:], Found: true}, nil
	case OpCall:
		payload, headers := r.value(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		if !ValidRequestHeaders(headers) {
			return Result{}, fmt.Errorf("%w: headers are not lines of a name and a value, or name what a request cannot set", ErrBadEntry)
		}
		out, err := m.call(Request{Time: e.Time, Sender: e.Sender, Payload: payload, Headers: headers}, true, false)
		if err != nil {
			return Result{}, err
		}
		return Result{Value: out, Found: true}, nil
	case OpDatabase:
		container, said := string(r.container()), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		out, err := m.call(Request{Time: e.Time, Sender: e.Sender, Container: container, Payload: said}, true, true)
		if err != nil {
			return Result{}, err
		}
		return Result{Value: out, Found: true}, nil
	default:
		return Result{}, fmt.Errorf("%w: unknown operation %d", ErrBadEntry, e.Data[0])
	}
	return Result{Found: true}, nil
}

// Check says whether data has a form that Apply takes. An entry that does
// not does nothing on any node, and is still paid for: a node checks before
// it sends one. What depends on the state, such as whether the blobs a file
// of the site names are stored, is left to Apply. Check refuses nothing
// that Apply takes (FuzzCheckAgreesWithApply).
func Check(data []byte) error {
	if len(data) == 0 {
		return fmt.Errorf("%w: empty", ErrBadEntry)
	}
	r := reader{b: data[1:]}
	switch data[0] {
	case OpKVSet, OpQueuePush:
		r.name()
		r.value()
	case OpKVDel, OpQueuePop, OpSiteDel:
		r.name()
	case OpCacheSet:
		r.name()
		r.value()
		r.uvarint()
	case OpBlobPut:
		r.value()
	case OpDatabase:
		r.container()
		r.value()
	case OpRedis:
		decodeRedis(&r)
	case OpSitePut:
		r.name()
		r.bytes(255, "content type")
		if hashes := r.value(); r.done() && len(hashes)%32 != 0 {
			return fmt.Errorf("%w: blob hashes are not a multiple of 32 bytes", ErrBadEntry)
		}
	case OpSQL:
		r.value()
		r.value()
	case OpAppChunk:
		r.hash()
		r.uvarint()
		if part := r.value(); r.done() && len(part) == 0 {
			return fmt.Errorf("%w: a part of the app code is empty", ErrBadEntry)
		}
	case OpAppCommit:
		r.hash()
		r.uvarint()
	case OpCall:
		r.value()
		if headers := r.value(); r.done() && !ValidRequestHeaders(headers) {
			return fmt.Errorf("%w: headers are not lines of a name and a value, or name what a request cannot set", ErrBadEntry)
		}
	default:
		return fmt.Errorf("%w: unknown operation %d", ErrBadEntry, data[0])
	}
	if !r.done() {
		return r.fail()
	}
	return nil
}

// values is the flat map: that of a machine, or as one call sees it.
type values interface {
	get(key string) ([]byte, bool)
	put(key string, value []byte)
	del(key string)
	// drop takes out the messages of a queue that ran out, however many: see
	// flat.drop. Its meta is for who calls it.
	drop(name string)
	// begin is the position at which a queue that is not there begins. It is
	// another one in every entry of the log, so a queue that went and was filled
	// again does not look like the one before: see redisMark. An entry has room
	// for 2^32 positions, far more than it can fill. Pushes at the front go below
	// it, and after 2^32 entries the numbers come again: both do no harm, since
	// nothing of an older queue of the name is there when one begins.
	begin() uint64
}

func (m *Machine) get(key string) ([]byte, bool) { return m.data.get(key) }
func (m *Machine) put(key string, value []byte)  { m.set(key, value) }
func (m *Machine) del(key string)                { m.data.del(key) }
func (m *Machine) drop(name string)              { m.data.drop(name) }
func (m *Machine) begin() uint64                 { return m.seq << 32 }

// serve carries out an entry for the key-value store, the cache, the queue
// or the blobs at the time now.
func serve(d values, now uint64, data []byte) (Result, error) {
	r := reader{b: data[1:]}
	switch data[0] {
	case OpKVSet:
		key, val := r.name(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		d.put(pKV+key, val)
	case OpKVDel:
		key := r.name()
		if !r.done() {
			return Result{}, r.fail()
		}
		d.del(pKV + key)
	case OpCacheSet:
		key, val, ttl := r.name(), r.value(), r.uvarint()
		if !r.done() {
			return Result{}, r.fail()
		}
		expiry := now + ttl
		if expiry < now {
			expiry = ^uint64(0)
		}
		d.put(pCache+key, append(binary.BigEndian.AppendUint64(nil, expiry), val...))
	case OpQueuePush:
		name, msg := r.name(), r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		if ranOut(d, name, now) { // as if it was taken out already
			d.drop(name)
			d.del(pMeta + name)
		}
		head, tail, expiry := queueBounds(d, name, now)
		d.put(queueKey(name, tail), msg)
		meta, _ := d.get(pMeta + name)
		d.put(pMeta+name, withSign(queueMeta(head, tail+1, expiry), queueSign(meta)))
	case OpQueuePop:
		name := r.name()
		if !r.done() {
			return Result{}, r.fail()
		}
		head, tail, expiry := queueBounds(d, name, now)
		if head == tail {
			return Result{}, nil
		}
		k := queueKey(name, head)
		msg, _ := d.get(k)
		d.del(k)
		if head++; head == tail { // an empty queue is one that is not there
			d.del(pMeta + name)
			return Result{Value: msg, Found: true}, nil
		}
		meta, _ := d.get(pMeta + name)
		d.put(pMeta+name, withSign(queueMeta(head, tail, expiry), queueSign(meta)))
		return Result{Value: msg, Found: true}, nil
	case OpBlobPut:
		data := r.value()
		if !r.done() {
			return Result{}, r.fail()
		}
		sum := sha256.Sum256(data)
		d.put(pBlob+string(sum[:]), data)
		return Result{Value: sum[:], Found: true}, nil
	}
	return Result{Found: true}, nil
}

// SiteFile is one file of the site as the state holds it.
type SiteFile struct {
	ContentType string
	Parts       [][32]byte // blobs the file is made of, in order
}

// Site returns the file of the site at path.
func (m *Machine) Site(path string) (SiteFile, bool) {
	v, ok := m.data.get(pSite + path)
	if !ok {
		return SiteFile{}, false
	}
	n := int(v[0])
	f := SiteFile{ContentType: string(v[1 : 1+n])}
	for h := range slices.Chunk(v[1+n:], 32) {
		f.Parts = append(f.Parts, [32]byte(h))
	}
	return f, true
}

// SiteData returns the content of the file of the site at path, in its parts.
// They are the memory of the machine, which no one changes: a file can name
// one blob many times and be far larger than what is stored of it.
func (m *Machine) SiteData(path string) (parts [][]byte, contentType string, ok bool) {
	f, ok := m.Site(path)
	if !ok {
		return nil, "", false
	}
	for _, p := range f.Parts {
		parts = append(parts, m.data.at(pBlob+string(p[:])))
	}
	return parts, f.ContentType, true
}

// deploying is the code of a deploy that began and was not committed: its
// hash, and how many of its parts came and their size.
type deploying struct {
	sum        [32]byte
	many, size uint64
}

// deploying tells which code is being written, if any.
func (m *Machine) deploying() (deploying, bool) {
	v, ok := m.data.get(pApp + "parts")
	if !ok {
		return deploying{}, false
	}
	return deploying{sum: [32]byte(v), many: binary.BigEndian.Uint64(v[32:]), size: binary.BigEndian.Uint64(v[40:])}, true
}

// PartsOf tells how many of the first entries of EncodeApp(code) need not be
// written: the deploy that began last is of this code, and broke off after
// them. It is 0 when there is no such deploy, or a part is not that of code.
func (m *Machine) PartsOf(code []byte) int {
	d, ok := m.deploying()
	size := uint64(len(code))
	if !ok || d.sum != sha256.Sum256(code) || d.many > (size+MaxValue-1)/MaxValue || d.size != min(d.many*MaxValue, size) {
		return 0
	}
	i := uint64(0)
	for part := range slices.Chunk(code, MaxValue) {
		if i == d.many {
			break
		}
		if !bytes.Equal(m.data.at(partKey(i)), part) {
			return 0
		}
		i++
	}
	return int(d.many)
}

// dropParts drops the parts of the code being written.
func (m *Machine) dropParts() {
	d, _ := m.deploying()
	for i := range d.many {
		m.data.del(partKey(i))
	}
	m.data.del(pApp + "parts")
}

func partKey(i uint64) string {
	return pApp + "part" + string(binary.BigEndian.AppendUint64(nil, i))
}

// SitePaths lists the files of the site, sorted.
func (m *Machine) SitePaths() []string {
	var paths []string
	for k := range m.data.from(pSite) {
		paths = append(paths, k[len(pSite):])
	}
	return paths
}

// HasBlob reports whether the blob with this SHA-256 is stored.
func (m *Machine) HasBlob(sum [32]byte) bool {
	_, ok := m.data.get(pBlob + string(sum[:]))
	return ok
}

// Query asks the app a question. Whatever the app writes is thrown away.
func (m *Machine) Query(payload, headers []byte, now uint64) ([]byte, error) {
	if !ValidRequestHeaders(headers) {
		return nil, fmt.Errorf("%w: headers are not lines of a name and a value, or name what a request cannot set", ErrBadEntry)
	}
	return m.call(Request{Time: now, Payload: payload, Headers: headers}, false, false)
}

// AskDatabase is one connection to the app's own database, as EncodeDatabase
// is, whose changes are thrown away.
func (m *Machine) AskDatabase(container string, said []byte, now uint64) ([]byte, error) {
	return m.call(Request{Time: now, Container: container, Payload: said}, false, true)
}

// SQLColumns tells the columns a statement answers with and whether it only
// reads, without running it.
func (m *Machine) SQLColumns(sql string, now uint64) (columns []string, reads bool, err error) {
	if m.SQL == nil {
		return nil, false, fmt.Errorf("%w: this machine has no SQL service", ErrSQL)
	}
	if columns, reads, _, err = m.SQL.Columns(m.data.at(pSQL+"main"), now, sql); err != nil {
		return nil, false, fmt.Errorf("%w: %w", ErrSQL, err)
	}
	return columns, reads, nil
}

// SQLQuery answers a SQL question as JSON. It cannot change the database.
func (m *Machine) SQLQuery(sql string, args []byte, now uint64) ([]byte, error) {
	if m.SQL == nil {
		return nil, fmt.Errorf("%w: this machine has no SQL service", ErrSQL)
	}
	out, _, err := m.SQL.Query(m.data.at(pSQL+"main"), now, sql, args)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrSQL, err) // the engine's own error stays to be asked for
	}
	return out, nil
}

// AppHash returns the SHA-256 of the deployed app code.
func (m *Machine) AppHash() ([32]byte, bool) {
	h, ok := m.data.get(pApp + "hash")
	if !ok {
		return [32]byte{}, false
	}
	return [32]byte(h), true
}

// AppCode returns the deployed app code. It is not to be changed.
func (m *Machine) AppCode() ([]byte, bool) { return m.data.get(pApp + "code") }

// ErrThisComputer is in what a runner panics with when this computer failed
// it, and not the app: another node goes on, so this one must stop.
var ErrThisComputer = errors.New("this computer failed")

// OfThisComputer panics again when a panic says that this computer failed,
// such as for want of memory: another node goes on, so this one must stop
// and not answer something else.
func OfThisComputer(p any) {
	var system syscall.Errno
	if err, ok := p.(error); ok && (errors.As(err, &system) || errors.Is(err, ErrThisComputer)) {
		panic(p)
	}
}

// run runs the app's code. Code that makes the runner panic is a failed
// call like any other: it must not take the node down.
func run(r func([32]byte, []byte, Request, Store) ([]byte, error), hash [32]byte, code []byte, req Request, store Store) (out []byte, err error) {
	defer func() {
		if p := recover(); p != nil {
			OfThisComputer(p)
			out, err = nil, errors.New("the app's code broke the runner")
		}
	}()
	return r(hash, code, req, store)
}

// call runs the app. Its writes are kept only when commit is set and the app
// did not fail, so a failed call leaves the state untouched on every node.
// With database set it is a connection to the database the app brought.
func (m *Machine) call(req Request, commit, database bool) ([]byte, error) {
	hash, ok := m.AppHash()
	if !ok {
		return nil, ErrNoApp
	}
	if m.Runner == nil {
		return nil, fmt.Errorf("%w: this machine has no runner", ErrAppFailed)
	}
	ask := m.Runner.Run
	if database {
		c, ok := m.Runner.(Connector)
		if !ok {
			return nil, fmt.Errorf("%w: it has no database of its own", ErrAppFailed)
		}
		ask = c.Connect
	}
	req.Query = !commit
	tx := &overlay{m: m, writes: make(map[string][]byte), now: req.Time}
	if commit {
		tx.steps = m.steps()
	}
	out, err := run(ask, hash, m.data.at(pApp+"code"), req, tx)
	if err != nil {
		return nil, fmt.Errorf("%w: %v", ErrAppFailed, err)
	}
	if commit {
		tx.commit()
		if k, ok := m.Runner.(Keeper); ok {
			if sum := k.Process(); sum != nil {
				m.set(pApp+"process", sum)
			}
		}
	}
	return out, nil
}

func checkAppKey(key string) error {
	if len(key) == 0 || len(key) > MaxKey {
		return fmt.Errorf("key must be 1 to %d bytes", MaxKey)
	}
	return nil
}

// KV returns the value stored under key.
func (m *Machine) KV(key string) ([]byte, bool) {
	v, ok := m.data.get(pKV + key)
	return bytes.Clone(v), ok
}

// Cache returns the cached value of key while now (seconds) is before its expiry.
func (m *Machine) Cache(key string, now uint64) ([]byte, bool) {
	v, ok := cached(m, key, now)
	return bytes.Clone(v), ok
}

// cached gives the value as it is held: it is not to be changed.
func cached(d values, key string, now uint64) ([]byte, bool) {
	v, ok := d.get(pCache + key)
	if !ok || now >= binary.BigEndian.Uint64(v) {
		return nil, false
	}
	return v[8:], true
}

// CacheExpiry returns the second at which the cached value of key runs out.
func (m *Machine) CacheExpiry(key string) (uint64, bool) { return cacheExpiry(m, key) }

func cacheExpiry(d values, key string) (uint64, bool) {
	v, ok := d.get(pCache + key)
	if !ok {
		return 0, false
	}
	return binary.BigEndian.Uint64(v), true
}

// QueueLen returns the number of messages waiting in the queue now.
func (m *Machine) QueueLen(name string, now uint64) uint64 { return queueLen(m, name, now) }

func queueLen(d values, name string, now uint64) uint64 {
	head, tail, _ := queueBounds(d, name, now)
	return tail - head
}

// Blob returns the data whose SHA-256 is sum.
func (m *Machine) Blob(sum [32]byte) ([]byte, bool) {
	v, ok := m.data.get(pBlob + string(sum[:]))
	return bytes.Clone(v), ok
}

// Root is a hash of the whole state, but for the code that ran before (see
// Before). Equal roots mean equal state.
func (m *Machine) Root() chain.Hash {
	h := sha256.New()
	var n [binary.MaxVarintLen64]byte
	for k, v := range m.data.from("") {
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(k)))])
		h.Write([]byte(k))
		h.Write(n[:binary.PutUvarint(n[:], uint64(len(v)))])
		h.Write(v)
	}
	return chain.Hash(h.Sum(nil))
}

func (m *Machine) set(k string, v []byte) {
	m.data.set(k, bytes.Clone(v))
}

func queueKey(name string, i uint64) string {
	return string(binary.BigEndian.AppendUint64([]byte(pQueue+name+"\x00"), i))
}

// queueBounds tells where a queue begins and ends, and the second at which
// it runs out. One that ran out is as one that is not there: it is empty, at
// the place where a new one begins.
func queueBounds(d values, name string, now uint64) (head, tail, expiry uint64) {
	v, ok := d.get(pMeta + name)
	if !ok {
		return d.begin(), d.begin(), never
	}
	if expiry = endOf(pMeta+name, v); now >= expiry {
		return d.begin(), d.begin(), never
	}
	return binary.BigEndian.Uint64(v), binary.BigEndian.Uint64(v[8:]), expiry
}

// queueMeta is what is stored of these three, for a queue that is not empty: of
// an empty one nothing is stored.
func queueMeta(head, tail, expiry uint64) []byte {
	v := binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, head), tail)
	if expiry != never {
		v = binary.BigEndian.AppendUint64(v, expiry)
	}
	return v
}

// queueSign is what Redis commands keep behind the meta of a queue: 8 bytes
// that change with every change they make, since they use a place again.
func queueSign(meta []byte) []byte {
	if len(meta) == 32 {
		return meta[24:]
	}
	return nil
}

// withSign puts them there.
func withSign(meta, sign []byte) []byte {
	if len(sign) == 0 {
		return meta
	}
	if len(meta) == 16 {
		meta = binary.BigEndian.AppendUint64(meta, never)
	}
	return append(meta, sign...)
}

// reader decodes the fields of an entry and remembers the first failure.
type reader struct {
	b   []byte
	err string
}

func (r *reader) uvarint() uint64 {
	if r.err != "" {
		return 0
	}
	v, n := binary.Uvarint(r.b)
	if n <= 0 {
		r.err = "truncated number"
		return 0
	}
	r.b = r.b[n:]
	return v
}

func (r *reader) bytes(limit int, what string) []byte {
	n := r.uvarint()
	if r.err != "" {
		return nil
	}
	if n > uint64(limit) {
		r.err = what + " too long"
		return nil
	}
	if n > uint64(len(r.b)) {
		r.err = "truncated " + what
		return nil
	}
	f := r.b[:n]
	r.b = r.b[n:]
	return f
}

// name reads a key or queue name: 1 to MaxKey bytes, no NUL.
func (r *reader) name() string {
	f := r.bytes(MaxKey, "name")
	if r.err == "" && (len(f) == 0 || bytes.IndexByte(f, 0) >= 0) {
		r.err = "name is empty or holds NUL"
	}
	return string(f)
}

func (r *reader) container() []byte { return r.bytes(MaxKey, "name of a container") }

func (r *reader) value() []byte { return r.bytes(MaxValue, "value") }

// hash reads a SHA-256.
func (r *reader) hash() [32]byte {
	f := r.bytes(32, "hash")
	if r.err == "" && len(f) != 32 {
		r.err = "hash is not 32 bytes"
	}
	if r.err != "" {
		return [32]byte{}
	}
	return [32]byte(f)
}

func (r *reader) done() bool {
	if r.err == "" && len(r.b) != 0 {
		r.err = "trailing bytes"
	}
	return r.err == ""
}

func (r *reader) fail() error { return fmt.Errorf("%w: %s", ErrBadEntry, r.err) }

// start tells a runner that code became the app. A runner that panics has
// not started it; the calls that follow say so.
func start(s Starter, hash [32]byte, code []byte, now uint64, store Store) (keep bool) {
	defer func() {
		if p := recover(); p != nil {
			OfThisComputer(p)
			keep = false
		}
	}()
	return s.Start(hash, code, now, store)
}
