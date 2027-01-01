package goja

import (
	"github.com/dop251/goja/unistring"
)

type asyncGenState uint8

const (
	asyncGenSuspendedStart asyncGenState = iota
	asyncGenSuspendedYield
	asyncGenExecuting
	asyncGenAwaitingReturn
	asyncGenCompleted
)

type asyncGenReqKind uint8

const (
	asyncGenNext asyncGenReqKind = iota
	asyncGenReturn
	asyncGenThrow
)

type asyncGenRequest struct {
	kind asyncGenReqKind
	arg  Value
	cap  *promiseCapability
}

type asyncGeneratorObject struct {
	baseObject
	gen       generator
	delegated *iteratorRecord
	state     asyncGenState
	expectRes bool
	queue     []*asyncGenRequest
}

func (g *asyncGeneratorObject) init(vmCall func(*vm, int), nArgs int) {
	g.baseObject.init()
	vm := g.val.runtime.vm
	g.gen.vm = vm

	ctx := g.gen.enter()
	defer g.gen.leaveNext(ctx)
	vmCall(vm, nArgs)

	_, _, ex := g.gen.step()
	if ex != nil {
		panic(ex)
	}
	g.state = asyncGenSuspendedStart
}

func (r *Runtime) builtin_asyncgenproto_next(call FunctionCall) Value {
	return r.asyncGeneratorEnqueue(call.This, asyncGenNext, call.Argument(0))
}

func (r *Runtime) builtin_asyncgenproto_return(call FunctionCall) Value {
	return r.asyncGeneratorEnqueue(call.This, asyncGenReturn, call.Argument(0))
}

func (r *Runtime) builtin_asyncgenproto_throw(call FunctionCall) Value {
	return r.asyncGeneratorEnqueue(call.This, asyncGenThrow, call.Argument(0))
}

func (r *Runtime) asyncGeneratorEnqueue(thisVal Value, kind asyncGenReqKind, arg Value) Value {
	cap := r.newPromiseCapability(r.getPromise())
	o, ok := thisVal.(*Object)
	if !ok {
		cap.reject(r.NewTypeError("Method [AsyncGenerator].prototype called on incompatible receiver"))
		return cap.promise
	}
	g, ok := o.self.(*asyncGeneratorObject)
	if !ok {
		cap.reject(r.NewTypeError("Method [AsyncGenerator].prototype called on incompatible receiver"))
		return cap.promise
	}

	req := &asyncGenRequest{
		kind: kind,
		arg:  arg,
		cap:  cap,
	}
	g.queue = append(g.queue, req)

	if g.state == asyncGenSuspendedStart || g.state == asyncGenSuspendedYield || g.state == asyncGenCompleted {
		g.resumeNext()
	}
	return cap.promise
}

func (g *asyncGeneratorObject) completeResolve(val Value, done bool) {
	r := g.val.runtime
	req := g.queue[0]
	g.queue[0] = nil
	g.queue = g.queue[1:]
	req.cap.resolve(r.createIterResultObject(nilSafe(val), done))
	g.resumeNext()
}

func (g *asyncGeneratorObject) completeReject(reason Value) {
	req := g.queue[0]
	g.queue[0] = nil
	g.queue = g.queue[1:]
	req.cap.reject(nilSafe(reason))
	g.resumeNext()
}

func (g *asyncGeneratorObject) awaitReturn(val Value) {
	r := g.val.runtime
	g.state = asyncGenAwaitingReturn
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), val)
	}); ex != nil {
		g.state = asyncGenCompleted
		g.completeReject(ex.val)
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.state = asyncGenCompleted
				g.completeResolve(call.Argument(0), true)
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.state = asyncGenCompleted
				g.completeReject(call.Argument(0))
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) resumeNext() {
	for len(g.queue) > 0 {
		if g.state == asyncGenExecuting || g.state == asyncGenAwaitingReturn {
			return
		}
		req := g.queue[0]
		switch g.state {
		case asyncGenSuspendedStart:
			switch req.kind {
			case asyncGenReturn:
				g.state = asyncGenCompleted
				g.awaitReturn(req.arg)
				return
			case asyncGenThrow:
				g.state = asyncGenCompleted
				g.completeReject(req.arg)
				return
			case asyncGenNext:
				g.state = asyncGenExecuting
				g.runBody(g.gen.next(nil))
				return
			}
		case asyncGenCompleted:
			switch req.kind {
			case asyncGenNext:
				g.completeResolve(_undefined, true)
				return
			case asyncGenThrow:
				g.completeReject(req.arg)
				return
			case asyncGenReturn:
				g.awaitReturn(req.arg)
				return
			}
		case asyncGenSuspendedYield:
			g.state = asyncGenExecuting
			if req.kind == asyncGenReturn {
				// AsyncGeneratorUnwrapYieldResumption: await return value before
				// resuming yield* return handling or entering finally blocks.
				g.awaitThenReturnBody(req.arg)
				return
			}
			if g.delegated != nil {
				g.stepDelegated(req.kind, req.arg)
				return
			}
			switch req.kind {
			case asyncGenNext:
				v := req.arg
				if !g.expectRes {
					v = nil
				}
				g.runBody(g.gen.next(v))
				return
			case asyncGenThrow:
				g.runBody(g.gen.nextThrow(req.arg))
				return
			}
		}
	}
}

