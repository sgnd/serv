package cgi

import (
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// An app that is a Linux program is its ELF file, or a package: a tar
// archive, plain or packed with gzip, with the program as the file "app" and beside it the files and
// folders the program finds when it runs, as in a container image. The
// files of the package cannot be changed by a run: what a program writes
// is stored for the app and lies over them.
//
// The archive is read here, byte by byte, so that every node accepts and
// refuses the same packages. What is packed with gzip is unpacked by the
// library of Go: the nodes of one chain are built with the same Go.

// ProgramName is the name of the program in a package.
const ProgramName = "app"

// StartName is the name of the file in a package that says how the program
// is started, when it is not simply "app": see Start.
const StartName = ".serv/start"

// Start is how the program of a package is started: what a container image
// says about itself.
type Start struct {
	Args   []string // the program, found in PATH when it has no "/", and its arguments
	Env    []string // "NAME=value"
	Folder string   // where it is started
}

// maxStart is the most bytes of the file of a Start.
const maxStart = 64 << 10

// Bytes is s as the file StartName: a line for each thing, with a line end
// inside one written as \n and a backslash as \\.
func (s Start) Bytes() []byte {
	escape := strings.NewReplacer("\\", "\\\\", "\n", "\\n")
	var out bytes.Buffer
	for _, a := range s.Args {
		out.WriteString("arg " + escape.Replace(a) + "\n")
	}
	for _, e := range s.Env {
		out.WriteString("env " + escape.Replace(e) + "\n")
	}
	out.WriteString("folder " + escape.Replace(s.Folder) + "\n")
	return out.Bytes()
}

// readStart reads what Bytes wrote.
func readStart(text []byte) (Start, error) {
	s := Start{}
	if len(text) > maxStart || bytes.IndexByte(text, 0) >= 0 {
		return s, fmt.Errorf("the file %q is longer than %d bytes or holds a zero byte", StartName, maxStart)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(text), "\n"), "\n") {
		kind, value, _ := strings.Cut(line, " ")
		value = strings.NewReplacer("\\\\", "\\", "\\n", "\n").Replace(value)
		switch kind {
		case "arg":
			s.Args = append(s.Args, value)
		case "env":
			s.Env = append(s.Env, value)
		case "folder":
			s.Folder = value
		default:
			return s, fmt.Errorf("the file %q has the line %q, which is no arg, env or folder", StartName, line)
		}
	}
	if len(s.Args) == 0 || s.Args[0] == "" {
		return s, fmt.Errorf("the file %q names no program", StartName)
	}
	return s, nil
}

const (
	tarBlock = 512
	// maxPackFiles is the most files and folders of a package.
	maxPackFiles = 16384
	// maxLooked is the most work of following links when a package is read.
	maxLooked = 1 << 24
	// maxPath is the most folders of PATH where its program is looked for.
	maxPath = 64
	// maxUnpacked is the most bytes of a package that came packed with gzip.
	maxUnpacked = 128 << 20
)

// pack is a package as a run sees it.
type pack struct {
	program []byte
	args    []string            // how it is started: its name, and its arguments
	env     []string            // what the package says is in its environment
	folder  string              // and where it is started: a clean name
	files   map[string][]byte   // by clean name
	links   map[string]string   // a name, and the clean name it stands for
	folders map[string][]string // a folder ("" is the top) and its entries in order, a folder with "/" at its end
}

var gzipMagic = []byte("\x1f\x8b\x08")

// IsProgram reports whether code is a Linux program: an ELF file or a
// package.
func IsProgram(code []byte) bool {
	return bytes.HasPrefix(code, []byte("\x7fELF")) || isTar(code) || bytes.HasPrefix(code, gzipMagic)
}

// Check reports why code, for which IsProgram is true, can be no app.
func Check(code []byte) error {
	_, err := unpack(code)
	return err
}

func isTar(code []byte) bool {
	return len(code) >= tarBlock && string(code[257:262]) == "ustar"
}

