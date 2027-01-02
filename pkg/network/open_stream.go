package network

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"sync"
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
// and the TLS profile it carries.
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
	return openStream(ctx, http.MethodGet, rawURL, all, useTLSClient, profile)
}

// openStream sends one request and returns its response with the body unread.
func openStream(ctx context.Context, method, rawURL string, headers map[string]string, useTLSClient bool, profile string) (*http.Response, error) {
	patience := streamStallTimeout
	ctx, cancel := context.WithCancelCause(ctx)
	stall := time.AfterFunc(patience, func() {
		cancel(fmt.Errorf("no data received for %s", patience))
	})
	send := sendStream
	if useTLSClient {
		send = func(ctx context.Context, method, u string, h map[string]string) (*http.Response, error) {
			return sendTLSStream(ctx, method, u, h, profile)
		}
	}
	res, err := send(ctx, method, encodeNonASCIIRequestURI(rawURL), headers)
	if err != nil {
		stall.Stop()
		if cause := context.Cause(ctx); cause != nil {
			err = cause
		}
		cancel(nil)
		return nil, err
	}
	stall.Stop() // from here on it only runs while a read waits
	res.Body = &streamBody{ReadCloser: res.Body, ctx: ctx, cancel: cancel, stall: stall, patience: patience}
	return res, nil
}

// streamClient is shared so that the segments of a video reuse a connection.
// It belongs to one upstream proxy setting and is replaced with it.
var streamClient struct {
	sync.Mutex
	client *http.Client
	proxy  string
}

// sharedStreamClient uses net/http, because fasthttp's read timeout covers the
// whole body. It dials through the fasthttp client, which knows the user's
// proxy.
func sharedStreamClient(rawURL string) (*http.Client, error) {
	dialer, err := PrepareProxy(nil, rawURL)
	if err != nil {
		return nil, err
	}
	proxy := ""
	if dialer != defaultClient {
		proxy = getProxyURL(nil)
	}
	streamClient.Lock()
	defer streamClient.Unlock()
	if streamClient.client != nil && streamClient.proxy == proxy {
		return streamClient.client, nil
	}
	if streamClient.client != nil {
		streamClient.client.CloseIdleConnections()
	}
	streamClient.proxy = proxy
	streamClient.client = &http.Client{
		Jar: jar,
		Transport: &http.Transport{
			DialContext: func(_ context.Context, _, addr string) (net.Conn, error) {
				return dialer.Dial(addr)
			},
			TLSHandshakeTimeout: 15 * time.Second,
			MaxIdleConnsPerHost: 8,
			IdleConnTimeout:     30 * time.Second,
		},
	}
	return streamClient.client, nil
}

func sendStream(ctx context.Context, method, rawURL string, headers map[string]string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, rawURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", defaultUserAgent)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client, err := sharedStreamClient(rawURL)
	if err != nil {
		return nil, err
	}
	return client.Do(req)
}

// sendTLSStream sends the request with a browser's TLS fingerprint.
func sendTLSStream(ctx context.Context, method, rawURL string, headers map[string]string, profile string) (*http.Response, error) {
	option := &RequestOptions{Method: method, Headers: headers, TLSConfig: &TLSConfig{Profile: profile}}
	res, release, err := doTLS(ctx, rawURL, option)
	if err != nil {
		return nil, err
	}
	out := netHTTPResponseFromFhttp(res)
	out.ContentLength = res.ContentLength
	if res.Request != nil {
		out.Request = &http.Request{URL: res.Request.URL} // after redirects
	}
	out.Body = &tlsBody{ReadCloser: res.Body, ctx: ctx, release: release}
	return out, nil
}

// tlsBody gives the client back once the transfer ended.
type tlsBody struct {
	io.ReadCloser
	ctx     context.Context
	release func(failed bool)
	failed  bool
	once    sync.Once
}

func (b *tlsBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if err != nil && err != io.EOF && !wasCancelled(b.ctx) {
		b.failed = true
	}
	return n, err
}

func (b *tlsBody) Close() error {
	err := b.ReadCloser.Close()
	b.once.Do(func() { b.release(b.failed) })
	return err
}

// streamBody runs the stall timer while a read waits for the server and reports
// why the transfer was aborted instead of a bare "context canceled". A reader
// that takes its time, like a paused player, is no stall.
type streamBody struct {
	io.ReadCloser
	ctx    context.Context
	cancel context.CancelCauseFunc
	stall  *time.Timer

	patience time.Duration
}

func (b *streamBody) Read(p []byte) (int, error) {
	b.stall.Reset(b.patience)
	n, err := b.ReadCloser.Read(p)
	b.stall.Stop()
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
