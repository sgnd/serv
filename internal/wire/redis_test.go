package wire

import (
	"bufio"
	"bytes"
	"strconv"
	"strings"
	"testing"
)

func FuzzReadRedis(f *testing.F) {
	for _, seed := range []string{command("SET", "k", "v"), "*1\r\n$4\r\nPING\r\n", "*-1\r\n", "*1\r\n$-1\r\n", "GET k\r\n", "*2\r\n$1\r\n"} {
		f.Add([]byte(seed))
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		args, err := ReadRedis(bufio.NewReaderSize(bytes.NewReader(data), 4096))
		if err == nil && (len(args) == 0 || len(args) > redisArgs) {
			t.Errorf("a command of %d words was read", len(args))
		}
	})
}

func command(words ...string) string {
	var b strings.Builder
	b.WriteString("*" + strconv.Itoa(len(words)) + "\r\n")
	for _, w := range words {
		b.WriteString("$" + strconv.Itoa(len(w)) + "\r\n" + w + "\r\n")
	}
	return b.String()
}
