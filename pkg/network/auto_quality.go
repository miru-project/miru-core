package network

import (
	"bufio"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/valyala/fasthttp"
)

// Automatic quality: the player gets one playlist, and the variant of every
// segment is chosen when it is asked for. Players follow the change without a
// gap as long as the variants are cut alike, which is checked first; a stream
// that is not cut alike stays at the variant it started with.
const (
	// proxyAutoParam asks for it: "1" on a master playlist, the session on the
	// playlist and segments below it.
	proxyAutoParam = "__a"
	// proxyIndexParam is the place of a segment in its playlist.
	proxyIndexParam = "__i"

	autoRoom        = 1.3 // times its bitrate, to choose a variant
	autoKeep        = 1.1 // times its bitrate, to stay with it
	autoRaiseAfter  = 2   // segments in a row with room for more
	autoMaxSessions = 32
	autoHeadSize    = 16 << 10
)

type autoVariant struct {
	url    string
	rate   float64 // bytes per second
	audio  string  // rendition group
	codec  string  // of the picture, "avc1"
	size   string  // resolution, "1280x720"
	list   *autoPlaylist
	banned bool
}

// autoPlaylist is a playlist that may be mixed with others like it.
type autoPlaylist struct {
	urls   []string
	starts []float64
	keys   []segmentKey
}

func (p *autoPlaylist) encrypted() bool {
	return slices.ContainsFunc(p.keys, func(k segmentKey) bool { return k.uri != "" })
}

type autoSession struct {
	sync.Mutex
	variants []*autoVariant // lowest first
	current  int
	raise    int
	served   map[int]int // segment: variant
	plain    bool        // the playlist cannot be mixed
	fast     float64     // bytes per second, of the last segments
	slow     float64

	layout string  // tracks of the transport stream
	offset float64 // its clock against the playlist's
}

var autoSessions = struct {
	sync.Mutex
	byID  map[string]*autoSession
	order []string
	speed float64      // the last estimate, where the next video starts
	last  *autoSession // of the video opened last; nil without a choice
}{byID: map[string]*autoSession{}}

func findAutoSession(id string) *autoSession {
	autoSessions.Lock()
	defer autoSessions.Unlock()
	return autoSessions.byID[id]
}

var (
	bandwidthAttr  = regexp.MustCompile(`[:,]BANDWIDTH=(\d+)`)
	averageAttr    = regexp.MustCompile(`[:,]AVERAGE-BANDWIDTH=(\d+)`)
	resolutionAttr = regexp.MustCompile(`[:,]RESOLUTION=(\d+x\d+)`)
	codecsAttr     = regexp.MustCompile(`[:,]CODECS="([^"]*)"`)
	videoCodec     = regexp.MustCompile(`\b(avc|hvc|hev|vp0?9|av01|dvh)\w*`)
)

// newAutoSession reads the variants of a master playlist. The first one decides
// which others fit it. Nil where there is nothing to choose.
func newAutoSession(master, baseURL string) *autoSession {
	base, err := url.Parse(baseURL)
	if err != nil {
		return nil
	}
	var all []*autoVariant
	info := ""
	for line := range strings.Lines(master) {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			info = line
			continue
		}
		if line == "" || line[0] == '#' || info == "" {
			continue
		}
		ref, err := url.Parse(line)
		rate := bandwidthAttr.FindStringSubmatch(info)
		if average := averageAttr.FindStringSubmatch(info); average != nil {
			rate = average
		}
		if err == nil && rate != nil {
			bits, _ := strconv.ParseFloat(rate[1], 64)
			v := &autoVariant{
				url:  base.ResolveReference(ref).String(),
				rate: bits / 8,
			}
			if m := resolutionAttr.FindStringSubmatch(info); m != nil {
				v.size = m[1]
			}
			if m := audioGroupAttr.FindStringSubmatch(info); m != nil {
				v.audio = m[1]
			}
			if m := codecsAttr.FindStringSubmatch(info); m != nil {
				v.codec = videoCodec.FindString(m[1])
				v.codec, _, _ = strings.Cut(v.codec, ".")
			}
			all = append(all, v)
		}
		info = ""
	}
	if len(all) == 0 {
		return nil
	}
	first := all[0]
	s := &autoSession{served: map[int]int{}}
	for _, v := range all {
		if v.audio == first.audio && v.codec == first.codec && (v.size == "") == (first.size == "") && v.rate > 0 {
			s.variants = append(s.variants, v)
		}
	}
	if len(s.variants) < 2 {
		return nil
	}
	slices.SortStableFunc(s.variants, func(a, b *autoVariant) int {
		return int(math.Copysign(1, a.rate-b.rate))
	})
	s.current = max(0, slices.Index(s.variants, first))
	return s
}

