package download

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	log "github.com/miru-project/miru-core/pkg/logger"

	"github.com/grafov/m3u8"
	"github.com/miru-project/miru-core/pkg/network"
)

func hlsDecrypt(enc []byte, key []byte, iv []byte) ([]byte, error) {

	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	if len(enc)%aes.BlockSize != 0 {
		return nil, errors.New("ciphertext is not a multiple of the block size")
	}
	mode := cipher.NewCBCDecrypter(block, []byte(iv))
	decrypted := make([]byte, len(enc))
	mode.CryptBlocks(decrypted, enc)
	return decrypted, nil
}

// fetchPlaylistText downloads an m3u8 playlist through the validated fetcher
// (status/empty checks + retries), so an HTML error page or expired signed
// URL surfaces as a clear fetch error instead of reaching the decoder.
func fetchPlaylistText(url string, headers map[string]string) (string, error) {
	body, e := fetchHlsResource(url, headers)
	if e != nil {
		return "", fmt.Errorf("playlist fetch failed: %w", e)
	}
	return string(body), nil
}

// decodePlaylist parses m3u8 text, wrapping decoder errors with the source
// URL and a leading body snippet so "#EXTM3U absent" style failures are
// diagnosable from the toast alone.
func decodePlaylist(text string, sourceUrl string) (m3u8.Playlist, m3u8.ListType, error) {
	o := bytes.NewBufferString(text)
	pl, li, e := m3u8.Decode(*o, true)
	if e != nil {
		snippet := strings.TrimSpace(text)
		if len(snippet) > 80 {
			snippet = snippet[:80]
		}
		return nil, 0, fmt.Errorf(
			"%s is not a valid m3u8 playlist: %w (body starts with %q)",
			sourceUrl, e, snippet)
	}
	return pl, li, nil
}

func downloadHls(filePath string, url string, headers map[string]string, title string, pkg string, key string, detailUrl string, watchUrl string, category Category) (MultipleLinkJson, error) {

	// Get hls content from url
	res, e := fetchPlaylistText(url, headers)
	if e != nil {
		return MultipleLinkJson{}, e
	}

	// Decode the m3u8 file
	log.Println("Decode m3u8 file:", url)
	pl, li, e := decodePlaylist(res, url)
	if e != nil {
		return MultipleLinkJson{}, e
	}

	// Handle master playlist
	if li == m3u8.MASTER {

		playList := pl.(*m3u8.MasterPlaylist)

		return MultipleLinkJson{
			VariantSummary: avaliableVarient(playList.Variants, url),
			Variant:        playList.Variants,
		}, nil

	}

	// Handle media playlist
	playList := pl.(*m3u8.MediaPlaylist)
	// Filter out nil segments
	playList.Segments = filterSegments(playList.Segments)
	// Generate random task id
	taskId := genTaskID()
	// Initialize the status
	p := &Progress{
		Progrss:   0,
		Names:     &[]string{},
		Total:     len(playList.Segments),
		Status:    Downloading,
		MediaType: Hls,
		Category:  category,
		TaskID:    taskId,
		Title:     title,
		Package:   pkg,
		Key:       key,
		URL:       []string{url},
		SavePath:  filePath,
		Headers:   headers,
		DetailUrl: detailUrl,
		WatchUrl:  watchUrl,
	}
	statusMap.Store(taskId, p)
	p.SyncDB()

	hlsParam := &HlsTaskParam{
		TaskParam:   TaskParam{taskID: taskId},
		playList:    playList,
		filePath:    filePath,
		headers:     headers,
		playListUrl: url,
		keyResolver: newHlsKeyResolver(url, headers),
	}
	taskParams.Store(taskId, hlsParam)
	claimSegmentFolder(network.SanitizeFolderPath(filePath), url, playList)

	// Honour the concurrency cap, the priority queue and the per-detail-entry
	// slot when first starting: the submit parks as Queued when it may not
	// run yet, exactly like the torrent engine's submit.
	enqueueOrStart(taskId)
	return MultipleLinkJson{IsDownloading: true, TaskID: taskId}, nil

}
func filterSegments(segments []*m3u8.MediaSegment) []*m3u8.MediaSegment {
	lis := make([]*m3u8.MediaSegment, 0)

	for _, s := range segments {
		if s == nil {
			continue
		}
		lis = append(lis, s)
	}

	return lis
}
func getIV(keyMeta *m3u8.Key, seqNo uint64) []byte {
	// EXT-X-KEY IV is a hex literal ("0x...") per the HLS spec; decode it
	// properly instead of taking the ASCII bytes of the string.
	if keyMeta != nil && keyMeta.IV != "" {
		raw := strings.TrimPrefix(strings.TrimPrefix(keyMeta.IV, "0x"), "0X")
		if len(raw) < 32 {
			raw = strings.Repeat("0", 32-len(raw)) + raw
		}
		if decoded, err := hex.DecodeString(raw); err == nil && len(decoded) == 16 {
			return decoded
		}
	}
	// Default IV is the media sequence number as a big-endian 128-bit value.
	iv := make([]byte, 16)
	iv[8] = byte(seqNo >> 56)
	iv[9] = byte(seqNo >> 48)
	iv[10] = byte(seqNo >> 40)
	iv[11] = byte(seqNo >> 32)
	iv[12] = byte(seqNo >> 24)
	iv[13] = byte(seqNo >> 16)
	iv[14] = byte(seqNo >> 8)
	iv[15] = byte(seqNo)
	return iv
}

