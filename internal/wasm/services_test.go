package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"testing"

	logchain "github.com/sgnd/serv/internal/chain" // chain is a helper of price_test.go
	"github.com/sgnd/serv/internal/state"
)

// The imports of the services beside the stored values.
var (
	kvList    = imported{"serv", "kv_list", tI32 + tI32 + tI32 + tI32 + tI32 + tI32, tI64}
	cacheGet  = imported{"serv", "cache_get", tI32 + tI32 + tI32 + tI32, tI64}
	cacheSet  = imported{"serv", "cache_set", tI32 + tI32 + tI32 + tI32 + tI64, ""}
	queuePush = imported{"serv", "queue_push", tI32 + tI32 + tI32 + tI32, ""}
	queuePop  = imported{"serv", "queue_pop", tI32 + tI32 + tI32 + tI32, tI64}
	blobGet   = imported{"serv", "blob_get", tI32 + tI32 + tI32, tI64}
	blobPut   = imported{"serv", "blob_put", tI32 + tI32 + tI32, ""}
)

// counting is a state.Runner that keeps the units of its last call.
type counting struct {
	*Runtime
	used int64
}

func (c *counting) Run(hash [32]byte, code []byte, req state.Request, store state.Store) (out []byte, err error) {
	out, c.used, err = c.run(hash, code, req, store)
	return out, err
}

// deployTime is the time of every entry before the call of a test.
const deployTime = 100

// holding is a machine whose app is code, after the entries given.
func holding(t *testing.T, code []byte, entries ...[]byte) (*state.Machine, *counting) {
	t.Helper()
	r := &counting{Runtime: newTestRuntime(t)}
	m := &state.Machine{Runner: r}
	for _, e := range slices.Concat(state.EncodeApp(code), entries) {
		if _, err := m.Apply(logchain.Entry{Time: deployTime, Data: e}); err != nil {
			t.Fatal(err)
		}
	}
	return m, r
}

// callAt is the entry with the number 3, which calls the app at the second now.
func callAt(m *state.Machine, now uint64) ([]byte, error) {
	res, err := m.Apply(logchain.Entry{Seq: 3, Time: now, Data: state.EncodeCall([]byte("POST /\n"), nil)})
	return res.Value, err
}

// rootOf is the root of a state that holds exactly these values: SHA-256 over
// each key and value in the order of the keys, each after its length.
func rootOf(values map[string]string) logchain.Hash {
	var b []byte
	for _, k := range slices.Sorted(maps.Keys(values)) {
		b = append(binary.AppendUvarint(b, uint64(len(k))), k...)
		b = append(binary.AppendUvarint(b, uint64(len(values[k]))), values[k]...)
	}
	return sha256.Sum256(b)
}

// withApp is values with what a deploy of code keeps.
func withApp(code []byte, values map[string]string) map[string]string {
	sum := sha256.Sum256(code)
	all := maps.Clone(values)
	all["a\x00code"], all["a\x00hash"] = string(code), string(sum[:])
	return all
}

// An app that knows only the calls from before the services leaves the state
// it always left: here every value of it, written out.
func TestAnAppFromBeforeTheServicesIsUnchanged(t *testing.T) {
	// kv_set("a", "value"), kv_set("b", "value"), kv_del("a"), respond("value")
	code := app([]imported{kvSet, kvDel, respond}, []byte("abvalue"), cat(
		i32c(0), i32c(1), i32c(2), i32c(5), []byte{0x10, 0},
		i32c(1), i32c(1), i32c(2), i32c(5), []byte{0x10, 0},
		i32c(0), i32c(1), []byte{0x10, 1},
		i32c(2), i32c(5), []byte{0x10, 2},
	)...)
	m, _ := holding(t, code)
	out, err := callAt(m, 200)
	if err != nil || string(out) != "value" {
		t.Fatalf("answered %q, %v", out, err)
	}
	if want := rootOf(withApp(code, map[string]string{"k\x00b": "value"})); m.Root() != want {
		t.Errorf("the state is %x, want %x", m.Root(), want)
	}
}

