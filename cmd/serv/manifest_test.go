package main

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/rv/rvtest"
	"github.com/sgnd/serv/internal/state"
)

// manifestOf is the manifest of code, which must have one.
func manifestOf(t *testing.T, code []byte) string {
	t.Helper()
	text, err := manifest(code)
	if err != nil {
		t.Fatal(err)
	}
	again, err := manifest(bytes.Clone(code))
	if err != nil || !bytes.Equal(text, again) {
		t.Errorf("the same code has two manifests: %q, %q, %v", text, again, err)
	}
	return string(text)
}

// The manifest is a contract: people keep it, and compare it byte for byte
// with one that another serv makes. A change of a line here is a new form,
// with another number in the first line.
func TestTheManifest(t *testing.T) {
	head := func(code []byte) string {
		return fmt.Sprintf("serv-manifest 1\nhash %x\nsize %d\n", sha256.Sum256(code), len(code))
	}
	imports := []byte("\x02\x04serv\x05blob_\x00\x00\x04serv\x03sql\x00\x00")
	module := append([]byte("\x00asm\x01\x00\x00\x00"), section(2, imports...)...)
	module = append(module, section(5, 1, 1, 1, 16)...) // a memory of 1 to 16 pages
	if got, want := manifestOf(t, module), head(module)+"kind webassembly\nmemory 1048576\nservice blob\nservice sql\n"; got != want {
		t.Errorf("a module: %q, want %q", got, want)
	}
	if got, want := manifestOf(t, linuxCode), head(linuxCode)+"kind linux\nmemory 134217728\narg /app\nfolder \n"; got != want {
		t.Errorf("a Linux program: %q, want %q", got, want)
	}

	pack := func(starts ...cgi.Start) []byte {
		files := map[string][]byte{cgi.StartName: cgi.StartFile(starts...)}
		for _, s := range starts {
			if s.Container != "" {
				files[s.Container+"/main"] = linuxCode
			}
		}
		code, err := cgi.Pack(linuxCode, files)
		if err != nil {
			t.Fatal(err)
		}
		return code
	}
	// The values of variables are not in it: one may be a password.
	one := pack(cgi.Start{Args: []string{"/app", "two\nlines"}, Env: []string{"TOKEN=hunter2", "PATH=/bin", "TOKEN=again"}})
	if got, want := manifestOf(t, one), head(one)+"kind linux\nmemory 134217728\narg /app\narg two\\nlines\nenv TOKEN\nenv PATH\nfolder \n"; got != want {
		t.Errorf("a package: %q, want %q", got, want)
	}
	two := pack(cgi.Start{Container: "web", Ready: []string{"db"}, Front: 8080, Args: []string{"/main"}}, cgi.Start{Container: "db", Args: []string{"/main"}})
	if got, want := manifestOf(t, two), head(two)+"kind linux\nmemory 268435456\ncontainer web\nready db\nfront 8080\narg /main\nfolder \ncontainer db\narg /main\nfolder \n"; got != want {
		t.Errorf("a package of two containers: %q, want %q", got, want)
	}
	// A migration step is a line more, so it is another form; only code with a
	// step has it.
	step := pack(cgi.Start{Args: []string{"/app"}, Migrate: []string{"/app", "migrate"}})
	if got, want := manifestOf(t, step), strings.Replace(head(step), "serv-manifest 1", "serv-manifest 2", 1)+"kind linux\nmemory 134217728\narg /app\nmigrate /app\nmigrate migrate\nfolder \n"; got != want {
		t.Errorf("a package with a step: %q, want %q", got, want)
	} else if sum, err := manifestHash([]byte(got)); err != nil || sum != sha256.Sum256(step) {
		t.Errorf("it is read as that of %x, %v", sum, err)
	}
	steps := append(bytes.Clone(module), section(7, append([]byte{1, 12}, "serv_migrate\x00\x00"...)...)...)
	if got, want := manifestOf(t, steps), strings.Replace(head(steps), "serv-manifest 1", "serv-manifest 2", 1)+"kind webassembly\nmemory 1048576\nservice blob\nservice sql\nmigrate serv_migrate\n"; got != want {
		t.Errorf("a module with a step: %q, want %q", got, want)
	}
	if text, err := manifest([]byte("an app, honestly")); err == nil {
		t.Errorf("what is no code has the manifest %q", text)
	}
}

