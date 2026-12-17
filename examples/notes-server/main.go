// A web server that keeps its notes in a SQL database. It reaches the
// database over HTTP at SERV_URL: on serv that is the app's own SQL
// service, outside serv a node on this machine.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
)

var base = os.Getenv("SERV_URL")

// sql sends one statement. path is "/_serv/sql" for a statement that
// writes, "/_serv/sql/query" for one that reads.
func sql(path, statement string, args ...any) (map[string]any, error) {
	body, err := json.Marshal(map[string]any{"sql": statement, "args": args})
	if err != nil {
		return nil, err
	}
	resp, err := http.Post(base+path, "application/json", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close() //nolint:errcheck // nothing to do about it
	text, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%s", bytes.TrimSpace(text))
	}
	var out map[string]any
	return out, json.Unmarshal(text, &out)
}

func main() {
	if base == "" {
		base = "http://127.0.0.1:7378"
	}
	http.HandleFunc("POST /notes", func(w http.ResponseWriter, r *http.Request) {
		text, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<10))
		if err != nil || len(text) == 0 {
			http.Error(w, "send the note as the body, at most 4 KiB", http.StatusBadRequest)
			return
		}
		// Two statements of one request: they are kept together, when the request is answered.
		if _, err := sql("/_serv/sql", "CREATE TABLE IF NOT EXISTS notes (id INTEGER PRIMARY KEY, body TEXT NOT NULL, at INTEGER NOT NULL)"); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		out, err := sql("/_serv/sql", "INSERT INTO notes (body, at) VALUES (?, now())", string(text))
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprintf(w, "%v\n", out["last_insert_rowid"])
	})
	http.HandleFunc("GET /notes", func(w http.ResponseWriter, _ *http.Request) {
		out, err := sql("/_serv/sql/query", "SELECT id, body FROM notes ORDER BY id")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(out["rows"])
	})
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
