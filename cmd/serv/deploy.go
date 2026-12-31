package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/compose"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/image"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/wasm"
)

const (
	// localNode is the node serv deploy gives code to when no other is named:
	// serv dev as it starts without flags.
	localNode = "http://127.0.0.1:7377"
	// appsFile is the file that names the chains and the apps.
	appsFile = "serv.yaml"
	// defaultChain is what -chain calls the chain under "chain" of that file.
	defaultChain = "default"
)

// deploy gives the code of an app to a running node. Only with -chain, which
// spends from the account of SERV_KEY, it writes an app of serv.yaml to a
// chain by itself.
func deploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeURL := fs.String("node", localNode, "address of the services of a running node that writes the code")
	chainName := fs.String("chain", "", "write the app to this chain without a node of your own: a name under \"chains\" in serv.yaml, or "+defaultChain+" for the one under \"chain\"")
	file := fs.String("f", appsFile, "with -chain: file that names the chain and describes the app")
	check := fs.String("check", "", "path the code has to answer with a status from 200 to 399, on a copy of the data, before it becomes the app; empty: it only has to start")
	app := fs.String("app", "", "with -chain: name of the app in the file; empty: the only one it has")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := noneEmpty(fs); err != nil {
		return err
	}
	given := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { given[f.Name] = true })
	switch {
	case given["chain"] && given["node"]:
		return errors.New("-node has a running node write the code, and -chain writes it without one: give one of them")
	case !given["chain"] && (given["f"] || given["app"]):
		return errors.New("-f and -app go with -chain, which writes an app of serv.yaml to a chain")
	case given["chain"] && given["check"]:
		return errors.New("-check is for a running node; with -chain the file says it, under \"check\" of the app")
	case fs.NArg() > 1, !given["chain"] && fs.NArg() != 1:
		return errors.New("give one file: serv deploy app.wasm, or image.tar")
	case given["chain"]:
		return deployOnChain(ctx, *file, *chainName, *app, fs.Arg(0), stdout, stderr)
	}
	err := giveNode(ctx, *nodeURL, fs.Arg(0), *check, stdout)
	if !given["node"] {
		err = tellOfChain(err)
	}
	return err
}

// noneEmpty refuses a flag or a file that is given and is empty, such as a
// variable of the shell that is not set: it would do what is done without it.
func noneEmpty(fs *flag.FlagSet) error {
	var err error
	fs.Visit(func(f *flag.Flag) {
		if err == nil && f.Value.String() == "" {
			err = fmt.Errorf("-%s is given and is empty: say what is meant, or leave it out", f.Name)
		}
	})
	if err == nil && slices.Contains(fs.Args(), "") {
		err = errors.New("the name of the file is given and is empty: say which one is meant, or leave it out")
	}
	return err
}

