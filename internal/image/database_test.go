package image

import (
	"bytes"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	servnode "github.com/sgnd/serv/internal/node"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// keeperProgram is testdata/keeper, built for the machine.
func keeperProgram(t *testing.T) string {
	t.Helper()
	if testing.Short() {
		t.Skip("builds a program: skipped in short mode")
	}
	out := filepath.Join(t.TempDir(), "program")
	cmd := exec.Command("go", "build", "-trimpath", "-o", out, "./testdata/keeper")
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=riscv64", "CGO_ENABLED=0")
	if text, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("building the program: %v\n%s", err, text)
	}
	code, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(code)
}

// keeper is the image of testdata/keeper.
func keeper(t *testing.T) []byte {
	t.Helper()
	return saved(t, `{"architecture":"riscv64","config":{"Entrypoint":["/keeper"],"Volumes":{"/data":{}},"StopSignal":"SIGINT"}}`,
		archive(t, entry{name: "keeper", data: keeperProgram(t)}, entry{name: "usr/lib/libLLVM.so", data: "not needed"}, entry{name: "lost", data: "not in a volume"}))
}

// app is one app on a chain of its own.
type app struct {
	t   *testing.T
	m   *state.Machine
	seq uint64
}

func (a *app) apply(data []byte) (state.Result, error) {
	a.seq++
	return a.m.Apply(chain.Entry{Seq: a.seq, Time: 1_700_000_000 + a.seq, Data: data})
}

func (a *app) deploy(containers []Container) (code []byte) {
	a.t.Helper()
	var log bytes.Buffer
	code, err := Compose(context.Background(), containers, nil, nil, sqldb.Engine{}, &log)
	if err != nil {
		a.t.Fatalf("%v\n%s", err, log.String())
	}
	if a.m == nil {
		a.m = &state.Machine{Runner: &cgi.Runner{}, SQL: sqldb.Engine{}}
	}
	for _, e := range state.EncodeApp(code) {
		if _, err := a.apply(e); err != nil {
			a.t.Fatal(err)
		}
	}
	return code
}

// says is what the app answers; what it was told is kept.
func (a *app) says(body, want string) {
	a.t.Helper()
	res, err := a.apply(state.EncodeCall([]byte("POST /\n"+body), nil))
	if err != nil {
		a.t.Fatal(err)
	}
	if got := string(res.Value[bytes.LastIndexByte(res.Value, '\n')+1:]); got != want {
		a.t.Errorf("%q is answered with %q, want %q", body, got, want)
	}
}

// A database makes its files before the app is deployed, another container
// starts when it listens, and what it keeps stays when the app is updated.
func TestADatabaseOfAnApp(t *testing.T) {
	img := keeper(t)
	containers := func(version string, mounts ...Mount) []Container {
		return []Container{
			{Name: "web", Archive: img, Front: 80, Env: []string{"ROLE=web", "VERSION=" + version}, Ready: []string{"db"}},
			{Name: "db", Archive: img, Env: []string{"ROLE=db"}, Database: true, Mounts: mounts},
		}
	}
	for name, mounts := range map[string][]Mount{"without a volume": nil, "with a volume": {{Target: "data", Volume: "kept"}}} {
		t.Run(name, func(t *testing.T) {
			a := &app{t: t}
			a.deploy(containers("one", mounts...))
			a.says("", "one made false false true") // it was started before, and the file it removed is gone
			a.says("tea", "one made,tea false false true")
			a.deploy(containers("two", mounts...))
			a.says("", "two made,tea false false true")
			a.says("milk", "two made,tea,milk false false true")
		})
	}
}

