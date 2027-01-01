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
	draining  bool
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

func (g *asyncGeneratorObject) abort() {
	g.state = asyncGenCompleted
	g.delegated = nil
	g.queue = nil
	g.gen.ctx = execCtx{}
	g.draining = false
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

func (g *asyncGeneratorObject) shiftRequest() *asyncGenRequest {
	req := g.queue[0]
	g.queue[0] = nil
	g.queue = g.queue[1:]
	if len(g.queue) == 0 {
		g.queue = nil
	}
	return req
}

func (g *asyncGeneratorObject) resolveHead(val Value, done bool, nextState asyncGenState) {
	r := g.val.runtime
	req := g.shiftRequest()
	resObj := r.createIterResultObject(nilSafe(val), done)
	// Keep state as executing during cap.resolve so any re-entrant call from an
	// Object.prototype.then getter only enqueues instead of re-entering the body.
	req.cap.resolve(resObj)
	g.state = nextState
}

func (g *asyncGeneratorObject) rejectHead(reason Value, nextState asyncGenState) {
	req := g.shiftRequest()
	req.cap.reject(nilSafe(reason))
	g.state = nextState
}

func (g *asyncGeneratorObject) awaitReturn(val Value) {
	r := g.val.runtime
	g.state = asyncGenAwaitingReturn
	var promise *Object
	if ex := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), val)
	}); ex != nil {
		g.rejectHead(ex.val, asyncGenCompleted)
		g.resumeNext()
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.resolveHead(call.Argument(0), true, asyncGenCompleted)
				g.resumeNext()
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				g.rejectHead(call.Argument(0), asyncGenCompleted)
				g.resumeNext()
				return _undefined
			}},
		},
	)
}

// resumeNext drains queued requests iteratively (no Go recursion across queued requests).
func (g *asyncGeneratorObject) resumeNext() {
	if g.draining {
		return
	}
	g.draining = true
	completed := false
	defer func() {
		g.draining = false
		if !completed {
			g.abort()
		}
	}()

	for len(g.queue) > 0 {
		if g.state == asyncGenExecuting || g.state == asyncGenAwaitingReturn {
			completed = true
			return
		}
		req := g.queue[0]
		switch g.state {
		case asyncGenSuspendedStart:
			switch req.kind {
			case asyncGenReturn:
				g.state = asyncGenCompleted
				g.awaitReturn(req.arg)
				if g.state == asyncGenAwaitingReturn {
					completed = true
					return
				}
			case asyncGenThrow:
				g.state = asyncGenExecuting
				g.rejectHead(req.arg, asyncGenCompleted)
			case asyncGenNext:
				g.state = asyncGenExecuting
				res, resType, ex := g.gen.next(nil)
				g.runBodyLoop(res, resType, ex)
			}
		case asyncGenCompleted:
			switch req.kind {
			case asyncGenNext:
				g.state = asyncGenExecuting
				g.resolveHead(_undefined, true, asyncGenCompleted)
			case asyncGenThrow:
				g.state = asyncGenExecuting
				g.rejectHead(req.arg, asyncGenCompleted)
			case asyncGenReturn:
				g.awaitReturn(req.arg)
				if g.state == asyncGenAwaitingReturn {
					completed = true
					return
				}
			}
		case asyncGenSuspendedYield:
			g.state = asyncGenExecuting
			if req.kind == asyncGenReturn {
				// AsyncGeneratorUnwrapYieldResumption: await return value before
				// resuming yield* return handling or entering finally blocks.
				g.awaitThenReturnBody(req.arg)
				if g.state == asyncGenExecuting {
					completed = true
					return
				}
			} else if g.delegated != nil {
				g.stepDelegated(req.kind, req.arg)
				if g.state == asyncGenExecuting {
					completed = true
					return
				}
			} else {
				switch req.kind {
				case asyncGenNext:
					v := req.arg
					if !g.expectRes {
						v = nil
					}
					res, resType, ex := g.gen.next(v)
					g.runBodyLoop(res, resType, ex)
				case asyncGenThrow:
					res, resType, ex := g.gen.nextThrow(req.arg)
					g.runBodyLoop(res, resType, ex)
				}
			}
		}
	}
	completed = true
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
			res, resType, gex := g.gen.nextThrow(ex.val)
			g.runBodyLoop(res, resType, gex)
		}
		return
	}
	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				ok := false
				defer func() {
					if !ok {
						g.abort()
					}
				}()
				if g.delegated != nil {
					g.stepDelegated(asyncGenReturn, call.Argument(0))
				} else {
					g.returnBody(call.Argument(0))
				}
				ok = true
				g.resumeNext()
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				ok := false
				defer func() {
					if !ok {
						g.abort()
					}
				}()
				if g.delegated != nil {
					g.stepDelegated(asyncGenThrow, call.Argument(0))
				} else {
					res, resType, gex := g.gen.nextThrow(call.Argument(0))
					g.runBodyLoop(res, resType, gex)
				}
				ok = true
				g.resumeNext()
				return _undefined
			}},
		},
	)
}