// Each call of a service costs a call, its bytes and the values it looks at or
// writes, also when it finds nothing. The steps are written out.
func TestAServiceIsCharged(t *testing.T) {
	first, second := "a/"+strings.Repeat("x", 98), "a/"+strings.Repeat("y", 98)
	sum := sha256.Sum256(make([]byte, 100))
	for _, tc := range []struct {
		name    string
		f       imported
		data    string
		args    [][]byte
		entries [][]byte
		steps   int64
	}{
		{"kv_list of two keys", kvList, first, [][]byte{i32c(0), i32c(2), i32c(0), i32c(0), i32c(1024), i32c(512)},
			[][]byte{state.EncodeKVSet(first, nil), state.EncodeKVSet(second, nil), state.EncodeKVSet("b", nil)}, 50 + 300 + 2*50 + 204/16},
		{"kv_list after the first", kvList, first, [][]byte{i32c(0), i32c(2), i32c(0), i32c(100), i32c(1024), i32c(512)},
			[][]byte{state.EncodeKVSet(first, nil), state.EncodeKVSet(second, nil)}, 50 + 102/16 + 300 + 50 + 102/16},
		{"kv_list of nothing", kvList, first, [][]byte{i32c(0), i32c(2), i32c(0), i32c(0), i32c(1024), i32c(512)}, nil, 50 + 300},
		{"cache_get", cacheGet, first, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(64)},
			[][]byte{state.EncodeCacheSet("a", make([]byte, 100), 1000)}, 50 + 300 + (1+64)/16},
		{"cache_get of what ran out", cacheGet, first, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(64)},
			[][]byte{state.EncodeCacheSet("a", make([]byte, 100), 10)}, 50 + 300},
		{"cache_set", cacheSet, first, [][]byte{i32c(0), i32c(1), i32c(0), i32c(40), i64c(60)}, nil, 50 + 4*300 + 41/4},
		{"queue_push", queuePush, first, [][]byte{i32c(0), i32c(1), i32c(0), i32c(40)}, nil, 50 + 4*300 + 41/4 + 4*300},
		{"queue_pop", queuePop, first, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(100)},
			[][]byte{state.EncodeQueuePush("a", make([]byte, 100))}, 50 + 300 + 2*4*300 + 100/16},
		{"queue_pop into a small buffer", queuePop, first, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(99)},
			[][]byte{state.EncodeQueuePush("a", make([]byte, 100))}, 50 + 300},
		{"queue_pop of nothing", queuePop, first, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(100)}, nil, 50 + 300},
		{"blob_get", blobGet, string(sum[:]), [][]byte{i32c(0), i32c(1024), i32c(64)}, [][]byte{state.EncodeBlobPut(make([]byte, 100))}, 50 + 300 + (32+64)/16},
		{"blob_get of no blob", blobGet, string(sum[:]), [][]byte{i32c(0), i32c(1024), i32c(64)}, nil, 50 + 300 + 32/16},
		{"blob_put", blobPut, first, [][]byte{i32c(0), i32c(40), i32c(1024)}, nil, 50 + 4*300 + (32+40)/4 + 40/4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body, units := callOnce(tc.f, tc.args...)
			m, r := holding(t, app([]imported{tc.f}, []byte(tc.data), body...), tc.entries...)
			if _, err := callAt(m, 200); err != nil {
				t.Fatal(err)
			}
			if want := startUnits([]byte(tc.data)) + units + tc.steps*64; r.used != want {
				t.Errorf("used %d units, want %d: %d steps for the call of the host, want %d", r.used, want, (r.used-startUnits([]byte(tc.data))-units)/64, tc.steps)
			}
		})
	}
}

