package cgi

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

var elf = []byte("\x7fELF and the rest of a program")

func TestAPackageHoldsAProgramAndItsFiles(t *testing.T) {
	files := map[string][]byte{
		"templates/page.html": []byte("<h1>"),
		"pages/a.txt":         []byte("a"),
		"pages/deep/b.txt":    nil,
		"./top.txt":           []byte("top"),
	}
	code, err := Pack(elf, files)
	if err != nil {
		t.Fatal(err)
	}
	again, _ := Pack(elf, files)
	if !bytes.Equal(code, again) || !IsProgram(code) || !IsProgram(elf) || IsProgram([]byte("\x00asm")) {
		t.Error("a package is the same bytes for the same content, and a program")
	}
	p, err := unpack(code)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(p.runs[0].program, elf) || string(p.files["pages/a.txt"]) != "a" || string(p.files["top.txt"]) != "top" || len(p.files) != 5 {
		t.Errorf("the files: %q", p.files)
	}
	for folder, want := range map[string]string{"": "app pages/ templates/ top.txt", "pages": "a.txt deep/", "pages/deep": "b.txt", "templates": "page.html"} {
		if got := strings.Join(p.folders[folder], " "); got != want {
			t.Errorf("folder %q: %q, want %q", folder, got, want)
		}
	}
	// A bare program is a package of itself.
	if bare, err := unpack(elf); err != nil || !bytes.Equal(bare.runs[0].program, elf) || len(bare.files) != 0 {
		t.Errorf("a bare program: %v", err)
	}
	for name, files := range map[string]map[string][]byte{
		"a name that leaves":      {"../x": nil},
		"the program twice":       {"app": nil},
		"a file twice":            {"a": nil, "./a": nil},
		"a file that is a folder": {"a": nil, "a/b": nil},
		"a name that is too long": {strings.Repeat("n", rv.MaxFileName+1): nil},
		"a control character":     {"a\nb": nil},
	} {
		if _, err := Pack(elf, files); err == nil {
			t.Errorf("%s was packed", name)
		}
	}
}

