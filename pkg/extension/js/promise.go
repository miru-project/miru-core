package js

import (
	"errors"
	"fmt"
	"strings"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

// hostWork is the blocking half of a host primitive; runs off the loop and
// must not touch the VM
type hostWork func() (any, error)

// setAsyncFunction exposes a promise-returning host primitive. prepare reads
// the arguments on the loop, the returned work runs on its own goroutine and
// the promise is settled back on the loop: goja is not goroutine-safe.
func (api *ExtApi) setAsyncFunction(vm *goja.Runtime, loop *eventloop.EventLoop, name string, prepare func(goja.FunctionCall) (hostWork, error)) {
	api.setFunction(vm, name, func(call goja.FunctionCall) goja.Value {
		promise, resolve, reject := vm.NewPromise()
		work, err := prepare(call)
		if err != nil {
			_ = reject(hostError(vm, err))
			return vm.ToValue(promise)
		}
		go func() {
			value, err := runHostWork(work)
			loop.RunOnLoop(func(vm *goja.Runtime) {
				if err != nil {
					_ = reject(hostError(vm, err))
					return
				}
				_ = resolve(value)
			})
		}()
		return vm.ToValue(promise)
	})
}

func runHostWork(work hostWork) (value any, err error) {
	defer func() {
		if r := recover(); r != nil {
			value, err = nil, fmt.Errorf("panic: %v", r)
		}
	}()
	return work()
}

// await hands the settled value to settle. Runs on the loop; a plain value
// counts as already fulfilled, so non-async functions work too.
func await(vm *goja.Runtime, v goja.Value, settle func(any, error)) {
	if _, ok := v.Export().(*goja.Promise); !ok {
		settle(v.Export(), nil)
		return
	}
	then, ok := goja.AssertFunction(v.ToObject(vm).Get("then"))
	if !ok {
		settle(nil, errors.New("promise has no then()"))
		return
	}
	_, err := then(v,
		vm.ToValue(func(call goja.FunctionCall) goja.Value {
			settle(call.Argument(0).Export(), nil)
			return goja.Undefined()
		}),
		vm.ToValue(func(call goja.FunctionCall) goja.Value {
			settle(nil, rejectionError(call.Argument(0)))
			return goja.Undefined()
		}))
	if err != nil {
		settle(nil, err)
	}
}

// rejectionError turns a rejection reason into a readable Go error
func rejectionError(reason goja.Value) error {
	o, ok := reason.(*goja.Object)
	if !ok {
		return errors.New(reason.String())
	}
	if err, ok := o.Export().(error); ok {
		return err
	}
	// vm.NewGoError keeps the original error in value, fetch() the failure in cause
	for _, e := range []goja.Value{o, o.Get("cause")} {
		if e, ok := e.(*goja.Object); ok {
			if v := e.Get("value"); v != nil {
				if err, ok := v.Export().(error); ok {
					return err
				}
			}
		}
	}
	if stack := o.Get("stack"); stack != nil && !goja.IsUndefined(stack) {
		return errors.New("Js exception: " + strings.TrimSpace(stack.String()))
	}
	var b strings.Builder
	b.WriteString("Js exception:")
	for _, k := range o.GetOwnPropertyNames() {
		fmt.Fprintf(&b, " %s: %s", k, o.Get(k))
	}
	return errors.New(b.String())
}
