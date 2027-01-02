package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/compose"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/image"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/wasm"
)

// platform is what the containers of an app are built for.
const platform = "linux/riscv64"

// upFiles are the files serv up looks for, in this order.
var upFiles = []string{"serv.yaml", "compose.yaml", "compose.yml", "docker-compose.yaml", "docker-compose.yml"}

// upFile is the file to bring up when none is named.
func upFile() (string, error) {
	for _, name := range upFiles {
		if _, err := os.Stat(name); err == nil {
			return name, nil
		}
	}
	return "", fmt.Errorf("none of %s is here; name a file with -f", strings.Join(upFiles, ", "))
}

// withoutKey is the environment of this process for a program it starts,
// which must not see the keys of serv.
func withoutKey() []string {
	return slices.DeleteFunc(os.Environ(), func(kv string) bool { name, _, _ := strings.Cut(kv, "="); return isSecret(name) })
}

// upCompose brings up a compose file: all its services are one app.
func upCompose(ctx context.Context, file string, raw []byte, stdout, stderr io.Writer) error {
	root, err := os.OpenRoot(filepath.Dir(file)) // what is mounted cannot come from outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only
	folder, err := filepath.Abs(root.Name())
	if err != nil {
		return err
	}
	env, keys, err := composeEnv(root, stdout)
	if err != nil {
		return err
	}
	p, err := compose.Read(raw, filepath.Base(folder), env, root.ReadFile)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	for _, note := range p.Notes {
		fmt.Fprintln(stdout, "serv:", note)
	}
	onChain := p.Chain != nil && p.Chain.RPC != ""
	check, services := "", ""
	if p.Chain != nil {
		check, services = p.Chain.Check, p.Chain.Services
	}
	if err := node.CheckPath(check); err != nil {
		return fmt.Errorf("%s: x-serv: check: %w", file, err)
	}
	var want privacy
	var owner chain.Address
	if onChain {
		if want, err = privacyFrom(p.Name, p.Chain.Public, p.Chain.Readers, root.ReadFile); err != nil {
			return fmt.Errorf("%s: %w", file, err)
		}
		if _, err := rentFrom(p.Chain.Rent); err != nil {
			return fmt.Errorf("%s: x-serv: %w", file, err)
		}
		if owner, err = ownerFrom(p.Chain.Owner); err != nil {
			return fmt.Errorf("%s: x-serv: owner: %w", file, err)
		}
	}
	if want.public {
		fmt.Fprintln(stdout, "serv: the app is public: anyone can read the files of the images and the values of all variables, for good")
	}

	var containers []image.Container
	var inside []string
	redis := ""
	for _, s := range p.Services {
		if s.Kind == compose.Redis {
			inside = append(append(inside, s.Name), s.Names...)
			if len(s.Ports) > 0 {
				redis = "127.0.0.1:" + strconv.Itoa(s.Ports[0].Host)
			}
			continue
		}
		c, err := container(ctx, root, p.Name, s, stdout, stderr)
		if err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
		containers = append(containers, c)
	}
	code, err := image.Compose(ctx, containers, inside, keys, sqldb.Engine{}, stdout)
	if err == nil {
		err = checkCode(code)
	}
	if err != nil {
		return fmt.Errorf("%s: %w", p.Name, err)
	}

	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	var databases []string
	for _, d := range p.Databases {
		databases = append(databases, d.Service+"@127.0.0.1:"+strconv.Itoa(d.Port))
	}
	l, err := listen(addresses{web: "127.0.0.1:" + strconv.Itoa(p.Services[0].Ports[0].Host), services: services, redis: redis, databases: databases})
	if err != nil {
		return err
	}
	defer l.close() // again when it was served: that does nothing
	var client *evm.Client
	rent, follow := "", time.Duration(0)
	if onChain {
		reading := evm.Reading{Confirmations: p.Chain.Confirmations, FromBlock: p.Chain.FromBlock}
		rent, follow = p.Chain.Rent, 2*time.Second
		if client, err = dialReady(ctx, p.Chain.RPC, p.Chain.Contract, reading, func(client *evm.Client) error {
			return ready(ctx, client, rent, runner(rt), stdout, parcel{name: p.Name, owner: owner, want: want, code: code, check: check})
		}, stdout); err != nil {
			return err
		}
	}
	n, banner, err := nodeFor(ctx, client, p.Name, rent, runner(rt), want, owner, outputFor(services, 1), stdout)
	if err != nil {
		return err
	}
	if err := deployCode(ctx, n, p.Name, code, check, stdout); err != nil {
		return err
	}
	return serve(ctx, n, l, follow, stdout, banner)
}

