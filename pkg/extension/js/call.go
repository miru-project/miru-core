package js

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
)

// callTimeout bounds one extension call; the extension stays locked meanwhile
var callTimeout = 3 * time.Minute

// maxCallStack is about a browser's. Without one, an extension that calls
// itself takes all memory until callTimeout.
const maxCallStack = 10_000

// captureTimeout bounds the state capture after a call
const captureTimeout = 10 * time.Second

type callResult struct {
	value any
	err   error
}

// invoke calls an extension entry point: ext.<fn>() on V1, <fn>() on V2.
// Arguments are encoded as JS literals, never pasted into the source raw.
func (api *ExtApi) invoke(fn string, args ...any) (any, error) {
	literals := make([]string, len(args))
	for i, arg := range args {
		b, err := json.Marshal(arg)
		if err != nil {
			return nil, fmt.Errorf("%s argument %d: %w", fn, i, err)
		}
		literals[i] = string(b)
	}
	if api.Ext.ApiVersion != "2" {
		fn = "ext." + fn
	}
	expr := fn + "(" + strings.Join(literals, ",") + ")"
	if api.asyncCallBack != nil {
		return api.asyncCallBack(api, api.Ext.Pkg, expr)
	}
	api.lock.Lock()
	defer api.lock.Unlock()
	return api.run(expr)
}

// run evaluates expr on a FRESH event loop / goja VM and returns its awaited
// result. The VM is disposed afterwards; only the compiled program and the
// state snapshot (instance_state.go) outlive the call. Caller holds api.lock.
//
// State is captured on failure too, so writes made before an error reach the
// next call. It is not captured when the setup failed (pristine VM) or the
// call timed out (interrupted VM).
func (api *ExtApi) run(expr string) (any, error) {
	if api.service == nil || api.service.program == nil {
		if api.Ext.Error != "" {
			return nil, fmt.Errorf("extension %s not loaded: %s", api.Ext.Pkg, api.Ext.Error)
		}
		return nil, fmt.Errorf("extension %s not loaded", api.Ext.Pkg)
	}

	loop := eventloop.NewEventLoop(eventloop.WithRegistry(sharedRegistry))
	done := make(chan callResult, 1)
	settle := func(value any, err error) {
		err = named(err)
		select {
		case done <- callResult{value, err}:
		default:
		}
	}

	var vmRef atomic.Pointer[goja.Runtime]
	var ready atomic.Bool
	loop.RunOnLoop(func(vm *goja.Runtime) {
		defer func() {
			if r := recover(); r != nil {
				if err, ok := r.(error); ok {
					settle(nil, err)
					return
				}
				settle(nil, fmt.Errorf("panic: %v", r))
			}
		}()
		vmRef.Store(vm)
		if err := api.setupVM(vm, loop); err != nil {
			settle(nil, err)
			return
		}
		ready.Store(true)
		v, err := vm.RunString(expr)
		if err != nil {
			settle(nil, err)
			return
		}
		await(vm, v, settle)
	})
	loop.Start()
	// drops pending timers; late host results are discarded by RunOnLoop
	defer loop.Terminate()

	interrupt := func(reason string) {
		if vm := vmRef.Load(); vm != nil {
			vm.Interrupt(reason)
		}
	}

	timer := time.NewTimer(callTimeout)
	defer timer.Stop()
	select {
	case res := <-done:
		if ready.Load() && !api.captureState(loop) {
			interrupt("state capture timed out")
		}
		return res.value, res.err
	case <-timer.C:
		interrupt("call timed out")
		return nil, fmt.Errorf("extension %s: %s timed out after %s", api.Ext.Pkg, expr, callTimeout)
	}
}

// named gives goja's stack overflow, which has no message, a browser's.
func named(err error) error {
	var overflow *goja.StackOverflowError
	if !errors.As(err, &overflow) {
		return err
	}
	msg := "RangeError: Maximum call stack size exceeded"
	// the same call over and over: the first ones say it all
	calls := strings.Split(strings.Trim(overflow.String(), "\n"), "\n")
	return errors.New(strings.Join(append([]string{msg}, calls[:min(len(calls), 3)]...), "\n"))
}

// setupVM: modules, base runtime, extension program, host primitives, state
func (api *ExtApi) setupVM(vm *goja.Runtime, loop *eventloop.EventLoop) error {
	vm.SetMaxCallStackSize(maxCallStack)
	api.addModule(sharedRegistry.Enable(vm), vm, loop)

	base := baseV1
	if api.Ext.ApiVersion == "2" {
		base = baseV2
	}
	if err := vm.Set("__miruExt", map[string]any{
		"pkg": api.Ext.Pkg, "name": api.Ext.Name, "website": api.Ext.Website,
	}); err != nil {
		return err
	}
	if _, err := vm.RunProgram(base); err != nil {
		return err
	}
	if _, err := vm.RunProgram(api.service.program); err != nil {
		return err
	}
	if api.Ext.ApiVersion != "2" {
		class := vm.Get("Ext")
		if class == nil {
			return errors.New("no class extending Extension found")
		}
		instance, err := vm.New(class, vm.ToValue(api.Ext.Website))
		if err != nil {
			return err
		}
		if err := vm.Set("ext", instance); err != nil {
			return err
		}
	}
	// before the restore: a snapshot must never replace a host primitive
	api.registerFunction(vm, loop)
	if prev, ok := loadInstanceState(api.Ext.Pkg); ok {
		restoreStateOnVM(api, vm, prev)
	}
	return nil
}
