package network

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/valyala/fasthttp"
)

// Supplied playlists are served without asking the site, at every level;
// everything they point to is still fetched with the mirror's headers.
func TestProxyServesStoredPlaylists(t *testing.T) {
	Init()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v/seg-0.png" {
			t.Errorf("the site was asked for %s", r.URL.Path)
		}
		if r.Header.Get("Referer") != "https://site.example/" {
			t.Errorf("Referer = %q", r.Header.Get("Referer"))
		}
		fmt.Fprint(w, "segment")
	}))
	defer server.Close()
	StorePlaylists(map[string]string{
		server.URL + "/master.m3u8?token=a": "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1\nv/video.m3u8\n",
		server.URL + "/v/video.m3u8":        "#EXTM3U\n#EXTINF:6,\nseg-0.png\n",
	})

	for _, profile := range []string{"chrome_133", ""} {
		next := BuildProxyURL("http://127.0.0.1:3000", server.URL+"/master.m3u8?token=a",
			map[string]string{"Referer": "https://site.example/"}, profile)
		body := ""
		for range 3 {
			ctx := &fasthttp.RequestCtx{}
			ctx.Request.SetRequestURI(next)
			Proxy(ctx)
			body = string(ctx.Response.Body())
			lines := strings.Split(strings.TrimSpace(body), "\n")
			next = lines[len(lines)-1]
		}
		if body != "segment" {
			t.Errorf("profile %q: ended at %q", profile, body)
		}
	}
}

func TestStorePlaylistsLimits(t *testing.T) {
	StorePlaylists(map[string]string{"https://a.example/x": "not a playlist"})
	if _, ok := storedPlaylist("https://a.example/x"); ok {
		t.Error("stored a text that is not a playlist")
	}
	for i := range maxStoredPlaylists + 1 {
		StorePlaylists(map[string]string{fmt.Sprintf("https://a.example/%d", i): "#EXTM3U"})
	}
	if _, ok := storedPlaylist("https://a.example/0"); ok {
		t.Error("the oldest playlist was kept")
	}
	if _, ok := storedPlaylist(fmt.Sprintf("https://a.example/%d", maxStoredPlaylists)); !ok || len(playlists.text) != maxStoredPlaylists {
		t.Errorf("newest kept = %v, %d stored", ok, len(playlists.text))
	}
}
