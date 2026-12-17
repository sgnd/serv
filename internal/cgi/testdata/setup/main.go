// A server that writes files before it listens. With the file "broken" it
// ends instead.
package main

import (
	"fmt"
	"net/http"
	"os"
	"time"
)

func main() {
	before, _ := os.ReadFile("data/starts")
	if err := os.MkdirAll("data", 0o755); err != nil {
		panic(err)
	}
	if err := os.WriteFile("data/starts", append(before, time.Now().UTC().Format("2006\n")...), 0o644); err != nil {
		panic(err)
	}
	if _, err := os.Stat("broken"); err == nil {
		os.Exit(3)
	}
	// Not closed: what is in it is kept too.
	f, err := os.Create("data/open")
	if err != nil {
		panic(err)
	}
	fmt.Fprint(f, "written")
	http.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		text, _ := os.ReadFile("data/starts")
		_, _ = w.Write(text)
	})
	panic(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
