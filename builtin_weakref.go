package goja

import (
	"runtime"
	"sync"
	"weak"
)

// FinalizationErrorHandler is called when a FinalizationRegistry cleanup callback
// throws an uncaught ECMAScript exception. If no handler is configured, uncaught
// exceptions from cleanup callbacks are discarded.
// Note: FinalizationRegistry cleanup callbacks are drained synchronously when
// top-level execution leaves the Runtime.
type FinalizationErrorHandler func(err *Exception)

// SetFinalizationErrorHandler registers a handler for uncaught exceptions thrown
// by FinalizationRegistry cleanup callbacks. Setting it to nil disables reporting.
// This method (as Runtime in general) is not goroutine-safe.
func (r *Runtime) SetFinalizationErrorHandler(handler FinalizationErrorHandler) {
	r.finalizationErrorHandler = handler
}

func (r *Runtime) canBeHeldWeakly(v Value) bool {
	switch v := v.(type) {
	case *Object:
		return true
	case *Symbol:
		return !r.isRegisteredSymbol(v)
	}
	return false
}

type weakRefObject struct {
	baseObject
	objPtr    weak.Pointer[Object]
	symPtr    weak.Pointer[Symbol]
	keptEpoch uint64
	isSym     bool
}

func (w *weakRefObject) keepTarget(v Value) {
	r := w.val.runtime
	epoch := r.keptAliveEpoch + 1
	if w.keptEpoch != epoch {
		w.keptEpoch = epoch
		r.keptAlive = append(r.keptAlive, v)
	}
}

func (w *weakRefObject) deref() Value {
	if w.isSym {
		if sym := w.symPtr.Value(); sym != nil {
			w.keepTarget(sym)
			return sym
		}
		return _undefined
	}
	if obj := w.objPtr.Value(); obj != nil {
		w.keepTarget(obj)
		return obj
	}
	return _undefined
}

func (r *Runtime) builtin_newWeakRef(args []Value, newTarget *Object) *Object {
	if newTarget == nil {
		panic(r.needNew("WeakRef"))
	}
	var target Value = _undefined
	if len(args) > 0 {
		target = args[0]
	}
	if !r.canBeHeldWeakly(target) {
		panic(r.NewTypeError("Invalid value used as weak ref target"))
	}

	proto := r.getPrototypeFromCtor(newTarget, r.global.WeakRef, r.global.WeakRefPrototype)
	o := &Object{runtime: r}
	wr := &weakRefObject{}
	wr.class = classObject
	wr.val = o
	wr.extensible = true
	o.self = wr
	wr.prototype = proto
	wr.init()

	switch t := target.(type) {
	case *Object:
		wr.objPtr = weak.Make(t)
	case *Symbol:
		wr.symPtr = weak.Make(t)
		wr.isSym = true
	}
	wr.keepTarget(target)
	return o
}

func (r *Runtime) weakRefProto_deref(call FunctionCall) Value {
	thisObj := r.toObject(call.This)
	wr, ok := thisObj.self.(*weakRefObject)
	if !ok {
		panic(r.NewTypeError("Method WeakRef.prototype.deref called on incompatible receiver %s", r.objectproto_toString(FunctionCall{This: call.This})))
	}
	return wr.deref()
}

func (r *Runtime) createWeakRefProto(val *Object) objectImpl {
	o := newBaseObjectObj(val, r.global.ObjectPrototype, classObject)
	o._putProp("constructor", r.getWeakRef(), true, false, true)
	o._putProp("deref", r.newNativeFunc(r.weakRefProto_deref, "deref", 0), true, false, true)
	o._putSym(SymToStringTag, valueProp(asciiString("WeakRef"), false, false, true))
	return o
}

func (r *Runtime) getWeakRefPrototype() *Object {
	ret := r.global.WeakRefPrototype
	if ret == nil {
		ret = &Object{runtime: r}
		r.global.WeakRefPrototype = ret
		ret.self = r.createWeakRefProto(ret)
	}
	return ret
}

func (r *Runtime) getWeakRef() *Object {
	ret := r.global.WeakRef
	if ret == nil {
		ret = &Object{runtime: r}
		r.global.WeakRef = ret
		proto := r.getWeakRefPrototype()
		r.newNativeConstructOnly(ret, r.builtin_newWeakRef, proto, "WeakRef", 1)
	}
	return ret
}

// FinalizationRegistry (ECMA-262 §26.2)

type finRegCleanupArg struct {
	state weak.Pointer[finalizationRegistryState]
	id    uint64
}

func finRegOnCollect(arg finRegCleanupArg) {
	s := arg.state.Value()
	if s == nil {
		return
	}
	s.mu.Lock()
	// Keep the cell in s.cells until drain so unregister() remains effective
	// between GC collection and callback invocation (ECMA-262 §26.2.3.3).
	if c, exists := s.cells[arg.id]; exists && !c.collected {
		c.collected = true
		s.pendingIDs = append(s.pendingIDs, arg.id)
	}
	s.mu.Unlock()
}

