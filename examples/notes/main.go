//go:build wasip1

// Notes is a small app for serv that keeps its data in the app's SQL
// database.
//
//	POST /notes   the body is the note; answers with its number
//	GET  /notes   every note, as JSON
package main

import (
	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() { serv.ServeHTTP(handle) }

func main() {}

func handle(r serv.Request) serv.Response {
	switch r.Method + " " + r.Path {
	case "POST /notes":
		if len(r.Body) == 0 || len(r.Body) > 4<<10 {
			return serv.Text(400, "a note is 1 byte to 4 KiB\n")
		}
		// Two statements of one request: what they wrote is kept when the request is answered.
		if _, err := serv.Exec("CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, at INTEGER NOT NULL)"); err != nil {
			return serv.Text(500, err.Error()+"\n")
		}
		out, err := serv.Exec("INSERT INTO notes (body, at) VALUES (?, now())", string(r.Body))
		if err != nil {
			return serv.Text(500, err.Error()+"\n")
		}
		return serv.Response{Status: 201, Type: "application/json", Body: out}
	case "GET /notes":
		out, err := serv.Query("SELECT id, body FROM notes ORDER BY id")
		if err != nil {
			return serv.Text(500, err.Error()+"\n")
		}
		return serv.Response{Status: 200, Type: "application/json", Body: out}
	}
	return serv.Text(404, "not found\n")
}
