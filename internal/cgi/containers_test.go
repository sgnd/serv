package cgi

import (
	"archive/tar"
	"bytes"
	"crypto/sha256"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// pod is a package of three containers: one that sets up, one with an API
// and one that answers requests from outside.
func pod(t *testing.T, env ...string) []byte {
	t.Helper()
	program := built(t, "./testdata/pod")
	start := StartFile(
		Start{Container: "web", Front: 3000, Args: []string{"/bin/pod"}, Env: []string{"ROLE=web"}},
		Start{Container: "api", After: []string{"setup"}, Args: []string{"pod"}, Env: []string{"ROLE=api", "PATH=/bin"}, Folder: "/srv"},
		Start{Container: "setup", Args: []string{"/bin/pod"}, Env: append(env, "ROLE=setup")},
	)
	var out bytes.Buffer
	w := tar.NewWriter(&out)
	put := func(name string, data []byte) {
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(data)), Mode: 0o644}); err != nil {
			t.Fatal(err)
		}
		_, _ = w.Write(data)
	}
	link := func(name, to string, kind byte) {
		if err := w.WriteHeader(&tar.Header{Name: name, Typeflag: kind, Linkname: to}); err != nil {
			t.Fatal(err)
		}
	}
	put("web/bin/pod", program)
	link("api/bin/pod", "web/bin/pod", tar.TypeLink)
	link("setup/bin/pod", "web/bin/pod", tar.TypeLink)
	link("api/data", "/.volumes/data", tar.TypeSymlink)
	link("setup/data", "/.volumes/data", tar.TypeSymlink)
	put("web/name", []byte("the web"))
	put("api/srv/name", []byte("the api"))
	put("web/etc/hosts", []byte("127.0.0.1 localhost\n127.0.1.2 api\n"))
	put(".volumes/data/.keep", nil)
	put(StartName, start)
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func deployed(t *testing.T, code []byte) (*Runner, func(method string) (string, error)) {
	t.Helper()
	r := &Runner{}
	m := state.Machine{Runner: r, SQL: sqldb.Engine{}}
	seq := uint64(0)
	apply := func(data []byte) (state.Result, error) {
		seq++
		return m.Apply(chain.Entry{Seq: seq, Time: 1700000000, Data: data})
	}
	for part := range slices.Chunk(code, state.MaxValue) {
		if _, err := apply(state.EncodeAppChunk(part)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := apply(state.EncodeAppCommit(sha256.Sum256(code))); err != nil {
		t.Fatal(err)
	}
	return r, func(method string) (string, error) {
		var out []byte
		var err error
		if method == "GET" {
			out, err = m.Query([]byte("GET /\n"), nil, 1700000000)
		} else {
			var res state.Result
			res, err = apply(state.EncodeCall([]byte(method+" /\n"), nil))
			out = res.Value
		}
		return string(out[bytes.LastIndexByte(out, '\n')+1:]), err
	}
}

// The containers of one app have files and ports of their own, reach each
// other by name, and share a volume; one starts when another has ended.
func TestContainersOfOneApp(t *testing.T) {
	code := pod(t)
	r, ask := deployed(t, code)
	if r.now.server == nil {
		t.Fatal("it is no server")
	}
	for i, method := range []string{"POST", "GET", "GET", "POST"} {
		n := min(i+1, 2)
		want := "the web | api " + itoa(n) + " the api /srv set up | true 127.0.0.1:1"
		if got, err := ask(method); got != want || err != nil {
			t.Errorf("%d: %q, %v, want %q", i, got, err, want)
		}
	}
	again, _ := deployed(t, code)
	other, askOther := deployed(t, code)
	if !bytes.Equal(again.Process(), other.Process()) {
		t.Error("two nodes start it differently")
	}
	for range 2 {
		if _, err := askOther("POST"); err != nil {
			t.Fatal(err)
		}
	}
	if !bytes.Equal(other.Process(), r.Process()) {
		t.Error("questions in between changed the server")
	}
}

// When the one it waits for ends badly, a container does not start.
func TestAContainerThatWaitsForOneThatFails(t *testing.T) {
	r, ask := deployed(t, pod(t, "FAIL=1"))
	if r.now.server == nil {
		t.Fatal("the front is there all the same")
	}
	if got, err := ask("GET"); err != nil || !strings.Contains(got, "nobody") {
		t.Errorf("%q, %v", got, err)
	}
}

func TestContainersAreWrittenDownRight(t *testing.T) {
	program := "arg /app\n"
	for name, text := range map[string]string{
		"a name with a slash":     "container a/b\n" + program,
		"a name of serv":          "container .serv\n" + program,
		"no name":                 "container \n" + program,
		"two of one name":         "container a\n" + program + "container a\n" + program,
		"lines before":            program + "container a\n" + program,
		"after nobody":            "container a\nafter b\n" + program,
		"after itself":            "container a\nafter a\n" + program,
		"a front that is no port": "container a\nfront x\n" + program,
		"a front of the second":   "container a\n" + program + "container b\nfront 80\n" + program,
		"no program":              "container a\ncontainer b\n" + program,
		"too many":                many(33, program),
	} {
		files := map[string][]byte{StartName: []byte(text), "a/app": elf, "b/app": elf, "a/b/app": elf, ".serv/app": elf}
		if _, err := Pack(elf, files); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Pack(elf, map[string][]byte{StartName: []byte("container a\nfront 80\n" + program + "container b\nafter a\n" + program), "a/app": elf, "b/app": elf}); err != nil {
		t.Error(err)
	}
}

func many(n int, program string) string {
	var out strings.Builder
	for i := range n {
		out.WriteString("container c" + itoa(i) + "\n" + program)
	}
	return out.String()
}

// Who waits for another many times over waits for it once: the machine looks
// through the list whenever nothing runs.
func TestWaitingManyTimesOver(t *testing.T) {
	text := "container a\narg /app\n" + strings.Repeat("ready b\n", 7000) + strings.Repeat("after c\n", 100) + "container b\narg /app\ncontainer c\narg /app\n"
	packed, err := Pack(elf, map[string][]byte{StartName: []byte(text), "a/app": elf, "b/app": elf, "c/app": elf})
	if err != nil {
		t.Fatal(err)
	}
	p, err := unpack(packed)
	if err != nil {
		t.Fatal(err)
	}
	if r := p.runs[0]; len(r.ready) != 1 || len(r.after) != 1 {
		t.Errorf("it waits for %d and %d", len(r.ready), len(r.after))
	}
}
