package wire

import (
	"bufio"
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/chain"
	"github.com/sgnd/serv/internal/state"
)

// redisOnly is a Store for Redis commands.
type redisOnly struct {
	Store
	m *state.Machine
}

func (redisOnly) Unpaid() string { return "" }
func (redisOnly) Now() uint64    { return 1 }
func (s redisOnly) Redis(_ context.Context, commands [][][]byte) ([]byte, uint64, error) {
	data := state.EncodeRedis(commands)
	if len(data) > 64<<10 {
		panic("more than an entry holds")
	}
	res, err := s.m.Apply(chain.Entry{Time: 1, Data: data})
	return res.Value, 0, err
}

// A transaction that is full can still be ended, however little room is left.
func TestAFullTransactionEnds(t *testing.T) {
	s := redisOnly{m: &state.Machine{}}
	for _, end := range []string{"EXEC", "DISCARD", "RESET"} {
		for left := range 20 {
			c := &Redis{}
			do := func(words ...string) string {
				var out bytes.Buffer
				w := bufio.NewWriter(&out)
				var all [][]byte
				for _, word := range words {
					all = append(all, []byte(word))
				}
				c.Answer(context.Background(), s, w, all)
				_ = w.Flush()
				return out.String()
			}
			do("WATCH", "w")
			do("MULTI")
			room := redisEntry - c.entry - entry([][]byte{[]byte("SET"), []byte("a"), nil}) - entry([][]byte{[]byte("SET"), []byte("b"), nil})
			half := strings.Repeat("x", 40_000)
			if got := do("SET", "a", half) + do("SET", "b", strings.Repeat("y", room-len(half)-left)); got != "+QUEUED\r\n+QUEUED\r\n" {
				t.Fatalf("%d left: %s", left, got)
			}
			if got := do(end); strings.HasPrefix(got, "-") || c.open {
				t.Errorf("%d left, %s: %.60q", left, end, got)
			}
			if got := do("PING"); got != "+PONG\r\n" {
				t.Errorf("%d left, after %s: %.60q", left, end, got)
			}
		}
	}
}
