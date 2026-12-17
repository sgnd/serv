// Command family is a program that starts others: itself, with another
// first argument. The tests run it in the machine and on this computer.
package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"strings"
	"syscall"
	"time"
)

func main() {
	switch os.Args[1] {
	case "parent":
		parent(os.Args[2])
	case "upper": // reads all, writes it in capitals
		text, _ := io.ReadAll(os.Stdin)
		fmt.Print(strings.ToUpper(string(text)))
	case "fail":
		fmt.Fprintln(os.Stderr, "it went wrong")
		os.Exit(7)
	case "env":
		fmt.Println(os.Getenv("WORD"))
	case "asked": // ends when it is asked to, in its own way
		c := make(chan os.Signal, 1)
		signal.Notify(c, syscall.SIGTERM)
		fmt.Println("ready")
		<-c
		fmt.Println("asked to stop")
		os.Exit(3)
	case "sleep":
		fmt.Println("ready")
		time.Sleep(time.Hour)
	}
}

func try(err error) {
	if err != nil {
		fmt.Println("error:", err)
		os.Exit(1)
	}
}

// start starts a child and waits for its first line.
func start(self, what string) (*exec.Cmd, *bufio.Reader) {
	c := exec.Command(self, what)
	out, err := c.StdoutPipe()
	try(err)
	try(c.Start())
	lines := bufio.NewReader(out)
	_, err = lines.ReadString('\n')
	try(err)
	return c, lines
}

func parent(self string) {
	c := exec.Command(self, "upper")
	c.Stdin = strings.NewReader(strings.Repeat("a long text for a small pipe. ", 5000))
	out, err := c.Output()
	try(err)
	fmt.Println("upper:", len(out), string(out[:11]))

	_, err = exec.Command(self, "fail").Output()
	var failed *exec.ExitError
	if !errors.As(err, &failed) {
		fmt.Println("error: it did not fail:", err)
		os.Exit(1)
	}
	fmt.Printf("fail: code %d, said %q\n", failed.ExitCode(), failed.Stderr)

	c = exec.Command(self, "env")
	c.Env = []string{"WORD=given"}
	c.Stdout = os.Stdout
	try(c.Run())

	err = exec.Command("/not/there").Run()
	fmt.Println("missing:", errors.Is(err, os.ErrNotExist))

	asked, lines := start(self, "asked")
	try(asked.Process.Signal(syscall.SIGTERM))
	last, _ := lines.ReadString('\n')
	fmt.Print("asked: ", last)
	fmt.Println("asked:", asked.Wait())

	sleeps, _ := start(self, "sleep")
	try(sleeps.Process.Kill())
	fmt.Println("sleep:", sleeps.Wait())

	// Two at once, one writing to the other.
	r, w, err := os.Pipe()
	try(err)
	first, second := exec.Command(self, "env"), exec.Command(self, "upper")
	first.Env, first.Stdout = []string{"WORD=through a pipe"}, w
	second.Stdin, second.Stdout = r, os.Stdout
	try(second.Start())
	try(first.Start())
	w.Close()
	r.Close()
	try(first.Wait())
	try(second.Wait())
	fmt.Println("done")
}
