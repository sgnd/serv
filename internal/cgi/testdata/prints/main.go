// A program that prints. Without an argument it is a server: it prints while
// it starts, and for each request its path to standard output and a word to
// standard error; at /end it ends instead of answering. With the argument
// "once" it is started for every request, and its answer is what it writes to
// standard output.
package main

import (
	"fmt"
	"net/http"
	"os"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "once" {
		fmt.Fprintln(os.Stderr, "once")
		fmt.Print("Content-Type: text/plain\n\nthe answer")
		return
	}
	fmt.Println("listens soon")
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		fmt.Println(r.URL.Path)
		fmt.Fprintln(os.Stderr, "asked")
		if r.URL.Path == "/end" {
			os.Exit(7)
		}
		fmt.Fprint(w, "ok")
	})
	panic(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
