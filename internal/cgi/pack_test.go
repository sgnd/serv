package cgi

import (
	"archive/tar"
	"bytes"
	"context"
	"slices"
	"strings"
	"testing"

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
	if !bytes.Equal(p.program, elf) || string(p.files["pages/a.txt"]) != "a" || string(p.files["top.txt"]) != "top" || len(p.files) != 4 {
		t.Errorf("the files: %q", p.files)
	}
	for folder, want := range map[string]string{"": "pages/ templates/ top.txt", "pages": "a.txt deep/", "pages/deep": "b.txt", "templates": "page.html"} {
		if got := strings.Join(p.folders[folder], " "); got != want {
			t.Errorf("folder %q: %q, want %q", folder, got, want)
		}
	}
	// A bare program is a package of itself.
	if bare, err := unpack(elf); err != nil || !bytes.Equal(bare.program, elf) || len(bare.files) != 0 {
		t.Errorf("a bare program: %v", err)
	}
	for name, files := range map[string]map[string][]byte{
		"a name that leaves":       {"../x": nil},
		"the program twice":        {"app": nil},
		"a file twice":             {"a": nil, "./a": nil},
		"a file that is a folder":  {"a": nil, "a/b": nil},
		"a file that is too large": {"big": make([]byte, rv.MaxIO+1)},
		"a name that is too long":  {strings.Repeat("n", rv.MaxFileName+1): nil},
		"a control character":      {"a\nb": nil},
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
		// A link is refused, by its name.
		var linked bytes.Buffer
		w = tar.NewWriter(&linked)
		_ = w.WriteHeader(&tar.Header{Name: "app", Typeflag: tar.TypeReg, Size: int64(len(elf)), Format: format})
		_, _ = w.Write(elf)
		_ = w.WriteHeader(&tar.Header{Name: "lib", Typeflag: tar.TypeSymlink, Linkname: "/etc", Format: format})
		_ = w.Close()
		if _, err := unpack(linked.Bytes()); err == nil || !strings.Contains(err.Error(), `"lib"`) {
			t.Errorf("%v: a link: %v", format, err)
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

func FuzzUnpack(f *testing.F) {
	good, _ := Pack(elf, map[string][]byte{"a/b": []byte("data"), "c": nil})
	f.Add(good)
	f.Fuzz(func(t *testing.T, code []byte) {
		p, err := unpack(code)
		if err != nil || !isTar(code) {
			return
		}
		for name, data := range p.files {
			if clean, err := packName(name); err != nil || clean != name || len(data) > rv.MaxIO || name == ProgramName {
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
