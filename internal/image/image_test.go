package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/rv/rvtest"
)

// elf is a program the machine loads, as the check of a package asks;
// nothing here starts it.
var elf = rvtest.Program(rvtest.RISCV, "")

type entry struct {
	name, data string
	kind       byte
	link       string
}

func archive(t *testing.T, entries ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	w := tar.NewWriter(&buf)
	for _, e := range entries {
		if e.kind == 0 {
			e.kind = tar.TypeReg
		}
		if err := w.WriteHeader(&tar.Header{Name: e.name, Typeflag: e.kind, Linkname: e.link, Size: int64(len(e.data))}); err != nil {
			t.Fatal(err)
		}
		if _, err := w.Write([]byte(e.data)); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func zipped(data []byte) []byte {
	var buf bytes.Buffer
	z := gzip.NewWriter(&buf)
	_, _ = z.Write(data)
	_ = z.Close()
	return buf.Bytes()
}

const about = `{"architecture":"riscv64","config":{"Entrypoint":["run"],"Cmd":["a b","c"],"Env":["PATH=/opt","X=1\n2"],"WorkingDir":"/srv/app"}}`

// saved is an image as older versions of docker save it.
func saved(t *testing.T, about string, layers ...[]byte) []byte {
	t.Helper()
	entries, names := []entry{{name: "c.json", data: about}}, []string{}
	for i, l := range layers {
		names = append(names, fmt.Sprintf("%q", fmt.Sprint(i, "/layer.tar")))
		entries = append(entries, entry{name: fmt.Sprint(i, "/layer.tar"), data: string(l)})
	}
	return archive(t, append(entries, entry{name: "manifest.json", data: `[{"Config":"c.json","Layers":[` + strings.Join(names, ",") + `]}]`})...)
}

// layout is an image in the form of the OCI, for two processors.
func layout(t *testing.T, about string, layers ...[]byte) []byte {
	t.Helper()
	entries := []entry{{name: "oci-layout", data: "{}"}}
	blob := func(data string) string {
		sum := fmt.Sprintf("%x", sha256.Sum256([]byte(data)))
		entries = append(entries, entry{name: "blobs/sha256/" + sum, data: data})
		return `{"digest":"sha256:` + sum + `"`
	}
	var list []string
	for _, l := range layers {
		list = append(list, blob(string(l))+"}")
	}
	manifest := blob(`{"config":` + blob(about) + `},"layers":[` + strings.Join(list, ",") + `]}`)
	index := blob(`{"manifests":[{"digest":"sha256:none","platform":{"os":"linux","architecture":"amd64"}},` + manifest + `,"platform":{"os":"linux","architecture":"riscv64"}}]}`)
	return archive(t, append(entries, entry{name: "index.json", data: `{"manifests":[` + index + `}]}`})...)
}

// contents is what a package holds, a link as "-> target" and a second
// name as "= first".
func contents(t *testing.T, code []byte) map[string]string {
	t.Helper()
	z, err := gzip.NewReader(bytes.NewReader(code))
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	r := tar.NewReader(z)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return out
		}
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(r)
		switch h.Typeflag {
		case tar.TypeSymlink:
			out[h.Name] = "-> " + h.Linkname
		case tar.TypeLink:
			out[h.Name] = "= " + h.Linkname
		default:
			out[h.Name] = string(data)
		}
	}
}

func TestAnImageBecomesAPackage(t *testing.T) {
	low := archive(t,
		entry{name: "opt/", kind: tar.TypeDir}, entry{name: "opt/run", data: string(elf)},
		entry{name: "opt/walk", kind: tar.TypeLink, link: "opt/run"},
		entry{name: "bin", kind: tar.TypeSymlink, link: "opt"},
		entry{name: "old/a", data: "1"}, entry{name: "old/b", data: "2"},
		entry{name: "gone", data: "3"}, entry{name: "stay", data: "4"},
		entry{name: "folder/x", data: "5"}, entry{name: "dev/null", kind: tar.TypeChar},
		entry{name: "./" + strings.Repeat("long/", 30) + "name", data: "6"},
	)
	high := zipped(archive(t,
		entry{name: ".wh.gone"}, entry{name: "old/new", data: "7"}, entry{name: "old/.wh..wh..opq"},
		entry{name: "stay", data: "8"}, entry{name: "folder", data: "now a file"},
	))
	want := map[string]string{
		"opt/": "", "old/": "", "srv/": "", "opt/run": string(elf), "opt/walk": "= opt/run", "bin": "-> opt", "old/new": "7", "stay": "8", "folder": "now a file",
		strings.Repeat("long/", 30) + "name": "6", "srv/app/": "",
		cgi.StartName: "arg run\narg a b\narg c\nenv PATH=/opt\nenv X=1\\n2\nenv HOME=/root\nfolder /srv/app\n",
	}
	for dir := "long/"; len(dir) <= 150; dir += "long/" {
		want[dir] = ""
	}
	for form, data := range map[string][]byte{"docker": saved(t, about, low, high), "oci": layout(t, about, low, high)} {
		if !Is(data) {
			t.Errorf("%s: not seen as an image", form)
		}
		code, err := Pack(context.Background(), data, nil, io.Discard)
		if err != nil {
			t.Fatalf("%s: %v", form, err)
		}
		got := contents(t, code)
		for name, text := range want {
			if have, ok := got[name]; !ok || have != text {
				t.Errorf("%s: %s is %q, want %q", form, name, have, text)
			}
		}
		if len(got) != len(want) {
			t.Errorf("%s: %d names, want %d: %v", form, len(got), len(want), got)
		}
		if again, _ := Pack(context.Background(), data, nil, io.Discard); !bytes.Equal(again, code) {
			t.Errorf("%s: packed again, it is another package", form)
		}
	}
}

