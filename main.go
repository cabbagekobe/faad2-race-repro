// faad2-race-repro: stress-tests go-faad2 v0.3.0 for the shared-wazero-memory
// race that crashes the host process with
//
//   runtime: g N: unexpected return pc for
//   github.com/tetratelabs/wazero/internal/engine/wazevo.(*callEngine).callWithStack
//   called from <heap addr>
//   fatal error: unsafe.Slice: len out of range
//
// Each goroutine creates an independent *faad2.Decoder, opens an MP4
// container with go-m4a, and decodes every AAC sample frame to PCM in a
// loop. The per-decoder mutex inside go-faad2 protects calls on the same
// Decoder, but every Decoder shares the same wazero.Runtime + api.Module
// + linear memory, so running enough decoders concurrently corrupts the
// WASM heap (malloc/free race on a non-thread-safe dlmalloc in WASM
// memory) and the runtime jumps to a garbage function pointer.
//
// Usage:
//   go run main.go -files <file1.m4a> [<file2.m4a> ...]
//                  [-workers 16] [-loops 200]
//
// The program either prints "all workers completed N loops cleanly" (no
// reproduction this run; try more loops or more files) or crashes with
// the runtime fatal above.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"runtime"
	"sync"

	"github.com/llehouerou/go-faad2"
	"github.com/llehouerou/go-m4a"
)

func main() {
	var (
		filesCSV string
		workers  int
		loops    int
	)
	flag.StringVar(&filesCSV, "files", "", "comma-separated list of .m4a files to decode")
	flag.IntVar(&workers, "workers", 16, "number of goroutines (default 16)")
	flag.IntVar(&loops, "loops", 200, "outer loops per worker")
	flag.Parse()

	if filesCSV == "" {
		log.Fatal("-files is required (comma-separated .m4a paths)")
	}
	files := splitCSV(filesCSV)
	if len(files) == 0 {
		log.Fatal("no files parsed from -files")
	}

	for _, f := range files {
		if _, err := os.Stat(f); err != nil {
			log.Fatalf("stat %s: %v", f, err)
		}
	}

	runtime.GOMAXPROCS(workers)
	fmt.Printf("workers=%d loops=%d files=%d GOMAXPROCS=%d\n",
		workers, loops, len(files), runtime.GOMAXPROCS(0))

	ctx := context.Background()
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func(workerID int) {
			defer wg.Done()
			for loop := 0; loop < loops; loop++ {
				path := files[(workerID*loops+loop)%len(files)]
				if err := decodeOne(ctx, path); err != nil {
					// per-file errors are expected for some files; the
					// crash we are hunting kills the entire process, not
					// just one goroutine. So log and continue.
					fmt.Printf("worker=%d loop=%d file=%q err=%v\n",
						workerID, loop, path, err)
				}
			}
		}(w)
	}
	wg.Wait()
	fmt.Printf("all workers completed %d loops cleanly — no reproduction this run\n", loops)
}

// decodeOne opens path, initialises an independent faad2.Decoder, and
// runs Decode over every AAC sample frame. Returns nil on clean decode
// of every frame; returns an error if the container or any frame
// cannot be decoded (these are not what we're hunting — we want the
// process-fatal runtime crash that no error path can surface).
func decodeOne(ctx context.Context, path string) error {
	//nolint:gosec // user-provided test input
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open: %w", err)
	}
	defer func() { _ = f.Close() }()

	r, err := m4a.Open(f)
	if err != nil {
		return fmt.Errorf("m4a.Open: %w", err)
	}
	if r.Codec() != m4a.CodecAAC {
		// ALAC or unknown — not what we test
		return nil
	}

	dec, err := faad2.NewDecoder(ctx)
	if err != nil {
		return fmt.Errorf("faad2.NewDecoder: %w", err)
	}
	defer func() { _ = dec.Close(ctx) }()

	if err := dec.Init(ctx, r.CodecConfig()); err != nil {
		return fmt.Errorf("dec.Init: %w", err)
	}

	for i := 0; i < r.SampleCount(); i++ {
		sample, err := r.ReadSample(i)
		if err != nil {
			return fmt.Errorf("ReadSample(%d): %w", i, err)
		}
		if _, err := dec.Decode(ctx, sample); err != nil {
			return fmt.Errorf("Decode(%d): %w", i, err)
		}
	}
	return nil
}

func splitCSV(s string) []string {
	out := []string{}
	cur := ""
	for _, c := range s {
		if c == ',' {
			if cur != "" {
				out = append(out, cur)
			}
			cur = ""
			continue
		}
		cur += string(c)
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}
