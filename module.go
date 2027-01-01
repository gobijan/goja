package goja

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"

	js_ast "github.com/dop251/goja/ast"
	"github.com/dop251/goja/file"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
	"github.com/dop251/goja/unistring"
)

type _moduleHalt struct{}

var moduleHalt _moduleHalt

func (_moduleHalt) exec(vm *vm) {
	vm.pc = -1
}

// ModuleResolver resolves an import specifier relative to referencingModule
// and returns the compiled ModuleProgram.
// To preserve ECMAScript module identity and prevent unbounded recursion on
// cyclic module graphs, implementations must return the same *ModuleProgram
// pointer for identical resolved modules.
type ModuleResolver func(referencingModule, specifier string) (*ModuleProgram, error)

// ModuleResolverWithAttributes resolves an import specifier along with its
// import attributes (e.g. `with { type: "json" }`) relative to referencingModule.
type ModuleResolverWithAttributes func(referencingModule, specifier string, attributes map[string]string) (*ModuleProgram, error)

// ImportMetaCustomizer is an optional host hook invoked once when a module's
// `import.meta` object is lazily created, allowing the host to populate
// properties such as `url`.
type ImportMetaCustomizer func(moduleName string, meta *Object)

const maxModuleLinkDepth = 1024

// ErrModulePending is returned by Runtime.RunModule when a Top-Level Await module
// remains pending after draining all synchronous microtasks (e.g. awaiting an unresolved
// external host Promise). Use Runtime.RunModuleAsync to obtain the evaluation Promise.
var ErrModulePending = errors.New("module evaluation is still pending")

// ModuleRequest represents an imported or re-exported module specifier together
// with any import attributes (e.g. `with { type: "json" }`).
type ModuleRequest struct {
	Specifier  string
	Attributes map[string]string
}

type moduleRequest struct {
	specifier  string
	attributes map[string]string
	key        string // length-prefixed canonical cache key combining specifier + sorted attributes
}

func makeModuleRequest(specifier string, attrs map[string]string) moduleRequest {
	if len(attrs) == 0 {
		return moduleRequest{
			specifier: specifier,
			key:       fmt.Sprintf("%d:%s", len(specifier), specifier),
		}
	}
	keys := make([]string, 0, len(attrs))
	for k := range attrs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var sb strings.Builder
	fmt.Fprintf(&sb, "%d:%s", len(specifier), specifier)
	for _, k := range keys {
		v := attrs[k]
		fmt.Fprintf(&sb, ";%d:%s=%d:%s", len(k), k, len(v), v)
	}
	cp := make(map[string]string, len(attrs))
	for k, v := range attrs {
		cp[k] = v
	}
	return moduleRequest{
		specifier:  specifier,
		attributes: cp,
		key:        sb.String(),
	}
}

func astAttrsToMap(attrs []*js_ast.ImportAttribute) map[string]string {
	if len(attrs) == 0 {
		return nil
	}
	m := make(map[string]string, len(attrs))
	for _, a := range attrs {
		m[a.Key.String()] = a.Value.Value.String()
	}
	return m
}

type importEntry struct {
	moduleRequest moduleRequest
	importName    unistring.String // "*" for namespace import, "default" for default, or export name
	localName     unistring.String
	isNamespace   bool
	offset        int
}

type exportEntry struct {
	exportName    unistring.String // empty for `export * from "mod"`
	moduleRequest moduleRequest    // empty specifier for local exports
	importName    unistring.String // "*" for `export * from` or `export * as ns from`, or imported export name
	localName     unistring.String // empty for indirect/star exports
	isStar        bool
	isNamespace   bool
	offset        int
}

// ModuleProgram is a compiled, runtime-independent representation of an ECMAScript Module
// (source text module or synthetic JSON module).
// It can be run across one or more Runtime instances via Runtime.RunModule or Runtime.RunModuleAsync.
type ModuleProgram struct {
	name string
	prg  *Program

	bodyStartPC int
	hasTLA      bool

	isJSON  bool
	jsonSrc string

	requestedModules      []moduleRequest
	importEntries         []importEntry
	localExportEntries    []exportEntry
	indirectExportEntries []exportEntry
	starExportEntries     []exportEntry

	envSize      int
	envNames     map[unistring.String]uint32
	thisSlot     uint32
	varSlots     []uint32
	localIsVar   map[unistring.String]bool
	localSlotMap map[unistring.String]uint32
}

// Name returns the module's name/path.
func (m *ModuleProgram) Name() string {
	return m.name
}

// RequestedModules returns the module specifiers imported or re-exported by this
// module in source order.
func (m *ModuleProgram) RequestedModules() []string {
	out := make([]string, len(m.requestedModules))
	for i, r := range m.requestedModules {
		out[i] = r.specifier
	}
	return out
}

// RequestedModuleRequests returns all module requests (specifier + attributes copy)
// imported or re-exported by this module in source order.
func (m *ModuleProgram) RequestedModuleRequests() []ModuleRequest {
	out := make([]ModuleRequest, len(m.requestedModules))
	for i, r := range m.requestedModules {
		var attrs map[string]string
		if len(r.attributes) > 0 {
			attrs = make(map[string]string, len(r.attributes))
			for k, v := range r.attributes {
				attrs[k] = v
			}
		}
		out[i] = ModuleRequest{
			Specifier:  r.specifier,
			Attributes: attrs,
		}
	}
	return out
}

// CompileJSONModule validates JSON source text and creates a synthetic ES module
// exporting the parsed JSON value as its sole `"default"` export (ECMA-262 ParseJSONModule).
// Each Runtime that evaluates the returned ModuleProgram receives its own freshly
// parsed, mutable JS value.
func CompileJSONModule(name, src string) (*ModuleProgram, error) {
	// Strip optional UTF-8 BOM if present, matching JSON module parsing expectations
	clean := strings.TrimPrefix(src, "\uFEFF")
	// Validate strict JSON syntax up front per ParseJSONModule
	d := json.NewDecoder(strings.NewReader(clean))
	d.UseNumber()
	var tmp interface{}
	if err := d.Decode(&tmp); err != nil {
		offset := 0
		if se, ok := err.(*json.SyntaxError); ok && se.Offset > 0 {
			offset = int(se.Offset) - 1
		}
		return nil, &CompilerSyntaxError{
			CompilerError: CompilerError{
				File:    file.NewFile(name, clean, 1),
				Offset:  offset,
				Message: fmt.Sprintf("Invalid JSON module: %v", err),
			},
		}
	}
	if tok, err := d.Token(); err != io.EOF {
		msg := fmt.Sprintf("Unexpected token at end of JSON module: %v", tok)
		if err != nil {
			msg = fmt.Sprintf("Invalid trailing data in JSON module: %v", err)
		}
		return nil, &CompilerSyntaxError{
			CompilerError: CompilerError{
				File:    file.NewFile(name, clean, 1),
				Offset:  int(d.InputOffset()),
				Message: msg,
			},
		}
	}

	mp := &ModuleProgram{
		name:    name,
		isJSON:  true,
		jsonSrc: clean,
		prg:     &Program{src: file.NewFile(name, clean, 1)},
		localExportEntries: []exportEntry{
			{
				exportName: "default",
				localName:  defaultExportBindingName,
			},
		},
		envSize: 1,
		envNames: map[unistring.String]uint32{
			defaultExportBindingName: 0 | maskConst | maskStrict,
		},
		localIsVar: map[unistring.String]bool{},
		localSlotMap: map[unistring.String]uint32{
			defaultExportBindingName: 0,
		},
	}
	return mp, nil
}

// ParseModule parses JavaScript source code with the ECMAScript Module goal.
func ParseModule(name, src string, options ...parser.Option) (*js_ast.Program, error) {
	opts := make([]parser.Option, 0, len(options)+1)
	opts = append(opts, options...)
	opts = append(opts, parser.WithModule)
	return Parse(name, src, opts...)
}

