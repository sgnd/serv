// Package wasm runs app code: a WebAssembly module that exports serv_call and
// talks to serv through the imports of module "serv" and serv's own WASI.
// Every call gets a new instance of the code as meter rewrote it, so that it
// counts its steps: the answer, the steps it takes and where it stops depend
// only on the code, the request and the store, on every computer.
package wasm

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"sync"

	"github.com/tetratelabs/wazero"
	"github.com/tetratelabs/wazero/api"
	"golang.org/x/sys/cpu"

	"github.com/sgnd/serv/internal/rv"
	"github.com/sgnd/serv/internal/state"
)

const (
	memoryPages = 2048    // 128 MiB per call, as a Linux server has
	maxResponse = 4 << 20 // bytes an app may answer with
	maxKeys     = 1000    // keys one kv_list gives
	notFound    = -1      // no such value
)

// The ways a call stops that serv tells apart from a failure of the app's own.
var errTooDeep = errors.New("the app calls deeper than it may")

func outOfSteps(limit uint64) error {
	return fmt.Errorf("the app did not finish in %d steps", limit)
}

// callName is the export that answers a request.
const callName = "serv_call"

// Runtime is a state.Runner. It is safe for concurrent use. It compiles code
// and runs it, an entry and a question alike.
//
// The code of each app has a wazero runtime of its own, which goes when the
// code is forgotten. wazero keeps every function type a runtime was given
// until that runtime closes, and a runtime holds at most 2^27 of them. So a
// runtime holds the types of one module alone (maxTypes), on every node alike,
// and lets them go with it.
type Runtime struct {
	// engine makes the runtime of the code of one app (newEngine).
	engine func(context.Context) (wazero.Runtime, error)

	// mu guards the fields below and the running and used of every module in
	// compiled. It is held to look up, to store and to forget, and never while
	// code compiles: a compile of one app must not hold up the others.
	mu       sync.Mutex
	compiled map[[32]byte]*module
	bytes    int // the WebAssembly of everything in compiled
	uses     uint64
	closed   bool // Close ran: a compile that ends after it keeps nothing
}

// The code of at most maxCompiled apps, and at most maxCompiledBytes of
// WebAssembly, is kept compiled. Code that runs is never forgotten, so while
// calls run the runtime may hold more.
const (
	maxCompiled      = 64
	maxCompiledBytes = 256 << 20
)

// module is the code of one app. It is in Runtime.compiled from the moment its
// compile begins, so a call that needs the same code finds it and waits for
// the compile instead of making a second one.
type module struct {
	// The runtime, the compiled code, start and err are written once, under
	// the lock, before done is closed, and read by anyone only after done is
	// closed. A module that failed to compile is not in Runtime.compiled any
	// more, and its runtime is closed.
	rt wazero.Runtime // of this code alone; closing it forgets the code
	wazero.CompiledModule
	start uint64 // steps an instance costs before its code runs
	err   error
	done  chan struct{}
	// broke is what the compile panicked with, when it did: written before done
	// is closed, like err. Every call that waited panics with it too, so all of
	// them end the way the call that compiled ends.
	broke any

	size    int    // bytes of WebAssembly, counted in Runtime.bytes
	running int    // calls that hold it, and its own compile while that runs
	used    uint64 // the larger the later
}

// call is what the host functions of one running instance work on. Each call
// has an instance of its own, and so a counter of its own.
type call struct {
	req      state.Request
	store    state.Store
	limit    uint64 // the most steps it may take, at most state.MigrateSteps
	response []byte
	result   []byte            // the answer of the last SQL statement, or its error
	units    api.MutableGlobal // the units left, the counter of the instance
	wasi
}

type callKey struct{}

// firstRuntime lets the first wazero runtime of the process be made alone.
// wazero keeps its version in a variable that its first runtime sets and every
// runtime reads, without a lock. Each writer stores the same text and serv has
// no file cache that the text is used for, so no result can change; the race
// detector reports it when two apps of a host start together.
var firstRuntime sync.Once

// New makes a runtime. It is safe to call at the same time from many goroutines.
func New(ctx context.Context) (*Runtime, error) {
	if err := processorError(runtime.GOARCH, cpu.X86.HasSSE41); err != nil {
		return nil, err
	}
	var err error
	firstRuntime.Do(func() {
		var rt wazero.Runtime
		if rt, err = newEngine(ctx); err == nil {
			err = rt.Close(ctx)
		}
	})
	if err != nil {
		return nil, err
	}
	return &Runtime{engine: newEngine, compiled: make(map[[32]byte]*module)}, nil
}

