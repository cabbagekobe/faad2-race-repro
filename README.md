# go-faad2 v0.3.0 — process-fatal data race in shared wazero memory

`github.com/llehouerou/go-faad2 v0.3.0` cannot be used concurrently from
multiple goroutines, even with **different `*Decoder` instances**.
Decoding the same MP4/AAC files from 16 worker goroutines reliably
crashes the host process with one of:

```
runtime: g N: unexpected return pc for runtime.sigpanic called from 0x100000400
fatal error: unsafe.Slice: len out of range
```

```
runtime: g N: unexpected return pc for
github.com/tetratelabs/wazero/internal/engine/wazevo.(*callEngine).callWithStack
called from <heap address>
fatal error: unsafe.Slice: len out of range
```

The crash is a runtime-level `throw`, **not a normal `panic`**, so
`recover()` cannot catch it — the entire process dies.

## Why

Each `*Decoder` has its own `sync.Mutex` (`decoder.go:42`), which
serialises calls **on the same decoder**. But every decoder shares a
single process-wide `wasmContext` (`wasm.go:33-37`):

```go
var (
    globalCtx   *wasmContext   // wazero.Runtime + api.Module + linear memory
    globalOnce  sync.Once
    globalMu    sync.Mutex     // guards Once init only, not method calls
)
```

So two goroutines decoding via independent decoders enter the same
`api.Module`'s linear memory concurrently. The C-side `malloc`/`free`
in the WASM binary (likely a non-thread-safe dlmalloc) corrupts free
lists, producing dangling pointers; eventually wazero jumps into a
garbage function pointer in the WASM heap and the runtime aborts.

See [docs/bug-analysis.md](docs/bug-analysis.md) for the full chain.

## Reproduce

```bash
go build -o repro .

# Point at any directory containing >= ~10 AAC-in-MP4 files.
FILES=$(find /path/to/m4a-album -name '*.m4a' -type f | tr '\n' ',' | sed 's/,$//')
./repro -files "$FILES" -workers 16 -loops 50
```

The reproducer creates an **independent `*Decoder` per goroutine per
iteration**, opens an MP4 container, and decodes every sample frame.
Most runs die well before completing the requested loops.

Tested environment:
- macOS arm64 (Darwin 25.3.0)
- Go 1.26.2
- `github.com/llehouerou/go-faad2 v0.3.0`
- `github.com/llehouerou/go-m4a v0.1.0`
- `github.com/tetratelabs/wazero v1.11.0`

## Suggested fix (upstream)

Wrap `globalMu` around every call into the shared `globalCtx.module`,
not just the `Once.Do` init. The patch surface is small:
`(*Decoder).Init`, `(*Decoder).Decode`, `(*Decoder).Close` should all
take `globalMu` before touching `globalCtx.module`.

This will serialise AAC decoding process-wide, which is the same
constraint applications have to enforce themselves today. Documenting
the non-thread-safety in the package doc would be the absolute
minimum.

## Application-side workaround

Wrap a single package-level `sync.Mutex` around every call to
`NewDecoder` / `Init` / `Decode` / `Close`. For scan-time duration
lookup, bypass faad2 entirely and read the duration from MP4 container
atoms via `go-m4a.Reader.Duration()`.
