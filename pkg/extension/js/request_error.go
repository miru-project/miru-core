package js

import (
	"errors"
	"fmt"
	"net/http"

	"github.com/dop251/goja"
)

// requestError is a failed request. Extensions see an Error with name
// ("HttpError" | "NetworkError"), url, status (0 = no response), body, headers.
type requestError struct {
	url     string
	status  int
	body    string
	headers map[string]string
	err     error // connection failure, nil for an HTTP status
}

func (e *requestError) Error() string {
	if e.err != nil {
		return fmt.Sprintf("network error: %s: %v", e.url, e.err)
	}
	return fmt.Sprintf("HTTP %d %s: %s", e.status, http.StatusText(e.status), e.url)
}

func (e *requestError) Unwrap() error { return e.err }

func (e *requestError) name() string {
	if e.err != nil {
		return "NetworkError"
	}
	return "HttpError"
}

// networkError wraps a connection failure, nil stays nil
func networkError(url string, err error) error {
	if err == nil {
		return nil
	}
	return &requestError{url: url, err: err}
}

// statusError reports 4xx and 5xx responses
func statusError(url string, status int, body string, headers map[string]string) error {
	if status < 400 {
		return nil
	}
	return &requestError{url: url, status: status, body: body, headers: headers}
}

// hostError converts a host failure to a JS Error
func hostError(vm *goja.Runtime, err error) *goja.Object {
	o := vm.NewGoError(err)
	var re *requestError
	if errors.As(err, &re) {
		o.Set("name", re.name())
		o.Set("url", re.url)
		o.Set("status", re.status)
		o.Set("body", re.body)
		if headers, err := vm.New(vm.Get("Headers"), vm.ToValue(re.headers)); err == nil {
			o.Set("headers", headers)
		}
	}
	return o
}
