package download

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/grafov/m3u8"
	"github.com/miru-project/miru-core/pkg/network"
	"github.com/miru-project/miru-core/proto/generate/proto"
)

// unwrapProxy resolves a stream-proxy URL to its real target. The download
// sheet hands the probe the PROXIED url (miru-core rewrites resolved streams
// through its own proxy), and the variant URIs inside a master playlist are
// relative to the REAL url — probing the proxy form measures nothing.
func unwrapProxy(u string) string {
	real, _ := network.ResolveProxyTarget(u)
	return real
}

// ProbeMedia answers "what is this URL and how big will it likely be" WITHOUT
// queueing a download.
//
// Every size it returns is an ESTIMATE unless the asset is a single file with a
// measurable Content-Length: for HLS, the only declared number is the master
// playlist's EXT-X-STREAM-INF BANDWIDTH (bits/s), and per-variant segment
// lengths are unknowable until each media playlist is fetched. The response says
// which kind of number it produced (`estimated`), so the UI can prefix "~".
func ProbeMedia(url string, mediaType string, headers map[string]string) (*proto.ProbeMediaResponse, error) {
	if strings.TrimSpace(url) == "" {
		return nil, errors.New("probe: empty url")
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" {
		mediaType = inferMediaTypeFromURL(url)
	}

	switch {
	case mediaType == "hls" || isHlsUrl(url):
		return probeHls(url, headers)
	case mediaType == "mp4":
		return probeSingleFile(url, headers)
	case mediaType == "magnet" || mediaType == "torrent":
		// A torrent's size lives in its metainfo, which the frontend resolves
		// into a file tree. Nothing to probe server-side.
		return &proto.ProbeMediaResponse{MediaType: mediaType}, nil
	default:
		// Unknown extension (common for embed endpoints): a playlist decodes
		// into a ladder, anything else answers a Content-Length.
		if probe, err := probeHls(url, headers); err == nil {
			return probe, nil
		}
		return probeSingleFile(url, headers)
	}
}

// probeHls reports the variant ladder of a master playlist, or a duration-based
// estimate for a media playlist.
func probeHls(url string, headers map[string]string) (*proto.ProbeMediaResponse, error) {
	realURL := unwrapProxy(url)
	body, err := fetchPlaylistText(url, headers)
	if err != nil {
		return nil, err
	}
	playlist, kind, err := decodePlaylist(body, url)
	if err != nil {
		return nil, err
	}

	if kind == m3u8.MASTER {
		master, ok := playlist.(*m3u8.MasterPlaylist)
		if !ok {
			return nil, fmt.Errorf("probe: unexpected master playlist type %T", playlist)
		}
		resp := &proto.ProbeMediaResponse{MediaType: "hls", Estimated: true}
		for _, variant := range master.Variants {
			if variant == nil {
				continue
			}
			variantUrl := parsePath(realURL, variant.URI)
			seconds := mediaPlaylistSeconds(variantUrl, headers)
			size := estimateFromBandwidth(variant, seconds)
			resp.Variants = append(resp.Variants, &proto.AvailableHlsVariant{
				Resolution:     variant.Resolution,
				Url:            variantUrl,
				Codec:          variant.Codecs,
				Bandwidth:      int64(variant.Bandwidth),
				EstimatedBytes: size,
			})
			// The headline number is the largest rung: that is the file a user
			// asking "how big is this" usually means, and the UI swaps in the
			// per-variant figure once a rung is selected.
			if size > resp.EstimatedBytes {
				resp.EstimatedBytes = size
			}
			if seconds > resp.DurationSeconds {
				resp.DurationSeconds = seconds
			}
		}
		return resp, nil
	}

	media, ok := playlist.(*m3u8.MediaPlaylist)
	if !ok {
		return nil, fmt.Errorf("probe: unexpected media playlist type %T", playlist)
	}
	seconds := segmentDuration(media.Segments)
	resp := &proto.ProbeMediaResponse{
		MediaType:       "hls",
		DurationSeconds: seconds,
		Estimated:       true,
	}
	// A media playlist only hints at size via EXT-X-BITRATE; without it the
	// duration alone is truthful, so no byte figure is invented.
	if bitrate := mediaBitrate(media); bitrate > 0 && seconds > 0 {
		size := int64(float64(bitrate) / 8.0 * seconds)
		resp.EstimatedBytes = size
		resp.Variants = []*proto.AvailableHlsVariant{{
			Url:            url,
			EstimatedBytes: size,
			Bandwidth:      bitrate,
		}}
	}
	return resp, nil
}

