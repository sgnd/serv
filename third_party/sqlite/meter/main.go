// Meter makes the copy of go-sqlite3-wasm in the folder above: the same
// code, which counts its own work. Every turn of a loop is counted, and every
// 32 bytes that a call copies, compares or searches. The count depends on the
// statements and the database only, so it is the same on every computer.
// It also stops where the stack of SQLite would run over, and takes what
// SQLite asks of chance from a seed that the caller sets.
//
//	go run ./meter <folder of the original> .
package main

import (
	"fmt"
	"go/ast"
	"go/format"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

func main() {
	if len(os.Args) != 3 {
		fmt.Fprintln(os.Stderr, "usage: meter <from> <to>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2]); err != nil {
		fmt.Fprintln(os.Stderr, "meter:", err)
		os.Exit(1)
	}
}

func run(from, to string) error {
	for _, name := range []string{"LICENSE", "sqlite3.dat"} {
		data, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(to, name), data, 0o644); err != nil {
			return err
		}
	}
	for name, change := range map[string]func(string) (string, error){"sqlite3.go": sqlite, "libc.go": libc} {
		data, err := os.ReadFile(filepath.Join(from, name))
		if err != nil {
			return err
		}
		text, err := change(string(data))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		out, err := format.Source([]byte(text))
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		if err := os.WriteFile(filepath.Join(to, name), out, 0o644); err != nil {
			return err
		}
	}
	return nil
}

// sqlite counts the loops of the code made from WebAssembly, and what its
// calls for memory move.
func sqlite(text string) (string, error) {
	files := token.NewFileSet()
	file, err := parser.ParseFile(files, "", text, parser.SkipObjectResolution)
	if err != nil {
		return "", err
	}
	type insert struct {
		at   int
		text string
	}
	var all []insert
	add := func(at token.Pos, text string) { all = append(all, insert{files.Position(at).Offset, text}) }
	loops, moves, frames := 0, 0, 0
	// These look at the bits of one number: they end by themselves.
	short := []string{"_sqlite3VarintLen", "_swizzle", "_roundup_allones"}
	for _, d := range file.Decls {
		fn, ok := d.(*ast.FuncDecl)
		if !ok || fn.Body == nil || strings.HasPrefix(fn.Name.Name, "memory_") || strings.HasPrefix(fn.Name.Name, "table_") || fn.Name.Name == "New" || slices.Contains(short, fn.Name.Name) {
			continue
		}
		labels := map[string]*ast.LabeledStmt{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			if l, ok := n.(*ast.LabeledStmt); ok {
				labels[l.Label.Name] = l
			}
			return true
		})
		counted := map[string]bool{}
		ast.Inspect(fn.Body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ForStmt:
				add(n.Body.Lbrace+1, "\nm.tick()\n")
				loops++
			case *ast.RangeStmt:
				err = fmt.Errorf("%s: a range that is not counted", fn.Name.Name)
			case *ast.BranchStmt:
				// A jump back is a loop.
				if n.Tok != token.GOTO || labels[n.Label.Name].Pos() > n.Pos() || counted[n.Label.Name] {
					break
				}
				counted[n.Label.Name] = true
				add(labels[n.Label.Name].Colon+1, "\nm.tick()\n")
				loops++
			case *ast.AssignStmt:
				to, ok := n.Lhs[0].(*ast.SelectorExpr)
				if !ok || to.Sel.Name != "___stack_pointer" {
					break
				}
				if v, plain := n.Rhs[0].(*ast.Ident); plain {
					add(n.End(), "\nif "+v.Name+" < stackFloor {\nm.deep()\n}\n")
					frames++
				}
			case *ast.CallExpr:
				id, ok := n.Fun.(*ast.Ident)
				if !ok || !slices.Contains([]string{"memory_copy", "memory_fill", "memory_zero", "memory_init"}, id.Name) {
					break
				}
				size := n.Args[len(n.Args)-1]
				add(n.Pos(), "m.moves(int64("+text[files.Position(size.Pos()).Offset:files.Position(size.End()).Offset]+"))\n")
				moves++
			}
			return true
		})
		if err != nil {
			return "", err
		}
	}
	if loops < 1000 || moves < 100 || frames < 500 {
		return "", fmt.Errorf("only %d loops, %d moves and %d frames found: the code is not what this program knows", loops, moves, frames)
	}
	slices.SortStableFunc(all, func(a, b insert) int { return a.at - b.at })
	var out strings.Builder
	last := 0
	for _, i := range all {
		out.WriteString(text[last:i.at])
		out.WriteString(i.text)
		last = i.at
	}
	out.WriteString(text[last:])
	text = out.String()
	for _, r := range [][2]string{
		{"type Module struct {\n", "type Module struct {\n\twork\n"},
		{"func (m *Module) Xsqlite3_db_status64(v0, v1, v2, v3, v4 int32) int32 {\n", "func (m *Module) Xsqlite3_db_status64(v0, v1, v2, v3, v4 int32) int32 {\n\tif v1 == OpWork {\n\t\treturn m.tell(v2)\n\t}\n"},
		{"func (m *Module) Xsqlite3_limit(v0, v1, v2 int32) int32 {\n", "func (m *Module) Xsqlite3_limit(v0, v1, v2 int32) int32 {\n\tif v1 == OpWork {\n\t\treturn m.allow(v2)\n\t}\n\tif v1 == OpSeed {\n\t\tm.seed = uint64(uint32(v2))\n\t\treturn 0\n\t}\n"},
		{"\treturn m._env.Xgo_randomness(v0, v1, v2)\n", "\treturn m.chance(v1, v2)\n"},
		{"func (m *Module) Xsqlite3_close(v0 int32) int32 {\n", "func (m *Module) Xsqlite3_close(v0 int32) int32 {\n\tif m.spent {\n\t\treturn 0\n\t}\n"},
		{"func (m *Module) Xsqlite3_finalize(v0 int32) int32 {\n", "func (m *Module) Xsqlite3_finalize(v0 int32) int32 {\n\tif m.spent {\n\t\treturn 0\n\t}\n"},
	} {
		if text, err = replace(text, r[0], r[1]); err != nil {
			return "", err
		}
	}
	return replace(text, " DO NOT EDIT.\n", " DO NOT EDIT.\n// Changed by the program in the folder meter: it counts its work.\n")
}

