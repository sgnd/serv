// Package compose reads a docker-compose.yml: what it asks for that serv
// has, and what of it serv leaves out.
package compose

import (
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"
)

// Kind is what a service of the file is here.
type Kind int

const (
	App      Kind = iota // a container of the app
	Postgres             // a container too: a database, whose files are made before the app is deployed
	Redis                // the cache and queue serv has itself
)

// Project is a compose file.
type Project struct {
	Name     string
	Services []Service // in the order of their names; the front is first
	Chain    *Chain    // where the app lives; nil: a chain in memory
	Notes    []string  // what is in the file and does nothing here
	// Databases are the services with a Postgres of their own that clients
	// outside the app reach.
	Databases []Database
}

// Database is a service, and the port of this computer that leads to its
// port 5432.
type Database struct {
	Service string
	Port    int
}

// Chain is the part "x-serv" of the file.
type Chain struct {
	RPC      string   `yaml:"rpc"`
	Contract string   `yaml:"contract"`
	Rent     string   `yaml:"rent"`
	Front    string   `yaml:"front"`    // the service requests from outside go to
	Public   bool     `yaml:"public"`   // everybody can read it on the chain
	Readers  []string `yaml:"readers"`  // who else can read a private one: public reading keys, or files with one
	Services string   `yaml:"services"` // local address of the services over HTTP; absent: none
	Check    string   `yaml:"check"`    // a path the app has to answer, on a copy of its data, before an update
	Owner    string   `yaml:"owner"`    // the account the app belongs to, when it is not the one serv up writes with
	// How the chain is read: see evm.Reading.
	Confirmations uint64         `yaml:"confirmations"`
	FromBlock     uint64         `yaml:"from_block"`
	Rest          map[string]any `yaml:",inline"`
}

// Service is one service of the file.
type Service struct {
	Name       string
	Names      []string // others it is reached by
	Kind       Kind
	Image      string
	Build      *Build
	Entrypoint []string // nil: that of the image
	Command    []string // nil: that of the image
	Env        []string
	Dir        string
	Ports      []Port
	Mounts     []Mount
	After      []string // the services that have to end well before it starts
	Ready      []string // those that have to listen before it starts
	Needs      []string // all it names in "depends_on"
	optional   []string // those of After that may be left out of the file
}

// Build is how the image of a service is made.
type Build struct {
	Context, Dockerfile, Target string
	Args                        []string
}

// Port is a port of the container, and the one of this computer it is at.
type Port struct{ Host, Container int }

// Mount puts something else at a path of the container.
type Mount struct {
	Volume   string // the name of a volume, or
	Source   string // a file or folder beside the compose file; both empty: what the image has there stays
	Target   string
	ReadOnly bool // asked for, and not so here
}

// Is reports whether a file is a compose file.
func Is(raw []byte) bool {
	var f struct {
		Services yaml.Node `yaml:"services"`
	}
	return yaml.Unmarshal(raw, &f) == nil && f.Services.Kind == yaml.MappingNode
}

type file struct {
	Name     string             `yaml:"name"`
	Services map[string]service `yaml:"services"`
	Serv     *Chain             `yaml:"x-serv"`
	Include  yaml.Node          `yaml:"include"`
}

type service struct {
	Image       string         `yaml:"image"`
	Build       yaml.Node      `yaml:"build"`
	Entrypoint  yaml.Node      `yaml:"entrypoint"`
	Command     yaml.Node      `yaml:"command"`
	Environment yaml.Node      `yaml:"environment"`
	EnvFile     yaml.Node      `yaml:"env_file"`
	Dir         string         `yaml:"working_dir"`
	Ports       []yaml.Node    `yaml:"ports"`
	Volumes     []yaml.Node    `yaml:"volumes"`
	DependsOn   yaml.Node      `yaml:"depends_on"`
	Profiles    []string       `yaml:"profiles"`
	Container   string         `yaml:"container_name"`
	Host        string         `yaml:"hostname"`
	Networks    yaml.Node      `yaml:"networks"`
	Restart     string         `yaml:"restart"`
	Rest        map[string]any `yaml:",inline"`
}