// A call of a service that is refused fails the call of the app with the
// reason, on an entry as on a question, and what the app wrote before it is
// dropped. The steps are taken before the sizes are looked at.
func TestARefusedServiceFailsTheCall(t *testing.T) {
	const outOfSteps = "the app did not finish in 500000000 steps"
	for _, tc := range []struct {
		name string
		f    imported
		args [][]byte
		want string
	}{
		{"kv_list of a prefix too long", kvList, [][]byte{i32c(0), i32c(257), i32c(0), i32c(0), i32c(1024), i32c(512)}, "at most 256 bytes"},
		{"kv_list after a key too long", kvList, [][]byte{i32c(0), i32c(0), i32c(0), i32c(257), i32c(1024), i32c(512)}, "at most 256 bytes"},
		{"kv_list into a buffer a key may not fit", kvList, [][]byte{i32c(0), i32c(0), i32c(0), i32c(0), i32c(1024), i32c(257)}, "at least 258 bytes"},
		{"kv_list of a prefix outside of the memory", kvList, [][]byte{i32c(65530), i32c(10), i32c(0), i32c(0), i32c(1024), i32c(512)}, "out of range"},
		{"kv_list into a buffer outside of the memory", kvList, [][]byte{i32c(0), i32c(0), i32c(0), i32c(0), i32c(65535), i32c(512)}, "out of range"},
		{"kv_list of sizes that cost more than a request has", kvList, [][]byte{i32c(0), i32c(-1), i32c(0), i32c(-1), i32c(1024), i32c(512)}, outOfSteps},
		{"cache_set of a key with NUL", cacheSet, [][]byte{i32c(0), i32c(2), i32c(0), i32c(1), i64c(60)}, "holds NUL"},
		{"cache_set of a value too long", cacheSet, [][]byte{i32c(0), i32c(1), i32c(0), i32c(48<<10 + 1), i64c(60)}, "above the limit of 49152"},
		{"cache_set for no time", cacheSet, [][]byte{i32c(0), i32c(1), i32c(0), i32c(1), i64c(0)}, "1 second or more"},
		{"cache_set of a size that costs more than a request has", cacheSet, [][]byte{i32c(0), i32c(-1), i32c(0), i32c(1), i64c(60)}, outOfSteps},
		{"queue_push to a name with NUL", queuePush, [][]byte{i32c(0), i32c(2), i32c(0), i32c(1)}, "holds NUL"},
		{"queue_push of a message too long", queuePush, [][]byte{i32c(0), i32c(1), i32c(0), i32c(48<<10 + 1)}, "above the limit of 49152"},
		{"queue_push of a size that costs more than a request has", queuePush, [][]byte{i32c(0), i32c(1), i32c(0), i32c(-1)}, outOfSteps},
		{"queue_pop of a name with NUL", queuePop, [][]byte{i32c(0), i32c(2), i32c(1024), i32c(100)}, "holds NUL"},
		{"queue_pop into a buffer outside of the memory", queuePop, [][]byte{i32c(0), i32c(1), i32c(65535), i32c(100)}, "out of range"},
		{"blob_put of a blob too long", blobPut, [][]byte{i32c(0), i32c(48<<10 + 1), i32c(1024)}, "above the limit of 49152"},
		{"blob_put with its hash outside of the memory", blobPut, [][]byte{i32c(0), i32c(1), i32c(65530)}, "out of range"},
		{"blob_put of a size that costs more than a request has", blobPut, [][]byte{i32c(0), i32c(-1), i32c(1024)}, outOfSteps},
		{"blob_get of a hash outside of the memory", blobGet, [][]byte{i32c(65530), i32c(1024), i32c(64)}, "out of range"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// kv_set("k", "k"), then the call
			body := cat(i32c(0), i32c(1), i32c(0), i32c(1), []byte{0x10, 0}, cat(tc.args...), []byte{0x10, 1})
			if tc.f.results != "" {
				body = append(body, 0x1a)
			}
			m, _ := holding(t, app([]imported{kvSet, tc.f}, []byte("k\x00"), body...), state.EncodeKVSet("there", nil), state.EncodeQueuePush("k", []byte("message")))
			before := m.Root()
			_, err := callAt(m, 200)
			_, asked := m.Query([]byte("GET /\n"), nil, 200)
			for _, err := range []error{err, asked} {
				if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), tc.want) {
					t.Errorf("ended with %v, want %q", err, tc.want)
				}
			}
			if m.Root() != before {
				t.Error("the call changed the state")
			}
		})
	}
}

