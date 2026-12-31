package cgi

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/sqldb"
)

// An app in Python brings all modules it compiled, also those above 64 KiB,
// which are kept in blocks. One that is missing is compiled anew at every
// start, and a start on a node may not take that long.
func TestLargeModulesAreBroughtAlong(t *testing.T) {
	modules, _, end, err := Compiled(context.Background(), built(t, "./testdata/compiles"), sqldb.Engine{})
	if err != nil || !strings.Contains(end, "it ended with code 0") {
		t.Fatalf("%s, %v", end, err)
	}
	const small, large = "lib/__pycache__/small.cpython-313.pyc", "lib/__pycache__/large.cpython-313.pyc"
	if names := slices.Sorted(maps.Keys(modules)); !slices.Equal(names, []string{large, small}) {
		t.Errorf("the modules are %q", names)
	}
	if got := string(modules[small]); got != "small" {
		t.Errorf("the small one holds %q", got)
	}
	if want := strings.Repeat("0123456789abcdef", 10_000); string(modules[large]) != want {
		t.Errorf("the large one has %d bytes, not the %d that were written, or others", len(modules[large]), len(want))
	}
}