func (g *asyncGeneratorObject) awaitThenReturnBody(val Value) {
	r := g.val.runtime
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), val)
	}); ex != nil {
		if g.delegated != nil {
			g.stepDelegated(asyncGenThrow, ex.val)
		} else {
			g.runBody(g.gen.nextThrow(ex.val))
		}
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				if g.delegated != nil {
					g.stepDelegated(asyncGenReturn, call.Argument(0))
				} else {
					g.returnBody(call.Argument(0))
				}
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				if g.delegated != nil {
					g.stepDelegated(asyncGenThrow, call.Argument(0))
				} else {
					g.runBody(g.gen.nextThrow(call.Argument(0)))
				}
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) returnBody(v Value) {
	g.gen.returning = v
	ctx := g.gen.enterNext()
	defer g.gen.leaveNext(ctx)
	canContinue := g.gen.enterNextFinallyFrame()
	if !canContinue {
		vm := g.gen.vm
		ex := vm.restoreStacks(g.gen.iterStackLen, g.gen.refStackLen)
		vm.sp = vm.sb - 1
		if ex != nil {
			g.state = asyncGenCompleted
			g.completeReject(ex.val)
			return
		}
		g.state = asyncGenCompleted
		g.completeResolve(v, true)
		return
	}
	res, resType, ex := g.gen.step()
	g.runBody(res, resType, ex)
}

func (g *asyncGeneratorObject) runBody(res Value, resType resultType, ex *Exception) {
	r := g.val.runtime
	if ex != nil {
		g.delegated = nil
		g.state = asyncGenCompleted
		g.completeReject(ex.val)
		return
	}
	switch resType {
	case resultNormal:
		g.delegated = nil
		g.state = asyncGenCompleted
		g.completeResolve(res, true)
	case resultAwait:
		g.awaitInBody(res)
	case resultYield:
		g.expectRes = false
		g.asyncYield(res, false)
	case resultYieldRes:
		g.expectRes = true
		g.asyncYield(res, false)
	case resultYieldDelegate:
		g.expectRes = false
		g.startDelegation(res)
	case resultYieldDelegateRes:
		g.expectRes = true
		g.startDelegation(res)
	default:
		g.state = asyncGenCompleted
		g.completeReject(r.NewTypeError("Runtime bug: unexpected async generator result type: %v", resType))
	}
}

func (g *asyncGeneratorObject) awaitInBody(val Value) {
	r := g.val.runtime
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), val)
	}); ex != nil {
		g.runBody(g.gen.nextThrow(ex.val))
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.runBody(g.gen.next(call.Argument(0)))
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.runBody(g.gen.nextThrow(call.Argument(0)))
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) asyncYield(val Value, inDelegation bool) {
	r := g.val.runtime
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), val)
	}); ex != nil {
		if inDelegation {
			g.stepDelegated(asyncGenThrow, ex.val)
		} else {
			g.runBody(g.gen.nextThrow(ex.val))
		}
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.state = asyncGenSuspendedYield
				g.completeResolve(call.Argument(0), false)
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				if inDelegation {
					g.stepDelegated(asyncGenThrow, call.Argument(0))
				} else {
					g.runBody(g.gen.nextThrow(call.Argument(0)))
				}
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) startDelegation(v Value) {
	r := g.val.runtime
	var iter *iteratorRecord
	if ex := r.vm.try(func() {
		iter = r.getAsyncIterator(v)
	}); ex != nil {
		g.delegated = nil
		g.runBody(g.gen.nextThrow(ex.val))
		return
	}
	g.delegated = iter
	g.stepDelegated(asyncGenNext, _undefined)
}

