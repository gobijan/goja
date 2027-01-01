package goja

import (
	"runtime"
	"testing"
	"time"
)

func TestWeakRefAndFinalizationRegistryBasic(t *testing.T) {
	const SCRIPT = `
	let obj = { a: 1 };
	let sym = Symbol("weak");
	const wrObj = new WeakRef(obj);
	const wrSym = new WeakRef(sym);
	assert.sameValue(wrObj.deref(), obj);
	assert.sameValue(wrSym.deref(), sym);
	assert.sameValue(Object.prototype.toString.call(wrObj), "[object WeakRef]");

	assert.throws(TypeError, () => WeakRef(obj));
	assert.throws(TypeError, () => new WeakRef(42));
	assert.throws(TypeError, () => new WeakRef(Symbol.for("registered")));

	const fr = new FinalizationRegistry(() => {});
	assert.sameValue(Object.prototype.toString.call(fr), "[object FinalizationRegistry]");
	assert.throws(TypeError, () => FinalizationRegistry(() => {}));
	assert.throws(TypeError, () => new FinalizationRegistry(123));

	const token = {};
	assert.sameValue(fr.register(obj, "held", token), undefined);
	assert.sameValue(fr.register(sym, "held-sym", token), undefined);
	assert.sameValue(fr.unregister(token), true);
	assert.sameValue(fr.unregister(token), false);

	assert.throws(TypeError, () => fr.register(obj, obj));
	assert.throws(TypeError, () => fr.register(123, "held"));
	assert.throws(TypeError, () => fr.register(Symbol.for("reg"), "held"));
	assert.throws(TypeError, () => fr.register(obj, "held", 123));
	assert.throws(TypeError, () => fr.unregister(123));
	`
	testScriptWithTestLib(SCRIPT, _undefined, t)
}

