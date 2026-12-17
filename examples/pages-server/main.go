// A web server that serves pages from files it brings along: a template
// and a folder of texts, as a program in a container finds them. Nothing in
// it knows about serv.
//
//	GET  /            the list of pages
//	GET  /page/NAME   one page, in the template
//	POST /page/NAME   writes a page; it is kept beside those it came with
package main

import (
	"fmt"
	"html/template"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
)

func main() {
	// Read once, when the program starts.
	layout := template.Must(template.ParseFiles("templates/page.html"))
	http.HandleFunc("GET /{$}", func(w http.ResponseWriter, _ *http.Request) {
		entries, err := os.ReadDir("pages")
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, e := range entries {
			if name, ok := strings.CutSuffix(e.Name(), ".txt"); ok && !e.IsDir() {
				fmt.Fprintln(w, name)
			}
		}
	})
	http.HandleFunc("GET /page/{name}", func(w http.ResponseWriter, r *http.Request) {
		text, err := os.ReadFile(filepath.Join("pages", filepath.Base(r.PathValue("name"))+".txt"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = layout.Execute(w, map[string]string{"Title": r.PathValue("name"), "Text": string(text)})
	})
	http.HandleFunc("POST /page/{name}", func(w http.ResponseWriter, r *http.Request) {
		text, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
		if err != nil {
			http.Error(w, "a page is at most 64 KiB", http.StatusRequestEntityTooLarge)
			return
		}
		if err := os.WriteFile(filepath.Join("pages", filepath.Base(r.PathValue("name"))+".txt"), text, 0o644); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		fmt.Fprintln(w, "saved")
	})
	log.Fatal(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
