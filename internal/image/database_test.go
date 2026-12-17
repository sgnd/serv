package image

import (
	"bytes"
	"context"
	"crypto/sha256"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/cgi"
	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/sqldb"
	"github.com/sgnd/serv/internal/state"
)

// keeper is the image of testdata/keeper.
func keeper(t *testing.T) []byte {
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
	return saved(t, `{"architecture":"riscv64","config":{"Entrypoint":["/keeper"],"Volumes":{"/data":{}},"StopSignal":"SIGINT"}}`,
		archive(t, entry{name: "keeper", data: string(code)}, entry{name: "usr/lib/libLLVM.so", data: "not needed"}, entry{name: "lost", data: "not in a volume"}))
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

func (a *app) deploy(containers []Container) {
	a.t.Helper()
	var log bytes.Buffer
	code, err := Compose(context.Background(), containers, nil, nil, sqldb.Engine{}, &log)
	if err != nil {
		a.t.Fatalf("%v\n%s", err, log.String())
	}
	if a.m == nil {
		a.m = &state.Machine{Runner: &cgi.Runner{}, SQL: sqldb.Engine{}}
	}
	for part := range slices.Chunk(code, state.MaxValue) {
		if _, err := a.apply(state.EncodeAppChunk(part)); err != nil {
			a.t.Fatal(err)
		}
	}
	if _, err := a.apply(state.EncodeAppCommit(sha256.Sum256(code))); err != nil {
		a.t.Fatal(err)
	}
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
	a.deploy(containers("two")) // the old server is stopped in the middle: the new one finds what was committed
	a.says(`SELECT count(*), sum(price) FROM t`, "two 2 3.35")
	a.says(`INSERT INTO t (price) SELECT n FROM generate_series(1, 5000) n`, "two ")
	a.says(`SELECT count(*) FROM t WHERE at > now() - interval '1 day'`, "two 5002")
}
