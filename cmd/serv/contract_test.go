package main

import (
	"bytes"
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// The output that people, scripts and agents read is a contract: the help
// text, the form of the version, and the errors serv gives before it starts
// any work. The golden files in testdata hold it. A change to one of them is
// a change of the contract: write them anew with
//
//	go test ./cmd/serv -run TestOutput -update
//
// read the difference, and say it in the description of the change.
var updateGolden = flag.Bool("update", false, "write the golden files of the output anew")

// golden compares got with the file testdata/name, or writes it with -update.
func golden(t *testing.T, name, got string) {
	t.Helper()
	file := filepath.Join("testdata", name)
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(file)
	if err != nil {
		t.Fatalf("%v (write it with -update)", err)
	}
	if got != string(want) {
		t.Errorf("the output differs from %s; if the change is meant, run with -update and say so in the change.\ngot:\n%s\nwant:\n%s", file, got, want)
	}
}

// serv help prints the usage on standard output, and serv without a command
// prints the same on standard error and fails.
func TestOutputHelp(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"help"}, &stdout, &stderr); err != nil {
		t.Fatalf("serv help: %v", err)
	}
	if stderr.Len() != 0 {
		t.Errorf("serv help wrote to standard error: %q", stderr.String())
	}
	golden(t, "help.golden", stdout.String())

	stdout.Reset()
	stderr.Reset()
	err := run(t.Context(), nil, &stdout, &stderr)
	if err == nil {
		t.Fatal("serv without a command did not fail")
	}
	if stdout.Len() != 0 {
		t.Errorf("serv without a command wrote to standard output: %q", stdout.String())
	}
	golden(t, "help.golden", stderr.String())
}

// serv version prints one line, v and three numbers: install scripts and
// the agent skill read it.
func TestOutputVersion(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if err := run(t.Context(), []string{"version"}, &stdout, &stderr); err != nil {
		t.Fatalf("serv version: %v", err)
	}
	if !regexp.MustCompile(`^v[0-9]+\.[0-9]+\.[0-9]+\n$`).MatchString(stdout.String()) {
		t.Errorf("serv version printed %q, not one line of the form v1.2.3", stdout.String())
	}
	if stderr.Len() != 0 {
		t.Errorf("serv version wrote to standard error: %q", stderr.String())
	}
}

// The errors serv gives for a wrong command line, before it reads a file,
// dials a chain or makes a key. The context is cancelled, so a case that
// would reach further stops there instead of doing work.
func TestOutputErrors(t *testing.T) {
	t.Setenv("SERV_KEY", "")
	t.Setenv("SERV_READ_KEY", "")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	cases := [][]string{
		{},
		{"nope"},
		{"dev", "-nope"},
		{"dev", "-services", "", "-sql-changes"},
		{"node"},
		{"node", "-rpc", "x", "-sql-changes"},
		{"host"},
		{"run"},
		{"court"},
		{"court", "deploy"},
		{"court", "post"},
		{"rent"},
		{"rent", "status"},
		{"rent", "status", "extra"},
		{"deploy"},
		{"deploy", "-node", "http://127.0.0.1:1", "-chain", "main", "app.wasm"},
		{"deploy", "-chain", "", "app.wasm"},
		{"deploy", "-app", "shop", "app.wasm"},
		{"deploy", "-chain", "main", ""},
		{"deploy", "-chain", "main", "-app", "", "app.wasm"},
		{"deploy", "-chain", "main", "-check", "/health", "app.wasm"},
		{"deploy", "-check", "health", "app.wasm"},
		{"rollback"},
		{"rollback", "-rpc", "x", "-contract", "x", "-app", "shop", "-to", "12"},
		{"rollback", "-rpc", "x", "-contract", "x", "-app", "shop", "-to", ""},
		{"rollback", "shop"},
		{"manifest"},
		{"manifest", "-app", "shop", ""},
		{"manifest", "-app", ""},
		{"verify"},
	}
	var out strings.Builder
	for _, args := range cases {
		err := run(ctx, args, &bytes.Buffer{}, &bytes.Buffer{})
		fmt.Fprintf(&out, "$ %s\n", strings.Join(append([]string{"serv"}, args...), " "))
		if err == nil {
			fmt.Fprintf(&out, "no error\n\n")
			continue
		}
		fmt.Fprintf(&out, "serv: %v\n\n", err)
	}
	golden(t, "errors.golden", out.String())
}

// Every command the usage names is one that serv runs: -h after it is never
// an unknown command.
func TestOutputCommandsOfTheUsageRun(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	commands := usageCommands(t)
	for _, c := range commands {
		err := run(ctx, []string{c, "-h"}, &bytes.Buffer{}, &bytes.Buffer{})
		if err != nil && strings.Contains(err.Error(), "unknown command") {
			t.Errorf("the usage names serv %s, and serv does not know it: %v", c, err)
		}
	}
}