type finRegCell struct {
	heldValue  Value
	tokenObj   weak.Pointer[Object]
	tokenSym   weak.Pointer[Symbol]
	hasToken   bool
	tokenIsSym bool
	hasCleanup bool
	collected  bool
	cleanup    runtime.Cleanup
}

type finalizationRegistryState struct {
	mu         sync.Mutex
	nextID     uint64
	cells      map[uint64]*finRegCell
	objTokens  map[weak.Pointer[Object]]map[uint64]struct{}
	symTokens  map[weak.Pointer[Symbol]]map[uint64]struct{}
	pendingIDs []uint64
}

func (s *finalizationRegistryState) removeTokenIndexLocked(id uint64, c *finRegCell) {
	if !c.hasToken {
		return
	}
	if c.tokenIsSym {
		if set, ok := s.symTokens[c.tokenSym]; ok {
			delete(set, id)
			if len(set) == 0 {
				delete(s.symTokens, c.tokenSym)
			}
		}
	} else {
		if set, ok := s.objTokens[c.tokenObj]; ok {
			delete(set, id)
			if len(set) == 0 {
				delete(s.objTokens, c.tokenObj)
			}
		}
	}
}

type finalizationRegistryObject struct {
	baseObject
	callback func(FunctionCall) Value
	state    *finalizationRegistryState
}

func (r *Runtime) builtin_newFinalizationRegistry(args []Value, newTarget *Object) *Object {
	if newTarget == nil {
		panic(r.needNew("FinalizationRegistry"))
	}
	var cbArg Value = _undefined
	if len(args) > 0 {
		cbArg = args[0]
	}
	var cb func(FunctionCall) Value
	if cbObj, ok := cbArg.(*Object); ok {
		cb, _ = cbObj.self.assertCallable()
	}
	if cb == nil {
		panic(r.NewTypeError("FinalizationRegistry cleanup callback must be a function"))
	}

	proto := r.getPrototypeFromCtor(newTarget, r.global.FinalizationRegistry, r.global.FinalizationRegistryPrototype)
	o := &Object{runtime: r}
	fr := &finalizationRegistryObject{
		callback: cb,
		state: &finalizationRegistryState{
			cells: make(map[uint64]*finRegCell),
		},
	}
	fr.class = classObject
	fr.val = o
	fr.extensible = true
	o.self = fr
	fr.prototype = proto
	fr.init()

	r.finalizationRegistries = append(r.finalizationRegistries, weak.Make(fr))
	return o
}

func (r *Runtime) finalizationRegistryProto_register(call FunctionCall) Value {
	thisObj := r.toObject(call.This)
	fr, ok := thisObj.self.(*finalizationRegistryObject)
	if !ok {
		panic(r.NewTypeError("Method FinalizationRegistry.prototype.register called on incompatible receiver %s", r.objectproto_toString(FunctionCall{This: call.This})))
	}
	target := call.Argument(0)
	if !r.canBeHeldWeakly(target) {
		panic(r.NewTypeError("Invalid value used as FinalizationRegistry target"))
	}
	heldValue := call.Argument(1)
	if target.SameAs(heldValue) {
		panic(r.NewTypeError("FinalizationRegistry target and heldValue cannot be the same"))
	}
	unregisterToken := call.Argument(2)
	hasToken := unregisterToken != _undefined
	if hasToken && !r.canBeHeldWeakly(unregisterToken) {
		panic(r.NewTypeError("Invalid value used as FinalizationRegistry unregisterToken"))
	}

	st := fr.state
	st.mu.Lock()
	st.nextID++
	id := st.nextID
	cell := &finRegCell{
		heldValue: heldValue,
		hasToken:  hasToken,
	}
	if hasToken {
		switch tok := unregisterToken.(type) {
		case *Object:
			wp := weak.Make(tok)
			cell.tokenObj = wp
			if st.objTokens == nil {
				st.objTokens = make(map[weak.Pointer[Object]]map[uint64]struct{})
			}
			set := st.objTokens[wp]
			if set == nil {
				set = make(map[uint64]struct{})
				st.objTokens[wp] = set
			}
			set[id] = struct{}{}
		case *Symbol:
			wp := weak.Make(tok)
			cell.tokenSym = wp
			cell.tokenIsSym = true
			if st.symTokens == nil {
				st.symTokens = make(map[weak.Pointer[Symbol]]map[uint64]struct{})
			}
			set := st.symTokens[wp]
			if set == nil {
				set = make(map[uint64]struct{})
				st.symTokens[wp] = set
			}
			set[id] = struct{}{}
		}
	}

	arg := finRegCleanupArg{state: weak.Make(st), id: id}
	switch t := target.(type) {
	case *Object:
		cell.cleanup = runtime.AddCleanup(t, finRegOnCollect, arg)
		cell.hasCleanup = true
	case *Symbol:
		// Well-known symbols are package-level singletons that live for the process
		// lifetime; skip AddCleanup so we don't leak global runtime specials.
		if !isWellKnownSymbol(t) {
			cell.cleanup = runtime.AddCleanup(t, finRegOnCollect, arg)
			cell.hasCleanup = true
		}
	}
	st.cells[id] = cell
	st.mu.Unlock()

	return _undefined
}