func (g *asyncGeneratorObject) returnBody(v Value) {
	g.gen.returning = v
	ctx := g.gen.enterNext()
	canContinue := false
	var res Value
	var resType resultType
	var ex *Exception
	func() {
		defer g.gen.leaveNext(ctx)
		canContinue = g.gen.enterNextFinallyFrame()
		if !canContinue {
			vm := g.gen.vm
			ex = vm.restoreStacks(g.gen.iterStackLen, g.gen.refStackLen)
			vm.sp = vm.sb - 1
			return
		}
		res, resType, ex = g.gen.step()
	}()
	if !canContinue {
		if ex != nil {
			g.rejectHead(ex.val, asyncGenCompleted)
			return
		}
		g.resolveHead(v, true, asyncGenCompleted)
		return
	}
	g.runBodyLoop(res, resType, ex)
}

// runBodyLoop drives synchronous generator steps iteratively so repeated
// synchronous throws (e.g. `for (;;) { try { yield* null } catch {} }`)
// never grow the Go call stack.
func (g *asyncGeneratorObject) runBodyLoop(res Value, resType resultType, ex *Exception) {
	r := g.val.runtime
	for {
		if ex != nil {
			g.delegated = nil
			g.rejectHead(ex.val, asyncGenCompleted)
			return
		}
		switch resType {
		case resultNormal:
			g.delegated = nil
			g.resolveHead(res, true, asyncGenCompleted)
			return
		case resultAwait:
			var promise *Object
			if pEx := r.vm.try(func() {
				promise = r.promiseResolve(r.getPromise(), res)
			}); pEx != nil {
				res, resType, ex = g.gen.nextThrow(pEx.val)
				continue
			}
			promise.self.(*Promise).addReactions(
				&promiseReaction{
					typ: promiseReactionFulfill,
					handler: &jobCallback{callback: func(call FunctionCall) Value {
						ok := false
						defer func() {
							if !ok {
								g.abort()
							}
						}()
						rRes, rType, rEx := g.gen.next(call.Argument(0))
						g.runBodyLoop(rRes, rType, rEx)
						ok = true
						g.resumeNext()
						return _undefined
					}},
				},
				&promiseReaction{
					typ: promiseReactionReject,
					handler: &jobCallback{callback: func(call FunctionCall) Value {
						ok := false
						defer func() {
							if !ok {
								g.abort()
							}
						}()
						rRes, rType, rEx := g.gen.nextThrow(call.Argument(0))
						g.runBodyLoop(rRes, rType, rEx)
						ok = true
						g.resumeNext()
						return _undefined
					}},
				},
			)
			return
		case resultYield, resultYieldRes:
			g.expectRes = (resType == resultYieldRes)
			var promise *Object
			if pEx := r.vm.try(func() {
				promise = r.promiseResolve(r.getPromise(), res)
			}); pEx != nil {
				res, resType, ex = g.gen.nextThrow(pEx.val)
				continue
			}
			promise.self.(*Promise).addReactions(
				&promiseReaction{
					typ: promiseReactionFulfill,
					handler: &jobCallback{callback: func(call FunctionCall) Value {
						ok := false
						defer func() {
							if !ok {
								g.abort()
							}
						}()
						g.resolveHead(call.Argument(0), false, asyncGenSuspendedYield)
						ok = true
						g.resumeNext()
						return _undefined
					}},
				},
				&promiseReaction{
					typ: promiseReactionReject,
					handler: &jobCallback{callback: func(call FunctionCall) Value {
						ok := false
						defer func() {
							if !ok {
								g.abort()
							}
						}()
						rRes, rType, rEx := g.gen.nextThrow(call.Argument(0))
						g.runBodyLoop(rRes, rType, rEx)
						ok = true
						g.resumeNext()
						return _undefined
					}},
				},
			)
			return
		case resultYieldDelegate, resultYieldDelegateRes:
			g.expectRes = (resType == resultYieldDelegateRes)
			var iter *iteratorRecord
			if iEx := r.vm.try(func() {
				iter = r.getAsyncIterator(res)
			}); iEx != nil {
				g.delegated = nil
				res, resType, ex = g.gen.nextThrow(iEx.val)
				continue
			}
			g.delegated = iter
			if throwVal := g.stepDelegatedSync(asyncGenNext, _undefined); throwVal != nil {
				res, resType, ex = g.gen.nextThrow(throwVal)
				continue
			}
			return
		default:
			g.rejectHead(r.NewTypeError("Runtime bug: unexpected async generator result type: %v", resType), asyncGenCompleted)
			return
		}
	}
}