// quiet are the parts of a service that mean nothing here and need no word.
var quiet = []string{"healthcheck", "labels", "logging", "init", "stop_signal", "stop_grace_period", "platform", "expose", "tty", "stdin_open", "pull_policy", "develop"}

// refused are those an app would not work without.
var refused = []string{"extends", "secrets", "configs", "network_mode", "privileged", "devices", "volumes_from", "pid", "ipc", "links", "external_links"}

// missing are well-known services that are no containers for this processor
// and that serv does not have itself.
var missing = []string{"mysql", "mariadb", "mongo", "rabbitmq", "kafka", "elasticsearch", "opensearch", "minio", "memcached", "clickhouse", "cassandra"}

// Read reads the file. folder names the project when the file does not,
// env gives the variables that stand in it as ${NAME}, and open the files it
// names.
func Read(raw []byte, folder string, get func(string) (string, bool), open func(string) ([]byte, error)) (*Project, error) {
	var tree yaml.Node
	if err := yaml.Unmarshal(raw, &tree); err != nil {
		return nil, err
	}
	env := &variables{get: get, unset: map[string]bool{}}
	if err := fill(&tree, env); err != nil {
		return nil, err
	}
	var f file
	if err := tree.Decode(&f); err != nil {
		return nil, err
	}
	if f.Include.Kind != 0 {
		return nil, errors.New("\"include\" is not there yet: put the services in one file")
	}
	if f.Serv != nil && len(f.Serv.Rest) > 0 { // a misspelled key must not be skipped in silence
		return nil, fmt.Errorf("\"x-serv\" has no %q", slices.Sorted(maps.Keys(f.Serv.Rest))[0])
	}
	p := &Project{Name: f.Name, Chain: f.Serv}
	if p.Name == "" {
		p.Name = clean(folder)
	}
	if p.Name == "" {
		return nil, errors.New("the project has no name: give it one with \"name:\"")
	}
	var restarts []string
	for _, name := range slices.Sorted(maps.Keys(f.Services)) {
		in := f.Services[name]
		if len(in.Profiles) > 0 {
			p.Notes = append(p.Notes, fmt.Sprintf("%s: left out, it is only for a profile", name))
			continue
		}
		s, notes, err := in.read(name, env, open)
		if err != nil {
			return nil, fmt.Errorf("service %q: %w", name, err)
		}
		for _, note := range notes {
			p.Notes = append(p.Notes, name+": "+note)
		}
		if in.Restart != "" && in.Restart != "no" {
			restarts = append(restarts, name)
		}
		for _, key := range slices.Sorted(maps.Keys(in.Rest)) {
			switch {
			case slices.Contains(refused, key):
				return nil, fmt.Errorf("service %q: %q is not there yet", name, key)
			case !slices.Contains(quiet, key) && !strings.HasPrefix(key, "x-"):
				p.Notes = append(p.Notes, fmt.Sprintf("%s: %q does nothing here", name, key))
			}
		}
		p.Services = append(p.Services, s)
	}
	if len(restarts) > 0 {
		p.Notes = append(p.Notes, fmt.Sprintf("%s: \"restart\" does nothing here, a program that ends stays ended", strings.Join(restarts, ", ")))
	}
	for _, name := range slices.Sorted(maps.Keys(env.unset)) {
		p.Notes = append(p.Notes, fmt.Sprintf("the variable %s is not set: it stands for nothing", name))
	}
	return p, p.check()
}

