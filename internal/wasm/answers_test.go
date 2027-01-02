package wasm

import (
	"crypto/sha256"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

// The Go SDK writes an answer whose content type and headers are one line
// each. For any other the app answers 500 and says why.
func TestTheGoSDKWritesAnswers(t *testing.T) {
	if testing.Short() {
		t.Skip("builds an app")
	}
	const (
		control = "500 text/plain; charset=utf-8\nthe app set a header with a control character\n"
		name    = "500 text/plain; charset=utf-8\nthe app set a header whose name is not letters, digits and hyphens\n"
	)
	code := buildGo(t, "./testdata/answers")
	r := newTestRuntime(t)
	for _, tc := range []struct{ what, answer, want string }{
		{"a type", `{"Type":"text/plain; charset=utf-8"}`, "201 text/plain; charset=utf-8\nhi"},
		{"a type with spaces around it", `{"Type":" a/b "}`, "201 a/b\nhi"},
		{"no type", `{}`, "201\ncontent-type: \n\nhi"},
		{"a header", `{"Type":" a/b","Header":[["X-Num-1"," one "],["location","/é"]]}`, "201\ncontent-type: a/b\nx-num-1: one\nlocation: /é\n\nhi"},
		{"a type of two lines", `{"Type":"a/b\nx-more: 1"}`, control},
		{"a type of two lines, and a header", `{"Type":"a/b\nx-more: 1","Header":[["x-one","1"]]}`, control},
		{"a type that ends its line", `{"Type":"a/b\n"}`, control},
		{"a carriage return in a type", `{"Type":"a/b\r"}`, control},
		{"a zero in a type", `{"Type":"a/b\u0000"}`, control},
		{"a delete in a type", `{"Type":"a/b\u007f"}`, control},
		{"a value of two lines", `{"Type":"a/b","Header":[["x-one","1\nx-two: 2"]]}`, control},
		{"a name of two lines", `{"Type":"a/b","Header":[["x-one: 1\nx-two","2"]]}`, name},
		{"a name with a colon", `{"Type":"a/b","Header":[["x-one: 1","2"]]}`, name},
		{"a name with a space", `{"Type":"a/b","Header":[["x one","1"]]}`, name},
		{"a name that starts with a digit", `{"Type":"a/b","Header":[["1x","1"]]}`, name},
		{"a name that starts with a hyphen", `{"Type":"a/b","Header":[["-x","1"]]}`, name},
		{"no name", `{"Type":"a/b","Header":[["","1"]]}`, name},
	} {
		out, err := r.Run(sha256.Sum256(code), code, state.Request{Payload: []byte("POST /\n" + tc.answer)}, memStore{})
		if err != nil || string(out) != tc.want {
			t.Errorf("%s: answered %q, %v; want %q", tc.what, out, err, tc.want)
		}
	}
}