// Pack makes a package of a program and files, the same bytes for the same
// content. A name is a path with "/" between its parts.
func Pack(program []byte, files map[string][]byte) ([]byte, error) {
	all := map[string][]byte{ProgramName: program}
	for name, data := range files {
		clean, err := packName(name)
		if err != nil {
			return nil, err
		}
		if _, twice := all[clean]; twice {
			return nil, fmt.Errorf("the package has %q twice", clean)
		}
		all[clean] = data
	}
	names := make([]string, 0, len(all))
	for name := range all {
		names = append(names, name)
	}
	slices.Sort(names)
	var out bytes.Buffer
	for _, name := range names {
		head := make([]byte, tarBlock)
		short, prefix := name, ""
		if len(short) > 100 { // the name is in two fields, divided at a "/"
			cut := strings.LastIndexByte(name[:min(len(name), 156)], '/')
			if cut < 0 || len(name)-cut-1 > 100 {
				return nil, fmt.Errorf("the name %q has a part that is too long for a package", name)
			}
			prefix, short = name[:cut], name[cut+1:]
		}
		copy(head[0:100], short)
		copy(head[100:108], "0000644\x00")
		copy(head[108:116], "0000000\x00")
		copy(head[116:124], "0000000\x00")
		copy(head[124:136], fmt.Sprintf("%011o\x00", len(all[name])))
		copy(head[136:148], "00000000000\x00")
		copy(head[148:156], "        ")
		head[156] = '0'
		copy(head[257:265], "ustar\x0000")
		copy(head[345:500], prefix)
		sum := 0
		for _, b := range head {
			sum += int(b)
		}
		copy(head[148:156], fmt.Sprintf("%06o\x00 ", sum))
		out.Write(head)
		out.Write(all[name])
		out.Write(make([]byte, (tarBlock-len(all[name])%tarBlock)%tarBlock))
	}
	out.Write(make([]byte, 2*tarBlock))
	if _, err := unpack(out.Bytes()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// packName is the name of a file as a package holds it.
func packName(name string) (string, error) {
	clean := strings.TrimPrefix(path.Clean("/"+name), "/")
	switch {
	case strings.ContainsFunc(name, func(r rune) bool { return r < ' ' || r == 0x7f }):
		return "", fmt.Errorf("the name %q has a control character", name)
	case strings.Contains("/"+name+"/", "/../"):
		return "", fmt.Errorf("the name %q leaves the package", name)
	case clean == "" || len(clean) > rv.MaxFileName:
		return "", fmt.Errorf("the name %q is empty or longer than %d bytes", name, rv.MaxFileName)
	}
	return clean, nil
}

func gunzip(code []byte) ([]byte, error) {
	r, err := gzip.NewReader(bytes.NewReader(code))
	if err != nil {
		return nil, errors.New("the package is not packed as gzip packs it")
	}
	out, err := io.ReadAll(io.LimitReader(r, maxUnpacked+1))
	switch {
	case len(out) > maxUnpacked:
		return nil, fmt.Errorf("the package is larger than %d bytes when it is unpacked", maxUnpacked)
	case err != nil:
		return nil, errors.New("the package is not packed as gzip packs it")
	}
	return out, nil
}

// unpack reads code: an ELF file, or a package.
func unpack(code []byte) (*pack, error) {
	if bytes.HasPrefix(code, gzipMagic) {
		var err error
		if code, err = gunzip(code); err != nil {
			return nil, err
		}
		if !isTar(code) {
			return nil, errors.New("the package holds no archive")
		}
	}
	if !isTar(code) {
		return &pack{program: code, args: []string{ProgramName}}, nil
	}
	p := &pack{files: map[string][]byte{}, links: map[string]string{}}
	folders := map[string]bool{}
	long, longLink := "", "" // names given ahead of their entry, when they do not fit it
	zero := make([]byte, tarBlock)
	for at := 0; at+tarBlock <= len(code); {
		head := code[at : at+tarBlock]
		at += tarBlock
		if bytes.Equal(head, zero) {
			break // the end of an archive is empty blocks
		}
		size, err := strconv.ParseUint(strings.Trim(string(head[124:136]), " \x00"), 8, 31)
		if err != nil {
			return nil, errors.New("the package has an entry without a size")
		}
		sum, want := 0, strings.Trim(string(head[148:156]), " \x00")
		for i, b := range head {
			if i >= 148 && i < 156 {
				b = ' '
			}
			sum += int(b)
		}
		if got, err := strconv.ParseUint(want, 8, 31); err != nil || int(got) != sum {
			return nil, errors.New("the package has an entry that is damaged")
		}
		if size > uint64(len(code)-at) {
			return nil, errors.New("the package ends in the middle of a file")
		}
		data := code[at : at+int(size)]
		at += min((int(size)+tarBlock-1)/tarBlock*tarBlock, len(code)-at)
		name := field(head[0:100])
		if prefix := field(head[345:500]); prefix != "" && string(head[257:262]) == "ustar" && head[262] == 0 {
			name = prefix + "/" + name
		}
		switch kind := head[156]; kind {
		case 'L': // the long name of the next entry, as GNU tar writes it
			long = field(data)
			continue
		case 'K': // the same for what a link stands for
			longLink = field(data)
			continue
		case 'x': // records about the next entry, as pax writes them: only its names are taken
			if name, ok := paxRecord(data, "path="); ok {
				long = name
			}
			if name, ok := paxRecord(data, "linkpath="); ok {
				longLink = name
			}
			continue
		case 'g': // records about the whole archive: nothing in them is needed
			continue
		case '0', 0, '1', '2', '5':
			if long != "" {
				name, long = long, ""
			}
			target := field(head[157:257])
			if longLink != "" {
				target, longLink = longLink, ""
			}
			folder := kind == '5' || kind != '2' && strings.HasSuffix(name, "/")
			if folder && path.Clean("/"+name) == "/" && !strings.Contains("/"+name+"/", "/../") { // the top folder itself
				continue
			}
			clean, err := packName(name)
			if err != nil {
				return nil, err
			}
			if strings.HasPrefix(path.Base(clean), "._") { // what the tar of macOS adds for itself
				continue
			}
			_, isFile := p.files[clean]
			if _, isLink := p.links[clean]; isLink {
				isFile = true
			}
			if kind == '1' { // a second name of a file that came before
				first, err := packName(target)
				if err != nil {
					return nil, err
				}
				var ok bool
				if data, ok = p.files[first]; !ok {
					return nil, fmt.Errorf("the package has %q as another name of %q, which does not come before it", clean, first)
				}
			}
			switch {
			case folder && isFile, !folder && folders[clean]:
				return nil, fmt.Errorf("the package has %q as a file and as a folder", clean)
			case folder:
				folders[clean] = true
			case isFile:
				return nil, fmt.Errorf("the package has %q twice", clean)
			case kind == '2':
				if !strings.HasPrefix(target, "/") {
					target = path.Dir("/"+clean) + "/" + target
				}
				target = strings.TrimPrefix(path.Clean(target), "/")
				if len(target) > rv.MaxFileName {
					return nil, fmt.Errorf("the link %q leads to a name longer than %d bytes", clean, rv.MaxFileName)
				}
				p.links[clean] = target
			default:
				p.files[clean] = data
			}
			if len(p.files)+len(p.links)+len(folders) > maxPackFiles {
				return nil, fmt.Errorf("the package has more than %d files and folders", maxPackFiles)
			}
		default:
			return nil, fmt.Errorf("the package holds %q, which is not a file, a folder or a link", name)
		}
	}
	// Every folder on the way to a file is a folder, named in the archive or
	// not. A folder that is known has its own way up known already.
	names := slices.Concat(slices.Collect(maps.Keys(p.files)), slices.Collect(maps.Keys(p.links)), slices.Collect(maps.Keys(folders)))
	slices.Sort(names) // an error is the same one on every node
	ways := map[string]bool{}
	for _, name := range names {
		for dir := path.Dir(name); dir != "." && !ways[dir]; dir = path.Dir(dir) {
			ways[dir], folders[dir] = true, true
			if len(p.files)+len(p.links)+len(folders) > maxPackFiles {
				return nil, fmt.Errorf("the package has more than %d files and folders", maxPackFiles)
			}
		}
	}
	for _, name := range names {
		_, isFile := p.files[name]
		_, isLink := p.links[name]
		if (isFile || isLink) && folders[name] {
			return nil, fmt.Errorf("the package has %q as a file and as a folder", name)
		}
	}
	p.folders = map[string][]string{"": nil}
	for name := range folders {
		p.folders[name] = nil
	}
	for name := range folders {
		dir := strings.TrimPrefix(path.Dir(name), ".")
		p.folders[dir] = append(p.folders[dir], path.Base(name)+"/")
	}
	for name := range p.files {
		dir := strings.TrimPrefix(path.Dir(name), ".")
		p.folders[dir] = append(p.folders[dir], path.Base(name))
	}
	looked := 0
	for name := range p.links {
		dir, entry := strings.TrimPrefix(path.Dir(name), "."), path.Base(name)
		end, work := p.follow(name)
		if looked += work; looked > maxLooked { // a chain of chains: an image needs a few thousand
			return nil, errors.New("the links of the package lead on too far")
		}
		if _, folder := p.folders[end]; folder {
			entry += "/"
		}
		p.folders[dir] = append(p.folders[dir], entry)
	}
	for dir := range p.folders {
		slices.Sort(p.folders[dir])
	}
	if err := p.start(looked); err != nil {
		return nil, err
	}
	return p, nil
}

// start finds the program of a package, its arguments, its environment and
// its folder. looked is what following the links of the package took so far.
func (p *pack) start(looked int) error {
	read := func(name string) ([]byte, bool) {
		if looked > maxLooked {
			return nil, false
		}
		name, work := p.follow(strings.TrimPrefix(path.Clean("/"+name), "/"))
		looked += work
		data, ok := p.files[name]
		return data, ok
	}
	s, name := Start{Args: []string{ProgramName}}, "/"+ProgramName
	if text, ok := p.files[StartName]; ok {
		var err error
		if s, err = readStart(text); err != nil {
			return err
		}
		p.env = s.Env
		p.folder, _ = p.follow(strings.TrimPrefix(path.Clean("/"+s.Folder), "/"))
		if _, ok := p.folders[p.folder]; !ok {
			return fmt.Errorf("the package is started in the folder %q, which it does not have", s.Folder)
		}
		if name = s.Args[0]; !strings.Contains(name, "/") {
			name = p.search(read, name)
		} else if !strings.HasPrefix(name, "/") {
			name = "/" + p.folder + "/" + name
		}
	}
	var err error
	p.program, p.args, err = rv.FindProgram(read, name, s.Args)
	if err != nil || !bytes.HasPrefix(p.program, []byte("\x7fELF")) {
		why := ""
		if err != nil {
			why = " (" + err.Error() + ")"
		}
		return fmt.Errorf("the package has no program to start%s: it is the file %q at its top, or what the file %q names; an ELF file, or a text that begins with \"#!\" and the name of one in the package", why, ProgramName, StartName)
	}
	return nil
}

// search looks for a program in the folders PATH names.
func (p *pack) search(read func(string) ([]byte, bool), name string) string {
	folders := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, e := range p.env {
		if value, ok := strings.CutPrefix(e, "PATH="); ok {
			folders = value
			break
		}
	}
	for _, dir := range strings.SplitN(folders, ":", maxPath+1)[:min(maxPath, strings.Count(folders, ":")+1)] {
		if at := path.Join("/", dir, name); dir != "" {
			if _, ok := read(at); ok {
				return at
			}
		}
	}
	return "/" + name
}

// environment is what serv tells the program and what the package says. A
// program takes the first of two with one name, so of each name only one is
// told: first what serv says about a request.
func (p *pack) environment(serv []string) []string {
	out := serv
	names := map[string]bool{}
	for _, e := range serv {
		name, _, _ := strings.Cut(e, "=")
		names[name] = true
	}
	for _, e := range p.env {
		if name, _, ok := strings.Cut(e, "="); ok && name != "" && !names[name] {
			names[name] = true
			out = append(out, e)
		}
	}
	for _, e := range []string{"DATABASE_URL=" + databaseURL, "REDIS_URL=" + redisURL} {
		if name, _, _ := strings.Cut(e, "="); !names[name] {
			out = append(out, e)
		}
	}
	return out
}

// follow is the name of what name stands for, when it or a folder on the
// way to it is a link, and what finding
// it out cost, in steps.
func (p *pack) follow(name string) (string, int) {
	if len(p.links) == 0 {
		return name, 0
	}
	looked := 0
	for range 40 { // as many as Linux follows
		changed := false
		for end := 0; end <= len(name) && !changed; end++ {
			if end < len(name) && name[end] != '/' {
				continue
			}
			looked += 24 + end/2 // a name of 200 bytes takes longer to look up than one of 10
			if target, ok := p.links[name[:end]]; ok {
				name = strings.TrimPrefix(path.Clean("/"+target+name[end:]), "/")
				changed = true
			}
		}
		if !changed || len(name) > rv.MaxFileName {
			break
		}
	}
	return name, looked
}

// field is a text field of an archive: it ends at the first NUL.
func field(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// paxRecord finds what follows key in pax records: lines "length key=value\n".
func paxRecord(data []byte, key string) (string, bool) {
	for len(data) > 0 {
		space := bytes.IndexByte(data, ' ')
		if space < 1 || space > 9 {
			return "", false
		}
		n, err := strconv.Atoi(string(data[:space]))
		if err != nil || n <= space+1 || n > len(data) {
			return "", false
		}
		record := data[space+1 : n-1]
		data = data[n:]
		if value, ok := bytes.CutPrefix(record, []byte(key)); ok {
			return string(value), true
		}
	}
	return "", false
}

// tree is the files of a program: those of its package, and over them what
// was stored for the app.
type tree struct {
	store   state.Store
	pack    *pack
	starts  bool // a program that starts: the modules Python compiles are not kept
	modules bool // but here they are, see Compiled

	work   uint64   // what following links cost since Work was asked
	listed bool     // names holds them all
	names  []string // the stored files, in order
}

// Follow implements rv.Follower.
func (t *tree) Follow(name string) string {
	name, looked := t.pack.follow(name)
	t.work += uint64(looked)
	return name
}

// ReadOnly implements rv.ReadOnly.
func (t *tree) ReadOnly(name string) bool {
	return t.starts && !t.modules && path.Base(path.Dir(name)) == "__pycache__"
}

// Work implements rv.Worker.
func (t *tree) Work() uint64 {
	work := t.work
	t.work = 0
	return work
}

func (t *tree) Read(name string) ([]byte, bool) {
	name = t.Follow(name)
	if data, ok := t.store.Get(filePrefix + name); ok {
		return data, true
	}
	data, ok := t.pack.files[name]
	if !ok && name == "etc/hosts" {
		return []byte(hosts), true
	}
	return data, ok
}

func (t *tree) Write(name string, data []byte) error {
	name = t.Follow(name)
	if t.ReadOnly(name) {
		return errors.New("the modules Python compiles while it starts are not kept")
	}
	if _, folder := t.pack.folders[name]; folder {
		return fmt.Errorf("%q is a folder of the package", name)
	}
	if err := t.store.Set(filePrefix+name, data); err != nil {
		return err
	}
	if at, there := slices.BinarySearch(t.names, name); t.listed && !there {
		t.work += uint64(len(t.names)-at) / 4 // the names after it are moved
		t.names = slices.Insert(t.names, at, name)
	}
	return nil
}

// Remove removes a stored file. A file of the package stays: it can be
// written over, not taken away, and is as it was again when what lies over
// it is removed.
func (t *tree) Remove(name string) bool {
	name = t.Follow(name)
	if t.ReadOnly(name) {
		return false
	}
	if _, ok := t.store.Get(filePrefix + name); !ok {
		return false
	}
	if at, there := slices.BinarySearch(t.names, name); there {
		t.work += uint64(len(t.names)-at) / 4
		t.names = slices.Delete(t.names, at, at+1)
	}
	return t.store.Del(filePrefix+name) == nil
}

// List implements rv.Lister: the entries of the package and the stored
// files of a folder, as one.
func (t *tree) List(folder string) (entries []string, ok bool, work uint64) {
	if !t.listed { // once in a run: looking at every stored value has its price
		if lister, can := t.store.(state.Lister); can {
			keys, looked := lister.Keys(filePrefix)
			for _, key := range keys {
				// Others than a program can store a value under a name that is
				// no name of a file: it is not told.
				if name := key[len(filePrefix):]; name != "" && len(name) <= rv.MaxFileName && path.Clean("/"+name) == "/"+name && !strings.Contains(name, "\x00") {
					t.names = append(t.names, name)
				}
			}
			work = uint64(looked) + 25*uint64(len(keys)) // put in order too
		}
		t.listed = true
	}
	folder = t.Follow(folder)
	entries, ok = t.pack.folders[folder]
	entries = slices.Clone(entries)
	prefix := ""
	if folder != "" {
		prefix = folder + "/"
	}
	at, _ := slices.BinarySearch(t.names, prefix)
	for ; at < len(t.names) && strings.HasPrefix(t.names[at], prefix); at++ {
		ok = true
		name, _, deeper := strings.Cut(t.names[at][len(prefix):], "/")
		if deeper {
			name += "/"
		}
		if n := len(entries); n == 0 || entries[n-1] != name {
			entries = append(entries, name)
		}
		work++
	}
	slices.Sort(entries)
	entries = slices.Compact(entries)
	// A name that is a file here and a folder there is told once, as the folder.
	isFolder := map[string]bool{}
	for _, e := range entries {
		if name, ok := strings.CutSuffix(e, "/"); ok {
			isFolder[name] = true
		}
	}
	entries = slices.DeleteFunc(entries, func(e string) bool { return isFolder[e] })
	for _, e := range entries { // put in order, compared and copied
		work += 20 + uint64(len(e))
	}
	return entries, ok || folder == "", work
}
