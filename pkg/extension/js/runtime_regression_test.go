package js

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/ext"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/miru-project/miru-core/proto/generate/proto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// runtimeEnv: temp DB, temp cookie jar and a server that echoes path + headers
func runtimeEnv(t *testing.T) *httptest.Server {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	network.Init()

	prevDB, prevClient := config.Global.Database, ext.GetEntClientForTest()
	ext.SetEntClientForTest(nil)
	config.Global.Database.Driver = "sqlite3"
	config.Global.Database.DBName = filepath.Join(t.TempDir(), "test.db")
	client := ext.EntClient()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Test", "yes")
		if r.URL.Path == "/missing" {
			w.WriteHeader(http.StatusNotFound)
		}
		fmt.Fprintf(w, "path=%s miru-url=%q", r.URL.Path, r.Header.Get("Miru-Url"))
	}))
	t.Cleanup(func() {
		srv.Close()
		client.Close()
		ext.SetEntClientForTest(prevClient)
		config.Global.Database = prevDB
	})
	return srv
}

func extSource(pkg, version, website, body string) string {
	return "// ==MiruExtension==\n// @name " + pkg + "\n// @package " + pkg + "\n// @apiVersion " + version +
		"\n// @webSite " + website + "\n// ==/MiruExtension==\n" + body
}

func installExt(t *testing.T, pkg, source string) *ExtApi {
	t.Helper()
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, pkg+".js"), []byte(source), 0644))
	ApiPkgCache.Remove(pkg)
	t.Cleanup(func() { ApiPkgCache.Remove(pkg) })
	InitRuntime(dir, AssetsFS)
	return waitForPkg(t, pkg)
}

// latestTitle fails the test instead of hanging it
func latestTitle(t *testing.T, pkg string) (string, error) {
	t.Helper()
	type result struct {
		title string
		err   error
	}
	done := make(chan result, 1)
	go func() {
		items, err := Latest[proto.ExtensionListItem](pkg, 1)
		if err != nil || len(items) == 0 {
			done <- result{err: err}
			return
		}
		done <- result{title: items[0].Title}
	}()
	select {
	case r := <-done:
		return r.title, r.err
	case <-time.After(20 * time.Second):
		t.Fatal("latest() hangs")
		return "", nil
	}
}

