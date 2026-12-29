package runtime

import (
	"fmt"
	"net/http"
	"os"
	"strings"

	"github.com/miru-project/miru-core/config"
	"github.com/miru-project/miru-core/pkg/network"
)

// TLSConfig is the TLS/impersonation configuration that a Scriggo (Go)
// extension can build directly and pass to Fetch, e.g.
//
//	&runtime.TLSConfig{Profile: "chrome_133"}
//
// It is a concrete struct (not a type alias) so the Scriggo Go-subset compiler
// can resolve and construct it without pulling the host "network" package into
// the extension playground. Fetch converts it to the underlying network.TLSConfig.
type TLSConfig struct {
	// Profile is a tls-client fingerprint name, e.g. "chrome_133". An empty
	// Profile falls back to the tls-client library default.
	Profile string `json:"profile"`
	// UserAgent overrides the browser-impersonation User-Agent when non-empty.
	UserAgent string `json:"userAgent,omitempty"`
	// DisableRedirect stops the client from following redirects.
	DisableRedirect bool `json:"disableRedirect,omitempty"`
	// InsecureSkipVerify disables TLS certificate verification.
	InsecureSkipVerify bool `json:"insecureSkipVerify,omitempty"`
}

// toNetwork converts a runtime.TLSConfig into the network-layer TLSConfig that
// performs the actual browser-impersonating request.
func (c *TLSConfig) toNetwork() *network.TLSConfig {
	if c == nil {
		return nil
	}
	return &network.TLSConfig{
		Profile:            c.Profile,
		UserAgent:          c.UserAgent,
		DisableRedirect:    c.DisableRedirect,
		InsecureSkipVerify: c.InsecureSkipVerify,
	}
}

// Fetch performs a single HTTP request and returns the raw response body
// together with its HTTP status code. On failure errStr is non-empty and holds
// the error message; an empty errStr means success.
//
// It is deliberately GENERIC and site-agnostic: the caller supplies the URL, the
// request method, the exact request headers, an optional request body, and an
// optional TLS configuration. The host holds NO API-specific knowledge here --
// no domain, no hard-coded headers, no protocol. Every site-specific concern
// (which domain, which headers, request signing, response decoding) lives
// inside the extension that calls Fetch.
//
// This thin primitive has to live in the host (rather than the extension)
// because of two hard limits of the Scriggo Go-subset that runs extensions:
//
//  1. Scriggo cannot emit interface-method calls, so an extension cannot call
//     the underlying http client / resp.Body.Close itself (the compiler aborts
//     with "internal error: not implemented").
//  2. Defeating TLS-fingerprint bot walls (Cloudflare) needs a browser JA3/h2
//     fingerprint from the tls-client "profiles" package, which is only
//     reachable through that same interface.
//
// Both un-emittable pieces are confined to this one primitive; the extension
// reaches it as a plain function call, which Scriggo supports.
//
// The error is returned as a string (not the Go error interface) on purpose:
// Scriggo's playground cannot marshal a Go error interface value back from a
// called host function, so returning error would panic at the call boundary.
//
// When tls is non-nil the request is routed through the browser-impersonating
// tls-client (using the configured Profile, e.g. "chrome_133"; an empty Profile
// falls back to the library default). When tls is nil the request goes through
// the default fasthttp client. Both transports share the same persistent cookie
// jar, so cookies survive across calls and across both transports.
//
// errStr is also set for an HTTP error status (4xx/5xx), so an extension that
// checks only errStr does not go on to parse an error page.
func Fetch(url, method string, headers map[string]string, body string, tls *TLSConfig) (respBody string, status int, errStr string) {
	opts := &network.RequestOptions{
		Headers: headers,
		Method:  method,
	}
	if body != "" {
		opts.RequestBody = body
	}
	if tls != nil {
		opts.TLSConfig = tls.toNetwork()
	}

	// Delegate to the non-generic FetchString: Scriggo's reflect-based callable
	// cannot invoke a generic function, so the request must be performed through
	// a non-generic entry point.
	res, err := network.FetchString(url, opts, network.ReadAll)
	if err != nil {
		return "", 0, err.Error()
	}
	if res.StatusCode >= 400 {
		// The body and status are still returned, for extensions that read them.
		errStr = strings.TrimSpace(fmt.Sprintf("HTTP %d %s", res.StatusCode, http.StatusText(res.StatusCode)))
	}
	return res.Body, res.StatusCode, errStr
}

// WebviewResponse is the result of OpenWebView: the raw response body, HTTP
// status, response headers, and the browser identity (tls-client profile +
// User-Agent) the call used. Err is non-empty on failure.
type WebviewResponse struct {
	Body      string            `json:"body"`
	Status    int               `json:"status"`
	Headers   map[string]string `json:"headers,omitempty"`
	Profile   string            `json:"profile"`
	UserAgent string            `json:"userAgent"`
	Err       string            `json:"err,omitempty"`
}

