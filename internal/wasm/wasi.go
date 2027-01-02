package wasm

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"math/rand/v2"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

// serv's own WASI (preview 1), in place of wazero's: what an app reads as the
// time and as random bytes follows from the request and its steps alone, and
// every function has a price. An app has no arguments, no environment and no
// files. What it writes to standard output and standard error is counted, and
// told to who runs the node when they want it. Every other function answers
// that the file is not open (EBADF) or that the function is not there (ENOSYS).
//
// The clock of a call counts a nanosecond a step, and a sleep moves it to its
// alarm, as the clock of the RISC-V machine does. The wall clock is the time
// of the request plus the clock of the call. Random bytes come from a seed of
// the request: the same on every node, and not for secrets.

// The answers of WASI.
const (
	errnoSuccess = 0
	errnoBadf    = 8
	errnoFault   = 21
	errnoInval   = 28
	errnoNosys   = 52
)

// pieceSteps is what each piece of a write of many pieces, and each thing a
// poll waits for, costs besides the call: what each piece of readv and writev
// costs a Linux program (internal/rv/linux.go).
const pieceSteps = 15

// maxSleep is the longest a sleep is taken to last, in nanoseconds.
const maxSleep = 1 << 32 * 1e9

// wasi is what serv's WASI keeps for one call.
type wasi struct {
	skipped uint64        // nanoseconds the clock jumped while the app slept
	random  *rand.ChaCha8 // made at the first random_get, from the request
}

// wasiFunction is a function of WASI that answers an errno: its name, the
// types of its parameters, and what it does once the call is paid for.
type wasiFunction struct {
	name   string
	params string // i for i32, I for i64
	run    func(c *call, m api.Module, args []uint64) uint32
}

func answer(errno uint32) func(*call, api.Module, []uint64) uint32 {
	return func(*call, api.Module, []uint64) uint32 { return errno }
}

var (
	badf  = answer(errnoBadf)
	nosys = answer(errnoNosys)
	none  = answer(errnoSuccess)
)

// wasiFunctions is all of WASI preview 1 but proc_exit, which answers nothing.
var wasiFunctions = []wasiFunction{
	{"args_get", "ii", none},
	{"args_sizes_get", "ii", noSizes},
	{"environ_get", "ii", none},
	{"environ_sizes_get", "ii", noSizes},
	{"clock_res_get", "ii", clockResGet},
	{"clock_time_get", "iIi", clockTimeGet},
	{"fd_advise", "iIIi", badf},
	{"fd_allocate", "iII", badf},
	{"fd_close", "i", badf},
	{"fd_datasync", "i", badf},
	{"fd_fdstat_get", "ii", badf},
	{"fd_fdstat_set_flags", "ii", badf},
	{"fd_fdstat_set_rights", "iII", badf},
	{"fd_filestat_get", "ii", badf},
	{"fd_filestat_set_size", "iI", badf},
	{"fd_filestat_set_times", "iIIi", badf},
	{"fd_pread", "iiiIi", badf},
	{"fd_prestat_get", "ii", badf},
	{"fd_prestat_dir_name", "iii", badf},
	{"fd_pwrite", "iiiIi", badf},
	{"fd_read", "iiii", badf},
	{"fd_readdir", "iiiIi", badf},
	{"fd_renumber", "ii", badf},
	{"fd_seek", "iIii", badf},
	{"fd_sync", "i", badf},
	{"fd_tell", "ii", badf},
	{"fd_write", "iiii", fdWrite},
	{"path_create_directory", "iii", badf},
	{"path_filestat_get", "iiiii", badf},
	{"path_filestat_set_times", "iiiiIIi", badf},
	{"path_link", "iiiiiii", badf},
	{"path_open", "iiiiiIIii", badf},
	{"path_readlink", "iiiiii", badf},
	{"path_remove_directory", "iii", badf},
	{"path_rename", "iiiiii", badf},
	{"path_symlink", "iiiii", badf},
	{"path_unlink_file", "iii", badf},
	{"poll_oneoff", "iiii", pollOneoff},
	{"proc_raise", "i", nosys},
	{"sched_yield", "", none},
	{"random_get", "ii", randomGet},
	{"sock_accept", "iii", badf},
	{"sock_recv", "iiiiii", badf},
	{"sock_send", "iiiii", badf},
	{"sock_shutdown", "ii", badf},
}