// An image somebody built from that of Postgres is a database by what it
// says: nobody named it one, and whoever needs it waits for it all the same.
func TestADatabaseByItsImage(t *testing.T) {
	db := saved(t, `{"architecture":"riscv64","config":{"Entrypoint":["postgres"],"Env":["PATH=/usr/local/bin","PGDATA=/data"],"Volumes":{"/data":{}},"StopSignal":"SIGINT"}}`,
		archive(t, entry{name: "usr/local/bin/postgres", data: keeperProgram(t)}, entry{name: "usr/local/bin/initdb", data: "it makes the files"}))
	containers := func(version string) []Container {
		return []Container{
			{Name: "web", Archive: keeper(t), Front: 80, Env: []string{"ROLE=web", "VERSION=" + version}, Needs: []string{"db"}},
			{Name: "db", Archive: db, Env: []string{"ROLE=db"}},
		}
	}
	a := &app{t: t}
	a.deploy(containers("one"))
	a.says("tea", "one made,tea false false true") // it was started before
	a.deploy(containers("two"))
	a.says("", "two made,tea false false true")

	front := containers("three")[1:]
	if _, err := Compose(context.Background(), front, nil, nil, sqldb.Engine{}, io.Discard); err == nil || !strings.Contains(err.Error(), "its image is a database") {
		t.Errorf("a database that gets the requests from outside: %v", err)
	}
}

