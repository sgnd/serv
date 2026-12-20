// Package wasm runs app code: a WebAssembly module that exports serv_call and
// talks to serv through the imports of module "serv". Every call gets a new
// instance with nothing but those imports and a fixed clock and random
// source, so the answer depends only on the code, the request and the store.
package wasm

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"github.com/tetratelabs/wazero/imports/wasi_snapshot_preview1"

	"github.com/sgnd/serv/internal/state"
)

const (
	memoryPages = 4096    // 256 MiB per call
	maxResponse = 4 << 20 // bytes an app may answer with
	notFound    = -1      // kv_get: no such key
)

// queryTime is how long an app may take for a question. Only this node
// answers it, so a clock may end it. What changes the state has no such
// limit: every node has to come to the same end.
var queryTime = 10 * time.Second

// Runtime is a state.Runner. It is safe for concurrent use.
type Runtime struct {
	entries *engine
	// Questions have an engine of their own: what lets a clock end the code
	// also makes it take more of the stack, and at which depth a call of an
	// entry fails is part of its outcome.
	questions *engine
}

// engine compiles code and runs it.
type engine struct {
	rt wazero.Runtime

	// mu guards the fields below and the running and used of every module in
	// compiled. It is held to look up, to store and to forget, and never while
	// code compiles: a compile of one app must not hold up the others.
	mu       sync.Mutex
	compiled map[[32]byte]*module
	bytes    int // the WebAssembly of everything in compiled
	uses     uint64
}

// The code of at most maxCompiled apps, and at most maxCompiledBytes of
// WebAssembly, is kept compiled. Code that runs is never forgotten, so while
// calls run the engine may hold more.
const (
	maxCompiled      = 64
	maxCompiledBytes = 256 << 20
)

// module is the code of one app. It is in engine.compiled from the moment its
// compile begins, so a call that needs the same code finds it and waits for
// the compile instead of making a second one.
type module struct {
	// The compiled code and err are written once, under the lock, before done is
	// closed, and read by anyone only after done is closed. A module that failed
	// to compile is not in engine.compiled any more.
	wazero.CompiledModule
	err  error
	done chan struct{}
	// broke is what the compile panicked with, when it did: written before done
	// is closed, like err. Every call that waited panics with it too, so all of
	// them end the way the call that compiled ends.
	broke any

	size    int    // bytes of WebAssembly, counted in engine.bytes
	running int    // calls that hold it, and its own compile while that runs
	used    uint64 // the larger the later
}

// call is what the host functions of one running instance work on.
type call struct {
	req      state.Request
	store    state.Store
	response []byte
	result   []byte // the answer of the last SQL statement, or its error
}

type callKey struct{}

// firstRuntime lets the first runtime of the process be made alone. wazero
// keeps its version in a variable that its first runtime sets and every runtime
// reads, without a lock. Each writer stores the same text and serv has no file
// cache that the text is used for, so no result can change; the race detector
// reports it when two apps of a host start together.
var firstRuntime sync.Once

// New makes a runtime. It is safe to call at the same time from many goroutines.
func New(ctx context.Context) (r *Runtime, err error) {
	first := false
	firstRuntime.Do(func() {
		first = true
		r, err = newRuntime(ctx)
	})
	if !first {
		r, err = newRuntime(ctx)
	}
	return r, err
}

func newRuntime(ctx context.Context) (*Runtime, error) {
	config := wazero.NewRuntimeConfig().WithMemoryLimitPages(memoryPages)
	entries, err := newEngine(ctx, config)
	if err != nil {
		return nil, err
	}
	questions, err := newEngine(ctx, config.WithCloseOnContextDone(true))
	if err != nil {
		return nil, errors.Join(err, entries.rt.Close(ctx))
	}
	return &Runtime{entries, questions}, nil
}