func valueTypes(params string) []api.ValueType {
	types := make([]api.ValueType, len(params))
	for i, p := range params {
		types[i] = api.ValueTypeI32
		if p == 'I' {
			types[i] = api.ValueTypeI64
		}
	}
	return types
}

// instantiateWASI makes the module wasi_snapshot_preview1 of rt. Every
// function costs a call of a Linux program first.
func instantiateWASI(ctx context.Context, rt wazero.Runtime) error {
	b := rt.NewHostModuleBuilder("wasi_snapshot_preview1")
	for _, f := range wasiFunctions {
		run := f.run
		b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, m api.Module, stack []uint64) {
			c := current(ctx)
			c.charge(rv.CallSteps)
			stack[0] = uint64(run(c, m, stack))
		}), valueTypes(f.params), []api.ValueType{api.ValueTypeI32}).Export(f.name)
	}
	// proc_exit ends the call, which then fails, as one that traps.
	b.NewFunctionBuilder().WithGoModuleFunction(api.GoModuleFunc(func(ctx context.Context, _ api.Module, stack []uint64) {
		current(ctx).charge(rv.CallSteps)
		panic(fmt.Sprintf("the app exited with code %d", uint32(stack[0])))
	}), valueTypes("i"), nil).Export("proc_exit")
	_, err := b.Instantiate(ctx)
	return err
}

// noSizes tells that there are no arguments, or no variables of the
// environment: none, of no bytes.
func noSizes(_ *call, m api.Module, args []uint64) uint32 {
	if !m.Memory().WriteUint32Le(uint32(args[0]), 0) || !m.Memory().WriteUint32Le(uint32(args[1]), 0) {
		return errnoFault
	}
	return errnoSuccess
}

// clock gives the time of a clock: 0 is the wall clock, and the others count
// from the start of the call.
func (c *call) clock(id uint32) (uint64, bool) {
	now := uint64(int64(c.limit)*unitsPerStep-int64(c.units.Get()))/unitsPerStep + c.skipped
	switch id {
	case 0:
		return c.req.Time*1e9 + now, true
	case 1, 2, 3:
		return now, true
	}
	return 0, false
}

func clockResGet(c *call, m api.Module, args []uint64) uint32 {
	if _, ok := c.clock(uint32(args[0])); !ok {
		return errnoInval
	}
	if !m.Memory().WriteUint64Le(uint32(args[1]), 1) {
		return errnoFault
	}
	return errnoSuccess
}

func clockTimeGet(c *call, m api.Module, args []uint64) uint32 {
	now, ok := c.clock(uint32(args[0]))
	if !ok {
		return errnoInval
	}
	if !m.Memory().WriteUint64Le(uint32(args[2]), now) {
		return errnoFault
	}
	return errnoSuccess
}

// randomGet fills a buffer with bytes of a stream that a seed of the request
// starts. It costs a step for every rv.BytesAStep bytes, paid before.
func randomGet(c *call, m api.Module, args []uint64) uint32 {
	ptr, n := uint32(args[0]), uint32(args[1])
	c.charge(uint64(n) / rv.BytesAStep)
	buf, ok := m.Memory().Read(ptr, n)
	if !ok {
		return errnoFault
	}
	if c.random == nil {
		c.random = rand.NewChaCha8(c.seed())
	}
	_, _ = c.random.Read(buf) // it fills all of buf and never fails
	return errnoSuccess
}

// seed is a hash of all the request is.
func (c *call) seed() [32]byte {
	h := sha256.New()
	h.Write([]byte("serv has no dice"))
	h.Write(binary.BigEndian.AppendUint64(nil, c.req.Time))
	h.Write(c.req.Sender[:])
	h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(c.req.Payload))))
	h.Write(c.req.Payload)
	h.Write(c.req.Headers)
	return [32]byte(h.Sum(nil))
}

