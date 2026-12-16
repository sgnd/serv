// A web server like any other: it listens on a port and keeps what it
// counts in memory. Nothing in it knows about serv.
package main

import (
	"fmt"
	"log"
	"net/http"
	"os"
	"sync"
	"time"
)

func main() {
	var (
		mu    sync.Mutex
		hits  int
		names []string
	)
	http.HandleFunc("/hit", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		hits++
		if name := r.URL.Query().Get("name"); name != "" {
			names = append(names, name)
		}
		fmt.Fprintf(w, "%d\n", hits)
	})
	http.HandleFunc("/hits", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprintf(w, "%d hits %v at %s\n", hits, names, time.Now().UTC().Format(time.RFC3339))
	})
	http.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond)
		fmt.Fprintln(w, "done")
	})
	port := os.Getenv("PORT")
	if port == "" {
		port = "8080"
	}
	log.Fatal(http.ListenAndServe(":"+port, nil))
}