// tellOfChain adds to the error of a deploy that found no node that the
// serv.yaml here names a chain, when it does.
func tellOfChain(err error) error {
	var failed *net.OpError
	if !errors.As(err, &failed) || failed.Op != "dial" {
		return err
	}
	cfg, unread := readConfig(appsFile)
	if unread != nil || cfg.Chain == nil && len(cfg.Chains) == 0 {
		return err
	}
	name := defaultChain
	if cfg.Chain == nil {
		name = slices.Sorted(maps.Keys(cfg.Chains))[0]
	}
	return fmt.Errorf("%w; to write to a chain of %s without a node, with the account of SERV_KEY, add -chain %s", err, appsFile, name)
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
func deployOnChain(ctx context.Context, file, chainName, name, given string, stdout, stderr io.Writer) error {
	cfg, err := readConfig(file)
	if err != nil {
		return err
	}
	at := cfg.Chains[chainName]
	if chainName == defaultChain {
		if at != nil {
			return fmt.Errorf("%s has a chain %q under \"chains\": give it another name, since -chain %s is the one under \"chain\"", file, defaultChain, defaultChain)
		}
		at = cfg.Chain
	}
	switch {
	case at == nil && chainName == defaultChain:
		return fmt.Errorf("%s has no \"chain\"; -chain takes one of its \"chains\" by name", file)
	case at == nil:
		return fmt.Errorf("%s names no chain %q under \"chains\"; it has: %s", file, chainName, strings.Join(slices.Sorted(maps.Keys(cfg.Chains)), ", "))
	case at.RPC == "":
		return fmt.Errorf("%s: the chain has no \"rpc\"", file)
	case at.Contract == "": // dialEVM would pay for a new one, at each run
		return fmt.Errorf("%s: the chain has no \"contract\", the address of the log contract. When you have none yet, serv up or serv node without one puts it on the chain and prints its address and block: write them into the file", file)
	}
	if name, err = cfg.pick(file, name); err != nil {
		return err
	}
	app := cfg.Apps[name]
	root, err := os.OpenRoot(filepath.Dir(file)) // code and site cannot point outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only
	// All of it before anything is sent: what is on the chain stays there.
	code, err := codeOf(ctx, root, name, app, given, stdout, stderr)
	if err != nil {
		return err
	}
	if code == nil && app.Site == "" {
		return fmt.Errorf("%s: app %q has no \"code\" and no \"site\": there is nothing to deploy", file, name)
	}
	p, err := prepare(root, name, app, code)
	if err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	if _, err := rentFrom(at.Rent); err != nil {
		return fmt.Errorf("%s: %w", file, err)
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	client, err := dialReady(ctx, at.RPC, at.Contract, at.reading(), func(client *evm.Client) error {
		return ready(ctx, client, at.Rent, runner(rt), stdout, p)
	}, stdout)
	if err != nil {
		return err
	}
	// Before anything is spent: contracts on two chains can have one address.
	where := whereOf(client)
	fmt.Fprintf(stdout, "serv: writing app %q to %s, paid by %s\n", name, where, client.Address())
	// What a deploy before this one sent may not count yet, the app itself and
	// who may read it among it: only then is it known what is missing.
	if err := client.Settle(ctx); err != nil {
		return fmt.Errorf("waiting for what this account sent before: %w", err)
	}
	n, _, err := putApp(ctx, client, runner(rt), p, at.Rent, stdout)
	if errors.Is(err, chain.ErrSent) {
		// Of a single write nobody could say this. A deploy settles first, and
		// then looks at what is in the log: see node.Deploy.
		return fmt.Errorf("%w. For a deploy, run the same command again: it waits for what was sent, and writes only what is missing", err)
	}
	if err != nil {
		return err
	}
	fmt.Fprintf(stdout, "serv: app %q is on %s, %d entries\n", name, where, n.Status().Applied)
	return nil
}

// whereOf names the chain and the log contract client writes to and reads.
func whereOf(client *evm.Client) string {
	return fmt.Sprintf("chain %s, contract %s", client.ChainID(), client.Contract())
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

// checksDeploys says why the running node at nodeURL cannot ask new code for a
// path. An older node takes the code and passes over the path without a word,
// so it is asked before it gets the code.
func checksDeploys(ctx context.Context, nodeURL string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(nodeURL, "/")+"/_serv/status", nil)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return fmt.Errorf("reaching the node: %w", err)
	}
	defer resp.Body.Close() //nolint:errcheck // nothing to do about it
	var status struct {
		Checks bool `json:"checks_deploys"`
	}
	err = json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&status)
	if err != nil || resp.StatusCode != http.StatusOK || !status.Checks {
		return errors.New("the node does not say that it knows -check, so it was not given the code: it may run an older serv. Start a newer one there, or deploy without -check")
	}
	return nil
}

// giveNode has the running node at nodeURL deploy the code of file, once it
// answers a request for the path check there; empty: once it starts.
func giveNode(ctx context.Context, nodeURL, file, check string, stdout io.Writer) error {
	if err := node.CheckPath(check); err != nil {
		return fmt.Errorf("-check: %w", err)
	}
	code, err := readCode(ctx, file, stdout)
	if err != nil {
		return err
	}
	if err := checkCode(code); err != nil { // the node writes what it is given at once
		return fmt.Errorf("%s: %w", file, err)
	}
	at := strings.TrimRight(nodeURL, "/") + "/_serv/deploy"
	if check != "" {
		if err := checksDeploys(ctx, nodeURL); err != nil {
			return err
		}
		at += "?check=" + url.QueryEscape(check)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, at, bytes.NewReader(code))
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