// CompileModule parses and compiles JavaScript source code as an ECMAScript Module.
func CompileModule(name, src string, options ...parser.Option) (*ModuleProgram, error) {
	astPrg, err := ParseModule(name, src, options...)
	if err != nil {
		return nil, err
	}
	return CompileModuleAST(astPrg)
}

// CompileModuleAST compiles a parsed module AST (produced by ParseModule) into a ModuleProgram.
func CompileModuleAST(prg *js_ast.Program) (mp *ModuleProgram, err error) {
	if !prg.IsModule {
		return nil, &CompilerSyntaxError{
			CompilerError: CompilerError{
				File:    prg.File,
				Message: "Cannot compile a script AST as a module; use ParseModule",
			},
		}
	}
	c := newCompiler()

	defer func() {
		if x := recover(); x != nil {
			mp = nil
			switch x1 := x.(type) {
			case *CompilerSyntaxError:
				err = x1
			default:
				panic(x)
			}
		}
	}()

	mp = c.compileModule(prg)
	return
}

func (c *compiler) compileModule(in *js_ast.Program) *ModuleProgram {
	c.p.src = in.File
	c.inModule = true

	// Outer global scope (strict) so unresolved names resolve to global env
	c.newScope()
	globalScope := c.scope
	globalScope.dynamic = true
	globalScope.strict = true

	// Module Environment Record scope
	c.newBlockScope()
	modScope := c.scope
	modScope.strict = true
	modScope.variable = true
	modScope.needStash = true

	mp := &ModuleProgram{
		prg:          c.p,
		hasTLA:       in.HasTLA,
		localIsVar:   make(map[unistring.String]bool),
		localSlotMap: make(map[unistring.String]uint32),
	}
	if in.File != nil {
		mp.name = in.File.Name()
	}

	seenRequests := make(map[string]struct{})
	addRequest := func(req moduleRequest) {
		if _, exists := seenRequests[req.key]; exists {
			return
		}
		seenRequests[req.key] = struct{}{}
		mp.requestedModules = append(mp.requestedModules, req)
	}

	// First pass: collect imports, exports, lexical declarations, hoisted functions, var declarations,
	// and validate all ES6 Module early errors (ECMA-262 16.2.1.1, 16.2.2.1, 16.2.3.1).
	lexNames := make(map[unistring.String]int)
	exportedNames := make(map[unistring.String]struct{})
	importByLocal := make(map[unistring.String]importEntry)

	addExportName := func(name unistring.String, offset int) {
		if _, exists := exportedNames[name]; exists {
			c.throwSyntaxErrorf(offset, "Duplicate export of '%s'", name)
		}
		exportedNames[name] = struct{}{}
	}

	addLexName := func(name unistring.String, offset int, allowLet bool) {
		if !allowLet && name == "let" {
			c.throwSyntaxError(offset, "let is disallowed as a lexically bound name")
		}
		c.checkIdentifierName(name, offset)
		c.checkIdentifierLName(name, offset)
		if _, exists := lexNames[name]; exists {
			c.throwSyntaxErrorf(offset, "Identifier '%s' has already been declared", name)
		}
		lexNames[name] = offset
	}

	// Create 'this' binding in module scope (evaluates to undefined)
	thisBinding := modScope.createThisBinding()
	thisBinding.inStash = true

	type hoistedFunc struct {
		fn      *js_ast.FunctionLiteral
		binding *binding
		lhsName unistring.String
	}
	var hoistedFuncs []hoistedFunc
	var defaultBinding *binding
	var rawLocalExports []exportEntry

	// Collect top-level var names in deterministic source order
	varNames := make(map[unistring.String]int)
	var varOrder []unistring.String
	for _, vd := range in.DeclarationList {
		for _, item := range vd.List {
			c.createBindings(item.Target, func(name unistring.String, offset int) {
				c.checkIdentifierName(name, offset)
				c.checkIdentifierLName(name, offset)
				if _, exists := varNames[name]; !exists {
					varNames[name] = offset
					varOrder = append(varOrder, name)
				}
			})
		}
	}

	// Process module items
	for _, st := range in.Body {
		switch st := st.(type) {
		case *js_ast.ImportDeclaration:
			req := makeModuleRequest(st.From.Value.String(), astAttrsToMap(st.Attributes))
			addRequest(req)
			if st.DefaultBinding != nil {
				name := st.DefaultBinding.Name
				offset := int(st.DefaultBinding.Idx) - 1
				addLexName(name, offset, true)
				ie := importEntry{
					moduleRequest: req,
					importName:    "default",
					localName:     name,
					offset:        offset,
				}
				mp.importEntries = append(mp.importEntries, ie)
				importByLocal[name] = ie
				b, _ := modScope.bindNameLexical(name, true, offset)
				b.isImport = true
				b.isConst = true
				b.isStrict = true
				b.inStash = true
			}
			if st.NamespaceBinding != nil {
				name := st.NamespaceBinding.Name
				offset := int(st.NamespaceBinding.Idx) - 1
				addLexName(name, offset, true)
				ie := importEntry{
					moduleRequest: req,
					importName:    "*",
					localName:     name,
					isNamespace:   true,
					offset:        offset,
				}
				mp.importEntries = append(mp.importEntries, ie)
				importByLocal[name] = ie
				b, _ := modScope.bindNameLexical(name, true, offset)
				b.isConst = true
				b.isStrict = true
				b.inStash = true
			}
			for _, spec := range st.NamedImports {
				name := spec.Local.Name
				offset := int(spec.Local.Idx) - 1
				addLexName(name, offset, true)
				ie := importEntry{
					moduleRequest: req,
					importName:    spec.Imported,
					localName:     name,
					offset:        offset,
				}
				mp.importEntries = append(mp.importEntries, ie)
				importByLocal[name] = ie
				b, _ := modScope.bindNameLexical(name, true, offset)
				b.isImport = true
				b.isConst = true
				b.isStrict = true
				b.inStash = true
			}

		case *js_ast.ExportDeclaration:
			if st.From != nil {
				req := makeModuleRequest(st.From.Value.String(), astAttrsToMap(st.Attributes))
				addRequest(req)
				if st.All {
					if st.HasNamespace {
						offset := int(st.NamespaceIdx) - 1
						addExportName(st.Namespace, offset)
						mp.indirectExportEntries = append(mp.indirectExportEntries, exportEntry{
							exportName:    st.Namespace,
							moduleRequest: req,
							importName:    "*",
							isNamespace:   true,
							offset:        offset,
						})
					} else {
						mp.starExportEntries = append(mp.starExportEntries, exportEntry{
							moduleRequest: req,
							importName:    "*",
							isStar:        true,
							offset:        int(st.Export) - 1,
						})
					}
				} else {
					for _, spec := range st.NamedExports {
						offset := int(spec.ExportedIdx) - 1
						addExportName(spec.Exported, offset)
						mp.indirectExportEntries = append(mp.indirectExportEntries, exportEntry{
							exportName:    spec.Exported,
							moduleRequest: req,
							importName:    spec.Local,
							offset:        int(spec.LocalIdx) - 1,
						})
					}
				}
			} else if st.Default {
				offset := int(st.Export) - 1
				addExportName("default", offset)
				if st.Declaration != nil {
					switch decl := st.Declaration.(type) {
					case *js_ast.FunctionDeclaration:
						if decl.Function.Name != nil {
							name := decl.Function.Name.Name
							fnOffset := int(decl.Function.Name.Idx) - 1
							addLexName(name, fnOffset, true)
							b, _ := modScope.bindNameLexical(name, true, fnOffset)
							b.inStash = true
							hoistedFuncs = append(hoistedFuncs, hoistedFunc{fn: decl.Function, binding: b})
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: "default",
								localName:  name,
								offset:     fnOffset,
							})
						} else {
							b, _ := modScope.bindNameLexical(defaultExportBindingName, true, offset)
							b.inStash = true
							defaultBinding = b
							hoistedFuncs = append(hoistedFuncs, hoistedFunc{fn: decl.Function, binding: b, lhsName: "default"})
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: "default",
								localName:  defaultExportBindingName,
								offset:     offset,
							})
						}
					case *js_ast.ClassDeclaration:
						if decl.Class.Name != nil {
							name := decl.Class.Name.Name
							clsOffset := int(decl.Class.Name.Idx) - 1
							addLexName(name, clsOffset, true)
							b, _ := modScope.bindNameLexical(name, true, clsOffset)
							b.inStash = true
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: "default",
								localName:  name,
								offset:     clsOffset,
							})
						} else {
							b, _ := modScope.bindNameLexical(defaultExportBindingName, true, offset)
							b.inStash = true
							defaultBinding = b
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: "default",
								localName:  defaultExportBindingName,
								offset:     offset,
							})
						}
					}
				} else {
					b, _ := modScope.bindNameLexical(defaultExportBindingName, true, offset)
					b.isConst = true
					b.isStrict = true
					b.inStash = true
					defaultBinding = b
					rawLocalExports = append(rawLocalExports, exportEntry{
						exportName: "default",
						localName:  defaultExportBindingName,
						offset:     offset,
					})
				}
			} else if st.Declaration != nil {
				switch decl := st.Declaration.(type) {
				case *js_ast.VariableStatement:
					for _, item := range decl.List {
						c.createBindings(item.Target, func(name unistring.String, offset int) {
							addExportName(name, offset)
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: name,
								localName:  name,
								offset:     offset,
							})
						})
					}
				case *js_ast.LexicalDeclaration:
					isConst := decl.Token == token.CONST
					for _, item := range decl.List {
						c.createBindings(item.Target, func(name unistring.String, offset int) {
							addLexName(name, offset, false)
							addExportName(name, offset)
							b, _ := modScope.bindNameLexical(name, true, offset)
							if isConst {
								b.isConst = true
								b.isStrict = true
							}
							b.inStash = true
							rawLocalExports = append(rawLocalExports, exportEntry{
								exportName: name,
								localName:  name,
								offset:     offset,
							})
						})
					}
				case *js_ast.FunctionDeclaration:
					name := decl.Function.Name.Name
					offset := int(decl.Function.Name.Idx) - 1
					addLexName(name, offset, true)
					addExportName(name, offset)
					b, _ := modScope.bindNameLexical(name, true, offset)
					b.inStash = true
					hoistedFuncs = append(hoistedFuncs, hoistedFunc{fn: decl.Function, binding: b})
					rawLocalExports = append(rawLocalExports, exportEntry{
						exportName: name,
						localName:  name,
						offset:     offset,
					})
				case *js_ast.ClassDeclaration:
					name := decl.Class.Name.Name
					offset := int(decl.Class.Name.Idx) - 1
					addLexName(name, offset, true)
					addExportName(name, offset)
					b, _ := modScope.bindNameLexical(name, true, offset)
					b.inStash = true
					rawLocalExports = append(rawLocalExports, exportEntry{
						exportName: name,
						localName:  name,
						offset:     offset,
					})
				}
			} else {
				// export { a, b as c };
				for _, spec := range st.NamedExports {
					offset := int(spec.LocalIdx) - 1
					c.checkIdentifierName(spec.Local, offset)
					addExportName(spec.Exported, int(spec.ExportedIdx)-1)
					rawLocalExports = append(rawLocalExports, exportEntry{
						exportName: spec.Exported,
						localName:  spec.Local,
						offset:     offset,
					})
				}
			}

		case *js_ast.FunctionDeclaration:
			name := st.Function.Name.Name
			offset := int(st.Function.Name.Idx) - 1
			addLexName(name, offset, true)
			b, _ := modScope.bindNameLexical(name, true, offset)
			b.inStash = true
			hoistedFuncs = append(hoistedFuncs, hoistedFunc{fn: st.Function, binding: b})

		case *js_ast.LexicalDeclaration:
			isConst := st.Token == token.CONST
			for _, item := range st.List {
				c.createBindings(item.Target, func(name unistring.String, offset int) {
					addLexName(name, offset, false)
					b, _ := modScope.bindNameLexical(name, true, offset)
					if isConst {
						b.isConst = true
						b.isStrict = true
					}
					b.inStash = true
				})
			}

		case *js_ast.ClassDeclaration:
			name := st.Class.Name.Name
			offset := int(st.Class.Name.Idx) - 1
			addLexName(name, offset, true)
			b, _ := modScope.bindNameLexical(name, true, offset)
			b.inStash = true
		}
	}

	// Check var / lexical name collisions and bind all vars in deterministic order
	for _, name := range varOrder {
		offset := varNames[name]
		if _, exists := lexNames[name]; exists {
			c.throwSyntaxErrorf(offset, "Identifier '%s' has already been declared", name)
		}
		b, _ := modScope.bindName(name)
		b.inStash = true
	}

	// Verify every local export refers to a bound name in this module,
	// and classify re-exports of imported bindings into indirectExportEntries (ECMA-262 16.2.1.7.1).
	for _, ee := range rawLocalExports {
		if ee.localName != defaultExportBindingName {
			if _, isLex := lexNames[ee.localName]; !isLex {
				if _, isVar := varNames[ee.localName]; !isVar {
					c.throwSyntaxErrorf(ee.offset, "Export '%s' is not defined in module", ee.localName)
				}
			}
		}
		if ie, isImp := importByLocal[ee.localName]; isImp {
			mp.indirectExportEntries = append(mp.indirectExportEntries, exportEntry{
				exportName:    ee.exportName,
				moduleRequest: ie.moduleRequest,
				importName:    ie.importName,
				isNamespace:   ie.isNamespace,
				offset:        ee.offset,
			})
		} else {
			mp.localExportEntries = append(mp.localExportEntries, ee)
		}
	}

	// Phase 1 bytecode (PC 0..bodyStartPC-1): create and bind all hoisted function declarations
	for _, hf := range hoistedFuncs {
		fl := c.compileFunctionLiteral(hf.fn, false)
		if hf.lhsName != "" {
			fl.lhsName = hf.lhsName
		}
		fl.emitGetter(true)
		hf.binding.emitInitP()
	}
	c.emit(moduleHalt)
	mp.bodyStartPC = len(c.p.code)

	// Phase 2 bytecode (PC bodyStartPC..): execute module body statements
	for _, st := range in.Body {
		switch st := st.(type) {
		case *js_ast.ImportDeclaration:
			// Already linked in InitializeEnvironment
		case *js_ast.FunctionDeclaration:
			// Already hoisted in Phase 1
		case *js_ast.ExportDeclaration:
			if st.From != nil || st.All || len(st.NamedExports) > 0 {
				continue
			}
			if st.Declaration != nil {
				switch decl := st.Declaration.(type) {
				case *js_ast.FunctionDeclaration:
					// Already hoisted in Phase 1
				case *js_ast.VariableStatement:
					c.compileVariableStatement(decl)
				case *js_ast.LexicalDeclaration:
					c.compileLexicalDeclaration(decl)
				case *js_ast.ClassDeclaration:
					if decl.Class.Name != nil {
						c.compileClassDeclaration(decl)
					} else {
						cl := c.compileClassLiteral(decl.Class, false)
						cl.lhsName = "default"
						cl.emitGetter(true)
						defaultBinding.emitInitP()
					}
				}
			} else if st.Default && st.Expression != nil {
				c.emitNamedOrConst(c.compileExpression(st.Expression), "default")
				defaultBinding.emitInitP()
			}
		default:
			c.compileStatement(st, false)
		}
	}

	if mp.hasTLA {
		c.emit(loadUndef, ret)
	}

	// Ensure every binding in modScope is placed in stash
	for _, b := range modScope.bindings {
		b.inStash = true
	}

	stashSize, _ := modScope.finaliseVarAlloc(0)
	mp.envSize = stashSize
	mp.envNames = modScope.makeNamesMap()

	for i, b := range modScope.bindings {
		slot := uint32(i)
		if b.name == thisBindingName {
			mp.thisSlot = slot
		}
		if b.isVar {
			mp.varSlots = append(mp.varSlots, slot)
			mp.localIsVar[b.name] = true
		}
		mp.localSlotMap[b.name] = slot
	}

	c.stringCache = nil
	return mp
}

