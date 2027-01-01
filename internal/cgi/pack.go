package cgi

import (
	"bytes"
	"compress/gzip"
	"encoding/binary"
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

// Start is how a program of a package is started: what a container image
// says about itself. A package of several containers has one for each.
type Start struct {
	Container string   // its name, and the folder its files are in; empty: the package is one container
	After     []string // the containers that have to end well before it starts
	Ready     []string // those that have to listen before it starts
	Front     int      // of the first: the port requests from outside go to; 0: where it listens
	Migrate   []string // of the only one: a program and its arguments that run to their end at each deploy, before it starts
	Args      []string // the program, found in PATH when it has no "/", and its arguments
	Env       []string // "NAME=value"
	Folder    string   // where it is started
}

// maxStart is the most bytes of the file of a Start.
const maxStart = 64 << 10

const maxContainerName = 64

// StartFile is the file StartName for these containers: a line for each
// thing, with a line end inside one written as \n and a backslash as \\.
// Requests from outside go to the first.
func StartFile(all ...Start) []byte {
	var out bytes.Buffer
	for _, s := range all {
		s.write(&out)
	}
	return out.Bytes()
}

func (s Start) write(out *bytes.Buffer) {
	escape := strings.NewReplacer("\\", "\\\\", "\n", "\\n")
	if s.Container != "" {
		out.WriteString("container " + escape.Replace(s.Container) + "\n")
	}
	for _, name := range s.After {
		out.WriteString("after " + escape.Replace(name) + "\n")
	}
	for _, name := range s.Ready {
		out.WriteString("ready " + escape.Replace(name) + "\n")
	}
	if s.Front != 0 {
		out.WriteString("front " + strconv.Itoa(s.Front) + "\n")
	}
	for _, a := range s.Args {
		out.WriteString("arg " + escape.Replace(a) + "\n")
	}
	for _, a := range s.Migrate {
		out.WriteString("migrate " + escape.Replace(a) + "\n")
	}
	for _, e := range s.Env {
		out.WriteString("env " + escape.Replace(e) + "\n")
	}
	out.WriteString("folder " + escape.Replace(s.Folder) + "\n")
}

// readStart reads what StartFile wrote.
func readStart(text []byte) ([]Start, error) {
	var all []Start
	s := Start{}
	if len(text) > maxStart || bytes.IndexByte(text, 0) >= 0 {
		return nil, fmt.Errorf("the file %q is longer than %d bytes or holds a zero byte", StartName, maxStart)
	}
	for line := range strings.SplitSeq(strings.TrimSuffix(string(text), "\n"), "\n") {
		kind, value, _ := strings.Cut(line, " ")
		value = strings.NewReplacer("\\\\", "\\", "\\n", "\n").Replace(value)
		switch kind {
		case "container":
			if value == "" || len(value) > maxContainerName || strings.ContainsAny(value, "/\x00") || strings.HasPrefix(value, ".") {
				return nil, fmt.Errorf("the file %q gives a container the name %q, which is empty, too long, begins with a point or has a \"/\"", StartName, value)
			}
			if s.Container != "" {
				all = append(all, s)
			} else if len(s.Args)+len(s.Env)+len(s.Folder)+len(s.After)+len(s.Ready)+len(s.Migrate)+s.Front > 0 {
				return nil, fmt.Errorf("the file %q has lines before its first container", StartName)
			}
			s = Start{Container: value}
		case "after":
			s.After = append(s.After, value)
		case "ready":
			s.Ready = append(s.Ready, value)
		case "front":
			port, err := strconv.ParseUint(value, 10, 16)
			if err != nil || port == 0 || len(all) > 0 {
				return nil, fmt.Errorf("the file %q has the line %q: it stands with the first container and names a port", StartName, line)
			}
			s.Front = int(port)
		case "arg":
			s.Args = append(s.Args, value)
		case "migrate":
			s.Migrate = append(s.Migrate, value)
		case "env":
			s.Env = append(s.Env, value)
		case "folder":
			s.Folder = value
		default:
			return nil, fmt.Errorf("the file %q has the line %q, which says nothing that is known", StartName, line)
		}
	}
	all = append(all, s)
	if len(all) > rv.MaxContainers {
		return nil, fmt.Errorf("the package has %d containers; the most is %d", len(all), rv.MaxContainers)
	}
	names := map[string]bool{}
	for _, s := range all {
		if len(s.Args) == 0 || s.Args[0] == "" {
			return nil, fmt.Errorf("the file %q names no program", StartName)
		}
		if len(s.Migrate) > 0 && (s.Migrate[0] == "" || len(all) > 1) {
			return nil, fmt.Errorf("the file %q has a migration step that names no program, or that is of one of several containers: only a package of one has a step", StartName)
		}
		if names[s.Container] {
			return nil, fmt.Errorf("the file %q has two containers %q", StartName, s.Container)
		}
		names[s.Container] = true
	}
	return all, nil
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
	maxUnpacked = 256 << 20
)

// pack is a package as a run sees it.
type pack struct {
	runs    []run               // the programs it starts, the first for the requests from outside
	files   map[string][]byte   // by clean name
	links   map[string]string   // a name, and the clean name it stands for
	folders map[string][]string // a folder ("" is the top) and its entries in order, a folder with "/" at its end
}

// run is a program of a package, ready to be started.
type run struct {
	Start
	program []byte
	name    string   // of that file, in its container
	args    []string // its name, and its arguments
	folder  string   // where it is started: a clean name, below that of its container
	after   []int    // Start.After, as places in the list from 1
	ready   []int    // and Start.Ready
	step    *run     // Start.Migrate; nil: none
}

var gzipMagic = []byte("\x1f\x8b\x08")

// IsProgram reports whether code is a Linux program: an ELF file or a
// package.
func IsProgram(code []byte) bool {
	return bytes.HasPrefix(code, []byte("\x7fELF")) || isTar(code) || bytes.HasPrefix(code, gzipMagic)
}

// Check reports why code, for which IsProgram is true, can be no app. It reads
// the package and loads its programs as a node does when it starts the app
// (Runner.start), with nothing stored yet, and runs none: each must be an
// executable for 64-bit RISC-V the machine can load, with the loader it names
// among the files of the package, and they must fit the memory of an app.
func Check(code []byte) error {
	p, err := unpack(code)
	if err != nil {
		return err
	}
	files := &tree{store: shelves{}, pack: p, starts: true}
	if _, err = p.load(files, DefaultPages); err != nil {
		return err
	}
	if s := p.runs[0].step; s != nil {
		if _, err := p.machine([]run{*s}, files, DefaultPages); err != nil {
			return fmt.Errorf("the migration step: %w", err)
		}
	}
	return nil
}

// About tells how the programs of code, for which IsProgram is true, are
// started, as the file StartName of the package has it or would have it, and
// the most bytes of memory they may hold together.
func About(code []byte) (starts []Start, memory uint64, err error) {
	p, err := unpack(code)
	if err != nil {
		return nil, 0, err
	}
	for _, r := range p.runs {
		s := r.Start
		if len(s.Args) == 0 { // a bare program
			s.Args = []string{"/" + ProgramName}
		}
		starts = append(starts, s)
	}
	return starts, uint64(p.room(DefaultPages)) * rv.PageSize, nil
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
		return &pack{runs: []run{{program: code, args: []string{ProgramName}}}}, nil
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
		dir := above(name)
		p.folders[dir] = append(p.folders[dir], path.Base(name)+"/")
	}
	for name := range p.files {
		dir := above(name)
		p.folders[dir] = append(p.folders[dir], path.Base(name))
	}
	looked := 0
	for name := range p.links {
		dir, entry := above(name), path.Base(name)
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

// above is the folder a name is in, "" for the top.
func above(name string) string {
	if at := strings.LastIndexByte(name, '/'); at >= 0 {
		return name[:at]
	}
	return ""
}

// start finds the programs of a package. looked is what following the links
// of the package took so far.
func (p *pack) start(looked int) error {
	all := []Start{{Args: []string{"/" + ProgramName}}}
	text, told := p.files[StartName]
	if told {
		var err error
		if all, err = readStart(text); err != nil {
			return err
		}
	}
	for _, s := range all {
		r := run{Start: s}
		for n, name := range slices.Concat(s.After, s.Ready) {
			i := slices.IndexFunc(all, func(o Start) bool { return o.Container == name })
			if i < 0 || name == s.Container {
				return fmt.Errorf("the container %q waits for %q, which is no other container of the package", s.Container, name)
			}
			list := &r.ready
			if n < len(s.After) {
				list = &r.after
			}
			if !slices.Contains(*list, i+1) { // named twice it is waited for once
				*list = append(*list, i+1)
			}
		}
		root := ""
		if s.Container != "" {
			root = s.Container + "/"
		}
		find := func(name string) string {
			name, work := p.follow(strings.TrimSuffix(root+strings.TrimPrefix(path.Clean("/"+name), "/"), "/"))
			looked += work
			return name
		}
		read := func(name string) ([]byte, bool) {
			if looked > maxLooked {
				return nil, false
			}
			data, ok := p.files[find(name)]
			return data, ok
		}
		r.folder = find(s.Folder)
		if _, ok := p.folders[r.folder]; !ok && told {
			return fmt.Errorf("the package is started in the folder %q, which it does not have", s.Folder)
		}
		r.folder = strings.TrimPrefix(strings.TrimPrefix(r.folder, strings.TrimSuffix(root, "/")), "/")
		at := func(name string) string {
			if !strings.Contains(name, "/") {
				return s.search(read, name)
			} else if !strings.HasPrefix(name, "/") {
				return "/" + r.folder + "/" + name
			}
			return name
		}
		name := at(s.Args[0])
		if !told {
			s.Args = []string{ProgramName}
		}
		var err error
		r.program, r.args, r.name, err = rv.FindProgram(read, name, s.Args)
		if err != nil || !bytes.HasPrefix(r.program, []byte("\x7fELF")) {
			why := ""
			if err != nil {
				why = " (" + err.Error() + ")"
			}
			if s.Container != "" {
				return fmt.Errorf("the container %q has no program to start%s: it must be an ELF file, or a text that begins with \"#!\" and the name of one", s.Container, why)
			}
			return fmt.Errorf("the package has no program to start%s: it is the file %q at its top, or what the file %q names; an ELF file, or a text that begins with \"#!\" and the name of one in the package", why, ProgramName, StartName)
		}
		if len(s.Migrate) > 0 {
			step := r
			step.program, step.args, step.name, err = rv.FindProgram(read, at(s.Migrate[0]), s.Migrate)
			if err != nil || !bytes.HasPrefix(step.program, []byte("\x7fELF")) {
				return fmt.Errorf("the migration step %q is no program of the package: it must be an ELF file, or a text that begins with \"#!\" and the name of one", s.Migrate[0])
			}
			r.step = &step
		}
		p.runs = append(p.runs, r)
	}
	return nil
}

// search looks for a program in the folders PATH names.
func (s Start) search(read func(string) ([]byte, bool), name string) string {
	folders := "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
	for _, e := range s.Env {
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
// told: first what serv says about a request. One of several containers is
// told nothing about where the database is: who wrote them down did that.
func (s Start) environment(serv []string) []string {
	out := serv
	names := map[string]bool{}
	for _, e := range serv {
		name, _, _ := strings.Cut(e, "=")
		names[name] = true
	}
	add := func(all ...string) {
		for _, e := range all {
			if name, _, ok := strings.Cut(e, "="); ok && name != "" && !names[name] {
				names[name] = true
				out = append(out, e)
			}
		}
	}
	add(s.Env...)
	if s.Container == "" {
		add("DATABASE_URL="+databaseURL, "REDIS_URL="+redisURL)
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

	volumes map[string]bool // those that were filled, as far as it was asked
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
	if size, blocks, ok := t.ReadBlocks(name); ok { // first, as a program that opens it finds it
		data := make([]byte, size)
		for i, b := range blocks {
			copy(data[i*rv.BlockSize:], b)
		}
		return data, true
	}
	if data, ok := t.store.Get(filePrefix + name); ok {
		return data, true
	}
	if t.filled(name) {
		return nil, false
	}
	data, ok := t.pack.files[name]
	if !ok && name == "etc/hosts" {
		return []byte(hosts), true
	}
	return data, ok
}

// ReadBlocks implements rv.Blocks.
func (t *tree) ReadBlocks(name string) (size uint64, blocks [][]byte, ok bool) {
	name = t.Follow(name)
	size, ok = t.blockSize(name)
	if !ok {
		return 0, nil, false
	}
	get := t.shared()
	blocks = make([][]byte, countBlocks(size))
	t.work += blockWork * uint64(len(blocks))
	for i := range blocks {
		b, _ := get(blockKey(name, i))
		if len(b) > rv.BlockSize { // no program made it
			b = nil
		}
		room := min(rv.BlockSize, size-uint64(i)*rv.BlockSize)
		blocks[i] = b[:min(room, uint64(len(b)))] // others can store a value under this name
	}
	return size, blocks, true
}

func countBlocks(size uint64) int { return int((size + rv.BlockSize - 1) / rv.BlockSize) }

// blockWork is the price of finding a block, or that there is none, in steps.
const blockWork = 25

// blockKey is the name of a block: that of the file, and four digits.
func blockKey(name string, i int) string {
	const digits = "0123456789abcdef"
	return blockPrefix + name + string([]byte{0, digits[i>>12&15], digits[i>>8&15], digits[i>>4&15], digits[i&15]})
}

// shared gives a value without a copy where the store can do that. It is
// not to be changed.
func (t *tree) shared() func(key string) ([]byte, bool) {
	if s, can := t.store.(interface {
		Shared(key string) ([]byte, bool)
	}); can {
		return s.Shared
	}
	return t.store.Get
}

// dropBlock removes a block when there is one: most of a file of zeros is
// none.
func (t *tree) dropBlock(name string, i int) {
	t.work += blockWork
	key := blockKey(name, i)
	if _, there := t.shared()(key); there {
		_ = t.store.Del(key) // fails for a wrong name only, and this one is there
	}
}

// blockSize is the size of a file that is kept in blocks. Others than a
// program can store a value under its name: one that is no size is as a file
// that is not there, with blocks up to the most a file has.
func (t *tree) blockSize(name string) (size uint64, ok bool) {
	v, ok := t.shared()(blockPrefix + name) // others can make it long
	if !ok {
		return 0, false
	}
	if len(v) == 8 {
		size = binary.BigEndian.Uint64(v)
	}
	if len(v) != 8 || size > rv.MaxFile {
		return rv.MaxFile, false
	}
	return size, true
}

// WriteBlocks implements rv.Blocks.
func (t *tree) WriteBlocks(name string, size uint64, blocks [][]byte, changed []bool) error {
	name = t.Follow(name)
	if err := t.writable(name); err != nil {
		return err
	}
	get := t.shared()
	was, had := t.blockSize(name)
	if err := t.store.Set(blockPrefix+name, binary.BigEndian.AppendUint64(nil, size)); err != nil {
		return err
	}
	for i, b := range blocks {
		switch {
		case had && !changed[i]:
		case b == nil && i >= countBlocks(was): // there was none
		case b == nil:
			t.dropBlock(name, i)
		default:
			t.work += blockWork
			key := blockKey(name, i)
			if err := t.store.Set(key, b); err != nil {
				return err
			}
			blocks[i], _ = get(key)
		}
	}
	for i := len(blocks); i < countBlocks(was); i++ {
		t.dropBlock(name, i)
	}
	_ = t.store.Del(filePrefix + name)
	t.note(name)
	return nil
}

// dropBlocks removes a file that is kept in blocks.
func (t *tree) dropBlocks(name string) bool {
	if _, had := t.shared()(blockPrefix + name); !had {
		return false
	}
	size, _ := t.blockSize(name) // also when it is none, see there
	for i := range countBlocks(size) {
		t.dropBlock(name, i)
	}
	return t.store.Del(blockPrefix+name) == nil
}

func (t *tree) writable(name string) error {
	if t.ReadOnly(name) {
		return errors.New("the modules Python compiles while it starts are not kept")
	}
	if _, folder := t.pack.folders[name]; folder {
		return fmt.Errorf("%q is a folder of the package", name)
	}
	return nil
}

func (t *tree) Write(name string, data []byte) error {
	name = t.Follow(name)
	if err := t.writable(name); err != nil {
		return err
	}
	if err := t.store.Set(filePrefix+name, data); err != nil {
		return err
	}
	t.dropBlocks(name)
	t.note(name)
	return nil
}

// note has the list of names hold name.
func (t *tree) note(name string) {
	if at, there := slices.BinarySearch(t.names, name); t.listed && !there {
		t.work += uint64(len(t.names)-at) / 4 // the names after it are moved
		t.names = slices.Insert(t.names, at, name)
	}
}

// Remove removes a stored file. A file of the package stays: it can be
// written over, not taken away, and is as it was again when what lies over
// it is removed.
func (t *tree) Remove(name string) bool {
	name = t.Follow(name)
	if t.ReadOnly(name) {
		return false
	}
	_, small := t.shared()(filePrefix + name)
	if large := t.dropBlocks(name); !small && !large {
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
			large, more := lister.Keys(blockPrefix)
			looked += more
			for i := range large {
				large[i] = filePrefix + large[i][len(blockPrefix):] // a block has a zero in its name: see below
			}
			keys = append(keys, large...)
			for _, key := range keys {
				// Others than a program can store a value under a name that is
				// no name of a file: it is not told.
				if name := key[len(filePrefix):]; name != "" && len(name) <= rv.MaxFileName && path.Clean("/"+name) == "/"+name && !strings.Contains(name, "\x00") {
					t.names = append(t.names, name)
				}
			}
			slices.Sort(t.names)
			t.names = slices.Compact(t.names)
			work = uint64(looked) + 25*uint64(len(keys)) // put in order too
		}
		t.listed = true
	}
	folder = t.Follow(folder)
	entries, ok = t.pack.folders[folder]
	work += 10 * uint64(len(entries)) // also for those that are not told
	entries = slices.Clone(entries)
	if t.filled(folder) { // its folders are there, and its links
		entries = slices.DeleteFunc(entries, func(name string) bool { _, file := t.pack.files[folder+"/"+name]; return file })
	}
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
		work += 6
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
