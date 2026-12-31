// Two containers of a test: web asks api, and api does what DO says.
package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strconv"
	"syscall"
	"time"
)

func main() {
	if mib, _ := strconv.Atoi(os.Getenv("HOLD")); mib > 0 {
		held := make([]byte, mib<<20)
		for i := 0; i < len(held); i += 4096 {
			held[i] = 1
		}
		defer func() { fmt.Print(held[0]) }()
	}
	if n, _ := strconv.Atoi(os.Getenv("COUNT")); n > 0 {
		sum := 0
		for i := range n * 1_000_000 {
			sum += i ^ sum
		}
		fmt.Println(sum)
	}
	switch os.Getenv("DO") {
	case "web":
		panic(http.ListenAndServe(":80", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			req, _ := http.NewRequestWithContext(r.Context(), "GET", "http://127.0.1.2:3000/", nil)
			res, err := http.DefaultClient.Do(req)
			if err != nil {
				fmt.Fprint(w, err)
				return
			}
			_, _ = io.Copy(w, res.Body)
		})))
	case "last": // waits for the client to go before it closes, while something ticks
		go func() {
			for range time.Tick(time.Millisecond) {
			}
		}()
		l, err := net.Listen("tcp", ":80")
		for err == nil {
			var c net.Conn
			if c, err = l.Accept(); err == nil {
				_, _ = c.Read(make([]byte, 4096))
				fmt.Fprint(c, "HTTP/1.0 200 OK\r\n\r\nlast")
				_ = c.(*net.TCPConn).CloseWrite()
				_, late := c.Write([]byte("more"))
				_, _ = io.Copy(io.Discard, c)
				if late == nil {
					panic("it writes after the end")
				}
				_ = c.Close()
			}
		}
		panic(err)
	case "pg": // listens where Postgres does, and answers all of a connection
		l, err := net.Listen("tcp", ":5432")
		for n := 1; err == nil; n++ {
			var c net.Conn
			if c, err = l.Accept(); err == nil {
				said, _ := io.ReadAll(c)
				if string(said) == "half" {
					_, _ = c.Write([]byte("Z\x00\x00"))
				} else {
					text := fmt.Sprint(n, " ", c.RemoteAddr(), " ", string(said)+os.Getenv("NAME"))
					_, _ = c.Write(append(binary.BigEndian.AppendUint32([]byte("Z"), uint32(len(text)+4)), text...))
				}
				_ = c.Close()
			}
		}
		panic(err)
	case "fail":
		fmt.Fprintln(os.Stderr, "no such table")
		os.Exit(1)
	case "kill":
		said := ""
		for _, pid := range []int{1, 2, -1} { // 1 is this one itself: signal 0 only asks
			said += fmt.Sprint(syscall.Kill(pid, 0), " ")
		}
		said += fmt.Sprint(syscall.Kill(-1, syscall.SIGKILL), " ")
		said += fmt.Sprint(syscall.Kill(os.Getppid()+1000, syscall.SIGKILL))
		os.Args = append(os.Args, said)
	}
	panic(http.ListenAndServe(":3000", http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(50 * time.Millisecond)
		fmt.Fprint(w, "hello", os.Args[1:])
	})))
}