// composeEnv gives the variables a compose file can name: those of this
// process, then those of the file .env beside it. The keys of serv are none
// of them: keys are those that were there.
func composeEnv(root *os.Root, stdout io.Writer) (env func(string) (string, bool), keys []string, err error) {
	values := map[string]string{}
	text, err := root.ReadFile(".env")
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, err
	}
	pairs, unset, err := compose.EnvFile(text, func(name string) (string, bool) {
		if isSecret(name) {
			return "", false
		}
		return os.LookupEnv(name)
	})
	if err != nil {
		return nil, nil, fmt.Errorf(".env: %w", err)
	}
	for _, name := range unset {
		fmt.Fprintf(stdout, "serv: .env: the variable %s is not set: it stands for nothing\n", name)
	}
	secret := func(text string) {
		keys = append(keys, text)
		if digits, ok := strings.CutPrefix(strings.TrimSpace(text), seal.PrivateMark); ok { // also when only they were copied
			keys = append(keys, digits)
		}
	}
	for _, e := range slices.Concat(pairs, os.Environ()) {
		name, value, _ := strings.Cut(e, "=")
		values[name] = value
		if isSecret(name) && value != "" {
			secret(value)
		}
	}
	if key, err := readingKey(false, io.Discard); err == nil && key != nil { // the one in its file too
		if text, err := key.Text(); err == nil {
			secret(text)
		}
	}
	for _, name := range secrets { // what is in the file goes to every node
		delete(values, name)
	}
	return func(name string) (string, bool) { v, ok := values[name]; return v, ok }, keys, nil
}

// container builds or fetches the image of a service with docker, and reads
// what is mounted in it.
func container(ctx context.Context, root *os.Root, project string, s compose.Service, stdout, stderr io.Writer) (image.Container, error) {
	c := image.Container{Name: s.Name, Names: s.Names, Entrypoint: s.Entrypoint, Command: s.Command, Env: s.Env, Folder: s.Dir, After: s.After, Ready: s.Ready, Needs: s.Needs, Database: s.Kind == compose.Postgres}
	if len(s.Ports) > 0 {
		c.Front = s.Ports[0].Container
	}
	for _, m := range s.Mounts {
		mount := image.Mount{Target: m.Target, Volume: m.Volume}
		if m.Source != "" {
			info, err := root.Stat(m.Source)
			if err != nil {
				return c, err
			}
			if info.IsDir() {
				files, err := readSite(root, m.Source)
				if err != nil {
					return c, err
				}
				mount.Files = make(map[string][]byte, len(files))
				for name, f := range files {
					mount.Files[name] = f.Data
				}
				fmt.Fprintf(stdout, "serv: %s: of %s, names that begin with a point are left out\n", s.Name, m.Source)
			} else if mount.File, err = root.ReadFile(m.Source); err != nil {
				return c, err
			}
			fmt.Fprintf(stdout, "serv: %s: %s is copied to /%s as it is now\n", s.Name, m.Source, m.Target)
		}
		c.Mounts = append(c.Mounts, mount)
	}

	docker := func(stdin string, args ...string) error {
		cmd := exec.CommandContext(ctx, "docker", args...)
		cmd.Dir, cmd.Env = root.Name(), withoutKey()
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(stdin), stderr, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("docker %s: %w", args[0], err)
		}
		return nil
	}
	name := "serv-" + project + "-" + s.Name
	args := []string{"build", "--platform", platform, "-t", name}
	if s.Build != nil {
		if s.Build.Dockerfile != "" {
			file := s.Build.Dockerfile
			if !filepath.IsAbs(file) && !strings.Contains(s.Build.Context, "://") {
				file = filepath.Join(s.Build.Context, file)
			}
			args = append(args, "-f", file)
		}
		if s.Build.Target != "" {
			args = append(args, "--target", s.Build.Target)
		}
		for _, a := range s.Build.Args {
			args = append(args, "--build-arg", a)
		}
		if err := docker("", append(args, "--", s.Build.Context)...); err != nil {
			return c, err
		}
	} else if strings.ContainsAny(s.Image, " \t\r\n") {
		return c, fmt.Errorf("%q is no name of an image", s.Image)
	} else if err := docker("FROM "+s.Image+"\n", append(args, "-")...); err != nil { // a pull would give the name of the image to this platform
		return c, fmt.Errorf("the image %s for %s: %w", s.Image, platform, err)
	}
	dir, err := os.MkdirTemp("", "serv-up-")
	if err != nil {
		return c, err
	}
	defer os.RemoveAll(dir) //nolint:errcheck // a copy of what docker has
	tar := filepath.Join(dir, "image.tar")
	if err := docker("", "save", "-o", tar, "--", name); err != nil {
		return c, err
	}
	c.Archive, err = os.ReadFile(tar)
	return c, err
}
