package cgi

import (
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

// memory is a store in memory.
type memory map[string][]byte

func (m memory) Get(k string) ([]byte, bool) { v, ok := m[k]; return v, ok }
func (m memory) Set(k string, v []byte) error {
	m[k] = v
	return nil
}
func (m memory) Del(k string) error {
	delete(m, k)
	return nil
}

// started is a runner that was told of code, as a node tells it.
func started(code []byte, limit uint64) *Runner {
	r := &Runner{Limit: limit}
	r.Start([32]byte{}, code, 0, memory{})
	return r
}

func guestbook(t *testing.T) []byte { return program(t, "guestbook-linux") }

func program(t *testing.T, example string) []byte {
	t.Helper()
	return built(t, "../../examples/"+example)
}

// built is the program in folder, for Linux on RISC-V.
func built(t *testing.T, folder string) []byte {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a program: skipped in short mode")
	}
	out := filepath.Join(t.TempDir(), "program")
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, folder)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=riscv64", "CGO_ENABLED=0")
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the program: %v\n%s", err, text)
	}
	code, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// An ordinary net/http program answers requests in the machine, and the
// file it writes is in the app's stored values.
func TestAnOrdinaryWebProgramIsAnApp(t *testing.T) {
	code := guestbook(t)
	store := memory{}
	ask := func(payload string) string {
		t.Helper()
		out, err := started(code, 0).Run([32]byte{}, code, state.Request{Time: 1700000000, Payload: []byte(payload)}, store)
		if err != nil {
			t.Fatalf("%q: %v", payload, err)
		}
		return string(out)
	}
	if got := ask("GET /count"); !strings.HasPrefix(got, "200 ") || !strings.HasSuffix(got, "\n0") {
		t.Errorf("count of an empty book: %q", got)
	}
	if got := ask("POST /sign\nhello from an ordinary program"); !strings.HasSuffix(got, "\n1") {
		t.Errorf("first signature: %q", got)
	}
	if got := ask("POST /sign\nsecond"); !strings.HasSuffix(got, "\n2") {
		t.Errorf("second signature: %q", got)
	}
	want := "1700000000 0000000000000000000000000000000000000000 hello from an ordinary program\n" +
		"1700000000 0000000000000000000000000000000000000000 second\n"
	if got := ask("GET /list"); got != "200 text/plain; charset=utf-8\n"+want {
		t.Errorf("the list: %q", got)
	}
	if got := string(store["file/data/guestbook.txt"]); got != want {
		t.Errorf("the stored file: %q", got)
	}
	if got := ask("POST /sign\n"); !strings.HasPrefix(got, "400") {
		t.Errorf("an empty message: %q", got)
	}
	if got := ask("GET /nothing"); !strings.HasPrefix(got, "404") {
		t.Errorf("an unknown path: %q", got)
	}

	// The same request on the same data gives the same answer and the same
	// data on another node.
	other := maps.Clone(store)
	a, errA := started(code, 0).Run([32]byte{}, code, state.Request{Time: 5, Payload: []byte("POST /sign\nthird")}, store)
	b, errB := started(code, 0).Run([32]byte{}, code, state.Request{Time: 5, Payload: []byte("POST /sign\nthird")}, other)
	if errA != nil || errB != nil || string(a) != string(b) || !maps.EqualFunc(store, other, func(x, y []byte) bool { return string(x) == string(y) }) {
		t.Errorf("two nodes differ: %q %v, %q %v", a, errA, b, errB)
	}
}

func TestAProgramThatRunsTooLongFails(t *testing.T) {
	_, err := started(guestbook(t), 1000).Run([32]byte{}, guestbook(t), state.Request{Payload: []byte("GET /count")}, memory{})
	if err == nil || !strings.Contains(err.Error(), "did not finish") {
		t.Errorf("error: %v", err)
	}
}

func TestAnswerForms(t *testing.T) {
	for _, c := range []struct{ name, out, want string }{
		{"status and type", "Status: 201 Created\r\nContent-Type: text/plain\r\n\r\nhi", "201 text/plain\nhi"},
		{"plain line ends", "Content-Type: a/b\n\nbody\n\nmore", "200 a/b\nbody\n\nmore"},
		{"no type, another header", "X-Other: 1\n\n", "200\ncontent-type: application/octet-stream\nx-other: 1\n\n"},
		{"nothing but an empty line", "\nx", "200 application/octet-stream\nx"},
		{"an empty type", "Content-Type:\n\nx", "200 application/octet-stream\nx"},
		{"the first empty line ends the head", "Content-Type: t/p\r\nX: y\n\nStatus: 500\r\n\r\nz", "200\ncontent-type: t/p\nx: y\n\nStatus: 500\r\n\r\nz"},
	} {
		got, err := answer([]byte(c.out))
		if err != nil || string(got) != c.want {
			t.Errorf("%s: %q, %v; want %q", c.name, got, err, c.want)
		}
	}
	for name, out := range map[string]string{
		"no empty line":  "Content-Type: a/b\nbody",
		"bad status":     "Status: 99\n\n",
		"no colon":       "hello\n\nbody",
		"nothing at all": "",
		"a control byte": "Content-Type: a\x00b\n\n",
	} {
		if got, err := answer([]byte(out)); err == nil {
			t.Errorf("%s: answered %q", name, got)
		}
	}
}

func TestRequestLinesThatAreRefused(t *testing.T) {
	for _, payload := range []string{"", "GET", "GET /a b", "G\x00T /", "GET /\x00"} {
		if out, err := started([]byte("\x7fELF"), 0).Run([32]byte{}, []byte("\x7fELF"), state.Request{Payload: []byte(payload)}, memory{}); err == nil {
			t.Errorf("%q: answered %q", payload, out)
		}
	}
}

// Code that is not a program the machine can load fails the call.
func TestBrokenProgramsFail(t *testing.T) {
	for _, code := range [][]byte{[]byte("\x7fELF"), append([]byte("\x7fELF\x02\x01"), make([]byte, 200)...)} {
		if out, err := (Either{Program: started(code, 0)}).Run([32]byte{}, code, state.Request{Payload: []byte("GET /")}, memory{}); err == nil {
			t.Errorf("answered %q", out)
		}
	}
}

// A program that is started for every request finds the headers in its
// environment, as CGI says, and its own headers are in the answer.
func TestAProgramSeesHeaders(t *testing.T) {
	code := guestbook(t)
	r := started(code, 0)
	visit := func(headers string) string {
		out, err := r.Run([32]byte{}, code, state.Request{Time: 5, Payload: []byte("GET /visit"), Headers: []byte(headers), Query: true}, memory{})
		if err != nil {
			t.Fatal(err)
		}
		return string(out)
	}
	if got := visit(""); !strings.Contains(got, "\nset-cookie: seen=1; Path=/\n") || !strings.HasSuffix(got, "\n\nwelcome to app\n") {
		t.Errorf("the first visit: %q", got)
	}
	if got := visit("host: example.org\ncookie: seen=1\n"); !strings.HasSuffix(got, "\nwelcome back to example.org, seen 1\n") {
		t.Errorf("the second visit: %q", got)
	}
}
