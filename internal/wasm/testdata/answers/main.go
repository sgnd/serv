//go:build wasip1

// Answers is an app for the tests of how the SDK writes an answer. The body of
// a request is the answer to give, as JSON.
package main

import (
	"encoding/json"

	"github.com/sgnd/serv/sdk/go/serv"
)

//go:wasmexport serv_call
func call() {
	serv.ServeHTTP(func(r serv.Request) serv.Response {
		var answer struct {
			Type   string
			Header [][2]string
		}
		if err := json.Unmarshal(r.Body, &answer); err != nil {
			return serv.Text(400, err.Error())
		}
		return serv.Response{Status: 201, Type: answer.Type, Body: []byte("hi"), Header: answer.Header}
	})
}

func main() {}