// check looks at the services together, and puts the front first.
func (p *Project) check() error {
	var fronts []int
	count := map[Kind]int{}
	for i, s := range p.Services {
		count[s.Kind]++
		if s.Kind == App && len(s.Ports) > 0 && s.database() == 0 {
			fronts = append(fronts, i)
		}
		for _, o := range p.Services {
			if o.Kind == Postgres && slices.Contains(s.Needs, o.Name) && !slices.Contains(s.Ready, o.Name) { // whoever needs a database needs it ready
				s.Ready = append(s.Ready, o.Name)
			}
		}
		s.Ready = slices.DeleteFunc(s.Ready, func(name string) bool { // serv's own are always there
			return !slices.ContainsFunc(p.Services, func(o Service) bool { return o.Name == name && o.Kind != Redis }) || name == s.Name
		})
		p.Services[i].Ready = s.Ready
		s.After = slices.DeleteFunc(s.After, func(name string) bool { // a database never ends
			there := slices.IndexFunc(p.Services, func(o Service) bool { return o.Name == name })
			if there < 0 {
				return slices.Contains(s.optional, name)
			}
			return p.Services[there].Kind != App
		})
		p.Services[i].After = s.After
	}
	switch {
	case count[App] == 0:
		return errors.New("the file has no service that is an app")
	case count[Redis] > 1:
		return errors.New("an app has one Redis; the file has more")
	}
	for i, s := range p.Services {
		p.Services[i].Names = slices.DeleteFunc(s.Names, func(name string) bool { // a service goes first
			return slices.ContainsFunc(p.Services, func(o Service) bool { return o.Name == name })
		})
		for _, name := range s.After {
			if !slices.ContainsFunc(p.Services, func(o Service) bool { return o.Name == name }) {
				return fmt.Errorf("the service %s waits for %q, which is not there or is left out", s.Name, name)
			}
		}
		for _, name := range s.Ready {
			p.Notes = append(p.Notes, fmt.Sprintf("%s: it starts when %s listens; the health check is not run", s.Name, name))
		}
		if slices.Contains(s.After, s.Name) || p.circle(s.Name, s.After, map[string]bool{}) {
			return fmt.Errorf("the service %s waits for itself in \"depends_on\"", s.Name)
		}
	}
	asked := ""
	if p.Chain != nil {
		asked = p.Chain.Front
	}
	at := -1
	switch {
	case asked != "":
		if at = slices.IndexFunc(p.Services, func(s Service) bool { return s.Name == asked && s.Kind == App }); at < 0 || len(p.Services[at].Ports) == 0 {
			return fmt.Errorf("\"front: %s\" names no service with \"ports\"", asked)
		}
	case len(fronts) == 1:
		at = fronts[0]
	case len(fronts) == 0:
		for _, s := range p.Services {
			if s.Kind != App || s.database() == 0 {
				continue
			}
			if len(s.Ports) == 1 {
				return fmt.Errorf("the only port of the service %s is 5432, which is for clients of Postgres: nobody could reach the app; give the service that answers requests over HTTP a port too", s.Name)
			}
			return fmt.Errorf("the service %s maps port 5432, which is for clients of Postgres, and another port. When requests from outside go to it, say so at the top of the file as \"x-serv: {front: %s}\" and put the port for them first; clients of Postgres do not reach it then. For both, put the database in a service of its own", s.Name, s.Name)
		}
		return errors.New("no service has \"ports\": nobody could reach the app")
	default:
		var names []string
		for _, i := range fronts {
			names = append(names, p.Services[i].Name)
		}
		return fmt.Errorf("the services %s all have \"ports\", and requests from outside go to one: name it at the top of the file as \"x-serv: {front: %s}\"", strings.Join(names, ", "), names[0])
	}
	for i, s := range p.Services {
		switch {
		case i == at || s.Kind == Redis || len(s.Ports) == 0:
		case s.database() != 0:
			p.Databases = append(p.Databases, Database{s.Name, s.database()})
			p.Notes = append(p.Notes, fmt.Sprintf("%s: clients of Postgres reach it at 127.0.0.1:%d without a password, also when the file sets one; each message of theirs is an entry of the log and is paid for, also one that only reads", s.Name, s.database()))
		default:
			p.Notes = append(p.Notes, s.Name+": its ports are for the other services only")
		}
	}
	if len(p.Services[at].Ports) > 1 {
		p.Notes = append(p.Notes, fmt.Sprintf("%s: only its first port is open to the outside", p.Services[at].Name))
	}
	front := p.Services[at]
	p.Services = slices.Insert(slices.Delete(p.Services, at, at+1), 0, front)
	return nil
}