// usageCommands are the commands the usage names, in its order.
func usageCommands(t *testing.T) []string {
	t.Helper()
	var commands []string
	for _, m := range regexp.MustCompile(`(?m)^  serv ([a-z]+)`).FindAllStringSubmatch(usage, -1) {
		if !slices.Contains(commands, m[1]) {
			commands = append(commands, m[1])
		}
	}
	if len(commands) < 10 {
		t.Fatalf("the usage names %d commands: %v; is its form changed?", len(commands), commands)
	}
	return commands
}

// The agent skill teaches agents to use serv. What it names must be there:
// its commands and their flags, its variables, the keys of serv.yaml, the
// files it links to, and the versions it mentions.
func TestTheSkillMatchesTheCommand(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "skills", "serv", "SKILL.md"))
	if err != nil {
		t.Fatal(err)
	}
	skill := string(raw)

	commands := usageCommands(t)
	named := regexp.MustCompile("`serv ([a-z]+)([^`]*)`").FindAllStringSubmatch(skill, -1)
	if len(named) == 0 {
		t.Fatal("the skill names no serv command; is its form changed?")
	}
	for _, m := range named {
		if !slices.Contains(commands, m[1]) {
			t.Errorf("the skill names `serv %s`, which the usage does not have", m[1])
		}
		for _, word := range strings.Fields(m[2]) {
			if strings.HasPrefix(word, "-") && !regexp.MustCompile(`[\[ ]`+regexp.QuoteMeta(word)+`[ \]\n]`).MatchString(usage) {
				t.Errorf("the skill names the flag %s of serv %s, which the usage does not have", word, m[1])
			}
		}
	}

	for _, name := range regexp.MustCompile(`SERV_[A-Z_]+`).FindAllString(skill, -1) {
		if !strings.Contains(usage, name) {
			t.Errorf("the skill names the variable %s, which the usage does not have", name)
		}
	}

	keys := yamlKeys(reflect.TypeOf(config{}))
	token := regexp.MustCompile("`([a-z_]+)(:[^`]*)?`")
	found := 0
	for line := range strings.Lines(skill) {
		for _, m := range token.FindAllStringSubmatch(line, -1) {
			if m[2] == "" && !strings.Contains(line, "`serv.yaml`") {
				continue // a word in backticks is a key of serv.yaml only beside the file's name
			}
			found++
			if !slices.Contains(keys, m[1]) {
				t.Errorf("the skill names the key %q of serv.yaml, which serv does not read (it reads %v)", m[1], keys)
			}
		}
	}
	if found == 0 {
		t.Error("the skill names no key of serv.yaml; is its form changed?")
	}

	links := regexp.MustCompile(`https://github\.com/sgnd/serv/blob/main/([^)\s]+)`).FindAllStringSubmatch(skill, -1)
	for _, m := range links {
		if _, err := os.Stat(filepath.Join("..", "..", filepath.FromSlash(m[1]))); err != nil {
			t.Errorf("the skill links to %s, which is not in the repository: %v", m[1], err)
		}
	}

	have := versionNumbers(t, version)
	for _, m := range regexp.MustCompile(`v([0-9]+\.[0-9]+\.[0-9]+)`).FindAllStringSubmatch(skill, -1) {
		if slices.Compare(versionNumbers(t, m[1]), have) > 0 {
			t.Errorf("the skill names v%s, later than this serv, v%s", m[1], version)
		}
	}
}

// yamlKeys are the names of the yaml tags of a struct, and of the structs in
// it, apps and chain included.
func yamlKeys(t reflect.Type) []string {
	for t.Kind() == reflect.Pointer || t.Kind() == reflect.Map || t.Kind() == reflect.Slice {
		t = t.Elem()
	}
	if t.Kind() != reflect.Struct {
		return nil
	}
	var keys []string
	for i := range t.NumField() {
		f := t.Field(i)
		if name, _, _ := strings.Cut(f.Tag.Get("yaml"), ","); name != "" && name != "-" {
			keys = append(keys, name)
		}
		keys = append(keys, yamlKeys(f.Type)...)
	}
	return keys
}

// versionNumbers are the three numbers of a version such as 0.22.0.
func versionNumbers(t *testing.T, v string) []int {
	t.Helper()
	parts := strings.Split(v, ".")
	if len(parts) != 3 {
		t.Fatalf("%q is not a version of three numbers", v)
	}
	numbers := make([]int, 3)
	for i, p := range parts {
		n, err := strconv.Atoi(p)
		if err != nil {
			t.Fatalf("%q is not a version of three numbers", v)
		}
		numbers[i] = n
	}
	return numbers
}