func avaliableVarient(variants []*m3u8.Variant, prevUrl string) []*AvailableHlsVariant {

	lis := make([]*AvailableHlsVariant, 0)

	for _, v := range variants {

		if v == nil {
			continue
		}

		lis = append(lis, &AvailableHlsVariant{
			Resolution: v.Resolution,
			Url:        parsePath(prevUrl, v.URI),
			Codecs:     v.Codecs,
		})
	}

	return lis
}

// fetchHlsResource downloads one HLS resource (media segment or key) and
// validates the response. network.Request only reports transport errors, so
// without the status/size checks a 403/404 error page would be saved as a
// "good" segment and corrupt the eventual FFmpeg merge. Transient failures
// (network errors, 5xx, 408/429, empty bodies) are retried with exponential
// backoff; permanent 4xx fail immediately.
func fetchHlsResource(url string, headers map[string]string) ([]byte, error) {
	return fetchHlsChecked(url, headers, nil)
}

// fetchHlsChecked is fetchHlsResource with a content check: a body that
// [check] rejects counts as a transient failure and is fetched again.
func fetchHlsChecked(url string, headers map[string]string, check func([]byte) error) ([]byte, error) {
	const attempts = 3
	var lastErr error
	for attempt := 1; attempt <= attempts; attempt++ {
		if attempt > 1 {
			time.Sleep(time.Duration(1<<(attempt-2)) * 500 * time.Millisecond)
		}
		res, e := network.Request[[]byte](url,
			&network.RequestOptions{Headers: headers, Method: "GET"}, network.ReadAll)
		if e != nil {
			lastErr = e
			continue
		}
		if res.StatusCode >= 400 {
			lastErr = fmt.Errorf("HTTP status %d", res.StatusCode)
			if res.StatusCode < 500 && res.StatusCode != 408 && res.StatusCode != 429 {
				return nil, fmt.Errorf("fetch %s: %w", url, lastErr)
			}
			continue
		}
		if len(res.Body) == 0 {
			lastErr = errors.New("empty response body")
			continue
		}
		if check != nil {
			if e := check(res.Body); e != nil {
				lastErr = e
				continue
			}
		}
		return res.Body, nil
	}
	return nil, fmt.Errorf("fetch %s failed after %d attempts: %w", url, attempts, lastErr)
}

