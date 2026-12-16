// Command serv runs apps and their services on a blockchain.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"math/big"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/onchain"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

const version = "0.6.0"

const usage = `serv runs apps and their services on a blockchain.

Usage:
  serv dev    [-addr host:port] [-app name]
        Run one node on a chain held in memory. Everything is lost on exit.

  serv node   -rpc url [-contract 0x...] [-app name] [-addr host:port]
        Run one node on an EVM chain. The account's private key is read from
        the environment variable SERV_KEY. Without -contract a new log
        contract is put on the chain and its address is printed. An app that
        does not exist yet is created with this account as its owner.

  serv up     [-f serv.yaml]
        Bring up everything one file describes: for each app, build it, start
        a node, put its code and its static site on the chain, and serve.
        Run it again after a change: only what changed is written.

  serv open   -rpc url -contract 0x... [-allow "call(types)"] [-chain-id n] [-max-cost wei] [-addr host:port]
        Open an app that lives in a contract. This is a client on your own
        device, like a browser: it reads the app from the chain and serves it
        to your browser at a local address. With SERV_KEY set it can also
        send the writes you allow with -allow, signed with your account.

  serv run [-input file] [-limit steps] program [arguments]
        Run a program in serv's own machine (RISC-V). The program is an
        ordinary Linux program for 64-bit RISC-V, statically linked (build a
        Go program with GOOS=linux GOARCH=riscv64), or bare machine code.
        Every computer takes the same steps and prints the same hash.

  serv court deploy -rpc url -stake wei [-window seconds]
  serv court post  -rpc url -court 0x... [-input file] program
  serv court defend -rpc url -court 0x... -id claim [-input file] program
  serv court watch -rpc url -court 0x... [-input file] [-from id] program
        deploy: put a new court on the chain; it has no owner.
        post: run the program, post the hash of the result on the chain with
        a stake, and answer challenges. watch: run the same program, and
        challenge a node that posted another result. The chain judges the
        one step the two differ on; the wrong side loses its stake.

  serv deploy [-node url] app.wasm
        Give a running node the code of the app. The node writes it to the
        chain; every node of the app then runs it.

  serv version
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		fmt.Fprintln(os.Stderr, "serv:", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return errors.New("no command given")
	}
	switch args[0] {
	case "version":
		fmt.Fprintln(stdout, "v"+version)
		return nil
	case "help", "-h", "--help":
		fmt.Fprint(stdout, usage)
		return nil
	case "dev":
		return dev(ctx, args[1:], stdout, stderr)
	case "node":
		return runNode(ctx, args[1:], stdout, stderr)
	case "up":
		return up(ctx, args[1:], stdout, stderr)
	case "open":
		return open(ctx, args[1:], stdout, stderr)
	case "run":
		return runMachine(args[1:], stdout, stderr)
	case "court":
		return courtCommand(ctx, args[1:], stdout, stderr)
	case "deploy":
		return deploy(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown command %q; run 'serv help'", args[0])
	}
}

func appID(name string) chain.AppID { return chain.AppID(sha256.Sum256([]byte(name))) }

func dev(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:7378", "address to listen on")
	app := fs.String("app", "dev", "app name")
	if err := fs.Parse(args); err != nil {
		return err
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	n := node.New(&chain.Mem{}, appID(*app), chain.Address{}, runner(rt))
	return serve(ctx, n, *addr, 0, stdout, fmt.Sprintf("app %q, chain in memory (lost on exit)", *app))
}

func runNode(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv node", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", "JSON-RPC address of an EVM node")
	contractHex := fs.String("contract", "", "address of the log contract; empty puts a new one on the chain")
	app := fs.String("app", "app", "app name")
	addr := fs.String("addr", "127.0.0.1:7378", "address to listen on")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rpc == "" {
		return errors.New("-rpc is required")
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	client, err := dialEVM(ctx, *rpc, *contractHex, true, stdout)
	if err != nil {
		return err
	}
	n, banner, err := openApp(ctx, client, *app, runner(rt), stdout)
	if err != nil {
		return err
	}
	return serve(ctx, n, *addr, 2*time.Second, stdout, banner)
}

// dialEVM connects to the EVM chain at rpc with the account of SERV_KEY.
// With needLog, an empty contractHex puts a new log contract on the chain.
func dialEVM(ctx context.Context, rpc, contractHex string, needLog bool, stdout io.Writer) (*evm.Client, error) {
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return nil, errors.New("set SERV_KEY to the private key of the account that pays for writes")
	}
	var contract chain.Address
	if contractHex != "" {
		var err error
		if contract, err = evm.ParseAddress(contractHex); err != nil {
			return nil, err
		}
	}
	client, err := evm.Dial(ctx, rpc, key, contract)
	if err != nil {
		return nil, err
	}
	if contractHex == "" && needLog {
		if contract, err = client.Deploy(ctx); err != nil {
			return nil, err
		}
		fmt.Fprintf(stdout, "serv: new log contract at %s; use this address from now on\n", contract)
	}
	return client, nil
}

// runner runs the code of an app: a Linux program in serv's own machine,
// anything else as WebAssembly.
func runner(rt *wasm.Runtime) state.Runner {
	return cgi.Either{Program: cgi.Runner{}, Other: rt}
}

// openApp returns a node for app on the client's chain, in sync with it. An
// app nobody created yet is created with the client's account as its owner.
func openApp(ctx context.Context, client *evm.Client, app string, rt state.Runner, stdout io.Writer) (*node.Node, string, error) {
	id := appID(app)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if owner == (chain.Address{}) {
		if err := client.CreateApp(ctx, id); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(stdout, "serv: app %q created, owner %s\n", app, client.Address())
	}
	n := node.New(client, id, client.Address(), rt)
	if err := n.Sync(ctx); err != nil {
		return nil, "", fmt.Errorf("replaying the log of %q: %w", app, err)
	}
	banner := fmt.Sprintf("app %q, contract %s, account %s, %d entries replayed", app, client.Contract(), client.Address(), n.Status().Applied)
	return n, banner, nil
}

// config is the file serv up reads.
type config struct {
	Chain *struct {
		RPC      string `yaml:"rpc"`
		Contract string `yaml:"contract"`
	} `yaml:"chain"` // absent: a chain held in memory
	Apps map[string]appConfig `yaml:"apps"`
}

type appConfig struct {
	Listen   string   `yaml:"listen"`
	Build    []string `yaml:"build"`     // command that builds the code, run in the file's folder
	BuildEnv []string `yaml:"build_env"` // extra environment for it
	Code     string   `yaml:"code"`      // WebAssembly file of the app
	Site     string   `yaml:"site"`      // folder of the static site

	// An app with "contract" lives in that contract only: no node runs for it.
	Contract string `yaml:"contract"` // build artifact of a contract that extends ServSite
	Address  string `yaml:"address"`  // where it is deployed; empty deploys it
}

func up(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "serv.yaml", "file that describes the apps")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var cfg config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a misspelled key must not be skipped in silence
	if err := dec.Decode(&cfg); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	if len(cfg.Apps) == 0 {
		return fmt.Errorf("%s: no apps", *file)
	}
	listens := make(map[string]string)
	for name, app := range cfg.Apps {
		if app.Contract != "" {
			if cfg.Chain == nil || app.Code != "" || app.Listen != "" {
				return fmt.Errorf("%s: app %q has \"contract\": it needs \"chain\" and takes no \"code\" or \"listen\"", *file, name)
			}
			continue
		}
		if app.Listen == "" {
			return fmt.Errorf("%s: app %q has no \"listen\"", *file, name)
		}
		if other, taken := listens[app.Listen]; taken {
			return fmt.Errorf("%s: apps %q and %q listen on the same address", *file, other, name)
		}
		listens[app.Listen] = name
	}
	root, err := os.OpenRoot(filepath.Dir(*file)) // code and site cannot point outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only

	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	var client *evm.Client               // one account for all apps, so their transactions queue behind each other
	follow := time.Duration(0)
	if cfg.Chain != nil {
		needLog := false // only apps that run on nodes use the log contract
		for _, app := range cfg.Apps {
			needLog = needLog || app.Contract == ""
		}
		if client, err = dialEVM(ctx, cfg.Chain.RPC, cfg.Chain.Contract, needLog, stdout); err != nil {
			return err
		}
		follow = 2 * time.Second
	}

	type running struct {
		n              *node.Node
		listen, banner string
	}
	var nodes []running
	for _, name := range slices.Sorted(maps.Keys(cfg.Apps)) {
		app := cfg.Apps[name]
		if len(app.Build) > 0 {
			cmd := exec.CommandContext(ctx, app.Build[0], app.Build[1:]...)
			cmd.Dir = root.Name()
			// The build and every tool it starts must not see the account's key.
			cmd.Env = append(slices.DeleteFunc(os.Environ(), func(kv string) bool { return strings.HasPrefix(kv, "SERV_KEY=") }), app.BuildEnv...)
			cmd.Stdout, cmd.Stderr = stderr, stderr
			if err := cmd.Run(); err != nil {
				return fmt.Errorf("building %q: %w", name, err)
			}
		}
		if app.Contract != "" {
			if err := upContract(ctx, client, root, name, app, cfg.Chain.RPC, stdout); err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			continue
		}
		var n *node.Node
		banner := fmt.Sprintf("app %q, chain in memory (lost on exit)", name)
		if client == nil {
			n = node.New(&chain.Mem{}, appID(name), chain.Address{}, runner(rt))
		} else if n, banner, err = openApp(ctx, client, name, runner(rt), stdout); err != nil {
			return err
		}
		if app.Code != "" {
			code, err := root.ReadFile(app.Code)
			if err != nil {
				return err
			}
			if cur, ok := n.AppHash(); ok && cur == sha256.Sum256(code) {
				fmt.Fprintf(stdout, "serv: %s: code unchanged\n", name)
			} else {
				sum, err := n.Deploy(ctx, code)
				if err != nil {
					return fmt.Errorf("%s: %w", name, err)
				}
				fmt.Fprintf(stdout, "serv: %s: code deployed, %d bytes, hash %x\n", name, len(code), sum)
			}
		}
		if app.Site != "" {
			files, err := readSite(root, app.Site)
			if err != nil {
				return err
			}
			written, err := n.DeploySite(ctx, files)
			if err != nil {
				return fmt.Errorf("%s: %w", name, err)
			}
			fmt.Fprintf(stdout, "serv: %s: site of %d files, %d entries written\n", name, len(files), written)
		}
		nodes = append(nodes, running{n, app.Listen, banner})
	}

	if len(nodes) == 0 {
		return nil // every app lives in a contract: nothing is left to run
	}
	// Serve every app; the first one that fails stops the others.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, r := range nodes {
		wg.Go(func() {
			errs[i] = serve(ctx, r.n, r.listen, follow, stdout, r.banner)
			cancel()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// upContract brings up an app that lives in a contract: deploy the contract
// unless it has an address, then publish the site into it.
func upContract(ctx context.Context, client *evm.Client, root *os.Root, name string, app appConfig, rpc string, stdout io.Writer) error {
	var target *onchain.App
	if app.Address != "" {
		addr, err := evm.ParseAddress(app.Address)
		if err != nil {
			return err
		}
		target = onchain.New(client, addr)
	} else {
		artifact, err := root.ReadFile(app.Contract)
		if err != nil {
			return err
		}
		if target, err = onchain.Deploy(ctx, client, artifact); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: %s: contract deployed at %s; write it into \"address\"\n", name, target.Address())
	}
	if app.Site != "" {
		read, err := readSite(root, app.Site)
		if err != nil {
			return err
		}
		files := make(map[string]onchain.File, len(read))
		for p, f := range read {
			files[p] = onchain.File{ContentType: f.ContentType, Data: f.Data}
		}
		sent, err := target.Publish(ctx, files)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: %s: site of %d files, %d transactions sent\n", name, len(files), sent)
	}
	fmt.Fprintf(stdout, "serv: %s lives on the chain. Open it with: serv open -rpc %s -contract %s\n", name, rpc, target.Address())
	return nil
}

// open runs the local client for an app that lives in a contract.
func open(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv open", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", "JSON-RPC address of a node of the chain")
	contractHex := fs.String("contract", "", "address of the app's contract")
	addr := fs.String("addr", "127.0.0.1:7379", "local address to open in your browser")
	chainID := fs.Uint64("chain-id", 0, "refuse to start unless the node serves this chain (0: do not check)")
	maxCost := fs.String("max-cost", "10000000000000000", "most one transaction may cost, in wei")
	var allow []string
	fs.Func("allow", "a call the page may ask you to sign, like \"sign(string)\"; repeat for more", func(v string) error {
		allow = append(allow, v)
		return nil
	})
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *contractHex == "" {
		return errors.New("-rpc and -contract are required")
	}
	contract, err := evm.ParseAddress(*contractHex)
	if err != nil {
		return err
	}
	limit, ok := new(big.Int).SetString(*maxCost, 10)
	if !ok || limit.Sign() <= 0 {
		return errors.New("-max-cost must be a positive number of wei")
	}
	key := os.Getenv("SERV_KEY") // no key: read only
	if host, _, err := net.SplitHostPort(*addr); key != "" && (err != nil || !isLoopback(host)) {
		return errors.New("with SERV_KEY set, -addr must be a loopback address such as 127.0.0.1: anyone who reaches the address can send your transactions")
	}
	client, err := evm.Dial(ctx, *rpc, key, chain.Address{})
	if err != nil {
		return err
	}
	if got := client.ChainID(); *chainID != 0 && got.Cmp(new(big.Int).SetUint64(*chainID)) != 0 {
		return fmt.Errorf("the node serves chain %s, not chain %d", got, *chainID)
	}
	client.LimitCost(limit)
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", *addr, err)
	}
	srv := &http.Server{
		Handler:           onchain.New(client, contract).Handler(allow...),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       2 * time.Minute,
	}
	mode := "read only (set SERV_KEY to write with your account)"
	if client.Address() != (chain.Address{}) {
		mode = fmt.Sprintf("signs as %s on chain %s, only these calls: %s", client.Address(), client.ChainID(), strings.Join(allow, " "))
		if len(allow) == 0 {
			mode = "no call is allowed, so nothing is signed (name calls with -allow)"
		}
	}
	fmt.Fprintf(stdout, "serv: http://%s shows the app at %s, read from the chain; %s\n", ln.Addr(), contract, mode)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err = <-failed:
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = srv.Shutdown(shutdown)
		<-failed // Serve has returned http.ErrServerClosed
	}
	return err
}

func isLoopback(host string) bool {
	ip := net.ParseIP(host)
	return host == "localhost" || (ip != nil && ip.IsLoopback())
}

// readSite reads every file under dir. Paths use "/" and are relative to dir.
func readSite(root *os.Root, dir string) (map[string]node.File, error) {
	base := filepath.ToSlash(filepath.Clean(dir))
	files := make(map[string]node.File)
	err := fs.WalkDir(root.FS(), base, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if strings.HasPrefix(d.Name(), ".") && p != base { // .env, .git and the like are never published
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if d.IsDir() {
			return nil
		}
		data, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		ctype := mime.TypeByExtension(path.Ext(p))
		if ctype == "" {
			ctype = http.DetectContentType(data)
		}
		rel := p
		if base != "." {
			rel = strings.TrimPrefix(p, base+"/")
		}
		files[rel] = node.File{ContentType: ctype, Data: data}
		return nil
	})
	return files, err
}

// serve runs the node's HTTP API until ctx ends. With follow above zero it
// also reads new entries from the chain at that interval, so writes of other
// nodes show up here.
func serve(ctx context.Context, n *node.Node, addr string, follow time.Duration, stdout io.Writer, banner string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", addr, err)
	}
	srv := &http.Server{
		Handler:           n.Handler(),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      10 * time.Minute, // a deploy is many transactions
		IdleTimeout:       2 * time.Minute,
	}
	fmt.Fprintf(stdout, "serv: http://%s, %s\n", ln.Addr(), banner)

	var wg sync.WaitGroup
	if follow > 0 {
		wg.Go(func() {
			tick := time.NewTicker(follow)
			defer tick.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-tick.C:
					if err := n.Sync(ctx); err != nil && ctx.Err() == nil {
						slog.Error("following the chain failed", "err", err)
					}
				}
			}
		})
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err = <-failed:
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err = srv.Shutdown(shutdown)
		<-failed // Serve has returned http.ErrServerClosed
	}
	wg.Wait()
	return err
}

func deploy(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv deploy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	nodeURL := fs.String("node", "http://127.0.0.1:7378", "address of a running node")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if fs.NArg() != 1 {
		return errors.New("give one file: serv deploy app.wasm")
	}
	f, err := os.Open(fs.Arg(0))
	if err != nil {
		return err
	}
	defer f.Close() //nolint:errcheck // read only
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(*nodeURL, "/")+"/_serv/deploy", f)
	if err != nil {
		return err
	}
	resp, err := (&http.Client{Timeout: 15 * time.Minute}).Do(req)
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