type moduleStatus uint8

const (
	moduleUnlinked moduleStatus = iota
	moduleLinking
	moduleLinked
	moduleEvaluating
	moduleEvaluatingAsync
	moduleEvaluated
)

type resolvedExport struct {
	module      *moduleInstance
	bindingName unistring.String // "*namespace*" for `export * as ns from "m"`
}

var ambiguousExport = &resolvedExport{}

type moduleInstance struct {
	r   *Runtime
	prg *ModuleProgram

	status           moduleStatus
	dfsIndex         int
	dfsAncestorIndex int
	evalError        error

	// Async module evaluation fields (ECMA-262 §16.2.1.5)
	asyncEvaluation    bool
	asyncEvalOrder     int
	topLevelCapability *promiseCapability
	asyncParentModules []*moduleInstance
	pendingAsyncDeps   int
	cycleRoot          *moduleInstance
	asyncRunner        *asyncRunner
	activeInTurn       bool

	resolvedDeps map[string]*moduleInstance
	env          *stash
	indirect     []*indirectBinding
	namespace    *Object
	meta         *Object
}

func (m *moduleInstance) getImportMeta() *Object {
	if m.meta != nil {
		return m.meta
	}
	meta := m.r.newBaseObject(nil, classObject).val
	if m.r.importMetaCustomizer != nil {
		m.r.importMetaCustomizer(m.prg.name, meta)
	}
	m.meta = meta
	return meta
}