func TestWhichImagesArePostgres(t *testing.T) {
	const script, data = "/usr/local/bin/docker-entrypoint.sh", "PGDATA=/var/lib/postgresql/data"
	official := []string{"usr/local/bin/postgres", "usr/local/bin/initdb"}
	debian := []string{"usr/lib/postgresql/17/bin/postgres", "usr/lib/postgresql/17/bin/initdb"}
	for name, c := range map[string]struct {
		files, entrypoint, command, env []string // of the image
		file                            Container
		want                            bool
	}{
		"the official one":       {official, []string{"docker-entrypoint.sh"}, []string{"postgres"}, []string{data}, Container{}, true},
		"that of Debian":         {debian, []string{"docker-entrypoint.sh"}, []string{"postgres"}, []string{data}, Container{}, true},
		"with options":           {official, []string{script}, []string{"postgres"}, []string{data}, Container{Command: []string{"-c", "work_mem=1MB"}}, true},
		"a script of its own":    {official, []string{"/start.sh"}, []string{"postgres", "-c", "x=1"}, []string{data}, Container{}, true},
		"the server alone":       {official, nil, []string{"/usr/local/bin/postgres"}, []string{data}, Container{}, true},
		"only a client":          {official, []string{script}, []string{"psql", "-U", "postgres"}, []string{data}, Container{}, false},
		"a client by the file":   {official, []string{script}, []string{"postgres"}, []string{data}, Container{Command: []string{"pg_dump", "postgres"}}, false},
		"another entrypoint":     {official, []string{script}, []string{"postgres"}, []string{data}, Container{Entrypoint: []string{"sleep", "9"}}, false},
		"no place for its data":  {official, []string{script}, []string{"postgres"}, nil, Container{}, false},
		"only the client's half": {[]string{"usr/local/bin/psql", "usr/local/bin/postgres"}, []string{script}, []string{"postgres"}, []string{data}, Container{}, false},
		"apart":                  {[]string{"a/postgres", "b/initdb"}, []string{script}, []string{"postgres"}, []string{data}, Container{}, false},
		"nothing to start":       {official, nil, nil, []string{data}, Container{}, false},
	} {
		files := map[string]node{}
		for _, f := range c.files {
			files[f] = node{}
		}
		c.file.image = &opened{files, said{entrypoint: c.entrypoint, command: c.command, env: c.env}}
		if got := c.file.postgres(); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

// What is left out of an image is found in every version of it, where Debian
// puts it and where Alpine does.
func TestWhatAPostgresDoesNotNeed(t *testing.T) {
	for name, want := range map[string]bool{
		"usr/local/lib/postgresql/bitcode/postgres.index.bc":  true,
		"usr/lib/postgresql/18/lib/bitcode/postgres.index.bc": true,
		"usr/local/lib/postgresql/llvmjit.so":                 true,
		"usr/lib/postgresql/16/lib/llvmjit.so":                true,
		"usr/local/lib/postgresql/plpgsql.so":                 false,
		"usr/lib/postgresql/18/bin/postgres":                  false,
		"srv/bitcode/mine":                                    false,
	} {
		if got := unused(name); got != want {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}

// What makes a database small gives way to what the file and the image say.
func TestADatabaseIsKeptSmall(t *testing.T) {
	small := []string{"postgres", "-c", "shared_buffers=8MB", "-c", "max_connections=50"}
	const args = "POSTGRES_INITDB_ARGS=--wal-segsize=1"
	for name, c := range map[string]struct {
		file         Container
		image        said
		command, env []string
	}{
		"nothing said":        {Container{}, said{command: []string{"postgres"}}, small, []string{args}},
		"the file":            {Container{Command: []string{"-p", "5433"}, Env: []string{"POSTGRES_INITDB_ARGS=x"}}, said{command: []string{"postgres"}}, []string{"-p", "5433"}, []string{"POSTGRES_INITDB_ARGS=x"}},
		"the image":           {Container{}, said{command: []string{"postgres", "-c", "x=1"}, env: []string{"POSTGRES_INITDB_ARGS=y"}}, nil, nil},
		"an entrypoint alone": {Container{Entrypoint: []string{"e"}}, said{command: []string{"postgres"}}, nil, []string{args}},
	} {
		c.file.image = &opened{nil, c.image}
		if c.file.small(); !slices.Equal(c.file.Command, c.command) || !slices.Equal(c.file.Env, c.env) {
			t.Errorf("%s: %q with %q, want %q with %q", name, c.file.Command, c.file.Env, c.command, c.env)
		}
	}
}

func TestADatabaseThatDoesNotCome(t *testing.T) {
	img := keeper(t)
	for name, c := range map[string]Container{
		"it ends":         {Env: []string{"ROLE=none"}},
		"it has no files": {Env: []string{"ROLE=db"}, Archive: saved(t, `{"architecture":"riscv64","config":{"Entrypoint":["/keeper"],"StopSignal":"SIGINT"}}`, archive(t, entry{name: "keeper", data: contents(t, must(Pack(context.Background(), img, nil, io.Discard)))["keeper"]}))},
	} {
		c.Name, c.Database = "db", true
		if c.Archive == nil {
			c.Archive = img
		}
		if _, err := Compose(context.Background(), []Container{c}, nil, nil, sqldb.Engine{}, io.Discard); err == nil || !strings.Contains(err.Error(), "db: ") {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func must(b []byte, err error) []byte {
	if err != nil {
		panic(err)
	}
	return b
}

// The image of Postgres itself, when SERV_TEST_POSTGRES names the archive of
// one for linux/riscv64. It takes a few minutes.
func TestPostgresItself(t *testing.T) {
	file := os.Getenv("SERV_TEST_POSTGRES")
	if file == "" {
		t.Skip("SERV_TEST_POSTGRES names no image")
	}
	img, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	web := keeper(t)
	containers := func(version string) []Container {
		return []Container{
			{Name: "web", Archive: web, Front: 80, Env: []string{"ROLE=pg", "VERSION=" + version}, Ready: []string{"db"}},
			{Name: "db", Archive: img, Database: true,
				Env:     []string{"POSTGRES_USER=shop", "POSTGRES_HOST_AUTH_METHOD=trust", "POSTGRES_INITDB_ARGS=--wal-segsize=1"},
				Command: []string{"postgres", "-c", "shared_buffers=8MB", "-c", "max_connections=50"},
				Mounts: []Mount{{Target: "docker-entrypoint-initdb.d", Files: map[string][]byte{
					"1.sql": []byte("CREATE TABLE t (id serial PRIMARY KEY, price numeric(10,2), tags jsonb, at timestamptz DEFAULT now());"),
				}}}},
		}
	}
	a := &app{t: t}
	a.deploy(containers("one"))
	a.says(`INSERT INTO t (price, tags) VALUES (1.10, '{"a":[1,2]}'), (2.25, '{}') RETURNING id, price`, "one 1 1.10 2 2.25")
	a.says(`SELECT sum(price), max(tags->'a'->>1) FROM t`, "one 3.35 2")
	a.says(`CREATE TABLE gone AS SELECT generate_series(1, 20000) AS n; DROP TABLE gone`, "one ")
	code := a.deploy(containers("two")) // the old server is stopped in the middle: the new one finds what was committed
	a.says(`SELECT count(*), sum(price) FROM t`, "two 2 3.35")
	a.says(`INSERT INTO t (price) SELECT n FROM generate_series(1, 5000) n`, "two ")
	a.says(`SELECT count(*) FROM t WHERE at > now() - interval '1 day'`, "two 5002")
	// Workers that share one query do it in files in /dev/shm.
	a.says(`SHOW dynamic_shared_memory_type`, "two posix")
	a.says(`SET min_parallel_table_scan_size = 0; SET parallel_setup_cost = 0; SET parallel_tuple_cost = 0; SELECT count(*) FROM t`, "two 5002")

	t.Run("psql", func(t *testing.T) { fromOutside(t, code) })
}

// fromOutside has psql, which SERV_TEST_PSQL names, speak to the database of a
// deployed app through a node. Then another node reads the same log.
func fromOutside(t *testing.T, code []byte) {
	client := os.Getenv("SERV_TEST_PSQL")
	if client == "" {
		t.Skip("SERV_TEST_PSQL names no psql")
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	ledger := &chain.Mem{}
	start := func() *servnode.Node { return servnode.New(ledger, chain.AppID{1}, chain.Address{}, &cgi.Runner{}) }
	n := start()
	n.SetCheck(func([]byte) error { return nil }) // Compose did
	if _, err := n.Deploy(ctx, code); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	served := make(chan error, 1)
	go func() { served <- n.ServeDatabase(ctx, ln, "db") }()
	port := strconv.Itoa(ln.Addr().(*net.TCPAddr).Port)
	psql := func(input string, args ...string) string {
		t.Helper()
		cmd := exec.CommandContext(ctx, client, append([]string{"-X", "-A", "-t", "-h", "127.0.0.1", "-p", port, "-U", "shop"}, args...)...)
		cmd.Stdin = strings.NewReader(input)
		out, _ := cmd.CombinedOutput() // an error is in what it says
		return strings.TrimSpace(string(out))
	}
	const count = "SELECT count(*), sum(price) FROM t"
	for _, c := range []struct{ input, sql, want string }{
		{"", `INSERT INTO t (price, tags) VALUES (1.10, '{"a":[1,2]}'), (2.25, '{}') RETURNING id`, "INSERT 0 2"},
		{"", count, "2|3.35"},
		{"", `BEGIN; INSERT INTO t (price) VALUES (1); COMMIT`, "COMMIT"},
		{"", `BEGIN; INSERT INTO t (price) VALUES (100); ROLLBACK`, "ROLLBACK"},
		{"", `BEGIN; INSERT INTO t (price) VALUES (100)`, "rolled it back"},
		{"", count, "3|4.35"},
		{"INSERT INTO t (price) VALUES ($1) \\bind 0.65 \\g\n", "", "INSERT 0 1"},
		{"", count, "4|5.00"},
		{"", `\d t`, "numeric(10,2)"},
		{"", `SELECT nothing`, `column "nothing" does not exist`},
		{"", `SELECT host(inet_client_addr()) || ' ' || auth_method FROM pg_hba_file_rules WHERE address = '127.0.0.1' LIMIT 1`, "127.0.0.1 trust"},
	} {
		args := []string{}
		if c.sql != "" {
			args = []string{"-c", c.sql}
		}
		if got := psql(c.input, args...); !strings.Contains(got, c.want) {
			t.Errorf("%s%s: %q, want %q", c.input, c.sql, got, c.want)
		}
	}
	if got := psql("", "-d", "none", "-c", "SELECT 1"); !strings.Contains(got, `database "none" does not exist`) {
		t.Errorf("a database that is not there: %q", got)
	}

	root := func(n *servnode.Node) (root chain.Hash) {
		n.View(func(m *state.Machine) { root = m.Root() })
		return root
	}
	other := start()
	if err := other.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	if root(other) != root(n) {
		t.Error("another node that reads the same log has another state")
	}
	cancel()
	if err := <-served; err != nil {
		t.Error(err)
	}
}