// hlsKeyResolver fetches and caches AES-128 keys by URI. Playlists may
// rotate keys mid-stream, so resolution happens per segment instead of once
// per task.
type hlsKeyResolver struct {
	playListUrl string
	headers     map[string]string
	cache       map[string][]byte
}

func newHlsKeyResolver(playListUrl string, headers map[string]string) *hlsKeyResolver {
	return &hlsKeyResolver{
		playListUrl: playListUrl,
		headers:     headers,
		cache:       make(map[string][]byte),
	}
}

// resolve returns the raw key bytes for the given EXT-X-KEY metadata, or
// nil when the segment is unencrypted.
func (r *hlsKeyResolver) resolve(meta *m3u8.Key) ([]byte, error) {
	if meta == nil || meta.Method == "" || meta.Method == "NONE" {
		return nil, nil
	}
	if meta.Method != "AES-128" {
		return nil, fmt.Errorf("unsupported HLS encryption method %q", meta.Method)
	}
	if k, ok := r.cache[meta.URI]; ok {
		return k, nil
	}
	k, e := fetchHlsResource(parsePath(r.playListUrl, meta.URI), r.headers)
	if e != nil {
		return nil, fmt.Errorf("key download failed: %w", e)
	}
	if len(k) != 16 {
		return nil, fmt.Errorf("invalid AES-128 key size %d for %s", len(k), meta.URI)
	}
	r.cache[meta.URI] = k
	return k, nil
}

// maxSegmentPasses bounds how often one run goes back for segments that are
// still missing on disk after the previous pass.
const maxSegmentPasses = 3

// segmentSource is what a segment needs besides its own URI. EXT-X-KEY and
// EXT-X-MAP apply to every following segment until the next tag, and the
// parser only attaches them to the segment right after the tag.
type segmentSource struct {
	key    *m3u8.Key
	init   *m3u8.Map
	mapKey *m3u8.Key
}

func segmentSources(playList *m3u8.MediaPlaylist) []segmentSource {
	sources := make([]segmentSource, len(playList.Segments))
	current := segmentSource{init: playList.Map}
	for i, s := range playList.Segments {
		if s.Key != nil {
			current.key = s.Key
		}
		if s.Map != nil {
			current.init = s.Map
			current.mapKey = current.key
		}
		sources[i] = current
	}
	return sources
}

// fetchSegment downloads and decrypts segment i. A fragmented-MP4 segment is
// not playable without its EXT-X-MAP header, so the header is put in front
// and every file on disk can be opened by itself.
func (param *HlsTaskParam) fetchSegment(i int, source segmentSource) ([]byte, error) {
	s := param.playList.Segments[i]
	key, e := param.keyResolver.resolve(source.key)
	if e != nil {
		return nil, e
	}
	// An encrypted body can only be judged after decryption.
	check := checkSegmentContent
	if key != nil {
		check = nil
	}
	body, e := fetchHlsChecked(parsePath(param.playListUrl, s.URI), param.headers, check)
	if e != nil {
		return nil, e
	}
	if key != nil {
		if body, e = hlsDecrypt(body, key, getIV(source.key, s.SeqId)); e != nil {
			return nil, fmt.Errorf("decrypt failed: %w", e)
		}
		if e = checkSegmentContent(body); e != nil {
			return nil, e
		}
	}
	if source.init == nil || source.init.URI == "" {
		return body, nil
	}
	header, e := param.fetchInit(source)
	if e != nil {
		return nil, fmt.Errorf("init section: %w", e)
	}
	return append(append(make([]byte, 0, len(header)+len(body)), header...), body...), nil
}

