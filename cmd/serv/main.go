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
	"github.com/sgnd/serv/internal/compose"
	"github.com/sgnd/serv/internal/evm"
	"github.com/sgnd/serv/internal/image"
	"github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/seal"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
	"github.com/sgnd/serv/internal/wasm"
)

const version = "0.22.0"

const usage = `serv runs apps and their services on a blockchain.

Usage:
  serv dev    [-addr host:port] [-app name] [-services host:port]
              [-redis host:port] [-postgres host:port] [-database [container@]host:port]
              [-sql-changes]
        Run one node on a chain held in memory. Everything is lost on exit.
        Visitors use -addr. At -services, a local address only, are the
        services over HTTP: key-value, cache, queue, files, SQL and S3, and
        new code for the app. At -redis and -postgres are the cache and the
        SQL of serv for their clients, and at -database the Postgres the app
        brought itself, on port 5432 of its container: name the container
        when the app has several databases. With -sql-changes the node keeps
        in memory which rows of the SQL database change, for other systems to
        read at /_serv/sql/changes of -services.

  serv node   -rpc url [-contract 0x...] [-rent 0x...] [-app name] [-addr host:port]
              [-services host:port] [-redis host:port] [-postgres host:port]
              [-database [container@]host:port] [-public] [-owner 0x...]
              [-confirmations n] [-from-block n] [-sql-changes]
        Run one node on an EVM chain. The account's private key is read from
        the environment variable SERV_KEY. Without -contract a new log
        contract is put on the chain and its address is printed. An app that
        does not exist yet is created with this account as its owner, and is
        private unless -public is given: see serv key. An app of another
        account is run, and written into, only when -owner names that
        account. -rpc may name several nodes of the chain, separated by
        commas: the first is read from and written to, and all must give
        the same owner and head of the app's log, else the node waits.
        A write counts when its block has -confirmations blocks on top
        (0, the default: at once), for a chain that may take back its
        newest blocks; each write waits for them. -from-block is the block
        of the log contract: older ones are not searched.

  serv host   -rpc url -contract 0x... -apps file [-rent 0x...] [-addr host:port]
              [-confirmations n] [-from-block n]
        Run one node for many apps that are on the chain already: one app on
        a line of the file, its name, and after it the account it belongs to
        when that is not this one ("shop 0x..."). An app of another account
        than the line says is not served; the others are. App shop is served
        at shop.localhost and the port. Change the file, and apps start and
        stop; the others go on. -rpc may name several nodes, and
        -confirmations and -from-block do the same, as for node.

  serv up     [-f serv.yaml | docker-compose.yml]
        Bring up everything one file describes: for each app, build it, start
        a node, put its code and its static site on the chain, and serve.
        The services of a compose file become one app; docker builds them.
        The code of every app is checked first, as every node checks it
        before the first call: what fails is refused with the reason, and
        nothing is written. New code is then tried on a copy of the data of
        the app: when it does not start, or does not answer the path under
        "check", what ran before goes on, and the code is not paid for.
        A program under "migrate" changes the data for the new code, once at
        each deploy: both change together, or nothing does. An app of
        WebAssembly has that step in its code. Every node of the app has to
        know such steps first, for the same reason as for serv rollback.
        Run it again after a change: only what changed is written. An app of
        another account is written into only when the file names it under
        "owner".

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

  serv rent deploy -rpc url -token 0x... -floor n -rate n
  serv rent pay    -rpc url -rent 0x... -contract 0x... -app name -hours n | -months n [-max n]
  serv rent status -rpc url -rent 0x... -contract 0x... -app name
        An app is rented by the hour and paid in advance, in a token of the
        chain (a stablecoin); the people who use the app pay nothing.
        deploy: put a new rent contract on the chain; this account sets the
        rate, never below the floor. pay: buy hours (a month is 30 days) for
        the app of that name in that log contract; it prints the account the
        app belongs to first, so that a wrong name is seen before the money
        moves. Anyone may pay, and what was paid is not paid back.
        Amounts are in the smallest unit of the token. A node started with
        -rent serves an app while its rent is paid and for 3 days of grace,
        and warns in its log 7, 3 and 1 days before the end. Then the app is
        stopped: its data can only be read, at the local addresses of the
        node. 30 days later the node lets go of its copy; paying brings the
        app back from the chain.

  serv key
        Print the public reading key of this computer, and make the key when
        there is none. A private app is sealed on the chain; only its owner
        and the readers the owner names can read it, among them every node
        that runs it. Give this key to the owner of an app to be named. The
        secret part is in a file only you can read, or in SERV_READ_KEY.

  serv deploy [-node url] [-check path] file
  serv deploy -chain name [-f serv.yaml] [-app name] [file]
        Put the code of an app on a chain; every node of the app then runs it.
        file is WebAssembly, a Linux program for RISC-V, a package, or the
        archive of a container image. Code the check of a node refuses is
        refused first, with the reason, and nothing is written. New code is
        tried on a copy of the data of the app, as serv up does. -check names
        a path it has to answer, and needs a node that knows it; with -chain
        the file says it, under "check".
        Without -chain: give it to a running node, at its -services address
        (http://127.0.0.1:7377 without -node), and the node writes it.
        With -chain: write it without a node of your own, with the account of
        SERV_KEY, and end. The name is one under "chains" in serv.yaml, or
        default for the one under "chain"; it needs a "contract" there, which
        serv up and serv node make and print. What the file says of the app
        holds as for serv up: its owner, readers and site. -app names the app
        when the file has several. Without file, the app is built as serv up
        builds it. A deploy that broke off goes on when it is run again.

  serv rollback -rpc url -contract 0x... -app name [-to hash] [-check path]
                [-owner 0x...] [-confirmations n] [-from-block n]
        Bring back the code an app on a chain ran before. Without -to it
        writes nothing: it prints the hash of that code and what it costs to
        bring it back. With -to and that hash it does it: two small entries
        in the log, whatever the size of the code. The code is tried first on
        a copy of the data, as new code is; -check names a path it has to
        answer. The data stays as the newer code left it, and so does the
        site: only the code goes back. One version is kept, the one before.
        Before it is used, every node of the app has to run a serv that knows
        this command. An older one fails every request to the app until the
        next deploy, and after that answers from other data than the other
        nodes, without a word, until a newer serv is started in its place.

  serv manifest [-f serv.yaml] [-app name] [file]
        Print the manifest of the code of an app: its hash, its kind, how it
        starts, and the memory and the services it may use. The same code has
        the same manifest. Of variables it has the names, not the values;
        arguments are printed whole. Give the manifest of a private app only
        to those who may read the app: its hash lets others test a guess of
        a value. With -f or -app, or without file, the code is that of
        serv.yaml; without file its "build" command is run first, as serv up
        runs it.

  serv verify -rpc url -contract 0x... -app name [-confirmations n]
              [-from-block n] file
        Check that file is what an app on a chain runs: its code, the archive
        of its image, or its manifest. It reads the log of the app from the
        chain, needs no SERV_KEY, and writes nothing. It ends with an error
        when the app runs other code. A private app can be checked by those
        who can read it: see serv key. The answer is as good as the nodes of
        the chain that are asked: name several with -rpc, separated by commas,
        and all must agree. It is about the code, not the site or the readers,
        and about the newest block unless -confirmations says otherwise.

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
	case "host":
		return host(ctx, args[1:], stdout, stderr)
	case "up":
		return up(ctx, args[1:], stdout, stderr)
	case "run":
		return runMachine(args[1:], stdout, stderr)
	case "court":
		return courtCommand(ctx, args[1:], stdout, stderr)
	case "rent":
		return rentCommand(ctx, args[1:], stdout, stderr)
	case "key":
		return keyCommand(args[1:], stdout, stderr)
	case "deploy":
		return deploy(ctx, args[1:], stdout, stderr)
	case "rollback":
		return rollback(ctx, args[1:], stdout, stderr)
	case "manifest":
		return manifestCommand(ctx, args[1:], stdout, stderr)
	case "verify":
		return verify(ctx, args[1:], stdout, stderr)
	default:
		return fmt.Errorf("unknown command %q; run 'serv help'", args[0])
	}
}

// keptChanges is how many bytes of what changes in the SQL database of an app a
// node keeps, when it is asked to.
const keptChanges = 4 << 20

const sqlChangesHelp = "keep in memory which rows of the SQL database change, for /_serv/sql/changes at the address of -services; each write to the database is then carried out twice"

var errNoServices = errors.New("-sql-changes needs -services, the address where the changes are read")

func changesFor(keep bool) int {
	if keep {
		return keptChanges
	}
	return 0
}

// followEvery is how often a node asks the chain for what is new.
const followEvery = 2 * time.Second

func appID(name string) chain.AppID { return chain.AppID(sha256.Sum256([]byte(name))) }

func dev(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv dev", flag.ContinueOnError)
	fs.SetOutput(stderr)
	addr := fs.String("addr", "127.0.0.1:7378", "address to listen on")
	redis := fs.String("redis", "", "local address for Redis clients, such as 127.0.0.1:6379; empty: none")
	postgres := fs.String("postgres", "", "local address for Postgres clients, such as 127.0.0.1:5432; empty: none")
	database := fs.String("database", "", "local address for Postgres clients of the database the app brought itself, such as 127.0.0.1:5433, or db@127.0.0.1:5433 for the one in the container db; empty: none")
	services := fs.String("services", "127.0.0.1:7377", "local address of the services of the app over HTTP; empty: none")
	app := fs.String("app", "dev", "app name")
	changes := fs.Bool("sql-changes", false, sqlChangesHelp)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *changes && *services == "" {
		return errNoServices
	}
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	n := newNode(&chain.Mem{}, appID(*app), chain.Address{}, runner(rt))
	n.KeepChanges(changesFor(*changes))
	return listenAndServe(ctx, n, addresses{*addr, *services, *redis, *postgres, []string{*database}}, 0, stdout, fmt.Sprintf("app %q, chain in memory (lost on exit)", *app))
}

func runNode(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv node", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", rpcHelp)
	contractHex := fs.String("contract", "", "address of the log contract; empty puts a new one on the chain")
	app := fs.String("app", "app", "app name")
	addr := fs.String("addr", "127.0.0.1:7378", "address to listen on")
	redis := fs.String("redis", "", "local address for Redis clients, such as 127.0.0.1:6379; empty: none")
	postgres := fs.String("postgres", "", "local address for Postgres clients, such as 127.0.0.1:5432; empty: none")
	database := fs.String("database", "", "local address for Postgres clients of the database the app brought itself, such as 127.0.0.1:5433, or db@127.0.0.1:5433 for the one in the container db; empty: none")
	services := fs.String("services", "", "local address of the services of the app over HTTP, such as 127.0.0.1:7377; empty: none")
	rent := fs.String("rent", "", "address of the rent contract; empty: the node asks no rent")
	public := fs.Bool("public", false, "everybody can read the app on the chain; else a new app is private")
	ownerHex := fs.String("owner", "", "the account the app belongs to, when it is not this one; empty: this one")
	changes := fs.Bool("sql-changes", false, sqlChangesHelp)
	reading := readingFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rpc == "" {
		return errors.New("-rpc is required")
	}
	if *changes && *services == "" {
		return errNoServices
	}
	owner, err := ownerFrom(*ownerHex)
	if err != nil {
		return fmt.Errorf("-owner: %w", err)
	}
	l, err := listen(addresses{*addr, *services, *redis, *postgres, []string{*database}})
	if err != nil {
		return err
	}
	defer l.close() // again when it was served: that does nothing
	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here
	want := privacy{public: *public, keep: true}
	client, err := dialReady(ctx, *rpc, *contractHex, *reading, func(client *evm.Client) error {
		return ready(ctx, client, *rent, runner(rt), stdout, parcel{name: *app, owner: owner, want: want})
	}, stdout)
	if err != nil {
		return err
	}
	n, banner, err := nodeFor(ctx, client, *app, *rent, runner(rt), want, owner, *changes, stdout)
	if err != nil {
		return err
	}
	return serve(ctx, n, l, followEvery, stdout, banner)
}

// host serves every app of a list, and follows the list: an app that is
// added starts, one that is taken out stops.
func host(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv host", flag.ContinueOnError)
	fs.SetOutput(stderr)
	rpc := fs.String("rpc", "", rpcHelp)
	contractHex := fs.String("contract", "", "address of the log contract")
	list := fs.String("apps", "", "file with one app on a line: its name, and the account it belongs to when that is not this one; it is read again when it changes")
	addr := fs.String("addr", "127.0.0.1:7378", "address to listen on; app shop is at shop.localhost and that port")
	rent := fs.String("rent", "", "address of the rent contract; empty: the node asks no rent")
	reading := readingFlags(fs)
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *rpc == "" || *contractHex == "" || *list == "" {
		return errors.New("-rpc, -contract and -apps are required")
	}
	text, err := os.ReadFile(*list)
	if err != nil {
		return err
	}
	client, err := dialEVM(ctx, *rpc, *contractHex, *reading, stdout)
	if err != nil {
		return err
	}
	apps, err := readApps(string(text), client.Address())
	if err != nil {
		return fmt.Errorf("%s: %w", *list, err)
	}
	ln, err := net.Listen("tcp", *addr)
	if err != nil {
		return fmt.Errorf("listening on %s: %w", *addr, err)
	}
	h := &node.Host{Follow: followEvery, Open: func(ctx context.Context, app node.App) (*node.Node, func(), error) {
		return openHosted(ctx, client, app, *rent, wasm.New)
	}}
	fmt.Fprintf(stdout, "serv: http://<app>.localhost:%d, %d apps of %s, account %s\n", ln.Addr().(*net.TCPAddr).Port, len(apps), *list, client.Address())
	return serveList(ctx, h, ln, *list, string(text), apps, client.Address())
}

// stopTime is how long requests have to end when the node stops, and then
// the apps.
var stopTime = 5 * time.Second

// serveList serves apps, what the file list says in text, on ln until ctx
// ends, and the others it says later. me is the account of the node.
func serveList(ctx context.Context, h *node.Host, ln net.Listener, list, text string, apps []node.App, me chain.Address) error {
	srv := webServer(h)
	// Requests in work may still end well after ctx did: see below.
	running, stopAll := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAll()
	h.Set(running, apps)
	stopped := func() error {
		h.Set(running, nil)
		wait, cancel := context.WithTimeout(context.Background(), stopTime)
		defer cancel()
		return h.Wait(wait)
	}
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	tick := time.NewTicker(h.Follow)
	defer tick.Stop()
	// A list counts once it was read twice: it may be read while it is written.
	last := text
	taken := last
	for {
		select {
		case err := <-failed:
			return errors.Join(err, stopped())
		case <-ctx.Done():
			shutdown, cancel := context.WithTimeout(context.Background(), stopTime)
			defer cancel()
			if srv.Shutdown(shutdown) != nil { // somebody is slow: they had their time
				_ = srv.Close()
			}
			<-failed // http.ErrServerClosed
			return stopped()
		case <-tick.C:
		}
		now, err := os.ReadFile(list)
		if err != nil {
			slog.Error("the list of apps cannot be read; what runs goes on", "err", err)
			continue
		}
		again := string(now) == last
		last = string(now)
		if !again || last == taken {
			continue
		}
		taken = last
		if apps, err := readApps(last, me); err != nil {
			slog.Error("the list of apps is wrong; what runs goes on", "file", list, "err", err)
		} else {
			h.Set(running, apps)
		}
	}
}

// readApps reads the list of serv host: on each line the name of an app, and
// after it the account it belongs to when that is not this one. The account
// of the node, me, on a line says what no account says: they are one owner. An
// empty line and one that begins with # say nothing.
func readApps(text string, me chain.Address) ([]node.App, error) {
	var apps []node.App
	for i, line := range strings.Split(text, "\n") {
		words := strings.Fields(line)
		if len(words) == 0 || words[0][0] == '#' {
			continue
		}
		name := words[0]
		if len(name) > 63 || name[0] == '-' || strings.Trim(name, "abcdefghijklmnopqrstuvwxyz0123456789-") != "" {
			return nil, fmt.Errorf("line %d: %q cannot be part of an address: lower-case letters, digits and hyphens can", i+1, name)
		}
		if len(words) > 2 {
			return nil, fmt.Errorf("line %d: a line holds the name of an app, and after it the account it belongs to when that is not this one, not %q", i+1, strings.TrimSpace(line))
		}
		app := node.App{Name: name}
		if len(words) == 2 {
			var err error
			if app.Owner, err = ownerFrom(words[1]); err != nil {
				return nil, fmt.Errorf("line %d: owner: %w", i+1, err)
			}
			if app.Owner == me {
				app.Owner = chain.Address{}
			}
		}
		if j := slices.IndexFunc(apps, func(a node.App) bool { return a.Name == name }); j >= 0 {
			if apps[j] != app {
				return nil, fmt.Errorf("line %d: app %q is in the list already, with another owner", i+1, name)
			}
			continue
		}
		apps = append(apps, app)
	}
	return apps, nil
}

// openHosted opens an app that is on the chain already, of the account its
// line in the list names, or of this account when it names none. It has a
// runtime of its own, made by newRuntime, so that stopping it frees what its
// code took.
func openHosted(ctx context.Context, client *evm.Client, app node.App, rent string, newRuntime func(context.Context) (*wasm.Runtime, error)) (*node.Node, func(), error) {
	owner, err := client.Owner(ctx, appID(app.Name))
	if err != nil {
		return nil, nil, err
	}
	if owner == (chain.Address{}) {
		return nil, nil, errors.New("nobody created this app on the chain yet")
	}
	must := app.Owner
	if must == (chain.Address{}) {
		must = client.Address()
	}
	// Before the runtime: an app that is refused is tried again and again.
	if err := belongs(app.Name, owner, client.Address(), must); err != nil {
		return nil, nil, err
	}
	client.Forget(appID(app.Name))
	rt, err := newRuntime(context.Background())
	if err != nil {
		return nil, nil, err
	}
	free := func() { _ = rt.Close(context.Background()) } // nothing to do about it
	n, _, err := openApp(ctx, client, app.Name, runner(rt), nil, must, false, io.Discard)
	if err == nil && rent != "" {
		err = askRent(ctx, n, client, rent, app.Name, io.Discard)
	}
	if err != nil {
		free()
		return nil, nil, err
	}
	return n, free, nil
}

// rpcHelp is the help of the flag -rpc of the commands that run a node.
const rpcHelp = "JSON-RPC address of an EVM node; several, separated by commas, must agree on who owns an app and on its log"

// readingFlags are the flags of the commands that run a node for how it reads
// the chain.
func readingFlags(fs *flag.FlagSet) *evm.Reading {
	r := &evm.Reading{}
	fs.Uint64Var(&r.Confirmations, "confirmations", 0, "blocks on top of a block before what is in it counts; each write waits for them")
	fs.Uint64Var(&r.FromBlock, "from-block", 0, "block the log contract was put in: older ones are not searched")
	return r
}

// dialEVM connects to the EVM chain at rpc with the account of SERV_KEY.
// An empty contractHex puts a new log contract on the chain. rpc may name
// several nodes of the chain, separated by commas: the first is read from
// and written to, and all must agree on who owns an app and on its log
// (see evm.Client.Agree). reading says how it reads the chain.
func dialEVM(ctx context.Context, rpc, contractHex string, reading evm.Reading, stdout io.Writer) (*evm.Client, error) {
	return dialReady(ctx, rpc, contractHex, reading, func(*evm.Client) error { return nil }, stdout)
}

// dialReady is dialEVM for who has more to check before anything is paid: an
// error of check ends it before a new log contract is put on the chain. The
// client check is given has no contract then.
func dialReady(ctx context.Context, rpc, contractHex string, reading evm.Reading, check func(*evm.Client) error, stdout io.Writer) (*evm.Client, error) {
	key := os.Getenv("SERV_KEY")
	if key == "" {
		return nil, errors.New("set SERV_KEY to the private key of the account that pays for writes")
	}
	client, err := dial(ctx, rpc, key, contractHex, reading)
	if err != nil {
		return nil, err
	}
	if err := check(client); err != nil {
		return nil, err
	}
	if contractHex == "" {
		contract, err := client.Deploy(ctx)
		if err != nil {
			return nil, err
		}
		fmt.Fprintf(stdout, "serv: new log contract at %s, in block %d; use this address from now on\n", contract, client.FromBlock())
	}
	return client, nil
}

// dial connects with the key of the account given, and sends nothing. Without
// a key the client only reads. Without contractHex it has no log contract yet.
func dial(ctx context.Context, rpc, key, contractHex string, reading evm.Reading) (*evm.Client, error) {
	urls := strings.Split(rpc, ",")
	for i, url := range urls {
		if urls[i] = strings.TrimSpace(url); urls[i] == "" {
			return nil, errors.New("the addresses of the chain are separated by commas, and none is empty")
		}
	}
	var contract chain.Address
	if contractHex != "" {
		var err error
		if contract, err = evm.ParseAddress(contractHex); err != nil {
			return nil, err
		}
	}
	client, err := evm.Dial(ctx, urls[0], key, contract)
	if err != nil {
		return nil, err
	}
	client.SetReading(reading)
	if contractHex != "" {
		if err := client.CheckFromBlock(ctx); err != nil {
			return nil, err
		}
	}
	if err := client.Agree(ctx, urls[1:]...); err != nil {
		return nil, err
	}
	if contractHex == "" && len(urls) > 1 { // with one, the first question about an app finds it
		if err := client.Near(ctx); err != nil {
			return nil, err
		}
	}
	return client, nil
}

// ready checks of all the apps, before the first of them is paid for, what
// only the chain and this computer can tell: that each belongs to the account
// it has to, that its rent can be read, and that there is a reading key. Then
// it tries the code of those that do not exist yet, with no data; that of the
// others is tried on their data before it is written, see node.Deploy. A
// client that has no log contract yet will get a new one, with no app in it.
func ready(ctx context.Context, client *evm.Client, rent string, rt state.Runner, stdout io.Writer, apps ...parcel) error {
	var fresh []parcel
	for _, p := range apps {
		var owner chain.Address
		var err error
		if client.Contract() != (chain.Address{}) {
			if owner, err = client.Owner(ctx, appID(p.name)); err != nil {
				return err
			}
		}
		must := p.owner
		if must == (chain.Address{}) {
			must = client.Address()
		}
		if err := belongs(p.name, owner, client.Address(), must); err != nil {
			return err
		}
		if rent != "" {
			if err := checkRent(ctx, client, rent, p.name); err != nil {
				return err
			}
		}
		if _, err := readingKey(!p.want.public, stdout); err != nil {
			return err
		}
		if owner == (chain.Address{}) && p.code != nil {
			fresh = append(fresh, p)
		}
	}
	for _, p := range fresh {
		if err := newNode(&chain.Mem{}, appID(p.name), chain.Address{}, rt).Try(ctx, p.code, p.check); err != nil {
			return fmt.Errorf("%s: %w", p.name, err)
		}
	}
	return nil
}

// runner runs the code of an app: a Linux program in serv's own machine,
// anything else as WebAssembly.
func runner(rt *wasm.Runtime) state.Runner {
	return cgi.Either{Program: &cgi.Runner{}, Other: rt}
}

// openApp returns a node for app on the client's chain, in sync with it. An
// app nobody created yet is created with the client's account as its owner.
// want says who may read an app of this account; nil takes it as it is.
// must is the account the app has to belong to. changes is whether the node
// keeps what changes in the SQL database: see node.KeepChanges.
func openApp(ctx context.Context, client *evm.Client, app string, rt state.Runner, want *privacy, must chain.Address, changes bool, stdout io.Writer) (*node.Node, string, error) {
	id := appID(app)
	owner, err := client.Owner(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if err := belongs(app, owner, client.Address(), must); err != nil {
		return nil, "", err
	}
	key, err := readingKey(want != nil && !want.public, stdout) // before the app is created: it may fail
	if err != nil {
		return nil, "", err
	}
	if owner == (chain.Address{}) {
		if err := client.CreateApp(ctx, id); err != nil {
			return nil, "", err
		}
		fmt.Fprintf(stdout, "serv: app %q created, owner %s\n", app, client.Address())
		owner = client.Address()
	}
	n := newNode(client, id, client.Address(), rt)
	n.KeepChanges(changesFor(changes))
	n.Read(owner, key)
	if err := replay(ctx, n, client, app, owner); err != nil {
		return nil, "", err
	}
	if want != nil {
		if err := settle(ctx, n, app, owner, client.Address(), key, *want, stdout); err != nil {
			return nil, "", err
		}
	}
	banner := fmt.Sprintf("app %q, contract %s, account %s, %d entries replayed", app, client.Contract(), client.Address(), n.Status().Applied)
	return n, banner, nil
}

// replay has n read the log of app to its end, for the first time.
func replay(ctx context.Context, n *node.Node, client *evm.Client, app string, owner chain.Address) error {
	err := n.Sync(ctx)
	if err == nil {
		return nil
	}
	if errors.Is(err, seal.ErrNoKey) {
		err = fmt.Errorf("%w; its owner %s can name you: give them what serv key prints", err, owner)
	}
	if from := client.FromBlock(); errors.Is(err, node.ErrBehind) && from > 0 && n.Status().Applied == 0 {
		err = fmt.Errorf("%w; from_block (-from-block) is %d, and the first entry may be in an older block: give the block the log contract was put in, or leave it out", err, from)
	}
	return fmt.Errorf("replaying the log of %q: %w", app, err)
}

// config is the file serv up reads, and serv deploy.
type config struct {
	Chain  *chainConfig            `yaml:"chain"`  // absent: a chain held in memory
	Chains map[string]*chainConfig `yaml:"chains"` // others, by the name serv deploy -chain takes; none is "default"
	Apps   map[string]appConfig    `yaml:"apps"`
}

type chainConfig struct {
	RPC      string `yaml:"rpc"`
	Contract string `yaml:"contract"`
	Rent     string `yaml:"rent"` // address of the rent contract; absent: the nodes ask no rent
	// How the chain is read: see evm.Reading.
	Confirmations uint64 `yaml:"confirmations"`
	FromBlock     uint64 `yaml:"from_block"`
}

func (c *chainConfig) reading() evm.Reading {
	return evm.Reading{Confirmations: c.Confirmations, FromBlock: c.FromBlock}
}

type appConfig struct {
	Listen   string   `yaml:"listen"`
	Services string   `yaml:"services"`    // local address of the services over HTTP; absent: none
	Changes  bool     `yaml:"sql_changes"` // keep what changes in the SQL database, for that address
	Redis    string   `yaml:"redis"`       // local address for Redis clients; absent: none
	Postgres string   `yaml:"postgres"`    // local address for Postgres clients; absent: none
	Database string   `yaml:"database"`    // the same for the app's own Postgres, after "container@" when it has several; absent: none
	Build    []string `yaml:"build"`       // command that builds the code, run in the file's folder
	BuildEnv []string `yaml:"build_env"`   // extra environment for it
	Code     string   `yaml:"code"`        // the app: a WebAssembly file, a Linux program, or a package of one
	Files    string   `yaml:"files"`       // folder of files a Linux program finds when it runs; packed with the code
	Site     string   `yaml:"site"`        // folder of the static site
	Public   bool     `yaml:"public"`      // everybody can read it on the chain; absent: it is private
	Readers  []string `yaml:"readers"`     // who else can read it: public reading keys (serv key), or files with one
	Owner    string   `yaml:"owner"`       // the account the app belongs to, when it is not this one
	Migrate  []string `yaml:"migrate"`     // program and arguments that change the data for new code, once at each deploy
	Check    string   `yaml:"check"`       // a path new code has to answer, on a copy of the data, before it becomes the app
}

func up(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serv up", flag.ContinueOnError)
	fs.SetOutput(stderr)
	file := fs.String("f", "", "file that describes the apps: serv.yaml or a compose file; empty: the one that is here")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *file == "" {
		var err error
		if *file, err = upFile(); err != nil {
			return err
		}
	}
	raw, err := os.ReadFile(*file)
	if err != nil {
		return err
	}
	if compose.Is(raw) {
		return upCompose(ctx, *file, raw, stdout, stderr)
	}
	cfg, err := parseConfig(*file, raw)
	if err != nil {
		return err
	}
	listens := make(map[string]string)
	for name, app := range cfg.Apps {
		if _, err := ownerFrom(app.Owner); err != nil { // before anything is built
			return fmt.Errorf("%s: app %q: owner: %w", *file, name, err)
		}
		if app.Changes && app.Services == "" {
			return fmt.Errorf("%s: app %q: \"sql_changes\" needs \"services\", the address where the changes are read", *file, name)
		}
		if app.Listen == "" {
			return fmt.Errorf("%s: app %q has no \"listen\"", *file, name)
		}
		if other, taken := listens[app.Listen]; taken {
			return fmt.Errorf("%s: apps %q and %q listen on the same address", *file, other, name)
		}
		listens[app.Listen] = name
		for _, addr := range []string{app.Services, app.Redis, app.Postgres, app.Database[strings.Index(app.Database, "@")+1:]} {
			if addr == "" {
				continue
			}
			if other, taken := listens[addr]; taken {
				return fmt.Errorf("%s: apps %q and %q listen on the same address", *file, other, name)
			}
			listens[addr] = name
		}
		if _, _, err := databaseAt(app.Database); err != nil {
			return fmt.Errorf("%s: app %q: %w", *file, name, err)
		}
	}
	root, err := os.OpenRoot(filepath.Dir(*file)) // code and site cannot point outside the file's folder
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // read only

	// The code of every app is built and checked before anything is sent to
	// the chain: code that no node can run would be there for good.
	codes := make(map[string][]byte)
	for _, name := range slices.Sorted(maps.Keys(cfg.Apps)) {
		if codes[name], err = buildCode(ctx, root, name, cfg.Apps[name], stdout, stderr); err != nil {
			return err
		}
	}
	parcels := make(map[string]parcel)
	for _, name := range slices.Sorted(maps.Keys(cfg.Apps)) { // after every build: it may make a site
		if parcels[name], err = prepare(root, name, cfg.Apps[name], codes[name]); err != nil {
			return fmt.Errorf("%s: %w", *file, err)
		}
	}
	if cfg.Chain != nil {
		if _, err := rentFrom(cfg.Chain.Rent); err != nil {
			return fmt.Errorf("%s: %w", *file, err)
		}
	}

	rt, err := wasm.New(ctx)
	if err != nil {
		return err
	}
	defer rt.Close(context.Background()) //nolint:errcheck // the process ends here

	listening := make(map[string]*listeners)
	for _, name := range slices.Sorted(maps.Keys(cfg.Apps)) {
		app := cfg.Apps[name]
		l, err := listen(addresses{app.Listen, app.Services, app.Redis, app.Postgres, []string{app.Database}})
		if err != nil {
			return fmt.Errorf("%s: %w", name, err)
		}
		defer l.close() // again when it was served: that does nothing
		listening[name] = l
	}

	var client *evm.Client // one account for all apps, so their transactions queue behind each other
	rent, follow := "", time.Duration(0)
	if cfg.Chain != nil {
		rent = cfg.Chain.Rent
		if client, err = dialReady(ctx, cfg.Chain.RPC, cfg.Chain.Contract, cfg.Chain.reading(), func(client *evm.Client) error {
			all := make([]parcel, 0, len(parcels))
			for _, name := range slices.Sorted(maps.Keys(parcels)) {
				all = append(all, parcels[name])
			}
			return ready(ctx, client, rent, runner(rt), stdout, all...)
		}, stdout); err != nil {
			return err
		}
		follow = followEvery
	}

	type running struct {
		n      *node.Node
		at     *listeners
		banner string
	}
	var nodes []running
	for _, name := range slices.Sorted(maps.Keys(cfg.Apps)) {
		n, banner, err := putApp(ctx, client, runner(rt), parcels[name], rent, stdout)
		if err != nil {
			return err
		}
		nodes = append(nodes, running{n, listening[name], banner})
	}

	// Serve every app; the first one that fails stops the others.
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make([]error, len(nodes))
	var wg sync.WaitGroup
	for i, r := range nodes {
		wg.Go(func() {
			errs[i] = serve(ctx, r.n, r.at, follow, stdout, r.banner)
			cancel()
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

// parseConfig reads the text raw of the file that describes the apps.
func parseConfig(file string, raw []byte) (config, error) {
	var cfg config
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true) // a misspelled key must not be skipped in silence
	if err := dec.Decode(&cfg); err != nil {
		return config{}, fmt.Errorf("%s: %w", file, err)
	}
	if len(cfg.Apps) == 0 {
		return config{}, fmt.Errorf("%s: no apps", file)
	}
	return cfg, nil
}

// buildCode runs the build of an app and gives its code, checked and as it
// goes to the chain; nil for an app that has none.
func buildCode(ctx context.Context, root *os.Root, name string, app appConfig, stdout, stderr io.Writer) ([]byte, error) {
	if len(app.Build) > 0 {
		cmd := exec.CommandContext(ctx, app.Build[0], app.Build[1:]...)
		cmd.Dir = root.Name()
		cmd.Env = append(withoutKey(), app.BuildEnv...)
		cmd.Stdout, cmd.Stderr = stderr, stderr
		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("building %q: %w", name, err)
		}
	}
	if app.Code == "" {
		return nil, nil
	}
	code, err := root.ReadFile(app.Code)
	if err != nil {
		return nil, err
	}
	return packCode(ctx, root, name, app, code, stdout)
}

// parcel is what a chain gets of an app of serv.yaml, read and checked.
type parcel struct {
	name  string
	owner chain.Address // nobody: this account
	want  privacy
	code  []byte               // nil: the app has none
	site  map[string]node.File // nil: the app has none
	check string               // the path the code has to answer first; empty: none
	// changes is whether its node keeps what changes in the SQL database.
	changes bool
}

// prepare reads and checks what is written of an app beside its code: all of
// it before anything is sent, since what is on the chain stays there.
func prepare(root *os.Root, name string, app appConfig, code []byte) (parcel, error) {
	p := parcel{name: name, code: code, check: app.Check, changes: app.Changes}
	var err error
	if err := node.CheckPath(app.Check); err != nil {
		return p, fmt.Errorf("app %q: check: %w", name, err)
	}
	if app.Check != "" && code == nil {
		return p, fmt.Errorf("app %q: check: the app has no \"code\" that could answer; the site is not looked at", name)
	}
	if p.owner, err = ownerFrom(app.Owner); err != nil {
		return p, fmt.Errorf("app %q: owner: %w", name, err)
	}
	if p.want, err = privacyFrom(name, app.Public, app.Readers, root.ReadFile); err != nil {
		return p, err
	}
	if app.Site != "" {
		if p.site, err = readSite(root, app.Site); err == nil {
			err = node.CheckSite(p.site)
		}
		if err != nil {
			return p, fmt.Errorf("%s: site: %w", name, err)
		}
	}
	return p, nil
}

// putApp returns a node for the app as nodeFor does, after it wrote what the
// chain does not have yet of its code and its site.
func putApp(ctx context.Context, client *evm.Client, rt state.Runner, p parcel, rent string, stdout io.Writer) (*node.Node, string, error) {
	n, banner, err := nodeFor(ctx, client, p.name, rent, rt, p.want, p.owner, p.changes, stdout)
	if err != nil {
		return nil, "", err
	}
	if p.code != nil {
		if err := deployCode(ctx, n, p.name, p.code, p.check, stdout); err != nil {
			return nil, "", err
		}
	}
	if p.site != nil {
		written, err := n.DeploySite(ctx, p.site)
		if err != nil {
			return nil, "", fmt.Errorf("%s: %w", p.name, err)
		}
		fmt.Fprintf(stdout, "serv: %s: site of %d files, %d entries written\n", p.name, len(p.site), written)
	}
	return n, banner, nil
}

// nodeFor returns a node for the app: on the client's chain, where it goes by
// the rent when rent names the contract for that; without a client on a chain
// in memory. It writes into an app of another account only when owner
// names that account. changes is as for openApp.
func nodeFor(ctx context.Context, client *evm.Client, app, rent string, rt state.Runner, want privacy, owner chain.Address, changes bool, stdout io.Writer) (*node.Node, string, error) {
	if client == nil {
		n := newNode(&chain.Mem{}, appID(app), chain.Address{}, rt)
		n.KeepChanges(changesFor(changes))
		return n, fmt.Sprintf("app %q, chain in memory (lost on exit)", app), nil
	}
	if owner == (chain.Address{}) {
		owner = client.Address()
	}
	if rent != "" { // before the app is created
		if err := checkRent(ctx, client, rent, app); err != nil {
			return nil, "", err
		}
	}
	n, banner, err := openApp(ctx, client, app, rt, &want, owner, changes, stdout)
	if err == nil && rent != "" {
		err = askRent(ctx, n, client, rent, app, stdout)
	}
	return n, banner, err
}

// packCode makes a package of code when it is a container image, or a program
// with files, and checks it. code is what the file app.Code holds.
func packCode(ctx context.Context, root *os.Root, name string, app appConfig, code []byte, stdout io.Writer) ([]byte, error) {
	var err error
	fromImage := image.Is(code)
	if fromImage {
		size := len(code)
		if code, err = image.Pack(ctx, code, sqldb.Engine{}, stdout, app.Migrate...); err != nil {
			return nil, fmt.Errorf("%s: %s: %w", name, app.Code, err)
		}
		fmt.Fprintf(stdout, "serv: %s: container image of %d bytes made a package of %d\n", name, size, len(code))
	}
	program := bytes.HasPrefix(code, []byte("\x7fELF"))
	if len(app.Migrate) > 0 && !fromImage && !program {
		return nil, fmt.Errorf("%s: migrate: goes with a container image, or with code that is one Linux program; %q is something else (a package says it in its own file %s, and an app of WebAssembly exports its own, with the SDK: serv.Migrate)", name, app.Code, cgi.StartName)
	}
	if app.Files != "" && !program {
		return nil, fmt.Errorf("%s: files: goes with code that is one Linux program; %q is something else (a package brings its own files)", name, app.Code)
	}
	if program && (app.Files != "" || len(app.Migrate) > 0) {
		var files map[string]node.File
		if app.Files != "" {
			if files, err = readSite(root, app.Files); err != nil {
				return nil, err
			}
		}
		packed := make(map[string][]byte, len(files))
		for file, f := range files {
			packed[file] = f.Data
		}
		if len(app.Migrate) > 0 {
			packed[cgi.StartName] = cgi.StartFile(cgi.Start{Args: []string{"/" + cgi.ProgramName}, Migrate: app.Migrate})
		}
		if code, err = cgi.Pack(code, packed); err != nil {
			return nil, fmt.Errorf("%s: %w", name, err)
		}
		fmt.Fprintf(stdout, "serv: %s: %d files packed with the code (names that begin with a point are left out)\n", name, len(files))
	}
	if err := checkCode(code); err != nil {
		return nil, fmt.Errorf("%s: %s: %w", name, app.Code, err)
	}
	return code, nil
}

// newNode is a node of app that deploys only code checkCode takes, by every
// way it is given code: serv up, serv deploy and its own services.
func newNode(c chain.Chain, app chain.AppID, sender chain.Address, rt state.Runner) *node.Node {
	n := node.New(c, app, sender, rt)
	n.SetCheck(checkCode)
	return n
}

// checkCode says why no node runs code, before it is written to the chain,
// where it would stay. A Linux program or a package is loaded as serv's
// machine loads it when the app starts; anything else is taken as
// WebAssembly, as every node takes a module before its first call:
// rewritten, compiled and made an instance of. The chain gets the code as it
// is given: each node makes the same rewrite of it.
func checkCode(code []byte) error {
	if len(code) > state.MaxApp {
		return fmt.Errorf("app code of %d bytes: an app has at most %d", len(code), state.MaxApp)
	}
	if cgi.IsProgram(code) {
		return cgi.Check(code)
	}
	return wasm.Check(code)
}

// deployCode puts code on the chain unless it is there. Before that the code
// has to start, and to answer a request for the path check when there is one.
func deployCode(ctx context.Context, n *node.Node, app string, code []byte, check string, stdout io.Writer) error {
	if cur, ok := n.AppHash(); ok && cur == sha256.Sum256(code) {
		fmt.Fprintf(stdout, "serv: %s: code unchanged\n", app)
		return nil
	}
	sum, err := n.DeployIf(ctx, code, check)
	if err != nil {
		return fmt.Errorf("%s: %w", app, err)
	}
	fmt.Fprintf(stdout, "serv: %s: code deployed, %d bytes, hash %x\n", app, len(code), sum)
	return nil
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

// addresses are what a node listens on; an empty one is not listened on.
type addresses struct {
	web string // for visitors of the app

	services, redis, postgres string // for who may do everything: local ones only

	databases []string // the same, for the Postgres of a container: its name and "@" may come first
}

// local is an address for who may do everything with the app. Nobody is asked
// for a password there, everything of the app can be read, and every write
// spends the node's money: this computer only.
type local struct {
	name, addr string
	serve      func(*node.Node, context.Context, net.Listener) error
	ln         net.Listener
}

// listeners are the addresses of a node, taken.
type listeners struct {
	web    net.Listener
	locals []*local
}

func (l *listeners) close() {
	_ = l.web.Close()
	for _, o := range l.locals {
		_ = o.ln.Close()
	}
}

// listen takes the addresses. serv up does so before it writes anything: a
// port that is taken is no reason to pay for a deploy nobody can reach.
func listen(at addresses) (*listeners, error) {
	for _, d := range at.databases {
		if _, _, err := databaseAt(d); err != nil {
			return nil, err
		}
	}
	web, err := net.Listen("tcp", at.web)
	if err != nil {
		return nil, fmt.Errorf("listening on %s: %w", at.web, err)
	}
	locals := []*local{
		{name: "http", addr: at.services, serve: func(n *node.Node, ctx context.Context, ln net.Listener) error {
			return serveHTTP(ctx, n.Services(), ln)
		}},
		{name: "redis", addr: at.redis, serve: (*node.Node).ServeRedis},
		{name: "postgres", addr: at.postgres, serve: (*node.Node).ServePostgres},
	}
	for _, d := range at.databases {
		container, addr, _ := databaseAt(d) // it was read before
		locals = append(locals, &local{name: "database", addr: addr, serve: func(n *node.Node, ctx context.Context, ln net.Listener) error {
			return n.ServeDatabase(ctx, ln, container)
		}})
	}
	l := &listeners{web: web}
	for _, o := range locals {
		if o.addr == "" {
			continue
		}
		host, _, err := net.SplitHostPort(o.addr)
		if ip := net.ParseIP(host); err != nil || ip == nil || !ip.IsLoopback() {
			l.close()
			return nil, fmt.Errorf("the address for %s clients of the services must be a local one such as 127.0.0.1:6379, not %q", o.name, o.addr)
		}
		if o.ln, err = net.Listen("tcp", o.addr); err != nil {
			l.close()
			return nil, fmt.Errorf("listening on %s: %w", o.addr, err)
		}
		l.locals = append(l.locals, o)
	}
	return l, nil
}

// databaseAt reads -database, or "database" of a file: the container of the
// database, when one is named before "@", and the address for its clients.
// Both are empty for one that is empty. A container without an address is
// refused: nobody would listen, and nothing would say so.
func databaseAt(text string) (container, addr string, err error) {
	container, addr, named := strings.Cut(text, "@")
	if !named {
		return "", text, nil
	}
	if addr == "" {
		return "", "", fmt.Errorf("the database %q names a container and no address for its clients: write %s127.0.0.1:5433, or another port", text, text)
	}
	return container, addr, nil
}

// listenAndServe is serve for a node that has nothing to write first.
func listenAndServe(ctx context.Context, n *node.Node, at addresses, follow time.Duration, stdout io.Writer, banner string) error {
	l, err := listen(at)
	if err != nil {
		return err
	}
	return serve(ctx, n, l, follow, stdout, banner)
}

// serve runs the node until ctx ends, and closes l. With follow above zero it
// also reads new entries from the chain at that interval, so writes of other
// nodes show up here.
func serve(ctx context.Context, n *node.Node, l *listeners, follow time.Duration, stdout io.Writer, banner string) error {
	ctx, stop := context.WithCancel(ctx)
	defer stop()
	for _, o := range l.locals {
		banner += ", services at " + o.name + "://" + o.ln.Addr().String()
	}
	fmt.Fprintf(stdout, "serv: http://%s, %s\n", l.web.Addr(), banner)

	var wg sync.WaitGroup
	for _, o := range l.locals {
		wg.Go(func() {
			if err := o.serve(n, ctx, o.ln); err != nil {
				slog.Error("serving clients failed", "protocol", o.name, "err", err)
			}
		})
	}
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
	err := serveHTTP(ctx, n.Handler(), l.web)
	stop() // also when the web server failed: what else runs here ends with it
	wg.Wait()
	return err
}

// serveHTTP answers requests on ln until ctx ends.
func serveHTTP(ctx context.Context, h http.Handler, ln net.Listener) error {
	srv := webServer(h)
	failed := make(chan error, 1)
	go func() { failed <- srv.Serve(ln) }()
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		err := srv.Shutdown(shutdown)
		<-failed // Serve has returned http.ErrServerClosed
		return err
	}
}

func webServer(h http.Handler) *http.Server {
	return &http.Server{
		Handler:           h,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       2 * time.Minute,
		WriteTimeout:      10 * time.Minute, // a node takes it off a write while the chain works on that
		IdleTimeout:       2 * time.Minute,
	}
}
