package goja

import (
	"fmt"
	"strings"
	"testing"
)

func makeInMemoryResolver(t *testing.T, sources map[string]string) ModuleResolver {
	t.Helper()
	cache := make(map[string]*ModuleProgram)
	return func(referencingModule, specifier string) (*ModuleProgram, error) {
		if mp, ok := cache[specifier]; ok {
			return mp, nil
		}
		src, ok := sources[specifier]
		if !ok {
			return nil, fmt.Errorf("module %q not found (imported from %q)", specifier, referencingModule)
		}
		mp, err := CompileModule(specifier, src)
		if err != nil {
			return nil, err
		}
		cache[specifier] = mp
		return mp, nil
	}
}

func TestES6ModuleLiveBindings(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./counter.js": `
			export let count = 0;
			export function inc() { count++; }
			export default function getCount() { return count; }
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import getCount, { count, inc } from "./counter.js";
		export const before = count;
		inc();
		inc();
		export const after = count;
		export const viaDefault = getCount();
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("before").ToInteger(); got != 0 {
		t.Fatalf("expected before=0, got %d", got)
	}
	if got := ns.Get("after").ToInteger(); got != 2 {
		t.Fatalf("expected after=2, got %d", got)
	}
	if got := ns.Get("viaDefault").ToInteger(); got != 2 {
		t.Fatalf("expected viaDefault=2, got %d", got)
	}
}

func TestES6ModuleCyclicDependenciesAndHoisting(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./a.js": `
			import { b } from "./b.js";
			export function a(n) { return n <= 0 ? 0 : b(n - 1) + 1; }
		`,
		"./b.js": `
			import { a } from "./a.js";
			export function b(n) { return n <= 0 ? 0 : a(n - 1) + 1; }
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import { a } from "./a.js";
		export const result = a(10);
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("result").ToInteger(); got != 10 {
		t.Fatalf("expected result=10, got %d", got)
	}
}

func TestES6ModuleImmutableImportBinding(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./x.js": `export let x = 1;`,
	}))

	_, err := vm.RunModuleString("main.js", `
		import { x } from "./x.js";
		x = 2;
	`)
	if err == nil {
		t.Fatal("expected TypeError assigning to imported binding")
	}
	if !strings.Contains(err.Error(), "TypeError") {
		t.Fatalf("expected TypeError, got: %v", err)
	}
}

func TestES6ModuleReExportsAndNamespace(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./leaf.js": `
			export const a = 1;
			export const b = 2;
			export default 99;
		`,
		"./mid.js": `
			export * from "./leaf.js";
			export * as leafNS from "./leaf.js";
			export { default as leafDefault } from "./leaf.js";
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import * as mid from "./mid.js";
		export const keys = Object.keys(mid).join(",");
		export const sum = mid.a + mid.b + mid.leafDefault + mid.leafNS.default;
		export const tag = Object.prototype.toString.call(mid);
		export const protoIsNull = Object.getPrototypeOf(mid) === null;
		export const topThis = this;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("keys").String(); got != "a,b,leafDefault,leafNS" {
		t.Fatalf("unexpected keys: %q", got)
	}
	if got := ns.Get("sum").ToInteger(); got != 201 {
		t.Fatalf("expected sum=201, got %d", got)
	}
	if got := ns.Get("tag").String(); got != "[object Module]" {
		t.Fatalf("expected [object Module], got %q", got)
	}
	if !ns.Get("protoIsNull").ToBoolean() {
		t.Fatal("expected Module Namespace prototype to be null")
	}
	if ns.Get("topThis") != Undefined() {
		t.Fatalf("expected top-level this in module to be undefined, got %v", ns.Get("topThis"))
	}
}

func TestES6ModuleReuseAcrossRuntimes(t *testing.T) {
	dep, err := CompileModule("dep.js", `export let n = 0; export function bump() { return ++n; }`)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := CompileModule("entry.js", `import { bump } from "./dep.js"; export const v = bump();`)
	if err != nil {
		t.Fatal(err)
	}

	for i := 0; i < 3; i++ {
		vm := New()
		vm.SetModuleResolver(func(_, spec string) (*ModuleProgram, error) {
			if spec == "./dep.js" {
				return dep, nil
			}
			return nil, fmt.Errorf("not found: %s", spec)
		})
		ns, err := vm.RunModule(entry)
		if err != nil {
			t.Fatalf("runtime %d error: %v", i, err)
		}
		if got := ns.Get("v").ToInteger(); got != 1 {
			t.Fatalf("runtime %d expected isolated v=1, got %d", i, got)
		}
	}
}

