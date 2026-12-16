//go:build wasip1

// Guestbook is a small app for serv: visitors sign it, anyone can read it.
// Its whole state lives in the key-value service, so it lives on the chain.
// The page that shows it is the static site in the folder site.
//
//	POST /sign    the body is the message; answers with its number
//	GET  /list    every message, one per line
//	GET  /count   the number of messages
package main

import (
	"encoding/hex"
	"strconv"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() { serv.ServeHTTP(handle) }

func main() {}

func handle(r serv.Request) serv.Response {
	switch r.Method + " " + r.Path {
	case "POST /sign":
		if len(r.Body) == 0 || len(r.Body) > 280 {
			return serv.Text(400, "a message is 1 to 280 bytes")
		}
		n := count() + 1
		sender := serv.Sender()
		line := strconv.FormatUint(serv.Now(), 10) + " " + hex.EncodeToString(sender[:]) + " " + string(r.Body)
		serv.Set("msg/"+strconv.Itoa(n), []byte(line))
		serv.Set("count", []byte(strconv.Itoa(n)))
		return serv.Text(200, strconv.Itoa(n))
	case "GET /list":
		var out []byte
		for i := 1; i <= count(); i++ {
			if line, ok := serv.Get("msg/" + strconv.Itoa(i)); ok {
				out = append(append(out, line...), '\n')
			}
		}
		return serv.Response{Status: 200, Type: "text/plain; charset=utf-8", Body: out}
	case "GET /count":
		return serv.Text(200, strconv.Itoa(count()))
	case "GET /visit": // remembers a visitor by a cookie
		if r.Header["cookie"] == "seen=1" {
			return serv.Text(200, "welcome back\n")
		}
		answer := serv.Text(200, "welcome\n")
		answer.Header = [][2]string{{"set-cookie", "seen=1; Path=/"}}
		return answer
	case "POST /crash":
		serv.Set("count", []byte("999")) // must never be kept: the call fails
		panic("crash requested")
	default:
		return serv.Text(404, "not found")
	}
}

func count() int {
	v, _ := serv.Get("count")
	n, _ := strconv.Atoi(string(v)) // no count yet reads as 0
	return n
}