// newEngine makes a runtime of wazero's compiler, with serv's imports. Its
// interpreter, which wazero takes where it has no compiler, stops calls at a
// depth of its own: a node there would come to another state.
func newEngine(ctx context.Context) (wazero.Runtime, error) {
	config := wazero.NewRuntimeConfigCompiler().
		WithCoreFeatures(api.CoreFeaturesV2 &^ api.CoreFeatureSIMD).
		WithMemoryLimitPages(memoryPages)
	rt := wazero.NewRuntimeWithConfig(ctx, config)
	if err := instantiateWASI(ctx, rt); err != nil {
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
	b.NewFunctionBuilder().WithFunc(hostKVList).Export("kv_list")
	b.NewFunctionBuilder().WithFunc(hostCacheGet).Export("cache_get")
	b.NewFunctionBuilder().WithFunc(hostCacheSet).Export("cache_set")
	b.NewFunctionBuilder().WithFunc(hostQueuePush).Export("queue_push")
	b.NewFunctionBuilder().WithFunc(hostQueuePop).Export("queue_pop")
	b.NewFunctionBuilder().WithFunc(hostBlobGet).Export("blob_get")
	b.NewFunctionBuilder().WithFunc(hostBlobPut).Export("blob_put")
	b.NewFunctionBuilder().WithFunc(hostSQL).Export("sql")
	b.NewFunctionBuilder().WithFunc(hostSQLResult).Export("sql_result")
	if _, err := b.Instantiate(ctx); err != nil {
		return nil, errors.Join(fmt.Errorf("setting up the serv imports: %w", err), rt.Close(ctx))
	}
	return rt, nil
}

// processorError tells why WebAssembly apps cannot run on a processor of
// arch, or nil. wazero's compiler runs on amd64 with SSE4.1 and on arm64
// (internal/platform/platform.go of wazero), and its code for amd64 uses
// SSE4.1 without a check: elsewhere that code would stop the node.
func processorError(arch string, sse41 bool) error {
	switch {
	case arch != "amd64" && arch != "arm64":
		return fmt.Errorf("WebAssembly apps run on amd64 and arm64 only, not on %s", arch)
	case arch == "amd64" && !sse41:
		return errors.New("WebAssembly apps need SSE4.1 on amd64")
	}
	return nil
}

// Close forgets all code, and ends the calls that run.
func (r *Runtime) Close(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closed = true
	var errs []error
	for _, m := range r.compiled {
		if m.rt != nil { // nil while it compiles: end closes it
			errs = append(errs, m.rt.Close(ctx))
		}
	}
	return errors.Join(errs...)
}

// Drop forgets the compiled code of hash, unless a call runs it: then it is
// forgotten as any other code is, when room is needed. A later call compiles
// it again.
func (r *Runtime) Drop(hash [32]byte) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m, ok := r.compiled[hash]
	if !ok || m.running > 0 || r.closed {
		return
	}
	delete(r.compiled, hash)
	r.bytes -= m.size
	if err := m.rt.Close(context.Background()); err != nil {
		slog.Warn("forgetting the code of an app", "err", err)
	}
}

// Run implements state.Runner.
func (r *Runtime) Run(codeHash [32]byte, code []byte, req state.Request, store state.Store) ([]byte, error) {
	out, _, err := r.run(codeHash, code, req, store)
	return out, err
}

// run is Run, and tells the units the call used when it did not fail.
func (r *Runtime) run(codeHash [32]byte, code []byte, req state.Request, store state.Store) (out []byte, used int64, err error) {
	c := &call{req: req, store: store, limit: state.MaxRequestSteps}
	if used, err = r.invoke(codeHash, code, callName, c); err != nil {
		return nil, 0, err
	}
	return c.response, used, nil
}