// SetModuleResolver configures the host callback used to resolve imported module specifiers.
func (r *Runtime) SetModuleResolver(resolver ModuleResolver) {
	r.moduleResolver = resolver
	r.moduleResolverWithAttributes = nil
}

// SetModuleResolverWithAttributes configures a host callback that also receives
// import attributes (such as `with { type: "json" }`).
func (r *Runtime) SetModuleResolverWithAttributes(resolver ModuleResolverWithAttributes) {
	r.moduleResolver = nil
	r.moduleResolverWithAttributes = resolver
}

// SetImportMetaCustomizer sets an optional hook invoked when a module's `import.meta`
// object is created, allowing the host to define properties such as `url`.
func (r *Runtime) SetImportMetaCustomizer(fn ImportMetaCustomizer) {
	r.importMetaCustomizer = fn
}

// DeleteModule removes a compiled ModuleProgram's instance state from this Runtime,
// allowing long-lived runtimes to reclaim memory for modules that are no longer needed,
// or to discard a module stuck awaiting an externally abandoned Promise.
func (r *Runtime) DeleteModule(mp *ModuleProgram) {
	if r.moduleInstances != nil {
		delete(r.moduleInstances, mp)
	}
}

// RunModuleString parses, compiles, links, and evaluates an ECMAScript module,
// returning its Module Namespace exotic object.
// The ephemeral entry ModuleProgram is removed from the Runtime cache upon return;
// imported dependency instances remain cached until removed with DeleteModule.
func (r *Runtime) RunModuleString(name, src string) (*Object, error) {
	mp, err := CompileModule(name, src, r.parserOptions...)
	if err != nil {
		return nil, r.wrapCompilerError(err)
	}
	defer r.DeleteModule(mp)
	return r.RunModule(mp)
}

func (r *Runtime) trackInFlightAsyncModule(m *moduleInstance) {
	if r.inFlightAsyncModules == nil {
		r.inFlightAsyncModules = make(map[*moduleInstance]struct{})
	}
	r.inFlightAsyncModules[m] = struct{}{}
}

func (r *Runtime) untrackInFlightAsyncModule(m *moduleInstance) {
	if r.inFlightAsyncModules != nil {
		delete(r.inFlightAsyncModules, m)
	}
}

func (r *Runtime) clearActiveAsyncModules() {
	for mod := range r.inFlightAsyncModules {
		mod.activeInTurn = false
	}
}

func (r *Runtime) resetAbortedAsyncModules() {
	if len(r.inFlightAsyncModules) == 0 && len(r.moduleInstances) == 0 {
		return
	}
	// Collect modules whose evaluation was interrupted in this turn, or whose awaited
	// promise had already settled (meaning its resume job was discarded with jobQueue).
	// Unrelated healthy modules awaiting an external pending host Promise are preserved.
	aborted := make(map[*moduleInstance]struct{})
	var queue []*moduleInstance
	markAborted := func(mod *moduleInstance) {
		if _, exists := aborted[mod]; exists {
			return
		}
		aborted[mod] = struct{}{}
		queue = append(queue, mod)
	}

	for mod := range r.inFlightAsyncModules {
		if mod.status == moduleEvaluating || mod.activeInTurn ||
			(mod.asyncRunner != nil && mod.asyncRunner.awaitedPromise != nil && mod.asyncRunner.awaitedPromise.state != PromiseStatePending) {
			markAborted(mod)
		}
	}
	for _, mod := range r.moduleInstances {
		if mod.status == moduleEvaluating {
			markAborted(mod)
		}
	}

	// Propagate abort upward to any async parents waiting on an aborted dependency.
	for len(queue) > 0 {
		mod := queue[0]
		queue = queue[1:]
		for _, parent := range mod.asyncParentModules {
			if parent.status == moduleEvaluating || parent.status == moduleEvaluatingAsync {
				markAborted(parent)
			}
		}
	}

	for mod := range aborted {
		if mod.asyncRunner != nil {
			mod.asyncRunner.aborted = true
			mod.asyncRunner.awaitedPromise = nil
			mod.asyncRunner = nil
		}
		mod.status = moduleLinked
		mod.asyncEvaluation = false
		mod.activeInTurn = false
		mod.topLevelCapability = nil
		mod.asyncParentModules = nil
		mod.pendingAsyncDeps = 0
		mod.cycleRoot = nil
		r.untrackInFlightAsyncModule(mod)
	}
}

