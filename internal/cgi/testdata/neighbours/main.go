// Two containers of a test: web asks api, and api does what DO says.
package main

import (
	"fmt"
	"io"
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
