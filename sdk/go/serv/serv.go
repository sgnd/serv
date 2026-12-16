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
// An app must not depend on the wall clock, random numbers, goroutine timing
// or map order for what it stores or answers: every node must get the same result.
package serv

import (
	"bytes"
	"strconv"
	"strings"
	"unsafe"
)

//go:wasmimport serv request
func hostRequest(ptr unsafe.Pointer, size uint32) int64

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

// Serve reads the request, runs handle and sends its answer.
func Serve(handle func(request []byte) []byte) {
	req := fetch(func(buf []byte) int64 { return hostRequest(ptr(buf), uint32(len(buf))) })
	out := handle(req)
	hostRespond(ptr(out), uint32(len(out)))
}

// Request is an HTTP request for the app.
type Request struct {
	Method string
	Path   string // without the query
	Query  string // after the "?", not decoded
	Body   []byte
}

// Response is the app's answer to an HTTP request.
type Response struct {
	Status int
	Type   string // content type
	Body   []byte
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
		r := handle(Request{Method: method, Path: path, Query: query, Body: body})
		if r.Status < 200 || r.Status > 599 {
			r.Status = 500
		}
		return append([]byte(strconv.Itoa(r.Status)+" "+r.Type+"\n"), r.Body...)
	})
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
	found := true
	v := fetch(func(buf []byte) int64 {
		n := hostKVGet(ptr(k), uint32(len(k)), ptr(buf), uint32(len(buf)))
		if n < 0 {
			found = false
			return 0
		}
		return n
	})
	return v, found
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

// ptr is the address of b's first byte. The host reads nothing when b is empty.
func ptr(b []byte) unsafe.Pointer { return unsafe.Pointer(unsafe.SliceData(b)) }
