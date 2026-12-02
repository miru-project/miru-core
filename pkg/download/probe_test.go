package download

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/miru-project/miru-core/pkg/network"
)

// The network package keeps a package-level cookie jar that only Init() builds;
// without it every request through Request/FetchString dereferences a nil jar.
// torrent_integration_test.go already owns the shared `networkOnce`, so this
// helper reuses it rather than declaring a second one.
func initProbeNetwork() {
	networkOnce.Do(func() { network.Init() })
}

// masterPlaylist is a two-rung master with an explicit AverageBandwidth on the
// first rung, so the preference for average over peak is exercised.
const masterPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-STREAM-INF:BANDWIDTH=5000000,AVERAGE-BANDWIDTH=4000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"
1080/index.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=2000000,RESOLUTION=1280x720,CODECS="avc1.4d401f,mp4a.40.2"
720/index.m3u8
`

// mediaPlaylist is exactly 100 seconds of one segment.
const mediaPlaylist = `#EXTM3U
#EXT-X-VERSION:3
#EXT-X-TARGETDURATION:100
#EXT-X-PLAYLIST-TYPE:VOD
#EXTINF:100.0,
seg0.ts
#EXT-X-ENDLIST
`

func hlsServer(t *testing.T) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(masterPlaylist))
	})
	for _, path := range []string{"/1080/index.m3u8", "/720/index.m3u8"} {
		mux.HandleFunc(path, func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(mediaPlaylist))
		})
	}
	return httptest.NewServer(mux)
}

func TestProbeMediaMasterLadder(t *testing.T) {
	initProbeNetwork()
	server := hlsServer(t)
	defer server.Close()

	probe, err := ProbeMedia(server.URL+"/master.m3u8", "hls", nil)
	if err != nil {
		t.Fatalf("ProbeMedia: %v", err)
	}
	if probe.MediaType != "hls" {
		t.Fatalf("media type = %q, want hls", probe.MediaType)
	}
	if !probe.Estimated {
		t.Error("a bitrate-derived size must be marked estimated")
	}
	if got := probe.DurationSeconds; got != 100 {
		t.Errorf("duration = %v, want 100", got)
	}
	if len(probe.Variants) != 2 {
		t.Fatalf("variants = %d, want 2", len(probe.Variants))
	}

	// 1080p declares AVERAGE-BANDWIDTH=4000000 over 100s => 50_000_000 bytes.
	// Using the peak (5_000_000) would give 62_500_000, so this pins the
	// average-over-peak preference.
	hd := probe.Variants[0]
	if hd.Resolution != "1920x1080" {
		t.Errorf("resolution = %q", hd.Resolution)
	}
	if want := int64(50_000_000); hd.EstimatedBytes != want {
		t.Errorf("1080p estimate = %d, want %d", hd.EstimatedBytes, want)
	}
	if want := int64(5_000_000); hd.Bandwidth != want {
		t.Errorf("1080p bandwidth = %d, want %d", hd.Bandwidth, want)
	}

	// 720p has no average, so it uses BANDWIDTH=2000000 over 100s => 25_000_000.
	sd := probe.Variants[1]
	if want := int64(25_000_000); sd.EstimatedBytes != want {
		t.Errorf("720p estimate = %d, want %d", sd.EstimatedBytes, want)
	}

	// The headline number is the largest rung.
	if probe.EstimatedBytes != hd.EstimatedBytes {
		t.Errorf("headline = %d, want the largest rung %d", probe.EstimatedBytes, hd.EstimatedBytes)
	}
	if !strings.Contains(hd.Url, "/1080/index.m3u8") {
		t.Errorf("variant url = %q, want it resolved against the master", hd.Url)
	}
}

func TestProbeMediaSingleFileContentLength(t *testing.T) {
	const size = 384 * 1024 * 1024
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A ranged request must be answered with 206 + Content-Range, the shape
		// a CDN uses when it refuses HEAD.
		if r.Header.Get("Range") == "bytes=0-0" {
			w.Header().Set("Content-Range", "bytes 0-0/402653184")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = w.Write([]byte{0})
			return
		}
		w.Header().Set("Content-Length", "402653184")
		_, _ = w.Write([]byte{0})
	}))
	defer server.Close()

	probe, err := ProbeMedia(server.URL+"/ep.mp4", "mp4", nil)
	if err != nil {
		t.Fatalf("ProbeMedia: %v", err)
	}
	if probe.Estimated {
		t.Error("a Content-Length-derived size is measured, not estimated")
	}
	if probe.EstimatedBytes != size {
		t.Errorf("size = %d, want %d", probe.EstimatedBytes, size)
	}
}

func TestProbeMediaTorrentHasNoSize(t *testing.T) {
	probe, err := ProbeMedia("magnet:?xt=urn:btih:deadbeef", "magnet", nil)
	if err != nil {
		t.Fatalf("ProbeMedia: %v", err)
	}
	// The frontend owns torrent metainfo; probing must not invent a size.
	if probe.EstimatedBytes != 0 {
		t.Errorf("torrent estimate = %d, want 0", probe.EstimatedBytes)
	}
	if probe.MediaType != "magnet" {
		t.Errorf("media type = %q", probe.MediaType)
	}
}

func TestProbeMediaEmptyURL(t *testing.T) {
	if _, err := ProbeMedia("  ", "hls", nil); err == nil {
		t.Fatal("an empty url must be rejected")
	}
}

func TestSegmentDuration(t *testing.T) {
	if got := segmentDuration(filterSegments(nil)); got != 0 {
		t.Errorf("nil segments = %v, want 0", got)
	}
}

func TestContentRangeSize(t *testing.T) {
	cases := map[string]int64{
		"bytes 0-0/123456": 123456,
		"bytes 0-0/*":      0,
		"":                 0,
	}
	for header, want := range cases {
		got := contentRangeSize(map[string]string{"content-range": header})
		if got != want {
			t.Errorf("contentRangeSize(%q) = %d, want %d", header, got, want)
		}
	}
}
