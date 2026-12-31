package image

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// Container is one of several that make an app together, and what a compose
// file says about it.
type Container struct {
	Name       string
	Names      []string // others it has
	Archive    []byte   // of its image
	Entrypoint []string // nil: that of the image
	Command    []string // nil: that of the image, unless Entrypoint is there
	Env        []string // comes before that of the image
	Folder     string   // empty: that of the image
	Front      int      // of the first: the port requests from outside go to
	After      []string
	Ready      []string // those that have to listen before it starts
	Needs      []string // those it asks for; one that is a database has to listen before it starts
	Mounts     []Mount
	// Database: it is started once before the app is deployed, and what it
	// makes in the volumes of its image comes with the app. Compose sets it
	// too, for an image that says it is one: see postgres.
	Database bool

	image *opened // what Archive holds, when it was read before
}

// opened is an image that was read.
type opened struct {
	files map[string]node
	said
}

// Mount puts something else at a path of a container.
type Mount struct {
	Target string // a clean name
	Volume string // the volume that is there, or
	File   []byte // the file that is there, or
	// Files are those of the folder that is there. All three empty: what the
	// image has there stays, also when another mount covers it.
	Files map[string][]byte
}

// Compose makes one package of containers. Requests from outside go to the
// first. inside are the names of the services serv has itself; secrets
// are texts that must not be in the package, in small letters or capitals. The app is
// started here once: one that does not come to listen is not worth paying for.
func Compose(ctx context.Context, containers []Container, inside []string, secrets []string, engine state.SQLEngine, log io.Writer) ([]byte, error) {
	containers, err := recognized(ctx, containers, log)
	if err != nil {
		return nil, err
	}
	files, variables, err := together(ctx, containers, inside, log)
	if err != nil {
		return nil, err
	}
	for _, secret := range secrets {
		secret = strings.TrimPrefix(strings.ToLower(strings.TrimSpace(secret)), "0x")
		for name, n := range files {
			if secret != "" && bytes.Contains(bytes.ToLower(n.data), []byte(secret)) {
				return nil, fmt.Errorf("a key of serv is in %q, and all of that goes to every node of the app: take it out", name)
			}
		}
	}
	fmt.Fprintf(log, "serv: every node of the app gets the files of the images and these variables with their values: %s\n", strings.Join(variables, ", "))
	return finish(ctx, files, true, engine, log)
}

// together is the files of all containers, each in its own folder, with how
// they are started, and the names of the variables in their environments.
func together(ctx context.Context, containers []Container, inside []string, log io.Writer) (all map[string]node, variables []string, err error) {
	if len(containers) > rv.MaxContainers {
		return nil, nil, fmt.Errorf("the app has %d containers; the most is %d", len(containers), rv.MaxContainers)
	}
	hosts := "127.0.0.1 localhost\n"
	for i, c := range containers {
		hosts += fmt.Sprintf("127.0.1.%d %s\n", i+1, strings.Join(append([]string{c.Name}, c.Names...), " "))
	}
	if len(inside) > 0 {
		hosts += "127.0.0.1 " + strings.Join(inside, " ") + "\n"
	}
	all = map[string]node{}
	var starts []cgi.Start
	public, placed := map[string]bool{}, map[string]node{}
	for i, c := range containers {
		if c.image == nil {
			files, start, err := read(ctx, c.Archive)
			if err != nil {
				return nil, nil, fmt.Errorf("%s: %w", c.Name, err)
			}
			c.image = &opened{files, start}
		}
		files, start := c.image.files, c.image.said
		if c.Database {
			if c, err = c.prepare(ctx, log); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		s, err := c.start(start.entrypoint, start.command, start.env, start.folder)
		if err != nil {
			return nil, nil, err
		}
		for _, e := range s.Env {
			name, _, _ := strings.Cut(e, "=")
			if name == "SERV_KEY" || name == "SERV_READ_KEY" {
				return nil, nil, fmt.Errorf("%s: %s is a key of serv and every node of the app gets all variables: take it out", c.Name, name)
			}
			public[name] = true
		}
		s.Folder = folder(files, s.Folder)
		if i > 0 { // requests from outside go to the first
			s.Front = 0
		}
		starts = append(starts, s)
		for _, m := range c.Mounts {
			if m.Volume != "" {
				begin(files, all, m)
			}
		}
		// A folder first, then what is put somewhere in it.
		mounts := slices.SortedStableFunc(slices.Values(c.Mounts), func(a, b Mount) int {
			return strings.Count(a.Target, "/") - strings.Count(b.Target, "/")
		})
		mine := map[string]bool{}
		for _, m := range mounts {
			if err := c.mount(files, all, mine, m); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", c.Name, err)
			}
		}
		for _, name := range slices.Sorted(maps.Keys(placed)) {
			if was, is := placed[name], all[name]; was.kind != is.kind || was.target != is.target || !bytes.Equal(was.data, is.data) {
				return nil, nil, fmt.Errorf("%s: another container has the same volume and puts something else at %q in it", c.Name, strings.TrimPrefix(name, rv.Shared+"/"))
			}
		}
		for name := range mine {
			if n, there := all[name]; there {
				placed[name] = n
			}
		}
		at, file := real(files, "etc/hosts", true), node{kind: tar.TypeReg, data: []byte(hosts)}
		if at, out := strings.CutPrefix(at, outside); out {
			put(all, at, file)
			delete(placed, at) // it is serv's own, whoever mounts something there
		} else {
			put(files, at, file)
		}
		below(all, c.Name, files)
	}
	all[cgi.StartName] = node{kind: tar.TypeReg, data: cgi.StartFile(starts...)}
	return all, slices.Sorted(maps.Keys(public)), nil
}

