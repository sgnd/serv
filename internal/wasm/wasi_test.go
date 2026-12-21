package wasm

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"strings"
	"testing"

	"github.com/sgnd/serv/internal/state"
)

// Functions of WASI the tests import.
var (
	wasiClock  = imported{"wasi_snapshot_preview1", "clock_time_get", tI32 + tI64 + tI32, tI32}
	wasiRandom = imported{"wasi_snapshot_preview1", "random_get", tI32 + tI32, tI32}
	wasiPoll   = imported{"wasi_snapshot_preview1", "poll_oneoff", tI32 + tI32 + tI32 + tI32, tI32}
)

// subscription is a subscription of poll_oneoff to the clock of the call, a
// sleep of timeout nanoseconds, with its userdata.
func subscription(userdata uint64, clock uint32, timeout uint64, absolute bool) []byte {
	s := make([]byte, 48)
	binary.LittleEndian.PutUint64(s, userdata)
	binary.LittleEndian.PutUint32(s[16:], clock)
	binary.LittleEndian.PutUint64(s[24:], timeout)
	if absolute {
		s[40] = 1
	}
	return s
}

// clocks reads the wall clock into 0 and the clock of the call into 8, 16
// random bytes into 16, sleeps a millisecond (the subscription at 64, the
// event at 128, their number at 40), reads the clock of the call again into
// 32, and answers with the 160 bytes from 0.
var clocks = app([]imported{wasiClock, wasiRandom, wasiPoll, respond},
	append(make([]byte, 64), subscription(0x0807060504030201, 1, 1_000_000, false)...),
	cat(
		i32c(0), i64c(0), i32c(0), []byte{0x10, 0, 0x1a},
		i32c(1), i64c(0), i32c(8), []byte{0x10, 0, 0x1a},
		i32c(16), i32c(16), []byte{0x10, 1, 0x1a},
		i32c(64), i32c(128), i32c(1), i32c(40), []byte{0x10, 2, 0x1a},
		i32c(1), i64c(0), i32c(32), []byte{0x10, 0, 0x1a},
		i32c(0), i32c(160), []byte{0x10, 3},
	)...)

