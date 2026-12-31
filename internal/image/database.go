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

// recognized is the containers with their images read, and with what follows
// from an image that is a database: it is prepared, it is kept small, and
// who needs it waits until it listens.
func recognized(ctx context.Context, containers []Container, log io.Writer) ([]Container, error) {
	list := slices.Clone(containers)
	var databases []string
	for i := range list {
		c := &list[i]
		if c.image == nil {
			files, start, err := read(ctx, c.Archive)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", c.Name, err)
			}
			c.image = &opened{files, start}
		}
		if !c.Database {
			if !c.postgres() {
				continue
			}
			if i == 0 {
				return nil, fmt.Errorf("%s: its image is a database, and requests from outside go to it: they need a service that speaks HTTP", c.Name)
			}
			fmt.Fprintf(log, "serv: %s: its image says that it is a Postgres database\n", c.Name)
			c.Database = true
		}
		c.small()
		databases = append(databases, c.Name)
	}
	for i := range list {
		c := &list[i]
		for _, name := range databases {
			if name == c.Name || !slices.Contains(c.Needs, name) {
				continue
			}
			c.After = slices.DeleteFunc(slices.Clone(c.After), func(n string) bool { return n == name }) // a database never ends
			if !slices.Contains(c.Ready, name) {
				c.Ready = append(slices.Clone(c.Ready), name)
			}
		}
	}
	return list, nil
}

// postgres reports whether the container starts a Postgres server, by what
// its image says and not by its name: the image names the folder of the
// data, holds the server beside the program that makes its files, and the
// server is what is started. An image of Postgres that only runs a client is
// none.
func (c Container) postgres() bool {
	if !slices.ContainsFunc(c.image.env, func(e string) bool { return strings.HasPrefix(e, "PGDATA=") }) {
		return false
	}
	start, err := c.start(c.image.entrypoint, c.image.command, c.image.env, c.image.folder)
	if err != nil {
		return false // it is told where the container is started
	}
	first, second := path.Base(start.Args[0]), ""
	if len(start.Args) > 1 {
		second = start.Args[1]
	}
	// A script may stand before the server. That of the official image puts
	// the name of the server before options.
	script := strings.HasSuffix(first, ".sh") && (path.Base(second) == "postgres" || first == "docker-entrypoint.sh" && strings.HasPrefix(second, "-"))
	if first != "postgres" && !script {
		return false
	}
	for name := range c.image.files {
		if path.Base(name) == "initdb" {
			if _, there := c.image.files[path.Join(path.Dir(name), "postgres")]; there {
				return true
			}
		}
	}
	return false
}

// small fills in what makes a Postgres small, where neither the file nor the
// image says anything about it: every request pays for the memory the app has.
func (c *Container) small() {
	if c.Command == nil && c.Entrypoint == nil && slices.Equal(c.image.command, []string{"postgres"}) {
		c.Command = []string{"postgres", "-c", "shared_buffers=8MB", "-c", "max_connections=50"}
	}
	const how = "POSTGRES_INITDB_ARGS="
	if !slices.ContainsFunc(slices.Concat(c.Env, c.image.env), func(e string) bool { return strings.HasPrefix(e, how) }) {
		c.Env = append(slices.Clone(c.Env), how+"--wal-segsize=1")
	}
}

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
		strings.Contains("/"+name, "/lib/postgresql/") && strings.Contains(name, "/bitcode/") || // Debian has the version in between
		strings.Contains("/"+name, "/include/") && strings.HasPrefix(name, "usr/") ||
		strings.HasPrefix(name, "usr/local/share/doc/") || strings.HasPrefix(name, "usr/local/share/man/") || strings.HasSuffix(name, ".a")
}
