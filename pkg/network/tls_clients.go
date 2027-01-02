package network

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"sync"
	"time"

	fhttp "github.com/bogdanfinn/fhttp"
	tls_client "github.com/bogdanfinn/tls-client"
	tls_profiles "github.com/bogdanfinn/tls-client/profiles"
)

const maxTLSClients = 64

// tlsClientKey is what a tls-client is built from, plus the host: the client
// holds one lock during a handshake, whatever the host, so a slow site would
// hold up all the others.
type tlsClientKey struct {
	origin     string
	profile    string
	proxy      string
	noRedirect bool
	insecure   bool
}

type tlsClientEntry struct {
	client tls_client.HttpClient
	used   time.Time
}

// tlsClients keeps the browser-impersonating clients, and with them their open
// connections, between requests.
var tlsClients = struct {
	sync.Mutex
	entries map[tlsClientKey]*tlsClientEntry
}{entries: make(map[tlsClientKey]*tlsClientEntry)}

func newTLSClientKey(requrl string, option *RequestOptions) (tlsClientKey, error) {
	u, err := url.Parse(requrl)
	if err != nil {
		return tlsClientKey{}, err
	}
	key := tlsClientKey{
		origin:     strings.ToLower(u.Scheme + "://" + u.Host),
		profile:    option.TLSConfig.Profile,
		noRedirect: option.TLSConfig.DisableRedirect,
		insecure:   option.TLSConfig.InsecureSkipVerify,
	}
	if proxy := getProxyURL(option); proxy != "" && proxyEnabled() {
		key.proxy = proxy
	}
	return key, nil
}

// isShared: the tunnel through an HTTPS proxy ends with the request that
// opened it, so there is nothing to keep.
func (k tlsClientKey) isShared() bool {
	return !strings.HasPrefix(strings.ToLower(k.proxy), "https://")
}

// acquireTLSClient returns the client for key and whether it was used before.
func acquireTLSClient(key tlsClientKey) (client tls_client.HttpClient, reused bool, err error) {
	if !key.isShared() {
		client, err = buildTLSClient(key)
		return client, false, err
	}
	tlsClients.Lock()
	defer tlsClients.Unlock()
	if e := tlsClients.entries[key]; e != nil {
		e.used = time.Now()
		return e.client, true, nil
	}
	if client, err = buildTLSClient(key); err != nil {
		return nil, false, err
	}
	if len(tlsClients.entries) >= maxTLSClients {
		var oldest tlsClientKey
		var at time.Time
		for k, e := range tlsClients.entries {
			if at.IsZero() || e.used.Before(at) {
				oldest, at = k, e.used
			}
		}
		tlsClients.entries[oldest].client.CloseIdleConnections()
		delete(tlsClients.entries, oldest)
	}
	tlsClients.entries[key] = &tlsClientEntry{client: client, used: time.Now()}
	return client, false, nil
}

// releaseTLSClient ends a use of client. One that failed is not used again: its
// connection may be dead without anyone having noticed.
func releaseTLSClient(key tlsClientKey, client tls_client.HttpClient, failed bool) {
	if key.isShared() {
		if !failed {
			return
		}
		tlsClients.Lock()
		if e := tlsClients.entries[key]; e != nil && e.client == client {
			delete(tlsClients.entries, key)
		}
		tlsClients.Unlock()
	}
	client.CloseIdleConnections()
}

func buildTLSClient(key tlsClientKey) (tls_client.HttpClient, error) {
	// An empty profile falls back to the tls-client default (Chrome).
	profile, ok := tls_profiles.MappedTLSClients[key.profile]
	if !ok {
		profile = tls_profiles.DefaultClientProfile
	}
	options := []tls_client.HttpClientOption{
		tls_client.WithCookieJar(&jarAdapter{inner: jar}),
		tls_client.WithClientProfile(profile),
		tls_client.WithTimeoutSeconds(0), // each request brings its own
	}
	if key.proxy != "" {
		options = append(options, tls_client.WithProxyUrl(key.proxy))
	} else {
		// it would bypass the proxy
		options = append(options, tls_client.WithDialContext(cachedDialer{}.DialContext))
	}
	if key.noRedirect {
		options = append(options, tls_client.WithNotFollowRedirects())
	}
	if key.insecure {
		options = append(options, tls_client.WithInsecureSkipVerify())
	}
	return tls_client.NewHttpClient(tls_client.NewNoopLogger(), options...)
}

// doTLS sends the request with a browser's TLS fingerprint. ctx covers the body
// too. release ends the use of the connection, after the body was closed.
func doTLS(ctx context.Context, requrl string, option *RequestOptions) (res *fhttp.Response, release func(failed bool), err error) {
	key, err := newTLSClientKey(requrl, option)
	if err != nil {
		return nil, nil, err
	}
	for {
		client, reused, err := acquireTLSClient(key)
		if err != nil {
			return nil, nil, err
		}
		req, err := newTLSRequest(requrl, option)
		if err != nil {
			releaseTLSClient(key, client, false)
			return nil, nil, err
		}
		res, err := client.Do(req.WithContext(ctx))
		if err == nil {
			return res, func(failed bool) { releaseTLSClient(key, client, failed) }, nil
		}
		releaseTLSClient(key, client, !wasCancelled(ctx))
		// a kept connection may have died meanwhile: once more on a new one
		isSafe := req.Method == fhttp.MethodGet || req.Method == fhttp.MethodHead
		if !reused || !isSafe || ctx.Err() != nil {
			return nil, nil, err
		}
	}
}

// wasCancelled: the caller gave up, which says nothing about the connection.
func wasCancelled(ctx context.Context) bool {
	return errors.Is(context.Cause(ctx), context.Canceled)
}