// autoMaster answers a master playlist for automatic quality: the variant to
// start with, its link marked with the session.
func autoMaster(master, baseURL string, rewrite func(string) string) string {
	s := newAutoSession(master, baseURL)
	if s == nil {
		autoSessions.Lock()
		autoSessions.last = nil
		autoSessions.Unlock()
		return rewrite(singleVariant(master, baseURL, ""))
	}
	var random [8]byte
	rand.Read(random[:])
	id := hex.EncodeToString(random[:])

	autoSessions.Lock()
	if autoSessions.speed > 0 {
		s.fast, s.slow = autoSessions.speed, autoSessions.speed
		s.current = s.fitting(autoSessions.speed)
	}
	autoSessions.byID[id] = s
	autoSessions.last = s
	autoSessions.order = append(autoSessions.order, id)
	if len(autoSessions.order) > autoMaxSessions {
		delete(autoSessions.byID, autoSessions.order[0])
		autoSessions.order = autoSessions.order[1:]
	}
	autoSessions.Unlock()

	return markLinks(rewrite(singleVariant(master, baseURL, s.variants[s.current].url)), func(int) string {
		return "&" + proxyAutoParam + "=" + id
	})
}

// autoMedia marks the segments of the session's first playlist. One that cannot
// be mixed is served as any other. Encrypted segments are decrypted here, as
// every variant may have its own key; open fetches the first to be sure of it.
func (s *autoSession) autoMedia(id, variant, text, baseURL string, rewrite func(string) string, open opener) string {
	list := parseAutoPlaylist(text, baseURL)
	if list != nil && list.encrypted() {
		first := list.keys[slices.IndexFunc(list.keys, func(k segmentKey) bool { return k.uri != "" })]
		if _, err := loadKey(first.uri, open); err != nil {
			list = nil
		} else {
			text = withoutKeys(text)
		}
	}
	if list == nil || !s.know(variant, list) {
		s.Lock()
		s.plain = true
		s.Unlock()
		return rewrite(text)
	}
	return markLinks(rewrite(text), func(i int) string {
		return "&" + proxyAutoParam + "=" + id + "&" + proxyIndexParam + "=" + strconv.Itoa(i) + list.keys[i].param()
	})
}

// autoState is the quality the video opened last gets now ("" when the list
// names no sizes), and whether that can change by itself.
func autoState() (size string, adapts bool) {
	autoSessions.Lock()
	s := autoSessions.last
	autoSessions.Unlock()
	if s == nil {
		return "", false
	}
	s.Lock()
	defer s.Unlock()
	usable := 0
	for _, v := range s.variants {
		if !v.banned {
			usable++
		}
	}
	return s.variants[s.current].size, !s.plain && usable > 1
}

// know keeps the playlist of the variant at address.
func (s *autoSession) know(address string, list *autoPlaylist) bool {
	s.Lock()
	defer s.Unlock()
	for _, v := range s.variants {
		if v.url == address {
			v.list = list
			return true
		}
	}
	return false
}

// markLinks adds to every link that stands on a line of its own.
func markLinks(playlist string, mark func(i int) string) string {
	lines := strings.Split(playlist, "\n")
	i := 0
	for n, line := range lines {
		if line = strings.TrimSpace(line); line != "" && line[0] != '#' {
			lines[n] = line + mark(i)
			i++
		}
	}
	return strings.Join(lines, "\n")
}

