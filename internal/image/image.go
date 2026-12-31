// Package image makes a package for serv of a container image: the archive
// that `docker save`, `podman save` or `docker buildx build --output
// type=oci` writes. It runs where an app is deployed, not on the nodes:
// they only see the package (internal/cgi).
package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/state"
)

// Processor is the only one serv has: its machine is RISC-V, 64 bit.
const Processor = "riscv64"

const (
	// maxBytes is the most an image may hold, with all its layers unpacked.
	maxBytes = 1 << 30
	// maxTar is the same with what is not content: headers and what pads them.
	maxTar = 2 << 30
	// maxName is the most bytes of a name, and of what a link stands for.
	maxName = 4 << 10
	// maxEntries is the most names in all its layers.
	maxEntries = 100_000
	// maxLooks is the most names looked at to take files away again.
	maxLooks = 1 << 27
)

// budget is what is left of these limits while an image is read: an archive
// of a few bytes can hold very much.
type budget struct {
	ctx                        context.Context
	bytes, tar, entries, looks int64
}

// limited counts what is read from from.
type limited struct {
	from io.Reader
	left *budget
}

func (l limited) Read(p []byte) (int, error) {
	n, err := l.from.Read(p)
	if l.left.tar -= int64(n); l.left.tar < 0 {
		return 0, fmt.Errorf("more than %d bytes of archives when they are unpacked", int64(maxTar))
	}
	return n, err
}

// next is the next entry of an archive, and its content.
func (b *budget) next(r *tar.Reader) (*tar.Header, []byte, error) {
	h, err := r.Next()
	if err != nil {
		return nil, nil, err
	}
	if err := b.ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(h.Name) > maxName || len(h.Linkname) > maxName {
		return nil, nil, fmt.Errorf("a name longer than %d bytes", maxName)
	}
	if b.entries--; b.entries < 0 {
		return nil, nil, fmt.Errorf("more than %d files and folders", maxEntries)
	}
	if h.Typeflag == tar.TypeGNUSparse || h.PAXRecords["GNU.sparse.major"] != "" || h.PAXRecords["GNU.sparse.map"] != "" {
		return nil, nil, fmt.Errorf("%s is a file with holes (sparse), which is not read", h.Name)
	}
	if h.Typeflag != tar.TypeReg {
		return h, nil, nil
	}
	if b.bytes -= h.Size; b.bytes < 0 {
		return nil, nil, fmt.Errorf("more than %d bytes when it is unpacked", maxBytes)
	}
	data, err := io.ReadAll(r)
	return h, data, err
}

// Is reports whether data is the archive of an image. A package of serv, which
// can hold files of any name, is none.
func Is(data []byte) bool {
	image := false
	r := tar.NewReader(bytes.NewReader(data))
	for range maxEntries {
		h, err := r.Next()
		if err != nil {
			break
		}
		switch path.Clean(h.Name) {
		case cgi.ProgramName, cgi.StartName:
			return false
		case "oci-layout":
			image = true
		case "manifest.json":
			var list []struct{ Config string }
			if h.Size < 1<<20 && json.NewDecoder(r).Decode(&list) == nil && len(list) > 0 && list[0].Config != "" {
				image = true
			}
		}
	}
	return image
}

// config is what an image says about how it is started.
type config struct {
	Architecture string `json:"architecture"`
	Config       struct {
		Entrypoint []string
		Cmd        []string
		Env        []string
		WorkingDir string
		Volumes    map[string]struct{}
		StopSignal string
	} `json:"config"`
}

type descriptor struct {
	Digest   string `json:"digest"`
	Platform *struct {
		Architecture string `json:"architecture"`
		OS           string `json:"os"`
	} `json:"platform"`
}

// node is one name in the file system of the image.
type node struct {
	kind   byte // tar.TypeReg, tar.TypeDir or tar.TypeSymlink
	data   []byte
	target string
}

// said is what an image says about its start.
type said struct {
	entrypoint, command, env []string
	folder                   string
	volumes                  []string // the folders that outlive a container
	signal                   string   // that ends it
}

