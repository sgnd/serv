//go:build wasip1

// Deep is an app for the tests of how deep a call may go. "json n" decodes
// JSON nested n levels deep; "down n" calls a function n deep. It answers
// with the depth it reached.
package main

import (
	"encoding/json"
	"fmt"
	"strconv"
	"strings"

	"github.com/sgnd/serv/sdk/go/serv"
)

type node struct {
	N *node `json:"n"`
}

func (v *node) depth() int {
	if v == nil {
		return 0
	}
	return 1 + v.N.depth()
}

//go:noinline
func down(n int) int {
	if n == 0 {
		return 0
	}
	return down(n-1) + 1
}

//go:wasmexport serv_call
func call() {
	serv.Serve(func(request []byte) []byte {
		kind, number, _ := strings.Cut(string(request), " ")
		n, err := strconv.Atoi(number)
		if err != nil {
			return []byte(err.Error())
		}
		switch kind {
		case "json":
			var v *node
			text := strings.Repeat(`{"n":`, n) + "null" + strings.Repeat("}", n)
			if err := json.Unmarshal([]byte(text), &v); err != nil {
				return []byte(err.Error())
			}
			return fmt.Appendf(nil, "%d", v.depth())
		case "down":
			return fmt.Appendf(nil, "%d", down(n))
		}
		return []byte("json n or down n")
	})
}

func main() {}