// A manifest is read strictly: another form, and any line that is not the one
// of the code, is refused.
func TestAManifestIsReadStrictly(t *testing.T) {
	right := manifestOf(t, linuxCode)
	if sum, err := manifestHash([]byte(right)); err != nil || sum != sha256.Sum256(linuxCode) {
		t.Fatalf("%x, %v", sum, err)
	}
	digits := fmt.Sprintf("%x", sha256.Sum256(linuxCode))
	for name, text := range map[string]string{
		"a later form":        strings.Replace(right, "serv-manifest 1", "serv-manifest 3", 1),
		"only its first line": "serv-manifest 1\n",
		"no hash":             strings.Replace(right, "hash ", "size ", 1),
		"half a hash":         strings.Replace(right, digits, digits[:32], 1),
		"capital digits":      strings.Replace(right, digits, strings.ToUpper(digits), 1),
		"a line end of DOS":   strings.ReplaceAll(right, "\n", "\r\n"),
		"cut in the hash":     "serv-manifest 1\nhash " + digits,
	} {
		if _, err := manifestHash([]byte(text)); err == nil {
			t.Errorf("%s is taken", name)
		}
	}
	if err := sameManifest([]byte(right), []byte(right)); err != nil {
		t.Error(err)
	}
	for name, c := range map[string]struct{ text, says string }{
		"a line that is unknown": {right + "network yes\n", `"network yes\n"`},
		"a line less":            {strings.TrimSuffix(right, "folder \n"), "line 7"},
		"another value":          {strings.Replace(right, "memory 134217728", "memory 1", 1), "line 5"},
		"no line end":            {strings.TrimSuffix(right, "\n"), "line 7"},
	} {
		if err := sameManifest([]byte(c.text), []byte(right)); err == nil || !strings.Contains(err.Error(), c.says) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Which code is the app follows from the log alone, but for code with a step:
// when the step failed the code before is the app still, and who checks has to
// find that out.
func TestVerifyKnowsAStepThatFailed(t *testing.T) {
	linux, err := cgi.Pack(linuxCode, map[string][]byte{
		cgi.StartName: cgi.StartFile(cgi.Start{Args: []string{"/app"}, Migrate: []string{"/other"}}),
		"other":       rvtest.Program(62, ""), // for another processor
	})
	if err != nil {
		t.Fatal(err)
	}
	// One function that traps, exported as serv_call and as serv_migrate.
	module := append([]byte("\x00asm\x01\x00\x00\x00"), section(1, 1, 0x60, 0, 0)...)
	module = append(module, section(3, 1, 0)...)
	module = append(module, section(7, append([]byte{2, 9}, "serv_call\x00\x00\x0cserv_migrate\x00\x00"...)...)...)
	module = append(module, section(10, 1, 3, 0, 0x00, 0x0b)...)
	t.Run("a package", func(t *testing.T) { verifyKnows(t, linux) })
	t.Run("a module", func(t *testing.T) { verifyKnows(t, module) })
}

// verifyKnows deploys failing, whose step fails, over code without a step.
func verifyKnows(t *testing.T, failing []byte) {
	ctx, c, id := t.Context(), &chain.Mem{}, appID("shop")
	write := func(code []byte) {
		t.Helper()
		for _, e := range state.EncodeApp(code) {
			if _, err := c.Append(ctx, id, chain.Address{1}, e); err != nil {
				t.Fatal(err)
			}
		}
	}
	runs := func() (hash [32]byte, reads int) {
		t.Helper()
		n, err := codeByTheLog(ctx, func(r state.Runner) (*node.Node, error) {
			reads++
			n := node.New(c, id, chain.Address{}, r)
			return n, n.Sync(ctx)
		})
		if err != nil {
			t.Fatal(err)
		}
		hash, _ = n.AppHash()
		return hash, reads
	}
	write(linuxCode)
	if hash, reads := runs(); hash != sha256.Sum256(linuxCode) || reads != 1 {
		t.Errorf("without a step: %x after %d reads, want the code after one", hash, reads)
	}
	write(failing)
	if hash, reads := runs(); hash != sha256.Sum256(linuxCode) || reads != 2 {
		t.Errorf("after a step that failed: %x after %d reads, want the code before after two", hash, reads)
	}
}

// serv manifest prints the manifest of a file, and of the code that serv
// deploy would write for an app of serv.yaml, its files packed with it.
func TestServManifest(t *testing.T) {
	alone(t)
	dir := t.TempDir()
	for name, data := range map[string][]byte{
		"program": linuxCode, "good.wasm": app(), "bad.wasm": []byte("an app, honestly"), "files/page.html": []byte("<h1>"),
		"serv.yaml": []byte("apps:\n  shop:\n    code: program\n    files: files\n  bare:\n    site: files\n  step:\n    code: program\n    migrate: [/app, migrate]\n"),
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	t.Chdir(dir)
	packed, err := cgi.Pack(linuxCode, map[string][]byte{"page.html": []byte("<h1>")})
	if err != nil {
		t.Fatal(err)
	}
	stepped, err := cgi.Pack(linuxCode, map[string][]byte{cgi.StartName: cgi.StartFile(cgi.Start{Args: []string{"/app"}, Migrate: []string{"/app", "migrate"}})})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		args []string
		code []byte
		says string
	}{
		{[]string{"-app", "step"}, stepped, ""},
		{[]string{"-app", "step", "good.wasm"}, nil, "an app of WebAssembly exports its own"},
		{[]string{"program"}, linuxCode, ""},
		{[]string{"-app", "shop"}, packed, ""},
		{[]string{"-f", filepath.Join(dir, "serv.yaml"), "-app", "shop", "program"}, packed, ""},
		{nil, nil, "several apps"},
		{[]string{"-app", "bare"}, nil, `has no "code"`},
		{[]string{"-app", "none"}, nil, `has no app "none"`},
		{[]string{"bad.wasm"}, nil, "not a valid WebAssembly module"},
		{[]string{"program", "program"}, nil, "give one file"},
	} {
		var out, log bytes.Buffer
		err := run(t.Context(), append([]string{"manifest"}, c.args...), &out, &log)
		if c.says != "" {
			if err == nil || !strings.Contains(err.Error(), c.says) || out.Len() > 0 {
				t.Errorf("serv manifest %v: %v, it printed %q", c.args, err, out.String())
			}
			continue
		}
		if err != nil || out.String() != manifestOf(t, c.code) {
			t.Errorf("serv manifest %v: %q, %v", c.args, out.String(), err)
		}
	}
}