// fetchInit returns the EXT-X-MAP header of a segment, downloaded once.
func (param *HlsTaskParam) fetchInit(source segmentSource) ([]byte, error) {
	m := source.init
	id := fmt.Sprintf("%s#%d@%d", m.URI, m.Limit, m.Offset)
	if header, ok := param.inits[id]; ok {
		return header, nil
	}
	header, e := fetchHlsResource(parsePath(param.playListUrl, m.URI), param.headers)
	if e != nil {
		return nil, e
	}
	if m.Limit > 0 && m.Offset >= 0 && int64(len(header)) >= m.Offset+m.Limit {
		header = header[m.Offset : m.Offset+m.Limit]
	}
	// The spec requires an explicit IV when the header itself is encrypted.
	if source.mapKey != nil && source.mapKey.IV != "" {
		key, e := param.keyResolver.resolve(source.mapKey)
		if e != nil {
			return nil, e
		}
		if key != nil {
			if header, e = hlsDecrypt(header, key, getIV(source.mapKey, 0)); e != nil {
				return nil, e
			}
		}
	}
	if param.inits == nil {
		param.inits = make(map[string][]byte)
	}
	param.inits[id] = header
	return header, nil
}

// Download hls segment inside go routine. Only what is missing or damaged on
// disk is fetched, and the folder is checked again before the task moves on
// to Converting.
func downloadSegment(param *HlsTaskParam, ctx context.Context) {

	taskId := param.taskID
	v, _ := statusMap.Load(taskId)
	if v == nil {
		log.Printf("HLS download task %d: status missing, aborting", taskId)
		return
	}
	p := v.(*Progress)

	if param.keyResolver == nil {
		param.keyResolver = newHlsKeyResolver(param.playListUrl, param.headers)
	}
	seg := param.playList.Segments
	sources := segmentSources(param.playList)
	dir := network.SanitizeFolderPath(param.filePath)

	failTask := func(msg string) {
		// A paused or cancelled task already has its status.
		if ctx.Err() != nil {
			return
		}
		log.Printf("HLS task %d failed: %s", taskId, msg)
		// The links may have expired: a retry reads the playlist again.
		param.playList = nil
		p.Status = Failed
		p.Error = msg
		p.SyncDB()
	}

	names, missing := scanSegments(dir, len(seg))
	for pass := 0; len(missing) > 0; pass++ {
		if pass == maxSegmentPasses {
			failTask(fmt.Sprintf("%d of %d segments are still missing or damaged, first: segment %d",
				len(missing), len(seg), missing[0]))
			return
		}
		onDisk := names
		p.Total = len(seg)
		p.Progrss = len(onDisk)
		p.Names = &onDisk

		for _, i := range missing {
			if ctx.Err() != nil {
				log.Printf("HLS download task %d canceled", taskId)
				return
			}

			// Define the file name. Resolve the REAL segment target (a proxy URL
			// carries the original .ts/.m4s extension in its __u param) so the
			// written chunk keeps the correct container extension instead of a
			// garbled proxy placeholder like .ts?__u=....
			name := fmt.Sprintf("%d%s", i, path.Ext(network.ProxyURLTargetName(seg[i].URI)))
			fileName := filepath.Join(dir, network.SanitizeFilename(name))
			p.CurrentDownloading = fileName

			body, e := param.fetchSegment(i, sources[i])
			if ctx.Err() != nil {
				log.Printf("HLS download task %d canceled", taskId)
				return
			}
			if e != nil {
				failTask(fmt.Sprintf("segment %d: %v", i, e))
				return
			}

			// The damaged copy may carry another extension.
			if old, ok := segmentFiles(dir)[i]; ok && old != fileName {
				_ = os.Remove(old)
			}
			if err := saveSegment(fileName, body); err != nil {
				failTask(fmt.Sprintf("segment %d: save failed: %v", i, err))
				return
			}

			p.Progrss++
			p.SyncDB()
			log.Println("Downloaded segment:", seg[i].URI, "to", fileName)
		}
		names, missing = scanSegments(dir, len(seg))
	}
	if ctx.Err() != nil {
		return
	}

	p.Names = &names
	p.Total = len(seg)
	p.Progrss = len(seg)
	p.Status = Converting
	p.Error = ""
	p.SyncDB()
}