// database is the port of this computer the file gives to port 5432 of the
// service, that of Postgres, or 0.
func (s *Service) database() int {
	for _, p := range s.Ports {
		if p.Container == 5432 {
			return p.Host
		}
	}
	return 0
}

// circle reports whether name is among what these wait for.
func (p *Project) circle(name string, after []string, seen map[string]bool) bool {
	for _, s := range p.Services {
		if slices.Contains(after, s.Name) && !seen[s.Name] {
			if seen[s.Name] = true; s.Name == name || p.circle(name, s.After, seen) {
				return true
			}
		}
	}
	return false
}

// names are the other names the service has for its neighbours.
func (in *service) names() ([]string, error) {
	out := []string{in.Container, in.Host}
	if in.Networks.Kind == yaml.MappingNode {
		var nets map[string]struct {
			Aliases []string `yaml:"aliases"`
		}
		if err := in.Networks.Decode(&nets); err != nil {
			return nil, fmt.Errorf("networks: %w", err)
		}
		for _, net := range slices.Sorted(maps.Keys(nets)) {
			out = append(out, nets[net].Aliases...)
		}
	}
	out = slices.DeleteFunc(out, func(n string) bool { return n == "" })
	for _, n := range out {
		if strings.ContainsFunc(n, func(r rune) bool { return r <= ' ' || r == '#' || r > '~' }) {
			return nil, fmt.Errorf("%q is no name of a computer", n)
		}
	}
	return out, nil
}

func (in *service) read(name string, env *variables, open func(string) ([]byte, error)) (Service, []string, error) {
	var notes []string
	s := Service{Name: name, Image: in.Image, Dir: in.Dir}
	if name != clean(name) {
		return s, nil, errors.New("a name is made of small letters, digits, \"-\" and \"_\"")
	}
	var err error
	if s.Build, err = build(&in.Build, env); err != nil {
		return s, nil, err
	}
	base, _, _ := strings.Cut(path.Base(in.Image), "@")
	base, _, _ = strings.Cut(base, ":")
	if s.Build == nil {
		if in.Image == "" {
			return s, nil, errors.New("it has neither \"image\" nor \"build\"")
		}
		switch base {
		case "postgres", "postgresql":
			s.Kind = Postgres
		case "redis", "valkey":
			s.Kind = Redis
		}
		if slices.Contains(missing, base) {
			return s, nil, fmt.Errorf("serv has no %s yet (docs/compatibility.md lists what it has)", base)
		}
	}
	for _, n := range in.Ports {
		port, err := port(&n)
		if err != nil {
			return s, nil, err
		}
		s.Ports = append(s.Ports, port)
	}
	if s.Names, err = in.names(); err != nil {
		return s, nil, err
	}
	if s.Kind == Redis {
		if in.Command.Kind != 0 || in.Entrypoint.Kind != 0 {
			notes = append(notes, "its \"command\" does nothing here, serv has this service itself")
		}
		return s, notes, nil // what else is said is about a container that is not started
	}
	if s.Entrypoint, err = words(&in.Entrypoint); err != nil {
		return s, nil, fmt.Errorf("entrypoint: %w", err)
	}
	if s.Command, err = words(&in.Command); err != nil {
		return s, nil, fmt.Errorf("command: %w", err)
	}
	if s.Env, err = pairs(&in.Environment, env); err != nil {
		return s, nil, fmt.Errorf("environment: %w", err)
	}
	files, err := envFiles(&in.EnvFile)
	if err != nil {
		return s, nil, err
	}
	for _, f := range slices.Backward(files) { // a later one wins; a program takes the first of two
		text, err := open(f.Path)
		if err != nil {
			if f.Required != nil && !*f.Required {
				continue
			}
			return s, nil, fmt.Errorf("env_file: %w", err)
		}
		values, err := env.file(text)
		if err != nil {
			return s, nil, fmt.Errorf("%s: %w", f.Path, err)
		}
		s.Env = append(s.Env, values...)
	}
	for _, n := range in.Volumes {
		m, err := mount(&n)
		if err != nil {
			return s, nil, err
		}
		if m.ReadOnly {
			notes = append(notes, fmt.Sprintf("/%s can be written, also where the file says it is read only", m.Target))
		}
		s.Mounts = append(s.Mounts, m)
	}
	if in.DependsOn.Kind == yaml.SequenceNode {
		if err := in.DependsOn.Decode(&s.Needs); err != nil {
			return s, nil, fmt.Errorf("depends_on: %w", err)
		}
	}
	if in.DependsOn.Kind == yaml.MappingNode {
		var on map[string]struct {
			Condition string `yaml:"condition"`
			Required  *bool  `yaml:"required"`
		}
		if err := in.DependsOn.Decode(&on); err != nil {
			return s, nil, fmt.Errorf("depends_on: %w", err)
		}
		for _, other := range slices.Sorted(maps.Keys(on)) {
			s.Needs = append(s.Needs, other)
			if on[other].Condition == "service_completed_successfully" {
				s.After = append(s.After, other)
				if r := on[other].Required; r != nil && !*r {
					s.optional = append(s.optional, other)
				}
			} else if on[other].Condition == "service_healthy" {
				s.Ready = append(s.Ready, other)
			}
		}
	}
	return s, notes, nil
}

