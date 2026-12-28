package js

import (
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/dop251/goja"
)

// registeredModuleSources records the raw source of every JS module registered
// via RegisterJSModule (name -> source). The snapshot uses it to recognise
// which module a captured function was DEFINED by: a closure (e.g. linkedom's
// parseHTML, which closes over the module-scope DOMParser) cannot be revived
// from its source alone -- its scope chain dies with the VM -- but it CAN be
// re-linked to a live instance of the module re-evaluated on the new VM. See
// relinkFromModule in instance_state.go.
var registeredModuleSources sync.Map

// RegisterJSModule registers a JavaScript module from a source string.
// This allows the module to be loaded via standard require(name) in JavaScript.
func RegisterJSModule(name string, source string, callback func(*goja.Runtime, *goja.Object)) {
	registeredModuleSources.Store(name, source)

	// Wrap the source in a Node.js-style module wrapper
	wrappedSource := "(function(exports, require, module, __filename, __dirname) {" + source + "\n})"

	program, err := goja.Compile(name, wrappedSource, true)
	if err != nil {
		panic(fmt.Errorf("failed to compile module %s: %w", name, err))
	}

	sharedRegistry.RegisterNativeModule(name, func(vm *goja.Runtime, module *goja.Object) {
		f, err := vm.RunProgram(program)
		if err != nil {
			panic(vm.NewGoError(fmt.Errorf("failed to execute module %s: %w", name, err)))
		}

		if call, ok := goja.AssertFunction(f); ok {
			jsExports := module.Get("exports")
			jsRequire := vm.Get("require")

			// func(exports, require, module, __filename, __dirname)
			_, err = call(jsExports, jsExports, jsRequire, module, vm.ToValue(name), vm.ToValue("."))
			if err != nil {
				panic(vm.NewGoError(fmt.Errorf("failed to run module %s: %w", name, err)))
			}
			callback(vm, module)
		}
	})
}

// moduleForFunctionSource returns the name of a registered module whose source
// contains the given function source verbatim, or "" if the function did not
// come from any known module (a self-contained extension function). Very short
// sources are not matched: a snippet like "function () {}" appears in every
// bundle and would mis-attribute.
func moduleForFunctionSource(fnSource string) string {
	if len(fnSource) < 16 {
		return ""
	}
	var names []string
	registeredModuleSources.Range(func(key, _ any) bool {
		names = append(names, key.(string))
		return true
	})
	sort.Strings(names) // deterministic attribution when several match
	for _, name := range names {
		src, _ := registeredModuleSources.Load(name)
		if s, ok := src.(string); ok && strings.Contains(s, fnSource) {
			return name
		}
	}
	return ""
}
