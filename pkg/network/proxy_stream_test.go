package network

import (
	"compress/gzip"
	"encoding/base64"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/miru-project/miru-core/pkg/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/valyala/fasthttp"
)

// serveProxy runs the proxy endpoint and returns its origin.
func serveProxy(t *testing.T) string {
	t.Helper()
	initTestDB(t)
	Init()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := &fasthttp.Server{Handler: Proxy}
	go server.Serve(ln)
	t.Cleanup(func() { ln.Close() })
	return "http://" + ln.Addr().String()
}

func serveSite(t *testing.T, handler http.HandlerFunc) *httptest.Server {
	t.Helper()
	site := httptest.NewServer(handler)
	t.Cleanup(site.Close)
	return site
}

func fetch(t *testing.T, url string, header ...string) (*http.Response, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodGet, url, nil)
	require.NoError(t, err)
	for i := 0; i < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	return res, string(body)
}

func links(playlist string) (out []string) {
	for line := range strings.Lines(playlist) {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			out = append(out, line)
		}
	}
	return out
}

func TestProxyKeepsEveryPlaylistLinkInside(t *testing.T) {
	for name, profile := range map[string]string{"plain": "", "tls": "chrome_133"} {
		t.Run(name, func(t *testing.T) {
			proxy := serveProxy(t)
			var site *httptest.Server
			site = serveSite(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Referer") != "https://site.example/" {
					w.WriteHeader(http.StatusForbidden)
					return
				}
				switch r.URL.Path {
				case "/start":
					http.Redirect(w, r, "/dir/list", http.StatusFound)
				case "/dir/list":
					// labelled wrongly, as some servers do
					w.Header().Set("Content-Type", "text/plain")
					fmt.Fprintf(w, "#EXTM3U\n#EXT-X-KEY:METHOD=AES-128,URI=\"data:text/plain;base64,AAAA\"\n"+
						"#EXT-X-MAP:URI=\"init.mp4\"\n#EXTINF:4,\na.ts?x=1\n#EXTINF:4,\n%s/dir/b.ts\n", site.URL)
				default:
					io.WriteString(w, r.URL.RequestURI())
				}
			})
			res, body := fetch(t, BuildProxyURL(proxy, site.URL+"/start",
				map[string]string{"Referer": "https://site.example/"}, profile), "Range", "bytes=0-")
			assert.Equal(t, 200, res.StatusCode)
			assert.Equal(t, "application/vnd.apple.mpegurl", res.Header.Get("Content-Type"))
			assert.Contains(t, body, `URI="data:text/plain;base64,AAAA"`)
			assert.Contains(t, body, `#EXT-X-MAP:URI="`+proxy+`/proxy/init.mp4?`)

			segments := links(body)
			require.Len(t, segments, 2)
			for i, want := range []string{"/dir/a.ts?x=1", "/dir/b.ts"} {
				assert.True(t, strings.HasPrefix(segments[i], proxy+"/proxy/"), segments[i])
				res, body := fetch(t, segments[i])
				assert.Equal(t, 200, res.StatusCode)
				assert.Equal(t, want, body)
			}
		})
	}
}

func TestProxyReadsCompressedPlaylist(t *testing.T) {
	proxy := serveProxy(t)
	site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-mpegURL")
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		io.WriteString(z, "#EXTM3U\n#EXTINF:4,\na.ts\n")
		z.Close()
	})
	res, body := fetch(t, BuildProxyURL(proxy, site.URL+"/l.m3u8", nil, ""))
	assert.Empty(t, res.Header.Get("Content-Encoding"))
	require.Len(t, links(body), 1)
	assert.True(t, strings.HasPrefix(links(body)[0], proxy))
}

// The start of a video arrives while the server is still sending the rest.
func TestProxyPassesVideoOnAsItArrives(t *testing.T) {
	for name, profile := range map[string]string{"plain": "", "tls": "chrome_133"} {
		t.Run(name, func(t *testing.T) {
			proxy := serveProxy(t)
			rest := make(chan struct{})
			const half = 64 << 10
			site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "video/mp4")
				w.Header().Set("Content-Length", fmt.Sprint(2*half))
				w.Write(make([]byte, half))
				w.(http.Flusher).Flush()
				select {
				case <-rest:
				case <-r.Context().Done():
				}
				w.Write(make([]byte, half))
			})
			client := &http.Client{Timeout: 5 * time.Second}
			res, err := client.Get(BuildProxyURL(proxy, site.URL+"/v.mp4", nil, profile))
			require.NoError(t, err)
			defer res.Body.Close()
			assert.EqualValues(t, 2*half, res.ContentLength)
			_, err = io.ReadFull(res.Body, make([]byte, half/2))
			require.NoError(t, err)
			close(rest)
			n, err := io.Copy(io.Discard, res.Body)
			require.NoError(t, err)
			assert.EqualValues(t, 2*half-half/2, n)
		})
	}
}

