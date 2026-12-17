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
		fmt.Fprintf(&got, "%s %d %q %q %q %q %q %v %v %v\n", s.Name, s.Kind, s.Image, b, s.Entrypoint, s.Command, s.Env, s.Ports, s.Mounts, s.After)
	}
	want := `myshop [admin: left out, it is only for a profile worker: "mem_limit" does nothing here]
web 0 "" {"." "" "" []} [] ["gunicorn" "my app" "-b" "0.0.0.0:8000"] ["DATABASE_URL=postgres://u:p@db/shop" "DEBUG=false" "PORT=8000" "MODE=prod" "QUOTED=a b" "BARE=1"] [{80 8000}] [{media  srv/media} { conf/app.ini etc/app.ini} {  srv/node_modules}] [migrate]
cache 2 "redis:7" {"" "" "" []} [] [] [] [] [] []
db 1 "postgres:16-alpine" {"" "" "" []} [] [] [] [{5432 5432}] [] []
migrate 0 "" {"." "Dockerfile.dev" "tools" ["V=3"]} ["python" "manage.py"] ["migrate"] ["A=b=c" "FROM_HERE=yes"] [] [] []
worker 0 "example.com/worker:3" {"" "" "" []} [] [] [] [] [] []
`
	if got.String() != want {
		t.Errorf("got\n%s\nwant\n%s", got.String(), want)
	}
}

func TestWhatIsRefused(t *testing.T) {
	for name, text := range map[string]string{
		"no ports":           `services: {a: {image: x}}`,
		"two fronts":         `services: {a: {image: x, ports: ["1:1"]}, b: {image: x, ports: ["2:2"]}}`,
		"a key serv has not": "x-serv: {frnt: a}\nservices: {a: {image: x, ports: [\"1:1\"]}}",
		"a front not there":  "x-serv: {front: c}\nservices: {a: {image: x, ports: [\"1:1\"]}}",
		"two databases":      `services: {a: {image: x, ports: ["1:1"]}, b: {image: postgres}, c: {image: postgres}}`,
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
		"a quote":            `services: {a: {image: x, ports: ["1:1"], command: "a 'b"}}`,
	} {
		if p, err := read(t, text); err == nil {
			t.Errorf("%s: accepted as %v", name, p.Services)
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
		if got, err := expand(text, env); got != want || err != nil {
			t.Errorf("%s: %q, %v", text, got, err)
		}
	}
	for _, text := range []string{"${A", "$", "${}", "${A!b}", "${N?no}", "$1"} {
		if got, err := expand(text, env); err == nil {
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