// invoke calls the export of that name, which the code has, and tells the
// units it used when it did not fail. It starts with the units of c.limit. The
// instance is made without its start functions and charged for what it starts
// with; then _initialize, the start of a WASI reactor, runs when there is one,
// and the export.
func (r *Runtime) invoke(codeHash [32]byte, code []byte, export string, c *call) (used int64, err error) {
	compiled, err := r.compile(codeHash, code)
	if err != nil {
		return 0, err
	}
	defer r.leave(compiled)
	ctx := context.WithValue(context.Background(), callKey{}, c)
	app, err := r.instance(ctx, compiled)
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, app.Close(ctx)) }()
	all := int64(c.limit) * unitsPerStep
	left := all - int64(compiled.start)*unitsPerStep
	if left < 0 {
		return 0, outOfSteps(c.limit)
	}
	app.units.Set(uint64(left))
	c.units = app.units
	for _, name := range []string{"_initialize", export} {
		fn := app.ExportedFunction(name)
		if fn == nil {
			continue
		}
		if _, err := fn.Call(ctx); err != nil {
			return 0, stopped(c.limit, app.units, app.depth, err)
		}
	}
	return all - int64(app.units.Get()), nil
}

// instance is an instance of the code of an app, ready to be called.
type instance struct {
	api.Module
	units api.MutableGlobal // the counter
	depth api.Global
}

// instance makes an instance of m, without its start functions. Its code has
// not run; the caller closes it.
func (r *Runtime) instance(ctx context.Context, m *module) (instance, error) {
	// No name: instances of one module may run side by side.
	mod, err := m.rt.InstantiateModule(ctx, m.CompiledModule, wazero.NewModuleConfig().WithName("").WithStartFunctions())
	if err != nil {
		return instance{}, fmt.Errorf("starting the app: %w", err)
	}
	app := instance{Module: mod, depth: mod.ExportedGlobal(depthName)}
	var ok bool
	app.units, ok = mod.ExportedGlobal(counterName).(api.MutableGlobal)
	switch {
	case !ok || app.depth == nil:
		err = errors.New("the app code does not count its steps")
	case mod.ExportedFunction(callName) == nil:
		err = errors.New("app does not export serv_call")
	}
	if err != nil {
		return instance{}, errors.Join(err, mod.Close(ctx))
	}
	return app, nil
}

// Check says why no node can run code as an app, before it is written to the
// chain: what fails every call before any code of the app runs. Like a node,
// with a runtime of its own, it rewrites the code, compiles it and makes an
// instance of it. So it refuses what the rewrite refuses, among it code whose
// compile would take too long (compileLimit), what wazero's compiler refuses,
// and a module that cannot start as an app: an import no node has, no
// serv_call, a migration step of another type, data past its memory. It runs
// where a node runs apps: on amd64 and arm64. A failure of this computer is
// told as an error too.
func Check(code []byte) (err error) {
	defer func() {
		if p := recover(); p != nil {
			if failed, ok := p.(error); ok && errors.Is(failed, state.ErrThisComputer) {
				err = failed
				return
			}
			panic(p)
		}
	}()
	ctx := context.Background()
	r, err := New(ctx)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, r.Close(ctx)) }()
	m, err := r.compile(sha256.Sum256(code), code)
	if err != nil {
		return err
	}
	defer r.leave(m)
	app, err := r.instance(ctx, m)
	if err != nil {
		return err
	}
	return app.Close(ctx)
}

// stopped is the error of a call that trapped. Only a counter below zero
// tells that the steps ran out: a trap of the app's own leaves the counter as
// it was stored last, however many units it used since. The depth is in the
// global itself, and above maxStack only when it stopped the call.
func stopped(limit uint64, units, depth api.Global, err error) error {
	switch {
	case int64(units.Get()) < 0:
		return outOfSteps(limit)
	case int64(depth.Get()) > maxStack:
		return errTooDeep
	}
	return fmt.Errorf("running the app: %w", err)
}

// compile gives the code to run; leave has to follow. The first call that needs
// code which is not there compiles it itself, outside the lock; a call for the
// same code that comes meanwhile waits for that compile and gets its result. A
// compile that fails leaves nothing, so the next call tries again.
func (r *Runtime) compile(hash [32]byte, code []byte) (*module, error) {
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
func (r *Runtime) enter(hash [32]byte, size int) (*module, bool, error) {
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
		// Quick: it only lets go of wazero's hold on the code and its types,
		// and no call has it.
		if err := least.rt.Close(context.Background()); err != nil {
			return nil, false, fmt.Errorf("forgetting the code of an app: %w", err)
		}
	}
	m := &module{done: make(chan struct{}), size: size, running: 1, used: r.uses}
	r.compiled[hash] = m
	r.bytes += size
	return m, true, nil
}

