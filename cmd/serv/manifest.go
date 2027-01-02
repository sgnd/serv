package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

const (
	// manifestMark begins every manifest, of any form; no code begins so.
	manifestMark = "serv-manifest "
	// manifestFirst is the first line of a manifest of the form this serv
	// writes and reads. A line that is added, or says something else than
	// before, makes a new form with the next number.
	manifestFirst = manifestMark + "1"
	// manifestSecond is that of code with a migration step: the line "migrate"
	// is in no manifest of the first form.
	manifestSecond = manifestMark + "2"
)

// manifest describes the code of an app, a line for each thing. It says
// nothing that is not in the code, so the same code has the same manifest,
// byte for byte. Its lines are written down in docs/design.md.
func manifest(code []byte) ([]byte, error) {
	var out bytes.Buffer
	first := manifestFirst
	if hasStep(code) {
		first = manifestSecond
	}
	fmt.Fprintf(&out, "%s\nhash %x\nsize %d\n", first, sha256.Sum256(code), len(code))
	if !cgi.IsProgram(code) {
		memory, services, err := wasm.About(code)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(&out, "kind webassembly\nmemory %d\n", memory)
		for _, s := range services {
			fmt.Fprintf(&out, "service %s\n", s)
		}
		if wasm.HasStep(code) {
			fmt.Fprintln(&out, "migrate serv_migrate")
		}
		return out.Bytes(), nil
	}
	starts, memory, err := cgi.About(code)
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(&out, "kind linux\nmemory %d\n", memory)
	for i := range starts {
		var names []string // a value may be a password; the hash still lets a guess of it be tested
		for _, e := range starts[i].Env {
			if name, _, ok := strings.Cut(e, "="); ok && name != "" && !slices.Contains(names, name) {
				names = append(names, name)
			}
		}
		starts[i].Env = names
	}
	out.Write(cgi.StartFile(starts...))
	return out.Bytes(), nil
}

// hasStep reports whether code, of either kind, has a migration step.
func hasStep(code []byte) bool { return cgi.HasStep(code) || wasm.HasStep(code) }

// manifestHash reads the hash of the code a manifest is of. Whether the rest
// is right is known when there is code to compare it with: see sameManifest.
func manifestHash(text []byte) (sum [32]byte, err error) {
	first, rest, _ := strings.Cut(string(text), "\n")
	if first != manifestFirst && first != manifestSecond {
		return sum, fmt.Errorf("the manifest begins with %.40q; this serv reads those that begin with %q or %q", first, manifestFirst, manifestSecond)
	}
	line, _, whole := strings.Cut(rest, "\n")
	digits, named := strings.CutPrefix(line, "hash ")
	raw, err := hex.DecodeString(digits)
	if !whole || !named || err != nil || len(raw) != len(sum) || hex.EncodeToString(raw) != digits {
		return sum, errors.New("the second line of the manifest is not \"hash \" and the 64 lower-case hex digits of a SHA-256")
	}
	return [32]byte(raw), nil
}

// sameManifest says where text is not the manifest want: a line that is
// missing, added, unknown or different.
func sameManifest(text, want []byte) error {
	if bytes.Equal(text, want) {
		return nil
	}
	got, right := strings.SplitAfter(string(text), "\n"), strings.SplitAfter(string(want), "\n")
	for i := range max(len(got), len(right)) {
		var a, b string
		if i < len(got) {
			a = got[i]
		}
		if i < len(right) {
			b = right[i]
		}
		if a != b {
			return fmt.Errorf("the manifest names the hash of the code, but is not its manifest: line %d is %.200q, and should be %.200q", i+1, a, b)
		}
	}
	return nil // not reached: they differ
}

// manifestCommand prints the manifest of a file, or of an app of serv.yaml.
func manifestCommand(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv manifest", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "", "file that describes the app; empty: the serv.yaml that is here")
	name := fs.String("app", "", "name of the app in the file; empty: the only one it has")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := noneEmpty(fs); err != nil {
		return err
	}
	if fs.NArg() > 1 {
		return errors.New("give one file: the code of an app, or the archive of an image")
	}
	var code []byte
	var err error
	if fs.NArg() == 1 && *file == "" && *name == "" {
		if code, err = readCode(ctx, fs.Arg(0), stderr); err != nil {
			return err
		}
		if err := checkCode(code); err != nil {
			return fmt.Errorf("%s: %w", fs.Arg(0), err)
		}
	} else if code, err = codeOfApp(ctx, *file, *name, fs.Arg(0), stderr); err != nil {
		return err
	}
	text, err := manifest(code)
	if err != nil {
		return err
	}
	_, err = stdout.Write(text)
	return err
}