// What the tar command of a computer writes is read: the three forms of a
// header, long names, folders as entries.
func TestPackagesOfOtherTools(t *testing.T) {
	long := strings.Repeat("d", 60) + "/" + strings.Repeat("e", 60) + "/" + strings.Repeat("f", 60) + ".txt"
	for _, format := range []tar.Format{tar.FormatUSTAR, tar.FormatPAX, tar.FormatGNU} {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		add := func(h tar.Header, data string) {
			h.Format, h.Size, h.Mode = format, int64(len(data)), 0o755
			if err := w.WriteHeader(&h); err != nil {
				t.Fatal(format, err)
			}
			_, _ = w.Write([]byte(data))
		}
		add(tar.Header{Name: "./", Typeflag: tar.TypeDir}, "")
		add(tar.Header{Name: "./app", Typeflag: tar.TypeReg}, string(elf))
		add(tar.Header{Name: "./etc/", Typeflag: tar.TypeDir}, "")
		add(tar.Header{Name: "./etc/empty/", Typeflag: tar.TypeDir}, "")
		add(tar.Header{Name: "./etc/conf", Typeflag: tar.TypeReg}, "x=1")
		if format != tar.FormatUSTAR {
			add(tar.Header{Name: long, Typeflag: tar.TypeReg}, "far")
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		p, err := unpack(buf.Bytes())
		if err != nil {
			t.Fatalf("%v: %v", format, err)
		}
		if string(p.files["etc/conf"]) != "x=1" || strings.Join(p.folders["etc"], " ") != "conf empty/" || !slices.Contains(p.folders[""], "etc/") {
			t.Errorf("%v: files %q, folders %q", format, p.files, p.folders)
		}
		if format != tar.FormatUSTAR && string(p.files[long]) != "far" {
			t.Errorf("%v: the long name is not there", format)
		}
		// A link, and a kind there is no place for.
		var linked bytes.Buffer
		w = tar.NewWriter(&linked)
		_ = w.WriteHeader(&tar.Header{Name: "app", Typeflag: tar.TypeReg, Size: int64(len(elf)), Format: format})
		_, _ = w.Write(elf)
		_ = w.WriteHeader(&tar.Header{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "/etc", Format: format})
		_ = w.WriteHeader(&tar.Header{Name: "bin/same", Typeflag: tar.TypeLink, Linkname: "app", Format: format})
		_ = w.WriteHeader(&tar.Header{Name: "bin/up", Typeflag: tar.TypeSymlink, Linkname: "../lib/x", Format: format})
		_ = w.Flush()
		ends := linked.Len()
		_ = w.WriteHeader(&tar.Header{Name: "pipe", Typeflag: tar.TypeFifo, Format: format})
		_ = w.Close()
		if _, err := unpack(linked.Bytes()); err == nil || !strings.Contains(err.Error(), `"pipe"`) {
			t.Errorf("%v: a pipe: %v", format, err)
		}
		p, err = unpack(linked.Bytes()[:ends])
		if err != nil {
			t.Fatalf("%v: links: %v", format, err)
		}
		if got, _ := p.follow("bin/up/y"); got != "etc/x/y" || !bytes.Equal(p.files["bin/same"], elf) {
			t.Errorf("%v: a link leads to %q", format, got)
		}
	}
}

func TestDamagedPackagesAreRefused(t *testing.T) {
	good, err := Pack(elf, map[string][]byte{"a/b": []byte("data")})
	if err != nil {
		t.Fatal(err)
	}
	damaged := bytes.Clone(good)
	damaged[3]++ // a name, without its checksum
	noProgram, _ := Pack(elf, nil)
	copy(noProgram, "xpp")
	for name, code := range map[string][]byte{
		"a changed header":  damaged,
		"cut in a file":     good[:tarBlock+10],
		"without a program": noProgram,
	} {
		if _, err := unpack(code); err == nil {
			t.Errorf("%s was read", name)
		}
	}
}

// riscvProgram is a program for Linux of the processor named by machine (243
// is 64-bit RISC-V), of one segment that is the whole file. It exits with
// code 0. When loader is not empty, it names that program to link it.
func riscvProgram(machine uint16, loader string) []byte {
	le := binary.LittleEndian
	b := make([]byte, 64)
	copy(b, "\x7fELF\x02\x01\x01")
	le.PutUint16(b[16:], 3) // it can be anywhere
	le.PutUint16(b[18:], machine)
	le.PutUint32(b[20:], 1)
	le.PutUint64(b[24:], 64) // it starts right after this header
	le.PutUint16(b[52:], 64)
	le.PutUint16(b[54:], 56)
	b = le.AppendUint32(b, 0x05d00893) // li a7, 93 (exit)
	b = le.AppendUint32(b, 0x00000513) // li a0, 0
	b = le.AppendUint32(b, 0x00000073) // ecall
	segments := [][3]uint64{{1, 0, 0}} // its kind, where it is and its size: load the whole file
	if loader != "" {
		segments = append(segments, [3]uint64{3, uint64(len(b)), uint64(len(loader) + 1)}) // the name of its loader
		b = append(b, loader+"\x00"...)
	}
	le.PutUint64(b[32:], uint64(len(b))) // the list of segments is at the end
	le.PutUint16(b[56:], uint16(len(segments)))
	size := uint64(len(b) + 56*len(segments))
	for _, s := range segments {
		segment := make([]byte, 56)
		le.PutUint32(segment, uint32(s[0]))
		le.PutUint32(segment[4:], 5) // read and run
		le.PutUint64(segment[8:], s[1])
		if s[0] == 1 {
			s[2] = size
		}
		le.PutUint64(segment[32:], s[2])
		le.PutUint64(segment[40:], s[2])
		b = append(b, segment...)
	}
	return b
}

// The check before a deploy loads the programs of a package as a node does
// when it starts the app: one the machine cannot load is refused with the
// reason, before anything is written.
func TestTheCheckLoadsThePrograms(t *testing.T) {
	program := riscvProgram(243, "")
	linked := riscvProgram(243, "/lib/ld.so")
	withLoader, err := Pack(linked, map[string][]byte{"lib/ld.so": program})
	if err != nil {
		t.Fatal(err)
	}
	withoutLoader, err := Pack(linked, nil)
	if err != nil {
		t.Fatal(err)
	}
	lying := bytes.Clone(program)
	segments := binary.LittleEndian.Uint64(lying[32:])
	binary.LittleEndian.PutUint64(lying[segments+32:], 1<<20) // the bytes of the first in the file
	for _, c := range []struct {
		name, reason string
		code         []byte
	}{
		{"the start of an ELF file", "an executable for 64-bit RISC-V", elf},
		{"a program for another processor", "an executable for 64-bit RISC-V", riscvProgram(62, "")},
		{"a program that names more bytes than it has", "more bytes than it has", lying},
		{"a package without the loader its program names", `needs its loader "/lib/ld.so"`, withoutLoader},
		{"a program", "", program},
		{"a program and its loader", "", withLoader},
	} {
		t.Run(c.name, func(t *testing.T) {
			err := Check(c.code)
			if c.reason == "" && err != nil || c.reason != "" && (err == nil || !strings.Contains(err.Error(), c.reason)) {
				t.Errorf("the check: %v; want %q", err, c.reason)
			}
		})
	}
}

func FuzzUnpack(f *testing.F) {
	good, _ := Pack(elf, map[string][]byte{"a/b": []byte("data"), "c": nil})
	f.Add(good)
	f.Fuzz(func(t *testing.T, code []byte) {
		p, err := unpack(code)
		if err != nil || !isTar(code) {
			return
		}
		for name, data := range p.files {
			if clean, err := packName(name); err != nil || clean != name {
				t.Fatalf("a file %q of %d bytes was read", name, len(data))
			}
		}
		for folder, entries := range p.folders {
			if !slices.IsSorted(entries) || len(slices.Compact(slices.Clone(entries))) != len(entries) {
				t.Fatalf("folder %q: %q", folder, entries)
			}
		}
	})
}

// A program finds the files of its package, lists its folders, and what it
// writes lies beside them, on every node.
func TestAServerWithItsFiles(t *testing.T) {
	program := program(t, "pages-server")
	code, err := Pack(program, map[string][]byte{
		"templates/page.html": []byte("<h1>{{.Title}}</h1><p>{{.Text}}</p>"),
		"pages/about.txt":     []byte("came with the program"),
		"pages/contact.txt":   []byte("write us"),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	ledger, app := &chain.Mem{Now: func() uint64 { return 1_700_000_000 }}, chain.AppID{4}
	first := node.New(ledger, app, chain.Address{1}, &Runner{})
	first.SetCheck(Check)
	if _, err := first.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	ask := func(n *node.Node, payload string) string {
		var out []byte
		var err error
		n.View(func(m *state.Machine) { out, err = m.Query([]byte(payload), nil, 1_700_000_000) })
		if err != nil {
			t.Fatalf("%s: %v", payload, err)
		}
		_, body, _ := strings.Cut(string(out), "\n")
		return strings.TrimSpace(body)
	}
	if got := ask(first, "GET /"); got != "about\ncontact" {
		t.Errorf("the pages of the package: %q", got)
	}
	if got := ask(first, "GET /page/about"); got != "<h1>about</h1><p>came with the program</p>" {
		t.Errorf("a page: %q", got)
	}
	for _, write := range []string{"POST /page/news\nwritten later", "POST /page/about\nwritten over"} {
		if out, err := first.Write(ctx, state.EncodeCall([]byte(write), nil)); err != nil || !strings.HasSuffix(string(out.Value), "saved\n") {
			t.Fatalf("%s: %q, %v", write, out.Value, err)
		}
	}
	late := node.New(ledger, app, chain.Address{2}, &Runner{})
	late.SetCheck(Check)
	if err := late.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	for _, n := range []*node.Node{first, late} {
		if got := ask(n, "GET /"); got != "about\ncontact\nnews" {
			t.Errorf("the pages after two writes: %q", got)
		}
		if got := ask(n, "GET /page/about"); got != "<h1>about</h1><p>written over</p>" {
			t.Errorf("the page that was written over: %q", got)
		}
		if got := ask(n, "GET /page/news"); !strings.Contains(got, "written later") {
			t.Errorf("the new page: %q", got)
		}
	}
	if first.Status().Root != late.Status().Root {
		t.Error("the node that replayed the log has another state root")
	}
}

// A package that is a text is started by the program it names, as Linux
// does, also through links; links that go round end.
func TestAPackageStartedByAnother(t *testing.T) {
	pack := func(files map[string]string, links map[string]string) (*pack, error) {
		var buf bytes.Buffer
		z := gzip.NewWriter(&buf)
		w := tar.NewWriter(z)
		for name, data := range files {
			_ = w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeReg, Size: int64(len(data))})
			_, _ = w.Write([]byte(data))
		}
		for name, target := range links {
			_ = w.WriteHeader(&tar.Header{Name: name, Typeflag: tar.TypeSymlink, Linkname: target})
		}
		_ = w.Close()
		_ = z.Close()
		return unpack(buf.Bytes())
	}
	links := map[string]string{"bin": "usr/bin", "usr/bin/python": "python3", "a": "b", "b": "a"}
	p, err := pack(map[string]string{"app": "#! /bin/python -I \nprint(1)", "usr/bin/python3": string(elf)}, links)
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(p.runs[0].args, " "); got != "/bin/python -I /app" || !bytes.Equal(p.runs[0].program, elf) {
		t.Errorf("started as %q", got)
	}
	if got := strings.Join(p.folders[""], " "); got != "a app b bin/ usr/" {
		t.Errorf("the top: %s", got)
	}
	p.follow("a/x")
	for line, want := range map[string]string{"#!/usr/bin/env python3\n": "/usr/bin/env python3 /app", "#!/usr/bin/python3\t-u": "/usr/bin/python3 -u /app"} {
		p, err := pack(map[string]string{"app": line, "usr/bin/python3": string(elf), "usr/bin/env": string(elf)}, nil)
		if err != nil || strings.Join(p.runs[0].args, " ") != want {
			t.Errorf("%q: %v", line, err)
		}
	}
	for _, app := range []string{"#!/bin/none\n", "print(1)", "#!", ""} {
		if _, err := pack(map[string]string{"app": app}, nil); err == nil {
			t.Errorf("a package that starts with %q was read", app)
		}
	}
	if _, err := unpack([]byte("\x1f\x8b\x08 and nothing")); err == nil {
		t.Error("a broken gzip file was read")
	}
}

// A package of very deep folders is refused soon: every folder counts.
func TestDeepPackagesAreBounded(t *testing.T) {
	files := map[string][]byte{}
	for i := range 4096 {
		files[fmt.Sprintf("%04d%s", i, strings.Repeat("/a", 90))] = nil
	}
	if _, err := Pack(elf, files); err == nil || !strings.Contains(err.Error(), "more than") {
		t.Errorf("a package of 370,000 folders: %v", err)
	}
}

// shelf is a store of a test, in memory.
type shelf map[string][]byte

func (s shelf) Get(k string) ([]byte, bool)  { v, ok := s[k]; return v, ok }
func (s shelf) Set(k string, v []byte) error { s[k] = bytes.Clone(v); return nil }
func (s shelf) Del(k string) error           { delete(s, k); return nil }
func (s shelf) Keys(p string) ([]string, int) {
	var keys []string
	for k := range s {
		if strings.HasPrefix(k, p) {
			keys = append(keys, k)
		}
	}
	slices.Sort(keys)
	return keys, len(s)
}

// What a program sees of its files: the package, what is stored over it, and
// never a name that is none.
func TestTheFilesOfAProgram(t *testing.T) {
	code, err := Pack(elf, map[string][]byte{"pages/a": []byte("old"), "conf": nil})
	if err != nil {
		t.Fatal(err)
	}
	p, _ := unpack(code)
	p.links["now"] = "pages"
	s := shelf{"other": nil}
	for _, odd := range []string{"", "pages//x", "pages/", "pages/./h", "pages/../up", "nul\x00", strings.Repeat("n", rv.MaxFileName+1)} {
		s[filePrefix+odd] = nil
	}
	f := &tree{store: s, pack: p}
	list := func(folder string) string {
		entries, ok, _ := f.List(folder)
		return fmt.Sprint(strings.Join(entries, " "), " ", ok)
	}
	if got := list("pages"); got != "a true" {
		t.Errorf("names that are none are told: %q", got)
	}
	for name, data := range map[string]string{"now/b": "new", "pages/a": "over", "deep/er/c": ""} {
		if err := f.Write(name, []byte(data)); err != nil {
			t.Fatal(name, err)
		}
	}
	if got := list("now"); got != "a b true" {
		t.Errorf("through a link: %q", got)
	}
	if got := list("deep"); got != "er/ true" {
		t.Errorf("a stored folder: %q", got)
	}
	if data, _ := f.Read("pages/a"); string(data) != "over" {
		t.Errorf("written over: %q", data)
	}
	if !f.Remove("pages/a") || f.Remove("pages/a") || f.Remove("conf") || !f.Remove("deep/er/c") {
		t.Error("only what is stored can be removed")
	}
	if data, _ := f.Read("now/a"); string(data) != "old" || list("deep") != " false" {
		t.Errorf("after removal: %q, %q", data, list("deep"))
	}
}

// A name that is put before many others costs what moving them takes.
func TestMakingFilesAmongManyIsCharged(t *testing.T) {
	f := &tree{store: shelf{}, pack: &pack{}, listed: true}
	for i := range 10_000 {
		f.names = append(f.names, fmt.Sprintf("z%05d", i))
	}
	if err := f.Write("a", nil); err != nil || f.Work() < 2000 {
		t.Errorf("a file before 10000 others was made for little: %v", err)
	}
	if !f.Remove("a") || f.Work() < 2000 {
		t.Error("it was removed for little")
	}
}

// Links that lead on and on, or to very long names, are refused soon.
func TestLinksAreBounded(t *testing.T) {
	program := riscvProgram(243, "")
	build := func(links [][2]string) []byte {
		var buf bytes.Buffer
		w := tar.NewWriter(&buf)
		_ = w.WriteHeader(&tar.Header{Name: "app", Typeflag: tar.TypeReg, Size: int64(len(program))})
		_, _ = w.Write(program)
		for _, l := range links {
			_ = w.WriteHeader(&tar.Header{Name: l[0], Typeflag: tar.TypeSymlink, Linkname: l[1]})
		}
		_ = w.Close()
		return buf.Bytes()
	}
	if err := Check(build([][2]string{{"l", strings.Repeat("a/", 1<<17)}})); err == nil {
		t.Error("a link to a very long name was read")
	}
	loops := [][2]string{}
	for i := range 10000 {
		loops = append(loops, [2]string{fmt.Sprint("l", i), fmt.Sprintf("l%d/%s", i, strings.Repeat("a/", 40))})
	}
	if err := Check(build(loops)); err != nil && !strings.Contains(err.Error(), "too far") {
		t.Error(err)
	}
	p, err := unpack(build([][2]string{{"x", "x/" + strings.Repeat("a/", 90)}}))
	if err != nil {
		t.Fatal(err)
	}
	if _, looked := p.follow("x"); looked > 100_000 {
		t.Errorf("a link to itself was followed for %d steps", looked)
	}
}

// A package says how it is started: the program, found in PATH, what is in
// its environment, and its folder.
func TestAPackageSaysHowItIsStarted(t *testing.T) {
	start := Start{Args: []string{"run", "a\nb", `c\n\`}, Env: []string{"PATH=/none:/opt", "PORT=9", "REQUEST_METHOD=no", "X=1"}, Folder: "/srv"}
	code, err := Pack(elf, map[string][]byte{StartName: StartFile(start), "opt/run": elf, "srv/x": nil})
	if err != nil {
		t.Fatal(err)
	}
	p, err := unpack(code)
	if err != nil || !slices.Equal(p.runs[0].args, start.Args) || p.runs[0].folder != "srv" || !slices.Equal(p.runs[0].Env, start.Env) {
		t.Fatalf("%q in %q with %q, %v", p.runs[0].args, p.runs[0].folder, p.runs[0].Env, err)
	}
	if got := p.runs[0].environment([]string{"REQUEST_METHOD=GET"}); !slices.Equal(got, []string{"REQUEST_METHOD=GET", "PATH=/none:/opt", "PORT=9", "X=1", "DATABASE_URL=" + databaseURL, "REDIS_URL=" + redisURL}) {
		t.Errorf("the environment: %q", got)
	}
	for name, text := range map[string]string{
		"no program": "env A=1\n", "not there": "arg none\n", "folder": "arg app\nfolder /none\n", "word": "arg app\nuser me\n",
		"zero": "arg app\x00\n", "long": "arg app\nenv A=" + strings.Repeat("a", maxStart), "empty": "",
	} {
		if _, err := Pack(elf, map[string][]byte{StartName: []byte(text)}); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := Pack(elf, map[string][]byte{StartName: []byte("arg srv/run\nfolder /\n"), "srv/run": elf}); err != nil {
		t.Errorf("a program by its way: %v", err)
	}
}

// Looking for the program of a package is bounded as its links are.
func TestLookingForTheProgramIsBounded(t *testing.T) {
	p := &pack{files: map[string][]byte{}, links: map[string]string{"s": "s/" + strings.Repeat("a/", 90)}, folders: map[string][]string{"": nil}}
	p.files[StartName] = StartFile(Start{Args: []string{"none"}, Env: []string{"PATH=" + strings.Repeat("s:", 30000)}})
	begin := time.Now()
	if err := p.start(0); err == nil {
		t.Error("a program that is not there was found")
	}
	if took := time.Since(begin); took > 5*time.Second {
		t.Errorf("it took %v", took)
	}
}