// build rewrites the code of m, which enter made, so that it counts its steps,
// compiles it, and ends the compile for everyone that waits. Code the rewrite
// refuses fails as code that does not compile, with the reason.
func (r *Runtime) build(hash [32]byte, m *module, code []byte) {
	ended := false
	var rt wazero.Runtime
	defer func() {
		if ended {
			return
		}
		// The compile panicked, or no runtime could be made for it. Nobody
		// waits for ever, and the calls that wait get the same panic as this
		// one: a panic of this kind stops the node, and none of them may
		// answer as if only the app had failed.
		m.broke = recover()
		r.end(hash, m, rt, nil, 0, errors.New("the compile of the app code did not end"))
		if m.broke != nil {
			panic(m.broke)
		}
	}()
	counted, err := meter(code)
	if err != nil {
		ended = true
		r.end(hash, m, nil, nil, 0, err)
		return
	}
	// The runtime is the same for all code: it fails only for a reason of
	// this computer, so the node stops rather than answer as if the app had.
	if rt, err = r.engine(context.Background()); err != nil {
		panic(fmt.Errorf("%w: making a runtime for app code: %w", state.ErrThisComputer, err))
	}
	cm, err := rt.CompileModule(context.Background(), counted.code)
	ended = true
	if err != nil {
		err = fmt.Errorf("app code is not a valid WebAssembly module: %w", err)
	}
	r.end(hash, m, rt, cm, counted.start, err)
}

// end gives the result of a compile to m and wakes up the calls that wait for
// it. A compile that failed is forgotten, with its runtime: those calls get its
// error, and a call that comes later makes a new entry.
func (r *Runtime) end(hash [32]byte, m *module, rt wazero.Runtime, cm wazero.CompiledModule, start uint64, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if err == nil && r.closed {
		err = errors.New("the runtime of apps is closed")
	}
	if err != nil && rt != nil {
		if closeErr := rt.Close(context.Background()); closeErr != nil {
			err = errors.Join(err, closeErr)
		}
		rt, cm = nil, nil
	}
	m.rt, m.CompiledModule, m.start, m.err = rt, cm, start, err
	if err != nil {
		delete(r.compiled, hash)
		r.bytes -= m.size
	}
	close(m.done)
}

func (r *Runtime) leave(m *module) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m.running--
}

// The host functions. A panic here stops the app; wazero turns it into the
// error of the call, and the state machine then drops the call's writes.

func current(ctx context.Context) *call { return ctx.Value(callKey{}).(*call) }

// charge takes steps off the units the call has left, before the work they
// pay for wherever its size is known before. Below zero the call stops.
func (c *call) charge(steps uint64) {
	steps = min(steps, state.MigrateSteps+1) // more than any call has
	left := int64(c.units.Get()) - int64(steps)*unitsPerStep
	c.units.Set(uint64(left))
	if left < 0 {
		panic(outOfSteps(c.limit))
	}
}

// moved is the price of a host call that moves n bytes: the call and a step
// for every rv.BytesAStep bytes, as a system call of a Linux program pays.
func moved(n int) uint64 { return rv.CallSteps + uint64(n)/rv.BytesAStep }

// written is the price of a write of a value of n bytes with its key, as a
// Linux program pays for one.
func written(n int) uint64 { return rv.CallSteps + state.WriteSteps(uint64(n)) }

func read(m api.Module, ptr, size uint32) []byte {
	b, ok := m.Memory().Read(ptr, size)
	if !ok {
		panic(fmt.Sprintf("app passed memory out of range: %d bytes at %d", size, ptr))
	}
	return b
}

// copied is how much of v fits into a buffer of size bytes.
func copied(v []byte, size uint32) int { return int(min(uint64(len(v)), uint64(size))) }

// fill copies as much of v as fits into the app's buffer and returns the
// full length, so the app can ask again with a larger buffer.
func fill(m api.Module, ptr, size uint32, v []byte) int64 {
	if !m.Memory().Write(ptr, v[:copied(v, size)]) {
		panic(fmt.Sprintf("app passed a buffer out of range: %d bytes at %d", size, ptr))
	}
	return int64(len(v))
}

func hostRequest(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	c := current(ctx)
	c.charge(moved(copied(c.req.Payload, size)))
	return fill(m, ptr, size, c.req.Payload)
}

