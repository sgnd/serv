// A server that keeps a connection to Redis and one to Postgres, each found
// by its name, and speaks to them in plain bytes. It keeps blobs over HTTP.
package main

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
)

func must(err error) {
	if err != nil {
		panic(err)
	}
}

func main() {
	cache, err := net.Dial("tcp", "cache:6379")
	must(err)
	lines := bufio.NewReader(cache)
	redis := func(words ...string) string {
		fmt.Fprintf(cache, "*%d\r\n", len(words))
		for _, w := range words {
			fmt.Fprintf(cache, "$%d\r\n%s\r\n", len(w), w)
		}
		line, err := lines.ReadString('\n')
		must(err)
		if strings.HasPrefix(line, "$") && line != "$-1\r\n" {
			line, err = lines.ReadString('\n')
			must(err)
		}
		return strings.TrimSpace(line)
	}
	db, err := net.Dial("tcp", "db:5432")
	must(err)
	hello := append(binary.BigEndian.AppendUint32(nil, 3<<16), "user\x00a\x00\x00"...)
	_, err = db.Write(append(binary.BigEndian.AppendUint32(nil, uint32(len(hello)+4)), hello...))
	must(err)
	// answer reads up to ReadyForQuery and tells tags, rows and errors.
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
			case 'C', 'E':
				out += string(head[0]) + strings.ReplaceAll(string(body), "\x00", " ")
			case 'D':
				out += "D" + string(body[6:]) + " "
			case 'Z':
				return out + "Z" + string(body)
			}
		}
	}
	answer()
	query := func(sql string) string {
		_, err := db.Write(append(binary.BigEndian.AppendUint32([]byte("Q"), uint32(len(sql)+5)), sql+"\x00"...))
		must(err)
		return answer()
	}
	query("CREATE TABLE IF NOT EXISTS t (n INTEGER)")
	redis("SET", "started", "yes")
	// blob keeps size bytes, and tells their address and how many come back.
	blob := func(size int) string {
		base := os.Getenv("SERV_URL") + "/_serv/blob"
		call := func(resp *http.Response, err error) string {
			must(err)
			defer resp.Body.Close()
			body, err := io.ReadAll(resp.Body)
			must(err)
			return string(body)
		}
		address := call(http.Post(base, "application/octet-stream", strings.NewReader(strings.Repeat("b", size))))
		return fmt.Sprint(address, " ", len(call(http.Get(base+"/"+address))))
	}
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		if size, err := strconv.Atoi(r.URL.Query().Get("blob")); err == nil {
			fmt.Fprintln(w, blob(size))
			return
		}
		sql := r.URL.Query().Get("sql")
		if sql == "" {
			fmt.Fprintln(w, redis(strings.Fields(r.URL.Query().Get("redis"))...))
			return
		}
		fmt.Fprintln(w, query(sql))
	})
	panic(http.ListenAndServe(":"+os.Getenv("PORT"), nil))
}
