package runtime

import (
	"errors"
	"reflect"
	"strconv"
	"sync"

	"github.com/miru-project/miru-core/pkg/extension"
)

// errorTraces holds, per running call, the return statements each error passed
// through. Go errors carry no stack, so the host records one: it instruments
// `return ..., err` with MiruTrace (see pkg/extension/golang/trace_returns.go).
var errorTraces sync.Map // call id -> *errorTrace

type errorTrace struct {
	mu     sync.Mutex
	frames map[error][]extension.Frame
}

// StartTrace begins recording for one call; EndTrace drops it.
func StartTrace(id string) {
	errorTraces.Store(id, &errorTrace{frames: map[error][]extension.Frame{}})
}

// EndTrace drops everything recorded for the call.
func EndTrace(id string) { errorTraces.Delete(id) }

// MiruTrace records that err was returned from fn at pos, and returns err
// itself so comparisons in the extension keep working. Generated code calls
// it; extensions do not.
func MiruTrace(id string, err error, fn, file string, line int) error {
	if err == nil || !reflect.TypeOf(err).Comparable() {
		return err
	}
	if v, ok := errorTraces.Load(id); ok {
		t := v.(*errorTrace)
		t.mu.Lock()
		defer t.mu.Unlock()
		t.frames[err] = append(t.frames[err], extension.Frame{
			Func: fn,
			Pos:  file + ":" + strconv.Itoa(line),
		})
	}
	return err
}

// TraceOf returns the frames recorded for err, innermost first. An error
// wrapped with %w starts with the frames of the error inside it.
func TraceOf(id string, err error) []extension.Frame {
	v, ok := errorTraces.Load(id)
	if !ok {
		return nil
	}
	t := v.(*errorTrace)
	t.mu.Lock()
	defer t.mu.Unlock()
	var frames []extension.Frame
	for ; err != nil; err = errors.Unwrap(err) {
		if reflect.TypeOf(err).Comparable() {
			frames = append(append([]extension.Frame{}, t.frames[err]...), frames...)
		}
	}
	return frames
}