func (g *asyncGeneratorObject) stepDelegated(kind asyncGenReqKind, arg Value) {
	r := g.val.runtime
	d := g.delegated
	var rawRes Value
	var isReturn bool
	var noThrowMethod bool
	var noReturnMethod bool

	ex := r.vm.try(func() {
		switch kind {
		case asyncGenNext:
			if d.next == nil {
				panic(r.NewTypeError("iterator.next is not a function"))
			}
			rawRes = d.next(FunctionCall{This: d.iterator, Arguments: []Value{nilSafe(arg)}})
		case asyncGenThrow:
			method := toMethod(d.iterator.self.getStr("throw", nil))
			if method == nil {
				noThrowMethod = true
				return
			}
			rawRes = method(FunctionCall{This: d.iterator, Arguments: []Value{nilSafe(arg)}})
		case asyncGenReturn:
			isReturn = true
			method := toMethod(d.iterator.self.getStr("return", nil))
			if method == nil {
				noReturnMethod = true
				return
			}
			rawRes = method(FunctionCall{This: d.iterator, Arguments: []Value{nilSafe(arg)}})
		}
	})
	if ex != nil {
		g.delegated = nil
		g.runBody(g.gen.nextThrow(ex.val))
		return
	}

	if noThrowMethod {
		g.delegated = nil
		g.asyncCloseDelegated(d, func(closeErr Value) {
			if closeErr != nil {
				g.runBody(g.gen.nextThrow(closeErr))
				return
			}
			g.runBody(g.gen.nextThrow(r.NewTypeError("The iterator does not provide a 'throw' method")))
		})
		return
	}

	if noReturnMethod {
		g.delegated = nil
		g.awaitThenReturnBody(arg)
		return
	}

	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), rawRes)
	}); ex != nil {
		g.delegated = nil
		g.runBody(g.gen.nextThrow(ex.val))
		return
	}

	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				innerRes := call.Argument(0)
				var done bool
				var val Value
				if ex := r.vm.try(func() {
					obj, ok := innerRes.(*Object)
					if !ok {
						panic(r.NewTypeError("Iterator result %s is not an object", innerRes))
					}
					done = iteratorComplete(obj)
					val = iteratorValue(obj)
				}); ex != nil {
					g.delegated = nil
					g.runBody(g.gen.nextThrow(ex.val))
					return _undefined
				}
				if done {
					g.delegated = nil
					if isReturn {
						g.returnBody(val)
					} else {
						if !g.expectRes {
							val = nil
						}
						g.runBody(g.gen.next(val))
					}
					return _undefined
				}
				// Not done: AsyncGeneratorYield(val) without unwrapping promises from manual async iterators
				g.state = asyncGenSuspendedYield
				g.completeResolve(val, false)
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.delegated = nil
				g.runBody(g.gen.nextThrow(call.Argument(0)))
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) asyncCloseDelegated(d *iteratorRecord, done func(closeErr Value)) {
	r := g.val.runtime
	var retPromise Value
	var hasRet bool
	if ex := r.vm.try(func() {
		method := toMethod(d.iterator.self.getStr("return", nil))
		if method != nil {
			hasRet = true
			retPromise = method(FunctionCall{This: d.iterator})
		}
	}); ex != nil {
		done(ex.val)
		return
	}
	if !hasRet {
		done(nil)
		return
	}
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), retPromise)
	}); ex != nil {
		done(ex.val)
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				if _, ok := call.Argument(0).(*Object); !ok {
					done(r.NewTypeError("Iterator result %s is not an object", call.Argument(0)))
					return _undefined
				}
				done(nil)
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				done(call.Argument(0))
				return _undefined
			}},
		},
	)
}

func (f *baseJsFuncObject) asyncGeneratorCall(vmCall func(*vm, int), nArgs int) Value {
	o := &Object{runtime: f.val.runtime}
	genObj := &asyncGeneratorObject{
		baseObject: baseObject{
			class:      classObject,
			val:        o,
			extensible: true,
		},
	}
	o.self = genObj
	genObj.init(vmCall, nArgs)
	genObj.prototype = o.runtime.getPrototypeFromCtor(f.val, nil, o.runtime.getAsyncGeneratorPrototype())
	return o
}

func (f *baseJsFuncObject) asyncGeneratorVmCall(vmCall func(*vm, int), nArgs int) {
	vm := f.val.runtime.vm
	vm.push(f.asyncGeneratorCall(vmCall, nArgs))
	vm.pc++
}

func (f *asyncGeneratorFuncObject) vmCall(_ *vm, nArgs int) {
	f.asyncGeneratorVmCall(f.baseJsFuncObject.vmCall, nArgs)
}

func (f *asyncGeneratorFuncObject) Call(call FunctionCall) Value {
	f.prepareForVmCall(call)
	return f.asyncGeneratorCall(f.baseJsFuncObject.vmCall, len(call.Arguments))
}

func (f *asyncGeneratorFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}

func (f *asyncGeneratorFuncObject) assertConstructor() func(args []Value, newTarget *Object) *Object {
	return nil
}

func (f *asyncGeneratorMethodFuncObject) vmCall(_ *vm, nArgs int) {
	f.asyncGeneratorVmCall(f.methodFuncObject.vmCall, nArgs)
}

func (f *asyncGeneratorMethodFuncObject) Call(call FunctionCall) Value {
	f.prepareForVmCall(call)
	return f.asyncGeneratorCall(f.methodFuncObject.vmCall, len(call.Arguments))
}

func (f *asyncGeneratorMethodFuncObject) init(name unistring.String, length Value) {
	f.baseJsFuncObject.init(name, length)
	f.callFn = f.Call
}