func TestRuntimeBehaviour(t *testing.T) {
	srv := runtimeEnv(t)
	row := func(expr string) string { return "return [{title: String(" + expr + "), url: 'u'}];" }
	cases := []struct{ name, version, body, want string }{
		{"sync load", "1", "load(){ this.a = 1 }\nasync latest(p){" + row("this.a") + "}", "1"},
		{"sync load", "2", "function load(){}\nasync function latest(p){" + row("'x'") + "}", "x"},
		{"sync latest", "2", "function latest(p){" + row("'x'") + "}", "x"},
		{"Miru.request", "1", "async latest(p){ const r = await Miru.request('/list');" + row("r") + "}", `path=/list miru-url=""`},
		{"Miru.request", "2", "async function latest(p){ const r = await Miru.request('/list');" + row("r") + "}", `path=/list miru-url=""`},
		{"Miru-Url overrides website, is not sent, options untouched", "1", "h = {'Miru-Url': '" + srv.URL + "/alt'};\nasync latest(p){ await this.request('/a', {headers: this.h}); const r = await this.request('/b', {headers: this.h});" + row("r") + "}", `path=/alt/b miru-url=""`},
		{"Miru-Url not sent by rawRequest", "2", "async function latest(p){ const r = await Miru.rawRequest('" + srv.URL + "/r', {headers: {'Miru-Url': 'x'}});" + row("r") + "}", `path=/r miru-url=""`},
		{"Miru-Url not sent by fetch", "2", "async function latest(p){ const r = await (await fetch('" + srv.URL + "/f', {headers: {'miru-url': 'x'}})).text();" + row("r") + "}", `path=/f miru-url=""`},
		{"openWebView survives restore", "2", "async function latest(p){" + row("typeof openWebView") + "}", "function"},
		{"arrow field", "1", "base = 'B';\nh = () => this.base;\nasync latest(p){" + row("this.h()") + "}", "B"},
		{"bound method", "1", "constructor(w){ super(w); this.h = this.h.bind(this) }\nh(){ return 'B' }\nasync latest(p){" + row("this.h()") + "}", "B"},
		{"instance of local class", "1", "async load(){ class C { get(){ return 'B' } } this.c = new C() }\nasync latest(p){" + row("this.c.get()") + "}", "B"},
		{"instance of global class", "2", "class C { constructor(){ this.n = 0 } get(){ return this.n } }\nvar c = new C();\nasync function load(){ c.n = 7 }\nasync function latest(p){" + row("c.get() + ':' + (c instanceof C)") + "}", "7:true"},
		{"closure", "2", "var api = (() => { let k = 'B'; return { n: 0, get(){ return k } } })();\nasync function load(){ api.n = 3 }\nasync function latest(p){" + row("api.get() + api.n") + "}", "B3"},
		{"deleted key stays deleted", "2", "var o = {a: 1, b: 2};\nasync function load(){ delete o.a }\nasync function latest(p){" + row("Object.keys(o)") + "}", "b"},
		{"array shrinks", "2", "var o = [1, 2, 3];\nasync function load(){ o.length = 1 }\nasync function latest(p){" + row("o") + "}", "1"},
		{"shared references", "1", "async load(){ this.a = {v: 1}; this.b = this.a; this.c = this.a; const d = new Date(5); this.d = [d, d] }\nasync latest(p){" + row("[this.a === this.b, this.b === this.c, this.d[0] === this.d[1]]") + "}", "true,true,true"},
		{"fetch response", "2", "async function latest(p){ const a = await fetch('" + srv.URL + "/f'), b = await fetch('" + srv.URL + "/missing');" + row("[a.ok, a.headers.get('x-test'), b.ok, b.status]") + "}", "true,yes,false,404"},
		{"base64", "2", "async function latest(p){" + row("[btoa('a'), atob('YQ=='), atob('YQ')]") + "}", "YQ==,a,a"},
		{"own error message", "2", "async function latest(p){ let m; try { await getSetting('nope') } catch (e) { m = e.message }" + row("m.includes('not found')") + "}", "true"},
	}
	for i, c := range cases {
		t.Run("v"+c.version+" "+c.name, func(t *testing.T) {
			pkg := fmt.Sprintf("behaviour%d", i)
			body := c.body
			if c.version == "1" {
				body = "export default class extends Extension {\n" + body + "\n}\n"
			}
			api := installExt(t, pkg, extSource(pkg, c.version, srv.URL, body))
			// twice: every call runs on a VM restored from the previous one
			for range 2 {
				got, err := latestTitle(t, pkg)
				require.NoError(t, err)
				assert.Equal(t, c.want, got)
			}
			assert.Empty(t, api.Ext.Error)
		})
	}
}

func TestV1ClassHeader(t *testing.T) {
	for i, source := range []string{
		"class A extends Extension { async latest(p) { return [{title: 'ok', url: 'u'}]; } }\n",
		"export default class A extends Extension {\nstatic v = 'ok';\nasync latest(p) { return [{title: A.v, url: 'u'}]; }\n}\n",
		"// class Old extends Extension {\nexport default class extends Extension\n{\nasync latest(p) { return [{title: 'ok', url: 'u'}]; }\n}\n",
	} {
		pkg := fmt.Sprintf("classheader%d", i)
		installExt(t, pkg, extSource(pkg, "1", "https://example.com", source))
		got, err := latestTitle(t, pkg)
		require.NoError(t, err, source)
		assert.Equal(t, "ok", got)
	}
}