func clean(name string) string {
	return strings.Trim(strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return -1
	}, name), "-_")
}

func build(n *yaml.Node, env *variables) (*Build, error) {
	switch n.Kind {
	case 0:
		return nil, nil
	case yaml.ScalarNode:
		return &Build{Context: n.Value}, nil
	}
	var b struct {
		Context    string         `yaml:"context"`
		Dockerfile string         `yaml:"dockerfile"`
		Inline     string         `yaml:"dockerfile_inline"`
		Target     string         `yaml:"target"`
		Args       yaml.Node      `yaml:"args"`
		Rest       map[string]any `yaml:",inline"`
	}
	if err := n.Decode(&b); err != nil {
		return nil, fmt.Errorf("build: %w", err)
	}
	if b.Inline != "" {
		return nil, errors.New("build: \"dockerfile_inline\" is not there yet: put it in a file")
	}
	args, err := pairs(&b.Args, env)
	if err != nil {
		return nil, fmt.Errorf("build: args: %w", err)
	}
	if b.Context == "" {
		b.Context = "."
	}
	return &Build{Context: b.Context, Dockerfile: b.Dockerfile, Target: b.Target, Args: args}, nil
}

// words is a command: a list, or a text that is divided as a shell does.
func words(n *yaml.Node) ([]string, error) {
	switch {
	case n.Kind == 0 || n.Tag == "!!null":
		return nil, nil
	case n.Kind == yaml.ScalarNode:
		return Split(n.Value)
	}
	out := []string{}
	err := n.Decode(&out)
	return out, err
}

// Split divides a text into words as a shell does, without anything else a
// shell does.
func Split(text string) ([]string, error) {
	out := []string{}
	var word strings.Builder
	in, quote := false, byte(0)
	for i := 0; i < len(text); i++ {
		c := text[i]
		switch {
		case quote == '\'' && c != quote, quote == '"' && c != quote && c != '\\':
			word.WriteByte(c)
		case quote != 0 && c == quote:
			quote = 0
		case c == '\\':
			if i++; i == len(text) {
				return nil, errors.New("it ends with a backslash")
			}
			if quote == '"' && !strings.ContainsRune("\"\\$`", rune(text[i])) {
				word.WriteByte('\\')
			}
			word.WriteByte(text[i])
			in = true
		case c == '\'' || c == '"':
			quote, in = c, true
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if in {
				out = append(out, word.String())
				word.Reset()
				in = false
			}
		default:
			word.WriteByte(c)
			in = true
		}
	}
	if quote != 0 {
		return nil, fmt.Errorf("a %c without its end", quote)
	}
	if in {
		out = append(out, word.String())
	}
	return out, nil
}