// parseAutoPlaylist returns nil for what cannot be mixed: live streams, DRM,
// fragmented MP4 segments, parts of files, and breaks in the clock.
func parseAutoPlaylist(text, baseURL string) *autoPlaylist {
	base, err := url.Parse(baseURL)
	if err != nil || !strings.Contains(text, "#EXT-X-ENDLIST") {
		return nil
	}
	list := &autoPlaylist{}
	at, length := 0.0, 0.0
	key, numbered, sequence := segmentKey{}, false, uint64(0)
	for line := range strings.Lines(text) {
		line = strings.TrimSpace(line)
		switch {
		case line == "":
		case strings.HasPrefix(line, "#EXT-X-MAP"), strings.HasPrefix(line, "#EXT-X-BYTERANGE"),
			strings.HasPrefix(line, "#EXT-X-DISCONTINUITY") && !strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE"):
			return nil
		case strings.HasPrefix(line, "#EXT-X-KEY:"):
			var ok bool
			if key, numbered, ok = parseKey(line, base); !ok {
				return nil
			}
		case strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:"):
			sequence, _ = strconv.ParseUint(strings.TrimSpace(line[len("#EXT-X-MEDIA-SEQUENCE:"):]), 10, 64)
		case strings.HasPrefix(line, "#EXTINF:"):
			value, _, _ := strings.Cut(line[len("#EXTINF:"):], ",")
			length, _ = strconv.ParseFloat(strings.TrimSpace(value), 64)
		case line[0] != '#':
			ref, err := url.Parse(line)
			if err != nil {
				return nil
			}
			if numbered {
				key = key.numbered(sequence + uint64(len(list.urls)))
			}
			list.keys = append(list.keys, key)
			list.urls = append(list.urls, base.ResolveReference(ref).String())
			list.starts = append(list.starts, at)
			at += length
		}
	}
	if len(list.urls) == 0 {
		return nil
	}
	return list
}

// cutLike reports whether both change segments at the same moments.
func (p *autoPlaylist) cutLike(other *autoPlaylist) bool {
	if len(p.starts) != len(other.starts) {
		return false
	}
	for i := range p.starts {
		if math.Abs(p.starts[i]-other.starts[i]) > 0.3 {
			return false
		}
	}
	return true
}

// fitting is the best variant speed has room for, else the lowest.
func (s *autoSession) fitting(speed float64) int {
	best := -1
	for i, v := range s.variants {
		if !v.banned && (best < 0 || v.rate*autoRoom <= speed) {
			best = i
		}
	}
	return max(best, 0)
}

// choose moves current for the next segment.
func (s *autoSession) choose() {
	speed := min(s.fast, s.slow)
	if speed <= 0 {
		return
	}
	best := s.fitting(speed)
	switch {
	case best > s.current:
		if s.raise++; s.raise >= autoRaiseAfter {
			s.current, s.raise = best, 0
		}
	case best < s.current && speed < s.variants[s.current].rate*autoKeep:
		s.current, s.raise = best, 0
	default:
		s.raise = 0
	}
}

// learn takes the time a segment made the player wait for the server.
func (s *autoSession) learn(bytes int64, busy, wall time.Duration) {
	// too little to tell; or it arrived while the player did not read
	if bytes < 64<<10 || busy < wall/2 {
		return
	}
	speed := float64(bytes) / max(busy, time.Millisecond).Seconds()
	s.Lock()
	if s.fast == 0 {
		s.fast, s.slow = speed, speed
	}
	// of the time per byte: one slow segment counts more than a fast one
	s.fast = 1 / (.4/s.fast + .6/speed)
	s.slow = 1 / (.65/s.slow + .35/speed)
	speed = min(s.fast, s.slow)
	s.Unlock()

	autoSessions.Lock()
	autoSessions.speed = speed
	autoSessions.Unlock()
}