func TestES6ModuleDirectEvalAndClosures(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./vals.js": `
			export let v = 10;
			export function setV(x) { v = x; }
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import { v, setV } from "./vals.js";
		const readViaClosure = () => v;
		const readViaEval = () => eval("v");
		export const a = readViaClosure();
		export const b = readViaEval();
		setV(42);
		export const c = readViaClosure();
		export const d = readViaEval();
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for name, want := range map[string]int64{"a": 10, "b": 10, "c": 42, "d": 42} {
		if got := ns.Get(name).ToInteger(); got != want {
			t.Fatalf("%s: expected %d, got %d", name, want, got)
		}
	}
}

func TestES6ModuleForbidsHTMLComments(t *testing.T) {
	if _, err := CompileModule("html.js", "<!-- comment\nexport const x = 1;"); err == nil {
		t.Fatal("expected SyntaxError for HTML open comment in module")
	}
	if _, err := CompileModule("html2.js", "--> comment\nexport const x = 1;"); err == nil {
		t.Fatal("expected SyntaxError for HTML close comment in module")
	}
}

// Resolver errors during namespace creation must return an error rather than panic.
func TestES6ModuleNamespaceResolverErrorNoPanic(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./a.js": `
			import "./b.js";
			export * from "./missing.js";
		`,
		"./b.js": `
			import * as a from "./a.js";
			export const x = a;
		`,
	}))

	_, err := vm.RunModuleString("entry.js", `import "./a.js";`)
	if err == nil {
		t.Fatal("expected error for missing module")
	}
}

// A resolver that recompiles acyclic dependencies on each call must not cause nil env access.
func TestES6ModuleNonCachingResolver(t *testing.T) {
	sources := map[string]string{
		"./dep.js": `export const v = 7;`,
	}
	vm := New()
	vm.SetModuleResolver(func(ref, spec string) (*ModuleProgram, error) {
		src, ok := sources[spec]
		if !ok {
			return nil, fmt.Errorf("not found: %s", spec)
		}
		// Intentionally recompile every time without caching
		return CompileModule(spec, src)
	})

	ns, err := vm.RunModuleString("main.js", `
		import { v } from "./dep.js";
		export const doubled = v * 2;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("doubled").ToInteger(); got != 14 {
		t.Fatalf("expected 14, got %d", got)
	}
}

// A non-caching resolver on a cyclic module graph must fail with a linking depth error instead of exhausting the stack.
func TestES6ModuleNonCachingCyclicResolverDepthLimit(t *testing.T) {
	sources := map[string]string{
		"./a.js": `import "./b.js"; export const a = 1;`,
		"./b.js": `import "./a.js"; export const b = 2;`,
	}
	vm := New()
	vm.SetModuleResolver(func(ref, spec string) (*ModuleProgram, error) {
		src, ok := sources[spec]
		if !ok {
			return nil, fmt.Errorf("not found: %s", spec)
		}
		return CompileModule(spec, src)
	})

	_, err := vm.RunModuleString("entry.js", `import "./a.js";`)
	if err == nil || !strings.Contains(err.Error(), "Maximum module linking depth") {
		t.Fatalf("expected linking depth RangeError, got: %v", err)
	}
}

// An interrupt triggered inside a module's Promise microtask must be returned as *InterruptedError, not panic.
func TestES6ModuleInterruptInMicrotask(t *testing.T) {
	vm := New()
	vm.Set("triggerInterrupt", func(call FunctionCall) Value {
		vm.Interrupt("microtask timeout")
		return Undefined()
	})

	_, err := vm.RunModuleString("main.js", `
		Promise.resolve().then(() => {
			triggerInterrupt();
			for (;;) {}
		});
	`)
	if err == nil {
		t.Fatal("expected InterruptedError")
	}
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}
	// Verify interrupt state was cleaned up by leaveAbrupt()
	vm.ClearInterrupt()
	v, err := vm.RunString("1 + 1")
	if err != nil || v.ToInteger() != 2 {
		t.Fatalf("runtime unusable after microtask interrupt: v=%v err=%v", v, err)
	}
}

