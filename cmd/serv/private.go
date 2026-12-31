package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
)

// secrets are the variables of this process that nothing else may see: the
// key of the account and the key that private apps are read with.
var secrets = []string{"SERV_KEY", "SERV_READ_KEY"}

// keyCommand shows the public part of the reading key, and makes the key
// when there is none.
func keyCommand(args []string, stdout, stderr io.Writer) error {
	flags := flag.NewFlagSet("serv key", flag.ContinueOnError)
	flags.SetOutput(stderr)
	if err := flags.Parse(args); err != nil {
		return err
	}
	key, err := readingKey(true, stderr)
	if err != nil {
		return err
	}
	fmt.Fprintln(stdout, key.Public())
	return nil
}

// readingKey is the key this computer reads private apps with: SERV_READ_KEY,
// or a file in the folder for settings. With create it is made when there is
// none; else it is nil then.
func readingKey(create bool, log io.Writer) (*seal.Private, error) {
	if text := os.Getenv("SERV_READ_KEY"); text != "" {
		key, err := seal.ParsePrivate(text)
		if err != nil {
			return nil, fmt.Errorf("SERV_READ_KEY: %w", err)
		}
		return key, nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return nil, fmt.Errorf("no folder for the reading key; set SERV_READ_KEY: %w", err)
	}
	file := filepath.Join(dir, "serv", "read.key")
	text, err := os.ReadFile(file)
	switch {
	case err == nil:
		key, err := seal.ParsePrivate(string(text))
		if err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
		if info, err := os.Stat(file); err == nil && runtime.GOOS != "windows" && info.Mode().Perm()&0o077 != 0 {
			fmt.Fprintf(log, "serv: other users of this computer can read %s: chmod 600 it\n", file)
		}
		return key, nil
	case !errors.Is(err, fs.ErrNotExist):
		return nil, err
	case !create:
		return nil, nil
	}
	key, err := seal.New()
	if err != nil {
		return nil, err
	}
	secret, err := key.Text()
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		return nil, err
	}
	f, err := os.CreateTemp(filepath.Dir(file), "read.key.*") // only this account can read it
	if err != nil {
		return nil, err
	}
	defer os.Remove(f.Name()) //nolint:errcheck // a name too many harms nobody
	_, err = f.WriteString(secret + "\n")
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return nil, fmt.Errorf("writing %s: %w", file, err)
	}
	// It has its name once it is whole, and never takes that of one that is there.
	if err := os.Link(f.Name(), file); errors.Is(err, fs.ErrExist) { // another serv was faster
		key, err := readingKey(false, log)
		if err == nil && key == nil {
			err = fmt.Errorf("%s is there and cannot be read: is it a link to nothing?", file)
		}
		return key, err
	} else if err != nil {
		return nil, fmt.Errorf("the reading key cannot be put in its place; keep it yourself and set SERV_READ_KEY: %w", err)
	}
	fmt.Fprintf(log, "serv: a new reading key is in %s. Keep a copy of that file in a safe place: without it, and without a node that can read your private apps, what they hold is lost for good\n", file)
	return key, nil
}

// privacy is what the owner of an app says about who may read it.
type privacy struct {
	public  bool
	readers []seal.Public // beside the owner
	keep    bool          // nothing is said about readers: they stay who they are
}

// privacyFrom is what a file says about who may read app: public, or the
// readers of list.
func privacyFrom(app string, public bool, list []string, read func(string) ([]byte, error)) (privacy, error) {
	if public && len(list) > 0 {
		return privacy{}, fmt.Errorf("app %q is public: everybody reads it, and \"readers\" says nothing", app)
	}
	readers, err := readersFrom(list, read)
	if err != nil {
		return privacy{}, fmt.Errorf("%s: %w", app, err)
	}
	// The account that makes the app private is a reader too.
	if len(readers) >= seal.MaxReaders {
		return privacy{}, fmt.Errorf("%s: %d readers: an app has at most %d beside its owner", app, len(readers), seal.MaxReaders-1)
	}
	return privacy{public: public, readers: readers}, nil
}

