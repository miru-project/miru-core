package network

import (
	"encoding/base64"
	"fmt"
	"net"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/miru-project/miru-core/pkg/db"
	"github.com/valyala/fasthttp"
	"github.com/valyala/fasthttp/fasthttpproxy"
	"golang.org/x/net/http/httpproxy"
	"golang.org/x/net/proxy"
)

// getProxyURL resolves the proxy URL from request options or the app-level
// database setting. It preserves the original scheme (http, https, socks4,
// socks4a, socks5, socks5h) so both the tls-client and fasthttp transports
// can select the correct dialer. An empty scheme defaults to "http".
func getProxyURL(option *RequestOptions) string {
	if option != nil && option.ProxyHost != "" {
		u := url.URL{
			Scheme: option.ProxyScheme,
			Host:   option.ProxyHost,
		}
		if u.Scheme == "" {
			u.Scheme = "http"
		}
		if option.ProxyUserName != "" {
			if option.ProxyPassword != "" {
				u.User = url.UserPassword(option.ProxyUserName, option.ProxyPassword)
			} else {
				u.User = url.User(option.ProxyUserName)
			}
		}
		return u.String()
	}
	proxy, _ := db.GetAPPSetting("Proxy")
	return proxy
}

var (
	proxyClients      = make(map[string]*fasthttp.Client)
	proxyClientTimers = make(map[string]*time.Timer)
	proxyMutex        sync.RWMutex
	tcpDialer         = &fasthttp.TCPDialer{
		Concurrency: 4096,
		Resolver:    dns,
		// its own cache on top of ours, which alone decides
		DNSCacheDuration: time.Second,
	}
	maxProxyClients = 8
	proxyLastAccess = make(map[string]time.Time)
)

// dialCached dials over IPv4, like every plain request.
func dialCached(addr string, timeout time.Duration) (net.Conn, error) {
	conn, err := tcpDialer.DialTimeout(addr, timeout)
	if err != nil {
		if host, _, splitErr := net.SplitHostPort(addr); splitErr == nil {
			dns.drop(host)
		}
	}
	return conn, err
}

func evictOldestProxyClient() {
	proxyMutex.Lock()
	defer proxyMutex.Unlock()
	if len(proxyClients) < maxProxyClients {
		return
	}
	var oldestKey string
	var oldestTime time.Time
	for k, t := range proxyLastAccess {
		if oldestKey == "" || t.Before(oldestTime) {
			oldestKey = k
			oldestTime = t
		}
	}
	if oldestKey != "" {
		delete(proxyClients, oldestKey)
		delete(proxyLastAccess, oldestKey)
		if t, ok := proxyClientTimers[oldestKey]; ok {
			t.Stop()
			delete(proxyClientTimers, oldestKey)
		}
	}
}

// proxyEnabled reports whether a resolved proxy URL should actually be used:
// the app-level "ProxyActivate" toggle set to "false" disables proxying for
// every transport (fasthttp and tls-client alike).
func proxyEnabled() bool {
	enable, _ := db.GetAPPSetting("ProxyActivate")
	return enable != "false"
}

func PrepareProxy(option *RequestOptions, targetURL string) (*fasthttp.Client, error) {
	proxy := getProxyURL(option)
	// the core's own address means nothing to a proxy elsewhere
	if proxy == "" || !proxyEnabled() || IsProxyURL(targetURL) {
		return defaultClient, nil
	}

	proxyMutex.RLock()
	client, ok := proxyClients[proxy]
	proxyMutex.RUnlock()
	if ok {
		proxyMutex.Lock()
		proxyLastAccess[proxy] = time.Now()
		proxyMutex.Unlock()
		return client, nil
	}

	link, err := url.Parse(proxy)
	if err != nil {
		return nil, err
	}

	var dialFunc fasthttp.DialFunc

	switch strings.ToLower(link.Scheme) {
	case "socks4", "socks4a":
		protocol := SOCKS4
		if link.Scheme == "socks4a" {
			protocol = SOCKS4A
		}
		userID := ""
		if link.User != nil {
			userID = link.User.Username()
		}
		dialFunc = FasthttpDialer(protocol, link.Host, userID, 15*time.Second)

	case "socks5", "socks5h":
		dialFunc, err = newSocks5FasthttpDialer(proxy)
		if err != nil {
			return nil, fmt.Errorf("socks5 proxy: %w", err)
		}

	default: // http, https, or any other scheme -> HTTP CONNECT tunnel
		// fasthttpproxy only supports "http" proxy scheme for CONNECT tunnels.
		// HTTPS proxy (TLS to proxy itself) is treated identically for tunneling.
		if link.Scheme != "http" {
			link.Scheme = "http"
			proxy = link.String()
		}
		d := fasthttpproxy.Dialer{
			Timeout:        15 * time.Second,
			ConnectTimeout: 15 * time.Second,
			TCPDialer: fasthttp.TCPDialer{
				Concurrency:      4096,
				Resolver:         dns,
				DNSCacheDuration: time.Second,
			},
			Config: httpproxy.Config{
				HTTPProxy:  proxy,
				HTTPSProxy: proxy,
			},
		}
		dialFunc, _ = d.GetDialFunc(false)
	}

	evictOldestProxyClient()

	client = &fasthttp.Client{
		MaxIdemponentCallAttempts: 2,
		MaxIdleConnDuration:       90 * time.Second,
		ReadTimeout:               30 * time.Second,
		WriteTimeout:              30 * time.Second,
		Dial:                      dialFunc,
		MaxConnsPerHost:           300,
	}

	proxyMutex.Lock()
	proxyClients[proxy] = client
	proxyLastAccess[proxy] = time.Now()
	proxyMutex.Unlock()

	return client, nil
}

