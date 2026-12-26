package extension

import (
	"fmt"
	"strings"
)

// Frame is one call in the extension's own source.
type Frame struct {
	Func string // package-qualified, e.g. "royalroad.com.Search.func1"
	Pos  string // file and line, e.g. "royalroad.com.go:89"
}

// String renders the frame the way Go prints a stack. The arguments are not
// known, which Go writes as "(...)".
func (f Frame) String() string { return f.Func + "(...)\n\t" + f.Pos }

// TraceKind is how an extension failed.
type TraceKind int

const (
	Returned TraceKind = iota // it returned an error
	Panicked
	NotCompiled
)

// TraceError is a failure inside an extension. Error is only the message;
// Frames says where in the extension it happened, innermost call first, and
// is empty when the position is unknown.
type TraceError struct {
	Err    error
	Kind   TraceKind
	Frames []Frame
}

func (e *TraceError) Error() string { return strings.TrimSpace(e.Err.Error()) }
func (e *TraceError) Unwrap() error { return e.Err }

// maxFrames bounds a trace, so endless recursion stays readable.
const maxFrames = 32

// TraceLines renders the failure the way Go reports one of the same kind:
//
//	panic: message             # package
//	                           ./package.go:3:17: message
//	goroutine 1 [running]:
//	package.Func(...)
//		package.go:24
//
// A returned error has no counterpart in Go, so its header says what it is.
// It is empty when there are no frames.
func (e *TraceError) TraceLines() []string {
	if len(e.Frames) == 0 {
		return nil
	}
	var lines []string
	switch e.Kind {
	case NotCompiled:
		return []string{"# " + e.Frames[0].Func, "./" + e.Frames[0].Pos + ": " + e.Error()}
	case Panicked:
		lines = []string{"panic: " + e.Error(), "", "goroutine 1 [running]:"}
	default:
		lines = []string{"error: " + e.Error(), "", "goroutine 1 [returned error]:"}
	}
	for i, f := range e.Frames {
		if i == maxFrames {
			lines = append(lines, fmt.Sprintf("...%d frames elided...", len(e.Frames)-i))
			break
		}
		lines = append(lines, f.String())
	}
	return lines
}
