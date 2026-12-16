// Command guest is an ordinary Go program. The tests build it for Linux on
// RISC-V and run it in the machine, and build it for this computer and run
// it here: both must print the same.
package main

import (
	"bufio"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"runtime"
	"sort"
	"strings"
	"sync"
)

type report struct {
	Words  int            `json:"words"`
	Counts map[string]int `json:"counts"`
	Mean   float64        `json:"mean"`
	Root   float32        `json:"root"`
}

func main() {
	var lines []string
	in := bufio.NewScanner(os.Stdin)
	for in.Scan() {
		lines = append(lines, in.Text())
	}

	// Threads of the language, a lock and a channel.
	sums := make([]string, len(lines))
	var wg sync.WaitGroup
	for i, line := range lines {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h := sha256.Sum256([]byte(line))
			for range 200 {
				h = sha256.Sum256(h[:])
			}
			sums[i] = fmt.Sprintf("%x", h[:6])
		}()
	}
	wg.Wait()
	total := make(chan int)
	go func() {
		n := 0
		for _, l := range lines {
			n += len(l)
		}
		total <- n
	}()
	bytes := <-total

	// Memory that comes and goes.
	keep := make([][]byte, 0, 64)
	for i := range 2000 {
		b := make([]byte, 16<<10)
		b[i] = byte(i)
		if i%32 == 0 {
			keep = append(keep, b)
		}
	}
	runtime.GC()

	r := report{Counts: map[string]int{}}
	for _, l := range lines {
		for _, w := range strings.Fields(l) {
			r.Words++
			r.Counts[strings.ToLower(w)]++
		}
	}
	if r.Words > 0 {
		r.Mean = float64(bytes) / float64(r.Words)
	}
	r.Root = float32(math.Sqrt(float64(bytes)))
	text, err := json.Marshal(r)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	sort.Strings(sums)
	fmt.Printf("%s\n%s\n", text, strings.Join(sums, " "))
	fmt.Printf("kept %d, pi %.9f, pow %g, int %d, args %q\n",
		len(keep), math.Pi*r.Mean/r.Mean, math.Pow(1.5, 40), int64(r.Mean*1e6), os.Args[1:])
	if len(os.Args) > 1 && os.Args[1] == "fail" {
		os.Exit(3)
	}
}