// libc counts what the functions of the C library read.
func libc(text string) (string, error) {
	var err error
	for _, r := range [][2]string{
		{"func (m *Module) _memchr(s int32, c int32, n int32) int32 {\n", "func (m *Module) _memchr(s int32, c int32, n int32) (at int32) {\n\tdefer func() {\n\t\tif at != 0 {\n\t\t\tn = at - s\n\t\t}\n\t\tm.moves(int64(uint32(n)))\n\t}()\n"},
		{"func (m *Module) _memcmp(s1, s2, n int32) int32 {\n", "func (m *Module) _memcmp(s1, s2, n int32) int32 {\n\tm.moves(int64(uint32(n)))\n"},
		{"\tfor i, d := range (*m.memory)[uint32(s):] {\n\t\tif d == 0 || d == byte(c) {\n", "\tfor i, d := range (*m.memory)[uint32(s):] {\n\t\tif d == 0 || d == byte(c) {\n\t\t\tm.reads(i)\n"},
		{"\treturn int32(bytes.Compare(b1[:sz], b2[:sz]))\n}\n\nfunc _makeByteSet", "\tm.moves(int64(sz))\n\treturn int32(bytes.Compare(b1[:sz], b2[:sz]))\n}\n\nfunc _makeByteSet"},
		{"\t\tif set[c/bits.UintSize]&(1<<(c%bits.UintSize)) != 0 {\n", "\t\tif set[c/bits.UintSize]&(1<<(c%bits.UintSize)) != 0 {\n\t\t\tm.reads(i)\n"},
		{"\treturn int32(bytes.IndexByte((*m.memory)[uint32(s):], 0))\n", "\tn := bytes.IndexByte((*m.memory)[uint32(s):], 0)\n\tm.moves(int64(n))\n\treturn int32(n)\n"},
		{"\treturn int32(bytes.Compare(b1[:sz], b2[:sz]))\n}\nfunc (m *Module) _strrchr", "\tm.moves(int64(sz))\n\treturn int32(bytes.Compare(b1[:sz], b2[:sz]))\n}\nfunc (m *Module) _strrchr"},
		{"\tb = b[: bytes.IndexByte(b, 0)+1 : len(b)]\n", "\tb = b[: bytes.IndexByte(b, 0)+1 : len(b)]\n\tm.moves(int64(len(b)))\n"},
		{"\t\tif set[c/bits.UintSize]&(1<<(c%bits.UintSize)) == 0 {\n", "\t\tif set[c/bits.UintSize]&(1<<(c%bits.UintSize)) == 0 {\n\t\t\tm.reads(i)\n"},
		{"\tn = n[:bytes.IndexByte(n, 0):len(n)]\n", "\tn = n[:bytes.IndexByte(n, 0):len(n)]\n\tm.reads(len(h) + len(n))\n"},
		{"\tfor ; digits > 0; digits-- {\n", "\tm.reads(len(m0) - len(m2))\n\tfor ; digits > 0; digits-- {\n\t\tm.reads(digits)\n"},
		{" DO NOT EDIT.\n", " DO NOT EDIT.\n// Changed by the program in the folder meter: it counts its work.\n"},
	} {
		if text, err = replace(text, r[0], r[1]); err != nil {
			return "", err
		}
	}
	return text, nil
}

func replace(text, old, new string) (string, error) {
	if n := strings.Count(text, old); n != 1 {
		return "", fmt.Errorf("%q is there %d times", old, n)
	}
	return strings.Replace(text, old, new, 1), nil
}