// One kv_list gives at most 1000 keys, however many there are and however
// large the buffer, and at most what fits; the last key goes on from there.
func TestAListIsBounded(t *testing.T) {
	var entries [][]byte
	for i := range 1002 {
		entries = append(entries, state.EncodeKVSet(fmt.Sprintf("k%04d", i), nil))
	}
	for _, tc := range []struct {
		name        string
		after       string
		size        int64
		keys        int
		first, last string
	}{
		{"a large buffer", "", 60_000, 1000, "k0000", "k0999"},
		{"the rest", "k0999", 60_000, 2, "k1000", "k1001"},
		{"a small buffer", "", 258, 36, "k0000", "k0035"}, // 7 bytes each
		{"nothing left", "k1001", 60_000, 0, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// respond(1024, kv_list("k", after, 1024, size))
			code := app([]imported{kvList, respond}, []byte("k"+tc.after), cat(
				i32c(1024), i32c(0), i32c(1), i32c(1), i32c(int64(len(tc.after))), i32c(1024), i32c(tc.size),
				[]byte{0x10, 0, 0xa7, 0x10, 1})...)
			m, _ := holding(t, code, entries...)
			out, err := callAt(m, 200)
			if err != nil {
				t.Fatal(err)
			}
			var keys []string
			for len(out) > 0 {
				end := 2 + int(binary.LittleEndian.Uint16(out))
				keys, out = append(keys, string(out[2:end])), out[end:]
			}
			if len(keys) != tc.keys || len(keys) > 0 && (keys[0] != tc.first || keys[len(keys)-1] != tc.last) {
				t.Errorf("%d keys, the first of them %q; want %d from %q to %q", len(keys), keys[:min(3, len(keys))], tc.keys, tc.first, tc.last)
			}
		})
	}
}

// be is a number as the state keeps it: 8 bytes, the highest first.
func be(n uint64) string { return string(binary.BigEndian.AppendUint64(nil, n)) }

