package image

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/cgi"
)

// stopSignals are the signals an image may ask to be ended with.
var stopSignals = map[string]int{"": 15, "SIGHUP": 1, "SIGINT": 2, "SIGQUIT": 3, "SIGUSR1": 10, "SIGUSR2": 12, "SIGTERM": 15}

// prepare starts a database once, as its image starts it, and puts what it
// makes in its volumes in the files of the image. The container is returned with a volume at
// each of them: what is in a container without one is not kept for good.
func (c Container) prepare(ctx context.Context, log io.Writer) (Container, error) {
	files, start := c.image.files, c.image.said
	var volumes []string
	for _, v := range start.volumes {
		if v = strings.Trim(path.Clean("/"+v), "/"); v != "" {
			volumes = append(volumes, v)
		}
	}
	signal, known := stopSignals[start.signal]
	if !known {
		return c, fmt.Errorf("the image ends with the signal %q, which is not known here", start.signal)
	}
	maps.DeleteFunc(files, func(name string, _ node) bool { return unused(name) })
	fmt.Fprintf(log, "serv: %s: making its files: this takes a minute or two\n", c.Name)
	first := c
	first.image = &opened{maps.Clone(files), start}
	first.Database, first.After, first.Ready = false, nil, nil
	first.Mounts = slices.DeleteFunc(slices.Clone(c.Mounts), func(m Mount) bool { return m.Volume != "" })
	all, _, err := together(ctx, []Container{first}, nil, log)
	if err != nil {
		return c, err
	}
	code, err := write(all)
	if err != nil {
		return c, err
	}
	made, folders, err := cgi.Prepare(ctx, code, signal)
	if err != nil {
		return c, err
	}
	inside := func(name string) (string, bool) {
		name, mine := strings.CutPrefix(name, c.Name+"/")
		return name, mine && slices.ContainsFunc(volumes, func(v string) bool { return name == v || strings.HasPrefix(name, v+"/") })
	}
	for _, name := range folders {
		if name, ok := inside(name); ok {
			put(files, name, node{kind: tar.TypeDir})
		}
	}
	count, size := 0, 0
	for name, data := range made {
		if name, ok := inside(name); ok {
			put(files, name, node{kind: tar.TypeReg, data: data})
			count, size = count+1, size+len(data)
		}
	}
	if count == 0 {
		return c, fmt.Errorf("it made no files in %s", strings.Join(volumes, ", "))
	}
	const most = 60 << 20 // they are put in the volume in one piece of work, which writes at most state.MaxWritten
	if size > most {
		return c, fmt.Errorf("the files it starts with are %d MiB, and can be %d: put large data in later, with requests", size>>20, most>>20)
	}
	fmt.Fprintf(log, "serv: %s: %d files, %d MiB\n", c.Name, count, size>>20)
	c.Mounts = slices.DeleteFunc(slices.Clone(c.Mounts), func(m Mount) bool { return m.Volume == "" && slices.Contains(volumes, m.Target) })
	for i, v := range volumes {
		if !slices.ContainsFunc(c.Mounts, func(m Mount) bool { return m.Target == v || strings.HasPrefix(v, m.Target+"/") }) {
			c.Mounts = append(c.Mounts, Mount{Target: v, Volume: fmt.Sprintf("%s-data%d", c.Name, i+1)})
		}
	}
	return c, nil
}

// unused are parts of a Postgres image that nothing needs here: the
// compiler for long queries with what it compiles, and what is for people
// who write extensions. Without the first Postgres goes on by itself.
func unused(name string) bool {
	base := path.Base(name)
	return strings.HasPrefix(base, "libLLVM") || strings.HasPrefix(base, "llvmjit") ||
		strings.Contains("/"+name, "/lib/postgresql/bitcode/") || strings.Contains("/"+name, "/include/") && strings.HasPrefix(name, "usr/") ||
		strings.HasPrefix(name, "usr/local/share/doc/") || strings.HasPrefix(name, "usr/local/share/man/") || strings.HasSuffix(name, ".a")
}
