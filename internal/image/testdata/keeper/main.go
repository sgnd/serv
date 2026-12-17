// The programs of an app with a database, for the tests: ROLE says which
// one it is.
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	switch os.Getenv("ROLE") {
	case "db":
		database()
	case "web":
		c, err := net.Dial("tcp", "db:5000") // at once, and only once
		must(err)
		lines := bufio.NewReader(c)
		serve(func(line string) string {
			fmt.Fprintln(c, line)
			said, err := lines.ReadString('\n')
			must(err)
			return strings.TrimSpace(said)
		})
	case "pg":
		serve(postgres())
	}
}

func serve(ask func(string) string) {
	panic(http.ListenAndServe(":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		fmt.Fprint(w, os.Getenv("VERSION"), " ", ask(string(b)))
	})))
}

// database is a small one: its files are made when it starts for the first
// time, and it keeps what it is told.
func database() {
	first := false
	if _, err := os.Stat("/data/base"); err != nil {
		first = true
		must(os.WriteFile("/data/base", []byte("made"), 0o600))
		must(os.WriteFile("/data/old", []byte(strings.Repeat("x", 100_000)), 0o600))
		must(os.Mkdir("/data/empty", 0o700))
	} else if _, err := os.Stat("/data/old"); err == nil {
		if err := os.Remove("/data/old"); err != nil { // it came with the app
			fmt.Fprintln(os.Stderr, err)
			os.Exit(9)
		}
	}
	_, err := os.Stat("/data/empty")
	must(err)
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT)
	go func() {
		<-stop
		must(os.WriteFile("/data/stopped", nil, 0o600))
		os.Exit(0)
	}()
	time.Sleep(time.Second) // who does not wait for it finds nobody
	l, err := net.Listen("tcp", ":5000")
	must(err)
	for {
		c, err := l.Accept()
		must(err)
		lines := bufio.NewScanner(c)
		for lines.Scan() {
			if said := lines.Text(); said != "" {
				f, err := os.OpenFile("/data/base", os.O_APPEND|os.O_WRONLY, 0)
				must(err)
				_, err = f.WriteString("," + said)
				must(err)
				must(f.Close())
			}
			b, err := os.ReadFile("/data/base")
			must(err)
			_, old := os.Stat("/data/old")
			_, stopped := os.Stat("/data/stopped")
			fmt.Fprintln(c, string(b), first, old == nil, stopped == nil)
		}
	}
}

// postgres speaks to the real one, in plain bytes.
func postgres() func(sql string) string {
	db, err := net.Dial("tcp", "db:5432")
	must(err)
	hello := append(binary.BigEndian.AppendUint32(nil, 3<<16), "user\x00shop\x00database\x00shop\x00\x00"...)
	_, err = db.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(hello)+4)), hello...))
	must(err)
	answer := func() string {
		out := ""
		for {
			var head [5]byte
			_, err := io.ReadFull(db, head[:])
			must(err)
			body := make([]byte, binary.BigEndian.Uint32(head[1:])-4)
			_, err = io.ReadFull(db, body)
			must(err)
			switch head[0] {
			case 'E':
				out += "E" + strings.ReplaceAll(string(body), "\x00", " ")
			case 'D':
				for row := body[2:]; len(row) >= 4; {
					n := int32(binary.BigEndian.Uint32(row))
					row = row[4:]
					if n >= 0 {
						out += string(row[:n]) + " "
						row = row[n:]
					}
				}
			case 'Z':
				return strings.TrimSpace(out)
			}
		}
	}
	if said := answer(); said != "" {
		panic(said)
	}
	return func(sql string) string {
		_, err := db.Write(append(binary.BigEndian.AppendUint32([]byte("Q"), uint32(len(sql)+5)), sql+"\x00"...))
		must(err)
		return answer()
	}
}
