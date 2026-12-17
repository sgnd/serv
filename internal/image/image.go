// Package image makes a package for serv of a container image: the archive
// that `docker save`, `podman save` or `docker buildx build --output
// type=oci` writes. It runs where an app is deployed, not on the nodes:
// they only see the package (internal/cgi).
package image

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/cgi"
)

// Processor is the only one serv has: its machine is RISC-V, 64 bit.
const Processor = "riscv64"

// maxLayer is the most bytes of one layer when it is unpacked.
const maxLayer = 1 << 30

// Is reports whether data is the archive of an image.
func Is(data []byte) bool {
	r := tar.NewReader(bytes.NewReader(data))
	for range 10_000 { // an image says what it is among its first files or its last
		h, err := r.Next()
		if err != nil {
			return false
		}
		switch path.Clean(h.Name) {
		case "oci-layout", "manifest.json", "index.json":
			return true
		case cgi.ProgramName, cgi.StartName:
			return false
		}
	}
	return false
}

// config is what an image says about how it is started.
type config struct {
	Architecture string `json:"architecture"`
	Config       struct {
		Entrypoint []string
		Cmd        []string
		Env        []string
		WorkingDir string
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

// Pack reads the archive of an image and makes a package of it: its files,
// and how it is started. An app in Python is started here once, see
// cgi.Compiled; log is told of it.
func Pack(archive []byte, log io.Writer) ([]byte, error) {
	blobs := map[string][]byte{}
	r := tar.NewReader(bytes.NewReader(archive))
	for {
		h, err := r.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("the image: %w", err)
		}
		name := path.Clean(h.Name)
		switch h.Typeflag {
		case tar.TypeReg:
			if blobs[name], err = io.ReadAll(r); err != nil {
				return nil, fmt.Errorf("the image: %w", err)
			}
		case tar.TypeSymlink: // how older versions of docker name a layer twice
			blobs[name] = blobs[path.Join(path.Dir(name), h.Linkname)]
		}
	}
	about, layers, err := parts(blobs)
	if err != nil {
		return nil, err
	}
	var c config
	if err := json.Unmarshal(about, &c); err != nil {
		return nil, fmt.Errorf("the configuration of the image: %w", err)
	}
	if c.Architecture != Processor {
		return nil, fmt.Errorf("the image is for the processor %q; serv runs images for %s: build it with --platform linux/%s", c.Architecture, Processor, Processor)
	}
	files := map[string]node{}
	for _, layer := range layers {
		if err := lay(files, layer); err != nil {
			return nil, err
		}
	}
	start := cgi.Start{Args: slices.Concat(c.Config.Entrypoint, c.Config.Cmd), Env: c.Config.Env, Folder: c.Config.WorkingDir}
	if len(start.Args) == 0 {
		return nil, errors.New("the image says nothing about what to start: it needs a CMD or an ENTRYPOINT")
	}
	if !slices.ContainsFunc(start.Env, func(e string) bool { return strings.HasPrefix(e, "HOME=") }) {
		start.Env = append(slices.Clone(start.Env), "HOME=/root") // as docker does for the user root
	}
	if folder := strings.Trim(path.Clean("/"+start.Folder), "/"); folder != "" {
		if _, there := files[folder]; !there { // WORKDIR makes the folder; not every tool writes it down
			files[folder] = node{kind: tar.TypeDir}
		}
	}
	files[cgi.StartName] = node{kind: tar.TypeReg, data: start.Bytes()}
	code, err := write(files)
	if err != nil {
		return nil, err
	}
	if err := cgi.Check(code); err != nil {
		return nil, err
	}
	if !cgi.HoldsPython(code) {
		return code, nil
	}
	fmt.Fprintln(log, "serv: starting the app here once, to bring the modules Python compiles")
	compiled, steps, err := cgi.Compiled(code)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(log, "serv: %d modules compiled in %d million steps\n", len(compiled), steps/1e6)
	for name, data := range compiled {
		files[name] = node{kind: tar.TypeReg, data: data}
	}
	if code, err = write(files); err != nil {
		return nil, err
	}
	return code, cgi.Check(code)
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
					next = m.Digest
					break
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

// lay puts a layer over files: what it holds takes the place of what was
// there, and a name ".wh.x" takes x away.
func lay(files map[string]node, layer []byte) error {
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
	remove := func(name string, itself bool) {
		maps.DeleteFunc(files, func(n string, _ node) bool { return itself && n == name || strings.HasPrefix(n, name+"/") })
	}
	fresh := map[string]bool{} // what this layer brought: an opaque folder keeps it
	limited := &io.LimitedReader{R: from, N: maxLayer}
	r := tar.NewReader(limited)
	for {
		h, err := r.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			if limited.N == 0 {
				return fmt.Errorf("a layer of the image is larger than %d bytes", maxLayer)
			}
			return fmt.Errorf("a layer of the image: %w", err)
		}
		name := strings.TrimPrefix(path.Clean("/"+h.Name), "/")
		dir, base := path.Split(name)
		dir = strings.TrimSuffix(dir, "/")
		switch {
		case name == "":
			continue
		case base == ".wh..wh..opq":
			maps.DeleteFunc(files, func(n string, _ node) bool {
				return !fresh[n] && (dir == "" || strings.HasPrefix(n, dir+"/"))
			})
			continue
		case strings.HasPrefix(base, ".wh."):
			remove(path.Join(dir, base[len(".wh."):]), true)
			continue
		}
		var n node
		switch h.Typeflag {
		case tar.TypeReg:
			n.kind = tar.TypeReg
			if n.data, err = io.ReadAll(r); err != nil {
				return fmt.Errorf("a layer of the image: %s: %w", name, err)
			}
		case tar.TypeLink:
			first, ok := files[strings.TrimPrefix(path.Clean("/"+h.Linkname), "/")]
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
		if n.kind != tar.TypeDir { // what was below it, if it was a folder
			remove(name, false)
		}
		files[name], fresh[name] = n, true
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
	first := map[*byte]string{} // a content that has many names is written once
	for _, name := range slices.Sorted(maps.Keys(files)) {
		n := files[name]
		h := &tar.Header{Name: name, Typeflag: n.kind, Linkname: n.target, Size: int64(len(n.data)), Mode: 0o644}
		if len(n.data) > 0 {
			if other, again := first[&n.data[0]]; again {
				h.Typeflag, h.Linkname, h.Size, n.data = tar.TypeLink, other, 0, nil
			} else {
				first[&n.data[0]] = name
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
