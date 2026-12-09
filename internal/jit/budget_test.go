package jit

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync/atomic"
	"testing"
	"time"
)

// TestEndlessLoopLetsTheRuntimeStop runs a function that never returns
// (an empty loop, and a loop over a large body) and meanwhile collects
// garbage, which stops the world: the code must come back to Go often
// enough for every collection to finish quickly, and its caller must be
// able to abandon it from yield.
func TestEndlessLoopLetsTheRuntimeStop(t *testing.T) {
	requireNative(t)
	if os.Getenv(endlessLoopsHere) != "" {
		endlessLoops(t)
		return
	}
	// The loops run in a process of their own: compiled code that did
	// not return to Go would hold a collection, and with it every
	// goroutine, up for good, so that no deadline of this process could
	// tell. This process's deadline on that one's end does.
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestEndlessLoopLetsTheRuntimeStop$", "-test.count=1", "-test.v")
	child.Env = append(os.Environ(), endlessLoopsHere+"=1")
	out, err := child.CombinedOutput()
	if ctx.Err() != nil {
		t.Fatalf("a collection while compiled code looped did not end in 5 minutes:\n%s", out)
	}
	if err != nil {
		t.Fatalf("the loops: %v\n%s", err, out)
	}
	t.Logf("%s", out)
}

// endlessLoopsHere, set, has TestEndlessLoopLetsTheRuntimeStop run the
// loops in its own process.
const endlessLoopsHere = "GO_LINUX_JIT_ENDLESS_LOOPS_HERE"

// endlessLoops runs the loops, and collects garbage meanwhile.
func endlessLoops(t *testing.T) {
	tight := []byte{opLoop, blockTypeEmpty, opBr, 0, opEnd, opI64Const, 0, opEnd}
	// A loop whose body is long straight code: 4000 additions.
	var long []byte
	long = append(long, opLoop, blockTypeEmpty)
	for range 4000 {
		long = append(long, opLocalGet, 4, opI64Const, 1, opI64Add, opLocalSet, 4)
	}
	long = append(long, opBr, 0, opEnd, opI64Const, 0, opEnd)
	for name, body := range map[string][]byte{"tight": tight, "long": long} {
		t.Run(name, func(t *testing.T) {
			f, err := Parse(assembleModule([]ValType{I64}, body, 1, false), genMemSize)
			if err != nil {
				t.Fatal(err)
			}
			p, err := Compile(f, genMemSize)
			if err != nil {
				t.Fatal(err)
			}
			code, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			defer code.Free()
			var stop atomic.Bool
			var yields atomic.Int64
			done := make(chan any)
			go func() {
				defer func() { done <- recover() }()
				var fr Frame
				_, err := code.Call(&fr, make([]byte, genMemSize), [NumParams]int64{}, func() {
					yields.Add(1)
					if stop.Load() {
						panic("stopped")
					}
				})
				// A call that ends otherwise than by the stop says how.
				panic(fmt.Sprintf("returned: %v", err))
			}()
			time.Sleep(10 * time.Millisecond)
			var worst time.Duration
			for range 20 {
				start := time.Now()
				runtime.GC()
				worst = max(worst, time.Since(start))
			}
			stop.Store(true)
			select {
			case r := <-done:
				if r != "stopped" {
					t.Fatalf("the call ended with %v", r)
				}
			case <-time.After(2 * time.Minute):
				t.Fatal("the call did not stop")
			}
			t.Logf("%d returns to Go; slowest of 20 collections %v", yields.Load(), worst)
			// Compiled code that did not return to Go would hold every
			// collection up for as long as it loops: that the
			// collections above ended is the test; their times are
			// told for a person to read.
		})
	}
}
