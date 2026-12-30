package cgi

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// A volume is a folder that containers share, and that outlives them: what
// the package has for it is put there once, when the app has the volume for
// the first time. From then on its files are those that are stored, also
// when the app gets another package. So a database keeps its files, and may
// remove the ones it came with.

// volumePrefix is where it is noted that a volume was filled.
const volumePrefix = "volume/"

// volumeOf is the volume a file is in, or "".
func volumeOf(name string) string {
	rest, in := strings.CutPrefix(name, rv.Shared+"/")
	if !in {
		return ""
	}
	volume, _, _ := strings.Cut(rest, "/")
	return volume
}

// filled reports whether the files of the volume that name is in are the
// stored ones alone.
func (t *tree) filled(name string) bool {
	volume := volumeOf(name)
	if volume == "" {
		return false
	}
	if t.volumes[volume] {
		return true
	}
	t.work += blockWork
	_, is := t.shared()(volumePrefix + volume)
	if is { // others are not noted: a program can ask for any name
		if t.volumes == nil {
			t.volumes = map[string]bool{}
		}
		t.volumes[volume] = true
	}
	return is
}

// fill puts what the package has in each new volume.
func (t *tree) fill() error {
	if len(t.pack.folders[rv.Shared]) == 0 {
		return nil
	}
	fresh := map[string]bool{}
	for _, entry := range t.pack.folders[rv.Shared] {
		if volume, folder := strings.CutSuffix(entry, "/"); folder && !t.filled(rv.Shared+"/"+volume) {
			fresh[volume] = true
		}
	}
	if len(fresh) == 0 {
		return nil
	}
	if t.volumes == nil {
		t.volumes = map[string]bool{}
	}
	for _, name := range slices.Sorted(maps.Keys(t.pack.files)) { // what fails is the same on every node
		if !fresh[volumeOf(name)] {
			continue
		}
		data := t.pack.files[name]
		t.work += fillSteps + uint64(len(data))/4
		var err error
		if len(data) > rv.BlockSize {
			blocks := slices.Collect(slices.Chunk(data, rv.BlockSize))
			for i, b := range blocks {
				if !slices.ContainsFunc(b, func(c byte) bool { return c != 0 }) {
					blocks[i] = nil
				}
			}
			err = t.WriteBlocks(name, uint64(len(data)), blocks, make([]bool, len(blocks)))
		} else {
			err = t.Write(name, data)
		}
		if err != nil {
			return fmt.Errorf("the files of the volume %q: %w", volumeOf(name), err)
		}
	}
	for _, volume := range slices.Sorted(maps.Keys(fresh)) {
		if err := t.store.Set(volumePrefix+volume, []byte("1")); err != nil {
			return err
		}
		t.volumes[volume] = true
	}
	return nil
}

// fillSteps is the price of a file that is put in a volume, beside its bytes.
const fillSteps = 1000

// shelves is a Store for a run whose files are looked at afterwards.
type shelves map[string][]byte

func (s shelves) Get(key string) ([]byte, bool)      { v, ok := s[key]; return v, ok }
func (s shelves) Set(key string, value []byte) error { s[key] = slices.Clone(value); return nil }
func (s shelves) Del(key string) error               { delete(s, key); return nil }

// Keys implements state.Lister.
func (s shelves) Keys(prefix string) (keys []string, looked int) {
	for key := range s {
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	return keys, len(s)
}

var _ state.Lister = shelves{}

// maxPrepared is the most bytes the program may keep while it is prepared.
const maxPrepared = 2 << 30

// Prepare starts the program of a package once, here and not on the chain,
// until it listens, ends it with a signal as its image asks, and returns the
// files it wrote and the folders it made. A database makes its files when it
// starts for the first time, which takes many more steps than a start on the
// nodes may.
func Prepare(ctx context.Context, code []byte, signal int) (files map[string][]byte, folders []string, err error) {
	p, err := unpack(code)
	if err != nil {
		return nil, nil, err
	}
	kept := shelves{}
	t := &tree{store: kept, pack: p, starts: true, modules: true}
	m, err := p.load(t, 2*DefaultPages)
	if err != nil {
		return nil, nil, err
	}
	m.Keeps = maxPrepared
	run := func() error {
		for m.Halt == rv.Running && m.Cycles < compileLimit {
			if err := ctx.Err(); err != nil {
				return err
			}
			m.RunUntil(m.Cycles + 50_000_000)
		}
		return nil
	}
	failed := func(what string) error {
		return fmt.Errorf("%s after %d million steps: %s%s", what, m.Cycles/1e6, tail(m.LinuxOutput()), tail(m.LinuxErrors()))
	}
	if err := run(); err != nil {
		return nil, nil, err
	}
	if m.Halt != rv.Waiting {
		return nil, nil, failed("it did not come to listen")
	}
	m.Signal(uint64(signal))
	if err := run(); err != nil {
		return nil, nil, err
	}
	if m.Halt != rv.Exited {
		return nil, nil, failed("it did not end when it was asked to")
	}
	if m.KeepFiles(); m.FilesLost > 0 {
		return nil, nil, errors.New("it wrote more than can be kept")
	}
	files, err = prepared(t, kept, maxPrepared)
	return files, m.Made(), err
}

// prepared is what a program kept in its files, each read whole. A file in
// blocks is read at its length, also where it has none, so their lengths
// together may be most bytes.
func prepared(t *tree, kept shelves, most uint64) (map[string][]byte, error) {
	files := map[string][]byte{}
	names, _ := kept.Keys(filePrefix)
	for _, key := range names {
		files[key[len(filePrefix):]] = kept[key]
	}
	large, _ := kept.Keys(blockPrefix)
	total := uint64(0)
	for _, key := range large {
		if name := key[len(blockPrefix):]; !strings.Contains(name, "\x00") {
			size, _ := t.blockSize(name)
			if total += size; total > most {
				return nil, fmt.Errorf("its files are longer than %d MiB together", most>>20)
			}
			files[name], _ = t.Read(name)
		}
	}
	return files, nil
}