// RunModule links and evaluates a compiled ModuleProgram in this Runtime,
// draining microtasks and returning its Module Namespace exotic object.
// Returns ErrModulePending if a Top-Level Await module remains pending after
// draining synchronous microtasks.
func (r *Runtime) RunModule(mp *ModuleProgram) (ns *Object, err error) {
	defer func() {
		if x := recover(); x != nil {
			if ex := asUncatchableException(x); ex != nil {
				err = ex
				ns = nil
				if len(r.vm.callStack) == 0 {
					r.leaveAbrupt()
				}
			} else {
				panic(x)
			}
		}
	}()
	inst := r.getModuleInstance(mp)
	if err = r.linkModule(inst); err != nil {
		return nil, err
	}
	evalPromise, err := r.evaluateModuleAsync(inst)
	var prevHandled bool
	if evalPromise != nil {
		// Mark internal evaluation promise as handled so PromiseRejectionTracker
		// does not double-report an error that RunModule returns directly.
		p := evalPromise.self.(*Promise)
		prevHandled = p.handled
		p.handled = true
	}
	if len(r.vm.callStack) == 0 && !isUncatchableException(err) {
		if leaveErr := r.leaveSafe(); leaveErr != nil {
			if err == nil || isUncatchableException(leaveErr) {
				err = leaveErr
			}
		}
	}
	if isUncatchableException(err) {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if evalPromise != nil {
		p := evalPromise.self.(*Promise)
		switch p.state {
		case PromiseStateRejected:
			return nil, r.vm.exceptionFromValue(p.result)
		case PromiseStatePending:
			p.handled = prevHandled
			return nil, ErrModulePending
		}
	}
	return r.getModuleNamespace(inst)
}

func (r *Runtime) wireNamespacePromise(inst *moduleInstance, evalPromise *Object, cap *promiseCapability) {
	if evalPromise != nil {
		evalPromise.self.(*Promise).addReactions(
			&promiseReaction{
				typ: promiseReactionFulfill,
				handler: &jobCallback{callback: func(FunctionCall) Value {
					ns, nsErr := r.getModuleNamespace(inst)
					if nsErr != nil {
						cap.reject(r.errorToValue(nsErr))
					} else {
						cap.resolve(ns)
					}
					return _undefined
				}},
			},
			&promiseReaction{
				typ: promiseReactionReject,
				handler: &jobCallback{callback: func(call FunctionCall) Value {
					cap.reject(call.Argument(0))
					return _undefined
				}},
			},
		)
	} else {
		ns, nsErr := r.getModuleNamespace(inst)
		if nsErr != nil {
			cap.reject(r.errorToValue(nsErr))
		} else {
			cap.resolve(ns)
		}
	}
}

// RunModuleAsync links and evaluates a compiled ModuleProgram, returning a Promise
// that resolves via standard Promise resolution with the Module Namespace exotic
// object (note: per ECMAScript Promise semantics, a namespace exporting a callable
// `then` is treated as a thenable) or rejects with any evaluation error.
func (r *Runtime) RunModuleAsync(mp *ModuleProgram) (res *Promise, err error) {
	defer func() {
		if x := recover(); x != nil {
			if ex := asUncatchableException(x); ex != nil {
				err = ex
				res = nil
				if len(r.vm.callStack) == 0 {
					r.leaveAbrupt()
				}
			} else {
				panic(x)
			}
		}
	}()
	inst := r.getModuleInstance(mp)
	if err = r.linkModule(inst); err != nil {
		return nil, err
	}
	cap := r.newPromiseCapability(r.getPromise())
	evalPromise, evalErr := r.evaluateModuleAsync(inst)
	if evalErr != nil {
		if isUncatchableException(evalErr) {
			return nil, evalErr
		}
		cap.reject(r.errorToValue(evalErr))
	} else {
		r.wireNamespacePromise(inst, evalPromise, cap)
	}
	if len(r.vm.callStack) == 0 {
		if leaveErr := r.leaveSafe(); leaveErr != nil {
			return nil, leaveErr
		}
	}
	return cap.promise.self.(*Promise), nil
}

func (r *Runtime) leaveSafe() (err error) {
	defer func() {
		if x := recover(); x != nil {
			if ex := asUncatchableException(x); ex != nil {
				err = ex
				r.leaveAbrupt()
			} else {
				panic(x)
			}
		}
	}()
	r.leave()
	return nil
}

// GetModuleNamespace returns the Module Namespace exotic object for a module,
// linking the module first if it has not yet been linked.
// Note: reading or calling Export() on an unevaluated module's namespace triggers
// ReferenceError (TDZ) for uninitialized lexical exports.
func (r *Runtime) GetModuleNamespace(mp *ModuleProgram) (*Object, error) {
	inst := r.getModuleInstance(mp)
	if inst.status == moduleUnlinked {
		if err := r.linkModule(inst); err != nil {
			return nil, err
		}
	}
	return r.getModuleNamespace(inst)
}

func (r *Runtime) getModuleInstance(mp *ModuleProgram) *moduleInstance {
	if mp == nil {
		panic("goja: ModuleProgram is nil")
	}
	if r.moduleInstances == nil {
		r.moduleInstances = make(map[*ModuleProgram]*moduleInstance)
	}
	if inst, ok := r.moduleInstances[mp]; ok {
		return inst
	}
	inst := &moduleInstance{
		r:      r,
		prg:    mp,
		status: moduleUnlinked,
	}
	r.moduleInstances[mp] = inst
	return inst
}

func (r *Runtime) resolveModuleByName(referrerName string, req moduleRequest, isDynamic bool) (*moduleInstance, error) {
	var mp *ModuleProgram
	var err error
	if r.moduleResolverWithAttributes != nil {
		var attrsCopy map[string]string
		if len(req.attributes) > 0 {
			attrsCopy = make(map[string]string, len(req.attributes))
			for k, v := range req.attributes {
				attrsCopy[k] = v
			}
		}
		if ex := r.vm.try(func() {
			mp, err = r.moduleResolverWithAttributes(referrerName, req.specifier, attrsCopy)
		}); ex != nil {
			return nil, ex
		}
	} else if r.moduleResolver != nil {
		if len(req.attributes) > 0 {
			if isDynamic {
				return nil, &Exception{val: r.NewTypeError("Import attributes are not supported by the configured module resolver")}
			}
			return nil, &Exception{val: r.newSyntaxError("Import attributes are not supported by the configured module resolver")}
		}
		if ex := r.vm.try(func() {
			mp, err = r.moduleResolver(referrerName, req.specifier)
		}); ex != nil {
			return nil, ex
		}
	} else {
		return nil, &Exception{val: r.newSyntaxError(fmt.Sprintf("No module resolver configured to resolve '%s'", req.specifier))}
	}
	if err != nil {
		return nil, r.wrapCompilerError(err)
	}
	if mp == nil {
		return nil, &Exception{val: r.newSyntaxError(fmt.Sprintf("Module '%s' not found", req.specifier))}
	}
	if req.attributes["type"] == "json" && !mp.isJSON {
		return nil, &Exception{val: r.NewTypeError("Expected a JSON module for import attribute type \"json\"")}
	}
	return r.getModuleInstance(mp), nil
}

func (r *Runtime) resolveImportedModule(referrer *moduleInstance, req moduleRequest) (*moduleInstance, error) {
	if referrer.resolvedDeps != nil {
		if cached, ok := referrer.resolvedDeps[req.key]; ok {
			return cached, nil
		}
	}
	inst, err := r.resolveModuleByName(referrer.prg.name, req, false)
	if err != nil {
		return nil, err
	}
	if referrer.resolvedDeps == nil {
		referrer.resolvedDeps = make(map[string]*moduleInstance)
	}
	referrer.resolvedDeps[req.key] = inst
	return inst, nil
}

// linkModule implements ECMA-262 16.2.1.5.2 Link()
func (r *Runtime) linkModule(m *moduleInstance) error {
	if m.status == moduleLinked || m.status == moduleEvaluating || m.status == moduleEvaluatingAsync || m.status == moduleEvaluated {
		return nil
	}
	var stack []*moduleInstance
	succeeded := false
	defer func() {
		if !succeeded {
			for _, mod := range stack {
				if mod.status == moduleLinking {
					mod.status = moduleUnlinked
					mod.env = nil
					mod.resolvedDeps = nil
					mod.namespace = nil
				}
			}
			if m.status == moduleLinking {
				m.status = moduleUnlinked
				m.env = nil
				m.resolvedDeps = nil
				m.namespace = nil
			}
		}
	}()
	if _, err := r.innerModuleLinking(m, &stack, 0); err != nil {
		return err
	}
	succeeded = true
	return nil
}

func (r *Runtime) innerModuleLinking(m *moduleInstance, stack *[]*moduleInstance, index int) (int, error) {
	if m.status == moduleLinking || m.status == moduleLinked || m.status == moduleEvaluating || m.status == moduleEvaluatingAsync || m.status == moduleEvaluated {
		return index, nil
	}
	if len(*stack) >= maxModuleLinkDepth {
		return index, &Exception{val: r.newErrorf(r.getRangeError(), "Maximum module linking depth (%d) exceeded (ensure ModuleResolver caches cyclic modules)", maxModuleLinkDepth)}
	}
	m.status = moduleLinking
	m.dfsIndex = index
	m.dfsAncestorIndex = index
	index++
	*stack = append(*stack, m)

	for _, req := range m.prg.requestedModules {
		required, err := r.resolveImportedModule(m, req)
		if err != nil {
			return index, err
		}
		index, err = r.innerModuleLinking(required, stack, index)
		if err != nil {
			return index, err
		}
		if required.status == moduleLinking {
			if required.dfsAncestorIndex < m.dfsAncestorIndex {
				m.dfsAncestorIndex = required.dfsAncestorIndex
			}
		}
	}

	if err := r.initializeModuleEnvironment(m); err != nil {
		return index, err
	}

	if m.dfsAncestorIndex == m.dfsIndex {
		for {
			n := len(*stack) - 1
			required := (*stack)[n]
			*stack = (*stack)[:n]
			required.status = moduleLinked
			if required == m {
				break
			}
		}
	}

	return index, nil
}

func (r *Runtime) initializeModuleEnvironment(m *moduleInstance) error {
	if m.prg.isJSON {
		r.prepareModuleEnv(m)
		return nil
	}

	// Step 1: Verify all indirectExportEntries resolve unambiguously
	for _, ee := range m.prg.indirectExportEntries {
		res, err := m.resolveExport(ee.exportName, nil)
		if err != nil {
			return err
		}
		if res == nil {
			return r.wrapCompilerError(&CompilerSyntaxError{
				CompilerError: CompilerError{
					File:    m.prg.prg.src,
					Offset:  ee.offset,
					Message: fmt.Sprintf("The requested module '%s' does not provide an export named '%s'", ee.moduleRequest.specifier, ee.importName),
				},
			})
		}
		if res == ambiguousExport {
			return r.wrapCompilerError(&CompilerSyntaxError{
				CompilerError: CompilerError{
					File:    m.prg.prg.src,
					Offset:  ee.offset,
					Message: fmt.Sprintf("Ambiguous export '%s' from module '%s'", ee.importName, ee.moduleRequest.specifier),
				},
			})
		}
	}

	// Step 2: Create (or reuse pre-allocated cyclic) Module Environment Record (stash)
	env := r.prepareModuleEnv(m)

	// Step 3: Bind imports
	for _, ie := range m.prg.importEntries {
		importedMod, err := r.resolveImportedModule(m, ie.moduleRequest)
		if err != nil {
			return err
		}
		localSlot := m.prg.localSlotMap[ie.localName]
		if ie.isNamespace {
			ns, err := r.getModuleNamespace(importedMod)
			if err != nil {
				return err
			}
			env.values[localSlot] = ns
		} else {
			res, err := importedMod.resolveExport(ie.importName, nil)
			if err != nil {
				return err
			}
			if res == nil {
				return r.wrapCompilerError(&CompilerSyntaxError{
					CompilerError: CompilerError{
						File:    m.prg.prg.src,
						Offset:  ie.offset,
						Message: fmt.Sprintf("The requested module '%s' does not provide an export named '%s'", ie.moduleRequest.specifier, ie.importName),
					},
				})
			}
			if res == ambiguousExport {
				return r.wrapCompilerError(&CompilerSyntaxError{
					CompilerError: CompilerError{
						File:    m.prg.prg.src,
						Offset:  ie.offset,
						Message: fmt.Sprintf("Ambiguous export '%s' from module '%s'", ie.importName, ie.moduleRequest.specifier),
					},
				})
			}
			if m.indirect == nil {
				m.indirect = make([]*indirectBinding, len(env.values))
			}
			if res.bindingName == "*namespace*" {
				ns, err := r.getModuleNamespace(res.module)
				if err != nil {
					return err
				}
				nsStash := &stash{values: []Value{ns}}
				m.indirect[localSlot] = &indirectBinding{stash: nsStash, idx: 0}
			} else {
				res.module.ensureEnvAllocated()
				targetSlot := res.module.prg.localSlotMap[res.bindingName]
				m.indirect[localSlot] = &indirectBinding{
					stash: res.module.env,
					idx:   targetSlot,
					isVar: res.module.prg.localIsVar[res.bindingName],
				}
			}
		}
	}

	// Step 4: Initialize hoisted top-level function declarations (PC 0 .. moduleHalt)
	if m.prg.bodyStartPC > 1 {
		if err := r.runModuleCode(m, 0); err != nil {
			return err
		}
	}

	return nil
}

func (m *moduleInstance) ensureEnvAllocated() {
	if m.env == nil {
		env := &stash{
			values: make([]Value, m.prg.envSize),
			names:  m.prg.envNames,
			module: m,
			outer:  &m.r.global.stash,
		}
		if !m.prg.isJSON {
			env.values[m.prg.thisSlot] = _undefined
			for _, slot := range m.prg.varSlots {
				env.values[slot] = _undefined
			}
		}
		m.env = env
	}
}

func (r *Runtime) prepareModuleEnv(m *moduleInstance) *stash {
	m.ensureEnvAllocated()
	return m.env
}

type resolvePair struct {
	mod  *moduleInstance
	name unistring.String
}

// resolveExport implements ECMA-262 16.2.1.6.3 ResolveExport(exportName, resolveSet).
func (m *moduleInstance) resolveExport(exportName unistring.String, resolveSet map[resolvePair]struct{}) (*resolvedExport, error) {
	if resolveSet == nil {
		resolveSet = make(map[resolvePair]struct{})
	}
	key := resolvePair{mod: m, name: exportName}
	if _, seen := resolveSet[key]; seen {
		return nil, nil
	}
	resolveSet[key] = struct{}{}

	for _, e := range m.prg.localExportEntries {
		if e.exportName == exportName {
			return &resolvedExport{module: m, bindingName: e.localName}, nil
		}
	}

	for _, e := range m.prg.indirectExportEntries {
		if e.exportName == exportName {
			imported, err := m.r.resolveImportedModule(m, e.moduleRequest)
			if err != nil {
				return nil, err
			}
			if e.isNamespace {
				return &resolvedExport{module: imported, bindingName: "*namespace*"}, nil
			}
			return imported.resolveExport(e.importName, resolveSet)
		}
	}

	if exportName == "default" {
		return nil, nil
	}

	var starResolution *resolvedExport
	for _, e := range m.prg.starExportEntries {
		imported, err := m.r.resolveImportedModule(m, e.moduleRequest)
		if err != nil {
			return nil, err
		}
		res, err := imported.resolveExport(exportName, resolveSet)
		if err != nil {
			return nil, err
		}
		if res == ambiguousExport {
			return ambiguousExport, nil
		}
		if res != nil {
			if starResolution == nil {
				starResolution = res
			} else if res.module != starResolution.module || res.bindingName != starResolution.bindingName {
				return ambiguousExport, nil
			}
		}
	}
	return starResolution, nil
}

// getExportedNames implements ECMA-262 16.2.1.6.2 GetExportedNames(exportStarSet)
func (m *moduleInstance) getExportedNames(exportStarSet map[*moduleInstance]bool) ([]unistring.String, error) {
	if exportStarSet == nil {
		exportStarSet = make(map[*moduleInstance]bool)
	}
	if exportStarSet[m] {
		return nil, nil
	}
	exportStarSet[m] = true

	seen := make(map[unistring.String]struct{})
	var names []unistring.String
	add := func(n unistring.String) {
		if _, ok := seen[n]; !ok {
			seen[n] = struct{}{}
			names = append(names, n)
		}
	}

	for _, e := range m.prg.localExportEntries {
		add(e.exportName)
	}
	for _, e := range m.prg.indirectExportEntries {
		add(e.exportName)
	}
	for _, e := range m.prg.starExportEntries {
		requested, err := m.r.resolveImportedModule(m, e.moduleRequest)
		if err != nil {
			return nil, err
		}
		starNames, err := requested.getExportedNames(exportStarSet)
		if err != nil {
			return nil, err
		}
		for _, n := range starNames {
			if n != "default" {
				add(n)
			}
		}
	}
	return names, nil
}

func (r *Runtime) errorToValue(err error) Value {
	if err == nil {
		return _undefined
	}
	if ex, ok := err.(*Exception); ok {
		return ex.val
	}
	if _, ok := err.(*CompilerSyntaxError); ok {
		return r.newSyntaxError(err.Error())
	}
	return r.NewGoError(err)
}

// evaluateModuleAsync implements ECMA-262 §16.2.1.5.3 Evaluate() supporting both
// synchronous modules and async Top-Level Await module graphs.
// For synchronous modules that finish immediately, returns (nil, err).
// For modules participating in async evaluation, returns (topLevelPromise, nil).
func (r *Runtime) evaluateModuleAsync(m *moduleInstance) (evalPromise *Object, retErr error) {
	if m.status == moduleEvaluatingAsync || m.status == moduleEvaluated {
		if m.cycleRoot != nil {
			m = m.cycleRoot
		}
	}
	if m.topLevelCapability != nil {
		return m.topLevelCapability.promise, nil
	}
	if m.status == moduleEvaluatingAsync {
		// Module is already asynchronously evaluating (started as a dependency);
		// attach a topLevelCapability so callers (e.g. dynamic import()) await its completion.
		m.topLevelCapability = r.newPromiseCapability(r.getPromise())
		return m.topLevelCapability.promise, nil
	}
	if m.status == moduleEvaluated {
		return nil, m.evalError
	}
	if m.status == moduleEvaluating {
		return nil, fmt.Errorf("module '%s' is already evaluating", m.prg.name)
	}
	if m.status != moduleLinked {
		return nil, fmt.Errorf("module '%s' is not linked", m.prg.name)
	}

	var stack []*moduleInstance
	succeeded := false
	defer func() {
		if !succeeded {
			_, recordErr := retErr.(*Exception)
			for _, mod := range stack {
				if mod.status == moduleEvaluating {
					mod.asyncEvaluation = false
					mod.activeInTurn = false
					r.untrackInFlightAsyncModule(mod)
					if recordErr {
						mod.status = moduleEvaluated
						mod.evalError = retErr
					} else {
						mod.status = moduleLinked
					}
				}
			}
			if m.status == moduleEvaluating {
				m.asyncEvaluation = false
				m.activeInTurn = false
				r.untrackInFlightAsyncModule(m)
				if recordErr {
					m.status = moduleEvaluated
					m.evalError = retErr
				} else {
					m.status = moduleLinked
				}
			}
		}
	}()

	if _, err := r.innerModuleEvaluation(m, &stack, 0); err != nil {
		retErr = err
		return nil, retErr
	}
	succeeded = true

	if m.asyncEvaluation {
		if m.topLevelCapability == nil {
			m.topLevelCapability = r.newPromiseCapability(r.getPromise())
		}
		return m.topLevelCapability.promise, nil
	}
	return nil, m.evalError
}

func (r *Runtime) innerModuleEvaluation(m *moduleInstance, stack *[]*moduleInstance, index int) (int, error) {
	if m.status == moduleEvaluated {
		if m.evalError != nil {
			return index, m.evalError
		}
		return index, nil
	}
	if m.status == moduleEvaluating || m.status == moduleEvaluatingAsync {
		return index, nil
	}
	if m.status != moduleLinked || m.env == nil {
		return index, fmt.Errorf("module '%s' is not linked", m.prg.name)
	}

	m.status = moduleEvaluating
	m.dfsIndex = index
	m.dfsAncestorIndex = index
	m.pendingAsyncDeps = 0
	index++
	*stack = append(*stack, m)

	for _, req := range m.prg.requestedModules {
		required, err := r.resolveImportedModule(m, req)
		if err != nil {
			return index, err
		}
		index, err = r.innerModuleEvaluation(required, stack, index)
		if err != nil {
			return index, err
		}
		if required.status == moduleEvaluating {
			if required.dfsAncestorIndex < m.dfsAncestorIndex {
				m.dfsAncestorIndex = required.dfsAncestorIndex
			}
		} else {
			if required.cycleRoot != nil {
				required = required.cycleRoot
			}
			if required.status == moduleEvaluated && required.evalError != nil {
				return index, required.evalError
			}
		}
		if required.asyncEvaluation {
			m.pendingAsyncDeps++
			required.asyncParentModules = append(required.asyncParentModules, m)
		}
	}

	if m.pendingAsyncDeps > 0 || m.prg.hasTLA {
		m.asyncEvaluation = true
		m.asyncEvalOrder = r.nextAsyncEvalOrder
		r.nextAsyncEvalOrder++
		if m.pendingAsyncDeps == 0 {
			r.executeAsyncModule(m)
		}
	} else {
		if err := r.executeSyncModule(m); err != nil {
			return index, err
		}
	}

	if m.dfsAncestorIndex == m.dfsIndex {
		for {
			n := len(*stack) - 1
			required := (*stack)[n]
			*stack = (*stack)[:n]
			if !required.asyncEvaluation {
				required.status = moduleEvaluated
				r.untrackInFlightAsyncModule(required)
			} else {
				required.status = moduleEvaluatingAsync
				required.activeInTurn = true
				r.trackInFlightAsyncModule(required)
			}
			required.cycleRoot = m
			if required == m {
				break
			}
		}
	}

	return index, nil
}

func (r *Runtime) executeSyncModule(m *moduleInstance) error {
	if m.prg.isJSON {
		var val Value
		ex := r.vm.try(func() {
			val = r.builtinJSON_parse(FunctionCall{
				Arguments: []Value{newStringValue(m.prg.jsonSrc)},
			})
		})
		if ex != nil {
			return ex
		}
		m.env.values[0] = val
		return nil
	}
	return r.runModuleCode(m, m.prg.bodyStartPC)
}

// executeAsyncModule implements ECMA-262 §16.2.1.5.3.2 ExecuteAsyncModule(module)
func (r *Runtime) executeAsyncModule(m *moduleInstance) {
	cap := r.newPromiseCapability(r.getPromise())
	cap.promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(FunctionCall) Value {
				r.asyncModuleExecutionFulfilled(m)
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				r.asyncModuleExecutionRejected(m, r.vm.exceptionFromValue(call.Argument(0)))
				return _undefined
			}},
		},
	)
	ar := &asyncRunner{}
	m.asyncRunner = ar
	m.activeInTurn = true
	r.trackInFlightAsyncModule(m)
	ar.startModule(r, m, cap)
}

