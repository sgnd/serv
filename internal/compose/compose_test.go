package compose

import (
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
)

func read(t *testing.T, text string) (*Project, error) {
	t.Helper()
	env := map[string]string{"TAG": "3", "EMPTY": "", "FROM_HERE": "yes"}
	return Read([]byte(text), "My Shop", func(name string) (string, bool) { v, ok := env[name]; return v, ok }, func(name string) ([]byte, error) {
		if name == "app.env" {
			return []byte("# a note\nMODE=prod\nexport QUOTED=\"a b\" # x\nBARE=1 # one\n"), nil
		}
		return nil, os.ErrNotExist
	})
}

func TestAnOrdinaryComposeFile(t *testing.T) {
	p, err := read(t, `
version: "3.9"
x-common: &common
  restart: always
  environment: &env
    DATABASE_URL: postgres://u:p@db/shop
    DEBUG: "false"
    PORT: 8000
services:
  web:
    <<: *common
    build: .
    command: gunicorn 'my app' -b 0.0.0.0:8000
    env_file: [app.env]
    ports: ["127.0.0.1:${WEB_PORT:-80}:8000"]
    volumes:
      - media:/srv/media
      - ./conf/app.ini:/etc/app.ini:ro
      - /srv/node_modules
    depends_on:
      db: {condition: service_healthy}
      migrate: {condition: service_completed_successfully}
  migrate:
    build: {context: ., dockerfile: Dockerfile.dev, target: tools, args: {V: "${TAG}"}}
    entrypoint: ["python", "manage.py"]
    command: [migrate]
    environment: [A=b=c, FROM_HERE, NOT_HERE]
  worker:
    image: example.com/worker:${TAG}
    mem_limit: 1g
  db:
    image: postgres:16-alpine
    ports: ["5432:5432"]
    volumes: [pg:/var/lib/postgresql/data]
  cache: {image: "redis:7"}
  admin: {image: adminer, profiles: [debug]}
volumes: {pg: {}, media: {}}
`)
	if err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	fmt.Fprintln(&got, p.Name, p.Notes)
	for _, s := range p.Services {
		b := Build{}
		if s.Build != nil {
			b = *s.Build
		}
		fmt.Fprintf(&got, "%s %d %q %q %q %q %q %v %v %v %v\n", s.Name, s.Kind, s.Image, b, s.Entrypoint, s.Command, s.Env, s.Ports, s.Mounts, s.After, s.Ready)
	}
	want := `myshop [admin: left out, it is only for a profile worker: "mem_limit" does nothing here web: "restart" does nothing here, a program that ends stays ended web: it starts when db listens; the health check is not run db: clients of Postgres reach it at 127.0.0.1:5432 without a password, also when the file sets one; each message of theirs is an entry of the log and is paid for, also one that only reads]
web 0 "" {"." "" "" []} [] ["gunicorn" "my app" "-b" "0.0.0.0:8000"] ["DATABASE_URL=postgres://u:p@db/shop" "DEBUG=false" "PORT=8000" "MODE=prod" "QUOTED=a b" "BARE=1"] [{80 8000}] [{media  srv/media false} { conf/app.ini etc/app.ini false} {  srv/node_modules false}] [migrate] [db]
cache 2 "redis:7" {"" "" "" []} [] [] [] [] [] [] []
db 1 "postgres:16-alpine" {"" "" "" []} [] [] [] [{5432 5432}] [{pg  var/lib/postgresql/data false}] [] []
migrate 0 "" {"." "Dockerfile.dev" "tools" ["V=3"]} ["python" "manage.py"] ["migrate"] ["A=b=c" "FROM_HERE=yes"] [] [] [] []
worker 0 "example.com/worker:3" {"" "" "" []} [] [] [] [] [] [] []
`
	if got.String() != want {
		t.Errorf("got\n%s\nwant\n%s", got.String(), want)
	}
}

// The part of the file about the chain says how it is read, and where the
// services are.
func TestHowTheChainIsRead(t *testing.T) {
	p, err := read(t, "x-serv: {rpc: \"http://127.0.0.1:1\", confirmations: 12, from_block: 345, services: \"127.0.0.1:7377\"}\nservices: {a: {image: x, ports: [\"1:1\"]}}")
	if err != nil {
		t.Fatal(err)
	}
	if p.Chain == nil || p.Chain.Confirmations != 12 || p.Chain.FromBlock != 345 || p.Chain.Services != "127.0.0.1:7377" {
		t.Errorf("the chain is %+v, want 12 confirmations from block 345, and services at 127.0.0.1:7377", p.Chain)
	}
}