// A panic inside the host resolver must not leave the module wedged in linking state.
func TestES6ModuleResolverPanicRecovery(t *testing.T) {
	vm := New()
	shouldPanic := true
	dep, err := CompileModule("dep.js", `export const ok = 123;`)
	if err != nil {
		t.Fatal(err)
	}
	entry, err := CompileModule("entry.js", `import { ok } from "./dep.js"; export const res = ok;`)
	if err != nil {
		t.Fatal(err)
	}

	vm.SetModuleResolver(func(ref, spec string) (*ModuleProgram, error) {
		if shouldPanic {
			panic("boom from host resolver")
		}
		return dep, nil
	})

	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic from resolver")
			}
		}()
		_, _ = vm.RunModule(entry)
	}()

	shouldPanic = false
	ns, err := vm.RunModule(entry)
	if err != nil {
		t.Fatalf("expected retry after panic to succeed, got: %v", err)
	}
	if got := ns.Get("res").ToInteger(); got != 123 {
		t.Fatalf("expected 123, got %d", got)
	}
}

// Promise microtasks queued by dependencies must run after the importing module's synchronous body.
func TestES6ModuleMicrotaskOrdering(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./dep.js": `
			export const log = [];
			log.push("dep-sync");
			Promise.resolve().then(() => log.push("dep-microtask"));
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import { log } from "./dep.js";
		log.push("main-sync");
		Promise.resolve().then(() => log.push("main-microtask"));
		export { log };
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	got := fmt.Sprintf("%v", ns.Get("log").Export())
	want := "[dep-sync main-sync dep-microtask main-microtask]"
	if got != want {
		t.Fatalf("unexpected microtask order: got %s, want %s", got, want)
	}
}

// Setting a property on Object.create(ns) must throw TypeError in strict mode.
func TestES6ModuleNamespacePrototypeSetThrows(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./m.js": `export const foo = 1;`,
	}))

	_, err := vm.RunModuleString("main.js", `
		import * as ns from "./m.js";
		const o = Object.create(ns);
		o.foo = 2;
	`)
	if err == nil || !strings.Contains(err.Error(), "TypeError") {
		t.Fatalf("expected TypeError when setting property via namespace prototype, got: %v", err)
	}
}

// 'await' is a reserved identifier anywhere inside a module (including inside nested regular functions).
func TestES6ModuleForbidsAwaitIdentifierInNestedFunctions(t *testing.T) {
	cases := []string{
		`function f() { var await; }`,
		`function f(await) {}`,
		`function f() { return await; }`,
		`const f = () => { let await = 1; };`,
		`function f() { var aw\u0061it; }`,
	}
	for _, src := range cases {
		if _, err := CompileModule("mod.js", src); err == nil {
			t.Fatalf("expected SyntaxError for %q in module", src)
		}
	}
	// Async functions using await expression and property names named 'await' must still work.
	valid := []string{
		`export async function f(p) { return await p; }`,
		`export const o = { await: 1 }; export const x = o.await;`,
	}
	for _, src := range valid {
		if _, err := CompileModule("mod.js", src); err != nil {
			t.Fatalf("unexpected error for %q: %v", src, err)
		}
	}
}

