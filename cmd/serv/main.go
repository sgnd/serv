// Command serv runs apps and their services on a blockchain.
package main

import (
	"context"
	"crypto/sha256"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/wasm"
)

const version = "0.1.0"

const usage = `serv runs apps and their services on a blockchain.

Usage:
  serv dev    [-addr host:port] [-app name]
        Run one node on a chain held in memory. Everything is lost on exit.

  serv node   -rpc url [-contract 0x...] [-app name] [-addr host:port]
        Run one node on an EVM chain. The account's private key is read from
        the environment variable SERV_KEY. Without -contract a new log
        contract is put on the chain and its address is printed. An app that
        does not exist yet is created with this account as its owner.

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
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return errors.New("set SERV_KEY to the private key of the account that pays for writes")
	}
	var contract chain.Address
	if *contractHex != "" {
		var err error
		if contract, err = evm.ParseAddress(*contractHex); err != nil {
			return err
		}
	}
	client, err := evm.Dial(ctx, *rpc, key, contract)
	if err != nil {
		return err
	}
	if *contractHex == "" {
		if contract, err = client.Deploy(ctx); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: new log contract at %s; pass it as -contract next time\n", contract)
	}
	id := appID(*app)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return err
	}
	if owner == (chain.Address{}) {
		if err := client.Create(ctx, id); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "serv: app %q created, owner %s\n", *app, client.Address())
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	n := node.New(client, id, client.Address(), rt)
	if err := n.Sync(ctx); err != nil {
		return fmt.Errorf("replaying the log: %w", err)
	}
	banner := fmt.Sprintf("app %q, contract %s, account %s, %d entries replayed", *app, contract, client.Address(), n.Status().Applied)
	return serve(ctx, n, *addr, 2*time.Second, stdout, banner)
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
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimRight(*nodeURL, "/")+"/deploy", f)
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
