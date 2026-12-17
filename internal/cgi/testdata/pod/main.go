// One program for each container of a test: ROLE says which it is.
package main

import (
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"time"
)

func read(name string) string {
	b, err := os.ReadFile(name)
	if err != nil {
		return err.Error()
	}
	return strings.TrimSpace(string(b))
}

func main() {
	switch os.Getenv("ROLE") {
	case "setup": // ends, after a while
		time.Sleep(time.Second)
		if err := os.WriteFile("/data/ready", []byte("set up"), 0o644); err != nil {
			panic(err)
		}
		if os.Getenv("FAIL") != "" {
			os.Exit(3)
		}
	case "api":
		was := read("/data/ready") // it starts after setup
		time.Sleep(time.Second)    // the front listens before this does
		calls := 0
		panic(http.ListenAndServe(":3000", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			dir, _ := os.Getwd()
			fmt.Fprint(w, "api ", calls, " ", read("name"), " ", dir, " ", was)
		})))
	case "web":
		http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
			said := "nobody"
			if res, err := http.Get("http://api:3000/"); err == nil {
				b, _ := io.ReadAll(res.Body)
				said = string(b)
			}
			_, outside := os.Stat("/../api")
			fmt.Fprint(w, read("/name"), " | ", said, " | ", os.IsNotExist(outside), " ", r.RemoteAddr)
		})
		panic(http.ListenAndServe("0.0.0.0:3000", nil))
	}
}
