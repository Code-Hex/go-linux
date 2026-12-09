package jit

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"runtime"
	"strconv"
	"testing"
)

const genMemSize = 64 << 10

// runBoth runs f compiled and interpreted on copies of mem and reports
// any difference in the result, the trap, or the memory afterwards.
// suspensions bounds the compiled run (each suspension is one budget
// spent); a run that hits it or the interpreter's step limit counts as
// not ending, and is compared only for that.
func runBoth(t *testing.T, name string, f *Func, code *Code, mem []byte, args [NumParams]int64, maxSteps, suspensions int) (outcome, outcome) {
	t.Helper()
	memI := bytes.Clone(mem)
	want := interpret(f, memI, args, maxSteps)
	memC := bytes.Clone(mem)
	var fr Frame
	got := func() (o outcome) {
		n := 0
		defer func() {
			if r := recover(); r != nil {
				if err, ok := r.(error); !ok || !errors.Is(err, errTooLong) {
					panic(r)
				}
				o = outcome{timeout: true}
			}
		}()
		res, err := code.Call(&fr, memC, args, func() {
			if n++; n > suspensions {
				panic(errTooLong)
			}
		})
		if err != nil {
			var tr Trap
			if !errors.As(err, &tr) {
				t.Fatalf("%s: %v", name, err)
			}
			return outcome{trap: tr}
		}
		return outcome{result: res}
	}()
	if want.timeout || got.timeout {
		if want.timeout != got.timeout && !(want.timeout && got.trap == 0) {
			// One ran out of steps, the other ended: only a problem
			// when the compiled code is the one that did not end.
			if got.timeout {
				t.Errorf("%s: the compiled code did not end within %d suspensions, the interpreter ended with %+v", name, suspensions, want)
			}
		}
		return want, got
	}
	if want != got {
		t.Errorf("%s args %v: interpreter %+v, compiled %+v", name, args, want, got)
		return want, got
	}
	if !bytes.Equal(memI, memC) {
		for i := range memI {
			if memI[i] != memC[i] {
				t.Errorf("%s args %v: memory differs first at %#x: interpreter %#x, compiled %#x", name, args, i, memI[i], memC[i])
				break
			}
		}
	}
	return want, got
}

var errTooLong = fmt.Errorf("too many suspensions")

func requireNative(t testing.TB) {
	t.Helper()
	nativeCode(t)
}

func randomMemory(r *rand.Rand, size int) []byte {
	mem := make([]byte, size)
	for i := 0; i < size; i += 8 {
		var v uint64
		switch r.Intn(4) {
		case 0:
			v = uint64(r.Intn(size))
		case 1:
			v = 0
		default:
			v = r.Uint64()
		}
		binary.LittleEndian.PutUint64(mem[i:], v)
	}
	return mem
}

// genSeeds is how many random modules TestRandomModules runs; the
// environment variable GOLINUX_JIT_SEEDS raises it for longer runs.
func genSeeds() int {
	if s := os.Getenv("GOLINUX_JIT_SEEDS"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			return n
		}
	}
	return 400
}

// TestRandomModules compiles random modules and runs each, with
// several arguments and budgets, against the interpreter.
func TestRandomModules(t *testing.T) {
	requireNative(t)
	seeds := genSeeds()
	traps := map[Trap]int{}
	// Calls of code with parameter bases, and those of them that ran
	// the function's fully tested form.
	withBases, rechecked := 0, 0
	for seed := int64(1); seed <= int64(seeds); seed++ {
		mod := genModule(seed, genMemSize)
		f, err := Parse(mod, genMemSize)
		if err != nil {
			t.Fatalf("seed %d: the generator wrote a module the parser refuses: %v", seed, err)
		}
		p, err := Compile(f, genMemSize)
		if err != nil {
			t.Fatalf("seed %d: %v", seed, err)
		}
		r := rand.New(rand.NewSource(seed))
		mem := randomMemory(r, genMemSize)
		for i := range 4 {
			// Fresh code each time, to see which form each call ran.
			code, err := Load(p)
			if err != nil {
				t.Fatal(err)
			}
			args := [NumParams]int64{randomParam(r), randomParam(r), randomParam(r), int64(r.Intn(100))}
			if i == 3 {
				// Suspend at every back edge.
				old := budget
				budget = 1
				runBoth(t, fmt.Sprintf("seed %d (budget 1)", seed), f, code, mem, args, 1<<22, 1<<20)
				budget = old
			} else {
				want, _ := runBoth(t, fmt.Sprintf("seed %d", seed), f, code, mem, args, 1<<22, 1<<20)
				traps[want.trap]++
			}
			if p.MinMemory > 0 {
				withBases++
				if code.ranChecked() {
					rechecked++
				}
			}
			code.Free()
		}
		if t.Failed() {
			t.Logf("module of seed %d:\n%s", seed, listing(f))
			return
		}
	}
	t.Logf("%d modules; outcomes by trap: %v; %d calls of code with parameter bases, %d of them ran its fully tested form", seeds, traps, withBases, rechecked)
}

// randomParam is a parameter: mostly an address well inside the
// memory, sometimes near its end, sometimes anything.
func randomParam(r *rand.Rand) int64 {
	switch r.Intn(10) {
	case 0:
		return int64(r.Uint64())
	case 1:
		return genMemSize - r.Int63n(1100)
	case 2:
		// Right at the end for some access of 1 to 8 bytes at an
		// offset that is a multiple of 8.
		return genMemSize - 8*r.Int63n(70) - r.Int63n(9)
	default:
		return r.Int63n(genMemSize / 4)
	}
}

// FuzzRandomModules runs the random module of each seed the fuzzer
// gives.
func FuzzRandomModules(f *testing.F) {
	requireNative(f)
	f.Add(int64(1), uint64(0), int64(0))
	f.Fuzz(func(t *testing.T, seed int64, memSeed uint64, x int64) {
		mod := genModule(seed, genMemSize)
		fn, err := Parse(mod, genMemSize)
		if err != nil {
			t.Fatal(err)
		}
		p, err := Compile(fn, genMemSize)
		if err != nil {
			t.Fatal(err)
		}
		code, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		defer code.Free()
		r := rand.New(rand.NewSource(int64(memSeed)))
		mem := randomMemory(r, genMemSize)
		runBoth(t, fmt.Sprintf("seed %d", seed), fn, code, mem, [NumParams]int64{x, r.Int63(), r.Int63(), r.Int63n(64)}, 1<<22, 1<<20)
	})
}

// nativeCode skips a test of the JIT on a platform it has no code
// generator for, and fails it where it has one (arm64 on Linux and
// macOS) and does not run: there a JIT that broke is no skip.
func nativeCode(t testing.TB) {
	t.Helper()
	err := Available()
	if err == nil {
		return
	}
	if runtime.GOARCH != "arm64" || (runtime.GOOS != "linux" && runtime.GOOS != "darwin") {
		t.Skipf("no native code on %s/%s: %v", runtime.GOOS, runtime.GOARCH, err)
	}
	t.Fatalf("the JIT does not run on %s/%s, which it is built for: %v", runtime.GOOS, runtime.GOARCH, err)
}
