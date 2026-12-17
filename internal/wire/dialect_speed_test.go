package wire

import (
	"strings"
	"testing"
)

// The work that is counted for a statement has to be about what it takes:
// 10 ns a step.
func BenchmarkTranslate(b *testing.B) {
	for name, sql := range map[string]string{
		"casts":    "SELECT " + strings.Repeat("a::int, ", 10_000) + "1 FROM t",
		"nested":   "SELECT " + strings.Repeat("(", 3000) + "a" + strings.Repeat(")::int", 150) + strings.Repeat(")", 2850) + " FROM t",
		"brackets": "SELECT " + strings.Repeat("(", 40_000) + strings.Repeat(")", 40_000),
		"values":   "INSERT INTO t (a, b) VALUES " + strings.Repeat("(1, 'x'), ", 10_000) + "(1, 2)",
	} {
		b.Run(name, func(b *testing.B) {
			for b.Loop() {
				out, _ := translate(sql)
				r := newReader(out)
				r.sources()
				_ = r.inserted(func(int, int, column) error { return nil })
			}
			b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N)/float64(len(sql)), "ns/byte")
		})
	}
}
