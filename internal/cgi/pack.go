package cgi

import (
	"bytes"
	"errors"
	"fmt"
	"path"
	"slices"
	"strconv"
	"strings"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// An app that is a Linux program is its ELF file, or a package: a tar
// archive with the program as the file "app" and beside it the files and
// folders the program finds when it runs, as in a container image. The
// files of the package cannot be changed by a run: what a program writes
// is stored for the app and lies over them.
//
// The archive is read here, byte by byte, so that every node accepts and
// refuses the same packages whatever it was built with.

// ProgramName is the name of the program in a package.
const ProgramName = "app"

const (
	tarBlock = 512
	// maxPackFiles is the most files and folders of a package.
	maxPackFiles = 4096
)

// pack is a package as a run sees it.
type pack struct {
	program []byte
	files   map[string][]byte   // by clean name; never "app"
	folders map[string][]string // a folder ("" is the top) and its entries in order, a folder with "/" at its end
}

// IsProgram reports whether code is a Linux program: an ELF file or a
// package.
func IsProgram(code []byte) bool {
	return bytes.HasPrefix(code, []byte("\x7fELF")) || isTar(code)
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

// unpack reads code: an ELF file, or a package.
func unpack(code []byte) (*pack, error) {
	if !isTar(code) {
		return &pack{program: code}, nil
	}
	p := &pack{files: map[string][]byte{}}
	folders := map[string]bool{}
	long := "" // a name given ahead of its entry, when it does not fit the entry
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
		end := at + int(size)
		if end > len(code) {
			return nil, errors.New("the package ends in the middle of a file")
		}
		data := code[at:end]
		at += (int(size) + tarBlock - 1) / tarBlock * tarBlock
		name := field(head[0:100])
		if prefix := field(head[345:500]); prefix != "" && string(head[257:262]) == "ustar" && head[262] == 0 {
			name = prefix + "/" + name
		}
		switch kind := head[156]; kind {
		case 'L': // the long name of the next entry, as GNU tar writes it
			long = field(data)
			continue
		case 'x': // records about the next entry, as pax writes them: only its name is taken
			if name, ok := paxPath(data); ok {
				long = name
			}
			continue
		case 'g': // records about the whole archive: nothing in them is needed
			continue
		case '0', 0, '5':
			if long != "" {
				name, long = long, ""
			}
			folder := kind == '5' || strings.HasSuffix(name, "/")
			if strings.Trim(name, "./") == "" { // the top folder itself
				continue
			}
			clean, err := packName(name)
			if err != nil {
				return nil, err
			}
			_, isFile := p.files[clean]
			switch {
			case folder && (isFile || clean == ProgramName), !folder && folders[clean]:
				return nil, fmt.Errorf("the package has %q as a file and as a folder", clean)
			case folder:
				folders[clean] = true
			case isFile || clean == ProgramName && p.program != nil:
				return nil, fmt.Errorf("the package has %q twice", clean)
			case clean == ProgramName:
				p.program = data
			case len(data) > rv.MaxIO:
				return nil, fmt.Errorf("the file %q of the package is larger than %d bytes", clean, rv.MaxIO)
			default:
				p.files[clean] = data
			}
			if len(p.files)+len(folders) > maxPackFiles {
				return nil, fmt.Errorf("the package has more than %d files and folders", maxPackFiles)
			}
		default:
			return nil, fmt.Errorf("the package holds %q, which is not a file or a folder: links and devices are not there yet", name)
		}
	}
	if !bytes.HasPrefix(p.program, []byte("\x7fELF")) {
		return nil, fmt.Errorf("a package holds its program as the file %q at its top", ProgramName)
	}
	// Every folder on the way to a file is a folder, named in the archive or not.
	for name := range p.files {
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			folders[dir] = true
		}
	}
	for name := range folders {
		if _, isFile := p.files[name]; isFile {
			return nil, fmt.Errorf("the package has %q as a file and as a folder", name)
		}
		for dir := path.Dir(name); dir != "."; dir = path.Dir(dir) {
			folders[dir] = true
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
	for dir := range p.folders {
		slices.Sort(p.folders[dir])
	}
	return p, nil
}

// field is a text field of an archive: it ends at the first NUL.
func field(b []byte) string {
	if i := bytes.IndexByte(b, 0); i >= 0 {
		b = b[:i]
	}
	return string(b)
}

// paxPath finds the name in pax records: lines "length key=value\n".
func paxPath(data []byte) (string, bool) {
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
		if value, ok := bytes.CutPrefix(record, []byte("path=")); ok {
			return string(value), true
		}
	}
	return "", false
}

// tree is the files of a program: those of its package, and over them what
// was stored for the app.
type tree struct {
	store  state.Store
	pack   *pack
	frozen bool // nothing is kept: a program that starts
}

func (t tree) Read(name string) ([]byte, bool) {
	if data, ok := t.store.Get(filePrefix + name); ok {
		return data, true
	}
	data, ok := t.pack.files[name]
	return data, ok
}

func (t tree) Write(name string, data []byte) error {
	if t.frozen {
		return errors.New("a program that starts keeps no files")
	}
	if _, folder := t.pack.folders[name]; folder {
		return fmt.Errorf("%q is a folder of the package", name)
	}
	return t.store.Set(filePrefix+name, data)
}

// Remove removes a stored file. A file of the package stays: it can be
// written over, not taken away.
func (t tree) Remove(name string) bool {
	if t.frozen {
		return false
	}
	if _, ok := t.store.Get(filePrefix + name); !ok {
		return false
	}
	return t.store.Del(filePrefix+name) == nil
}

// List implements rv.Lister: the entries of the package and the stored
// files of a folder, as one.
func (t tree) List(folder string) (entries []string, ok bool, work uint64) {
	entries, ok = t.pack.folders[folder]
	entries = slices.Clone(entries)
	lister, can := t.store.(state.Lister)
	if !can {
		return entries, ok || folder == "", 0
	}
	prefix := filePrefix
	if folder != "" {
		prefix += folder + "/"
	}
	keys, looked := lister.Keys(prefix)
	for _, key := range keys {
		name, deeper, _ := strings.Cut(key[len(prefix):], "/")
		if deeper != "" || strings.HasSuffix(key, "/") {
			name += "/"
		}
		entries = append(entries, name)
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
	return entries, ok || folder == "" || len(keys) > 0, uint64(looked) + uint64(len(entries))
}