// An app that reads the clocks and random bytes and sleeps gets the same on
// every node: the time of the request, the steps it took, the sleep, and bytes
// from the request. The answer of the app by hand is fixed; one of a Go app
// depends on the Go that built it, and is the same on two runtimes.
func TestWASIGivesTheSameEverywhere(t *testing.T) {
	req := state.Request{Time: 1_700_000_000, Payload: []byte("GET /\n")}
	answer := func(t *testing.T, code []byte, req state.Request) []byte {
		t.Helper()
		out, _, err := newTestRuntime(t).run(sha256.Sum256(code), code, req, memStore{})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	t.Run("by hand", func(t *testing.T) {
		out := answer(t, clocks, req)
		if again := answer(t, clocks, req); !bytes.Equal(again, out) {
			t.Errorf("another runtime answered\n%x, the first\n%x", again, out)
		}
		u64 := func(at int) uint64 { return binary.LittleEndian.Uint64(out[at:]) }
		if wall := u64(0); wall/1e9 != req.Time {
			t.Errorf("the wall clock is %d, in the second %d", wall, req.Time)
		}
		if slept := u64(32) - u64(8); slept < 1_000_000 {
			t.Errorf("a sleep of a millisecond moved the clock by %d ns", slept)
		}
		if n, userdata, errno, kind := binary.LittleEndian.Uint32(out[40:]), u64(128), binary.LittleEndian.Uint16(out[136:]), out[138]; n != 1 || userdata != 0x0807060504030201 || errno != 0 || kind != 0 {
			t.Errorf("events %d: userdata %#x, errno %d, kind %d", n, userdata, errno, kind)
		}
		const want = "6c082a36fe9c97179e080000000000004203e2ca8f0abb69ec3fedae723a4762844b0f000000000001000000000000000000000000000000000000000000000001020304050607080000000000000000010000000000000040420f000000000000000000000000000000000000000000000000000000000000000000000000000102030405060708000000000000000000000000000000000000000000000000"
		if got := hex.EncodeToString(out); got != want {
			t.Errorf("answered %s, want %s", got, want)
		}
		other := answer(t, clocks, state.Request{Time: req.Time, Payload: []byte("GET /other\n")})
		if bytes.Equal(other[16:32], out[16:32]) {
			t.Error("another request got the same random bytes")
		}
	})
	t.Run("a Go app", func(t *testing.T) {
		if testing.Short() {
			t.Skip("builds an app")
		}
		code := buildGo(t, "./testdata/sleeper")
		out := answer(t, code, req)
		if again := answer(t, code, req); !bytes.Equal(again, out) {
			t.Errorf("another runtime answered %q, the first %q", again, out)
		}
		if !strings.HasPrefix(string(out), "1700000000 true ") {
			t.Errorf("answered %q: want the time of the request, and a sleep of 60 ms that took as long", out)
		}
	})
}

// Random bytes cost a step for every 16, paid before they are drawn, also
// when the buffer is out of the memory of the app.
func TestRandomBytesAreCharged(t *testing.T) {
	for _, n := range []int64{1000, 60_000, 70_000} {
		r := newTestRuntime(t)
		body, units := callOnce(wasiRandom, i32c(0), i32c(n))
		_, used, err := runUsed(t, r, app([]imported{wasiRandom}, nil, body...), state.Request{}, memStore{})
		if err != nil {
			t.Fatal(err)
		}
		if want := startUnits(nil) + units + (50+n/16)*64; used != want {
			t.Errorf("%d bytes: used %d units, want %d", n, used, want)
		}
	}
}

// What WASI answers an app, which has no files, arguments or environment.
func TestWASIAnswers(t *testing.T) {
	const at = 2048 // where a function writes what it gives
	iov := binary.LittleEndian.AppendUint32(binary.LittleEndian.AppendUint32(nil, 100), 7)
	for _, tc := range []struct {
		name string
		f    imported
		args [][]byte
		want uint32
	}{
		{"no preopened folder", imported{"wasi_snapshot_preview1", "fd_prestat_get", tI32 + tI32, tI32}, [][]byte{i32c(3), i32c(at)}, 8},
		{"no file to open", imported{"wasi_snapshot_preview1", "path_open", tI32 + tI32 + tI32 + tI32 + tI32 + tI64 + tI64 + tI32 + tI32, tI32},
			[][]byte{i32c(3), i32c(0), i32c(0), i32c(0), i32c(0), i64c(0), i64c(0), i32c(0), i32c(at)}, 8},
		{"no signals", imported{"wasi_snapshot_preview1", "proc_raise", tI32, tI32}, [][]byte{i32c(1)}, 52},
		{"no standard input", imported{"wasi_snapshot_preview1", "fd_read", tI32 + tI32 + tI32 + tI32, tI32}, [][]byte{i32c(0), i32c(0), i32c(1), i32c(at)}, 8},
		{"standard output", imported{"wasi_snapshot_preview1", "fd_write", tI32 + tI32 + tI32 + tI32, tI32}, [][]byte{i32c(1), i32c(0), i32c(1), i32c(at)}, 0},
		{"a file not open", imported{"wasi_snapshot_preview1", "fd_write", tI32 + tI32 + tI32 + tI32, tI32}, [][]byte{i32c(5), i32c(0), i32c(1), i32c(at)}, 8},
		{"no arguments", imported{"wasi_snapshot_preview1", "args_sizes_get", tI32 + tI32, tI32}, [][]byte{i32c(at), i32c(at + 4)}, 0},
		{"a clock that is not there", wasiClock, [][]byte{i32c(9), i64c(0), i32c(at)}, 28},
		{"a poll of nothing", wasiPoll, [][]byte{i32c(64), i32c(128), i32c(0), i32c(at)}, 28},
		{"random bytes out of memory", wasiRandom, [][]byte{i32c(65530), i32c(100)}, 21},
		{"a yield", imported{"wasi_snapshot_preview1", "sched_yield", "", tI32}, nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// (i32.store (i32.const 1024) (call f args...)) (call respond (i32.const 1024) (i32.const 4))
			body := cat(i32c(1024), cat(tc.args...), []byte{0x10, 0, 0x36, 2, 0}, i32c(1024), i32c(4), []byte{0x10, 1})
			code := app([]imported{tc.f, respond}, iov, body...)
			out, err := newTestRuntime(t).Run(sha256.Sum256(code), code, state.Request{}, memStore{})
			if err != nil {
				t.Fatal(err)
			}
			if got := binary.LittleEndian.Uint32(out); got != tc.want {
				t.Errorf("answered %d, want %d", got, tc.want)
			}
		})
	}
	t.Run("an exit", func(t *testing.T) {
		code := app([]imported{{"wasi_snapshot_preview1", "proc_exit", tI32, ""}}, nil, cat(i32c(3), []byte{0x10, 0})...)
		_, err := newTestRuntime(t).Run(sha256.Sum256(code), code, state.Request{}, memStore{})
		if err == nil || !strings.Contains(err.Error(), "the app exited with code 3") {
			t.Errorf("ended with %v", err)
		}
	})
}
