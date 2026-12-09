package jit

import (
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// modulesEnv names a directory of .wasm modules captured from a running
// kernel's kwemu (kw_host_jit_compile saving its argument). The tests
// that use real modules run only when it is set; the modules are not
// part of the repository.
const modulesEnv = "GOLINUX_JIT_MODULES"

func capturedDir() string { return os.Getenv(modulesEnv) }

// capturedModules reads the modules of modulesEnv, skipping the test
// when it is unset.
func capturedModules(t testing.TB) map[string][]byte {
	t.Helper()
	dir := capturedDir()
	if dir == "" {
		t.Skipf("%s is not set", modulesEnv)
	}
	paths, err := filepath.Glob(filepath.Join(dir, "*.wasm"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no .wasm files in %s", dir)
	}
	mods := map[string][]byte{}
	for _, p := range paths {
		b, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		mods[filepath.Base(p)] = b
	}
	return mods
}

func sortedNames(mods map[string][]byte) []string {
	names := make([]string, 0, len(mods))
	for n := range mods {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

func TestCapturedModulesParse(t *testing.T) {
	mods := capturedModules(t)
	blockTypes := map[string]int{}
	maxH, maxLocals := 0, 0
	for _, name := range sortedNames(mods) {
		f, err := Parse(mods[name], 1<<30)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		maxH = max(maxH, f.MaxHeight)
		maxLocals = max(maxLocals, len(f.Locals))
		for _, in := range f.Code {
			switch in.Op {
			case opBlock, opLoop, opIf:
				blockTypes[string(rune(in.Op))+ValType(in.Imm).String()]++
			}
		}
	}
	t.Logf("%d modules; block types %v; highest operand stack %d; most locals %d", len(mods), blockTypes, maxH, maxLocals)
}

// TestCapturedModulesRun compiles every captured module and runs it
// against the interpreter on a memory of random words, most of them
// addresses inside it, so that kwemu's TLB lookups often find a page.
func TestCapturedModulesRun(t *testing.T) {
	mods := capturedModules(t)
	requireNative(t)
	const memSize = 16 << 20
	r := rand.New(rand.NewSource(1))
	mem := randomMemory(r, memSize)
	var wasmBytes, codeBytes int
	var compileTime time.Duration
	outcomes := map[string]int{}
	for _, name := range sortedNames(mods) {
		start := time.Now()
		f, err := Parse(mods[name], memSize)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		p, err := Compile(f, memSize)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		compileTime += time.Since(start)
		wasmBytes += len(mods[name])
		codeBytes += 4 * len(p.Code)
		code, err := Load(p)
		if err != nil {
			t.Fatal(err)
		}
		for i := range 3 {
			args := [NumParams]int64{r.Int63n(memSize / 2), r.Int63n(memSize / 4), r.Int63n(memSize), r.Int63n(2000)}
			if i == 2 {
				args[1] = 0 // kwemu's "return at once" call
			}
			want, _ := runBoth(t, name, f, code, mem, args, 1<<24, 1<<20)
			switch {
			case want.timeout:
				outcomes["no end"]++
			case want.trap != 0:
				outcomes[want.trap.Error()]++
			default:
				outcomes[fmt.Sprintf("code %d", want.result&0xff)]++
			}
		}
		code.Free()
		if t.Failed() {
			return
		}
	}
	t.Logf("%d modules, %d bytes of wasm, %d bytes of code (%.1fx), compiled in %v (%v each)",
		len(mods), wasmBytes, codeBytes, float64(codeBytes)/float64(wasmBytes), compileTime, compileTime/time.Duration(len(mods)))
	t.Logf("outcomes: %v", outcomes)
}
