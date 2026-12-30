package cgi

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/sgnd/serv/internal/rv"
)

// What a program kept in blocks is read whole once it was prepared, and a
// file of nothing is read at its length as one that is full: their lengths
// together have a limit.
func TestPreparedFilesHaveALimit(t *testing.T) {
	kept := shelves{filePrefix + "small": []byte("small")}
	f := &tree{store: kept, pack: &pack{files: map[string][]byte{}, folders: map[string][]string{"": nil}}}
	for _, name := range []string{"a", "b", "c"} {
		kept[blockPrefix+name] = binary.BigEndian.AppendUint64(nil, 3*rv.BlockSize)
	}
	kept[blockKey("a", 1)] = []byte("data")
	files, err := prepared(f, kept, 9*rv.BlockSize)
	switch {
	case err != nil:
		t.Fatal(err)
	case len(files) != 4 || len(files["b"]) != 3*rv.BlockSize || string(files["small"]) != "small":
		t.Errorf("%d files, b of %d bytes, small is %q", len(files), len(files["b"]), files["small"])
	case !bytes.Equal(files["a"][rv.BlockSize:rv.BlockSize+5], []byte("data\x00")):
		t.Errorf("a has %q in its second block", files["a"][rv.BlockSize:rv.BlockSize+5])
	}
	if _, err := prepared(f, kept, 9*rv.BlockSize-1); err == nil {
		t.Error("files longer than the limit together are read")
	}
}

// A volume gets the files of the package once; from then on they are those
// of the app, which may remove them, and another package does not bring
// them back.
func TestAVolumeIsFilledOnce(t *testing.T) {
	large := append(make([]byte, 2*rv.BlockSize), "end"...)
	files := func(text string) *pack {
		p := &pack{
			files: map[string][]byte{".volumes/v/a": []byte(text), ".volumes/v/sub/large": large, "app/a": []byte(text)},
			links: map[string]string{"app/data": ".volumes/v"},
			folders: map[string][]string{"": {".volumes/", "app/"}, "app": {"a", "data/"}, ".volumes": {"v/"},
				".volumes/v": {"a", "empty/", "sub/"}, ".volumes/v/sub": {"large"}, ".volumes/v/empty": nil},
		}
		return p
	}
	s := shelf{}
	f := &tree{store: s, pack: files("one")}
	if err := f.fill(); err != nil {
		t.Fatal(err)
	}
	if got, ok := f.Read("app/data/sub/large"); !ok || !bytes.Equal(got, large) {
		t.Errorf("a large file has %d bytes", len(got))
	}
	if size, blocks, ok := f.ReadBlocks("app/data/sub/large"); !ok || size != uint64(len(large)) || len(blocks) != 3 || len(blocks[0]) != 0 || string(blocks[2]) != "end" {
		t.Errorf("in blocks: %d, %d, %v", size, len(blocks), ok)
	}
	if !f.Remove("app/data/sub/large") || !f.Remove("app/data/a") {
		t.Error("what came with the package cannot be removed")
	}
	if f.Remove("app/a") {
		t.Error("a file of the package outside a volume was removed")
	}
	if err := f.Write("app/data/b", []byte("mine")); err != nil {
		t.Fatal(err)
	}

	f = &tree{store: s, pack: files("two")}
	if err := f.fill(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"app/data/a", "app/data/sub/large"} {
		if _, ok := f.Read(name); ok {
			t.Errorf("%s is back", name)
		}
	}
	if got, _ := f.Read("app/a"); string(got) != "two" {
		t.Errorf("outside the volume there is still %q", got)
	}
	if got, ok, _ := f.List("app/data"); !ok || !slices.Equal(got, []string{"b", "empty/", "sub/"}) {
		t.Errorf("in the volume: %q", got)
	}
	if got, ok, _ := f.List("app/data/sub"); !ok || len(got) != 0 {
		t.Errorf("below it: %q", got)
	}
	for key := range s {
		if len(key) > len(blockPrefix) && key[:len(blockPrefix)] == blockPrefix {
			t.Errorf("%q stayed", key)
		}
	}
}

// A folder whose name begins with a point is listed under that name.
func TestAFolderThatBeginsWithAPoint(t *testing.T) {
	code, err := Pack([]byte("\x7fELF"), map[string][]byte{".volumes/v/a": nil, ".conf": nil})
	if err != nil {
		t.Fatal(err)
	}
	p, err := unpack(code)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.folders[""]; !slices.Equal(got, []string{".conf", ".volumes/", "app"}) {
		t.Errorf("at the top: %q", got)
	}
	if got := p.folders[".volumes"]; !slices.Equal(got, []string{"v/"}) {
		t.Errorf("in it: %q", got)
	}
}
