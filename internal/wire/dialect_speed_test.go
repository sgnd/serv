package wire

import (
	"strings"
	"testing"
	"time"
)

// No statement of the largest size takes long to translate.
func TestTranslateIsQuick(t *testing.T) {
	for name, sql := range map[string]string{
		"casts":     "SELECT 1" + strings.Repeat("::int", 9000),
		"brackets":  strings.Repeat("(", 24000) + strings.Repeat(")", 24000),
		"defaults":  "CREATE TABLE t (a int" + strings.Repeat(" DEFAULT a::int", 3000) + ")",
		"identity":  "CREATE TABLE t (a int" + strings.Repeat(" GENERATED ALWAYS AS IDENTITY (", 1500) + ")",
		"default (": "CREATE TABLE t (a int" + strings.Repeat(" DEFAULT f(", 4000) + strings.Repeat(")", 4000) + ")",
		"locks":     "SELECT" + strings.Repeat(" FOR UPDATE OF a,b", 2500),
		"kinds":     "SELECT" + strings.Repeat(" a::int(", 5000),
		"wanted":    "INSERT INTO t (a) VALUES " + strings.Repeat("(?1),", 9000),
	} {
		from := time.Now()
		out, _ := translate(sql)
		wanted(sql)
		if took := time.Since(from); took > 300*time.Millisecond || len(out) > 20*len(sql) {
			t.Errorf("%s: %v, %d bytes from %d", name, took, len(out), len(sql))
		}
	}
}
