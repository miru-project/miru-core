package js

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Plain browser code must behave as it does in a browser
func TestFetchStandard(t *testing.T) {
	runtimeEnv(t)
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "auth=%q keep=%q", r.Header.Get("Authorization"), r.Header.Get("X-Keep"))
	}))
	t.Cleanup(other.Close)
	mux := http.NewServeMux()
	mux.HandleFunc("/json", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"a":[1,2]}`)
	})
	mux.HandleFunc("/bin", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte{0, 255, 128, 7}) })
	mux.HandleFunc("/echo", func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		fmt.Fprintf(w, "%s|%s|%x", r.Method, r.Header.Get("Content-Type"), body)
	})
	mux.HandleFunc("/404", func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404); fmt.Fprint(w, "nope") })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, r *http.Request) { time.Sleep(2 * time.Second) })
	mux.HandleFunc("/loop", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/loop", 302) })
	mux.HandleFunc("/other", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, other.URL, 302) })
	for _, code := range []int{302, 307} {
		mux.HandleFunc(fmt.Sprintf("/to%d", code), func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "echo", code) })
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	cases := []struct{ name, code, want string }{
		{"json", `const r = await fetch(U + "/json"); const j = await r.json(); return [r.ok, r.status, r.url === U + "/json", r.redirected, r instanceof Response, j.a.length]`, "true,200,true,false,true,2"},
		{"then chain", `return await fetch(U + "/json").then(r => r.json()).then(j => j.a[1])`, "2"},
		{"URL object", `return (await fetch(new URL("/json", U))).status`, "200"},
		{"404 is not an exception", `const r = await fetch(U + "/404"); return [r.ok, r.status, r.statusText, await r.text()]`, "false,404,Not Found,nope"},
		{"binary", `const r = await fetch(U + "/bin"); return new Uint8Array(await r.arrayBuffer())`, "0,255,128,7"},
		{"body read once", `const r = await fetch(U + "/json"), c = r.clone(); await r.text(); try { await r.json() } catch (e) { return [e.name, r.bodyUsed, (await c.json()).a[0]] }`, "TypeError,true,1"},
		{"headers", `const h = new Headers({ "X-A": "1" }); h.append("x-a", "2"); h.set("B", "3"); return [h.get("X-a"), h.get("no") === null, h.has("b"), JSON.stringify([...h]), Object.keys(Object.fromEntries(h))]`, `1, 2,true,true,[["b","3"],["x-a","1, 2"]],b,x-a`},
		{"response headers", `const r = await fetch(U + "/json"); return r.headers.get("content-type")`, "application/json"},
		{"post string", `return await (await fetch(U + "/echo", { method: "post", headers: new Headers({ "content-type": "text/x" }), body: "hé" })).text()`, "POST|text/x|68c3a9"},
		{"post form", `return await (await fetch(U + "/echo", { method: "POST", body: new URLSearchParams({ a: "1 2" }) })).text()`, "POST|application/x-www-form-urlencoded;charset=UTF-8|613d312b32"},
		{"post bytes", `return await (await fetch(U + "/echo", { method: "PUT", headers: { "content-type": "b" }, body: new Uint8Array([0, 255]) })).text()`, "PUT|b|00ff"},
		{"Request", `const q = new Request(U + "/echo", { method: "POST", headers: { "Content-Type": "q" }, body: "x" }); return [q.method, q.headers.get("content-type"), await (await fetch(q)).text()]`, "POST,q,POST|q|78"},
		{"GET with body", `try { await fetch(U, { body: "x" }) } catch (e) { return e.name }`, "TypeError"},
		{"302 turns POST into GET", `const r = await fetch(U + "/to302", { method: "POST", body: "x", headers: { "content-type": "c" } }); return [r.redirected, r.url === U + "/echo", await r.text()]`, "true,true,GET||"},
		{"307 keeps POST", `return await (await fetch(U + "/to307", { method: "POST", body: "x", headers: { "content-type": "c" } })).text()`, "POST|c|78"},
		{"redirect manual", `const r = await fetch(U + "/to302", { redirect: "manual" }); return [r.status, r.headers.get("location")]`, "302,/echo"},
		{"redirect error", `try { await fetch(U + "/to302", { redirect: "error" }) } catch (e) { return e.name }`, "TypeError"},
		{"redirect loop", `try { await fetch(U + "/loop") } catch (e) { return [e.name, e.message.includes("too many redirects")] }`, "TypeError,true"},
		{"credentials stay on origin", `return await (await fetch(U + "/other", { headers: { Authorization: "secret", "X-Keep": "1" } })).text()`, `auth="" keep="1"`},
		{"network failure", `try { await fetch("http://127.0.0.1:1/") } catch (e) { return [e instanceof TypeError, e.cause.name] }`, "true,NetworkError"},
		{"abort", `const c = new AbortController(); setTimeout(() => c.abort(), 50); const t = Date.now(); try { await fetch(U + "/slow", { signal: c.signal }) } catch (e) { return [e.name, c.signal.aborted, Date.now() - t < 1000] }`, "AbortError,true,true"},
		{"AbortSignal.timeout", `const t = Date.now(); try { await fetch(U + "/slow", { signal: AbortSignal.timeout(50) }) } catch (e) { return [e.name, Date.now() - t < 1000] }`, "TimeoutError,true"},
		{"Response.json", `const r = Response.json({ a: 1 }, { status: 201 }); return [r.status, r.headers.get("content-type"), (await r.json()).a]`, "201,application/json,1"},
	}
	for i, c := range cases {
		for _, version := range []string{"1", "2"} {
			t.Run("v"+version+" "+c.name, func(t *testing.T) {
				pkg := fmt.Sprintf("std%d", i)
				body := "async function run() { const U = '" + srv.URL + "'; " + c.code + " }\n"
				latest := "async latest(p) { return [{title: String(await run()), url: 'u'}] }"
				if version == "1" {
					body += "export default class extends Extension {\n" + latest + "\n}\n"
				} else {
					body += strings.Replace(latest, "async latest", "async function latest", 1)
				}
				installExt(t, pkg, extSource(pkg, version, srv.URL, body))
				for range 2 {
					got, err := latestTitle(t, pkg)
					require.NoError(t, err)
					assert.Equal(t, c.want, got)
				}
			})
		}
	}

	installExt(t, "stduncaught", extSource("stduncaught", "2", "", "async function latest(){ await fetch('http://127.0.0.1:1/') }"))
	_, err := latestTitle(t, "stduncaught")
	require.ErrorContains(t, err, "network error: http://127.0.0.1:1/")
}
