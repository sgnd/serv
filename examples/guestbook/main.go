//go:build wasip1

// Guestbook is a small app for serv: visitors sign it, anyone can read it.
// Its whole state lives in the key-value service, so it lives on the chain.
//
// A request is "<path>\n<body>":
//
//	sign\n<message>   adds a message, answers with its number (a write)
//	list\n            answers with every message (a query)
//	count\n           answers with the number of messages (a query)
package main

import (
	"bytes"
	"encoding/hex"
	"strconv"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() { serv.Serve(handle) }

func main() {}

func handle(req []byte) []byte {
	path, body, _ := bytes.Cut(req, []byte("\n"))
	switch string(path) {
	case "sign":
		if len(body) == 0 || len(body) > 280 {
			return []byte("error: a message is 1 to 280 bytes")
		}
		n := count() + 1
		sender := serv.Sender()
		line := strconv.FormatUint(serv.Now(), 10) + " " + hex.EncodeToString(sender[:]) + " " + string(body)
		serv.Set("msg/"+strconv.Itoa(n), []byte(line))
		serv.Set("count", []byte(strconv.Itoa(n)))
		return []byte(strconv.Itoa(n))
	case "list":
		var out []byte
		for i := 1; i <= count(); i++ {
			if line, ok := serv.Get("msg/" + strconv.Itoa(i)); ok {
				out = append(append(out, line...), '\n')
			}
		}
		return out
	case "count":
		return []byte(strconv.Itoa(count()))
	case "crash":
		serv.Set("count", []byte("999")) // must never be kept: the call fails
		panic("crash requested")
	default:
		return []byte("error: unknown path " + string(path))
	}
}

func count() int {
	v, _ := serv.Get("count")
	n, _ := strconv.Atoi(string(v)) // no count yet reads as 0
	return n
}