// gatherAvailableAncestors implements ECMA-262 §16.2.1.5.3.3 GatherAvailableAncestors(module, execList)
func gatherAvailableAncestors(m *moduleInstance, execList *[]*moduleInstance, inList map[*moduleInstance]struct{}) {
	for _, parent := range m.asyncParentModules {
		if _, exists := inList[parent]; exists {
			continue
		}
		if parent.status != moduleEvaluatingAsync {
			continue
		}
		if parent.cycleRoot != nil && parent.cycleRoot.evalError != nil {
			continue
		}
		if parent.pendingAsyncDeps <= 0 {
			continue
		}
		parent.pendingAsyncDeps--
		if parent.pendingAsyncDeps == 0 {
			inList[parent] = struct{}{}
			*execList = append(*execList, parent)
			if !parent.prg.hasTLA {
				gatherAvailableAncestors(parent, execList, inList)
			}
		}
	}
}

// asyncModuleExecutionFulfilled implements ECMA-262 §16.2.1.5.3.4 AsyncModuleExecutionFulfilled(module)
func (r *Runtime) asyncModuleExecutionFulfilled(m *moduleInstance) {
	if m.status == moduleEvaluated {
		return
	}
	m.asyncEvaluation = false
	m.activeInTurn = false
	m.asyncRunner = nil
	m.status = moduleEvaluated
	r.untrackInFlightAsyncModule(m)
	if m.topLevelCapability != nil {
		m.topLevelCapability.resolve(_undefined)
	}

	var execList []*moduleInstance
	inList := make(map[*moduleInstance]struct{})
	gatherAvailableAncestors(m, &execList, inList)

	sort.Slice(execList, func(i, j int) bool {
		return execList[i].asyncEvalOrder < execList[j].asyncEvalOrder
	})

	for _, anc := range execList {
		if anc.status == moduleEvaluated {
			continue
		}
		if anc.prg.hasTLA {
			r.executeAsyncModule(anc)
		} else {
			err := r.executeSyncModule(anc)
			if err != nil {
				if isUncatchableException(err) {
					panic(err)
				}
				r.asyncModuleExecutionRejected(anc, err)
			} else {
				anc.asyncEvaluation = false
				anc.activeInTurn = false
				anc.status = moduleEvaluated
				r.untrackInFlightAsyncModule(anc)
				if anc.topLevelCapability != nil {
					anc.topLevelCapability.resolve(_undefined)
				}
			}
		}
	}
}