func TestImagesThatCannotRunAreRefused(t *testing.T) {
	layer := archive(t, entry{name: "opt/run", data: string(elf)})
	for name, c := range map[string]struct {
		data []byte
		want string
	}{
		"processor":      {saved(t, strings.Replace(about, "riscv64", "arm64", 1), layer), "--platform linux/riscv64"},
		"none for us":    {archive(t, entry{name: "index.json", data: `{"manifests":[{"digest":"a:b","platform":{"os":"linux","architecture":"arm64"}}]}`}), "linux/arm64"},
		"no command":     {saved(t, `{"architecture":"riscv64","config":{}}`, layer), "CMD"},
		"no program":     {saved(t, about, archive(t, entry{name: "x", data: "y"})), "no program"},
		"zstd":           {saved(t, about, []byte("\x28\xb5\x2f\xfd....")), "zstd"},
		"missing part":   {archive(t, entry{name: "index.json", data: `{"manifests":[{"digest":"sha256:ab"}]}`}), "does not hold"},
		"damaged layer":  {saved(t, about, []byte(strings.Repeat("x", 2000))), "layer"},
		"link to naught": {saved(t, about, archive(t, entry{name: "a", kind: tar.TypeLink, link: "b"})), "another name"},
	} {
		if _, err := Pack(context.Background(), c.data, nil, io.Discard); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if Is(archive(t, entry{name: "app", data: string(elf)}, entry{name: "manifest.json", data: "[]"})) || Is(elf) || Is(nil) {
		t.Error("a package or a program is seen as an image")
	}
}

// Names below a linked folder are where the link leads, and what takes a
// file away does so only to the layers below.
func TestLinkedFoldersAndWhatIsTakenAway(t *testing.T) {
	low := archive(t, entry{name: "usr/lib/a", data: "1"}, entry{name: "lib", kind: tar.TypeSymlink, link: "usr/lib"},
		entry{name: "opt/run", data: string(elf)}, entry{name: "x", data: "old"}, entry{name: "up", kind: tar.TypeSymlink, link: "../../etc"})
	high := archive(t, entry{name: "lib/b", data: "2"}, entry{name: "x", data: "new"}, entry{name: ".wh.x"}, entry{name: "up/c", data: "3"})
	code, err := Pack(context.Background(), saved(t, strings.Replace(about, "/srv/app", "/lib/work", 1), low, high), nil, io.Discard)
	if err != nil {
		t.Fatal(err)
	}
	got := contents(t, code)
	for name, want := range map[string]string{"usr/lib/a": "1", "usr/lib/b": "2", "x": "new", "etc/c": "3", "usr/lib/work/": "", "lib": "-> usr/lib"} {
		if have, ok := got[name]; !ok || have != want {
			t.Errorf("%s is %q, want %q", name, have, want)
		}
	}
}

// A small archive that holds very much is refused, not unpacked.
func TestAnImageIsBounded(t *testing.T) {
	var sparse bytes.Buffer
	w := tar.NewWriter(&sparse)
	_ = w.WriteHeader(&tar.Header{Name: "big", Typeflag: tar.TypeReg, Size: 1 << 40})
	if _, err := Pack(context.Background(), saved(t, about, sparse.Bytes()), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "bytes when it is unpacked") {
		t.Errorf("a file of a terabyte: %v", err)
	}
	if _, err := Pack(context.Background(), saved(t, about, archive(t, entry{name: strings.Repeat("a/", 50_000) + "b"})), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "name longer") {
		t.Errorf("a name of 100000 bytes: %v", err)
	}
	grows := archive(t, entry{name: "l", kind: tar.TypeSymlink, link: "l/" + strings.Repeat("a/", 2000)}, entry{name: "l/b"})
	if _, err := Pack(context.Background(), saved(t, about, grows), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "name longer") {
		t.Errorf("a name that grows: %v", err)
	}
	stopped, stop := context.WithCancel(context.Background())
	stop()
	if _, err := Pack(stopped, saved(t, about), nil, io.Discard); !errors.Is(err, context.Canceled) {
		t.Errorf("after it was stopped: %v", err)
	}
	many := make([]entry, 30_000)
	for i := range many {
		many[i] = entry{name: fmt.Sprintf("%d", i)}
	}
	again := make([]entry, 5_000)
	for i := range again {
		again[i] = entry{name: fmt.Sprintf(".wh.%d", i+1_000_000)}
	}
	if _, err := Pack(context.Background(), saved(t, about, archive(t, many...), archive(t, again...)), nil, io.Discard); err == nil || !strings.Contains(err.Error(), "too many files away") {
		t.Errorf("5000 files taken away from 30000: %v", err)
	}
	if !Is(saved(t, about)) || Is(archive(t, entry{name: "manifest.json", data: `{"name":"a web app"}`}, entry{name: "app", data: string(elf)})) {
		t.Error("an image and a package with a manifest.json are taken for each other")
	}
}
