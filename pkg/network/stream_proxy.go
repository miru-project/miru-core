package network

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/pkg/db"
	"github.com/valyala/fasthttp"
)

// Query parameters understood by the Proxy handler for the header/tls-aware
// streaming mode. They are prefixed with "__" to avoid colliding with a target
// URL's own query parameters.
const (
	// proxyURLParam carries the base64url(RawURLEncoding) encoded absolute
	// target URL. When present, it takes precedence over the wildcard path so a
	// target URL's own query string survives intact.
	proxyURLParam = "__u"
	// proxyHeadersParam carries base64url(json) of the request headers the proxy
	// must apply server-side (e.g. Referer/User-Agent that a browser cannot set
	// on a cross-origin fetch).
	proxyHeadersParam = "__mh"
	// proxyTLSParam ("1") routes the upstream fetch through the
	// browser-impersonating tls-client instead of the fasthttp client. Required
	// for CDNs (e.g. Cloudflare-fronted vault-*.owocdn.top) that block Go's TLS
	// fingerprint.
	proxyTLSParam = "__tls"
	// proxyProfileParam names the tls-client fingerprint profile (e.g.
	// "chrome_120"). Empty falls back to the tls-client default.
	proxyProfileParam = "__tlsp"
	// proxyVariantParam reduces a master playlist to one variant and its audio:
	// players read every variant a master lists. It names the variant by
	// base64url(absolute URL); any other value takes the first.
	proxyVariantParam = "__v"
	// proxyDurationParam is the length of an HLS segment in seconds.
	proxyDurationParam = "__d"
)

// encodeProxyHeaders serialises headers to base64url(json). Returns "" for an
// empty map.
func encodeProxyHeaders(headers map[string]string) string {
	if len(headers) == 0 {
		return ""
	}
	b, err := json.Marshal(headers)
	if err != nil {
		return ""
	}
	return base64.RawURLEncoding.EncodeToString(b)
}

// decodeProxyHeaders reverses encodeProxyHeaders.
func decodeProxyHeaders(enc string) map[string]string {
	out := map[string]string{}
	if enc == "" {
		return out
	}
	b, err := base64.RawURLEncoding.DecodeString(enc)
	if err != nil {
		return out
	}
	_ = json.Unmarshal(b, &out)
	return out
}

// BuildProxyURL converts a raw media/stream URL into an absolute proxy URL
// (host included) that, when requested by the player/reader, makes miru-core
// fetch the target server-side with the supplied headers applied. When
// tlsProfile is non-empty the fetch is routed through the browser-impersonating
// tls-client (required for TLS-fingerprinting CDNs).
//
// host must be the origin the player reaches miru-core at (scheme://host, e.g.
// "http://localhost:3000"). It is required: a relative "/proxy/..." path is not
// directly requestable by a browser player, and (for HLS) every rewritten child
// segment/key must point back at the same origin. The host is NOT validated for
// reachability -- the caller owns that (usually config.Global).
func BuildProxyURL(host, target string, headers map[string]string, tlsProfile string) string {
	v := url.Values{}
	v.Set(proxyURLParam, base64.RawURLEncoding.EncodeToString([]byte(target)))
	if enc := encodeProxyHeaders(headers); enc != "" {
		v.Set(proxyHeadersParam, enc)
	}
	if tlsProfile != "" {
		v.Set(proxyTLSParam, "1")
		v.Set(proxyProfileParam, tlsProfile)
	}

	// Preserve the target's file name in the path so players can sniff the
	// container/extension (e.g. .m3u8). It is otherwise ignored by the handler.
	name := "stream"
	if u, err := url.Parse(target); err == nil {
		if base := path.Base(u.Path); base != "" && base != "/" && base != "." {
			name = base
		}
	}
	return strings.TrimRight(host, "/") + "/proxy/" + name + "?" + v.Encode()
}

// BuildProxyPath is retained for callers that build server-relative paths (e.g.
// HLS child rewriting inside the proxy handler, which already knows the request
// origin). Prefer BuildProxyURL for anything handed to a client/player.
func BuildProxyPath(target string, headers map[string]string, tlsProfile string) string {
	v := url.Values{}
	v.Set(proxyURLParam, base64.RawURLEncoding.EncodeToString([]byte(target)))
	if enc := encodeProxyHeaders(headers); enc != "" {
		v.Set(proxyHeadersParam, enc)
	}
	if tlsProfile != "" {
		v.Set(proxyTLSParam, "1")
		v.Set(proxyProfileParam, tlsProfile)
	}
	name := "stream"
	if u, err := url.Parse(target); err == nil {
		if base := path.Base(u.Path); base != "" && base != "/" && base != "." {
			name = base
		}
	}
	return "/proxy/" + name + "?" + v.Encode()
}

