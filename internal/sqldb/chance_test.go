package sqldb

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/ncruces/go-sqlite3"
)

// deepViews reads each from the one before, inside of an expression.
func deepViews(t *testing.T, many, depth int) []byte {
	var image []byte
	var b strings.Builder
	for i := range many {
		from := fmt.Sprintf("v%d", i-1)
		if i == 0 {
			from = "(SELECT 1 a)"
		}
		fmt.Fprintf(&b, "CREATE VIEW v%d AS SELECT %s(SELECT a FROM %s)%s a;", i, strings.Repeat("abs(", depth), from, strings.Repeat(")", depth))
		if b.Len() > 60000 || i == many-1 {
			image, _ = exec(t, image, 1, b.String(), "")
			b.Reset()
		}
	}
	return image
}

// A statement that needs a deeper stack than SQLite has fails as any other,
// and not the node.
func TestNestedTooDeeply(t *testing.T) {
	for _, depth := range []int{1, 25, 450} {
		image := deepViews(t, 900, depth)
		if _, _, err := (Engine{}).Query(image, 1, "SELECT * FROM v899", nil); err == nil {
			t.Errorf("depth %d: a question is answered", depth)
		} else if depth > 1 && !errors.Is(err, ErrDeep) {
			t.Errorf("depth %d: a question fails with %v", depth, err)
		}
		_, _, work, err := Engine{}.Exec(image, 1, "CREATE TABLE y AS SELECT * FROM v899", nil)
		if err == nil || depth > 1 && (!errors.Is(err, ErrDeep) || work == 0) {
			t.Errorf("depth %d: a write fails with %v, for %d", depth, err, work)
		}
		if _, _, _, err := (Engine{}).Columns(image, 1, "SELECT * FROM v899"); err == nil {
			t.Errorf("depth %d: its columns are told", depth)
		}
		if _, _, err := (Engine{}).Query(image, 1, "SELECT * FROM v1", nil); err != nil {
			t.Errorf("depth %d: the first views: %v", depth, err)
		}
	}
}

// After the largest number a row can have, SQLite takes one by chance: here
// the same on every node, and still another each time.
func TestChanceIsTheSameEverywhere(t *testing.T) {
	image, _ := exec(t, nil, 1, "CREATE TABLE t(a); INSERT INTO t(rowid,a) VALUES(9223372036854775807,1)", "")
	for i := range 200 {
		const sql = "INSERT INTO t(a) VALUES(2) RETURNING rowid"
		one, said := exec(t, image, 1, sql, "")
		other, also := exec(t, image, 1, sql, "")
		if !bytes.Equal(one, other) || said != also {
			t.Fatalf("row %d: %s and %s", i, said, also)
		}
		image = one
	}
	if _, _, err := (Engine{}).Query(image, 1, "SELECT uuid()", nil); err == nil {
		t.Error("uuid() is answered")
	}
}

// A new version of SQLite can bring functions whose result depends on the
// computer. Every one is looked at before it goes into this list.
func TestTheFunctionsAreKnown(t *testing.T) {
	db, err := sqlite3.Open(":memory:") // a statement of an app may not ask this
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	stmt, _, err := db.Prepare("SELECT DISTINCT name FROM pragma_function_list ORDER BY 1")
	if err != nil {
		t.Fatal(err)
	}
	defer stmt.Close()
	known := strings.Fields(knownFunctions)
	for stmt.Step() {
		if name := stmt.ColumnText(0); !denied[name] && !slices.Contains(known, name) {
			t.Errorf("%q is new: does its result follow from the log alone?", name)
		}
	}
	if err := stmt.Err(); err != nil {
		t.Fatal(err)
	}
}

const knownFunctions = `
-> ->> abs avg base64 ceil ceiling changes char coalesce concat concat_ws count cume_dist decimal decimal_add
decimal_cmp decimal_exp decimal_mul decimal_pow2 decimal_sub decimal_sum degrees dense_rank first_value floor
format glob group_concat hex ieee754 ieee754_exponent ieee754_from_blob ieee754_from_int ieee754_inc
ieee754_mantissa ieee754_to_blob ieee754_to_int if ifnull iif instr json json_array json_array_insert
json_array_length json_error_position json_extract json_group_array json_group_object json_insert json_object
json_patch json_pretty json_quote json_remove json_replace json_set json_type json_valid jsonb jsonb_array
jsonb_array_insert jsonb_extract jsonb_group_array jsonb_group_object jsonb_insert jsonb_object jsonb_patch
jsonb_remove jsonb_replace jsonb_set lag last_insert_rowid last_value lead length like likelihood likely lower
ltrim match max min nth_value ntile nullif octet_length percent_rank pi printf quote radians rank regexp
regexpi replace round row_number rtrim sign soundex sqlite_compileoption_get sqlite_compileoption_used
sqlite_log sqrt string_agg substr substring subtype sum total total_changes trim trunc typeof unhex unicode
unistr unistr_quote unlikely upper uuid_blob uuid_str zeroblob
`
