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