// segment returns the address of segment i in the variant to use now. fallback
// is the one the playlist names. again: the rest of one already begun.
func (s *autoSession) segment(i int, fallback string, again bool, load func(string) *autoPlaylist) (string, int) {
	s.Lock()
	known := s.playlist()
	if known == nil || i < 0 || i >= len(known.urls) {
		s.Unlock()
		return fallback, -1
	}
	if v, ok := s.served[i]; ok && again {
		defer s.Unlock()
		return s.variants[v].list.urls[i], v
	}
	s.choose()
	pick := s.current
	v := s.variants[pick]
	list := v.list
	s.Unlock()

	if list == nil {
		if list = load(v.url); list == nil || !list.cutLike(known) {
			s.ban(pick)
			address, other := s.other(i, pick)
			if other < 0 {
				return fallback, -1
			}
			return address, other
		}
	}
	s.Lock()
	defer s.Unlock()
	v.list = list
	s.served[i] = pick
	return list.urls[i], pick
}

// key is that of segment i in a variant.
func (s *autoSession) key(variant, i int) segmentKey {
	s.Lock()
	defer s.Unlock()
	return s.variants[variant].list.keys[i]
}

// playlist is any that is known: they are all cut alike.
func (s *autoSession) playlist() *autoPlaylist {
	for _, v := range s.variants {
		if v.list != nil {
			return v.list
		}
	}
	return nil
}

func (s *autoSession) ban(variant int) {
	s.Lock()
	defer s.Unlock()
	s.variants[variant].banned = true
}

// other is a variant with a playlist that is not banned, for when one fails.
func (s *autoSession) other(i, failed int) (string, int) {
	s.Lock()
	defer s.Unlock()
	for n, v := range s.variants {
		if n != failed && !v.banned && v.list != nil {
			s.current = n
			s.served[i] = n
			return v.list.urls[i], n
		}
	}
	return "", -1
}

// fits looks at the start of a segment: other tracks or another clock than
// before would stop the picture.
func (s *autoSession) fits(i int, head []byte) bool {
	layout, clock, ok := readTSHead(head)
	s.Lock()
	defer s.Unlock()
	if !ok {
		return false
	}
	offset := clock - s.playlist().starts[i]
	if s.layout != "" {
		const wrap = float64(1<<33) / 90000
		apart := math.Abs(math.Remainder(offset-s.offset, wrap))
		if s.layout != layout || apart > 1 {
			return false
		}
	}
	s.layout, s.offset = layout, offset
	return true
}

// fix stays with the variant for good.
func (s *autoSession) fix(variant int) {
	s.Lock()
	defer s.Unlock()
	for i, v := range s.variants {
		v.banned = i != variant
	}
	s.current = variant
}

// readTSHead returns the tracks of a transport stream and the time of its first
// picture in seconds.
func readTSHead(head []byte) (layout string, clock float64, ok bool) {
	const size = 188
	pmt, video := -1, -1
	for ; len(head) >= size; head = head[size:] {
		p := head[:size]
		if p[0] != 0x47 {
			return "", 0, false
		}
		pid := int(p[1]&0x1f)<<8 | int(p[2])
		start := p[1]&0x40 != 0
		body := p[4:]
		if p[3]&0x20 != 0 { // adaptation field
			skip := int(body[0]) + 1
			if skip >= len(body) {
				continue
			}
			body = body[skip:]
		}
		if p[3]&0x10 == 0 || !start {
			continue
		}
		if pid == video {
			if len(body) < 14 || body[0] != 0 || body[1] != 0 || body[2] != 1 || body[7]&0x80 == 0 {
				continue
			}
			b := body[9:14]
			pts := int64(b[0]>>1&7)<<30 | int64(b[1])<<22 | int64(b[2]>>1)<<15 | int64(b[3])<<7 | int64(b[4]>>1)
			return layout, float64(pts) / 90000, true
		}
		if pid != 0 && pid != pmt {
			continue
		}
		skip := int(body[0]) + 1 // to the table
		if skip+12 > len(body) {
			continue
		}
		table := body[skip:]
		end := min(3+(int(table[1]&0xf)<<8|int(table[2]))-4, len(table))
		if pid == 0 {
			for e := table[8:max(end, 8)]; len(e) >= 4; e = e[4:] {
				if e[0]|e[1] != 0 {
					pmt = int(e[2]&0x1f)<<8 | int(e[3])
					break
				}
			}
			continue
		}
		layout = ""
		at := 12 + (int(table[10]&0xf)<<8 | int(table[11]))
		for at+5 <= end {
			kind, track := table[at], int(table[at+1]&0x1f)<<8|int(table[at+2])
			layout += fmt.Sprintf("%d:%x ", track, kind)
			switch kind {
			case 0x01, 0x02, 0x10, 0x1b, 0x24:
				if video < 0 {
					video = track
				}
			}
			at += 5 + (int(table[at+3]&0xf)<<8 | int(table[at+4]))
		}
	}
	return "", 0, false
}