func TestWeakRefKeepDuringJobAndGC(t *testing.T) {
	vm := New()
	_, err := vm.RunString(`
		var wr;
		(function() {
			let target = { secret: 42 };
			wr = new WeakRef(target);
			target = null;
		})();
		// Within the same synchronous job, KeepDuringJob guarantees deref() succeeds.
		if (!wr.deref() || wr.deref().secret !== 42) {
			throw new Error("expected WeakRef target to remain alive during same job");
		}
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Across job boundaries, GC may reclaim the target.
	collected := false
	for i := 0; i < 50; i++ {
		runtime.GC()
		v, err := vm.RunString(`wr.deref() === undefined`)
		if err != nil {
			t.Fatal(err)
		}
		if v.ToBoolean() {
			collected = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !collected {
		t.Fatal("expected WeakRef target to be garbage collected after job boundary")
	}
}

func TestFinalizationRegistryGCAndCleanup(t *testing.T) {
	vm := New()
	_, err := vm.RunString(`
		var cleaned = [];
		var fr = new FinalizationRegistry(function(held) {
			cleaned.push(held);
			if (held === "thrower") {
				throw new Error("cleanup error should not stop other cleanups");
			}
		});
		var keepToken = {};
		(function() {
			let a = { name: "a" };
			let b = { name: "b" };
			let c = { name: "c" };
			fr.register(a, "thrower");
			fr.register(b, "kept");
			fr.register(c, "unregistered", keepToken);
			fr.unregister(keepToken);
		})();
	`)
	if err != nil {
		t.Fatal(err)
	}

	done := false
	for i := 0; i < 50; i++ {
		runtime.GC()
		v, err := vm.RunString(`cleaned.length`)
		if err != nil {
			t.Fatal(err)
		}
		if v.ToInteger() >= 2 {
			done = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !done {
		t.Fatal("expected FinalizationRegistry cleanup callbacks to run after GC")
	}

	v, err := vm.RunString(`cleaned.slice().sort().join(",")`)
	if err != nil {
		t.Fatal(err)
	}
	if got := v.String(); got != "kept,thrower" {
		t.Fatalf("unexpected cleaned values: %q", got)
	}
}

func TestFinalizationRegistryAsyncCallbackAndErrorHandler(t *testing.T) {
	vm := New()
	var reported []*Exception
	vm.SetFinalizationErrorHandler(func(err *Exception) {
		reported = append(reported, err)
	})

	_, err := vm.RunString(`
		var asyncCompleted = false;
		var fr = new FinalizationRegistry(function(held) {
			if (held === "async") {
				Promise.resolve().then(() => { asyncCompleted = true; });
			} else if (held === "fail") {
				throw new Error("boom");
			}
		});
		(function() {
			let o1 = {};
			let o2 = {};
			fr.register(o1, "async");
			fr.register(o2, "fail");
		})();
	`)
	if err != nil {
		t.Fatal(err)
	}

	done := false
	for i := 0; i < 50; i++ {
		runtime.GC()
		v, err := vm.RunString(`asyncCompleted`)
		if err != nil {
			t.Fatal(err)
		}
		if v.ToBoolean() && len(reported) == 1 {
			done = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !done {
		t.Fatalf("expected async cleanup microtask and error handler to complete (reported=%d)", len(reported))
	}
}

func TestFinalizationRegistryInterruptPreservesPending(t *testing.T) {
	vm := New()
	vm.Set("interruptNow", func() {
		vm.Interrupt("stop")
	})

	_, err := vm.RunString(`
		var seen = [];
		var interrupted = false;
		var fr = new FinalizationRegistry(function(held) {
			seen.push(held);
			if (!interrupted) {
				interrupted = true;
				interruptNow();
			}
		});
		(function() {
			let o1 = {};
			let o2 = {};
			fr.register(o1, "first");
			fr.register(o2, "second");
		})();
	`)
	if err != nil {
		t.Fatal(err)
	}

	interruptedSeen := false
	for i := 0; i < 50; i++ {
		runtime.GC()
		_, err := vm.RunString(`void 0`)
		if err != nil {
			if _, ok := err.(*InterruptedError); ok {
				interruptedSeen = true
				break
			}
			t.Fatal(err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !interruptedSeen {
		t.Fatal("expected cleanup callback interrupt")
	}

	// Next run should deliver the remaining pending held value(s) without losing them.
	for i := 0; i < 50; i++ {
		runtime.GC()
		v, err := vm.RunString(`seen.length`)
		if err != nil {
			t.Fatal(err)
		}
		if v.ToInteger() >= 2 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("expected remaining FinalizationRegistry cleanup callback after interrupt")
}

func TestWeakRefDerefDedupKeptAlive(t *testing.T) {
	vm := New()
	_, err := vm.RunString(`
		const target = {};
		const wr = new WeakRef(target);
		for (let i = 0; i < 1000; i++) {
			wr.deref();
		}
	`)
	if err != nil {
		t.Fatal(err)
	}
	// After leave(), keptAlive must be cleared.
	if len(vm.keptAlive) != 0 {
		t.Fatalf("expected keptAlive to be cleared after leave, got %d", len(vm.keptAlive))
	}
	// Within a single job, repeated deref() on the same WeakRef must pin only once.
	var maxKept int
	vm.Set("checkKept", func() int {
		if len(vm.keptAlive) > maxKept {
			maxKept = len(vm.keptAlive)
		}
		return len(vm.keptAlive)
	})
	_, err = vm.RunString(`
		const target2 = {};
		const wr2 = new WeakRef(target2);
		for (let i = 0; i < 500; i++) {
			wr2.deref();
		}
		checkKept();
	`)
	if err != nil {
		t.Fatal(err)
	}
	if maxKept != 1 {
		t.Fatalf("expected keptAlive to have 1 deduplicated entry, got %d", maxKept)
	}
}

func TestFinalizationRegistryUnregisterAfterCollectBeforeDrain(t *testing.T) {
	vm := New()
	_, err := vm.RunString(`
		var called = false;
		var token = {};
		var fr = new FinalizationRegistry(() => { called = true; });
		(function() {
			let target = {};
			fr.register(target, "held", token);
		})();
	`)
	if err != nil {
		t.Fatal(err)
	}

	// Wait for Go GC to run finRegOnCollect without entering leave() yet.
	frObj := vm.Get("fr").ToObject(vm).self.(*finalizationRegistryObject)
	collected := false
	for i := 0; i < 50; i++ {
		runtime.GC()
		frObj.state.mu.Lock()
		n := len(frObj.state.pendingIDs)
		frObj.state.mu.Unlock()
		if n > 0 {
			collected = true
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if !collected {
		t.Fatal("expected target to be collected before unregister")
	}

	// Now unregister inside JS before drain runs: must return true and suppress callback.
	v, err := vm.RunString(`fr.unregister(token)`)
	if err != nil {
		t.Fatal(err)
	}
	if !v.ToBoolean() {
		t.Fatal("expected unregister() to return true after GC collection before drain")
	}
	if vm.Get("called").ToBoolean() {
		t.Fatal("expected unregistered callback not to be invoked")
	}
}

func TestFinalizationRegistryWellKnownSymbolAndReentrantLeave(t *testing.T) {
	vm := New()
	vm.Set("runNested", func() {
		if _, err := vm.RunString(`1 + 1`); err != nil {
			t.Fatal(err)
		}
	})

	_, err := vm.RunString(`
		// Well-known symbols are valid targets and unregister cleanly
		const fr = new FinalizationRegistry(() => {});
		const tok = {};
		fr.register(Symbol.iterator, "iter", tok);
		if (!fr.unregister(tok)) {
			throw new Error("expected unregister(tok) on Symbol.iterator to return true");
		}
		if (fr.unregister(tok)) {
			throw new Error("expected second unregister(tok) to return false");
		}

		// Native callback calling RunString during Promise job drain must not break KeepDuringJob
		var wr;
		(function() {
			let obj = { ok: true };
			wr = new WeakRef(obj);
		})();
		var nestedDone = false;
		Promise.resolve().then(runNested).then(() => {
			if (!wr.deref() || !wr.deref().ok) {
				throw new Error("WeakRef target lost across re-entrant RunString");
			}
			nestedDone = true;
		});
	`)
	if err != nil {
		t.Fatal(err)
	}
	if !vm.Get("nestedDone").ToBoolean() {
		t.Fatal("expected nested promise chain to complete")
	}
}
