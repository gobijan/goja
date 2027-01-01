package goja

import (
	"testing"
	"time"
)

func TestAsyncGeneratorSuperPropertyAccess(t *testing.T) {
	const SCRIPT = `
	let res = [];
	class A {
		async *items() {
			yield 1;
			yield 2;
		}
	}
	class B extends A {
		async *items() {
			yield* super.items();
			const arrow = () => super.items;
			if (typeof arrow() !== 'function') throw new Error('arrow super failed');
			yield 3;
		}
	}
	(async () => {
		for await (const v of new B().items()) {
			res.push(v);
		}
	})();
	`
	vm := New()
	if _, err := vm.RunString(SCRIPT); err != nil {
		t.Fatal(err)
	}
	if got := vm.Get("res").Export(); got == nil {
		t.Fatal("res is nil")
	} else if s := vm.Get("res").String(); s != "1,2,3" {
		t.Fatalf("expected 1,2,3, got %q", s)
	}
}

func TestAsyncGeneratorReturnClosesForAwaitSource(t *testing.T) {
	const SCRIPT = `
	let closed = false;
	let yielded = [];
	async function* source() {
		try {
			yield 10;
			yield 20;
			yield 30;
		} finally {
			closed = true;
		}
	}
	async function* double(src) {
		for await (const x of src) {
			yield x * 2;
		}
	}
	(async () => {
		for await (const y of double(source())) {
			yielded.push(y);
			break;
		}
	})();
	`
	vm := New()
	if _, err := vm.RunString(SCRIPT); err != nil {
		t.Fatal(err)
	}
	if !vm.Get("closed").ToBoolean() {
		t.Fatal("expected inner async iterator source to be closed when outer async generator returns")
	}
	if got := vm.Get("yielded").String(); got != "20" {
		t.Fatalf("expected yielded=[20], got %q", got)
	}
}

func TestAsyncGeneratorIterativeSyncThrowsNoStackOverflow(t *testing.T) {
	const SCRIPT = `
	let count = 0;
	async function* g() {
		for (let i = 0; i < 50000; i++) {
			try {
				yield* null;
			} catch (e) {
				count++;
			}
		}
		yield count;
	}
	let result;
	g().next().then(r => { result = r.value; });
	`
	vm := New()
	if _, err := vm.RunString(SCRIPT); err != nil {
		t.Fatal(err)
	}
	if got := vm.Get("result").ToInteger(); got != 50000 {
		t.Fatalf("expected 50000, got %d", got)
	}
}

func TestAsyncGeneratorLargeQueuedRequestsIterative(t *testing.T) {
	const SCRIPT = `
	async function* g() {
		return 1;
	}
	const it = g();
	let doneCount = 0;
	for (let i = 0; i < 20000; i++) {
		it.next().then(r => { if (r.done) doneCount++; });
	}
	`
	vm := New()
	if _, err := vm.RunString(SCRIPT); err != nil {
		t.Fatal(err)
	}
	if got := vm.Get("doneCount").ToInteger(); got != 20000 {
		t.Fatalf("expected 20000, got %d", got)
	}
}

func TestAsyncGeneratorInterruptRecovery(t *testing.T) {
	vm := New()
	vm.Set("halt", func(call FunctionCall) Value {
		vm.Interrupt("stop")
		return Undefined()
	})
	_, err := vm.RunString(`
		async function* g() {
			yield 1;
			halt();
			for (;;) {}
		}
		var it = g();
		it.next().then(() => it.next());
	`)
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}
	vm.ClearInterrupt()
	// After an interrupt, the aborted generator must be completed (not stuck in executing state).
	v, err := vm.RunString(`
		let settled = false;
		it.next().then(r => { settled = r.done; });
		settled;
	`)
	if err != nil {
		t.Fatal(err)
	}
	if !vm.Get("settled").ToBoolean() {
		t.Fatalf("expected aborted async generator to settle subsequent next() as done, v=%v", v)
	}
}

func TestArrayFromAsyncBasicAndMap(t *testing.T) {
	const SCRIPT = `
	async function* gen() {
		yield await Promise.resolve(1);
		yield 2;
		yield 3;
	}
	let res1, res2;
	Array.fromAsync(gen(), async (x, i) => x * 10 + i).then(a => { res1 = a.join(","); });
	Array.fromAsync({ length: 3, 0: Promise.resolve("a"), 1: "b", 2: Promise.resolve("c") }).then(a => { res2 = a.join("-"); });
	`
	vm := New()
	if _, err := vm.RunString(SCRIPT); err != nil {
		t.Fatal(err)
	}
	if got := vm.Get("res1").String(); got != "10,21,32" {
		t.Fatalf("expected 10,21,32, got %q", got)
	}
	if got := vm.Get("res2").String(); got != "a-b-c" {
		t.Fatalf("expected a-b-c, got %q", got)
	}
}

func TestArrayFromAsyncInterruptNativeMicrotaskLoopAndStepOrder(t *testing.T) {
	// Carbon I2: GetIteratorFromMethod runs before constructing C
	const orderScript = `
	let ctorCalled = false;
	function MyCtor() {
		ctorCalled = true;
		return [];
	}
	let caught = false;
	Array.fromAsync.call(MyCtor, {
		[Symbol.asyncIterator]() { throw new RangeError("iter-boom"); }
	}).catch(e => {
		caught = e instanceof RangeError;
	});
	`
	vm := New()
	if _, err := vm.RunString(orderScript); err != nil {
		t.Fatal(err)
	}
	if vm.Get("ctorCalled").ToBoolean() {
		t.Fatal("expected constructor not to be called when [Symbol.asyncIterator]() throws")
	}
	if !vm.Get("caught").ToBoolean() {
		t.Fatal("expected RangeError rejection from [Symbol.asyncIterator]()")
	}

	// Opus W2: Interrupt stops purely native infinite microtask chains in runJobs()
	vm2 := New()
	go func() {
		time.Sleep(20 * time.Millisecond)
		vm2.Interrupt("stop-native-loop")
	}()
	_, err := vm2.RunString(`
		Array.fromAsync({
			[Symbol.asyncIterator]: () => ({
				next: Promise.resolve.bind(Promise, { done: false })
			})
		});
	`)
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}
}