// hostHeaders gives the headers of the request: "name: value" lines.
func hostHeaders(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	c := current(ctx)
	c.charge(moved(copied(c.req.Headers, size)))
	return fill(m, ptr, size, c.req.Headers)
}

func hostRespond(ctx context.Context, m api.Module, ptr, size uint32) {
	c := current(ctx)
	c.charge(moved(int(size)))
	if size > maxResponse {
		panic(fmt.Sprintf("answer of %d bytes is above the limit of %d", size, maxResponse))
	}
	c.response = append([]byte(nil), read(m, ptr, size)...)
}

func hostNow(ctx context.Context) int64 {
	c := current(ctx)
	c.charge(rv.CallSteps)
	return int64(c.req.Time)
}

func hostSender(ctx context.Context, m api.Module, ptr uint32) {
	c := current(ctx)
	c.charge(rv.CallSteps)
	fill(m, ptr, uint32(len(c.req.Sender)), c.req.Sender[:])
}

// give ends a host call that looked for the value of a key of klen bytes. It
// costs a look at a stored value besides the bytes of the key and those it
// copies, which are known only once it looked. v may be the value as the state
// holds it: the app gets a copy of what fits into its buffer, and nothing here
// changes it.
func (c *call) give(m api.Module, v []byte, ok bool, klen, ptr, size uint32) int64 {
	c.charge(moved(int(klen)+copied(v, size)) + state.ValueSteps)
	if !ok {
		return notFound
	}
	return fill(m, ptr, size, v)
}

func hostKVGet(ctx context.Context, m api.Module, kptr, klen, ptr, size uint32) int64 {
	c := current(ctx)
	get := c.store.Get
	if s, can := c.store.(state.Services); can {
		get = s.Shared
	}
	v, ok := get(string(read(m, kptr, klen)))
	return c.give(m, v, ok, klen, ptr, size)
}

func hostKVSet(ctx context.Context, m api.Module, kptr, klen, vptr, vlen uint32) {
	c := current(ctx)
	c.charge(written(int(klen) + int(vlen)))
	if err := c.store.Set(string(read(m, kptr, klen)), read(m, vptr, vlen)); err != nil {
		panic(err.Error())
	}
}

func hostKVDel(ctx context.Context, m api.Module, kptr, klen uint32) {
	c := current(ctx)
	c.charge(written(int(klen)))
	if err := c.store.Del(string(read(m, kptr, klen))); err != nil {
		panic(err.Error())
	}
}

// services is the store of the call with the services beside the stored values.
func (c *call) services() state.Services {
	s, ok := c.store.(state.Services)
	if !ok {
		panic("this app has no services but its stored values")
	}
	return s
}

// hostKVList gives the keys that start with a prefix and come after the key
// after (empty: from the first), in order: each as its length in 2 bytes, the
// lower first, and the key. It gives as many as fit into the buffer, which has
// room for the longest key, and at most maxKeys, and returns how many bytes
// they take: 0 when there are no more. It costs a look at a stored value, and
// state.KeySteps for each key it looked at, which is known only afterwards;
// what the call wrote itself is looked at each time.
func hostKVList(ctx context.Context, m api.Module, pptr, plen, aptr, alen, ptr, size uint32) int64 {
	c := current(ctx)
	c.charge(moved(int(plen)+int(alen)) + state.ValueSteps)
	if plen > state.MaxKey || alen > state.MaxKey {
		panic(fmt.Sprintf("a prefix and a key are at most %d bytes", state.MaxKey))
	}
	if size < 2+state.MaxKey {
		panic(fmt.Sprintf("a buffer for keys is at least %d bytes", 2+state.MaxKey))
	}
	var out []byte
	keys := 0
	looked := c.services().List(string(read(m, pptr, plen)), string(read(m, aptr, alen)), func(key string) bool {
		if len(out)+2+len(key) > int(size) {
			return false
		}
		out = append(binary.LittleEndian.AppendUint16(out, uint16(len(key))), key...)
		keys++
		return keys < maxKeys
	})
	c.charge(uint64(looked)*state.KeySteps + uint64(len(out))/rv.BytesAStep)
	return fill(m, ptr, size, out)
}

// value is what an app gives a service to keep: at most what an entry of the
// log for that service holds.
func value(m api.Module, ptr, size uint32) []byte {
	if size > state.MaxValue {
		panic(fmt.Sprintf("a value of %d bytes is above the limit of %d", size, state.MaxValue))
	}
	return read(m, ptr, size)
}