func (g *asyncGeneratorObject) stepDelegated(kind asyncGenReqKind, arg Value) {
	if throwVal := g.stepDelegatedSync(kind, arg); throwVal != nil {
		res, resType, ex := g.gen.nextThrow(throwVal)
		g.runBodyLoop(res, resType, ex)
	}
}

// stepDelegatedSync invokes the delegated iterator step. If an immediate synchronous
// exception occurs, it clears g.delegated and returns the thrown JS value so callers
// inside runBodyLoop can feed it back iteratively without Go stack recursion.
func (g *asyncGeneratorObject) stepDelegatedSync(kind asyncGenReqKind, arg Value) Value {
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
		return ex.val
	}

	if noThrowMethod {
		g.delegated = nil
		g.asyncCloseDelegated(d, func(closeErr Value) {
			ok := false
			defer func() {
				if !ok {
					g.abort()
				}
			}()
			var errVal Value = closeErr
			if errVal == nil {
				errVal = r.NewTypeError("The iterator does not provide a 'throw' method")
			}
			res, resType, gex := g.gen.nextThrow(errVal)
			g.runBodyLoop(res, resType, gex)
			ok = true
			g.resumeNext()
		})
		return nil
	}

	if noReturnMethod {
		g.delegated = nil
		g.awaitThenReturnBody(arg)
		return nil
	}

	var promise *Object
	if pEx := r.vm.try(func() {
		promise = r.promiseResolve(r.getPromise(), rawRes)
	}); pEx != nil {
		g.delegated = nil
		return pEx.val
	}

	promise.self.(*Promise).addReactions(
		&promiseReaction{
			typ: promiseReactionFulfill,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				ok := false
				defer func() {
					if !ok {
						g.abort()
					}
				}()
				innerRes := call.Argument(0)
				var done bool
				var val Value
				if rEx := r.vm.try(func() {
					obj, isObj := innerRes.(*Object)
					if !isObj {
						panic(r.NewTypeError("Iterator result %s is not an object", innerRes))
					}
					done = iteratorComplete(obj)
					val = iteratorValue(obj)
				}); rEx != nil {
					g.delegated = nil
					res, resType, gex := g.gen.nextThrow(rEx.val)
					g.runBodyLoop(res, resType, gex)
					ok = true
					g.resumeNext()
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
						res, resType, gex := g.gen.next(val)
						g.runBodyLoop(res, resType, gex)
					}
					ok = true
					g.resumeNext()
					return _undefined
				}
				// Not done: AsyncGeneratorYield(val) without unwrapping promises from manual async iterators
				g.resolveHead(val, false, asyncGenSuspendedYield)
				ok = true
				g.resumeNext()
				return _undefined
			}},
		},
		&promiseReaction{
			typ: promiseReactionReject,
			handler: &jobCallback{callback: func(call FunctionCall) Value {
				ok := false
				defer func() {
					if !ok {
						g.abort()
					}
				}()
				g.delegated = nil
				res, resType, gex := g.gen.nextThrow(call.Argument(0))
				g.runBodyLoop(res, resType, gex)
				ok = true
				g.resumeNext()
				return _undefined
			}},
		},
	)
	return nil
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
