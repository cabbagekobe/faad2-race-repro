# Detailed bug analysis: go-faad2 v0.3.0 shared-WASM data race

## Symptom

When `*faad2.Decoder.Decode` (or `Init` / `Close`) is invoked from
multiple goroutines holding **different `*Decoder` instances**, the
host process dies with a `runtime.throw` — not a normal `panic` that
`recover()` can catch:

```
runtime: g <N>: unexpected return pc for <fn> called from <heap address>
fatal error: unsafe.Slice: len out of range
```

The `<heap address>` (e.g. `0x100000400`, `0x3170e0103900`) is **not**
in the program text segment — it is inside the wazero WASM linear
memory. The runtime caught a jump into data, evidence that some
function value has been overwritten.

The crash is non-deterministic in timing: with 16 workers / 17 files
it usually fires within the first few hundred Decode calls; with 1
worker it never fires (we have seen 40 000+ files complete without
incident on a single-threaded scan).

## Root cause

### Per-decoder mutex is not enough

`decoder.go` of go-faad2:

```go
type Decoder struct {
    mu          sync.Mutex   // ← only serialises calls on THIS decoder
    handle      uint32       // pointer into shared linear memory
    ...
}

func (d *Decoder) Decode(ctx context.Context, frame []byte) ([]int16, error) {
    d.mu.Lock()
    defer d.mu.Unlock()
    // ... calls into globalCtx.module ...
}
```

Two decoders D1 and D2 each have their own `mu`. They can call
`Decode` simultaneously — neither blocks the other.

### Shared wazero runtime + module + linear memory

`wasm.go` of go-faad2:

```go
var (
    globalCtx   *wasmContext    // wazero.Runtime + api.Module + WASM linear memory
    globalOnce  sync.Once
    globalMu    sync.Mutex      // guards getWasmContext init only
)

type wasmContext struct {
    runtime wazero.Runtime
    module  api.Module
    fnMalloc api.Function
    fnFree   api.Function
    fnCreate api.Function
    fnDestroy api.Function
    fnInit   api.Function
    fnDecode api.Function
    fnGetError api.Function
    fnVersion api.Function
}
```

Every `Decoder.handle` points into the *same* `globalCtx.module`'s
linear memory. `Decode` calls `fnDecode(handle, ptr, len)`, where
`ptr` is allocated via `fnMalloc` (i.e. the same allocator inside the
WASM module). The faad2 C source compiled to WASM uses dlmalloc
internally — and dlmalloc's free-list manipulation is **not**
thread-safe unless the host runtime serialises access.

### wazero is not the safety boundary

[`wazero.api.Module` documentation](https://pkg.go.dev/github.com/tetratelabs/wazero/api#Module):

> Note: Module is safe for concurrent use only when running multiple
> goroutines that don't share state.

faad2's decoders share state: the linear memory, plus the handle
table allocated in that memory. So go-faad2 must serialise method
calls on top of wazero — which it does not, beyond the per-decoder
`mu` that does not help here.

### Failure mode

Concurrent `fnMalloc` / `fnFree` on the shared allocator can:

1. Return the same `ptr` to two callers (heap aliasing).
2. Corrupt the free list (next-pointer overwrite).
3. Free a chunk while another caller is dereferencing it.

Any of these eventually returns a "valid-looking" pointer that points
to a partially-overwritten function table. The next time a vtable or
function pointer is loaded from that region and the runtime jumps to
it, the call lands in data — the wazero engine reads the AOT prelude
of the destination, sees a nonsense stack size, and the `morestack`
machinery aborts with the "unexpected return pc" / "unsafe.Slice"
combination above.

This is exactly what we observe.

## Independent reproduction

`/tmp/faad2_race/main.go` in this repository is a 140-line stand-alone
program that depends only on `go-faad2` and `go-m4a`. It spawns N
worker goroutines that each instantiate independent `*Decoder`s in a
loop and decode all sample frames of an MP4 file. At 16 workers / 17
AAC files / 30 outer loops it kills the host process well before
completing.

Raw stack from one run is at [panic-evidence.txt](panic-evidence.txt).

## Suggested upstream fix

### Minimal correctness patch

Hold `globalMu` (or a new `globalCallMu`) across every call into
`globalCtx.module`. The patch surface is small:

```go
func (d *Decoder) Decode(ctx context.Context, frame []byte) ([]int16, error) {
    d.mu.Lock()
    defer d.mu.Unlock()
    globalMu.Lock()          // new
    defer globalMu.Unlock()  // new
    // ... existing body ...
}
```

Apply the same to `Init`, `Close`, and any other method that touches
`globalCtx.module`. `NewDecoder` already takes `globalMu` via
`getWasmContext` so it is fine.

This effectively makes faad2 single-threaded — which is the same
constraint applications would have to impose on themselves to be
safe. AAC decode is not the bottleneck for most apps, and "correct
but serialised" is strictly better than "fast but corrupting host
memory".

### Future: per-decoder linear memory

A proper fix is one wazero runtime per decoder (each with its own
linear memory), at the cost of WASM compile time per decoder. That is
a larger refactor and may be out of scope for go-faad2's design goals.

### At minimum: document the constraint

Even if the fix is rejected, the package doc should state that
concurrent use of `*Decoder` from multiple goroutines is unsafe —
including the case of different decoders. Right now the per-decoder
`sync.Mutex` strongly implies the opposite to a reader.

## Application-side workaround

Until the upstream fix lands, applications must serialise every
call into go-faad2 themselves. A package-level `sync.Mutex` wrapped
around every entry point works:

```go
var faad2Mu sync.Mutex

func decodeFile(ctx context.Context, config, frame []byte) ([]int16, error) {
    faad2Mu.Lock()
    defer faad2Mu.Unlock()

    decoder, err := faad2.NewDecoder(ctx)
    if err != nil {
        return nil, err
    }
    defer decoder.Close(ctx)

    if err := decoder.Init(ctx, config); err != nil {
        return nil, err
    }
    return decoder.Decode(ctx, frame)
}
```

For scan-time duration lookup, bypass faad2 entirely and read duration
from the MP4 container atoms (`mvhd` / `mdhd`) via
`go-m4a.Reader.Duration()` — pure Go, no wazero, safe at any worker
count.
