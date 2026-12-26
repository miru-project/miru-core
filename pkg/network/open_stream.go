package network

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"time"
)

// streamStallTimeout ends a transfer that has delivered nothing for this long.
// It restarts with every read, so it does not limit the size of a download.
var streamStallTimeout = 30 * time.Second

// OpenStream starts a GET request and returns the response with its body still
// unread, for files too large to hold in memory. Cancelling ctx aborts the
// transfer. The caller closes the body.
//
// A miru-core proxy URL is fetched from its target directly, with the headers
// and the TLS profile it carries: the proxy endpoint buffers whole responses.
func OpenStream(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	all := make(map[string]string, len(headers)+2)
	for k, v := range headers {
		all[http.CanonicalHeaderKey(k)] = v
	}
	useTLSClient, profile := false, ""
	if target, ok := ResolveProxyTarget(rawURL); ok {
		if u, err := url.Parse(rawURL); err == nil {
			q := u.Query()
			for k, v := range decodeProxyHeaders(q.Get(proxyHeadersParam)) {
				all[http.CanonicalHeaderKey(k)] = v
			}
			useTLSClient, profile = q.Get(proxyTLSParam) == "1", q.Get(proxyProfileParam)
		}
		rawURL = target
	}
	// Byte positions must be those of the file, not of a compressed copy.
	all["Accept-Encoding"] = "identity"

	ctx, cancel := context.WithCancelCause(ctx)
	stall := time.AfterFunc(streamStallTimeout, func() {
		cancel(fmt.Errorf("no data received for %s", streamStallTimeout))
	})
	send := sendStream
	if useTLSClient {
		send = func(ctx context.Context, u string, h map[string]string) (*http.Response, error) {
			return sendTLSStream(ctx, u, h, profile)
		}
	}
	res, err := send(ctx, encodeNonASCIIRequestURI(rawURL), all)
	if err != nil {
		stall.Stop()
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		cancel(nil)
		return nil, err
	}
	res.Body = &streamBody{ReadCloser: res.Body, ctx: ctx, cancel: cancel, stall: stall}
	return res, nil
}

// sendStream uses net/http, because fasthttp's read timeout covers the whole
// body. It dials through the fasthttp client, which knows the user's proxy.
func sendStream(ctx context.Context, rawURL string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	dialer, err := PrepareProxy(nil, rawURL)
	if err != nil {
		return nil, err
	}
	client := &http.Client{
		Jar: jar,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				return dialer.Dial(addr)
			},
			TLSHandshakeTimeout: 15 * time.Second,
			DisableKeepAlives:   true, // one request per client
		},
	}
	return client.Do(req)
}

// sendTLSStream sends the request with a browser's TLS fingerprint.
func sendTLSStream(ctx context.Context, rawURL string, headers map[string]string, profile string) (*http.Response, error) {
	option := &RequestOptions{Headers: headers, TLSConfig: &TLSConfig{Profile: profile}}
	client, req, err := newTLSRequest(rawURL, option, 0)
	if err != nil {
		return nil, err
	}
	res, err := client.Do(req.WithContext(ctx))
	if err != nil {
		return nil, err
	}
	out := netHTTPResponseFromFhttp(res)
	out.ContentLength = res.ContentLength
	return out, nil
}

// streamBody restarts the stall timer on every read and reports why the
// transfer was aborted instead of a bare "context canceled".
type streamBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  *time.Timer
}

func (b *streamBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.stall.Reset(streamStallTimeout)
	}
	if err != nil && err != io.EOF {
		if cause := context.Cause(b.ctx); cause != nil {
			err = cause
		}
	}
	return n, err
}

func (b *streamBody) Close() error {
	b.stall.Stop()
	err := b.ReadCloser.Close()
	b.cancel(nil)
	return err
}