func resumeHlsTask(taskId int) error {

	tp, _ := taskParams.Load(taskId)
	if tp == nil {
		return fmt.Errorf("task %d not found", taskId)
	}

	// Check if the task is a hls task
	hlsTaskParam, ok := tp.(*HlsTaskParam)
	if !ok {
		return fmt.Errorf("task %d is not a hls task", taskId)
	}

	sv, _ := statusMap.Load(taskId)
	p := sv.(*Progress)

	// The parsed playList is nil after a backend restart (it is not persisted)
	// and after a failure: fetch it from the stored URL.
	if hlsTaskParam.playList == nil {
		playList, e := fetchPlaylistFunc(hlsTaskParam.playListUrl, hlsTaskParam.headers)
		if e != nil {
			return fmt.Errorf("task %d: %w", taskId, e)
		}
		if p.Total > 0 && p.Total != len(playList.Segments) {
			// Not the list the files on disk belong to.
			log.Printf("HLS task %d: playlist changed from %d to %d segments, starting over",
				taskId, p.Total, len(playList.Segments))
			dir := network.SanitizeFolderPath(hlsTaskParam.filePath)
			clearSegments(dir)
			claimSegmentFolder(dir, hlsTaskParam.playListUrl, playList)
		}
		hlsTaskParam.playList = playList
		// Keys/IVs are resolved lazily per segment by the resolver, so no
		// upfront key download is needed after a restart.
		hlsTaskParam.keyResolver = newHlsKeyResolver(hlsTaskParam.playListUrl, hlsTaskParam.headers)
		hlsTaskParam.inits = nil
	}

	p.Error = ""
	total := len(hlsTaskParam.playList.Segments)
	names, missing := scanSegments(network.SanitizeFolderPath(hlsTaskParam.filePath), total)
	p.Total = total
	p.Progrss = len(names)
	p.Names = &names
	if len(missing) == 0 {
		// Everything is on disk — skip to converting.
		p.Status = Converting
		p.SyncDB()
		return nil
	}

	startDownloadTask(hlsTaskParam, downloadSegment)
	return nil
}

// fetchPlaylistFunc fetches and parses an m3u8 media playlist from [playlistURL].
// It defaults to fetchPlaylist but can be overridden in tests.
var fetchPlaylistFunc = fetchPlaylist

func fetchPlaylist(playlistURL string, headers map[string]string) (*m3u8.MediaPlaylist, error) {
	text, e := fetchPlaylistText(playlistURL, headers)
	if e != nil {
		return nil, e
	}
	pl, li, e := decodePlaylist(text, playlistURL)
	if e != nil {
		return nil, e
	}
	if li != m3u8.MEDIA {
		return nil, fmt.Errorf("URL is not a media playlist")
	}
	playList := pl.(*m3u8.MediaPlaylist)
	playList.Segments = filterSegments(playList.Segments)
	return playList, nil
}

// Summary of available variant
type AvailableHlsVariant struct {
	Resolution string `json:"resolution"`
	Url        string `json:"url"`
	Codecs     string `json:"codec"`
}

type HlsTaskParam struct {
	TaskParam
	playList    *m3u8.MediaPlaylist
	filePath    string
	headers     map[string]string
	playListUrl string
	keyResolver *hlsKeyResolver
	// inits caches the EXT-X-MAP headers of fragmented-MP4 playlists.
	inits map[string][]byte
}

// A Multiple response Json for hls that can be used on master playlist and media playlist
type MultipleLinkJson struct {
	Header         map[string]string      `json:"header"`
	IsDownloading  bool                   `json:"is_downloading"`
	Key            m3u8.Key               `json:"key"`
	TaskID         int                    `json:"task_id"`
	VariantSummary []*AvailableHlsVariant `json:"variant_summary"`
	Variant        []*m3u8.Variant        `json:"variant"`
}
