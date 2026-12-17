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