// pairs is a list of NAME=value, or a map. A name without a value takes
// that of this computer, and is left out when there is none.
func pairs(n *yaml.Node, env *variables) ([]string, error) {
	var out []string
	add := func(name, value string, given bool) {
		if !given {
			if value, given = env.get(name); !given {
				return
			}
		}
		out = append(out, name+"="+value)
	}
	switch n.Kind {
	case yaml.SequenceNode:
		var list []string
		if err := n.Decode(&list); err != nil {
			return nil, err
		}
		for _, e := range list {
			name, value, given := strings.Cut(e, "=")
			add(name, value, given)
		}
	case yaml.MappingNode:
		var all map[string]yaml.Node
		if err := n.Decode(&all); err != nil {
			return nil, err
		}
		for _, name := range slices.Sorted(maps.Keys(all)) {
			v := all[name]
			if v.Kind == yaml.AliasNode {
				v = *v.Alias
			}
			if v.Kind != yaml.ScalarNode {
				return nil, fmt.Errorf("%s is no text", name)
			}
			add(name, v.Value, v.Tag != "!!null")
		}
	}
	return out, nil
}

type envFile struct {
	Path     string `yaml:"path"`
	Required *bool  `yaml:"required"`
}

func envFiles(n *yaml.Node) ([]envFile, error) {
	nodes := []*yaml.Node{n}
	switch n.Kind {
	case 0:
		return nil, nil
	case yaml.SequenceNode:
		nodes = n.Content
	}
	var out []envFile
	for _, n := range nodes {
		f := envFile{Path: n.Value}
		if n.Kind == yaml.MappingNode {
			if err := n.Decode(&f); err != nil {
				return nil, fmt.Errorf("env_file: %w", err)
			}
		}
		out = append(out, f)
	}
	return out, nil
}

// EnvFile reads a file of lines NAME=value, such as ".env". A variable in a
// value, unless that is in single quotes, is one of a line before it or of env.
// unset are the variables that neither has.
func EnvFile(text []byte, env func(string) (string, bool)) (values, unset []string, err error) {
	v := &variables{get: env, unset: map[string]bool{}}
	values, err = v.file(text)
	return values, slices.Sorted(maps.Keys(v.unset)), err
}

func (v *variables) file(text []byte) ([]string, error) {
	var out []string
	known := &variables{unset: v.unset, get: func(name string) (string, bool) {
		for _, e := range slices.Backward(out) {
			if n, value, _ := strings.Cut(e, "="); n == name {
				return value, true
			}
		}
		return v.get(name)
	}}
	for i, line := range strings.Split(string(text), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || line[0] == '#' {
			continue
		}
		name, value, ok := strings.Cut(strings.TrimPrefix(line, "export "), "=")
		if name = strings.TrimSpace(name); !ok || name == "" {
			return nil, fmt.Errorf("line %d is not NAME=value", i+1)
		}
		value, err := envValue(strings.TrimSpace(value), known)
		if err != nil {
			return nil, fmt.Errorf("line %d, %s: %w", i+1, name, err)
		}
		out = append(out, name+"="+value)
	}
	return out, nil
}

