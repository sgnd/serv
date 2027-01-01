package node

import (
	"context"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// One log gives one state on every kind of computer: CI runs this on two
// kinds of processors. The value changes only when what a log means does, or
// the version of SQLite, which is written in its files,
// and then nodes of the version before do not agree with those of this one.
func TestOneStateOnEveryComputer(t *testing.T) {
	ctx := context.Background()
	now := uint64(1_699_999_999)
	n := New(&chain.Mem{Now: func() uint64 { now++; return now }}, chain.AppID{1}, chain.Address{2}, nil)
	write := func(entry []byte) {
		t.Helper()
		if _, err := n.Write(ctx, entry); err != nil {
			t.Fatal(err)
		}
	}
	// A queue begins where the number of its entry says. This one is made by the
	// first entry, so the positions in the value below are 0 to 49; those of a
	// later entry are in TestOneStateOfWhatRanOut.
	write(state.EncodeQueuePush("q", []byte("0")))
	for _, sql := range []string{
		"CREATE TABLE m (id INTEGER PRIMARY KEY, a REAL, b REAL, t TEXT, at TEXT, large REAL)",
		"CREATE INDEX by_t ON m (t)",
		`WITH RECURSIVE c (i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM c WHERE i < 500)
			INSERT INTO m SELECT i, i / 7.0, i * 1e10 / 3, printf('%.17g %s', i * 0.1, hex(i)), printf('%e', i / 3.0), i * 1e300 * 1e10 FROM c`,
		"UPDATE m SET a = a * b - round(a, 3), t = t || ' ' || (a * 1.1) WHERE id % 3 = 0",
		"CREATE TABLE s AS SELECT id % 10 AS k, sum(a) AS s, avg(b) AS v, total(a * a) AS q, group_concat(t) AS g FROM m GROUP BY k",
		"DELETE FROM m WHERE id % 11 = 0",
	} {
		write(state.EncodeSQL(sql, nil))
	}
	for i := range 50 {
		write(state.EncodeKVSet(fmt.Sprint("k", i%20), []byte(fmt.Sprint(i))))
		if i > 0 {
			write(state.EncodeQueuePush("q", []byte(fmt.Sprint(i))))
		}
	}
	write(state.EncodeQueuePop("q"))
	if _, err := n.DeploySite(ctx, map[string]File{"index.html": {ContentType: "text/html", Data: make([]byte, 100_000)}}); err != nil {
		t.Fatal(err)
	}
	const want = "3f258808b0a6c58ad510a29cd7446075c7ef4b7b08cf11eb906ce580352a6078"
	root := n.Status().Root
	if got := hex.EncodeToString(root[:]); got != want {
		t.Errorf("the state is %s, want %s", got, want)
	}
}

// One log in which more ran out than one entry takes out gives one state on
// every kind of computer. What goes first, how many, and where a list begins that
// the second entry of the log makes, is in this value: when it changes, nodes of
// the version before do not agree with those of this one.
func TestOneStateOfWhatRanOut(t *testing.T) {
	ctx := context.Background()
	now := uint64(1_700_000_000)
	n := New(&chain.Mem{Now: func() uint64 { return now }}, chain.AppID{1}, chain.Address{2}, nil)
	if _, err := n.Write(ctx, state.EncodeKVSet("first", []byte("v"))); err != nil {
		t.Fatal(err)
	}
	var commands [][][]byte
	say := func(line string) {
		var words [][]byte
		for _, w := range strings.Fields(line) {
			words = append(words, []byte(w))
		}
		commands = append(commands, words)
	}
	for i := range 150 {
		say(fmt.Sprintf("SET z%03d v EX 4", i))
		say(fmt.Sprintf("SET a%03d v EX 5", i))
	}
	for _, line := range []string{"RPUSH l x y", "EXPIRE l 5", "HSET h f v", "EXPIRE h 5", "RPUSH emptied x", "LPOP emptied", "SET stays v"} {
		say(line)
	}
	if _, err := n.Write(ctx, state.EncodeRedis(commands)); err != nil {
		t.Fatal(err)
	}
	now += 5
	if _, err := n.Write(ctx, state.EncodeKVSet("k", []byte("v"))); err != nil { // takes out 256 of 302
		t.Fatal(err)
	}
	// Worked out apart from this code, by a script that hashes the stored form.
	const want = "336515a5c3f2dfe559f1b8bc0bff48abd85816ea067d52f0eda25660f073af5e"
	root := n.Status().Root
	if got := hex.EncodeToString(root[:]); got != want {
		t.Errorf("the state is %s, want %s", got, want)
	}
}