// OpenWebView performs an HTTP request impersonating a randomly selected real
// browser (webview): the TLS fingerprint (JA3/JA4), the User-Agent and the
// default browser headers all come from the same coherent identity, so
// JA3/JA4-fencing CDNs (Cloudflare) see a genuine browser visit instead of a
// Go client. The identity actually used is returned in the result, so
// extensions can echo the same User-Agent on later requests or mirror
// headers. Mirrors the JavaScript runtime's Miru.openWebView.
//
// Like Fetch, it exists as a host primitive because the Scriggo Go-subset
// cannot reach the tls-client fingerprint stack itself (interface-method
// calls are not emittable).
func OpenWebView(url, method string, headers map[string]string, body string) WebviewResponse {
	opts := &network.RequestOptions{
		Headers: headers,
		Method:  method,
	}
	if body != "" {
		opts.RequestBody = body
	}
	res, identity, err := network.OpenWebview(url, opts)
	if err != nil {
		return WebviewResponse{
			Profile:   identity.Profile,
			UserAgent: identity.UserAgent,
			Err:       err.Error(),
		}
	}
	return WebviewResponse{
		Body:      res.Body,
		Status:    res.StatusCode,
		Headers:   res.Headers,
		Profile:   identity.Profile,
		UserAgent: identity.UserAgent,
	}
}

// ProxyURL converts a raw media/stream URL into a host-relative proxy path that
// the miru backend will fetch server-side on behalf of the client. The target
// URL, the per-request headers (e.g. a Referer the browser cannot set on a
// cross-origin fetch because it is a forbidden header), and an optional
// tls-client fingerprint profile are all encoded into the returned URL, so the
// client simply requests that URL from the backend's /proxy endpoint.
//
// This exists as a host primitive for the same reason Fetch does: the backend
// proxy URL format (network.BuildProxyURL) lives in the host, and the Scriggo
// Go-subset that runs extensions cannot reference the host "network" package
// directly. The extension instead calls this plain function and hands the
// result back as a mirror/latest/detail/media URL.
//
// The returned value is an ABSOLUTE url (host included) rooted at the miru-core
// origin, because a browser player cannot request a relative "/proxy/..." path
// and (for HLS) every rewritten child segment/key must point back at the same
// origin. The host comes from the backend configuration (config.Global); a
// sane fallback is used if config has not been loaded.
//
// When tlsProfile is non-empty the backend routes the upstream fetch through the
// browser-impersonating tls-client -- required for TLS-fingerprinting CDNs
func ProxyURL(target string, headers map[string]string, tlsProfile string) string {
	return network.BuildProxyURL(proxyOrigin(), target, headers, tlsProfile)
}

// proxyOrigin returns the origin the player reaches miru-core at, derived from
// the loaded config. It falls back to a local default so extensions can still
// build usable (browser-resolvable) proxy URLs when config is not yet loaded
// (e.g. unit tests, or a deployment that sets the real host via MIRU_HOST).
func proxyOrigin() string {
	if h := strings.TrimSpace(os.Getenv("MIRU_HOST")); h != "" {
		return h
	}
	addr := config.Global.Address
	if addr == "" {
		addr = "127.0.0.1"
	}
	port := config.Global.Port
	if port == "" {
		port = "3000"
	}
	return "http://" + addr + ":" + port
}

