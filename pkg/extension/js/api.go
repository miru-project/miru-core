package js

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/dop251/goja_nodejs/eventloop"
	"github.com/miru-project/miru-core/pkg/db"
	"github.com/miru-project/miru-core/pkg/event"
	log "github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/miru-project/miru-core/proto/generate/proto"
)

// mapJSBodyOptions folds the JS-conventional body options into the network
// layer's request_body key: axios-style `data` (string sent as-is, any other
// JSON value encoded as JSON — the contract the original JavaScriptCore runtime
// served V1 extensions) and fetch-style `body` (string). An explicit
// request_body already present in opts always wins.
func mapJSBodyOptions(opts map[string]any) {
	if opts == nil {
		return
	}
	if _, explicit := opts["request_body"]; explicit {
		return
	}
	if v, has := opts["data"]; has {
		switch d := v.(type) {
		case string:
			opts["request_body"] = d
		default:
			if b, err := json.Marshal(d); err == nil {
				opts["request_body"] = string(b)
			}
		}
		return
	}
	if v, has := opts["body"]; has {
		if s, ok := v.(string); ok {
			opts["request_body"] = s
		}
	}
}

func (api *ExtApi) setFunction(vm *goja.Runtime, name string, fn any) {
	if e := vm.Set(name, fn); e != nil {
		log.Println("Error setting function:", api.Ext.Pkg, name, e)
	}
}

// throwIf raises err as a JS Error (readable e.message)
func throwIf(vm *goja.Runtime, action string, err error) {
	if err != nil {
		panic(vm.NewGoError(fmt.Errorf("%s: %w", action, err)))
	}
}

func (api *ExtApi) registerFunction(vm *goja.Runtime, loop *eventloop.EventLoop) {
	pkg := api.Ext.Pkg

	api.setFunction(vm, "registerSetting", func(call goja.FunctionCall) goja.Value {
		value, ok := call.Argument(0).Export().(map[string]any)
		if !ok {
			throwIf(vm, "registerSetting", errors.New("setting must be an object"))
		}
		throwIf(vm, "registerSetting", db.RegisterSetting(value, pkg))
		return goja.Undefined()
	})

	api.setFunction(vm, "getSetting", func(call goja.FunctionCall) goja.Value {
		key := call.Argument(0).String()
		setting, e := db.GetSetting(pkg, key)
		throwIf(vm, "getSetting "+key, e)
		return vm.ToValue(setting.Value)
	})

	// setSetting(key, value) or setSetting(pkg, key, value)
	api.setFunction(vm, "setSetting", func(call goja.FunctionCall) goja.Value {
		target, args := pkg, call.Arguments
		if len(args) > 2 {
			target, args = args[0].String(), args[1:]
		}
		if len(args) < 2 {
			throwIf(vm, "setSetting", errors.New("key and value are required"))
		}
		throwIf(vm, "setSetting", db.SetSetting(target, args[0].String(), args[1].String()))
		return goja.Undefined()
	})

	api.setFunction(vm, "getCookies", func(call goja.FunctionCall) any {
		cookie, e := network.GetCookies(call.Argument(0).String())
		throwIf(vm, "getCookies", e)
		return cookie
	})

	api.setFunction(vm, "setCookies", func(call goja.FunctionCall) goja.Value {
		cookies, ok := call.Argument(1).Export().([]any)
		if !ok {
			throwIf(vm, "setCookies", errors.New("cookies must be an array of strings"))
		}
		cookieStrs := make([]string, len(cookies))
		for i, c := range cookies {
			cookieStrs[i] = fmt.Sprint(c)
		}
		throwIf(vm, "setCookies", network.SetCookiesString(call.Argument(0).String(), cookieStrs))
		return goja.Undefined()
	})

	api.setFunction(vm, "btoa", func(call goja.FunctionCall) goja.Value {
		encoded, e := btoa(call.Argument(0).String())
		throwIf(vm, "btoa", e)
		return vm.ToValue(encoded)
	})
	api.setFunction(vm, "atob", func(call goja.FunctionCall) goja.Value {
		decoded, e := atob(call.Argument(0).String())
		throwIf(vm, "atob", e)
		return vm.ToValue(decoded)
	})

	api.setAsyncFunction(vm, loop, "jsRequest", func(call goja.FunctionCall) (hostWork, error) {
		url := strings.ReplaceAll(call.Argument(0).String(), "&amp;", "&")
		var options network.RequestOptions
		if opt := call.Argument(1).Export(); opt != nil {
			if m, ok := opt.(map[string]any); ok {
				mapJSBodyOptions(m)
			}
			data, e := json.Marshal(opt)
			if e != nil {
				return nil, fmt.Errorf("encode request options: %w", e)
			}
			if e := json.Unmarshal(data, &options); e != nil {
				return nil, fmt.Errorf("decode request options: %w", e)
			}
		}
		dropRuntimeHeaders(options.Headers)
		return func() (any, error) {
			start := time.Now()
			res, err := network.Request[string](url, &options, network.ReadAll)
			reportNetwork(pkg, url, &options, start, res.StatusCode, res.Headers, res.Body)
			if err != nil {
				return nil, networkError(url, err)
			}
			if err := statusError(url, res.StatusCode, res.Body, res.Headers); err != nil {
				return nil, err
			}
			return res.Body, nil
		}, nil
	})

	// openWebView(url, options): random real-browser identity, see
	// network.OpenWebview; options: headers, method, body, timeout, profile
	api.setAsyncFunction(vm, loop, "openWebView", func(call goja.FunctionCall) (hostWork, error) {
		url := strings.ReplaceAll(call.Argument(0).String(), "&amp;", "&")
		m, _ := call.Argument(1).Export().(map[string]any)
		options := requestOptionsFromJS(m)
		if v, ok := m["profile"].(string); ok && v != "" {
			options.TLSConfig = &network.TLSConfig{Profile: v}
		}
		return func() (any, error) {
			start := time.Now()
			res, identity, err := network.OpenWebview(url, &options)
			reportNetwork(pkg, url, &options, start, res.StatusCode, res.Headers, res.Body)
			if err != nil {
				return nil, networkError(url, err)
			}
			return map[string]any{
				"status":  res.StatusCode,
				"headers": res.Headers,
				"data":    res.Body,
				"identity": map[string]any{
					"profile":   identity.Profile,
					"userAgent": identity.UserAgent,
				},
			}, nil
		}, nil
	})
}

