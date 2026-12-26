package golang

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
)

// traceImport is the name the instrumented source imports the runtime under.
// It is outside the state capture's namespace, which refuses sources that
// already use it.
const traceImport = "miruTrace__rt"

// instrumentReturns wraps the error of every `return ..., err` in MiruTrace, so
// a returned error can report where in the extension it came from. It edits the
// text in place without adding lines, which keeps the positions of panics
// right. A source it cannot handle is returned unchanged.
func instrumentReturns(pkg, source, traceID string) string {
	if pkg == "" || traceID == "" || strings.Contains(source, traceImport) {
		return source
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, pkg+".go", source, parser.SkipObjectResolution)
	if err != nil {
		return source // the build reports the syntax error
	}

	edits := sourceEdits{fset: fset}
	eachFunc(file, func(fn string, typ *ast.FuncType, body *ast.BlockStmt) {
		results := errorResults(typ)
		ast.Inspect(body, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.FuncLit:
				return false // visited on its own
			case *ast.ReturnStmt:
				// `return f()` forwarding several results has no error
				// expression of its own to wrap.
				if results == 0 || len(n.Results) != results {
					return true
				}
				last := n.Results[results-1]
				if id, ok := last.(*ast.Ident); ok && id.Name == "nil" {
					return true
				}
				edits.insert(last.Pos(), fmt.Sprintf("%s.MiruTrace(%q, ", traceImport, traceID))
				edits.insert(last.End(), fmt.Sprintf(", %q, %q, %d)",
					file.Name.Name+"."+fn, pkg+".go", fset.Position(n.Pos()).Line))
			}
			return true
		})
	})
	if len(edits.list) == 0 {
		return source
	}
	edits.insert(file.Name.End(), fmt.Sprintf("; import %s %q", traceImport, miruRuntimePkgPath))
	return edits.apply(source)
}

// eachFunc visits every function of the file, closures included, under the
// name Go gives it in a stack trace: Search, its first closure Search.func1,
// and the first closure inside that one Search.func1.1.
func eachFunc(file *ast.File, visit func(name string, typ *ast.FuncType, body *ast.BlockStmt)) {
	var closures func(root ast.Node, prefix string)
	closures = func(root ast.Node, prefix string) {
		count := 0
		ast.Inspect(root, func(n ast.Node) bool {
			lit, ok := n.(*ast.FuncLit)
			if !ok {
				return true
			}
			count++
			name := prefix + strconv.Itoa(count)
			visit(name, lit.Type, lit.Body)
			closures(lit.Body, name+".")
			return false
		})
	}
	for _, decl := range file.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			if d.Body != nil {
				visit(d.Name.Name, d.Type, d.Body)
				closures(d.Body, d.Name.Name+".func")
			}
		case *ast.GenDecl:
			closures(d, "init.func") // package-level variables
		}
	}
}

// closureAt names the innermost closure of an extension containing line.
func closureAt(pkg string, line int) string {
	name := "func1"
	source, err := readExtensionPkgSource(pkg)
	if err != nil {
		return name
	}
	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, pkg+".go", source, parser.SkipObjectResolution)
	if err != nil {
		return name
	}
	eachFunc(file, func(fn string, _ *ast.FuncType, body *ast.BlockStmt) {
		// Outer closures are visited first, so the last match is the innermost.
		first, last := fset.Position(body.Pos()).Line, fset.Position(body.End()).Line
		if !strings.Contains(fn, ".") || line < first || line > last {
			return
		}
		// The closing line of a longer closure, "}()", is the call of it.
		if line < last || first == last {
			name = fn
		}
	})
	return name
}

// errorResults returns the number of results when the last one is an error,
// and 0 otherwise.
func errorResults(t *ast.FuncType) int {
	if t.Results == nil || len(t.Results.List) == 0 {
		return 0
	}
	last := t.Results.List[len(t.Results.List)-1]
	if id, ok := last.Type.(*ast.Ident); !ok || id.Name != "error" {
		return 0
	}
	return t.Results.NumFields()
}