// Diamond export-* graphs must resolve in linear time without exponential blowup.
func TestES6ModuleDiamondExportStarLinearTime(t *testing.T) {
	const depth = 25
	sources := make(map[string]string)
	sources[fmt.Sprintf("./n%d.js", depth)] = `export const leaf = 42;`
	for i := 0; i < depth; i++ {
		next := fmt.Sprintf("./n%d.js", i+1)
		// Two branches referencing the same downstream graph via export *
		a := fmt.Sprintf("./a%d.js", i)
		b := fmt.Sprintf("./b%d.js", i)
		sources[a] = fmt.Sprintf(`export * from %q;`, next)
		sources[b] = fmt.Sprintf(`export * from %q;`, next)
		sources[fmt.Sprintf("./n%d.js", i)] = fmt.Sprintf("export * from %q;\nexport * from %q;\n", a, b)
	}
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, sources))

	ns, err := vm.RunModuleString("main.js", `
		import { leaf } from "./n0.js";
		export { leaf };
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("leaf").ToInteger(); got != 42 {
		t.Fatalf("expected 42, got %d", got)
	}
}

// Uncatchable InterruptedError must not permanently poison a module's evalError.
func TestES6ModuleInterruptDoesNotPoisonModule(t *testing.T) {
	vm := New()
	shouldInterrupt := true
	vm.Set("maybeInterrupt", func(call FunctionCall) Value {
		if shouldInterrupt {
			vm.Interrupt("timeout")
		}
		return vm.ToValue(99)
	})

	mp, err := CompileModule("m.js", `export const val = maybeInterrupt();`)
	if err != nil {
		t.Fatal(err)
	}

	_, err = vm.RunModule(mp)
	if err == nil {
		t.Fatal("expected InterruptedError")
	}
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}

	vm.ClearInterrupt()
	shouldInterrupt = false
	ns, err := vm.RunModule(mp)
	if err != nil {
		t.Fatalf("expected module retry after interrupt to succeed, got: %v", err)
	}
	if got := ns.Get("val").ToInteger(); got != 99 {
		t.Fatalf("expected 99, got %d", got)
	}
}

// Repeated RunModuleString calls must not retain ephemeral entry modules in Runtime.
func TestES6ModuleRunModuleStringNoLeak(t *testing.T) {
	vm := New()
	for i := 0; i < 20; i++ {
		if _, err := vm.RunModuleString("tmp.js", `export const x = 1;`); err != nil {
			t.Fatal(err)
		}
	}
	if n := len(vm.moduleInstances); n != 0 {
		t.Fatalf("expected 0 retained module instances after RunModuleString, got %d", n)
	}
}

// Module Namespace Export() must return the exported key-value map.
func TestES6ModuleNamespaceExport(t *testing.T) {
	vm := New()
	ns, err := vm.RunModuleString("m.js", `
		export const a = 1;
		export const b = "hello";
		export default true;
	`)
	if err != nil {
		t.Fatal(err)
	}
	exported, ok := ns.Export().(map[string]interface{})
	if !ok {
		t.Fatalf("expected map[string]interface{}, got %T", ns.Export())
	}
	if exported["a"] != int64(1) || exported["b"] != "hello" || exported["default"] != true {
		t.Fatalf("unexpected exported map: %#v", exported)
	}
}

// Syntax errors in imported dependencies must be wrapped consistently as *Exception.
func TestES6ModuleDependencySyntaxErrorWrapped(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./bad.js": `export const = 1;`,
	}))

	_, err := vm.RunModuleString("main.js", `import "./bad.js";`)
	if err == nil {
		t.Fatal("expected error")
	}
	if _, ok := err.(*Exception); !ok {
		t.Fatalf("expected *Exception for dependency syntax error, got %T: %v", err, err)
	}
}

// CompileAST and CompileModuleAST must reject ASTs parsed with the mismatched goal.
func TestES6ModuleASTGoalMismatch(t *testing.T) {
	modAST, err := ParseModule("m.js", `export const x = 1;`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileAST(modAST, true); err == nil {
		t.Fatal("expected CompileAST to reject module AST")
	}

	scriptAST, err := Parse("s.js", `const x = 1;`)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := CompileModuleAST(scriptAST); err == nil {
		t.Fatal("expected CompileModuleAST to reject script AST")
	}
}

func TestES6ModuleImportMetaAndCustomizer(t *testing.T) {
	vm := New()
	vm.SetImportMetaCustomizer(func(moduleName string, meta *Object) {
		_ = meta.Set("url", "file:///"+moduleName)
	})

	ns, err := vm.RunModuleString("app/main.js", `
		export const url = import.meta.url;
		export const same = import.meta === import.meta;
		export const protoIsNull = Object.getPrototypeOf(import.meta) === null;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("url").String(); got != "file:///app/main.js" {
		t.Fatalf("unexpected url: %q", got)
	}
	if !ns.Get("same").ToBoolean() || !ns.Get("protoIsNull").ToBoolean() {
		t.Fatal("import.meta identity or prototype invariant failed")
	}
}