// proxyErrorHeader marks an answer that is the proxy's own: the server itself
// could not be reached.
const proxyErrorHeader = "Miru-Proxy-Error"

// coreRequestHeader marks the core's own requests to its proxy (downloads):
// they are not the player's traffic.
const coreRequestHeader = "Miru-Core-Request"

// Headers that belong to one connection, not to the request or response.
var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Connection": true,
	"Proxy-Authenticate": true, "Proxy-Authorization": true, "Te": true,
	"Trailer": true, "Transfer-Encoding": true, "Upgrade": true,
}

// proxyStream answers a GET or HEAD with what targetURL sends, passed on as it
// arrives. Redirects are followed here, so the client never leaves the proxy.
//
// For a URL made by BuildProxyURL (wrapped) the child URIs of an HLS playlist
// are rewritten to go through this proxy too, with the same headers and TLS
// fingerprint.
func proxyStream(ctx *fasthttp.RequestCtx, targetURL string, extraHeaders map[string]string, wrapped bool) {
	useTLS := string(ctx.QueryArgs().Peek(proxyTLSParam)) == "1"
	profile := string(ctx.QueryArgs().Peek(proxyProfileParam))

	headers := map[string]string{}
	if useTLS {
		// the other headers would contradict the browser it poses as
		if r := string(ctx.Request.Header.Peek("Range")); r != "" {
			headers["Range"] = r
		}
	} else {
		for key, value := range ctx.Request.Header.All() {
			name := http.CanonicalHeaderKey(string(key))
			if name != "Host" && name != coreRequestHeader && !hopHeaders[name] {
				headers[name] = string(value)
			}
		}
		// Byte positions must be those of the file. Setting it also keeps
		// net/http from decoding on its own.
		if wrapped || headers["Accept-Encoding"] == "" {
			headers["Accept-Encoding"] = "identity"
		}
		addAnilistToken(targetURL, headers)
	}
	for k, v := range extraHeaders {
		headers[http.CanonicalHeaderKey(k)] = v
	}

	metered := wrapped && len(ctx.Request.Header.Peek(coreRequestHeader)) == 0
	if metered {
		streamSpeed.begin()
	}
	open := func(address string) (*http.Response, error) {
		return openStream(context.Background(), string(ctx.Method()), address, headers, useTLS, profile)
	}
	res, err, auto := (*http.Response)(nil), error(nil), false
	openWhole := func(address string) (*http.Response, error) {
		whole := maps.Clone(headers)
		delete(whole, "Range")
		return openStream(context.Background(), fasthttp.MethodGet, address, whole, useTLS, profile)
	}
	if wrapped && ctx.IsGet() {
		res, err, auto = openAuto(ctx, targetURL, open, openWhole)
		if key := readKeyParam(ctx); !auto && key.uri != "" {
			res, err = openDecrypted(targetURL, key, headers["Range"], openWhole)
			auto = true
		}
	}
	if !auto {
		res, err = open(targetURL)
	}
	if metered {
		streamSpeed.end(0)
	}
	if err != nil {
		ctx.Error(err.Error(), fasthttp.StatusBadGateway)
		ctx.Response.Header.Set(proxyErrorHeader, "1")
		return
	}

	ctx.SetStatusCode(res.StatusCode)
	for name, values := range res.Header {
		if name == "Content-Length" || hopHeaders[name] {
			continue
		}
		for _, v := range values {
			ctx.Response.Header.Add(name, v)
		}
	}
	if ctx.IsHead() {
		res.Body.Close()
		ctx.Response.SkipBody = true
		if res.ContentLength >= 0 {
			ctx.Response.Header.SetContentLength(int(res.ContentLength))
		}
		return
	}

	if metered && res.StatusCode < 300 {
		res.Body = meteredBody{res.Body}
		seconds, _ := strconv.ParseFloat(string(ctx.QueryArgs().Peek(proxyDurationParam)), 64)
		sent := res.ContentLength
		if sent < 0 { // decrypted on the way
			sent, _ = strconv.ParseInt(res.Header.Get("Content-Length"), 10, 64)
		}
		streamSpeed.segment(sent, seconds)
	}
	if wrapped && res.StatusCode < 300 {
		asked := targetURL
		if res.Request != nil && res.Request.URL != nil {
			targetURL = res.Request.URL.String()
		}
		body := bufio.NewReader(res.Body)
		if isPlaylistStream(targetURL, res.Header, body) {
			defer res.Body.Close()
			res.Body = io.NopCloser(body)
			text, err := readDecompressed(res)
			if err != nil {
				ctx.Error(err.Error(), fasthttp.StatusBadGateway)
				ctx.Response.Header.Set(proxyErrorHeader, "1")
				return
			}
			if isM3U8("", string(text)) {
				origin := string(ctx.URI().Scheme()) + "://" + string(ctx.Host())
				rewrite := func(playlist string) string {
					return rewriteM3U8(playlist, targetURL, origin, extraHeaders, useTLS, profile)
				}
				id := string(ctx.QueryArgs().Peek(proxyAutoParam))
				if s := findAutoSession(id); s != nil {
					text = []byte(s.autoMedia(id, asked, string(text), targetURL, rewrite, openWhole))
				} else if id != "" {
					text = []byte(autoMaster(string(text), targetURL, rewrite))
				} else {
					text = []byte(rewrite(chosenVariant(ctx, string(text), targetURL)))
				}
				ctx.SetContentType("application/vnd.apple.mpegurl")
			}
			// another text than the server's: its size and ranges are void
			ctx.SetStatusCode(fasthttp.StatusOK)
			for _, name := range []string{"Content-Encoding", "Content-Range", "Accept-Ranges", "Etag", "Content-Md5"} {
				ctx.Response.Header.Del(name)
			}
			ctx.SetBody(text)
			return
		}
		res.Body = &peekedBody{Reader: body, Closer: res.Body}
	}
	// closed by fasthttp, also when the client goes away
	ctx.SetBodyStream(res.Body, int(res.ContentLength))
}