// ExtensionListItem represents a search result item.
type ExtensionListItem struct {
	Title   string            `json:"title"`
	URL     string            `json:"url"`
	Cover   string            `json:"cover"`
	Update  string            `json:"update"`
	Image   string            `json:"image,omitempty"`
	Type    string            `json:"type,omitempty"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ExtensionDetail represents detailed content information.
type ExtensionDetail struct {
	Title       string                  `json:"title"`
	URL         string                  `json:"url"`
	Cover       string                  `json:"cover"`
	Image       string                  `json:"image,omitempty"`
	Type        string                  `json:"type,omitempty"`
	Description string                  `json:"description,omitempty"`
	Desc        string                  `json:"desc,omitempty"`
	Chapters    []ExtensionEpisodeGroup `json:"chapters,omitempty"`
	Headers     map[string]string       `json:"headers,omitempty"`
	// Tags are the genres/categories rendered as chips on the detail page.
	Tags []string `json:"tags,omitempty"`
}

// ExtensionEpisode is a single episode inside an episode group. Unlike a
// bare URL string (the legacy URLs model), it carries a display Name so the
// UI can label the episode — the JS V2 runtime's { name, url } equivalent.
type ExtensionEpisode struct {
	Name string `json:"name"`
	URL  string `json:"url"`
}

// ExtensionEpisodeGroup represents a group of episodes.
type ExtensionEpisodeGroup struct {
	Title    string             `json:"title"`
	URLs     []string           `json:"urls,omitempty"`
	Episodes []ExtensionEpisode `json:"episodes,omitempty"`
}

// ExtensionWatch represents watch/stream information.
type ExtensionWatch struct {
	Title  string                 `json:"title"`
	URL    string                 `json:"url"`
	Type   string                 `json:"type"`
	Pages  []string               `json:"pages,omitempty"`
	Groups []ExtensionMirrorGroup `json:"groups,omitempty"`
}

// ExtensionMirrorGroup represents a group of mirrors.
type ExtensionMirrorGroup struct {
	Title   string            `json:"title"`
	Mirrors []ExtensionMirror `json:"mirrors,omitempty"`
}

// ExtensionMirror represents a mirror/alternative URL.
type ExtensionMirror struct {
	Name    string            `json:"name"`
	URL     string            `json:"url"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ExtensionMangaWatchMirror is the per-type watch shape for manga extensions. A Golang
// extension that declares @type manga returns this from its Watch entry point.
type ExtensionMangaWatchMirror struct {
	URLs    []string          `json:"urls"`
	Headers map[string]string `json:"headers,omitempty"`
}

// ExtensionFikushonWatchMirror is the per-type watch shape for novel/fiction
// (fikushon) extensions. A Golang extension that declares @type fikushon returns
// this from its Watch entry point.
type ExtensionFikushonWatchMirror struct {
	Content  []string `json:"content"`
	Title    string   `json:"title"`
	Subtitle string   `json:"subtitle,omitempty"`
}

// ExtensionBangumiWatchMirrorSubtitle is a single subtitle track for a bangumi watch.
type ExtensionBangumiWatchMirrorSubtitle struct {
	Language *string `json:"language,omitempty"`
	Title    string  `json:"title"`
	URL      string  `json:"url"`
}

// BangumiWatchType is the CONTENT type of a bangumi (anime) stream/mirror --
// hls, mp4, torrent, or magnet. It mirrors the dart ExtensionWatchBangumiType
// enum and the V1 watch() vocabulary, and is never the extension type
// ("bangumi"). The host uses it to pick a player/handler uniformly across V1
// watch() and V2 mirror().
type BangumiWatchType string

const (
	HLS     BangumiWatchType = "hls"
	MP4     BangumiWatchType = "mp4"
	Torrent BangumiWatchType = "torrent"
	Magnet  BangumiWatchType = "magnet"
)

// ExtensionBangumiWatchMirror is the per-type watch shape for bangumi (anime) video
// extensions. A Golang extension that declares @type bangumi returns this from
// its Watch or Mirror entry point.
//
// All URLs inside the mirror (main URL and subtitle URLs) are RAW and UNPROXIED.
// When TLSConfig is set, the backend automatically wraps every URL into a proxy
// URL before sending the response to the client. Extension authors should never
// call ProxyURL manually on mirror URLs -- they set TLSConfig and the backend
// handles proxying transparently.
//
// For torrent/magnet content types, the URL carries the raw .torrent link or
// magnet: URI. Torrent resolution (fetching metainfo, building the file tree)
// is handled by the frontend or a separate backend endpoint, not by the mirror.
//
// Type carries the CONTENT type (BangumiWatchType), never the extension type.
type ExtensionBangumiWatchMirror struct {
	Type       BangumiWatchType                      `json:"type"`
	URL        string                                `json:"url"`
	Subtitles  []ExtensionBangumiWatchMirrorSubtitle `json:"subtitles,omitempty"`
	Headers    map[string]string                     `json:"headers,omitempty"`
	AudioTrack string                                `json:"audioTrack,omitempty"`
	// Playlists optionally supplies the text of HLS playlists, keyed by their
	// absolute URL, for sites that serve them in a form no player can read.
	// The extension decodes them; the backend serves the text whenever the
	// player asks for that URL (the main URL or a variant/audio playlist) and
	// fetches everything else (keys, segments) as usual.
	Playlists map[string]string `json:"-"`
	// TLSConfig optionally configures browser-impersonating (tls-client)
	// proxying for this mirror. When non-nil, the backend rewrites every URL
	// in this mirror (main URL + subtitle URLs) into a host-relative proxy
	// URL that fetches server-side with the specified TLS fingerprint profile.
	// Extension authors set Profile (e.g. "chrome_133") and the backend
	// handles the rest -- no manual proxy URL calls needed.
	TLSConfig *TLSConfig `json:"tlsConfig,omitempty"`
}

// ExtensionAllMirror bundles the three per-type watch shapes (manga, fikushon and
// bangumi) behind a single "all" extension type. A Golang extension that
// declares @type all returns this from its Watch entry point so the client can
// render any of the three media kinds from one watch call.
type ExtensionAllMirror struct {
	Manga    *ExtensionMangaWatchMirror    `json:"manga,omitempty"`
	Fikushon *ExtensionFikushonWatchMirror `json:"fikushon,omitempty"`
	Bangumi  *ExtensionBangumiWatchMirror  `json:"bangumi,omitempty"`
}
