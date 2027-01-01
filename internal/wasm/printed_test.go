package wasm

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"slices"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

// What an app prints through WASI is told, in the order it was written. The
// app reads its clock after that, which counts its steps, and answers with it:
// it is the same whether somebody listens or not.
func TestWhatAnAppPrints(t *testing.T) {
	fdWrite := imported{"wasi_snapshot_preview1", "fd_write", tI32 + tI32 + tI32 + tI32, tI32}
	var data []byte
	for _, piece := range [][2]uint32{{16, 6}, {22, 5}} { // where each piece is, and its size
		data = binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(data, piece[0]), piece[1])
	}
	data = append(data, "hello you\nx"...)
	code := app([]imported{fdWrite, wasiClock, respond}, data, cat(
		i32c(1), i32c(0), i32c(2), i32c(64), []byte{0x10, 0, 0x1a}, // both pieces to standard output
		i32c(2), i32c(8), i32c(1), i32c(64), []byte{0x10, 0, 0x1a}, // the second to standard error
		i32c(1), i64c(0), i32c(72), []byte{0x10, 1, 0x1a},
		i32c(72), i32c(8), []byte{0x10, 2},
	)...)

	ask := func(output func(state.Printed)) []byte {
		t.Helper()
		m, _ := holding(t, code)
		m.Output = output
		out, err := callAt(m, 200)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	var got []string
	heard := ask(func(p state.Printed) {
		for _, l := range p.Lines {
			got = append(got, fmt.Sprintf("%s %d %s %s", p.Run, p.Seq, l.Stream, l.Text))
		}
	})
	// A line that has no end is one when the run ends.
	want := []string{"request 3 stdout hello you", "request 3 stderr you", "request 3 stdout x", "request 3 stderr x"}
	if !slices.Equal(got, want) {
		t.Errorf("printed %q, want %q", got, want)
	}
	if alone := ask(nil); !bytes.Equal(alone, heard) || len(heard) != 8 {
		t.Errorf("the clock after printing is %x, and %x when nobody listens", heard, alone)
	}
}
