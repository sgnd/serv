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
	// A visitor says who they are; the server remembers it in a cookie.
	http.HandleFunc("/login", func(w http.ResponseWriter, r *http.Request) {
		http.SetCookie(w, &http.Cookie{Name: "name", Value: r.URL.Query().Get("name"), Path: "/", HttpOnly: true})
		http.Redirect(w, r, "/me", http.StatusSeeOther)
	})
	http.HandleFunc("/me", func(w http.ResponseWriter, r *http.Request) {
		c, err := r.Cookie("name")
		if err != nil {
			http.Error(w, "not logged in", http.StatusUnauthorized)
			return
		}
		fmt.Fprintf(w, "hello %s\n", c.Value)
	})
	// Writes the count to a file: a file of a program on serv is kept on the chain.
	http.HandleFunc("/save", func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if err := os.WriteFile("hits.txt", fmt.Appendf(nil, "%d\n", hits), 0o644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "saved")
	})
	// Counts, and then never answers: on serv the request fails and the count is as it was.
	http.HandleFunc("/stuck", func(http.ResponseWriter, *http.Request) {
		mu.Lock()
		hits += 1000
		mu.Unlock()
		for {
		}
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
