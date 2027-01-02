//go:build wasip1

// Package serv is what an app written in Go uses to talk to serv.
//
// An app is built as a WebAssembly reactor and exports serv_call:
//
//	//go:wasmexport serv_call
//	func call() { serv.Serve(handle) }
//
//	func main() {}
//
// Build it with:
//
//	GOOS=wasip1 GOARCH=wasm go build -buildmode=c-shared -o app.wasm .
//
// An app whose new code wants the data in another shape also exports
// serv_migrate: see Migrate.
//
// Every node must get the same result from a request, and serv gives an app
// nothing that could differ: the time it reads is that of the request, its
// clock counts the steps of the call and moves to the end of a sleep, and its
// random numbers come from the request, so they are the same on every node
// and not for secrets. A NaN it stores, or looks at bit by bit, is
// 0x7ff8000000000000, or 0x7fc00000 as a float32.
//
// A request may take 500 million steps, a step being 64 plain instructions;
// host calls, SQL and random bytes cost steps too. Calls may go 32 MiB of
// frames deep, and memory is 128 MiB. A request that runs longer or calls
// deeper fails, the same way on every node, and changes nothing.
package serv

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"errors"
	"iter"
	"strconv"
	"strings"
	"unsafe"
)

//go:wasmimport serv request
func hostRequest(ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv headers
func hostHeaders(ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv respond
func hostRespond(ptr unsafe.Pointer, size uint32)

//go:wasmimport serv now
func hostNow() int64

//go:wasmimport serv sender
func hostSender(ptr unsafe.Pointer)

//go:wasmimport serv kv_get
func hostKVGet(kptr unsafe.Pointer, klen uint32, ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv kv_set
func hostKVSet(kptr unsafe.Pointer, klen uint32, vptr unsafe.Pointer, vlen uint32)

//go:wasmimport serv kv_del
func hostKVDel(kptr unsafe.Pointer, klen uint32)

//go:wasmimport serv kv_list
func hostKVList(pptr unsafe.Pointer, plen uint32, aptr unsafe.Pointer, alen uint32, ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv cache_get
func hostCacheGet(kptr unsafe.Pointer, klen uint32, ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv cache_set
func hostCacheSet(kptr unsafe.Pointer, klen uint32, vptr unsafe.Pointer, vlen uint32, ttl uint64)

//go:wasmimport serv queue_push
func hostQueuePush(nptr unsafe.Pointer, nlen uint32, vptr unsafe.Pointer, vlen uint32)

//go:wasmimport serv queue_pop
func hostQueuePop(nptr unsafe.Pointer, nlen uint32, ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv blob_get
func hostBlobGet(sptr unsafe.Pointer, ptr unsafe.Pointer, size uint32) int64

//go:wasmimport serv blob_put
func hostBlobPut(ptr unsafe.Pointer, size uint32, sptr unsafe.Pointer)

//go:wasmimport serv sql
func hostSQL(write uint32, sptr unsafe.Pointer, slen uint32, aptr unsafe.Pointer, alen uint32) int64

//go:wasmimport serv sql_result
func hostSQLResult(ptr unsafe.Pointer, size uint32) int64

// Serve reads the request, runs handle and sends its answer.
func Serve(handle func(request []byte) []byte) {
	req := fetch(func(buf []byte) int64 { return hostRequest(ptr(buf), uint32(len(buf))) })
	out := handle(req)
	hostRespond(ptr(out), uint32(len(out)))
}

// Migrate runs step, the migration step of the app: what changes the stored
// data for new code. The app exports it beside serv_call:
//
//	//go:wasmexport serv_migrate
//	func migrate() { serv.Migrate(step) }
//
// Every node runs it once at each deploy of the code, before the code answers
// its first request, and also when the same code is deployed again: so step
// looks first at what is done already. It may use all that a request may, and
// take 5,000 million steps. There is no request: Sender is all zero, and Now is
// the time of the block.
//
// When step gives an error, panics or takes too long, nothing it wrote is kept
// and the code before stays the app. Who deploys is told the error.
func Migrate(step func() error) {
	if err := step(); err != nil {
		reason := []byte(err.Error())
		hostRespond(ptr(reason), uint32(len(reason)))
		panic("the migration step gave an error")
	}
}

// Request is an HTTP request for the app.
type Request struct {
	Method string
	Path   string // without the query
	Query  string // after the "?", not decoded
	Body   []byte
	// Header holds the headers the node passes on, by name in lower case:
	// host, accept, authorization, content-type, cookie, if-none-match,
	// origin, x-csrf-token, x-requested-with.
	Header map[string]string
}

// Response is the app's answer to an HTTP request.
type Response struct {
	Status int
	Type   string // content type, on one line
	Body   []byte
	// Header are more headers of the answer, such as {"location", "/"} or
	// {"set-cookie", "a=b"}: a name of letters, digits and hyphens that starts
	// with a letter, and a value on one line.
	Header [][2]string
}

// Text is a plain text answer.
func Text(status int, body string) Response {
	return Response{Status: status, Type: "text/plain; charset=utf-8", Body: []byte(body)}
}

// ServeHTTP is Serve for an app that answers HTTP requests. A GET or HEAD is
// a question: whatever the app stores while answering it is dropped. Every
// other method is written to the chain first.
func ServeHTTP(handle func(Request) Response) {
	Serve(func(raw []byte) []byte {
		line, body, _ := bytes.Cut(raw, []byte("\n"))
		method, target, _ := strings.Cut(string(line), " ")
		path, query, _ := strings.Cut(target, "?")
		header := map[string]string{}
		lines := fetch(func(buf []byte) int64 { return hostHeaders(ptr(buf), uint32(len(buf))) })
		for line := range strings.SplitSeq(string(lines), "\n") {
			if name, value, ok := strings.Cut(line, ": "); ok {
				header[name] = value
			}
		}
		r := handle(Request{Method: method, Path: path, Query: query, Body: body, Header: header})
		if r.Status < 200 || r.Status > 599 {
			r.Status = 500
		}
		out := []byte(strconv.Itoa(r.Status) + "\n")
		for _, h := range append([][2]string{{"content-type", r.Type}}, r.Header...) {
			if !headerName(h[0]) {
				return []byte("500 text/plain; charset=utf-8\nthe app set a header whose name is not letters, digits and hyphens\n")
			}
			if strings.ContainsFunc(h[1], func(c rune) bool { return c < ' ' || c == 0x7f }) {
				// A line end in a header would be a second header, or the end of them.
				return []byte("500 text/plain; charset=utf-8\nthe app set a header with a control character\n")
			}
			out = append(out, strings.ToLower(h[0])+": "+strings.TrimSpace(h[1])+"\n"...)
		}
		if ctype := strings.TrimSpace(r.Type); len(r.Header) == 0 && ctype != "" { // the short form
			return append([]byte(strconv.Itoa(r.Status)+" "+ctype+"\n"), r.Body...)
		}
		return append(append(out, '\n'), r.Body...)
	})
}

// headerName reports whether a node takes name, in lower case, as that of a
// header.
func headerName(name string) bool {
	for i, c := range name {
		letter := c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
		if !letter && (i == 0 || (c < '0' || c > '9') && c != '-') {
			return false
		}
	}
	return name != ""
}

// Now is the block time of the request in seconds. For a query it is the
// node's clock.
func Now() uint64 { return uint64(hostNow()) }

// Sender is the account that sent the request; all zero for a query.
func Sender() [20]byte {
	var a [20]byte
	hostSender(unsafe.Pointer(&a[0]))
	return a
}

// Get returns the value stored under key.
func Get(key string) ([]byte, bool) {
	k := []byte(key)
	return find(func(buf []byte) int64 { return hostKVGet(ptr(k), uint32(len(k)), ptr(buf), uint32(len(buf))) })
}

// Set stores value under key. It takes effect when the call ends without a failure.
func Set(key string, value []byte) {
	k := []byte(key)
	hostKVSet(ptr(k), uint32(len(k)), ptr(value), uint32(len(value)))
}

// Del removes key.
func Del(key string) {
	k := []byte(key)
	hostKVDel(ptr(k), uint32(len(k)))
}

// Keys gives the keys that start with prefix and come after the key after, in
// the order of their bytes; an empty after starts at the first. To go on in
// another request, give the last key of this one as after. The keys are read
// in parts as the loop goes on, so a loop that ends early does not pay for the
// rest. Each part costs steps for every key and every write of this call
// before it: list first, then write, where you can.
func Keys(prefix, after string) iter.Seq[string] {
	return func(yield func(string) bool) {
		p, last := []byte(prefix), []byte(after)
		buf := make([]byte, 4096)
		for {
			n := hostKVList(ptr(p), uint32(len(p)), ptr(last), uint32(len(last)), ptr(buf), uint32(len(buf)))
			if n == 0 {
				return
			}
			for part := buf[:n]; len(part) > 0; {
				end := 2 + int(binary.LittleEndian.Uint16(part))
				last = append(last[:0], part[2:end]...)
				part = part[end:]
				if !yield(string(last)) {
					return
				}
			}
		}
	}
}

// CacheGet returns the cached value of key, until it runs out.
func CacheGet(key string) ([]byte, bool) {
	k := []byte(key)
	return find(func(buf []byte) int64 { return hostCacheGet(ptr(k), uint32(len(k)), ptr(buf), uint32(len(buf))) })
}

// CacheSet keeps value under key for ttl seconds after Now, at least 1. The
// cache is apart from what Set stores. A key is 1 to 256 bytes, none of them
// 0, and a value at most 48 KiB; with others the call fails.
func CacheSet(key string, value []byte, ttl uint64) {
	k := []byte(key)
	hostCacheSet(ptr(k), uint32(len(k)), ptr(value), uint32(len(value)), ttl)
}

// QueuePush puts message at the end of a queue. The name of a queue is 1 to 256
// bytes, none of them 0, and a message at most 48 KiB; with others the call
// fails.
func QueuePush(name string, message []byte) {
	q := []byte(name)
	hostQueuePush(ptr(q), uint32(len(q)), ptr(message), uint32(len(message)))
}

// QueuePop takes the first message of a queue; it returns false when there is
// none. In a question the message stays in the queue, as all else does.
func QueuePop(name string) ([]byte, bool) {
	q := []byte(name)
	return find(func(buf []byte) int64 { return hostQueuePop(ptr(q), uint32(len(q)), ptr(buf), uint32(len(buf))) })
}

// BlobGet returns the blob whose SHA-256 is sum: one that BlobPut kept, or one
// that came from outside, such as a part of a file of the app's site.
func BlobGet(sum [32]byte) ([]byte, bool) {
	return find(func(buf []byte) int64 { return hostBlobGet(unsafe.Pointer(&sum[0]), ptr(buf), uint32(len(buf))) })
}

// BlobPut keeps data as a blob and returns its SHA-256, the address BlobGet
// finds it by. The same data is kept once. A blob is at most 48 KiB, with more
// the call fails: keep a larger file as several.
func BlobPut(data []byte) (sum [32]byte) {
	hostBlobPut(ptr(data), uint32(len(data)), unsafe.Pointer(&sum[0]))
	return sum
}

// Exec runs SQL that writes to the app's database: one statement with
// args for its parameters ("?"), or several without. It answers JSON:
// {"changes":n,"last_insert_rowid":id}, with "columns" and "rows" when the
// statement has a RETURNING. What it writes takes effect when
// the call ends without a failure.
//
// An argument is nil, a bool, a string, a whole number or a float; they go
// as JSON. A float with a whole value arrives as a whole number, a number
// above the largest int64 as a float, and bytes as text in base64: for
// exact bytes, encode them yourself and say so in the statement.
func Exec(statement string, args ...any) ([]byte, error) { return sql(1, statement, args) }

// Query runs one SQL statement that reads and answers JSON:
// {"columns":[...],"rows":[[...],...]}.
func Query(statement string, args ...any) ([]byte, error) { return sql(0, statement, args) }

func sql(write uint32, statement string, args []any) ([]byte, error) {
	var encoded []byte
	if len(args) > 0 {
		var err error
		if encoded, err = json.Marshal(args); err != nil {
			return nil, err
		}
	}
	s := []byte(statement)
	n := hostSQL(write, ptr(s), uint32(len(s)), ptr(encoded), uint32(len(encoded)))
	failed := n < 0
	if failed {
		n = -1 - n
	}
	out := make([]byte, n)
	hostSQLResult(ptr(out), uint32(len(out)))
	if failed {
		return nil, errors.New(string(out))
	}
	return out, nil
}

// fetch calls get with a buffer, and again with a larger one when the value
// did not fit. get returns the full length of the value.
func fetch(get func(buf []byte) int64) []byte {
	buf := make([]byte, 1024)
	n := get(buf)
	if n > int64(len(buf)) {
		buf = make([]byte, n)
		n = get(buf)
	}
	return buf[:n]
}

// find is fetch for a value that may not be there: get returns a number below
// 0 then.
func find(get func(buf []byte) int64) ([]byte, bool) {
	found := false
	v := fetch(func(buf []byte) int64 {
		n := get(buf)
		found = n >= 0
		return max(n, 0)
	})
	return v, found
}

// ptr is the address of b's first byte. The host reads nothing when b is empty.
func ptr(b []byte) unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(b)) }
