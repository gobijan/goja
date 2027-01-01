package goja

import (
	"runtime"
	"sync"
	"weak"
)

func (r *Runtime) canBeHeldWeakly(v Value) bool {
	switch v := v.(type) {
	case *Object:
		return true
	case *Symbol:
		return !r.isRegisteredSymbol(v)
	}
	return false
}

func (r *Runtime) addToKeptObjects(v Value) {
	r.keptAlive = append(r.keptAlive, v)
}

type weakRefObject struct {
	baseObject
	objPtr weak.Pointer[Object]
	symPtr weak.Pointer[Symbol]
	isSym  bool
}

func (w *weakRefObject) deref() Value {
	if w.isSym {
		if sym := w.symPtr.Value(); sym != nil {
			w.val.runtime.addToKeptObjects(sym)
			return sym
		}
		return _undefined
	}
	if obj := w.objPtr.Value(); obj != nil {
		w.val.runtime.addToKeptObjects(obj)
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
	r.addToKeptObjects(target)
	return o
}

func (r *Runtime) weakRefProto_deref(call FunctionCall) Value {
	thisObj := r.toObject(call.This)
	wr, ok := thisObj.self.(*weakRefObject)
	if !ok {
		panic(r.NewTypeError("Method WeakRef.prototype.deref called on incompatible receiver"))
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

type finRegCell struct {
	id         uint64
	heldValue  Value
	tokenObj   weak.Pointer[Object]
	tokenSym   weak.Pointer[Symbol]
	hasToken   bool
	tokenIsSym bool
	cleanup    runtime.Cleanup
}

type finalizationRegistryState struct {
	mu          sync.Mutex
	nextID      uint64
	cells       map[uint64]*finRegCell
	pendingHeld []Value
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
		panic(r.NewTypeError("Method FinalizationRegistry.prototype.register called on incompatible receiver"))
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
		id:        id,
		heldValue: heldValue,
		hasToken:  hasToken,
	}
	if hasToken {
		switch tok := unregisterToken.(type) {
		case *Object:
			cell.tokenObj = weak.Make(tok)
		case *Symbol:
			cell.tokenSym = weak.Make(tok)
			cell.tokenIsSym = true
		}
	}

	type cleanupArg struct {
		state weak.Pointer[finalizationRegistryState]
		id    uint64
	}
	onCollect := func(arg cleanupArg) {
		s := arg.state.Value()
		if s == nil {
			return
		}
		s.mu.Lock()
		if c, exists := s.cells[arg.id]; exists {
			delete(s.cells, arg.id)
			s.pendingHeld = append(s.pendingHeld, c.heldValue)
		}
		s.mu.Unlock()
	}
	arg := cleanupArg{state: weak.Make(st), id: id}
	switch t := target.(type) {
	case *Object:
		cell.cleanup = runtime.AddCleanup(t, onCollect, arg)
	case *Symbol:
		cell.cleanup = runtime.AddCleanup(t, onCollect, arg)
	}
	st.cells[id] = cell
	st.mu.Unlock()

	return _undefined
}

func (r *Runtime) finalizationRegistryProto_unregister(call FunctionCall) Value {
	thisObj := r.toObject(call.This)
	fr, ok := thisObj.self.(*finalizationRegistryObject)
	if !ok {
		panic(r.NewTypeError("Method FinalizationRegistry.prototype.unregister called on incompatible receiver"))
	}
	unregisterToken := call.Argument(0)
	if !r.canBeHeldWeakly(unregisterToken) {
		panic(r.NewTypeError("Invalid value used as FinalizationRegistry unregisterToken"))
	}

	var wantObj *Object
	var wantSym *Symbol
	wantIsSym := false
	switch tok := unregisterToken.(type) {
	case *Object:
		wantObj = tok
	case *Symbol:
		wantSym = tok
		wantIsSym = true
	}

	removed := false
	st := fr.state
	st.mu.Lock()
	for id, cell := range st.cells {
		if !cell.hasToken || cell.tokenIsSym != wantIsSym {
			continue
		}
		if wantIsSym {
			if cell.tokenSym.Value() == wantSym {
				cell.cleanup.Stop()
				delete(st.cells, id)
				removed = true
			}
		} else {
			if cell.tokenObj.Value() == wantObj {
				cell.cleanup.Stop()
				delete(st.cells, id)
				removed = true
			}
		}
	}
	st.mu.Unlock()

	if removed {
		return valueTrue
	}
	return valueFalse
}

func (r *Runtime) drainFinalizationRegistries() {
	if len(r.finalizationRegistries) == 0 {
		return
	}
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
		st.mu.Lock()
		if len(st.pendingHeld) == 0 {
			st.mu.Unlock()
			continue
		}
		pending := st.pendingHeld
		st.pendingHeld = nil
		st.mu.Unlock()

		for _, held := range pending {
			_ = r.vm.try(func() {
				fr.callback(FunctionCall{This: _undefined, Arguments: []Value{held}})
			})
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