// Android startup: latest() is requested as soon as the extension is listed and
// reads a setting that load() registers
func TestLatestWaitsForLoad(t *testing.T) {
	runtimeEnv(t)
	for i := range 20 {
		pkg := fmt.Sprintf("early%d", i)
		installExt(t, pkg, extSource(pkg, "1", "https://example.com",
			"export default class extends Extension {\nasync load() {\nawait new Promise(r => setTimeout(r, 20));\nawait this.registerSetting({title: 'url', key: 'baseurl', type: 'input', defaultValue: 'https://x'});\n}\n"+
				"async latest(p) { return [{title: await this.getSetting('baseurl'), url: 'u'}]; }\n}\n"))
		got, err := latestTitle(t, pkg)
		require.NoError(t, err)
		assert.Equal(t, "https://x", got)
	}
}

func TestErrorsAreReadable(t *testing.T) {
	runtimeEnv(t)
	installExt(t, "missingsetting", extSource("missingsetting", "2", "", "async function latest(p){ await getSetting('nope') }"))
	_, err := latestTitle(t, "missingsetting")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "getSetting nope")
	assert.NotContains(t, err.Error(), "native code")

	installExt(t, "brokensyntax", extSource("brokensyntax", "2", "", "async function latest(p){ ((( }"))
	_, err = latestTitle(t, "brokensyntax")
	require.Error(t, err)
	assert.Contains(t, err.Error(), "SyntaxError")
}

func TestUncachedExtensionLoadsOnDemand(t *testing.T) {
	installExt(t, "cold", extSource("cold", "2", "", "async function load(){ globalThis.l = 'loaded' }\nasync function latest(p){ return [{title: l, url: 'u'}] }"))
	for range 10 {
		ApiPkgCache.Remove("cold")
		got, err := latestTitle(t, "cold")
		require.NoError(t, err)
		assert.Equal(t, "loaded", got)
	}
}

func TestArgumentsAreNotCode(t *testing.T) {
	installExt(t, "quoting", extSource("quoting", "2", "", "async function search(k, p, f){ return [{title: k, url: String(f && f.c[0])}] }"))
	for _, kw := range []string{"it's", `a\b`, "'+Miru.pkg+'", "line\nbreak", "\u2028", "漢字"} {
		filter := &proto.FilterSelection{Selections: map[string]*proto.FilterSelectionValue{"c": {Values: []string{kw}}}}
		items, err := Search[proto.ExtensionListItem]("quoting", 1, kw, filter)
		require.NoError(t, err)
		assert.Equal(t, kw, items[0].Title)
		assert.Equal(t, kw, items[0].Url)
	}
}

func TestCallTimeoutReleasesExtension(t *testing.T) {
	prev := callTimeout
	t.Cleanup(func() { callTimeout = prev })
	installExt(t, "stuck", extSource("stuck", "2", "", "async function latest(p){ await new Promise(() => {}) }\nasync function detail(u){ while (true) {} }\nasync function search(){ return [{title: 'alive', url: 'u'}] }"))
	_, err := Search[proto.ExtensionListItem]("stuck", 1, "", nil)
	require.NoError(t, err)

	callTimeout = 300 * time.Millisecond
	_, err = latestTitle(t, "stuck")
	require.ErrorContains(t, err, "timed out")
	_, err = Detail[proto.ExtensionDetail]("stuck", "u")
	require.ErrorContains(t, err, "timed out")
	callTimeout = prev
	items, err := Search[proto.ExtensionListItem]("stuck", 1, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "alive", items[0].Title)
}

func TestReloadDuringCallDropsOldState(t *testing.T) {
	source := func(v string) string {
		return extSource("reloading", "2", "", strings.ReplaceAll("async function load(){ globalThis.st = 'V' }\nasync function latest(p){ await new Promise(r => setTimeout(r, 300)); return [{title: 'V-' + st, url: 'u'}] }", "V", v))
	}
	installExt(t, "reloading", source("old"))
	_, err := latestTitle(t, "reloading")
	require.NoError(t, err)
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = Latest[proto.ExtensionListItem]("reloading", 1)
	}()
	time.Sleep(100 * time.Millisecond)
	require.NoError(t, os.WriteFile(filepath.Join(ExtPath, "reloading.js"), []byte(source("new")), 0644))
	HandleReload("reloading")
	<-done
	got, err := latestTitle(t, "reloading")
	require.NoError(t, err)
	assert.Equal(t, "new-new", got)
}