// Every value of the state after a call that writes to each of the services is
// written out here. CI runs this on two kinds of processors. When it changes,
// nodes of the version before do not agree with those of this one. The same
// call, when it then traps or runs out of steps, leaves nothing.
func TestWhatTheServicesLeave(t *testing.T) {
	const value = "value"
	sum := sha256.Sum256([]byte(value))
	uses := cat(
		i32c(0), i32c(1), i32c(1), i32c(5), i64c(60), []byte{0x10, 0}, // cache_set("k", "value", 60)
		i32c(0), i32c(1), i32c(1), i32c(5), []byte{0x10, 2}, // queue_push("k", "value")
		i32c(0), i32c(1), i32c(0), i32c(1), []byte{0x10, 2}, // queue_push("k", "k")
		i32c(0), i32c(1), i32c(1024), i32c(64), []byte{0x10, 3, 0x1a}, // queue_pop("k"), which takes "value"
		i32c(1), i32c(5), i32c(1024), []byte{0x10, 4}, // blob_put("value")
	)
	want := map[string]string{
		"c\x00k":                   be(260) + value,
		"m\x00k":                   be(3<<32+1) + be(3<<32+2), // the queue began at 3 * 2^32, one was taken
		"q\x00k\x00" + be(3<<32+1): "k",
		"b\x00" + string(sum[:]):   value,
	}
	imports := []imported{cacheSet, kvSet, queuePush, queuePop, blobPut}
	for _, tc := range []struct {
		name string
		then []byte
		err  string
	}{
		{"it ends well", nil, ""},
		{"it traps", []byte{0x00}, "unreachable"},
		{"it runs out of steps", cat(i32c(0), i32c(-1), i32c(0), i32c(-1), []byte{0x10, 1}), "the app did not finish in 500000000 steps"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := app(imports, []byte("k"+value), cat(uses, tc.then)...)
			m, _ := holding(t, code)
			before := m.Root()
			_, err := callAt(m, 200)
			if tc.err != "" {
				if !errors.Is(err, state.ErrAppFailed) || !strings.Contains(err.Error(), tc.err) {
					t.Errorf("ended with %v, want %q", err, tc.err)
				}
				if m.Root() != before {
					t.Error("a call that failed changed the state")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got, want := m.Root(), rootOf(withApp(code, want)); got != want {
				t.Errorf("the state is %x, want %x", got, want)
			}
			// A question writes nothing.
			after := m.Root()
			if _, err := m.Query([]byte("GET /\n"), nil, 300); err != nil || m.Root() != after {
				t.Errorf("a question: %v, changed the state: %v", err, m.Root() != after)
			}
		})
	}
}

// reads are the calls that give a value by its name. stores are the entries
// that keep value under each of the names, and data is the memory the names are
// in. The arguments of a call are its names, the buffer and its size.
func reads(value []byte) (data string, stores [][]byte, calls []valueRead) {
	sum := sha256.Sum256(value)
	return "k" + string(sum[:]),
		[][]byte{state.EncodeKVSet("k", value), state.EncodeCacheSet("k", value, 1000), state.EncodeBlobPut(value)},
		[]valueRead{
			{"kv_get", kvGet, [][]byte{i32c(0), i32c(1)}},
			{"cache_get", cacheGet, [][]byte{i32c(0), i32c(1)}},
			{"blob_get", blobGet, [][]byte{i32c(1)}},
		}
}

type valueRead struct {
	name  string
	f     imported
	names [][]byte
}

// A value is handed to an app as it is held: the host makes no copy of its own.
// With an empty buffer the app gets the length alone, and the bytes that 500
// calls allocate stay far below those of 500 values.
func TestAValueIsHandedWithoutACopy(t *testing.T) {
	const calls, most = 500, 4 << 20 // 500 values of 48 KiB are 24 MB
	data, stores, all := reads(make([]byte, state.MaxValue))
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			body, _ := callOnce(c.f, append(slices.Clone(c.names), i32c(1024), i32c(0))...)
			m, _ := holding(t, app([]imported{c.f}, []byte(data), bytes.Repeat(body, calls)...), stores...)
			ask := func() {
				if _, err := m.Query([]byte("GET /\n"), nil, 200); err != nil {
					t.Fatal(err)
				}
			}
			ask() // compiles the code
			var before, after runtime.MemStats
			runtime.ReadMemStats(&before)
			ask()
			runtime.ReadMemStats(&after)
			if got := after.TotalAlloc - before.TotalAlloc; got > most {
				t.Errorf("%d calls allocated %d bytes, want at most %d", calls, got, most)
			}
		})
	}
}

// What an app does with its buffer does not reach the value it was filled
// from: neither the state nor the next read sees it.
func TestAnAppCannotChangeAValueInItsBuffer(t *testing.T) {
	data, stores, all := reads([]byte("value"))
	for _, c := range all {
		t.Run(c.name, func(t *testing.T) {
			into := func(ptr int64) []byte {
				body, _ := callOnce(c.f, append(slices.Clone(c.names), i32c(ptr), i32c(64))...)
				return body
			}
			code := app([]imported{c.f, respond}, []byte(data), cat(
				into(1024), i32c(1024), i32c('X'), []byte{0x3a, 0, 0}, // i32.store8 over the first byte
				into(2048), i32c(2048), i32c(5), []byte{0x10, 1},
			)...)
			m, _ := holding(t, code, stores...)
			before := m.Root()
			out, err := callAt(m, 200)
			if err != nil || string(out) != "value" {
				t.Errorf("read again: %q, %v", out, err)
			}
			if m.Root() != before {
				t.Error("the state changed")
			}
		})
	}
}