// asyncModuleExecutionRejected implements ECMA-262 §16.2.1.5.3.5 AsyncModuleExecutionRejected(module, error)
func (r *Runtime) asyncModuleExecutionRejected(m *moduleInstance, err error) {
	if m.status == moduleEvaluated {
		return
	}
	m.evalError = err
	m.status = moduleEvaluated
	m.asyncEvaluation = false
	m.activeInTurn = false
	m.asyncRunner = nil
	r.untrackInFlightAsyncModule(m)

	if m.topLevelCapability != nil {
		m.topLevelCapability.reject(r.errorToValue(err))
	}
	for _, parent := range m.asyncParentModules {
		if parent.status != moduleEvaluatingAsync {
			continue
		}
		r.asyncModuleExecutionRejected(parent, err)
	}
}

// evalDynamicImport implements ECMA-262 §13.3.10.1 EvaluateImportCall(specifier, options)
func (r *Runtime) evalDynamicImport(referrerMod *moduleInstance, referrerName string, specVal, optsVal Value) *Object {
	cap := r.newPromiseCapability(r.getPromise())

	var spec string
	var attrs map[string]string

	ex := r.vm.try(func() {
		spec = specVal.toString().String()
		if optsVal != nil && optsVal != _undefined {
			optsObj, ok := optsVal.(*Object)
			if !ok {
				panic(r.NewTypeError("The second argument to import() must be an object"))
			}
			withVal := optsObj.self.getStr("with", optsObj)
			if withVal != nil && withVal != _undefined {
				withObj, ok := withVal.(*Object)
				if !ok {
					panic(r.NewTypeError("The 'with' option of import() must be an object"))
				}
				type rawAttr struct {
					key string
					val Value
				}
				keys := withObj.self.stringKeys(true, nil)
				rawAttrs := make([]rawAttr, 0, len(keys))
				for _, kv := range keys {
					k := kv.string()
					prop := withObj.self.getOwnPropStr(k)
					if prop == nil {
						continue
					}
					enumerable := true
					if vp, ok := prop.(*valueProperty); ok {
						enumerable = vp.enumerable
					}
					if !enumerable {
						continue
					}
					rawAttrs = append(rawAttrs, rawAttr{
						key: k.String(),
						val: withObj.self.getStr(k, withObj),
					})
				}
				for _, entry := range rawAttrs {
					sVal, ok := entry.val.(String)
					if !ok {
						panic(r.NewTypeError("Import attribute value must be a string"))
					}
					if attrs == nil {
						attrs = make(map[string]string, len(rawAttrs))
					}
					attrs[entry.key] = sVal.String()
				}
			}
		}
	})
	if ex != nil {
		cap.reject(ex.val)
		return cap.promise
	}

	var asyncCtx interface{}
	hasAsyncCtx := false
	if tracker := r.asyncContextTracker; tracker != nil {
		asyncCtx = tracker.Grab()
		hasAsyncCtx = true
	}

	req := makeModuleRequest(spec, attrs)
	r.enqueuePromiseJob(func() {
		if hasAsyncCtx {
			if tracker := r.asyncContextTracker; tracker != nil {
				tracker.Resumed(asyncCtx)
				defer tracker.Exited()
			}
		}
		var inst *moduleInstance
		var evalPromise *Object
		var err error
		jobEx := r.vm.try(func() {
			if referrerMod != nil && referrerMod.resolvedDeps != nil {
				if cached, ok := referrerMod.resolvedDeps[req.key]; ok {
					inst = cached
				}
			}
			if inst == nil {
				inst, err = r.resolveModuleByName(referrerName, req, true)
				if err != nil {
					return
				}
				if referrerMod != nil {
					if referrerMod.resolvedDeps == nil {
						referrerMod.resolvedDeps = make(map[string]*moduleInstance)
					}
					referrerMod.resolvedDeps[req.key] = inst
				}
			}
			if err = r.linkModule(inst); err != nil {
				return
			}
			evalPromise, err = r.evaluateModuleAsync(inst)
		})
		if jobEx != nil {
			cap.reject(jobEx.val)
			return
		}
		if err != nil {
			if isUncatchableException(err) {
				panic(err)
			}
			cap.reject(r.errorToValue(err))
			return
		}
		r.wireNamespacePromise(inst, evalPromise, cap)
	})

	return cap.promise
}