func TestES6ModuleDynamicImportAndJSONAttributes(t *testing.T) {
	vm := New()
	cache := make(map[string]*ModuleProgram)
	vm.SetModuleResolverWithAttributes(func(ref, spec string, attrs map[string]string) (*ModuleProgram, error) {
		key := spec + "|" + attrs["type"]
		if mp, ok := cache[key]; ok {
			return mp, nil
		}
		var mp *ModuleProgram
		var err error
		if attrs["type"] == "json" {
			mp, err = CompileJSONModule(spec, `{"answer": 42, "items": [1, 2, 3]}`)
		} else {
			mp, err = CompileModule(spec, `export const greeting = "hello";`)
		}
		if err != nil {
			return nil, err
		}
		cache[key] = mp
		return mp, nil
	})

	ns, err := vm.RunModuleString("main.js", `
		import data from "./data.json" with { type: "json" };
		const dyn = await import("./mod.js");
		const dynJson = await import("./data.json", { with: { type: "json" } });
		export const answer = data.answer;
		export const sameJsonObj = data === dynJson.default;
		export const greeting = dyn.greeting;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("answer").ToInteger(); got != 42 {
		t.Fatalf("expected 42, got %d", got)
	}
	if !ns.Get("sameJsonObj").ToBoolean() {
		t.Fatal("expected static and dynamic JSON module imports to share identity")
	}
	if got := ns.Get("greeting").String(); got != "hello" {
		t.Fatalf("expected hello, got %q", got)
	}
}

func TestES6ModuleTopLevelAwaitAndRunModuleAsync(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./async_dep.js": `
			const base = await Promise.resolve(20);
			export const value = base + 1;
		`,
	}))

	mp, err := CompileModule("entry.js", `
		import { value } from "./async_dep.js";
		const extra = await Promise.resolve(21);
		export const total = value + extra;
	`)
	if err != nil {
		t.Fatal(err)
	}

	p, err := vm.RunModuleAsync(mp)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if p.State() != PromiseStateFulfilled {
		t.Fatalf("expected fulfilled promise, got state=%v result=%v", p.State(), p.Result())
	}
	ns := p.Result().(*Object)
	if got := ns.Get("total").ToInteger(); got != 42 {
		t.Fatalf("expected total=42, got %d", got)
	}
}

func TestES6ModuleTLAInterruptBeforeFirstAwait(t *testing.T) {
	vm := New()
	vm.Set("haltNow", func(call FunctionCall) Value {
		vm.Interrupt("tla-timeout")
		return Undefined()
	})
	mp, err := CompileModule("tla.js", `
		haltNow();
		while (true) {}
		await 0;
	`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = vm.RunModule(mp)
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}
}

func TestES6ModuleDynamicImportCannotSwallowInterrupt(t *testing.T) {
	vm := New()
	vm.Set("haltNow", func(call FunctionCall) Value {
		vm.Interrupt("dyn-timeout")
		return Undefined()
	})
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./loop.js": `haltNow(); while (true) {}`,
	}))

	_, err := vm.RunModuleString("main.js", `
		export let caught = false;
		import("./loop.js").catch(() => { caught = true; });
	`)
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError to escape dynamic import().catch(), got %T: %v", err, err)
	}
}

func TestES6ModuleDynamicImportOfEvaluatingAsyncDep(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(makeInMemoryResolver(t, map[string]string{
		"./dep.js": `
			export const v = await Promise.resolve(77);
		`,
		"./sib.js": `
			export const p = import("./dep.js").then(m => m.v);
		`,
	}))

	ns, err := vm.RunModuleString("main.js", `
		import "./dep.js";
		import { p } from "./sib.js";
		export const got = await p;
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := ns.Get("got").ToInteger(); got != 77 {
		t.Fatalf("expected 77, got %d", got)
	}
}

func TestES6ModuleRunModulePendingError(t *testing.T) {
	vm := New()
	_, err := vm.RunModuleString("pending.js", `
		await new Promise(() => {});
		export const x = 1;
	`)
	if err != ErrModulePending {
		t.Fatalf("expected ErrModulePending, got: %v", err)
	}
}

func TestES6ModuleAsyncArrowIsNotTLA(t *testing.T) {
	mp, err := CompileModule("arrow.js", `
		export const f = async () => await Promise.resolve(1);
	`)
	if err != nil {
		t.Fatal(err)
	}
	if mp.hasTLA {
		t.Fatal("async arrow function with expression body must not mark module as HasTLA")
	}
}

func TestES6ModuleNewlineBeforeWithAttributes(t *testing.T) {
	mp, err := CompileModule("nl.js", "import data from \"./d.json\"\nwith { type: \"json\" };\nexport { data };")
	if err != nil {
		t.Fatalf("expected newline before 'with' to parse cleanly, got: %v", err)
	}
	reqs := mp.RequestedModuleRequests()
	if len(reqs) != 1 || reqs[0].Specifier != "./d.json" || reqs[0].Attributes["type"] != "json" {
		t.Fatalf("unexpected RequestedModuleRequests: %#v", reqs)
	}
}

func TestES6ModuleDynamicImportResolverPanicRejectsPromise(t *testing.T) {
	vm := New()
	vm.SetModuleResolver(func(ref, spec string) (*ModuleProgram, error) {
		panic(vm.NewTypeError("custom resolver error"))
	})
	ns, err := vm.RunModuleString("main.js", `
		export let msg = "";
		try {
			await import("./anything.js");
		} catch (e) {
			msg = String(e);
		}
	`)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !strings.Contains(ns.Get("msg").String(), "custom resolver error") {
		t.Fatalf("expected rejected promise with custom error, got %q", ns.Get("msg").String())
	}
}

func TestES6ModuleTLARejectionNotDoubleReported(t *testing.T) {
	vm := New()
	unhandled := 0
	vm.SetPromiseRejectionTracker(func(p *Promise, op PromiseRejectionOperation) {
		if op == PromiseRejectionReject {
			unhandled++
		}
	})
	_, err := vm.RunModuleString("fail.js", `
		await Promise.resolve();
		throw new Error("boom");
	`)
	if err == nil || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("expected boom error, got %v", err)
	}
	if unhandled != 0 {
		t.Fatalf("expected 0 unhandled rejection notifications, got %d", unhandled)
	}
}

