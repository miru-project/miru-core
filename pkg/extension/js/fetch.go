package js

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/miru-project/miru-core/pkg/network"
)

// maxRedirects is the limit of the fetch standard
const maxRedirects = 20

// fetchProgram is the web side of fetch (Headers, Request, Response, ...)
var fetchProgram = sync.OnceValues(func() (*goja.Program, error) {
	src, err := AssetsFS.ReadFile("assets/fetch.js")
	if err != nil {
		return nil, err
	}
	return goja.Compile("fetch.js", string(src), true)
})

func (api *ExtApi) initFetch(vm *goja.Runtime, loop *eventloop.EventLoop) error {
	pkg := api.Ext.Pkg

	// __fetch(url, options): host half of fetch()
	api.setAsyncFunction(vm, loop, "__fetch", func(call goja.FunctionCall) (hostWork, error) {
		target := call.Argument(0).String()
		opts, _ := call.Argument(1).Export().(map[string]any)
		redirect, _ := opts["redirect"].(string)

		options := requestOptionsFromJS(opts)
		mapJSBodyOptions(opts)
		if v, ok := opts["request_body"].(string); ok {
			options.RequestBody = v
		}
		if tls, ok := opts["tls_config"].(map[string]any); ok {
			cfg := &network.TLSConfig{DisableRedirect: true} // followed here
			cfg.Profile, _ = tls["profile"].(string)
			cfg.UserAgent, _ = tls["userAgent"].(string)
			cfg.InsecureSkipVerify, _ = tls["insecureSkipVerify"].(bool)
			options.TLSConfig = cfg
			if manual, _ := tls["disableRedirect"].(bool); manual {
				redirect = "manual"
			}
		}

		return func() (any, error) {
			res, finalURL, err := fetchFollowing(pkg, target, options, redirect)
			if err != nil {
				return nil, networkError(finalURL, err)
			}
			return map[string]any{
				"status":     res.StatusCode,
				"statusText": http.StatusText(res.StatusCode),
				"headers":    res.Headers,
				"data":       res.Body,
				"url":        finalURL,
				"redirected": finalURL != target,
				"bytes": func(goja.FunctionCall) goja.Value {
					return vm.ToValue(vm.NewArrayBuffer([]byte(res.Body)))
				},
			}, nil
		}, nil
	})

	program, err := fetchProgram()
	if err != nil {
		return err
	}
	v, err := vm.RunProgram(program)
	if err != nil {
		return err
	}
	install, ok := goja.AssertFunction(v)
	if !ok {
		return errors.New("fetch.js is not a function")
	}
	encode := func(s string) goja.ArrayBuffer { return vm.NewArrayBuffer([]byte(s)) }
	decode := func(b goja.ArrayBuffer) string { return strings.ToValidUTF8(string(b.Bytes()), "\uFFFD") }
	_, err = install(goja.Undefined(), vm.Get("__fetch"), vm.ToValue(encode), vm.ToValue(decode))
	return err
}

// fetchFollowing performs the request and follows redirects as the fetch
// standard does. Returns the URL that answered.
func fetchFollowing(pkg, target string, options network.RequestOptions, mode string) (network.Response[string], string, error) {
	for hops := 0; ; hops++ {
		start := time.Now()
		res, err := network.Request[string](target, &options, network.ReadAll)
		reportNetwork(pkg, target, &options, start, res.StatusCode, res.Headers, res.Body[:min(len(res.Body), 100<<10)])
		if err != nil {
			return res, target, err
		}
		location := redirectLocation(res)
		if location == "" || mode == "manual" {
			return res, target, nil
		}
		if mode == "error" {
			return res, target, fmt.Errorf("unexpected redirect to %s", location)
		}
		if hops == maxRedirects {
			return res, target, errors.New("too many redirects")
		}
		if target, err = followRedirect(target, location, res.StatusCode, &options); err != nil {
			return res, target, err
		}
	}
}

func redirectLocation(res network.Response[string]) string {
	switch res.StatusCode {
	case 301, 302, 303, 307, 308:
		for k, v := range res.Headers {
			if strings.EqualFold(k, "Location") {
				return v
			}
		}
	}
	return ""
}

// followRedirect resolves the next URL and adapts the request: a redirected
// form post becomes a GET, credentials never go to another origin.
func followRedirect(from, location string, status int, options *network.RequestOptions) (string, error) {
	base, err := url.Parse(from)
	if err != nil {
		return from, err
	}
	next, err := base.Parse(location)
	if err != nil {
		return from, err
	}
	if next.Scheme != "http" && next.Scheme != "https" {
		return from, fmt.Errorf("redirect to unsupported URL %s", location)
	}

	var drop []string
	if (status == 303 && options.Method != "HEAD") || (status <= 302 && options.Method == "POST") {
		options.Method = "GET"
		options.RequestBody, options.RequestBodyRaw = "", nil
		drop = append(drop, "Content-Type", "Content-Length", "Content-Encoding", "Content-Language", "Content-Location")
	}
	if next.Scheme != base.Scheme || next.Host != base.Host {
		drop = append(drop, "Authorization", "Cookie", "Host")
	}
	options.Headers = maps.Clone(options.Headers)
	maps.DeleteFunc(options.Headers, func(k, _ string) bool {
		for _, name := range drop {
			if strings.EqualFold(k, name) {
				return true
			}
		}
		return false
	})
	return next.String(), nil
}