// peekedBody reads on where the look at the first bytes stopped.
type peekedBody struct {
	io.Reader
	io.Closer
}

// isPlaylistStream looks at the first bytes: servers also send playlists as
// text/plain or octet-stream. A compressed one only shows by type or name.
func isPlaylistStream(targetURL string, header http.Header, body *bufio.Reader) bool {
	if header.Get("Content-Encoding") != "" {
		if strings.Contains(strings.ToLower(header.Get("Content-Type")), "mpegurl") {
			return true
		}
		u, err := url.Parse(targetURL)
		return err == nil && strings.EqualFold(path.Ext(u.Path), ".m3u8")
	}
	head, _ := body.Peek(64)
	return isM3U8("", string(head))
}

var (
	audioGroupAttr = regexp.MustCompile(`[:,]AUDIO="([^"]*)"`)
	groupIDAttr    = regexp.MustCompile(`[:,]GROUP-ID="([^"]*)"`)
)

// chosenVariant applies proxyVariantParam. Without it, and for a media
// playlist, the text stays as it is.
func chosenVariant(ctx *fasthttp.RequestCtx, text, baseURL string) string {
	if !ctx.QueryArgs().Has(proxyVariantParam) {
		return text
	}
	wanted, _ := base64.RawURLEncoding.DecodeString(string(ctx.QueryArgs().Peek(proxyVariantParam)))
	return singleVariant(text, baseURL, string(wanted))
}

// singleVariant keeps the variant at the absolute URL wanted, or the first, and
// one rendition of its audio group, the default one if there is any.
func singleVariant(text, baseURL, wanted string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return text
	}
	var rest, audio []string
	var info, uri, pending string
	found := false
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		switch {
		case strings.HasPrefix(line, "#EXT-X-STREAM-INF:"):
			pending = line
		case strings.HasPrefix(line, "#EXT-X-MEDIA:"):
			if strings.Contains(line, "TYPE=AUDIO") {
				audio = append(audio, line)
			}
		case line == "" || strings.HasPrefix(line, "#EXT-X-I-FRAME-STREAM-INF:"):
		case line[0] != '#' && pending != "":
			ref, err := url.Parse(line)
			match := err == nil && base.ResolveReference(ref).String() == wanted
			if info == "" || (match && !found) {
				info, uri = pending, line
			}
			found = found || match
			pending = ""
		default:
			rest = append(rest, line)
		}
	}
	if info == "" {
		return text
	}
	sound := ""
	if group := audioGroupAttr.FindStringSubmatch(info); group != nil {
		for _, line := range audio {
			id := groupIDAttr.FindStringSubmatch(line)
			if id == nil || id[1] != group[1] {
				continue
			}
			isDefault := strings.Contains(line, "DEFAULT=YES")
			if sound == "" || isDefault {
				sound = line
			}
			if isDefault {
				break
			}
		}
	}
	if sound != "" {
		rest = append(rest, sound)
	}
	return strings.Join(append(rest, info, uri), "\n") + "\n"
}