// dropRuntimeHeaders removes Miru-Url: it only tells request() which base URL
// to use and must never be sent to the site
func dropRuntimeHeaders(headers map[string]string) {
	for k := range headers {
		if strings.EqualFold(k, "Miru-Url") {
			delete(headers, k)
		}
	}
}

// requestOptionsFromJS reads the options shared by fetch and openWebView
func requestOptionsFromJS(m map[string]any) network.RequestOptions {
	options := network.RequestOptions{Headers: make(map[string]string), Method: "GET"}
	if v, ok := m["method"].(string); ok {
		options.Method = v
	}
	switch headers := m["headers"].(type) {
	case map[string]any:
		for k, v := range headers {
			options.Headers[k] = fmt.Sprint(v)
		}
	case map[string]string:
		for k, v := range headers {
			options.Headers[k] = v
		}
	}
	dropRuntimeHeaders(options.Headers)
	switch body := m["body"].(type) {
	case string:
		options.RequestBody = body
	case goja.ArrayBuffer:
		options.RequestBodyRaw = slices.Clone(body.Bytes())
	}
	switch v := m["timeout"].(type) {
	case float64:
		options.Timeout = int(v)
	case int64:
		options.Timeout = int(v)
	}
	return options
}

// reportNetwork feeds the dev-mode network panel
func reportNetwork(pkg, url string, options *network.RequestOptions, start time.Time, status int, headers map[string]string, body string) {
	if !event.GlobalBus.HasSubscribers() {
		return
	}
	ev := &proto.DevNetworkEvent{
		Package:         pkg,
		Url:             url,
		Method:          options.Method,
		Status:          int32(status),
		Duration:        time.Since(start).Milliseconds(),
		Timestamp:       time.Now().UnixMilli(),
		RequestHeaders:  fmt.Sprintf("%v", options.Headers),
		RequestBody:     options.RequestBody,
		ResponseHeaders: fmt.Sprintf("%v", headers),
		ResponseBody:    body,
	}
	go event.SendDevNetwork(ev)
}

// btoa: one byte per character, as in browsers
func btoa(s string) (string, error) {
	raw := make([]byte, 0, len(s))
	for _, r := range s {
		if r > 0xFF {
			return "", errors.New("string contains characters outside of the Latin1 range")
		}
		raw = append(raw, byte(r))
	}
	return base64.StdEncoding.EncodeToString(raw), nil
}

// atob: padding optional, whitespace ignored, one character per byte
func atob(s string) (string, error) {
	s = strings.TrimRight(strings.Join(strings.Fields(s), ""), "=")
	raw, err := base64.RawStdEncoding.DecodeString(s)
	if err != nil {
		return "", err
	}
	out := make([]rune, len(raw))
	for i, b := range raw {
		out[i] = rune(b)
	}
	return string(out), nil
}
