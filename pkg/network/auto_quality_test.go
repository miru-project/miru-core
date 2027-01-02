package network

import (
	"encoding/binary"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// tsHead is a transport stream with one picture at seconds.
func tsHead(kind byte, seconds float64) []byte {
	packet := func(pid int, body []byte) []byte {
		p := append([]byte{0x47, 0x40 | byte(pid>>8), byte(pid), 0x10}, body...)
		for len(p) < 188 {
			p = append(p, 0xff)
		}
		return p
	}
	section := func(id byte, rest []byte) []byte {
		return append([]byte{0, id, 0xb0, byte(len(rest) + 4)}, append(rest, 0, 0, 0, 0)...)
	}
	pts := uint64(seconds * 90000)
	stamp := []byte{0x21 | byte(pts>>30&7)<<1, 0, 0, 0, 0}
	binary.BigEndian.PutUint16(stamp[1:], uint16(pts>>15&0x7fff)<<1|1)
	binary.BigEndian.PutUint16(stamp[3:], uint16(pts&0x7fff)<<1|1)
	out := packet(0, section(0, []byte{0, 1, 0xc1, 0, 0, 0, 1, 0xf0, 0}))
	out = append(out, packet(0x1000, section(2, []byte{0, 1, 0xc1, 0, 0, 0xe1, 0, 0xf0, 0, kind, 0xe1, 0, 0xf0, 0}))...)
	return append(out, packet(0x100, append([]byte{0, 0, 1, 0xe0, 0, 0, 0x80, 0x80, 5}, stamp...))...)
}

func TestReadTSHead(t *testing.T) {
	for _, at := range []float64{0, 1.5, 90000} {
		layout, clock, ok := readTSHead(tsHead(0x1b, at))
		if !ok || layout != "256:1b " || clock != at {
			t.Errorf("at %v: %q %v %v", at, layout, clock, ok)
		}
	}
	for _, bad := range [][]byte{nil, []byte("hello"), tsHead(0x1b, 1)[:376], make([]byte, 400)} {
		if _, _, ok := readTSHead(bad); ok {
			t.Error("took something else for a transport stream")
		}
	}
}

// ladder serves three variants; each answers as slowly as rate says.
type ladder struct {
	sync.Mutex
	asked []string
	rate  float64 // bytes per second, 0 = all at once
	size  map[string]int
	list  func(variant string) string
	head  func(variant string, i int) []byte
	fail  string
}

func (l *ladder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	path := strings.Trim(r.URL.Path, "/")
	if path == "master.m3u8" {
		io.WriteString(w, `#EXTM3U
#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=1280x720,CODECS="avc1.64001f,mp4a.40.2"
mid/list.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=800000,RESOLUTION=320x180,CODECS="avc1.42c00d,mp4a.40.2"
low/list.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=16000000,RESOLUTION=1920x1080,CODECS="avc1.640028,mp4a.40.2"
high/list.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=12000000,RESOLUTION=1920x1080,CODECS="hvc1.1.6.L120,mp4a.40.2"
other/list.m3u8
`)
		return
	}
	variant, name, _ := strings.Cut(path, "/")
	if name == "list.m3u8" {
		io.WriteString(w, l.list(variant))
		return
	}
	var i int
	fmt.Sscanf(name, "%d.ts", &i)
	l.Lock()
	l.asked = append(l.asked, fmt.Sprintf("%s%d", variant, i))
	rate := l.rate
	l.Unlock()
	if variant == l.fail {
		http.Error(w, "gone", http.StatusNotFound)
		return
	}
	body := append(l.head(variant, i), make([]byte, l.size[variant])...)
	w.Header().Set("Content-Length", fmt.Sprint(len(body)))
	if rate > 0 {
		time.Sleep(time.Duration(float64(len(body)) / rate * float64(time.Second)))
	}
	w.Write(body)
}

func vod(n int, seconds float64) string {
	out := "#EXTM3U\n#EXT-X-TARGETDURATION:4\n"
	for i := range n {
		out += fmt.Sprintf("#EXTINF:%.3f,\n%d.ts\n", seconds, i)
	}
	return out + "#EXT-X-ENDLIST\n"
}

// watchAuto plays the stream: before is called ahead of every segment.
func watchAuto(t *testing.T, l *ladder, before func(i int)) []string {
	t.Helper()
	autoSessions.Lock()
	autoSessions.speed = 0
	autoSessions.Unlock()
	if l.list == nil {
		l.list = func(string) string { return vod(20, 4) }
	}
	if l.head == nil {
		l.head = func(_ string, i int) []byte { return tsHead(0x1b, 10+float64(i)*4) }
	}
	if l.size == nil {
		l.size = map[string]int{"low": 100 << 10, "mid": 100 << 10, "high": 100 << 10, "other": 100 << 10}
	}
	upstream := httptest.NewServer(l)
	t.Cleanup(upstream.Close)
	proxy := serveProxy(t)
	get := func(address string) string {
		res, err := http.Get(address)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		body, err := io.ReadAll(res.Body)
		if err != nil || res.StatusCode != 200 {
			t.Fatalf("%d %v for %s", res.StatusCode, err, address)
		}
		return string(body)
	}
	master := links(get(proxy + BuildProxyPath(upstream.URL+"/master.m3u8", nil, "") + "&__a=1"))
	if len(master) != 1 {
		t.Fatalf("master names %d variants", len(master))
	}
	for i, segment := range links(get(master[0])) {
		if before != nil {
			before(i)
		}
		get(segment)
	}
	return l.asked
}

func setRate(l *ladder, rate float64) {
	l.Lock()
	l.rate = rate
	l.Unlock()
}

func TestAutoFollowsTheConnection(t *testing.T) {
	l := &ladder{}
	got := strings.Join(watchAuto(t, l, func(i int) {
		switch {
		case i < 3:
			setRate(l, 900<<10) // room for mid
		case i < 6:
			setRate(l, 200<<10) // for low
		default:
			setRate(l, 20<<20) // for all
		}
	}), " ")
	t.Log(got)
	if !strings.HasPrefix(got, "mid0 mid1 mid2 ") || !strings.Contains(got, "low5") || !strings.HasSuffix(got, "high19") {
		t.Error("does not follow")
	}
	if strings.Contains(got, "other") {
		t.Error("another codec was mixed in")
	}
	if n := len(strings.Fields(got)); n != 20 {
		t.Errorf("%d segments fetched for 20", n)
	}
}

func TestAutoStartsWhereTheLastVideoWas(t *testing.T) {
	s := newAutoSession("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\na\n#EXT-X-STREAM-INF:BANDWIDTH=8000000\nb\n", "https://a.example/m")
	if got := s.fitting(5e6); got != 1 {
		t.Error("fast:", got)
	}
	if got := s.fitting(2e5); got != 0 {
		t.Error("slow:", got)
	}
}

// A segment of a second variant that takes far too long is the last one.
func TestAutoDropsAtOnce(t *testing.T) {
	asked := watchAuto(t, &ladder{list: func(string) string { return vod(6, 4) }}, nil)
	if asked[3] != "high3" {
		t.Fatal(asked)
	}
	l := &ladder{list: func(string) string { return vod(6, 4) }}
	asked = watchAuto(t, l, func(i int) {
		if i == 4 {
			setRate(l, 90<<10)
		}
	})
	if asked[4] != "high4" || asked[5] != "low5" {
		t.Error(asked)
	}
}

// What cannot be mixed plays on in one variant.
func TestAutoStaysWhereVariantsDiffer(t *testing.T) {
	only := func(t *testing.T, asked []string, variant string, from int) {
		t.Helper()
		t.Log(asked)
		for _, a := range asked[from:] {
			if !strings.HasPrefix(a, variant) {
				t.Fatalf("%s in %v", a, asked)
			}
		}
	}
	t.Run("cut elsewhere", func(t *testing.T) {
		only(t, watchAuto(t, &ladder{list: func(v string) string {
			if v == "mid" {
				return vod(10, 4)
			}
			return vod(8, 5)
		}}, nil), "mid", 0)
	})
	t.Run("live", func(t *testing.T) {
		only(t, watchAuto(t, &ladder{list: func(string) string {
			return strings.ReplaceAll(vod(6, 4), "#EXT-X-ENDLIST\n", "")
		}}, nil), "mid", 0)
	})
	t.Run("no transport stream", func(t *testing.T) {
		only(t, watchAuto(t, &ladder{head: func(string, int) []byte { return make([]byte, 400) }}, nil), "mid", 0)
	})
	t.Run("another clock", func(t *testing.T) {
		asked := watchAuto(t, &ladder{head: func(v string, i int) []byte {
			at := float64(i) * 4
			if v != "mid" {
				at += 60
			}
			return tsHead(0x1b, at)
		}}, nil)
		only(t, asked[len(asked)-5:], "mid", 0)
	})
	t.Run("other tracks", func(t *testing.T) {
		asked := watchAuto(t, &ladder{head: func(v string, i int) []byte {
			if v == "mid" {
				return tsHead(0x1b, float64(i)*4)
			}
			return tsHead(0x24, float64(i)*4)
		}}, nil)
		only(t, asked[len(asked)-5:], "mid", 0)
	})
}

func TestAutoLeavesAVariantThatFails(t *testing.T) {
	asked := watchAuto(t, &ladder{fail: "high"}, nil)
	t.Log(asked)
	failed := 0
	for _, a := range asked {
		if strings.HasPrefix(a, "high") {
			failed++
		}
	}
	if failed != 1 {
		t.Errorf("asked %d times for a variant that is gone", failed)
	}
}

func TestAutoManyAtOnce(t *testing.T) {
	s := newAutoSession("#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=800000\na\n#EXT-X-STREAM-INF:BANDWIDTH=8000000\nb\n", "https://a.example/m")
	list := parseAutoPlaylist(vod(40, 4), "https://a.example/a")
	s.know("https://a.example/a", list)
	s.fast, s.slow = 5e6, 5e6
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Go(func() {
			address, _ := s.segment(i, "x", false, func(string) *autoPlaylist { return list })
			if address == "" || address == "x" {
				t.Error("no address for", i)
			}
			s.fits(i, tsHead(0x1b, float64(i)*4))
			s.learn(1<<20, time.Second, time.Second)
		})
	}
	wg.Wait()
}