func TestES6ModuleJSONAttributeRejectsJSModule(t *testing.T) {
	vm := New()
	vm.SetModuleResolverWithAttributes(func(ref, spec string, attrs map[string]string) (*ModuleProgram, error) {
		// Deliberately return a JS module instead of a JSON module
		return CompileModule(spec, `export default 1;`)
	})
	_, err := vm.RunModuleString("main.js", `import x from "./fake.json" with { type: "json" };`)
	if err == nil || !strings.Contains(err.Error(), "TypeError") {
		t.Fatalf("expected TypeError when non-JSON module returned for type:\"json\", got: %v", err)
	}
}

func TestES6ModuleInterruptViaRunStringResetsAsyncModule(t *testing.T) {
	vm := New()
	shouldInterrupt := true
	vm.Set("maybeInterrupt", func() {
		if shouldInterrupt {
			shouldInterrupt = false
			vm.Interrupt("stop-dynamic-tla")
		}
	})

	tlaMod, err := CompileModule("tla.js", `
		await Promise.resolve();
		maybeInterrupt();
		export const value = 99;
	`)
	if err != nil {
		t.Fatal(err)
	}
	vm.SetModuleResolver(func(ref, spec string) (*ModuleProgram, error) {
		if spec == "./tla.js" {
			return tlaMod, nil
		}
		return nil, fmt.Errorf("not found: %s", spec)
	})

	// Interrupt during dynamic import() triggered from RunString (outside RunModule).
	_, err = vm.RunString(`import("./tla.js");`)
	if _, ok := err.(*InterruptedError); !ok {
		t.Fatalf("expected *InterruptedError, got %T: %v", err, err)
	}

	// Subsequent RunModule must recover and succeed cleanly rather than staying wedged.
	ns, err := vm.RunModule(tlaMod)
	if err != nil {
		t.Fatalf("expected retry to succeed after interrupt, got %v", err)
	}
	if got := ns.Get("value").ToInteger(); got != 99 {
		t.Fatalf("expected value=99, got %d", got)
	}
}