// A paused player does not read; that is not the server's silence.
func TestProxyWaitsForPausedPlayer(t *testing.T) {
	old := streamStallTimeout
	streamStallTimeout = 200 * time.Millisecond
	t.Cleanup(func() { streamStallTimeout = old })
	proxy := serveProxy(t)
	const size = 32 << 20 // more than the sockets hold
	site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Length", fmt.Sprint(size))
		w.Write(make([]byte, size))
	})
	res, err := http.Get(BuildProxyURL(proxy, site.URL+"/v.mp4", nil, ""))
	require.NoError(t, err)
	defer res.Body.Close()
	time.Sleep(time.Second)
	n, err := io.Copy(io.Discard, res.Body)
	require.NoError(t, err)
	assert.EqualValues(t, size, n)
}

func TestProxyPassesRangeStatusAndHead(t *testing.T) {
	proxy := serveProxy(t)
	site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/403" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		http.ServeContent(w, r, "v.mp4", time.Time{}, strings.NewReader("0123456789"))
	})
	video := BuildProxyURL(proxy, site.URL+"/v.mp4", nil, "")
	res, body := fetch(t, video, "Range", "bytes=2-4")
	assert.Equal(t, 206, res.StatusCode)
	assert.Equal(t, "bytes 2-4/10", res.Header.Get("Content-Range"))
	assert.Equal(t, "234", body)

	res, err := http.Head(video)
	require.NoError(t, err)
	assert.EqualValues(t, 10, res.ContentLength)

	res, _ = fetch(t, BuildProxyURL(proxy, site.URL+"/403", nil, ""))
	assert.Equal(t, 403, res.StatusCode)
	assert.Empty(t, res.Header.Get(proxyErrorHeader))

	// the address as path, as the app's own requests have it
	_, body = fetch(t, proxy+"/proxy/x?"+proxyURLParam+"=")
	assert.Equal(t, "Empty target URL", body)

	gone := site.URL
	site.Close()
	res, _ = fetch(t, BuildProxyURL(proxy, gone+"/v.mp4", nil, ""))
	assert.Equal(t, 502, res.StatusCode)
	assert.Equal(t, "1", res.Header.Get(proxyErrorHeader))
}

func TestCoreAddressSkipsUpstreamProxy(t *testing.T) {
	initTestDB(t)
	Init()
	db.SetAppSetting("Proxy", "socks5://192.0.2.1:1080")
	t.Cleanup(func() { db.SetAppSetting("Proxy", "") })
	own, err := PrepareProxy(nil, BuildProxyURL(ProxyOrigin(), "https://a.example/s.ts", nil, ""))
	require.NoError(t, err)
	assert.Same(t, defaultClient, own)
	other, err := PrepareProxy(nil, "https://a.example/s.ts")
	require.NoError(t, err)
	assert.NotSame(t, defaultClient, other)
}

func TestProxyServesOneVariant(t *testing.T) {
	proxy := serveProxy(t)
	const master = `#EXTM3U
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="lo",NAME="en",DEFAULT=YES,URI="lo.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="hi",NAME="fr",DEFAULT=NO,URI="hi-fr.m3u8"
#EXT-X-MEDIA:TYPE=AUDIO,GROUP-ID="hi",NAME="en",DEFAULT=YES,URI="hi-en.m3u8"
#EXT-X-MEDIA:TYPE=SUBTITLES,GROUP-ID="s",NAME="en",URI="s.m3u8"
#EXT-X-STREAM-INF:BANDWIDTH=1,AUDIO="lo"
360.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=9,AUDIO="hi",SUBTITLES="s"

1080.m3u8
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=1,URI="i.m3u8"
`
	const media = "#EXTM3U\n#EXTINF:4,\na.ts\n#EXTINF:4,\nb.ts\n"
	site := serveSite(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/media" {
			io.WriteString(w, media)
			return
		}
		io.WriteString(w, master)
	})
	// the targets of every link in the answer
	targets := func(path, variant string) (out []string) {
		_, body := fetch(t, BuildProxyURL(proxy, site.URL+path, nil, "")+variant)
		for _, m := range regexp.MustCompile(`__u=([\w-]+)`).FindAllStringSubmatch(body, -1) {
			raw, err := base64.RawURLEncoding.DecodeString(m[1])
			require.NoError(t, err)
			out = append(out, strings.TrimPrefix(string(raw), site.URL))
		}
		return out
	}
	named := func(path string) string {
		return "&__v=" + base64.RawURLEncoding.EncodeToString([]byte(site.URL+path))
	}
	assert.Equal(t, []string{"/hi-en.m3u8", "/1080.m3u8"}, targets("/master", named("/1080.m3u8")))
	assert.Equal(t, []string{"/lo.m3u8", "/360.m3u8"}, targets("/master", "&__v="))
	assert.Equal(t, []string{"/lo.m3u8", "/360.m3u8"}, targets("/master", named("/gone.m3u8")))
	assert.Len(t, targets("/master", ""), 7)
	assert.Equal(t, []string{"/a.ts", "/b.ts"}, targets("/media", "&__v="))
}
