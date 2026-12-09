package kernel

import (
	"fmt"
	"iter"
	"runtime/debug"
	"sync"

	"github.com/goccy/linuxwasm2go"
	"github.com/goccy/linuxwasm2go/base"
)

// tasks runs every kernel task on a stack of its own. The kernel has
// one CPU and switches tasks only through the wasm_switch_to import, so
// exactly one of these stacks runs kernel code at any time.
//
// Each stack is a coroutine (iter.Pull) of one goroutine, run: a task
// that switches yields to run, naming the task to go on, and run
// resumes that one. A coroutine is resumed where it stands, by the
// thread that switches, without the Go scheduler: handing the CPU from
// one goroutine to another through a channel has the scheduler wake a
// second thread for every switch, which took most of the time of a
// guest that switches often.
type tasks struct {
	k *Kernel
	// parked are the stacks that wait to be switched to, by task (its
	// task_struct address), current is the one that has the CPU, and
	// from the task that switched to it: what its switch returns. Only
	// the goroutine that runs the kernel touches them.
	parked  map[int64]*stack
	current *stack
	from    int64
	// running counts the goroutines that may still run or resume guest
	// code; Close waits for it.
	running sync.WaitGroup
}

// stack is one kernel stack: a coroutine that runs the kernel's code
// for a task until it switches away.
type stack struct {
	// resume runs the stack until it switches away, and returns its
	// switch; ok is false for a stack that has ended instead.
	resume func() (switched, bool)
	// drop unwinds the stack without running kernel code on it again.
	drop func()
	// yield gives the CPU up from inside the stack; it returns false
	// when the stack is dropped while it waits.
	yield func(switched) bool
}

// switched is what a stack says when it gives up the CPU.
type switched struct {
	m *base.Module
	// prev is the task that gives up the CPU, next the one to go on.
	prev, next int64
	// isNew says that next starts on a fresh stack, and prevDead that
	// prev's stack never runs again.
	isNew, prevDead bool
}

func newTasks(k *Kernel) *tasks {
	return &tasks{k: k, parked: map[int64]*stack{}}
}

// stackDropped unwinds a kernel stack that never runs again: the task
// exited, restarted on a fresh stack, or the kernel ended.
type stackDropped struct{}

// newStack makes the stack that runs fn when it is first resumed.
func (t *tasks) newStack(fn func()) *stack {
	s := &stack{}
	s.resume, s.drop = iter.Pull(func(yield func(switched) bool) {
		defer func() {
			r := recover()
			if r == nil {
				return
			}
			if _, ok := r.(stackDropped); ok {
				return
			}
			// A trap's panic value that is an error stays one, for
			// errors.Is and errors.As.
			if err, ok := r.(error); ok {
				t.k.fail(fmt.Errorf("%w: %w\n%s", errTrap, err, debug.Stack()))
				return
			}
			t.k.fail(fmt.Errorf("%w: %v\n%s", errTrap, r, debug.Stack()))
		}()
		s.yield = yield
		fn()
	})
	return s
}

// spawn runs fn as the kernel's first stack, and after it every stack
// the kernel switches to, on a new goroutine, until the kernel ends.
func (t *tasks) spawn(fn func()) {
	t.running.Add(1)
	go func() {
		defer t.running.Done()
		t.run(t.newStack(fn))
	}()
}

// run gives the CPU to one stack after another, as the stacks ask.
func (t *tasks) run(first *stack) {
	// However the kernel ends, the stacks that wait are unwound.
	defer func() {
		for task, s := range t.parked {
			delete(t.parked, task)
			s.drop()
		}
	}()
	for s := first; ; {
		t.current = s
		sw, ok := s.resume()
		if !ok {
			// The stack that had the CPU ended: the kernel has, or has
			// failed.
			return
		}
		if sw.prevDead {
			s.drop()
		} else {
			t.parked[sw.prev] = s
		}
		if sw.isNew {
			// A task that restarts on a fresh stack leaves its old one
			// behind.
			if old, ok := t.parked[sw.next]; ok {
				delete(t.parked, sw.next)
				old.drop()
			}
			s = t.newStack(func() {
				linuxwasm2go.RetFromFork(sw.m, sw.prev, sw.next)
				panic("task returned from ret_from_fork")
			})
		} else {
			next, ok := t.parked[sw.next]
			if !ok {
				t.k.fail(fmt.Errorf("%w: switch to unknown task %#x", errTrap, sw.next))
				return
			}
			delete(t.parked, sw.next)
			s = next
		}
		t.from = sw.prev
	}
}

// switchTo gives the CPU from prev to next; it returns, on prev's
// stack, the task that later switches back to prev.
func (t *tasks) switchTo(m *base.Module, prev, next int64, isNew, prevDead bool) int64 {
	if t.k.exited() {
		panic(stackDropped{})
	}
	if !t.current.yield(switched{m: m, prev: prev, next: next, isNew: isNew, prevDead: prevDead}) || t.k.exited() {
		panic(stackDropped{})
	}
	return t.from
}