func TestES6ModuleInterruptPreservesUnrelatedPendingModule(t *testing.T) {
	vm := New()
	extPromise, resolveExt, _ := vm.NewPromise()
	vm.Set("extPromise", extPromise)
	vm.Set("interruptNow", func() {
		vm.Interrupt("unrelated-timeout")
	})

	modX, err := CompileModule("x.js", `
		const v = await extPromise;
		export const result = v * 2;
	`)
	if err != nil {
		t.Fatal(err)
	}
	modY, err := CompileModule("y.js", `
		interruptNow();
		export const y = 1;
	`)
	if err != nil {
		t.Fatal(err)
	}

	pX, err := vm.RunModuleAsync(modX)
	if err != nil {
		t.Fatal(err)
	}
	if pX.State() != PromiseStatePending {
		t.Fatalf("expected modX pending, got %v", pX.State())
	}

	// Interrupt unrelated module Y.
	if _, err := vm.RunModule(modY); err == nil {
		t.Fatal("expected interrupt error from modY")
	}

	// Resolving extPromise must still settle modX cleanly!
	if err := resolveExt(21); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunString(`void 0`); err != nil {
		t.Fatal(err)
	}
	if pX.State() != PromiseStateFulfilled {
		t.Fatalf("expected modX to fulfill after unrelated interrupt, got state=%v", pX.State())
	}
	if got := pX.Result().ToObject(vm).Get("result").ToInteger(); got != 42 {
		t.Fatalf("expected result=42, got %d", got)
	}
}

func TestES6ModuleTLASyncThrowAndPendingRejectionTracking(t *testing.T) {
	// W4: Synchronous throw before first await in TLA module must NOT falsely trigger
	// PromiseRejectionTracker when handled via RunModule.
	vm := New()
	unhandled := 0
	vm.SetPromiseRejectionTracker(func(p *Promise, op PromiseRejectionOperation) {
		if op == PromiseRejectionReject {
			unhandled++
		}
	})
	_, err := vm.RunModuleString("sync-throw-tla.js", `
		if (true) throw new Error("early-boom");
		await Promise.resolve();
	`)
	if err == nil || !strings.Contains(err.Error(), "early-boom") {
		t.Fatalf("expected early-boom, got %v", err)
	}
	if unhandled != 0 {
		t.Fatalf("expected 0 false unhandled rejections, got %d", unhandled)
	}

	// W1: Late rejection after ErrModulePending must still notify PromiseRejectionTracker.
	extPromise, _, rejectExt := vm.NewPromise()
	vm.Set("extPromise", extPromise)
	mod, err := CompileModule("late-reject.js", `await extPromise;`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = vm.RunModule(mod)
	if err != ErrModulePending {
		t.Fatalf("expected ErrModulePending, got %v", err)
	}
	if err := rejectExt(vm.ToValue("late-fail")); err != nil {
		t.Fatal(err)
	}
	if _, err := vm.RunString(`void 0`); err != nil {
		t.Fatal(err)
	}
	if unhandled != 1 {
		t.Fatalf("expected 1 unhandled rejection for late TLA failure, got %d", unhandled)
	}
}

func TestES6ModuleDynamicImportAttributeEnumerationOrderAndDedup(t *testing.T) {
	mp, err := CompileModule("dedup.js", `
		import { a } from "./dep.js";
		import { b } from "./dep.js";
		export const sum = a + b;
	`)
	if err != nil {
		t.Fatal(err)
	}
	if reqs := mp.RequestedModules(); len(reqs) != 1 || reqs[0] != "./dep.js" {
		t.Fatalf("expected deduplicated RequestedModules [./dep.js], got %v", reqs)
	}

	vm := New()
	_, err = vm.RunString(`
		var errName = "";
		class CustomError extends Error {
			constructor() { super("custom"); this.name = "CustomError"; }
		}
		import("./dep.js", {
			with: {
				a: 123,
				get b() { throw new CustomError(); }
			}
		}).catch(e => { errName = e.name; });
	`)
	if err != nil {
		t.Fatal(err)
	}
	if got := vm.Get("errName").String(); got != "CustomError" {
		t.Fatalf("expected CustomError from full enumeration before validation, got %q", got)
	}
}