// hostCacheGet gives a cached value until the second at which it runs out.
func hostCacheGet(ctx context.Context, m api.Module, kptr, klen, ptr, size uint32) int64 {
	c := current(ctx)
	v, ok := c.services().CacheGet(string(read(m, kptr, klen)))
	return c.give(m, v, ok, klen, ptr, size)
}

// hostCacheSet keeps a value for ttl seconds from the time of the request.
func hostCacheSet(ctx context.Context, m api.Module, kptr, klen, vptr, vlen uint32, ttl uint64) {
	c := current(ctx)
	c.charge(written(int(klen) + int(vlen)))
	if err := c.services().CacheSet(string(read(m, kptr, klen)), value(m, vptr, vlen), ttl); err != nil {
		panic(err.Error())
	}
}

// hostQueuePush costs two writes: the message, and where the queue ends.
func hostQueuePush(ctx context.Context, m api.Module, nptr, nlen, vptr, vlen uint32) {
	c := current(ctx)
	c.charge(written(int(nlen)+int(vlen)) + state.WriteSteps(0))
	if err := c.services().QueuePush(string(read(m, nptr, nlen)), value(m, vptr, vlen)); err != nil {
		panic(err.Error())
	}
}

// hostQueuePop takes the first message of a queue when it fits into the
// buffer. When it does not, the message stays where it is and only its length
// is returned, so the app can ask again with a larger buffer. It costs a look
// at a stored value, and two writes when it takes a message: the message, and
// where the queue begins.
func hostQueuePop(ctx context.Context, m api.Module, nptr, nlen, ptr, size uint32) int64 {
	c := current(ctx)
	c.charge(moved(int(nlen)) + state.ValueSteps)
	message, ok, err := c.services().QueuePop(string(read(m, nptr, nlen)), int(size))
	switch {
	case err != nil:
		panic(err.Error())
	case !ok:
		return notFound
	case len(message) > int(size):
		return int64(len(message))
	}
	c.charge(2*state.WriteSteps(0) + uint64(len(message))/rv.BytesAStep)
	return fill(m, ptr, size, message)
}

// hostBlobGet gives the data whose SHA-256 is the 32 bytes at sptr.
func hostBlobGet(ctx context.Context, m api.Module, sptr, ptr, size uint32) int64 {
	c := current(ctx)
	v, ok := c.services().BlobGet([32]byte(read(m, sptr, sha256.Size)))
	return c.give(m, v, ok, sha256.Size, ptr, size)
}

// hostBlobPut keeps data and writes its SHA-256, under which it is found, to
// sptr. It costs a write and the hash.
func hostBlobPut(ctx context.Context, m api.Module, ptr, size, sptr uint32) {
	c := current(ctx)
	c.charge(written(sha256.Size+int(size)) + state.HashSteps(uint64(size)))
	sum, err := c.services().BlobPut(value(m, ptr, size))
	if err != nil {
		panic(err.Error())
	}
	fill(m, sptr, sha256.Size, sum[:])
}

// hostSQL runs one SQL request of the app: statements that write (write is
// not 0) or one statement that reads. args is a JSON array, or empty. It
// returns the length of the answer, which the app then fetches with
// sql_result; a failure is told as -1 minus the length of its text. What a
// statement writes is kept only when the call is. Besides the call and its
// bytes, a statement costs what it costs a Linux program, state.SQLPrice.
func hostSQL(ctx context.Context, m api.Module, write, sptr, slen, aptr, alen uint32) int64 {
	c := current(ctx)
	c.charge(moved(int(slen) + int(alen)))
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
	answer := len(c.result)
	if err != nil {
		answer = 0
	}
	c.charge(state.SQLPrice(uint64(sql.SQLSize()), sql.SQLWork(), uint64(answer)))
	if err != nil {
		c.result = []byte(err.Error())
		return -1 - int64(len(c.result))
	}
	return int64(len(c.result))
}

// hostSQLResult gives the answer, or the error, of the last hostSQL.
func hostSQLResult(ctx context.Context, m api.Module, ptr, size uint32) int64 {
	c := current(ctx)
	c.charge(moved(copied(c.result, size)))
	return fill(m, ptr, size, c.result)
}