// isM3U8 reports whether a response looks like an HLS manifest, by content type
// or by the mandatory #EXTM3U first line.
func isM3U8(contentType, body string) bool {
	if strings.Contains(strings.ToLower(contentType), "mpegurl") {
		return true
	}
	return strings.HasPrefix(strings.TrimSpace(strings.TrimPrefix(body, "\ufeff")), "#EXTM3U")
}

// rewriteM3U8 rewrites every child URI in an HLS manifest (variant playlists,
// media segments, and URI="..." attributes such as EXT-X-KEY/EXT-X-MEDIA/
// EXT-X-MAP) into an absolute proxy URL rooted at proxyOrigin, resolving
// relative URIs against baseURL. headers/profile are carried onto each child so
// segments and keys are fetched with the same mirror headers and tls
// fingerprint as the manifest.
func rewriteM3U8(manifest, baseURL, proxyOrigin string, headers map[string]string, useTLS bool, profile string) string {
	base, err := url.Parse(baseURL)
	if err != nil {
		return manifest
	}

	proxify := func(raw string) string {
		ref, err := url.Parse(strings.TrimSpace(raw))
		if err != nil {
			return raw
		}
		abs := base.ResolveReference(ref)
		if abs.Scheme != "http" && abs.Scheme != "https" {
			return raw // a key in the text itself (data:) or a DRM id
		}
		child := proxyOrigin + BuildProxyPath(abs.String(), headers, profile)
		if useTLS && profile == "" {
			child += "&" + proxyTLSParam + "=1"
		}
		return child
	}

	seconds := ""
	lines := strings.Split(manifest, "\n")
	for i, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "#") {
			if info, ok := strings.CutPrefix(trimmed, "#EXTINF:"); ok {
				length, _, _ := strings.Cut(info, ",")
				if _, err := strconv.ParseFloat(length, 64); err == nil {
					seconds = length
				}
			}
			// Rewrite a URI="..." attribute if present (keys, alt renditions, maps).
			if idx := strings.Index(line, `URI="`); idx != -1 {
				start := idx + len(`URI="`)
				if end := strings.Index(line[start:], `"`); end != -1 {
					uri := line[start : start+end]
					lines[i] = line[:start] + proxify(uri) + line[start+end:]
				}
			}
			continue
		}
		// A bare non-comment line is a segment or variant-playlist URI.
		lines[i] = proxify(trimmed)
		if seconds != "" && lines[i] != trimmed {
			lines[i] += "&" + proxyDurationParam + "=" + seconds
		}
		seconds = ""
	}
	return strings.Join(lines, "\n")
}

// ProxyOrigin returns the scheme+host of the local stream proxy (e.g.
// "http://127.0.0.1:3000"). It is derived from the app's Core host setting
// and falls back to localhost on the configured HTTP port, so the URLs stay
// on this core when another Miru app owns the default port.
func ProxyOrigin() string {
	host, _ := db.GetAPPSetting("CoreHost")
	if host == "" {
		port := config.Global.Port
		if port == "" {
			port = "3000"
		}
		return "http://127.0.0.1:" + port
	}
	return "http://" + host
}

// IsProxyURL reports whether urlString looks like a miru-core proxy URL.
func IsProxyURL(urlString string) bool {
	u, err := url.Parse(urlString)
	if err != nil {
		return false
	}
	origin := ProxyOrigin()
	if origin == "" {
		return false
	}
	originURL, _ := url.Parse(origin)
	return u.Scheme == originURL.Scheme && u.Host == originURL.Host && strings.HasPrefix(u.Path, "/proxy/")
}

// ResolveProxyTarget extracts the real upstream target URL from a miru-core
// proxy URL. It returns the decoded target and true if successful, otherwise
// the original string and false.
func ResolveProxyTarget(urlString string) (string, bool) {
	if !IsProxyURL(urlString) {
		return urlString, false
	}
	u, err := url.Parse(urlString)
	if err != nil {
		return urlString, false
	}
	if enc := u.Query().Get(proxyURLParam); enc != "" {
		if decoded, err := base64.RawURLEncoding.DecodeString(enc); err == nil {
			return string(decoded), true
		}
	}
	// Legacy wildcard path fallback.
	target := u.Path
	target = strings.TrimPrefix(target, "/proxy/")
	target, _ = url.PathUnescape(target)
	if target == "" {
		return urlString, false
	}
	return target, true
}

// ProxyURLTargetName returns the file name component of the real upstream
// target hidden behind a proxy URL. For direct URLs it simply returns
// path.Base(urlString).
func ProxyURLTargetName(urlString string) string {
	target, ok := ResolveProxyTarget(urlString)
	if ok {
		return path.Base(target)
	}
	return path.Base(urlString)
}
