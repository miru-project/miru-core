package golang

import (
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/miru-project/miru-core/pkg/extension"
	"github.com/miru-project/miru-core/pkg/extension/golang/runtime"
	"github.com/open2b/scriggo"
	"github.com/open2b/scriggo/native"
)

var packages native.Packages

// traceError turns a failure of the Scriggo VM into an [extension.TraceError]
// holding the extension's own frames. The core's Go stack is never used: it
// only shows the interpreter, not the extension.
//
// pkg names the source file. traceID finds the returns recorded for this call,
// and is empty when none were.
func traceError(pkg, traceID string, err error) error {
	if err == nil {
		return nil
	}
	var traced *extension.TraceError
	if errors.As(err, &traced) {
		return err
	}
	file := pkg + ".go"
	if pkg == "" {
		file = "main.go"
	}

	var buildErr *scriggo.BuildError
	if errors.As(err, &buildErr) {
		return &extension.TraceError{
			Err:  errors.New(buildErr.Message()),
			Kind: extension.NotCompiled,
			Frames: []extension.Frame{{
				Func: pkg,
				Pos:  fmt.Sprintf("%s:%d:%d", file, buildErr.Position().Line, buildErr.Position().Column),
			}},
		}
	}

	var panicErr *scriggo.PanicError
	if errors.As(err, &panicErr) {
		var frames []extension.Frame
		if cause, ok := panicErr.Message().(error); ok {
			frames = runtime.TraceOf(traceID, cause)
		}
		return &extension.TraceError{
			Err:    err,
			Kind:   extension.Panicked,
			Frames: append(frames, panicFrames(panicErr, pkg, file)...),
		}
	}
	return &extension.TraceError{Err: err, Frames: runtime.TraceOf(traceID, err)}
}

// panicFrames parses the interpreter's stack, a header line followed by pairs
// of "pkg.Func()" and "\tpkg:line", innermost first.
func panicFrames(p *scriggo.PanicError, pkg, file string) []extension.Frame {
	lines := strings.Split(p.Stack(), "\n")
	var frames []extension.Frame
	for i := 1; i+1 < len(lines); i += 2 {
		fn := strings.TrimSuffix(lines[i], "()")
		line := lines[i+1][strings.LastIndex(lines[i+1], ":")+1:]
		if n, err := strconv.Atoi(line); err != nil || n == 0 {
			// The interpreter keeps no line for some instructions.
			line = "?"
			if pos := p.Position(); i == 1 && pos.Line > 0 {
				line = strconv.Itoa(pos.Line)
			}
		}
		if strings.HasSuffix(fn, ".") { // the interpreter does not name closures
			n, _ := strconv.Atoi(line)
			fn += closureAt(pkg, n)
		}
		frames = append(frames, extension.Frame{Func: fn, Pos: file + ":" + line})
	}
	return frames
}

// VM is the Scriggo/Go-subset extension runtime.
type VM interface {
	// Compile compiles extension source code for the given extension package.
	// When pkg is non-empty, the per-package native packages map is used so
	// host primitives (fmt.Print / Fetch) are tagged with the correct package
	// for the dev dashboard. When pkg is empty the global packages map is left
	// untouched.
	Compile(pkg string, name string, source any) (*Program, error)
	// Run executes a compiled program.
	Run(*Program, *scriggo.RunOptions) (Value, error)
}

// Program represents compiled Scriggo code.
type Program struct {
	program *scriggo.Program
}

// Value is a generic Scriggo value.
type Value any

// toAny converts a slice of Value to a slice of any so it can be passed to the
// underlying Scriggo Program.Call method (which takes []any).
func toAny(values []Value) []any {
	args := make([]any, len(values))
	for i, v := range values {
		args[i] = v
	}
	return args
}

// Runtime is the Scriggo runtime environment.
type Runtime struct {
	vm VM

	// program is the compiled program of the extension loaded with
	// LoadExtension. It is kept so that specific functions exported by the
	// extension can be invoked later with Call.
	program *Program

	// pkg is the loaded extension, for naming its file in traces.
	pkg string
}

// NewRuntime creates a new Scriggo runtime.
func NewRuntime(vm VM) *Runtime {
	return &Runtime{vm: vm}
}