func TestWhatIsRefused(t *testing.T) {
	for name, text := range map[string]string{
		"no ports":           `services: {a: {image: x}}`,
		"two fronts":         `services: {a: {image: x, ports: ["1:1"]}, b: {image: x, ports: ["2:2"]}}`,
		"a key serv has not": "x-serv: {frnt: a}\nservices: {a: {image: x, ports: [\"1:1\"]}}",
		"a front not there":  "x-serv: {front: c}\nservices: {a: {image: x, ports: [\"1:1\"]}}",
		"two caches":         `services: {a: {image: x, ports: ["1:1"]}, b: {image: redis}, c: {image: redis}}`,
		"only a database":    `services: {b: {image: postgres, ports: ["1:1"]}}`,
		"neither":            `services: {a: {ports: ["1:1"]}}`,
		"mysql":              `services: {a: {image: "mysql:8", ports: ["1:1"]}}`,
		"outside":            `services: {a: {image: x, ports: ["1:1"], volumes: ["/var/run/docker.sock:/x"]}}`,
		"a volume over all":  `services: {a: {image: x, ports: ["1:1"], volumes: ["v:/"]}}`,
		"udp":                `services: {a: {image: x, ports: ["1:1/udp"]}}`,
		"a range":            `services: {a: {image: x, ports: ["1-5:1-5"]}}`,
		"secrets":            `services: {a: {image: x, ports: ["1:1"], secrets: [s]}}`,
		"needed":             `services: {a: {image: "x:${NONE:?give it}", ports: ["1:1"]}}`,
		"a name":             `services: {"a.b": {image: x, ports: ["1:1"]}}`,
		"no env file":        `services: {a: {image: x, ports: ["1:1"], env_file: none.env}}`,
		"a circle":           `services: {a: {image: x, ports: ["1:1"]}, b: {image: x, depends_on: {c: {condition: service_completed_successfully}}}, c: {image: x, depends_on: {b: {condition: service_completed_successfully}}}}`,
		"waits for itself":   `services: {a: {image: x, ports: ["1:1"], depends_on: {a: {condition: service_completed_successfully}}}}`,
		"waits for nobody":   `services: {a: {image: x, ports: ["1:1"], depends_on: {m: {condition: service_completed_successfully}}}, m: {image: x, profiles: [p]}}`,
		"no source":          `services: {a: {image: x, ports: ["1:1"], volumes: [{type: bind, target: /x}]}}`,
		"another type":       `services: {a: {image: x, ports: ["1:1"], volumes: [{type: image, source: y, target: /x}]}}`,
		"a bad name":         `services: {a: {image: x, ports: ["1:1"], hostname: "a b"}}`,
		"a quote":            `services: {a: {image: x, ports: ["1:1"], command: "a 'b"}}`,
	} {
		if p, err := read(t, text); err == nil {
			t.Errorf("%s: accepted as %v", name, p.Services)
		}
	}
}