// start is how the container is started, when the image says this.
func (c Container) start(entrypoint, command, env []string, dir string) (cgi.Start, error) {
	if c.Entrypoint != nil {
		entrypoint, command = c.Entrypoint, nil
	}
	if c.Command != nil {
		command = c.Command
	}
	s := cgi.Start{Container: c.Name, After: c.After, Ready: c.Ready, Front: c.Front, Args: slices.Concat(entrypoint, command), Env: slices.Concat(c.Env, env), Folder: dir}
	if c.Folder != "" {
		s.Folder = path.Join("/", dir, c.Folder)
	}
	if len(s.Args) == 0 {
		return s, fmt.Errorf("%s: neither the file nor the image says what to start", c.Name)
	}
	return s, nil
}

// begin makes the volume of a mount, when it is not there yet, with what the
// image has at that place.
func begin(files, all map[string]node, m Mount) {
	to := rv.Shared + "/" + m.Volume
	if _, known := all[to]; known {
		return
	}
	put(all, to, node{kind: tar.TypeDir})
	at := real(files, m.Target, true) + "/"
	if strings.HasPrefix(at, outside) {
		return
	}
	for name, n := range files {
		if !strings.HasPrefix(name, at) {
			continue
		}
		if n.kind == tar.TypeSymlink {
			leads := real(files, name, true)
			if !strings.HasPrefix(leads, at) {
				continue // from a volume no link leads into a container
			}
			n.target = "/" + to + "/" + leads[len(at):]
		}
		put(all, to+"/"+name[len(at):], n)
	}
}

// mount puts m in the files of the container, or in those of the volume that
// is at that place. mine gets the names that are put in volumes.
func (c Container) mount(files, all map[string]node, mine map[string]bool, m Mount) error {
	at := real(files, m.Target, true)
	if at == "" || at == rv.Shared || strings.HasPrefix(at, rv.Shared+"/") {
		return fmt.Errorf("nothing can be put at %q", "/"+m.Target)
	}
	own, link := files, outside
	if in, out := strings.CutPrefix(at, outside); out {
		at, files, link = real(all, in, false), all, "/" // a link there is replaced, not followed
	}
	var keeps []string // what the image has under a mount of its own stays
	for _, o := range c.Mounts {
		if o.Volume == "" && o.File == nil && o.Files == nil {
			keep := real(own, o.Target, true)
			in, out := strings.CutPrefix(keep, outside)
			if out {
				keep = real(all, in, false)
			}
			if out == (link == "/") {
				keeps = append(keeps, keep)
			}
		}
	}
	place := func(name string, n node) {
		if link == "/" {
			mine[name] = true
		}
		put(files, name, n)
	}
	kept := func(name string) bool {
		return slices.ContainsFunc(keeps, func(keep string) bool { return name == keep || strings.HasPrefix(name, keep+"/") })
	}
	under := func(name string) bool { return name == at || strings.HasPrefix(name, at+"/") }
	switch {
	case m.Volume != "":
		if m.Volume != path.Base(path.Clean("/"+m.Volume)) {
			return fmt.Errorf("the volume %q has no good name", m.Volume)
		}
		maps.DeleteFunc(files, func(name string, _ node) bool { return under(name) })
		place(at, node{kind: tar.TypeSymlink, target: link + rv.Shared + "/" + m.Volume})
	case m.File != nil:
		maps.DeleteFunc(files, func(name string, _ node) bool { return under(name) })
		place(at, node{kind: tar.TypeReg, data: m.File})
	case m.Files != nil:
		maps.DeleteFunc(files, func(name string, _ node) bool { return under(name) && !kept(name) })
		put(files, at, node{kind: tar.TypeDir})
		for name, data := range m.Files {
			if name = at + "/" + name; !kept(name) {
				place(name, node{kind: tar.TypeReg, data: data})
			}
		}
	}
	return nil
}

// outside begins the target of a link that leads out of the container.
const outside = "\x00"

// put puts a file there, with the folders on the way to it.
func put(files map[string]node, name string, n node) {
	above(files, name)
	files[name] = n
}

// below puts the files of a container in its folder of the app. Links lead
// to names of the app from then on.
func below(all map[string]node, container string, files map[string]node) {
	for name, n := range files {
		if n.kind == tar.TypeSymlink {
			if to, out := strings.CutPrefix(n.target, outside); out {
				n.target = "/" + to
			} else {
				to := n.target
				if !strings.HasPrefix(to, "/") {
					to = path.Dir("/"+name) + "/" + to
				}
				n.target = "/" + container + path.Clean(to)
			}
		}
		all[container+"/"+name] = n
	}
	all[container] = node{kind: tar.TypeDir}
}

// folder makes the folder a container starts in and returns its name.
func folder(files map[string]node, name string) string {
	at := strings.Trim(path.Clean("/"+name), "/")
	if at == "" {
		return "/"
	}
	at = real(files, at, true)
	if _, there := files[at]; !there { // WORKDIR makes the folder; not every tool writes it down
		put(files, at, node{kind: tar.TypeDir})
	}
	return name
}

var errSilent = errors.New("the app does not listen on the port requests go to")