// autoBody tells the session how long the server took.
type autoBody struct {
	io.ReadCloser
	session *autoSession
	started time.Time
	busy    time.Duration
	bytes   int64
	once    sync.Once
}

func (b *autoBody) Read(p []byte) (int, error) {
	before := time.Now()
	n, err := b.ReadCloser.Read(p)
	b.busy += time.Since(before)
	b.bytes += int64(n)
	return n, err
}

func (b *autoBody) Close() error {
	b.once.Do(func() { b.session.learn(b.bytes, b.busy, time.Since(b.started)) })
	return b.ReadCloser.Close()
}

// openAuto opens the segment the request stands for in the variant that suits
// the connection, or says that the request is none of a session.
// openWhole does the same without the range that was asked for.
func openAuto(ctx *fasthttp.RequestCtx, targetURL string, open, openWhole opener) (*http.Response, error, bool) {
	s := findAutoSession(string(ctx.QueryArgs().Peek(proxyAutoParam)))
	i, err := strconv.Atoi(string(ctx.QueryArgs().Peek(proxyIndexParam)))
	if s == nil || err != nil {
		return nil, nil, false
	}
	byteRange := string(ctx.Request.Header.Peek("Range"))
	whole := wholeRange(byteRange)
	address, variant := s.segment(i, targetURL, !whole, func(u string) *autoPlaylist { return loadAutoPlaylist(u, openWhole) })
	if variant < 0 {
		return nil, nil, false
	}
	for {
		started := time.Now()
		var res *http.Response
		if key := s.key(variant, i); key.uri != "" {
			res, err = openDecrypted(address, key, byteRange, openWhole)
			if err == nil && !whole && res.StatusCode < 300 {
				return res, nil, true // all of it was fetched: says nothing of the speed
			}
		} else {
			res, err = open(address)
		}
		if err == nil && res.StatusCode < 300 {
			body := bufio.NewReaderSize(res.Body, autoHeadSize)
			fits := true
			if whole {
				head, _ := body.Peek(autoHeadSize)
				fits = s.fits(i, head)
			}
			next, instead := "", -1
			if !fits {
				next, instead = s.other(i, variant)
			}
			if instead < 0 {
				if !fits { // the only one there is, but never to be mixed
					s.fix(variant)
				}
				res.Body = &autoBody{
					ReadCloser: &peekedBody{Reader: body, Closer: res.Body},
					session:    s, started: started, busy: time.Since(started), bytes: int64(body.Buffered()),
				}
				return res, nil, true
			}
			res.Body.Close()
			s.ban(variant)
			address, variant = next, instead
			continue
		}
		next, instead := s.other(i, variant)
		if instead < 0 {
			return res, err, true
		}
		if res != nil {
			res.Body.Close()
		}
		s.ban(variant)
		address, variant = next, instead
	}
}

func loadAutoPlaylist(address string, open func(string) (*http.Response, error)) *autoPlaylist {
	res, err := open(address)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode >= 300 {
		return nil
	}
	text, err := readDecompressed(res)
	if err != nil || !isM3U8("", string(text)) {
		return nil
	}
	if res.Request != nil && res.Request.URL != nil {
		address = res.Request.URL.String()
	}
	return parseAutoPlaylist(string(text), address)
}