// goja is not goroutine-safe: this used to crash the whole process
func TestParallelRequests(t *testing.T) {
	srv := runtimeEnv(t)
	installExt(t, "parallel", extSource("parallel", "2", srv.URL,
		"async function latest(p){ let n = 0; await Promise.all([...Array(40)].map(async () => { await Miru.request('/x'); for (let i = 0; i < 500; i++) n++ })); return [{title: String(n), url: 'u'}] }"))
	for range 5 {
		got, err := latestTitle(t, "parallel")
		require.NoError(t, err)
		assert.Equal(t, "20000", got)
	}
}

func TestRequestErrorsReachExtension(t *testing.T) {
	runtimeEnv(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var code int
		fmt.Sscanf(r.URL.Path, "/%d", &code)
		w.Header().Set("Retry-After", "7")
		w.WriteHeader(code)
		fmt.Fprint(w, "blocked")
	}))
	t.Cleanup(srv.Close)

	catching := func(call string) string {
		return "async function latest(p){ let x; try { x = 'no error: ' + await " + call + " } catch (e) { x = [e instanceof Error, e.name, e.status, e.body, e.headers.get('retry-after'), e.message] } return [{title: String(x), url: 'u'}] }"
	}
	check := func(pkg, body, want string) {
		t.Helper()
		installExt(t, pkg, extSource(pkg, "2", srv.URL, body))
		got, err := latestTitle(t, pkg)
		require.NoError(t, err)
		assert.Equal(t, want, got)
	}
	for _, code := range []int{400, 401, 403, 404, 429, 500, 502, 503} {
		url := fmt.Sprintf("%s/%d", srv.URL, code)
		want := fmt.Sprintf("true,HttpError,%d,blocked,7,HTTP %d %s: %s", code, code, http.StatusText(code), url)
		check(fmt.Sprintf("request%d", code), catching(fmt.Sprintf("Miru.request('/%d')", code)), want)
		check(fmt.Sprintf("raw%d", code), catching("Miru.rawRequest('"+url+"')"), want)
	}
	check("status200", catching("Miru.request('/200')"), "no error: blocked")

	installExt(t, "dead", extSource("dead", "2", srv.URL, catching("Miru.rawRequest('http://127.0.0.1:1/')")))
	got, err := latestTitle(t, "dead")
	require.NoError(t, err)
	assert.Contains(t, got, "true,NetworkError,0,,,network error: http://127.0.0.1:1/")

	// uncaught: the app gets the same message
	installExt(t, "uncaught403", extSource("uncaught403", "2", srv.URL, "async function latest(p){ await Miru.request('/403') }"))
	_, err = latestTitle(t, "uncaught403")
	require.EqualError(t, err, "HTTP 403 Forbidden: "+srv.URL+"/403")
}

// An extension that calls itself fails at once, instead of taking all memory
// until the call times out. Deep but finite calls and the next call are fine.
func TestEndlessRecursionFailsFast(t *testing.T) {
	installExt(t, "recursion", extSource("recursion", "2", "", "async function latest(p){ const again = () => 1 + again(); return again() }\nasync function search(){ const deep = (n) => n ? 1 + deep(n - 1) : 0; return [{title: String(deep(3000)), url: 'u'}] }"))
	start := time.Now()
	_, err := latestTitle(t, "recursion")
	require.ErrorContains(t, err, "RangeError: Maximum call stack size exceeded")
	assert.Less(t, time.Since(start), 20*time.Second)
	assert.Less(t, len(err.Error()), 500)
	items, err := Search[proto.ExtensionListItem]("recursion", 1, "", nil)
	require.NoError(t, err)
	assert.Equal(t, "3000", items[0].Title)
}