func newEngine(ctx context.Context, config wazero.RuntimeConfig) (*engine, error) {
	rt := wazero.NewRuntimeWithConfig(ctx, config)
	r := &engine{rt: rt, compiled: make(map[[32]byte]*module)}
	if _, err := wasi_snapshot_preview1.Instantiate(ctx, rt); err != nil {
		return nil, errors.Join(fmt.Errorf("setting up WASI: %w", err), rt.Close(ctx))
	}
	b := rt.NewHostModuleBuilder("serv")
	b.NewFunctionBuilder().WithFunc(hostRequest).Export("request")
	b.NewFunctionBuilder().WithFunc(hostHeaders).Export("headers")
	b.NewFunctionBuilder().WithFunc(hostRespond).Export("respond")
	b.NewFunctionBuilder().WithFunc(hostNow).Export("now")
	b.NewFunctionBuilder().WithFunc(hostSender).Export("sender")
	b.NewFunctionBuilder().WithFunc(hostKVGet).Export("kv_get")
	b.NewFunctionBuilder().WithFunc(hostKVSet).Export("kv_set")
	b.NewFunctionBuilder().WithFunc(hostKVDel).Export("kv_del")
	b.NewFunctionBuilder().WithFunc(hostSQL).Export("sql")
	b.NewFunctionBuilder().WithFunc(hostSQLResult).Export("sql_result")
	if _, err := b.Instantiate(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("setting up the serv imports: %w", err), rt.Close(ctx))
	}
	return r, nil
}

func (r *Runtime) Close(ctx context.Context) error {
	return errors.Join(r.entries.rt.Close(ctx), r.questions.rt.Close(ctx))
}

// Run implements state.Runner.
func (r *Runtime) Run(codeHash [32]byte, code []byte, req state.Request, store state.Store) (out []byte, err error) {
	e := r.entries
	if req.Query {
		e = r.questions
	}
	compiled, err := e.compile(codeHash, code)
	if err != nil {
		return nil, err
	}
	defer e.leave(compiled)
	c := &call{req: req, store: store}
	ctx := context.WithValue(context.Background(), callKey{}, c)
	if req.Query {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, queryTime)
		defer cancel()
	}
	// No name: instances of one module may run side by side. _initialize is
	// the start function of a WASI reactor; a module without one is fine.
	mod, err := e.rt.InstantiateModule(ctx, compiled.CompiledModule, wazero.NewModuleConfig().WithName("").WithStartFunctions("_initialize"))
	if err != nil {
		return nil, fmt.Errorf("starting the app: %w", err)
	}
	defer func() { err = errors.Join(err, mod.Close(ctx)) }()
	fn := mod.ExportedFunction("serv_call")
	if fn == nil {
		return nil, errors.New("app does not export serv_call")
	}
	if _, err := fn.Call(ctx); err != nil {
		return nil, fmt.Errorf("running the app: %w", err)
	}
	return c.response, nil
}

// compile gives the code to run; leave has to follow. The first call that needs
// code which is not there compiles it itself, outside the lock; a call for the
// same code that comes meanwhile waits for that compile and gets its result. A
// compile that fails leaves nothing, so the next call tries again.
func (r *engine) compile(hash [32]byte, code []byte) (*module, error) {
	m, mine, err := r.enter(hash, len(code))
	if err != nil {
		return nil, err
	}
	if mine {
		r.build(hash, m, code)
	}
	<-m.done
	if m.broke != nil {
		panic(m.broke)
	}
	if m.err != nil {
		return nil, m.err
	}
	return m, nil
}

// enter holds the code of hash for a call. When there is none yet it adds an
// entry that the caller has to build (mine), after it has made room: of the
// code that does not run, what was not used for the longest time is forgotten,
// until the entry fits the limits. The oldest is a single one, whatever order
// the map is read in, because every call has its own value of used.
func (r *engine) enter(hash [32]byte, size int) (*module, bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.uses++
	if m, ok := r.compiled[hash]; ok {
		m.running++
		m.used = r.uses
		return m, false, nil
	}
	for len(r.compiled) >= maxCompiled || r.bytes+size > maxCompiledBytes {
		var old [32]byte
		var least *module
		for h, c := range r.compiled {
			if c.running == 0 && (least == nil || c.used < least.used) {
				old, least = h, c
			}
		}
		if least == nil {
			break
		}
		delete(r.compiled, old)
		r.bytes -= least.size
		// Quick: it only lets go of wazero's hold on the code, and no call has it.
		if err := least.Close(context.Background()); err != nil {
			return nil, false, fmt.Errorf("forgetting the code of an app: %w", err)
		}
	}
	m := &module{done: make(chan struct{}), size: size, running: 1, used: r.uses}
	r.compiled[hash] = m
	r.bytes += size
	return m, true, nil
}

