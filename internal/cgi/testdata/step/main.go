// A server that wants its data in a certain shape, and the step that brings
// the data into it: the program itself, with the argument "migrate". With the
// file "fail" the step ends with an error after it changed something, and with
// the file "forever" it does not end.
package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "migrate" {
		if err := os.WriteFile("shape", []byte("2"), 0o644); err != nil {
			panic(err)
		}
		if _, err := os.Stat("fail"); err == nil {
			fmt.Fprintln(os.Stderr, "the step gives up")
			os.Exit(4)
		}
		for {
			if _, err := os.Stat("forever"); err != nil {
				return
			}
		}
	}
	want := os.Getenv("WANT")
	if shape, _ := os.ReadFile("shape"); want != "" && string(shape) != want {
		fmt.Fprintf(os.Stderr, "the shape is %q\n", shape)
		os.Exit(1)
	}
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		shape, _ := os.ReadFile("shape")
		fmt.Fprintf(w, "wants %q, has %q", want, shape)
	})
	panic(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