func (r *Runtime) runModuleCode(m *moduleInstance, startPC int) (err error) {
	vm := r.vm
	recursive := len(vm.callStack) > 0
	savedStash := vm.stash
	defer func() {
		if recursive {
			vm.sp -= 2
			vm.popCtx()
		} else {
			vm.stash = savedStash
			vm.callStack = vm.callStack[:len(vm.callStack)-1]
		}
		if x := recover(); x != nil {
			if ex := asUncatchableException(x); ex != nil {
				err = ex
				if len(vm.callStack) == 0 {
					r.leaveAbrupt()
				}
			} else {
				panic(x)
			}
		}
	}()
	if recursive {
		vm.pushCtx()
		vm.stash = m.env
		vm.privEnv = nil
		vm.newTarget = nil
		vm.args = 0
		sp := vm.sp
		vm.stack.expand(sp + 1)
		vm.stack[sp] = _undefined // 'callee'
		vm.stack[sp+1] = _undefined
		vm.sb = sp + 1
		vm.sp = sp + 2
	} else {
		vm.callStack = append(vm.callStack, context{})
		vm.stash = m.env
	}
	vm.prg = m.prg.prg
	vm.pc = startPC
	vm.result = _undefined
	ex := vm.runTry()
	if ex != nil {
		err = ex
	}
	if recursive {
		vm.clearStack()
	} else {
		vm.prg = nil
		vm.sb = -1
	}
	return err
}

func compareUTF16(a, b unistring.String) int {
	sa := stringValueFromRaw(a)
	sb := stringValueFromRaw(b)
	return sa.CompareTo(sb)
}

func (r *Runtime) getModuleNamespace(m *moduleInstance) (*Object, error) {
	if m.namespace != nil {
		return m.namespace, nil
	}
	exportedNames, err := m.getExportedNames(nil)
	if err != nil {
		return nil, err
	}
	var unambiguous []unistring.String
	resolved := make(map[unistring.String]*resolvedExport)
	for _, name := range exportedNames {
		res, err := m.resolveExport(name, nil)
		if err != nil {
			return nil, err
		}
		if res != nil && res != ambiguousExport {
			unambiguous = append(unambiguous, name)
			resolved[name] = res
		}
	}
	sort.Slice(unambiguous, func(i, j int) bool {
		return compareUTF16(unambiguous[i], unambiguous[j]) < 0
	})
	m.namespace = r.newModuleNamespaceObject(m, unambiguous, resolved)
	for _, res := range resolved {
		if res.bindingName == "*namespace*" && res.module != m {
			if _, err := r.getModuleNamespace(res.module); err != nil {
				m.namespace = nil
				return nil, err
			}
		}
	}
	return m.namespace, nil
}