// fdWrite takes what is written to standard output and standard error. An app
// sees no sign of whether somebody reads it. Each piece costs pieceSteps, paid
// before.
func fdWrite(c *call, m api.Module, args []uint64) uint32 {
	fd, iovs, count, written := uint32(args[0]), uint32(args[1]), uint32(args[2]), uint32(args[3])
	c.charge(pieceSteps * uint64(count))
	if fd != 1 && fd != 2 {
		return errnoBadf
	}
	// count*8 fits: so many pieces cost more steps than any call has.
	list, ok := m.Memory().Read(iovs, 8*count)
	if !ok {
		return errnoFault
	}
	var total uint32
	for i := range count {
		base, size := binary.LittleEndian.Uint32(list[8*i:]), binary.LittleEndian.Uint32(list[8*i+4:])
		if _, ok := m.Memory().Read(base, size); !ok {
			return errnoFault
		}
		total += size
	}
	if say := state.PrintsTo(c.store); say != nil {
		for i := range count {
			// It is there: it was read above.
			text, _ := m.Memory().Read(binary.LittleEndian.Uint32(list[8*i:]), binary.LittleEndian.Uint32(list[8*i+4:]))
			say(fd == 2, text)
		}
	}
	if !m.Memory().WriteUint32Le(written, total) {
		return errnoFault
	}
	return errnoSuccess
}

// The layout of a subscription and of an event of poll_oneoff.
const (
	subscriptionSize = 48
	eventSize        = 32
	tagClock         = 0
)

// pollOneoff answers a file at once, as not open. When there is none, it
// sleeps: the clock of the call moves to the first alarm, and every clock
// whose alarm has come is an event. Each subscription costs pieceSteps.
func pollOneoff(c *call, m api.Module, args []uint64) uint32 {
	in, out, n, nevents := uint32(args[0]), uint32(args[1]), uint32(args[2]), uint32(args[3])
	c.charge(pieceSteps * uint64(n))
	if n == 0 {
		return errnoInval
	}
	if n > memoryPages<<16/subscriptionSize { // more than the memory holds; below, both products fit
		return errnoFault
	}
	subs, ok := m.Memory().Read(in, subscriptionSize*n)
	events, ok2 := m.Memory().Read(out, eventSize*n)
	if !ok || !ok2 {
		return errnoFault
	}
	ready := uint32(0)
	event := func(sub []byte, errno uint16) {
		e := events[eventSize*ready : eventSize*(ready+1)]
		clear(e)
		copy(e, sub[:8]) // userdata
		binary.LittleEndian.PutUint16(e[8:], errno)
		e[10] = sub[8] // the kind
		ready++
	}
	then := c.monotonicNow()
	alarm := uint64(math.MaxUint64)
	for i := range n {
		sub := subs[subscriptionSize*i : subscriptionSize*(i+1)]
		if sub[8] != tagClock {
			event(sub, errnoBadf)
			continue
		}
		at, ok := c.alarm(sub, then)
		if !ok {
			event(sub, errnoInval)
			continue
		}
		alarm = min(alarm, at)
	}
	if ready == 0 {
		c.skipped += alarm - min(alarm, then)
		now := max(alarm, then)
		for i := range n {
			sub := subs[subscriptionSize*i : subscriptionSize*(i+1)]
			if at, _ := c.alarm(sub, then); at <= now {
				event(sub, errnoSuccess)
			}
		}
	}
	if !m.Memory().WriteUint32Le(nevents, ready) {
		return errnoFault
	}
	return errnoSuccess
}

// monotonicNow is the clock of the call.
func (c *call) monotonicNow() uint64 {
	now, _ := c.clock(1)
	return now
}

// alarm is when the clock of a subscription rings, on the clock of the call,
// which was then when the poll began. A time on the wall clock before the
// request is the start of the call.
func (c *call) alarm(sub []byte, then uint64) (uint64, bool) {
	id := binary.LittleEndian.Uint32(sub[16:])
	timeout := min(binary.LittleEndian.Uint64(sub[24:]), maxSleep)
	absolute := binary.LittleEndian.Uint16(sub[40:])&1 != 0
	switch {
	case id > 3:
		return 0, false
	case !absolute:
		return then + timeout, true
	case id == 0:
		return timeout - min(timeout, c.req.Time*1e9), true
	}
	return timeout, true
}