// Pack reads the archive of an image and makes a package of it: its files,
// and how it is started. An app in Python is started here once, see
// cgi.Compiled; log is told of it. migrate is the migration step of the app, a
// program of the image and its arguments, when it has one: see cgi.Start.
func Pack(ctx context.Context, archive []byte, engine state.SQLEngine, log io.Writer, migrate ...string) ([]byte, error) {
	files, c, err := read(ctx, archive)
	if err != nil {
		return nil, err
	}
	start := cgi.Start{Args: slices.Concat(c.entrypoint, c.command), Env: c.env, Migrate: migrate}
	if len(start.Args) == 0 {
		return nil, errors.New("the image says nothing about what to start: it needs a CMD or an ENTRYPOINT")
	}
	start.Folder = folder(files, c.folder)
	var names []string
	for _, e := range start.Env {
		name, _, _ := strings.Cut(e, "=")
		names = append(names, name)
	}
	fmt.Fprintf(log, "serv: every node of the app gets the files of the image and these variables with their values: %s\n", strings.Join(names, ", "))
	files[cgi.StartName] = node{kind: tar.TypeReg, data: cgi.StartFile(start)}
	return finish(ctx, files, false, engine, log)
}

// read reads the archive of an image: its files, and what it says.
func read(ctx context.Context, archive []byte) (map[string]node, said, error) {
	blobs := map[string][]byte{}
	left := &budget{ctx, maxBytes + int64(len(archive)), maxTar, maxEntries, maxLooks}
	r := tar.NewReader(bytes.NewReader(archive))
	for {
		h, data, err := left.next(r)
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, said{}, fmt.Errorf("the image: %w", err)
		}
		name := path.Clean(h.Name)
		switch h.Typeflag {
		case tar.TypeReg:
			blobs[name] = data
		case tar.TypeSymlink: // how older versions of docker name a layer twice
			blobs[name] = blobs[path.Join(path.Dir(name), h.Linkname)]
		}
	}
	about, layers, err := parts(blobs)
	if err != nil {
		return nil, said{}, err
	}
	var c config
	if err := json.Unmarshal(about, &c); err != nil {
		return nil, said{}, fmt.Errorf("the configuration of the image: %w", err)
	}
	if c.Architecture != Processor {
		return nil, said{}, fmt.Errorf("the image is for the processor %q; serv runs images for %s: build it with --platform linux/%s", c.Architecture, Processor, Processor)
	}
	files := map[string]node{}
	for _, layer := range layers {
		if err := lay(files, layer, left); err != nil {
			return nil, said{}, err
		}
	}
	env := c.Config.Env
	if !slices.ContainsFunc(env, func(e string) bool { return strings.HasPrefix(e, "HOME=") }) {
		env = append(slices.Clone(env), "HOME=/root") // as docker does for the user root
	}
	return files, said{c.Config.Entrypoint, c.Config.Cmd, env, c.Config.WorkingDir, slices.Sorted(maps.Keys(c.Config.Volumes)), c.Config.StopSignal}, nil
}

// finish makes the package. With trial it is started here once in any case,
// and must come to listen; else only an app in Python is.
func finish(ctx context.Context, files map[string]node, trial bool, engine state.SQLEngine, log io.Writer) ([]byte, error) {
	code, err := write(files)
	if err != nil {
		return nil, err
	}
	if err := cgi.Check(code); err != nil {
		return nil, err
	}
	python := cgi.HoldsPython(code)
	if !python && !trial {
		return code, nil
	}
	fmt.Fprintln(log, "serv: starting the app here once, to see how it goes and to bring the modules Python compiles")
	compiled, listens, end, err := cgi.Compiled(ctx, code, engine)
	if err != nil {
		return nil, err
	}
	if trial && !listens {
		return nil, fmt.Errorf("%w: %s", errSilent, end)
	}
	fmt.Fprintf(log, "serv: %s; %d modules compiled\n", end, len(compiled))
	if len(compiled) == 0 {
		return code, fits(code, trial, engine)
	}
	for name, data := range compiled {
		put(files, name, node{kind: tar.TypeReg, data: data})
	}
	if code, err = write(files); err != nil {
		return nil, err
	}
	if err := cgi.Check(code); err != nil {
		return nil, err
	}
	return code, fits(code, trial, engine)
}

