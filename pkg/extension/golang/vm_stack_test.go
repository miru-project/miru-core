package golang

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/miru-project/miru-core/pkg/extension"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// frames returns the trace of an extension failure, one "func pos" per call.
func frames(t *testing.T, err error) []string {
	t.Helper()
	var traced *extension.TraceError
	require.ErrorAs(t, err, &traced)
	trace := strings.Join(traced.TraceLines(), "\n")
	assert.NotContains(t, trace, "miru-core", "the core's Go stack must not appear")
	out := []string{}
	for _, f := range traced.Frames {
		out = append(out, f.Func+" "+f.Pos)
	}
	return out
}

// A compile error points at the extension's own file and line.
func TestScriggoBuildErrorPointsAtSource(t *testing.T) {
	_, err := NewScriggoVM(nil).Compile("badext", "bad", "package badext\n\nfunc Search() { undefinedCall() }\n")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "undefinedCall")
	assert.Equal(t, []string{"badext badext.go:3:17"}, frames(t, err))
}

// errorsSrc fails in each way an extension can. The package variable turns the
// state capture on, which also rewrites the source; the traces must still show
// the lines below.
const errorsSrc = `package errorsext

import (
	"errors"
	"fmt"
	sdk "github.com/miru-project/miru-core/pkg/extension/golang/sdk"
)

var calls = 0

func get(url string) (string, error) {
	body, _, e := sdk.Fetch(url, "GET", nil, "", nil)
	if e != "" {
		return "", errors.New(e) // line 14
	}
	return body, nil
}

func Search(pkg string, kw string, page int, f sdk.Filter) ([]sdk.ExtensionListItem, error) {
	calls++
	if kw == "ok" {
		return nil, nil
	}
	if kw == "index" {
		a := []string{}
		_ = a[page] // line 26
	}
	if kw == "closure" {
		func() { panic("in closure") }() // line 29
	}
	_, err := get(kw)
	if page == 2 {
		panic(err) // line 33
	}
	if page == 3 {
		return nil, fmt.Errorf("search: %w", err) // line 36
	}
	return nil, err // line 38
}
`

func TestExtensionErrorsShowExtensionLines(t *testing.T) {
	network.Init()
	server := httptest.NewServer(http.NotFoundHandler())
	defer server.Close()
	writeExtensionSource(t, "errorsext", errorsSrc)

	_, err := Search("errorsext", 1, "ok", nil)
	require.NoError(t, err)

	const inGet = "errorsext.get errorsext.go:14"
	for _, tc := range []struct {
		name, kw, message string
		page              int
		frames            []string
	}{
		{"returned", server.URL, "HTTP 404 Not Found", 1, []string{inGet, "errorsext.Search errorsext.go:38"}},
		{"panicked", server.URL, "HTTP 404 Not Found", 2, []string{inGet, "errorsext.Search errorsext.go:33"}},
		{"wrapped", server.URL, "search: HTTP 404 Not Found", 3, []string{inGet, "errorsext.Search errorsext.go:36"}},
		{"runtime", "index", "runtime error: index out of range [1] with length 0", 1, []string{"errorsext.Search errorsext.go:26"}},
		{"closure", "closure", "in closure", 1, []string{"errorsext.Search.func1 errorsext.go:29", "errorsext.Search errorsext.go:29"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := Search("errorsext", tc.page, tc.kw, nil)
			require.Error(t, err)
			assert.Equal(t, tc.message, err.Error())
			assert.Equal(t, tc.frames, frames(t, err))
		})
	}
}

// stackTraceSrc is a Go/Scriggo extension whose exported entry point (Latest)
// calls a private helper (middle), which calls another private helper
// (innerBoom) that panics. This gives us a multi-level inner call chain inside
// the extension:
//
//	Latest -> middle -> innerBoom -> panic("boom in innerBoom")
//
// The Load hook seeds a package variable (captured automatically by the
// host), mirroring what real stateful extensions do.
const stackTraceSrc = `
// ==MiruExtension==
// @name Stack Trace Test
// @package stacktraceext
// @apiVersion 2
package stacktraceext

import (
	sdk "github.com/miru-project/miru-core/pkg/extension/golang/sdk"
)

var seeded string

func innerBoom() string {
	panic("boom in innerBoom")
}

func middle() string {
	return innerBoom()
}

func Load() {
	seeded = "v"
}

func Latest(pkg string, page int) ([]sdk.ExtensionListItem, error) {
	_ = middle()
	return nil, nil
}
`

// TestGolangExtensionPanicShowsInnerCallChain proves the requirement that when a
// Go extension panics, the returned error's stack trace enumerates the
// extension's OWN inner function call chain (Latest -> middle -> innerBoom),
// instead of only showing the surrounding host goroutine frames. The test runs
// the real endpoint (Latest) so it exercises the full path: runtime.Call ->
// scriggo Program.Call -> interpreter -> panic, and back out as a
// *scriggo.PanicError carrying the captured interpreter stack.
func TestGolangExtensionPanicShowsInnerCallChain(t *testing.T) {
	writeExtensionSource(t, "stacktraceext", stackTraceSrc)
	LoadExtensions() // runs Load once, seeding the cache

	_, err := Latest("stacktraceext", 1)
	require.Error(t, err, "expected the extension panic to surface as an error")

	assert.Equal(t, "boom in innerBoom", err.Error())
	assert.Equal(t, []string{
		"stacktraceext.innerBoom stacktraceext.go:15",
		"stacktraceext.middle stacktraceext.go:19",
		"stacktraceext.Latest stacktraceext.go:27",
	}, frames(t, err))
}

// The rendered trace reads like the one of a Go program.
func TestTraceLooksLikeGo(t *testing.T) {
	writeExtensionSource(t, "goext", `package goext

import "errors"

func each(f func(int) error) error { return f(1) }

func Latest(pkg string, page int) ([]string, error) {
	first := func() {}
	first()
	if page == 1 {
		each(func(i int) error {
			func() {
				panic("boom")
			}()
			return nil
		})
	}
	return nil, each(func(i int) error {
		return errors.New("no items")
	})
}
`)
	render := func(err error) string {
		var traced *extension.TraceError
		require.ErrorAs(t, err, &traced)
		return strings.Join(traced.TraceLines(), "\n")
	}

	_, err := Latest("goext", 1)
	assert.Equal(t, `panic: boom

goroutine 1 [running]:
goext.Latest.func2.1(...)
	goext.go:13
goext.Latest.func2(...)
	goext.go:14
goext.each(...)
	goext.go:5
goext.Latest(...)
	goext.go:11`, render(err))

	_, err = Latest("goext", 2)
	assert.Equal(t, `error: no items

goroutine 1 [returned error]:
goext.Latest.func3(...)
	goext.go:19
goext.each(...)
	goext.go:5
goext.Latest(...)
	goext.go:18`, render(err))

	_, err = NewScriggoVM(nil).Compile("badext", "bad", "package badext\n\nfunc Search() { undefinedCall() }\n")
	assert.Equal(t, "# badext\n./badext.go:3:17: undefined: undefinedCall", render(err))
}