// codeOfApp is the code serv deploy would write for an app of the file.
func codeOfApp(ctx context.Context, file, name, given string, stderr io.Writer) ([]byte, error) {
	if file == "" {
		file = appsFile
	}
	cfg, err := readConfig(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("there is no %s: give the code of an app or the archive of an image, or name the file that describes the app with -f", file)
	}
	if err != nil {
		return nil, err
	}
	if name, err = cfg.pick(file, name); err != nil {
		return nil, err
	}
	root, err := os.OpenRoot(filepath.Dir(file)) // code cannot point outside the file's folder
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // read only
	code, err := codeOf(ctx, root, name, cfg.Apps[name], given, stderr, stderr)
	if err == nil && code == nil {
		err = fmt.Errorf("%s: app %q has no \"code\"", file, name)
	}
	return code, err
}

// lookout is the runner of a node that runs no app. It notes whether any code
// in the log has a migration step.
type lookout struct{ step bool }

func (*lookout) Run([32]byte, []byte, state.Request, state.Store) ([]byte, error) {
	return nil, errors.New("this node runs no app")
}

// Migrate implements state.Migrator.
func (l *lookout) Migrate(_ [32]byte, code []byte, _ uint64, _ state.Store) error {
	l.step = l.step || hasStep(code)
	return nil
}

// codeByTheLog is a node that knows which code is the app. That follows from
// the parts and commits in the log alone, so the node runs none of the app;
// but for code with a migration step it depends on whether the step did its
// work, and then the log is read once more by a node that runs all of it. read
// makes a node with the runner given and has it read the log.
func codeByTheLog(ctx context.Context, read func(state.Runner) (*node.Node, error)) (*node.Node, error) {
	look := &lookout{}
	n, err := read(look)
	if err != nil || !look.step {
		return n, err
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return nil, err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the node answers no request after this
	return read(runner(rt))
}

// verify checks that a file is what an app on a chain runs, for whoever knows
// the address of the log contract and the name of the app.
func verify(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv verify", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", rpcHelp)
	contractHex := fs.String("contract", "", "address of the log contract the app lives in")
	name := fs.String("app", "", "app name")
	reading := readingFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *contractHex == "" || *name == "" {
		return errors.New("-rpc, -contract and -app are required")
	}
	if fs.NArg() != 1 {
		return errors.New("give one file: the code of the app, the archive of its image, or its manifest")
	}
	given, err := readCode(ctx, fs.Arg(0), stderr)
	if err != nil {
		return err
	}
	sum := sha256.Sum256(given)
	isManifest := bytes.HasPrefix(given, []byte(manifestMark))
	if isManifest {
		if sum, err = manifestHash(given); err != nil {
			return fmt.Errorf("%s: %w", fs.Arg(0), err)
		}
	}

	client, err := dial(ctx, *rpc, "", *contractHex, *reading)
	if err != nil {
		return err
	}
	where := whereOf(client)
	id := appID(*name)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return err
	}
	if owner == (chain.Address{}) {
		return fmt.Errorf("there is no app %q on %s", *name, where)
	}
	// Only a private app needs the key, and the log says whether this one is.
	key, noKey := readingKey(false, stderr)
	n, err := codeByTheLog(ctx, func(r state.Runner) (*node.Node, error) {
		client.Forget(id) // the log is read from its first entry each time
		n := node.New(client, id, chain.Address{}, r)
		n.Read(owner, key)
		return n, replay(ctx, n, client, *name, owner)
	})
	if err != nil {
		if noKey != nil && errors.Is(err, seal.ErrNoKey) {
			return fmt.Errorf("%w; the reading key of this computer: %w", err, noKey)
		}
		return err
	}
	runs, ok := n.AppHash()
	switch {
	case !ok:
		return fmt.Errorf("app %q of %s has no code on %s", *name, owner, where)
	case runs != sum:
		return fmt.Errorf("app %q of %s runs other code on %s: its hash is %x, that of %s is %x", *name, owner, where, runs, fs.Arg(0), sum)
	}
	if isManifest {
		want, err := manifest(n.AppCode())
		if err != nil {
			return fmt.Errorf("the code of app %q: %w", *name, err)
		}
		if err := sameManifest(given, want); err != nil {
			return fmt.Errorf("%s: %w", fs.Arg(0), err)
		}
	}
	fmt.Fprintf(stdout, "serv: app %q of %s runs this code, hash %x (%s, %d entries read)\n", *name, owner, sum, where, n.Status().Applied)
	return nil
}
