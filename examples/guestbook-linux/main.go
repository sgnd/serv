// Guestbook is an ordinary Go web program: a net/http handler that keeps
// its data in a file. Nothing in it knows about serv. It is built for Linux
// on RISC-V and runs on serv nodes, started once for every request (CGI).
// The file it writes lives on the chain.
//
//	POST /sign    the body is the message; answers with its number
//	GET  /list    every message, one per line
//	GET  /count   the number of messages
package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"net/http/cgi"
	"os"
)

const book = "data/guestbook.txt"

func main() {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /sign", sign)
	mux.HandleFunc("GET /list", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Write(read()) //nolint:errcheck // the answer is on its way or not
	})
	mux.HandleFunc("GET /visit", func(w http.ResponseWriter, r *http.Request) { // knows a visitor by a cookie
		if c, err := r.Cookie("seen"); err == nil {
			fmt.Fprintf(w, "welcome back to %s, seen %s\n", r.Host, c.Value)
			return
		}
		http.SetCookie(w, &http.Cookie{Name: "seen", Value: "1", Path: "/"})
		fmt.Fprintf(w, "welcome to %s\n", r.Host)
	})
	mux.HandleFunc("GET /count", func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, bytes.Count(read(), []byte("\n")))
	})
	if err := cgi.Serve(mux); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func read() []byte {
	data, err := os.ReadFile(book)
	if err != nil {
		return nil // nobody signed yet
	}
	return data
}

func sign(w http.ResponseWriter, r *http.Request) {
	message, err := io.ReadAll(io.LimitReader(r.Body, 281))
	if err != nil || len(message) == 0 || len(message) > 280 || bytes.ContainsAny(message, "\r\n") {
		http.Error(w, "a message is one line of 1 to 280 bytes", http.StatusBadRequest)
		return
	}
	f, err := os.OpenFile(book, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	// The time of the block and the account that signed come from serv.
	if _, err := fmt.Fprintf(f, "%s %s %s\n", os.Getenv("SERV_TIME"), os.Getenv("SERV_SENDER"), message); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	if err := f.Close(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	fmt.Fprint(w, bytes.Count(read(), []byte("\n")))
}