// BenchmarkPriceOfServices tells what a step of each call of a service takes,
// in ns, with short and with long values, beside 10,000 stored ones. A step is
// about 10 ns; no work may take more than twice that. Run it on a quiet machine
// before a release, and change a price in internal/state/price.go or in the
// call when one breaks the rule.
//
//	go test -run xxx -bench PriceOfServices ./internal/wasm
func BenchmarkPriceOfServices(b *testing.B) {
	const calls, long = 500, state.MaxValue
	rt, err := New(b.Context())
	if err != nil {
		b.Fatal(err)
	}
	defer func() { _ = rt.Close(context.Background()) }() // nothing to do about a failed close in a benchmark
	sum := sha256.Sum256(make([]byte, long))
	entries := [][]byte{state.EncodeKVSet("s", make([]byte, long)), state.EncodeCacheSet("k", make([]byte, long), 1000), state.EncodeBlobPut(make([]byte, long))}
	for i := range 10_000 {
		entries = append(entries, state.EncodeKVSet(fmt.Sprintf("k%06d", i), nil))
	}
	for range calls {
		entries = append(entries, state.EncodeQueuePush("k", make([]byte, long)), state.EncodeQueuePush("s", nil))
	}
	data := "ks" + string(sum[:])
	for _, c := range []struct {
		name string
		f    imported
		args [][]byte
	}{
		{"kv_list", kvList, [][]byte{i32c(0), i32c(1), i32c(0), i32c(0), i32c(1024), i32c(60_000)}},
		{"kv_get long into no buffer", kvGet, [][]byte{i32c(1), i32c(1), i32c(1024), i32c(0)}},
		{"cache_get long into no buffer", cacheGet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(0)}},
		{"blob_get long into no buffer", blobGet, [][]byte{i32c(2), i32c(1024), i32c(0)}},
		{"cache_get long", cacheGet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(long)}},
		{"cache_get of nothing", cacheGet, [][]byte{i32c(1), i32c(1), i32c(1024), i32c(long)}},
		{"cache_set long", cacheSet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(long), i64c(60)}},
		{"cache_set short", cacheSet, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(1), i64c(60)}},
		{"queue_push long", queuePush, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(long)}},
		{"queue_push short", queuePush, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(1)}},
		{"queue_pop long", queuePop, [][]byte{i32c(0), i32c(1), i32c(1024), i32c(long)}},
		{"queue_pop short", queuePop, [][]byte{i32c(1), i32c(1), i32c(1024), i32c(long)}},
		{"blob_get long", blobGet, [][]byte{i32c(2), i32c(1024), i32c(long)}},
		{"blob_put long", blobPut, [][]byte{i32c(1024), i32c(long), i32c(60_000)}},
		{"blob_put short", blobPut, [][]byte{i32c(1024), i32c(1), i32c(60_000)}},
	} {
		b.Run(strings.ReplaceAll(c.name, " ", "_"), func(b *testing.B) {
			body, _ := callOnce(c.f, c.args...)
			r := &counting{Runtime: rt}
			m := &state.Machine{Runner: r}
			for _, e := range slices.Concat(state.EncodeApp(app([]imported{c.f}, []byte(data), bytes.Repeat(body, calls)...)), entries) {
				if _, err := m.Apply(logchain.Entry{Time: deployTime, Data: e}); err != nil {
					b.Fatal(err)
				}
			}
			var used int64
			for b.Loop() {
				if _, err := m.Query([]byte("GET /\n"), nil, deployTime); err != nil { // its writes are dropped
					b.Fatal(err)
				}
				used += r.used
			}
			perStep := float64(b.Elapsed().Nanoseconds()) / (float64(used) / unitsPerStep)
			b.ReportMetric(perStep, "ns/step")
			if perStep > 20 {
				b.Errorf("a step takes %.1f ns", perStep)
			}
		})
	}
}