func TestWhatIsSaid(t *testing.T) {
	p, err := read(t, `services:
  a:
    image: x:${NONE}
    ports: ["1:1"]
    container_name: shop_a
    hostname: a.local
    networks: {back: {aliases: [front, www, b]}}
    volumes: ["v:/data:ro"]
    depends_on: {b: {condition: service_healthy}, d: {condition: service_healthy}}
  b: {image: "y:${NONE:-1}"}
  d: {image: postgres, container_name: pg, command: "-p 5433", volumes: ["./init.sql:/docker-entrypoint-initdb.d/1.sql", "d:/var/lib/postgresql/data"]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Services[0].Names; !slices.Equal(got, []string{"shop_a", "a.local", "front", "www"}) {
		t.Errorf("names: %q", got)
	}
	want := `a: /data can be written, also where the file says it is read only
the variable NONE is not set: it stands for nothing
a: it starts when b listens; the health check is not run
a: it starts when d listens; the health check is not run`
	if got := strings.Join(p.Notes, "\n"); got != want {
		t.Errorf("got\n%s\nwant\n%s", got, want)
	}
}

// Port 5432 is for clients of Postgres, whatever the service is called, and
// leads to the service that has it: a database without one stays closed.
func TestThePortOfADatabase(t *testing.T) {
	p, err := read(t, `services:
  a: {image: postgres}
  b: {build: ./db, ports: ["7000:5432"]}
  c: {image: postgres, ports: ["7001:5432"]}
  d: {image: postgres, ports: ["7002:9000"]}
  web: {image: x, ports: ["80:80"]}
`)
	if err != nil {
		t.Fatal(err)
	}
	if p.Services[0].Name != "web" || !slices.Equal(p.Databases, []Database{{"b", 7000}, {"c", 7001}}) {
		t.Errorf("requests go to %s, clients of Postgres to %v", p.Services[0].Name, p.Databases)
	}
	if got := strings.Join(p.Notes, "\n"); !strings.Contains(got, "d: its ports are for the other services only") {
		t.Errorf("notes: %s", got)
	}
}

// A service that has a port for Postgres and one for requests is asked for
// which it is meant, and what the message says works.
func TestAServiceWithBothPorts(t *testing.T) {
	const both = `services: {a: {image: x, ports: ["80:8000", "5432:5432"]}}`
	for text, says := range map[string]string{
		both: "x-serv: {front: a}",
		`services: {a: {image: x, ports: ["5432:5432"]}}`: "the only port of the service a is 5432",
		`services: {a: {image: x}}`:                       `no service has "ports"`,
	} {
		if _, err := read(t, text); err == nil || !strings.Contains(err.Error(), says) {
			t.Errorf("%s: %v; want %q", text, err, says)
		}
	}
	p, err := read(t, "x-serv: {front: a}\n"+both)
	if err != nil {
		t.Fatal(err)
	}
	if got := p.Services[0].Ports[0]; got != (Port{80, 8000}) || len(p.Databases) != 0 {
		t.Errorf("requests go to %+v, clients of Postgres to %v", got, p.Databases)
	}
}

func TestEnvFile(t *testing.T) {
	got, unset, err := EnvFile([]byte("N=${NONE}\nU=me\nURL=pg://${U}@$HOST/x # note\nQ=\"a\\\"b ${U}\\n\"\nS='${U}'\nP=pa$$\nW=a$ b\n"), func(name string) (string, bool) { return "db", name == "HOST" })
	if want := []string{"N=", "U=me", "URL=pg://me@db/x", "Q=a\"b me\n", "S=${U}", "P=pa$", "W=a$ b"}; err != nil || !slices.Equal(got, want) || !slices.Equal(unset, []string{"NONE"}) {
		t.Errorf("%q, %q, %v, want %q", got, unset, err, want)
	}
	for _, text := range []string{"no value", "A=\"b"} {
		if got, _, err := EnvFile([]byte(text), os.LookupEnv); err == nil {
			t.Errorf("%q: %q", text, got)
		}
	}
}

func TestVariables(t *testing.T) {
	env := func(name string) (string, bool) {
		v, ok := map[string]string{"A": "1", "E": ""}[name]
		return v, ok
	}
	for text, want := range map[string]string{
		"$A-${A}": "1-1", "$$A": "$A", "${N:-x${A}}": "x1", "${E:-x}": "x", "${E-x}": "", "${A:+y}": "y", "${N+y}": "", "${A:?no}": "1", "$N": "",
	} {
		if got, err := expand(text, &variables{get: env}); got != want || err != nil {
			t.Errorf("%s: %q, %v", text, got, err)
		}
	}
	for _, text := range []string{"${A", "$", "${}", "${A!b}", "${N?no}", "$1"} {
		if got, err := expand(text, &variables{get: env}); err == nil {
			t.Errorf("%s: %q", text, got)
		}
	}
}

func TestSplit(t *testing.T) {
	got, err := Split(`a "b c" d\ e 'f\g' "h\"i\j" "" k`)
	if want := []string{"a", "b c", "d e", `f\g`, `h"i\j`, "", "k"}; err != nil || !slices.Equal(got, want) {
		t.Errorf("%q, %v", got, err)
	}
}

func FuzzRead(f *testing.F) {
	f.Add("services: {a: {image: x, ports: [1], volumes: [a:/b], command: 'a b'}}")
	f.Fuzz(func(t *testing.T, text string) { _, _ = read(t, text) })
}

// Who waits for a service that may be left out does not wait.
func TestWaitingForWhatMayBeLeftOut(t *testing.T) {
	p, err := read(t, `services: {a: {image: x, ports: ["1:1"], depends_on: {m: {condition: service_completed_successfully, required: false}}}, m: {image: x, profiles: [p]}}`)
	if err != nil || len(p.Services) != 1 || len(p.Services[0].After) != 0 {
		t.Errorf("%+v, %v", p, err)
	}
}
