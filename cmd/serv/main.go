// Command serv runs apps and their services on a blockchain.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/wasm"
)

const version = "0.2.0"

const usage = `serv runs apps and their services on a blockchain.

Usage:
  serv dev    [-addr host:port] [-app name]
        Run one node on a chain held in memory. Everything is lost on exit.

  serv node   -rpc url [-contract 0x...] [-app name] [-addr host:port]
        Run one node on an EVM chain. The account's private key is read from
        the environment variable SERV_KEY. Without -contract a new log
        contract is put on the chain and its address is printed. An app that
        does not exist yet is created with this account as its owner.

  serv up     [-f serv.json]
        Bring up everything one file describes: build the app, start a node,
        put the app's code and its static site on the chain, and serve.
        Run it again after a change: only what changed is written.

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
	n := node.New(&chain.Mem{}, appID(*app), chain.Address{}, rt)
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
	n, banner, err := openEVM(ctx, *rpc, *contractHex, *app, rt, stdout)
	if err != nil {
		return err
	}
	return serve(ctx, n, *addr, 2*time.Second, stdout, banner)
}

// openEVM returns a node for app on the EVM chain at rpc, in sync with it.
// An empty contractHex puts a new log contract on the chain.
func openEVM(ctx context.Context, rpc, contractHex, app string, rt *wasm.Runtime, stdout io.Writer) (*node.Node, string, error) {
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return nil, "", errors.New("set SERV_KEY to the private key of the account that pays for writes")
	}
	var contract chain.Address
	if contractHex != "" {
		var err error
		if contract, err = evm.ParseAddress(contractHex); err != nil {
			return nil, "", err
		}
	}
	client, err := evm.Dial(ctx, rpc, key, contract)
	if err != nil {
		return nil, "", err
	}
	if contractHex == "" {
		if contract, err = client.Deploy(ctx); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(stdout, "serv: new log contract at %s; use this address from now on\n", contract)
	}
	id := appID(app)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if owner == (chain.Address{}) {
		if err := client.Create(ctx, id); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(stdout, "serv: app %q created, owner %s\n", app, client.Address())
	}
	n := node.New(client, id, client.Address(), rt)
	if err := n.Sync(ctx); err != nil {
		return nil, "", fmt.Errorf("replaying the log: %w", err)
	}
	banner := fmt.Sprintf("app %q, contract %s, account %s, %d entries replayed", app, contract, client.Address(), n.Status().Applied)
	return n, banner, nil
}

// config is the file serv up reads.
type config struct {
	App    string `json:"app"`
	Listen string `json:"listen"`
	Chain  *struct {
		RPC      string `json:"rpc"`
		Contract string `json:"contract"`
	} `json:"chain"` // absent: a chain held in memory
	Build    []string `json:"build"`     // command that builds the code, run in the file's folder
	BuildEnv []string `json:"build_env"` // extra environment for it
	Code     string   `json:"code"`      // WebAssembly file of the app
	Site     string   `json:"site"`      // folder of the static site
}

func up(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "serv.json", "file that describes the app")
	if err := fs.Parse(args); err != nil {
		return err
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	var cfg config
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields() // a misspelled key must not be skipped in silence
	if err := dec.Decode(&cfg); err != nil {
		return fmt.Errorf("%s: %w", *file, err)
	}
	if cfg.App == "" {
		return fmt.Errorf("%s: \"app\" is required", *file)
	}
	if cfg.Listen == "" {
		cfg.Listen = "127.0.0.1:7378"
	}
	root, err := os.OpenRoot(filepath.Dir(*file)) // code and site cannot point outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only

	if len(cfg.Build) > 0 {
		cmd := exec.CommandContext(ctx, cfg.Build[0], cfg.Build[1:]...)
		cmd.Dir = root.Name()
		cmd.Env = append(os.Environ(), cfg.BuildEnv...)
		cmd.Stdout, cmd.Stderr = stderr, stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("build: %w", err)
		}
	}

	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	var n *node.Node
	var banner string
	follow := time.Duration(0)
	if cfg.Chain == nil {
		n = node.New(&chain.Mem{}, appID(cfg.App), chain.Address{}, rt)
		banner = fmt.Sprintf("app %q, chain in memory (lost on exit)", cfg.App)
	} else {
		if n, banner, err = openEVM(ctx, cfg.Chain.RPC, cfg.Chain.Contract, cfg.App, rt, stdout); err != nil {
			return err
		}
		follow = 2 * time.Second
	}

	if cfg.Code != "" {
		code, err := root.ReadFile(cfg.Code)
		if err != nil {
			return err
		}
		if cur, ok := n.AppHash(); ok && cur == sha256.Sum256(code) {
			fmt.Fprintln(stdout, "serv: code unchanged")
		} else {
			sum, err := n.Deploy(ctx, code)
			if err != nil {
				return err
			}
			fmt.Fprintf(stdout, "serv: code deployed, %d bytes, hash %x\n", len(code), sum)
		}
	}
	if cfg.Site != "" {
		files, err := readSite(root, cfg.Site)
		if err != nil {
			return err
		}
		written, err := n.DeploySite(ctx, files)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: site of %d files, %d entries written\n", len(files), written)
	}
	return serve(ctx, n, cfg.Listen, follow, stdout, banner)
}

// readSite reads every file under dir. Paths use "/" and are relative to dir.
func readSite(root *os.Root, dir string) (map[string]node.File, error) {
	files := make(map[string]node.File)
	err := fs.WalkDir(root.FS(), filepath.ToSlash(filepath.Clean(dir)), func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := root.ReadFile(p)
		if err != nil {
			return err
		}
		ctype := mime.TypeByExtension(path.Ext(p))
		if ctype == "" {
			ctype = http.DetectContentType(data)
		}
		rel := strings.TrimPrefix(strings.TrimPrefix(p, filepath.ToSlash(filepath.Clean(dir))), "/")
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
