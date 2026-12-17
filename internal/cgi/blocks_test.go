package cgi

import (
	"bytes"
	"fmt"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

func emptyTree() *tree {
	return &tree{store: state.Scratch(nil, 0), pack: &pack{files: map[string][]byte{}, folders: map[string][]string{"": nil}}}
}

// A file of zeros has no blocks, and leaves nothing behind when it goes.
func TestFilesOfNothingLeaveNothing(t *testing.T) {
	f := emptyTree()
	heap := func() int64 {
		runtime.GC()
		var s runtime.MemStats
		runtime.ReadMemStats(&s)
		return int64(s.HeapAlloc)
	}
	f.Work()
	before, began, work := heap(), time.Now(), uint64(0)
	const files = 100
	changed := make([]bool, 4096)
	for i := range changed {
		changed[i] = true
	}
	for i := range files {
		name := strings.Repeat("a", 190) + fmt.Sprint(i)
		if err := f.WriteBlocks(name, rv.MaxFile, make([][]byte, 4096), changed); err != nil {
			t.Fatal(err)
		}
		if !f.Remove(name) {
			t.Fatal("it stays")
		}
		work += f.Work()
	}
	took := time.Since(began)
	if held := heap() - before; held > files<<10 {
		t.Errorf("%d bytes a file stay", held/files)
	}
	info, _ := debug.ReadBuildInfo() // the race detector makes all of this slower
	race := info != nil && slices.Contains(info.Settings, debug.BuildSetting{Key: "-race", Value: "true"})
	if ns := uint64(took.Nanoseconds()) / work; ns > 100 && !race {
		t.Errorf("a step takes %d ns", ns)
	}
	runtime.KeepAlive(f)
}

// A block that becomes empty is gone from the store.
func TestAnEmptyBlockIsGone(t *testing.T) {
	f := emptyTree()
	b := bytes.Repeat([]byte{7}, rv.BlockSize)
	all := []bool{true, true, true}
	if err := f.WriteBlocks("f", 3*rv.BlockSize, [][]byte{b, b, b}, all); err != nil {
		t.Fatal(err)
	}
	if err := f.WriteBlocks("f", 3*rv.BlockSize, [][]byte{b, nil, nil}, all); err != nil {
		t.Fatal(err)
	}
	if got, _ := f.Read("f"); !bytes.Equal(got, append(bytes.Clone(b), make([]byte, 2*rv.BlockSize)...)) {
		t.Error("old blocks are there still")
	}
	if key := blockKey("f", 0xabc); key != "blocks/f\x000abc" {
		t.Errorf("the name of a block is %q", key)
	}
}

// Whoever may write to an app can store any value under the name of a file.
func TestASizeThatIsNone(t *testing.T) {
	for name, v := range map[string][]byte{"too large": {0x10, 0, 0, 0, 0, 0, 0, 0}, "too long": make([]byte, 9), "empty": {}} {
		f := emptyTree()
		if err := f.store.Set(blockPrefix+"f", v); err != nil {
			t.Fatal(err)
		}
		if err := f.store.Set(blockKey("f", 1), []byte("old")); err != nil {
			t.Fatal(err)
		}
		if _, ok := f.Read("f"); ok {
			t.Errorf("%s: it is a file", name)
		}
		other := emptyTree()
		if err := other.store.Set(blockPrefix+"f", v); err != nil || !other.Remove("f") || other.Remove("f") {
			t.Errorf("%s: it is not removed once, %v", name, err)
		}
		done := make(chan error)
		go func() { done <- f.WriteBlocks("f", 2*rv.BlockSize, [][]byte{[]byte("new"), nil}, []bool{true, true}) }()
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(20 * time.Second):
			t.Fatalf("%s: it does not end", name)
		}
		if got, ok := f.Read("f"); !ok || !bytes.Equal(bytes.TrimRight(got, "\x00"), []byte("new")) {
			t.Errorf("%s: it reads as %d bytes, %v", name, len(got), ok)
		}
	}
}

// What a program asks for has its price and leaves nothing, also when there
// is nothing, or when others stored a long value under the name.
func TestAskingLeavesNothing(t *testing.T) {
	f := emptyTree()
	f.Work()
	for i := range 1000 {
		f.filled(fmt.Sprintf("%s/v%d/f", rv.Shared, i))
	}
	if n := f.Work(); len(f.volumes) != 0 || n < 1000*blockWork {
		t.Errorf("%d volumes are noted, for %d steps", len(f.volumes), n)
	}

	if err := f.store.Set(blockPrefix+"f", make([]byte, state.MaxAppValue)); err != nil {
		t.Fatal(err)
	}
	result := testing.Benchmark(func(b *testing.B) {
		b.ReportAllocs()
		for range b.N {
			f.ReadBlocks("f")
		}
	})
	if n := result.AllocedBytesPerOp(); n > 4096 {
		t.Errorf("a look at a long value copies %d bytes", n)
	}

	names := make([]string, 5000)
	f.pack.files = map[string][]byte{}
	for i := range names {
		names[i] = fmt.Sprintf("f%04d", i)
		f.pack.files[rv.Shared+"/v/"+names[i]] = nil
	}
	f.pack.folders[rv.Shared+"/v"] = names
	if err := f.store.Set(volumePrefix+"v", []byte{1}); err != nil {
		t.Fatal(err)
	}
	if entries, _, work := f.List(rv.Shared + "/v"); len(entries) != 0 || work < 10*5000 {
		t.Errorf("a folder of 5000 files that went tells %d, for %d steps", len(entries), work)
	}
}