func TestAutoStateSaysWhatItDoes(t *testing.T) {
	l := &ladder{}
	watchAuto(t, l, func(i int) {
		if i == 10 {
			if size, adapts := autoState(); size != "1920x1080" || !adapts {
				t.Errorf("fast: %q %v", size, adapts)
			}
			setRate(l, 200<<10)
		}
	})
	if size, adapts := autoState(); size != "320x180" || !adapts {
		t.Errorf("slow: %q %v", size, adapts)
	}

	encrypted := func(string) string {
		return strings.Replace(vod(20, 4), "#EXTINF", "#EXT-X-KEY:METHOD=AES-128,URI=\"k\"\n#EXTINF", 1)
	}
	watchAuto(t, &ladder{list: encrypted}, nil)
	if size, adapts := autoState(); size != "1280x720" || adapts {
		t.Errorf("encrypted: %q %v", size, adapts)
	}

	uneven := func(variant string) string { return vod(map[string]int{"mid": 20}[variant]+1, 4) }
	l = &ladder{list: uneven}
	watchAuto(t, l, func(i int) {
		if i == 10 { // now the lower one is tried as well
			setRate(l, 200<<10)
		}
	})
	if _, adapts := autoState(); adapts {
		t.Error("cut differently, yet said to adapt")
	}
}