// readersFrom reads the public keys of readers: each is the text serv key
// prints, or the name of a file with it.
func readersFrom(list []string, read func(string) ([]byte, error)) ([]seal.Public, error) {
	var readers []seal.Public
	for _, text := range list {
		if seal.IsPrivate(text) { // it is never repeated
			return nil, errors.New("one of the readers is a secret reading key: give what serv key prints, and make a new key if this one was seen by others")
		}
		p, err := seal.ParsePublic(text)
		if err != nil {
			b, fileErr := read(text)
			if fileErr != nil {
				return nil, fmt.Errorf("the reader %.60q is neither a public reading key (see serv key) nor a file with one: %w", text, fileErr)
			}
			if p, err = seal.ParsePublic(string(b)); err != nil {
				return nil, fmt.Errorf("%s: %w", text, err)
			}
		}
		readers = append(readers, p)
	}
	return readers, nil
}

// belongs checks, before anything is written, that the app is the one meant:
// of the account "owner" of a file, -owner of serv node or the line in the
// list of serv host names, or of this account when they name none. Anybody
// can take a name first, name your reading key and let your account write:
// what you write would then be sealed for their readers. owner is nobody for
// an app that does not exist yet. A call that names nobody as the account it
// must belong to is refused.
func belongs(app string, owner, me, must chain.Address) error {
	var nobody chain.Address
	switch {
	case must == nobody:
		return fmt.Errorf("app %q: the call names nobody as the account it belongs to", app)
	case owner == must, owner == nobody && must == me:
		return nil
	case owner == nobody:
		return fmt.Errorf("app %q does not exist yet, and \"owner\" says it belongs to %s: that account creates it first", app, must)
	case must == me:
		return fmt.Errorf("app %q belongs to %s, not to your account: what you write would be sealed for the readers that account names. Use another name; or, when you mean to write into that app or to follow it, say so with \"owner: %s\" (serv node: -owner %s; the list of serv host: \"%s %s\")", app, owner, owner, owner, app, owner)
	}
	return fmt.Errorf("app %q belongs to %s, not to %s as \"owner\" says", app, owner, must)
}

// ownerFrom reads "owner" of a file, -owner, or the owner on a line of the
// list of serv host: nobody when it is empty.
func ownerFrom(text string) (chain.Address, error) {
	if text == "" {
		return chain.Address{}, nil
	}
	a, err := evm.ParseAddress(text)
	if err == nil && a == (chain.Address{}) {
		err = errors.New("the address of nobody")
	}
	return a, err
}

// settle makes the app as private or as public as its owner says. Who is not
// its owner cannot change that, and is told when it is public and they did
// not say so: anybody can take a name and let others write to it.
func settle(ctx context.Context, n *node.Node, app string, owner, me chain.Address, key *seal.Private, want privacy, stdout io.Writer) error {
	written := n.Status().Applied > 0
	if owner != me {
		fmt.Fprintf(stdout, "serv: %s belongs to %s, not to your account\n", app, owner)
	}
	switch {
	case want.public && n.Private():
		return fmt.Errorf("app %q is private and stays so: take \"public\" out, or use another name", app)
	case want.public:
		n.Public()
		return nil
	case written && !n.Private():
		return fmt.Errorf("app %q is public: anyone can read what it wrote, for good. Say so with \"public: true\" (serv node: -public), or use another name for a private one", app)
	case owner != me && !written:
		return fmt.Errorf("app %q of %s has nothing in it yet, not even who may read it: its owner starts it first", app, owner)
	case owner != me && len(want.readers) > 0:
		fmt.Fprintf(stdout, "serv: %s: only its owner says who reads it; your readers do nothing\n", app)
		return nil
	case owner != me, want.keep && n.Private():
		return nil
	}
	was := n.Readers()
	changed, err := n.SetReaders(ctx, append([]seal.Public{key.Public()}, want.readers...))
	if err != nil {
		return fmt.Errorf("app %q: %w", app, err)
	}
	if changed {
		names := []string{"you (" + key.Public().Name() + ")"}
		for _, p := range want.readers {
			names = append(names, p.Name())
		}
		fmt.Fprintf(stdout, "serv: %s: private; who can read it: %s\n", app, strings.Join(names, ", "))
		if off := slices.DeleteFunc(was, func(name string) bool { return slices.Contains(n.Readers(), name) }); len(off) > 0 {
			fmt.Fprintf(stdout, "serv: %s: taken off, they read nothing that comes after this: %s\n", app, strings.Join(off, ", "))
		}
	}
	return nil
}

// isSecret reports whether a variable is one of secrets.
func isSecret(name string) bool { return slices.Contains(secrets, name) }
