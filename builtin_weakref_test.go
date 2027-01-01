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
