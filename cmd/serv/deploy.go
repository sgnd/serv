package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/compose"
	"github.com/sgnd/serv/internal/image"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/wasm"
)

const (
	// localNode is the node serv deploy gives code to when nothing says where
	// it goes: serv dev as it starts without flags.
	localNode = "http://127.0.0.1:7377"
	// appsFile is the file serv deploy looks for.
	appsFile = "serv.yaml"
)

// deploy puts the code of an app on a chain: by itself, as serv.yaml says, or
// by a running node.
func deploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeURL := fs.String("node", "", "address of the services of a running node that writes the code; empty: serv deploy writes it to the chain of serv.yaml, and when no file here names one, "+localNode)
	chainName := fs.String("chain", "", "name of a chain under \"chains\" in serv.yaml; empty: the one under \"chain\"")
	file := fs.String("f", "", "file that names the chain and describes the app; empty: the serv.yaml that is here")
	app := fs.String("app", "", "name of the app in the file; empty: the only one it has")
	if err := fs.Parse(args); err != nil {
		return err
	}
	const oneFile = "give one file: serv deploy app.wasm, or image.tar"
	if fs.NArg() > 1 {
		return errors.New(oneFile)
	}
	byFile := *chainName != "" || *file != "" || *app != ""
	if *nodeURL != "" && byFile {
		return errors.New("-node has a running node write the code; -chain, -f and -app are for a deploy without one: give one or the other")
	}
	if *nodeURL == "" {
		if *file == "" {
			*file = appsFile
		}
		cfg, err := readConfig(*file)
		switch {
		case errors.Is(err, os.ErrNotExist) && !byFile: // no file says where: a running node
		case err != nil:
			return err
		case *chainName != "" || cfg.Chain != nil:
			return deployOnChain(ctx, *file, cfg, *chainName, *app, fs.Arg(0), stdout, stderr)
		case byFile:
			return fmt.Errorf("%s has no \"chain\"; name one of its \"chains\" with -chain", *file)
		}
		*nodeURL = localNode
	}
	if fs.NArg() != 1 {
		return errors.New(oneFile)
	}
	return giveNode(ctx, *nodeURL, fs.Arg(0), stdout)
}

// readConfig reads a serv.yaml.
func readConfig(file string) (config, error) {
	raw, err := os.ReadFile(file)
	if err != nil {
		return config{}, err
	}
	if compose.Is(raw) {
		return config{}, fmt.Errorf("%s is a compose file: only serv up brings it up", file)
	}
	return parseConfig(file, raw)
}

// pick is the name of the app that is meant: name, or the only one of the file.
func (c config) pick(file, name string) (string, error) {
	names := slices.Sorted(maps.Keys(c.Apps))
	switch {
	case name == "" && len(names) == 1:
		return names[0], nil
	case name == "":
		return "", fmt.Errorf("%s has several apps: name one with -app (%s)", file, strings.Join(names, ", "))
	case !slices.Contains(names, name):
		return "", fmt.Errorf("%s has no app %q; it has %s", file, name, strings.Join(names, ", "))
	}
	return name, nil
}

// deployOnChain writes an app of the file to a chain the file names, with no
// node that goes on: what serv up writes, and nothing is served. The code is
// that of the file given, or, when none is, what the build of the app makes.
func deployOnChain(ctx context.Context, file string, cfg config, chainName, name, given string, stdout, stderr io.Writer) error {
	at := cfg.Chain
	if chainName != "" {
		at = cfg.Chains[chainName]
	}
	switch {
	case at == nil:
		return fmt.Errorf("%s names no chain %q under \"chains\"; it has: %s", file, chainName, strings.Join(slices.Sorted(maps.Keys(cfg.Chains)), ", "))
	case at.RPC == "":
		return fmt.Errorf("%s: the chain has no \"rpc\"", file)
	}
	name, err := cfg.pick(file, name)
	if err != nil {
		return err
	}
	app := cfg.Apps[name]
	owner, err := ownerFrom(app.Owner)
	if err != nil {
		return fmt.Errorf("%s: app %q: owner: %w", file, name, err)
	}
	root, err := os.OpenRoot(filepath.Dir(file)) // code and site cannot point outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only
	// Before anything is sent: code that no node can run would be there for good.
	code, err := codeOf(ctx, root, name, app, given, stdout, stderr)
	if err != nil {
		return err
	}
	if code == nil && app.Site == "" {
		return fmt.Errorf("%s: app %q has no \"code\" and no \"site\": there is nothing to deploy", file, name)
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	client, err := dialEVM(ctx, at.RPC, at.Contract, at.reading(), stdout)
	if err != nil {
		return err
	}
	// What a deploy before this one sent may not count yet, the app itself and
	// who may read it among it: only then is it known what is missing.
	if err := client.Settle(ctx); err != nil {
		return fmt.Errorf("waiting for what this account sent before: %w", err)
	}
	n, _, err := putApp(ctx, root, client, runner(rt), name, app, owner, at.Rent, code, stdout)
	if errors.Is(err, chain.ErrSent) {
		// Of a single write nobody could say this. A deploy settles first, and
		// then looks at what is in the log: see node.Deploy.
		return fmt.Errorf("%w. For a deploy, run the same command again: it waits for what was sent, and writes only what is missing", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "serv: app %q is on the chain: contract %s, %d entries\n", name, client.Contract(), n.Status().Applied)
	return nil
}

// codeOf is the code of an app, checked and as it goes to the chain: that of
// the file given, in place of the one under "code", or what buildCode makes.
func codeOf(ctx context.Context, root *os.Root, name string, app appConfig, given string, stdout, stderr io.Writer) ([]byte, error) {
	if given == "" {
		return buildCode(ctx, root, name, app, stdout, stderr)
	}
	code, err := os.ReadFile(given)
	if err != nil {
		return nil, err
	}
	app.Code = given
	return packCode(ctx, root, name, app, code, stdout)
}

// readCode reads the file of an app that no serv.yaml describes. The archive
// of an image becomes a package; log is told of it.
func readCode(ctx context.Context, file string, log io.Writer) ([]byte, error) {
	code, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	if image.Is(code) {
		if code, err = image.Pack(ctx, code, sqldb.Engine{}, log); err != nil {
			return nil, fmt.Errorf("%s: %w", file, err)
		}
	}
	return code, nil
}

// giveNode has the running node at nodeURL deploy the code of file.
func giveNode(ctx context.Context, nodeURL, file string, stdout io.Writer) error {
	code, err := readCode(ctx, file, stdout)
	if err != nil {
		return err
	}
	if err := checkCode(code); err != nil { // the node writes what it is given at once
		return fmt.Errorf("%s: %w", file, err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(nodeURL, "/")+"/_serv/deploy", bytes.NewReader(code))
	if err != nil {
		return err
	}
	// No time limit: a deploy is many transactions, one after the other, and
	// takes as long as the chain does. The node ends it when the chain stands
	// still.
	resp, err := (&http.Client{}).Do(req)
	if err != nil {
		return fmt.Errorf("reaching the node: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // nothing to do about it
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if err != nil {
		return err
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("node answered %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	fmt.Fprintf(stdout, "deployed, code hash %s\n", strings.TrimSpace(string(body)))
	return nil
}