func (r *Runtime) finalizationRegistryProto_unregister(call FunctionCall) Value {
	thisObj := r.toObject(call.This)
	fr, ok := thisObj.self.(*finalizationRegistryObject)
	if !ok {
		panic(r.NewTypeError("Method FinalizationRegistry.prototype.unregister called on incompatible receiver %s", r.objectproto_toString(FunctionCall{This: call.This})))
	}
	unregisterToken := call.Argument(0)
	if !r.canBeHeldWeakly(unregisterToken) {
		panic(r.NewTypeError("Invalid value used as FinalizationRegistry unregisterToken"))
	}

	removed := false
	st := fr.state
	st.mu.Lock()
	switch tok := unregisterToken.(type) {
	case *Object:
		wp := weak.Make(tok)
		if set, ok := st.objTokens[wp]; ok {
			for id := range set {
				if cell, exists := st.cells[id]; exists {
					if cell.hasCleanup {
						cell.cleanup.Stop()
					}
					delete(st.cells, id)
					removed = true
				}
			}
			delete(st.objTokens, wp)
		}
	case *Symbol:
		wp := weak.Make(tok)
		if set, ok := st.symTokens[wp]; ok {
			for id := range set {
				if cell, exists := st.cells[id]; exists {
					if cell.hasCleanup {
						cell.cleanup.Stop()
					}
					delete(st.cells, id)
					removed = true
				}
			}
			delete(st.symTokens, wp)
		}
	}
	st.mu.Unlock()

	if removed {
		return valueTrue
	}
	return valueFalse
}

func (r *Runtime) drainFinalizationRegistries() bool {
	if len(r.finalizationRegistries) == 0 {
		return false
	}
	ran := false
	hasDead := false
	// Use index-based loop so callbacks creating new registries are also visited
	// without invalidating iteration.
	for i := 0; i < len(r.finalizationRegistries); i++ {
		fr := r.finalizationRegistries[i].Value()
		if fr == nil {
			hasDead = true
			continue
		}

		st := fr.state
		for {
			st.mu.Lock()
			var held Value
			found := false
			for len(st.pendingIDs) > 0 {
				id := st.pendingIDs[0]
				st.pendingIDs = st.pendingIDs[1:]
				if len(st.pendingIDs) == 0 {
					st.pendingIDs = nil
				}
				if c, exists := st.cells[id]; exists {
					delete(st.cells, id)
					st.removeTokenIndexLocked(id, c)
					held = c.heldValue
					found = true
					break
				}
			}
			st.mu.Unlock()
			if !found {
				break
			}

			r.vm.checkInterrupt()
			ran = true
			if ex := r.vm.try(func() {
				fr.callback(FunctionCall{This: _undefined, Arguments: []Value{held}})
			}); ex != nil {
				if r.finalizationErrorHandler != nil {
					r.finalizationErrorHandler(ex)
				}
			}
		}
	}
	if hasDead {
		n := 0
		for _, wp := range r.finalizationRegistries {
			if wp.Value() != nil {
				r.finalizationRegistries[n] = wp
				n++
			}
		}
		clear(r.finalizationRegistries[n:])
		r.finalizationRegistries = r.finalizationRegistries[:n]
	}
	return ran
}

func (r *Runtime) createFinalizationRegistryProto(val *Object) objectImpl {
	o := newBaseObjectObj(val, r.global.ObjectPrototype, classObject)
	o._putProp("constructor", r.getFinalizationRegistry(), true, false, true)
	o._putProp("register", r.newNativeFunc(r.finalizationRegistryProto_register, "register", 2), true, false, true)
	o._putProp("unregister", r.newNativeFunc(r.finalizationRegistryProto_unregister, "unregister", 1), true, false, true)
	o._putSym(SymToStringTag, valueProp(asciiString("FinalizationRegistry"), false, false, true))
	return o
}

func (r *Runtime) getFinalizationRegistryPrototype() *Object {
	ret := r.global.FinalizationRegistryPrototype
	if ret == nil {
		ret = &Object{runtime: r}
		r.global.FinalizationRegistryPrototype = ret
		ret.self = r.createFinalizationRegistryProto(ret)
	}
	return ret
}

func (r *Runtime) getFinalizationRegistry() *Object {
	ret := r.global.FinalizationRegistry
	if ret == nil {
		ret = &Object{runtime: r}
		r.global.FinalizationRegistry = ret
		proto := r.getFinalizationRegistryPrototype()
		r.newNativeConstructOnly(ret, r.builtin_newFinalizationRegistry, proto, "FinalizationRegistry", 1)
	}
	return ret
}