// LoadExtension loads a Scriggo extension into the runtime.
//
// The extension is built with "Load" as its entry point: the Load function
// declared in the extension source is run once (via Run) to set up and extend
// the runtime. The compiled program is kept in the runtime so that the
// specific functions exported by the extension can later be invoked with Call,
// using the local Scriggo build that supports calling a function by name.
func (r *Runtime) LoadExtension(ext *extension.Extension) error {
	if ext == nil {
		return errors.New("extension is nil")
	}

	extPath := filepath.Join(ExtensionDir, ext.Pkg+".go")
	source, err := os.ReadFile(extPath)
	if err != nil {
		return fmt.Errorf("read extension source %s: %w", extPath, err)
	}

	prog, err := r.vm.Compile(ext.Pkg, ext.Name, string(source))
	if err != nil {
		return fmt.Errorf("compile extension %s: %w", ext.Name, err)
	}

	apiVersion := ext.ApiVersion
	if apiVersion == "" {
		apiVersion = "1"
	}
	log.Printf("Extension loaded (V%s) [GO]: %s %s", apiVersion, ext.Name, ext.Pkg)

	// Run the Load entry point once. Load takes no arguments, exactly mirroring
	// the JavaScript runtime's load() hook. Any cross-call state an extension
	// wants to seed here lives in its PACKAGE-LEVEL VARIABLES, which the host
	// captures after every call and restores before the next one (automatic
	// state capture -- see state_capture.go). Extensions
	// that do not declare Load are skipped and loaded lazily on the first
	// request instead.
	if _, err := prog.program.Call("Load"); err != nil {
		return err
	}

	r.program = prog
	r.pkg = ext.Pkg
	return nil
}

// Call invokes a function exported by the loaded extension on the Scriggo
// runtime. It relies on the local Scriggo build's Program.Call method, which
// looks up the function by name and evaluates it with the given arguments.
//
// Call must be preceded by LoadExtension; otherwise it returns an error.
func (r *Runtime) Call(name string, args ...Value) (Value, error) {
	if r.program == nil || r.program.program == nil {
		return nil, errors.New("no extension loaded; call LoadExtension first")
	}
	res, err := r.program.program.Call(name, toAny(args)...)
	if err != nil {
		return nil, traceError(r.pkg, "", err)
	}
	if len(res) == 0 {
		return nil, nil
	}
	return res[0], nil
}

// ScriggoVM implements the VM interface using Scriggo.
type ScriggoVM struct {
	scriggoFile *Scriggofile
}

// NewScriggoVM creates a new Scriggo VM.
func NewScriggoVM(scriggoFile *Scriggofile) *ScriggoVM {
	return &ScriggoVM{
		scriggoFile: scriggoFile,
	}
}

// Compile compiles extension source code using Scriggo.
//
// It builds directly from the source in memory. scriggo.Files is an fs.FS
// backed by a map, and scriggo.Build compiles entirely in memory, so there is
// no need to materialize a temporary directory or file on disk.
//
// Before building, the source is instrumented for AUTOMATIC state capture
// (state_capture.go): entry points are bracketed with a persisted-variable
// load/save so package-level state survives the per-call VM recycling, the
// same way the JavaScript runtime snapshots its state. If the instrumented
// build fails for any reason, the original source is built instead, so
// instrumentation can never break a working extension.
//
// When pkg is non-empty the per-package native packages map is used so host
// primitives (fmt.Print / Fetch) emit dev-dashboard events tagged with the
// correct package. When pkg is empty the global packages map is used as-is.
func (v *ScriggoVM) Compile(pkg string, name string, source any) (*Program, error) {
	return v.compile(pkg, source, "")
}

// compile is Compile with the returned errors of the call traceID recorded
// (trace_returns.go); an empty traceID records none.
func (v *ScriggoVM) compile(pkg string, source any, traceID string) (*Program, error) {
	var fsys scriggo.Files
	switch s := source.(type) {
	case string:
		fsys = scriggo.Files{"main.go": []byte(s)}
		traced := instrumentReturns(pkg, s, traceID)
		for _, instrumented := range []string{
			instrumentStateCapture(pkg, traced),
			instrumentStateCapture(pkg, s),
		} {
			if instrumented == s || instrumented == string(fsys["main.go"]) {
				continue
			}
			fsys["main.go"] = []byte(instrumented)
			p, err := v.build(fsys, pkg)
			if err == nil {
				return &Program{program: p}, nil
			}
			log.Println("instrumented build failed for", pkg, "- trying with less:", err)
		}
		fsys["main.go"] = []byte(s)
	case scriggo.Files:
		fsys = s
	default:
		return nil, fmt.Errorf("unsupported source type %T", source)
	}

	p, err := v.build(fsys, pkg)
	if err != nil {
		return nil, traceError(pkg, traceID, err)
	}
	return &Program{program: p}, nil
}

// build runs scriggo.Build with the per-package native packages map.
func (v *ScriggoVM) build(fsys scriggo.Files, pkg string) (*scriggo.Program, error) {
	pkgs := packagesForPkg(pkg)
	return scriggo.Build(fsys, &scriggo.BuildOptions{Packages: pkgs})
}

// Run executes a compiled Scriggo program.
func (v *ScriggoVM) Run(p *Program, opts *scriggo.RunOptions) (Value, error) {
	if p == nil || p.program == nil {
		return nil, errors.New("program is nil")
	}

	options := &scriggo.RunOptions{}
	if opts != nil {
		options = opts
	}

	if err := p.program.Run(options); err != nil {
		return nil, traceError("", "", err)
	}

	return nil, nil
}

// Scriggofile represents the Scriggo configuration file.
type Scriggofile struct {
	// Packages lists allowed native packages.
	Packages []string `json:"packages"`
}
