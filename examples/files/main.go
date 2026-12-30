//go:build wasip1

// Files is a small app for serv that keeps files with the services of serv. A
// file is a blob, and a stored value under its name holds the address of it:
// the same file under two names is kept once.
//
//	POST /files/<name>        the body is the file
//	GET  /files/<name>        the file
//	GET  /files?after=<name>  the names of the next 100 files, one per line
//	GET  /latest              the name of the last file, for a minute
//	POST /next                takes the name of the next new file, first in, first out
//
// A name is kept as it stands in the path. In after it is encoded as any value
// of a query is: a % in a listed name is written %25 there, and a + %2B.
package main

import (
	"net/url"
	"strings"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() { serv.ServeHTTP(handle) }

func main() {}

const pageSize = 100

func handle(r serv.Request) serv.Response {
	name, one := strings.CutPrefix(r.Path, "/files/")
	switch {
	case r.Method == "GET" && r.Path == "/files":
		return list(r.Query)
	case r.Method == "GET" && r.Path == "/latest":
		latest, ok := serv.CacheGet("latest")
		if !ok {
			return serv.Text(404, "no file in the last minute\n")
		}
		return serv.Text(200, string(latest)+"\n")
	case r.Method == "POST" && r.Path == "/next":
		next, ok := serv.QueuePop("new")
		if !ok {
			return serv.Text(404, "no new file\n")
		}
		return serv.Text(200, string(next)+"\n")
	case !one:
		return serv.Text(404, "not found\n")
	case name == "" || len(name) > 200:
		return serv.Text(400, "a name is 1 to 200 bytes\n")
	case r.Method == "POST":
		sum := serv.BlobPut(r.Body)
		serv.Set("file/"+name, sum[:])
		serv.CacheSet("latest", []byte(name), 60)
		serv.QueuePush("new", []byte(name))
		return serv.Text(201, "kept\n")
	case r.Method == "GET":
		sum, ok := serv.Get("file/" + name)
		if !ok || len(sum) != 32 {
			return serv.Text(404, "no such file\n")
		}
		data, ok := serv.BlobGet([32]byte(sum))
		if !ok {
			return serv.Text(404, "no such file\n")
		}
		return serv.Response{Status: 200, Type: "application/octet-stream", Body: data}
	}
	return serv.Text(405, "not a method of this app\n")
}

// list gives a page of names. The last name on it is the after of the next.
func list(query string) serv.Response {
	q, err := url.ParseQuery(query)
	if err != nil {
		return serv.Text(400, "the query cannot be read\n")
	}
	after := ""
	if name := q.Get("after"); name != "" {
		after = "file/" + name
	}
	if len(after) > 205 {
		return serv.Text(400, "a name is 1 to 200 bytes\n")
	}
	var names strings.Builder
	n := 0
	for key := range serv.Keys("file/", after) {
		names.WriteString(strings.TrimPrefix(key, "file/") + "\n")
		if n++; n == pageSize {
			break
		}
	}
	return serv.Text(200, names.String())
}
