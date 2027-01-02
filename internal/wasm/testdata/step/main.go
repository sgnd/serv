//go:build wasip1

// Step is an app for the tests of the migration step. The step uses every
// service and keeps what it found as the request, and then, with the value
// "fail" stored, gives an error, or with "panic" in it breaks. A request is
// answered with what is there.
package main

import (
	"errors"
	"fmt"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() { serv.Serve(func([]byte) []byte { return show() }) }

//go:wasmexport serv_migrate
func migrate() { serv.Migrate(step) }

func main() {}

func step() error {
	runs, _ := serv.Get("runs")
	serv.Set("runs", append(runs, 'x'))
	serv.Serve(func(request []byte) []byte {
		serv.Set("seen", fmt.Appendf(nil, "%d bytes from %x at %d", len(request), serv.Sender(), serv.Now()))
		return []byte("dropped")
	})
	serv.CacheSet("cached", []byte("for an hour"), 3600)
	serv.QueuePush("jobs", []byte("first"))
	serv.QueuePush("jobs", []byte("second"))
	serv.QueuePop("jobs")
	sum := serv.BlobPut([]byte("a blob"))
	serv.Set("blob", sum[:])
	if _, err := serv.Exec("CREATE TABLE IF NOT EXISTS t (x)"); err != nil {
		return err
	}
	if _, err := serv.Exec("INSERT INTO t VALUES (?)", len(runs)); err != nil {
		return err
	}
	switch why, _ := serv.Get("fail"); string(why) {
	case "":
		return nil
	case "panic":
		panic("the step breaks")
	default:
		return errors.New(string(why))
	}
}

func show() []byte {
	runs, _ := serv.Get("runs")
	seen, _ := serv.Get("seen")
	cached, _ := serv.CacheGet("cached")
	job, _ := serv.QueuePop("jobs")
	at, _ := serv.Get("blob")
	var blob []byte
	if len(at) == 32 {
		blob, _ = serv.BlobGet([32]byte(at))
	}
	rows, err := serv.Query("SELECT x FROM t ORDER BY x")
	return fmt.Appendf(nil, "%s; %s; %s; %s; %s; %s %v", runs, seen, cached, job, blob, rows, err)
}