// envValue is the value of a line: a text in quotes, or up to a comment.
func envValue(text string, env *variables) (string, error) {
	if text == "" || text[0] != '"' && text[0] != '\'' {
		if i := strings.Index(text, " #"); i >= 0 {
			text = strings.TrimSpace(text[:i])
		}
		return lenient(text, env), nil
	}
	end := 1
	for ; end < len(text) && text[end] != text[0]; end++ {
		if text[0] == '"' && text[end] == '\\' {
			end++
		}
	}
	if end >= len(text) {
		return "", errors.New("a quote without its end (a value is on one line)")
	}
	inner := text[1:end]
	if text[0] == '\'' {
		return inner, nil
	}
	return strings.NewReplacer(`\n`, "\n", `\r`, "\r", `\t`, "\t", `\"`, `"`, `\\`, `\`).Replace(lenient(inner, env)), nil
}

// lenient puts the values of variables in a text; a "$" that names nothing,
// as in a password, stands for itself.
func lenient(text string, env *variables) string {
	if got, err := expand(text, env); err == nil {
		return got
	}
	return text
}

func port(n *yaml.Node) (Port, error) {
	var long struct {
		Target    int    `yaml:"target"`
		Published string `yaml:"published"`
		Protocol  string `yaml:"protocol"`
	}
	text := n.Value
	if n.Kind == yaml.MappingNode {
		if err := n.Decode(&long); err != nil {
			return Port{}, fmt.Errorf("ports: %w", err)
		}
		text = strconv.Itoa(long.Target)
		if long.Published != "" {
			text = long.Published + ":" + text
		}
		if long.Protocol != "" {
			text += "/" + long.Protocol
		}
	}
	whole := text
	text, protocol, _ := strings.Cut(text, "/")
	if protocol != "" && protocol != "tcp" {
		return Port{}, fmt.Errorf("the port %q: only tcp", whole)
	}
	parts := strings.Split(text, ":")
	number := func(text string) (int, error) {
		v, err := strconv.ParseUint(text, 10, 16)
		if err != nil || v == 0 {
			return 0, fmt.Errorf("the port %q is not understood (no ranges yet)", whole)
		}
		return int(v), nil
	}
	inside, err := number(parts[len(parts)-1])
	if err != nil {
		return Port{}, err
	}
	p := Port{Host: inside, Container: inside}
	if len(parts) > 1 {
		p.Host, err = number(parts[len(parts)-2]) // an address in front is always this computer's own
	}
	return p, err
}

func mount(n *yaml.Node) (Mount, error) {
	var long struct {
		Type     string `yaml:"type"`
		Source   string `yaml:"source"`
		Target   string `yaml:"target"`
		ReadOnly bool   `yaml:"read_only"`
	}
	if n.Kind == yaml.MappingNode {
		if err := n.Decode(&long); err != nil {
			return Mount{}, fmt.Errorf("volumes: %w", err)
		}
	} else {
		parts := strings.Split(n.Value, ":")
		long.Target = parts[0]
		if len(parts) > 1 {
			long.Source, long.Target = parts[0], parts[1]
			long.ReadOnly = len(parts) > 2 && slices.Contains(strings.Split(parts[2], ","), "ro")
		}
		if strings.HasPrefix(long.Source, ".") || strings.HasPrefix(long.Source, "/") || strings.HasPrefix(long.Source, "~") {
			long.Type = "bind"
		}
	}
	target := path.Clean(long.Target)
	if !strings.HasPrefix(target, "/") || target == "/" {
		return Mount{}, fmt.Errorf("the volume %q: it goes to a path of the container, below \"/\"", long.Target)
	}
	m := Mount{Target: target[1:]}
	switch {
	case long.Type == "tmpfs":
	case long.Type != "" && long.Type != "bind" && long.Type != "volume":
		return Mount{}, fmt.Errorf("a volume of the type %q is not there yet", long.Type)
	case long.Type == "bind" && long.Source == "":
		return Mount{}, fmt.Errorf("the volume for %q has no source", long.Target)
	case long.Type != "bind":
		if m.Volume = long.Source; m.Volume != "" && (strings.ContainsAny(m.Volume, "/\x00") || m.Volume[0] == '.') {
			return Mount{}, fmt.Errorf("the volume %q: that is no name", m.Volume)
		}
	case path.IsAbs(long.Source) || long.Source[0] == '~':
		return Mount{}, fmt.Errorf("the volume %q is a path of this computer outside the folder of the file: no node has it", long.Source)
	default:
		m.Source = path.Clean(long.Source)
	}
	m.ReadOnly = long.ReadOnly && m.Volume != ""
	return m, nil
}

// variables are those that can stand in the file, and which of them stood
// there and were not set.
type variables struct {
	get   func(string) (string, bool)
	unset map[string]bool
}

// plain is the value of a variable that has no other for when it is not set.
func (v *variables) plain(name string) string {
	value, set := v.get(name)
	if !set && v.unset != nil {
		v.unset[name] = true
	}
	if !set {
		return ""
	}
	return value
}

// fill puts the values of variables in all texts.
func fill(n *yaml.Node, env *variables) error {
	if n.Kind == yaml.ScalarNode && strings.Contains(n.Value, "$") {
		text, err := expand(n.Value, env)
		if err != nil {
			return fmt.Errorf("line %d: %w", n.Line, err)
		}
		n.Value = text
		if n.Style == 0 { // ${PORT} without quotes can be a number
			n.Tag = ""
		}
	}
	for _, c := range n.Content {
		if err := fill(c, env); err != nil {
			return err
		}
	}
	return nil
}

func expand(text string, env *variables) (string, error) {
	var out strings.Builder
	letter := func(c byte) bool {
		return c == '_' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9'
	}
	for i := 0; i < len(text); i++ {
		if text[i] != '$' {
			out.WriteByte(text[i])
			continue
		}
		rest := text[i+1:]
		switch {
		case strings.HasPrefix(rest, "$"):
			out.WriteByte('$')
			i++
		case strings.HasPrefix(rest, "{"):
			end, deep := 0, 0
			for j := 0; j < len(rest) && end == 0; j++ {
				switch rest[j] {
				case '{':
					deep++
				case '}':
					if deep--; deep == 0 {
						end = j
					}
				}
			}
			if end == 0 {
				return "", fmt.Errorf("%q has a \"${\" without its end", text)
			}
			value, err := variable(rest[1:end], env, letter)
			if err != nil {
				return "", err
			}
			out.WriteString(value)
			i += end + 1
		default:
			n := 0
			for n < len(rest) && letter(rest[n]) {
				n++
			}
			if n == 0 || rest[0] >= '0' && rest[0] <= '9' {
				return "", fmt.Errorf("%q has a \"$\" that names nothing; write \"$$\" for the sign itself", text)
			}
			out.WriteString(env.plain(rest[:n]))
			i += n
		}
	}
	return out.String(), nil
}

// variable is what stands between "${" and "}".
func variable(text string, env *variables, letter func(byte) bool) (string, error) {
	n := 0
	for n < len(text) && letter(text[n]) {
		n++
	}
	name, rest := text[:n], text[n:]
	value, set := env.get(name)
	orEmpty := strings.HasPrefix(rest, ":")
	if orEmpty {
		rest = rest[1:]
		set = set && value != ""
	}
	if name == "" || rest == "" {
		if name == "" || orEmpty {
			return "", fmt.Errorf("\"${%s}\" is not understood", text)
		}
		return env.plain(name), nil
	}
	other, err := expand(rest[1:], env)
	switch {
	case err != nil:
		return "", err
	case rest[0] == '-' && !set, rest[0] == '+' && set:
		return other, nil
	case rest[0] == '-':
		return value, nil
	case rest[0] == '+':
		return "", nil
	case rest[0] == '?' && set:
		return value, nil
	case rest[0] == '?':
		return "", fmt.Errorf("the variable %s is not set: %s", name, other)
	}
	return "", fmt.Errorf("\"${%s}\" is not understood", text)
}
