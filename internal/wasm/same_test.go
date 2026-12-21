package wasm

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"math"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

// floats makes NaNs in the ways that differ between processors (0/0, the
// square root of -1, a NaN with a payload, infinity less infinity), and lets
// them out through every way a float can be seen: stores, reinterprets and
// the sign of copysign. Then it reads the clock of the call and random bytes,
// and answers with the 96 bytes from 0.
var floats = func() []byte {
	f64 := func(v float64) []byte { return binary.LittleEndian.AppendUint64([]byte{0x44}, math.Float64bits(v)) }
	f32 := func(v float32) []byte { return binary.LittleEndian.AppendUint32([]byte{0x43}, math.Float32bits(v)) }
	payload := binary.LittleEndian.AppendUint64([]byte{0x44}, 0x7ff4000000000001)
	store64, store32 := []byte{0x39, 3, 0}, []byte{0x38, 2, 0}
	return app([]imported{wasiClock, wasiRandom, respond}, nil, cat(
		i32c(0), f64(0), f64(0), []byte{0xa3}, store64,
		i32c(8), f32(0), f32(0), []byte{0x95}, store32,
		i32c(16), f64(-1), []byte{0x9f}, store64,
		i32c(24), payload, f64(0), []byte{0xa0}, store64,
		i32c(32), f64(0), f64(0), []byte{0xa3, 0xbd, 0x37, 3, 0},
		i32c(40), f64(1), f64(0), f64(0), []byte{0xa3, 0xa6}, store64,
		i32c(48), f32(float32(math.Inf(1))), f32(float32(math.Inf(-1))), []byte{0x92, 0xbc, 0x36, 2, 0},
		i32c(1), i64c(0), i32c(56), []byte{0x10, 0, 0x1a},
		i32c(64), i32c(32), []byte{0x10, 1, 0x1a},
		i32c(0), i32c(96), []byte{0x10, 2},
	)...)
}()

// One log of WebAssembly gives one outcome on every kind of computer: CI runs
// this on two kinds of processors. The answers and errors of apps that make
// NaNs, read the clocks and random bytes, sleep, and call as deep as they may
// and one deeper, go into one hash. The value changes only when what an app
// gets does, and then nodes of the version before do not agree with those of
// this one.
func TestOneOutcomeOfWebAssemblyOnEveryComputer(t *testing.T) {
	r := newTestRuntime(t)
	h := sha256.New()
	for i, code := range [][]byte{floats, clocks, deepTo(167_770), deepTo(167_771)} {
		out, used, err := r.run(sha256.Sum256(code), code, state.Request{Time: 1_700_000_000, Payload: []byte("POST /\n")}, memStore{})
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(out))))
		h.Write(out)
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(used)))
		if err != nil {
			h.Write([]byte(err.Error()))
		}
		t.Logf("app %d: %d units, %v, answer %x", i, used, err, out)
	}
	const want = "6d50ef68f22367db6ecc985ebbd64f77e7b57080603b7af265fc4e898c6b630b"
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		t.Errorf("the outcome is %s, want %s", got, want)
	}
}