// mediaPlaylistSeconds fetches one variant's media playlist and sums its
// EXTINF values. 0 means "unknown" — the caller then reports a bandwidth with no
// byte figure instead of a fabricated size.
func mediaPlaylistSeconds(url string, headers map[string]string) float64 {
	if url == "" {
		return 0
	}
	body, err := fetchPlaylistText(url, headers)
	if err != nil {
		return 0
	}
	playlist, kind, err := decodePlaylist(body, url)
	if err != nil || kind != m3u8.MEDIA {
		return 0
	}
	media, ok := playlist.(*m3u8.MediaPlaylist)
	if !ok {
		return 0
	}
	return segmentDuration(media.Segments)
}

// segmentDuration sums EXTINF values.
func segmentDuration(segments []*m3u8.MediaSegment) float64 {
	var total float64
	for _, segment := range segments {
		if segment == nil || segment.Duration <= 0 {
			continue
		}
		total += segment.Duration
	}
	return total
}

// estimateFromBandwidth converts bits/s over `seconds` into bytes.
//
// AVERAGE-BANDWIDTH predicts the file far better than BANDWIDTH (a peak), so it
// wins when the playlist declares it.
func estimateFromBandwidth(variant *m3u8.Variant, seconds float64) int64 {
	if variant.Bandwidth == 0 || seconds <= 0 {
		return 0
	}
	bandwidth := variant.Bandwidth
	if variant.AverageBandwidth > 0 {
		bandwidth = variant.AverageBandwidth
	}
	return int64(float64(bandwidth) / 8.0 * seconds)
}

// mediaBitrate reads EXT-X-BITRATE (kbit/s) out of the playlist's custom tags;
// m3u8 v0.12 does not expose it as a typed field.
func mediaBitrate(media *m3u8.MediaPlaylist) int64 {
	for _, tag := range media.Custom {
		name, value, ok := splitCustomTag(tag.String())
		if !ok || name != "EXT-X-BITRATE" {
			continue
		}
		kbps, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
		if err != nil {
			continue
		}
		return int64(kbps * 1000)
	}
	return 0
}

// splitCustomTag splits `#EXT-X-FOO:value` into name and value.
func splitCustomTag(tag string) (string, string, bool) {
	trimmed := strings.TrimPrefix(strings.TrimSpace(tag), "#")
	name, value, found := strings.Cut(trimmed, ":")
	if !found {
		return "", "", false
	}
	return name, value, true
}

// probeSingleFile measures a direct media file.
//
// A ranged GET of one byte is used instead of HEAD: plenty of CDNs answer HEAD
// with 403, and the one-byte range still carries Content-Range with the full
// size.
func probeSingleFile(url string, headers map[string]string) (*proto.ProbeMediaResponse, error) {
	resp := &proto.ProbeMediaResponse{MediaType: "mp4"}

	head, err := network.Request[[]byte](url, &network.RequestOptions{
		Headers: withRange(headers),
		Method:  "GET",
	}, network.ReadAll)
	if err != nil {
		return nil, fmt.Errorf("probe %s: %w", url, err)
	}
	if head.StatusCode >= 400 && head.StatusCode != 206 {
		return nil, fmt.Errorf("probe %s: HTTP status %d", url, head.StatusCode)
	}

	// A 206 answers the byte we asked for, so its Content-Length is 1 — the
	// total lives in Content-Range. Only a 200's Content-Length is the file.
	size := contentRangeSize(head.Headers)
	if size <= 0 {
		size = contentLength(head.Headers)
	}
	if size <= 0 {
		return resp, nil
	}
	resp.EstimatedBytes = size
	// A Content-Length is measured, not guessed.
	resp.Estimated = false
	resp.Variants = []*proto.AvailableHlsVariant{{
		Url:            url,
		EstimatedBytes: size,
	}}
	return resp, nil
}

// withRange asks for the first byte so a CDN that refuses HEAD still answers
// with Content-Range.
func withRange(headers map[string]string) map[string]string {
	out := make(map[string]string, len(headers)+1)
	for key, value := range headers {
		out[key] = value
	}
	out["Range"] = "bytes=0-0"
	return out
}

func contentLength(headers map[string]string) int64 {
	for key, value := range headers {
		if strings.EqualFold(key, "Content-Length") {
			if n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64); err == nil {
				return n
			}
		}
	}
	return 0
}

// contentRangeSize parses `bytes 0-0/123456` -> 123456.
func contentRangeSize(headers map[string]string) int64 {
	for key, value := range headers {
		if !strings.EqualFold(key, "Content-Range") {
			continue
		}
		_, total, found := strings.Cut(value, "/")
		if !found {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(total), 10, 64); err == nil {
			return n
		}
	}
	return 0
}