// fits starts the finished package as a node does, with a node's limits.
func fits(code []byte, trial bool, engine state.SQLEngine) error {
	if trial && !cgi.Starts(code, engine) {
		return fmt.Errorf("%w within the steps a node gives it to start (%d million for a container, at most four times that)", errSilent, cgi.StartLimit/1_000_000)
	}
	return nil
}

// parts finds the configuration and the layers of the image for our
// processor, from the lowest layer up.
func parts(blobs map[string][]byte) (about []byte, layers [][]byte, err error) {
	blob := func(digest string) ([]byte, error) {
		kind, hex, _ := strings.Cut(digest, ":")
		data, ok := blobs["blobs/"+kind+"/"+hex]
		if !ok {
			return nil, fmt.Errorf("the image does not hold its part %s", digest)
		}
		return data, nil
	}
	if index, ok := blobs["index.json"]; ok {
		for range 4 { // an index can name an index
			var list struct {
				Manifests []descriptor `json:"manifests"`
				Config    *descriptor  `json:"config"`
				Layers    []descriptor `json:"layers"`
			}
			if err := json.Unmarshal(index, &list); err != nil {
				return nil, nil, fmt.Errorf("the index of the image: %w", err)
			}
			if list.Config != nil {
				if about, err = blob(list.Config.Digest); err != nil {
					return nil, nil, err
				}
				for _, l := range list.Layers {
					data, err := blob(l.Digest)
					if err != nil {
						return nil, nil, err
					}
					layers = append(layers, data)
				}
				return about, layers, nil
			}
			next, have := "", []string{}
			for _, m := range list.Manifests {
				if m.Platform == nil || m.Platform.Architecture == Processor && m.Platform.OS == "linux" {
					if next != "" && next != m.Digest {
						return nil, nil, errors.New("the archive holds more than one image: save one")
					}
					next = m.Digest
					continue
				}
				have = append(have, m.Platform.OS+"/"+m.Platform.Architecture)
			}
			if next == "" {
				return nil, nil, fmt.Errorf("the image is for %s; serv runs images for linux/%s: build it with --platform linux/%s", strings.Join(have, ", "), Processor, Processor)
			}
			if index, err = blob(next); err != nil {
				return nil, nil, err
			}
		}
		return nil, nil, errors.New("the index of the image names index after index")
	}
	var list []struct {
		Config string
		Layers []string
	}
	if err := json.Unmarshal(blobs["manifest.json"], &list); err != nil || len(list) == 0 {
		return nil, nil, errors.New("this is no archive of a container image: it has no index.json and no manifest.json")
	}
	if len(list) > 1 {
		return nil, nil, fmt.Errorf("the archive holds %d images: save one", len(list))
	}
	for _, name := range list[0].Layers {
		data, ok := blobs[path.Clean(name)]
		if !ok {
			return nil, nil, fmt.Errorf("the image does not hold its layer %s", name)
		}
		layers = append(layers, data)
	}
	about, ok := blobs[path.Clean(list[0].Config)]
	if !ok {
		return nil, nil, errors.New("the image does not hold its configuration")
	}
	return about, layers, nil
}

// real is the name that name stands for when a folder on its way, or with
// last the name itself, is a link. It stays inside the image.
func real(files map[string]node, name string, last bool) string {
	for range 40 { // as many links as Linux follows
		changed := false
		for end := range len(name) + 1 {
			if end < len(name) && name[end] != '/' || end == len(name) && !last {
				continue
			}
			n, ok := files[name[:end]]
			if !ok || n.kind != tar.TypeSymlink {
				continue
			}
			to := n.target
			if strings.HasPrefix(to, outside) { // a volume
				return to + name[end:]
			}
			if !strings.HasPrefix(to, "/") {
				to = path.Dir("/"+name[:end]) + "/" + to
			}
			name, changed = strings.TrimPrefix(path.Clean(to+name[end:]), "/"), true
			break
		}
		if !changed || len(name) > maxName {
			break
		}
	}
	return name
}

// above makes a folder of everything on the way to name.
func above(files map[string]node, name string) {
	for dir := path.Dir(name); dir != "." && files[dir].kind != tar.TypeDir; dir = path.Dir(dir) {
		files[dir] = node{kind: tar.TypeDir}
	}
}