// build compiles the code of m, which enter made, and ends the compile for
// everyone that waits.
func (r *engine) build(hash [32]byte, m *module, code []byte) {
	ended := false
	defer func() {
		if ended {
			return
		}
		// CompileModule panicked. Nobody waits for ever, and the calls that
		// wait get the same panic as this one: a panic of this kind stops the
		// node, and none of them may answer as if only the app had failed.
		m.broke = recover()
		r.end(hash, m, nil, errors.New("the compile of the app code did not end"))
		if m.broke != nil {
			panic(m.broke)
		}
	}()
	cm, err := r.rt.CompileModule(context.Background(), code)
	ended = true
	if err != nil {
		err = fmt.Errorf("app code is not a valid WebAssembly module: %w", err)
	}
	r.end(hash, m, cm, err)
}

// end gives the result of a compile to m and wakes up the calls that wait for
// it. A compile that failed is forgotten: those calls get its error, and a call
// that comes later makes a new entry.
func (r *engine) end(hash [32]byte, m *module, cm wazero.CompiledModule, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m.CompiledModule, m.err = cm, err
	if err != nil {
		delete(r.compiled, hash)
		r.bytes -= m.size
	}
	close(m.done)
}

func (r *engine) leave(m *module) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m.running--
}

// The host functions. A panic here stops the app; wazero turns it into the
// error of the call, and the state machine then drops the call's writes.

func current(ctx context.Context) *call { return ctx.Value(callKey{}).(*call) }

func read(m api.Module, ptr, size uint32) []byte {
	b, ok := m.Memory().Read(ptr, size)
	if !ok {
		panic(fmt.Sprintf("app passed memory out of range: %d bytes at %d", size, ptr))
	}
	return b
}

// fill copies as much of v as fits into the app's buffer and returns the
// full length, so the app can ask again with a larger buffer.
func fill(m api.Module, ptr, size uint32, v []byte) int64 {
	n := min(uint32(len(v)), size)
	if !m.Memory().Write(ptr, v[:n]) {
		panic(fmt.Sprintf("app passed a buffer out of range: %d bytes at %d", size, ptr))
	}
	return int64(len(v))
}

func hostRequest(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	return fill(m, ptr, size, current(ctx).req.Payload)
}

// hostHeaders gives the headers of the request: "name: value" lines.
func hostHeaders(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	return fill(m, ptr, size, current(ctx).req.Headers)
}

func hostRespond(ctx context.Context, m api.Module, ptr, size uint32) {
	if size > maxResponse {
		panic(fmt.Sprintf("answer of %d bytes is above the limit of %d", size, maxResponse))
	}
	current(ctx).response = append([]byte(nil), read(m, ptr, size)...)
}

func hostNow(ctx context.Context) int64 { return int64(current(ctx).req.Time) }

func hostSender(ctx context.Context, m api.Module, ptr uint32) {
	c := current(ctx)
	fill(m, ptr, uint32(len(c.req.Sender)), c.req.Sender[:])
}

func hostKVGet(ctx context.Context, m api.Module, kptr, klen, ptr, size uint32) int64 {
	v, ok := current(ctx).store.Get(string(read(m, kptr, klen)))
	if !ok {
		return notFound
	}
	return fill(m, ptr, size, v)
}

func hostKVSet(ctx context.Context, m api.Module, kptr, klen, vptr, vlen uint32) {
	if err := current(ctx).store.Set(string(read(m, kptr, klen)), read(m, vptr, vlen)); err != nil {
		panic(err.Error())
	}
}

func hostKVDel(ctx context.Context, m api.Module, kptr, klen uint32) {
	if err := current(ctx).store.Del(string(read(m, kptr, klen))); err != nil {
		panic(err.Error())
	}
}

// hostSQL runs one SQL request of the app: statements that write (write is
// not 0) or one statement that reads. args is a JSON array, or empty. It
// returns the length of the answer, which the app then fetches with
// sql_result; a failure is told as -1 minus the length of its text. What a
// statement writes is kept only when the call is.
func hostSQL(ctx context.Context, m api.Module, write, sptr, slen, aptr, alen uint32) int64 {
	c := current(ctx)
	sql, ok := c.store.(state.SQLStore)
	if !ok {
		c.result = []byte("this app has no SQL service")
		return -1 - int64(len(c.result))
	}
	var err error
	statement, args := string(read(m, sptr, slen)), bytes.Clone(read(m, aptr, alen))
	if write != 0 {
		c.result, err = sql.SQLExec(statement, args)
	} else {
		c.result, err = sql.SQLQuery(statement, args)
	}
	if err != nil {
		c.result = []byte(err.Error())
		return -1 - int64(len(c.result))
	}
	return int64(len(c.result))
}

// hostSQLResult gives the answer, or the error, of the last hostSQL.
func hostSQLResult(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	return fill(m, ptr, size, current(ctx).result)
}