// newSocks5FasthttpDialer creates a fasthttp.DialFunc that dials through a
// SOCKS5 proxy using golang.org/x/net/proxy.
func newSocks5FasthttpDialer(proxyURL string) (fasthttp.DialFunc, error) {
	u, err := url.Parse(proxyURL)
	if err != nil {
		return nil, err
	}
	var auth *proxy.Auth
	if u.User != nil {
		password, _ := u.User.Password()
		auth = &proxy.Auth{
			User:     u.User.Username(),
			Password: password,
		}
	}
	dialer, err := proxy.SOCKS5("tcp", u.Host, auth, cachedDialer{})
	if err != nil {
		return nil, err
	}
	return func(addr string) (net.Conn, error) {
		return dialer.Dial("tcp", addr)
	}, nil
}

func Proxy(ctx *fasthttp.RequestCtx) {
	req := &ctx.Request
	res := &ctx.Response

	// Resolve the target URL. Prefer the base64url __u query param (the
	// header/tls-aware streaming mode built by BuildProxyPath) so a target's own
	// query string survives; fall back to the legacy wildcard path.
	targetURL := ""
	if enc := string(ctx.QueryArgs().Peek(proxyURLParam)); enc != "" {
		if dec, err := base64.RawURLEncoding.DecodeString(enc); err == nil {
			targetURL = string(dec)
		}
	}
	if targetURL == "" {
		if p, ok := ctx.UserValue("path").(string); ok {
			targetURL = p
		}
		if decoded, err := url.PathUnescape(targetURL); err == nil {
			targetURL = decoded
		}
	}

	if targetURL == "" {
		ctx.Error("Empty target URL", fasthttp.StatusBadRequest)
		return
	}

	// Extra headers the client wants applied server-side (e.g. a Referer the
	// browser cannot set on a cross-origin fetch).
	extraHeaders := decodeProxyHeaders(string(ctx.QueryArgs().Peek(proxyHeadersParam)))

	// A playlist the extension already supplied is served as is.
	if text, ok := storedPlaylist(targetURL); ok {
		origin := string(ctx.URI().Scheme()) + "://" + string(ctx.Host())
		ctx.SetContentType("application/vnd.apple.mpegurl")
		ctx.SetBodyString(rewriteM3U8(chosenVariant(ctx, text, targetURL), targetURL, origin, extraHeaders,
			string(ctx.QueryArgs().Peek(proxyTLSParam)) == "1", string(ctx.QueryArgs().Peek(proxyProfileParam))))
		return
	}

	if ctx.IsGet() || ctx.IsHead() {
		proxyStream(ctx, targetURL, extraHeaders, ctx.QueryArgs().Has(proxyURLParam))
		return
	}

	req.Header.Del("Host")
	req.SetRequestURI(targetURL)

	// Apply any explicitly requested headers before forwarding.
	for k, v := range extraHeaders {
		req.Header.Set(k, v)
	}

	if string(req.Header.Peek("Authorization")) == "" {
		auth := map[string]string{}
		addAnilistToken(targetURL, auth)
		if v := auth["Authorization"]; v != "" {
			req.Header.Set("Authorization", v)
		}
	}

	client, err := PrepareProxy(nil, targetURL)
	if err != nil {
		ctx.Error(err.Error(), fasthttp.StatusInternalServerError)
		return
	}
	if err := client.Do(req, res); err != nil {
		ctx.Error(err.Error(), fasthttp.StatusBadGateway)
		return
	}
}

// addAnilistToken signs a request to AniList that is not signed yet.
func addAnilistToken(targetURL string, headers map[string]string) {
	if !strings.Contains(targetURL, "anilist.co") || headers["Authorization"] != "" {
		return
	}
	if token, err := db.GetAPPSetting("anilist_token"); err == nil && token != "" {
		headers["Authorization"] = "Bearer " + token
	}
}