// lay puts a layer over files: what it holds takes the place of what was
// there, and a name ".wh.x" takes x of the layers below away.
func lay(files map[string]node, layer []byte, left *budget) error {
	var from io.Reader = bytes.NewReader(layer)
	switch {
	case bytes.HasPrefix(layer, []byte("\x1f\x8b")):
		z, err := gzip.NewReader(from)
		if err != nil {
			return fmt.Errorf("a layer of the image: %w", err)
		}
		from = z
	case bytes.HasPrefix(layer, []byte("\x28\xb5\x2f\xfd")):
		return errors.New("a layer of the image is packed with zstd: build it with compression gzip")
	}
	fresh := map[string]bool{} // what this layer brought
	remove := func(gone func(name string) bool) error {
		if left.looks -= int64(len(files)); left.looks < 0 {
			return errors.New("a layer of the image takes too many files away")
		}
		maps.DeleteFunc(files, func(n string, _ node) bool { return gone(n) })
		return nil
	}
	r := tar.NewReader(limited{from, left})
	for {
		h, data, err := left.next(r)
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("a layer of the image: %w", err)
		}
		name := real(files, strings.TrimPrefix(path.Clean("/"+h.Name), "/"), false)
		if len(name) > maxName { // a link can lead to a longer one
			return fmt.Errorf("a layer of the image: a name longer than %d bytes", maxName)
		}
		dir, base := path.Split(name)
		dir = strings.TrimSuffix(dir, "/")
		switch {
		case name == "" || strings.HasPrefix(base, "._"): // what the tar of macOS adds for itself
			continue
		case base == ".wh..wh..opq":
			if err := remove(func(n string) bool { return !fresh[n] && (dir == "" || strings.HasPrefix(n, dir+"/")) }); err != nil {
				return err
			}
			continue
		case strings.HasPrefix(base, ".wh."):
			old := path.Join(dir, base[len(".wh."):])
			if err := remove(func(n string) bool { return !fresh[n] && (n == old || strings.HasPrefix(n, old+"/")) }); err != nil {
				return err
			}
			continue
		}
		var n node
		switch h.Typeflag {
		case tar.TypeReg:
			n = node{kind: tar.TypeReg, data: data}
		case tar.TypeLink:
			first, ok := files[real(files, strings.TrimPrefix(path.Clean("/"+h.Linkname), "/"), false)]
			if !ok || first.kind != tar.TypeReg {
				return fmt.Errorf("a layer of the image has %q as another name of %q, which is not there", name, h.Linkname)
			}
			n = first
		case tar.TypeSymlink:
			n = node{kind: tar.TypeSymlink, target: h.Linkname}
		case tar.TypeDir:
			n.kind = tar.TypeDir
		default: // a device, a pipe: a program in serv has none
			continue
		}
		if files[name].kind == tar.TypeDir && n.kind != tar.TypeDir { // what was in the folder goes with it
			if err := remove(func(n string) bool { return strings.HasPrefix(n, name+"/") }); err != nil {
				return err
			}
		}
		above(files, name)
		files[name] = n
		for at := name; at != "." && !fresh[at]; at = path.Dir(at) { // the way to it is kept too
			fresh[at] = true
		}
	}
}

// write makes the package, the same bytes for the same files.
func write(files map[string]node) ([]byte, error) {
	var out bytes.Buffer
	z, err := gzip.NewWriterLevel(&out, gzip.BestCompression) // a chain takes money for every byte
	if err != nil {
		return nil, err
	}
	w := tar.NewWriter(z)
	first := map[[32]byte]string{} // a content that has many names is written once
	for _, name := range slices.Sorted(maps.Keys(files)) {
		n := files[name]
		h := &tar.Header{Name: name, Typeflag: n.kind, Linkname: n.target, Size: int64(len(n.data)), Mode: 0o644}
		if len(n.data) > 0 {
			sum := sha256.Sum256(n.data)
			if other, again := first[sum]; again {
				h.Typeflag, h.Linkname, h.Size, n.data = tar.TypeLink, other, 0, nil
			} else {
				first[sum] = name
			}
		}
		if n.kind == tar.TypeDir {
			h.Name += "/"
		}
		if err := w.WriteHeader(h); err != nil {
			return nil, err
		}
		if _, err := w.Write(n.data); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(w.Close(), z.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
