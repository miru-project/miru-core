package download

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// segmentServer serves an n-segment playlist and counts the hits per path.
// override may answer a request itself by returning true.
type segmentServer struct {
	*httptest.Server
	mu   sync.Mutex
	hits map[string]int
}

func newSegmentServer(t *testing.T, n int, extra string, override func(w http.ResponseWriter, path string, hit int) bool) *segmentServer {
	t.Helper()
	s := &segmentServer{hits: map[string]int{}}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.hits[r.URL.Path]++
		hit := s.hits[r.URL.Path]
		s.mu.Unlock()
		if override != nil && override(w, r.URL.Path, hit) {
			return
		}
		if r.URL.Path == "/list.m3u8" {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-TARGETDURATION:10\n" + extra)
			for i := 0; i < n; i++ {
				fmt.Fprintf(&b, "#EXTINF:10.0,\nseg%d.html\n", i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
			return
		}
		_, _ = w.Write([]byte("G" + r.URL.Path))
	}))
	t.Cleanup(s.Close)
	return s
}

func (s *segmentServer) count(path string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.hits[path]
}

func waitStatus(t *testing.T, id int, want Status) *Progress {
	t.Helper()
	v, _ := statusMap.Load(id)
	p := v.(*Progress)
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if _, running := tasks.Load(id); !running && p.Status == want {
			return p
		}
	}
	t.Fatalf("task never reached %s: status %s, error %q", want, p.Status, p.Error)
	return nil
}

func startHls(t *testing.T, s *segmentServer, dir string) int {
	t.Helper()
	res, err := downloadHls(dir, s.URL+"/list.m3u8", nil, "t", "pkg", "key", "detail", "watch", CategoryVideo)
	if err != nil {
		t.Fatal(err)
	}
	return res.TaskID
}

// The convert step deletes the segment FFmpeg rejected and resumes: only the
// gap may be fetched, and the names must come back in order.
func TestHlsResume_FetchesOnlyMissingAndDamagedSegments(t *testing.T) {
	resetSchedulerState()
	s := newSegmentServer(t, 6, "", nil)
	dir := t.TempDir()
	id := startHls(t, s, dir)
	waitStatus(t, id, Converting)

	if err := os.Remove(filepath.Join(dir, "2.html")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "4.html"), nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := ResumeTask(id); err != nil {
		t.Fatal(err)
	}
	p := waitStatus(t, id, Converting)

	for i := 0; i < 6; i++ {
		want := 1
		if i == 2 || i == 4 {
			want = 2
		}
		if got := s.count(fmt.Sprintf("/seg%d.html", i)); got != want {
			t.Errorf("segment %d fetched %d times, want %d", i, got, want)
		}
		if got := filepath.Base((*p.Names)[i]); got != fmt.Sprintf("%d.html", i) {
			t.Errorf("name %d = %s", i, got)
		}
	}
	if p.Progrss != 6 || p.Total != 6 {
		t.Errorf("progress %d/%d", p.Progrss, p.Total)
	}
}

// Every resume used to slice the already sliced playlist, so the second one
// skipped segments and went to Converting with an incomplete list.
func TestHlsResume_TwiceKeepsEverySegment(t *testing.T) {
	resetSchedulerState()
	gate := make(chan struct{}, 100)
	s := newSegmentServer(t, 8, "", func(w http.ResponseWriter, path string, _ int) bool {
		if strings.HasPrefix(path, "/seg") {
			<-gate
		}
		return false
	})
	dir := t.TempDir()
	id := startHls(t, s, dir)
	for round := 1; round <= 2; round++ {
		for i := 0; i < 3; i++ {
			gate <- struct{}{}
		}
		for deadline := time.Now().Add(5 * time.Second); len(segmentFiles(dir)) < round*3-1 && time.Now().Before(deadline); {
			time.Sleep(5 * time.Millisecond)
		}
		if err := PauseTask(id); err != nil {
			t.Fatal(err)
		}
		gate <- struct{}{} // let the request in flight finish
		time.Sleep(100 * time.Millisecond)
		if err := ResumeTask(id); err != nil {
			t.Fatal(err)
		}
	}
	close(gate)
	p := waitStatus(t, id, Converting)
	if len(*p.Names) != 8 {
		t.Fatalf("converting with %d of 8 segments", len(*p.Names))
	}
	for i := 0; i < 8; i++ {
		body, err := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.html", i)))
		if err != nil || string(body) != fmt.Sprintf("G/seg%d.html", i) {
			t.Errorf("segment %d holds %q (%v)", i, body, err)
		}
	}
}

// A 200 response with an error page is fetched again, never stored.
func TestHlsDownload_RetriesErrorPageServedAsSegment(t *testing.T) {
	resetSchedulerState()
	s := newSegmentServer(t, 3, "", func(w http.ResponseWriter, path string, hit int) bool {
		if path == "/seg1.html" && hit == 1 {
			_, _ = w.Write([]byte("\n<!DOCTYPE html><title>busy</title>"))
			return true
		}
		return false
	})
	dir := t.TempDir()
	waitStatus(t, startHls(t, s, dir), Converting)
	if body, _ := os.ReadFile(filepath.Join(dir, "1.html")); string(body) != "G/seg1.html" {
		t.Fatalf("segment 1 holds %q", body)
	}
}

// A failure keeps the finished segments; the retry reads the playlist again
// (its links may have expired) and fetches only the rest.
func TestHlsRetry_AfterFailureKeepsFinishedSegments(t *testing.T) {
	resetSchedulerState()
	s := newSegmentServer(t, 4, "", func(w http.ResponseWriter, path string, hit int) bool {
		if path == "/seg2.html" && hit == 1 {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	dir := t.TempDir()
	id := startHls(t, s, dir)
	if p := waitStatus(t, id, Failed); !strings.Contains(p.Error, "segment 2") {
		t.Fatalf("error %q does not name the segment", p.Error)
	}
	if err := ResumeTask(id); err != nil {
		t.Fatal(err)
	}
	if p := waitStatus(t, id, Converting); p.Error != "" {
		t.Errorf("stale error %q", p.Error)
	}
	if got := s.count("/seg0.html"); got != 1 {
		t.Errorf("segment 0 fetched %d times", got)
	}
	if got := s.count("/list.m3u8"); got != 2 {
		t.Errorf("playlist fetched %d times, want 2", got)
	}
}

// Fragmented-MP4 segments cannot be opened without the EXT-X-MAP header.
func TestHlsDownload_PrependsInitSection(t *testing.T) {
	resetSchedulerState()
	s := newSegmentServer(t, 2, "#EXT-X-MAP:URI=\"init.mp4\"\n", nil)
	dir := t.TempDir()
	waitStatus(t, startHls(t, s, dir), Converting)
	for i := 0; i < 2; i++ {
		body, _ := os.ReadFile(filepath.Join(dir, fmt.Sprintf("%d.html", i)))
		if want := fmt.Sprintf("G/init.mp4G/seg%d.html", i); string(body) != want {
			t.Errorf("segment %d = %q, want %q", i, body, want)
		}
	}
	if got := s.count("/init.mp4"); got != 1 {
		t.Errorf("init fetched %d times", got)
	}
}

// A new download must not mix with segments another playlist left behind.
func TestHlsDownload_ClearsOldSegments(t *testing.T) {
	resetSchedulerState()
	dir := t.TempDir()
	writeSegmentFiles(t, dir, 5)
	s := newSegmentServer(t, 2, "", nil)
	p := waitStatus(t, startHls(t, s, dir), Converting)
	if len(*p.Names) != 2 || len(segmentFiles(dir)) != 2 {
		t.Fatalf("names %v, files %v", *p.Names, segmentFiles(dir))
	}
}

// A task whose playlist cannot be read must fail, not show as downloading.
func TestHlsResume_PlaylistErrorFailsTask(t *testing.T) {
	resetSchedulerState()
	const id = 7
	statusMap.Store(id, &Progress{TaskID: id, Status: Paused, Total: 3, MediaType: Hls})
	taskParams.Store(id, &HlsTaskParam{TaskParam: TaskParam{taskID: id}, playListUrl: "http://127.0.0.1:1/x.m3u8", filePath: t.TempDir()})
	if err := ResumeTask(id); err != nil {
		t.Fatal(err)
	}
	if p := waitStatus(t, id, Failed); p.Error == "" {
		t.Fatal("no reason reported")
	}
}

// Download pressed again after the app restarted: the task is gone, but the
// finished segments of the same video are not fetched twice.
func TestHlsDownload_AgainReusesSegmentsOfSamePlaylist(t *testing.T) {
	resetSchedulerState()
	s := newSegmentServer(t, 4, "", func(w http.ResponseWriter, path string, hit int) bool {
		if path == "/seg2.html" && hit == 1 {
			w.WriteHeader(http.StatusForbidden)
			return true
		}
		return false
	})
	dir := t.TempDir()
	waitStatus(t, startHls(t, s, dir), Failed)

	resetSchedulerState() // the restart
	res, err := downloadHls(dir, s.URL+"/list.m3u8?token=new", nil, "t", "pkg", "key", "detail", "watch", CategoryVideo)
	if err != nil {
		t.Fatal(err)
	}
	waitStatus(t, res.TaskID, Converting)
	for i, want := range []int{1, 1, 2, 1} {
		if got := s.count(fmt.Sprintf("/seg%d.html", i)); got != want {
			t.Errorf("segment %d fetched %d times, want %d", i, got, want)
		}
	}
}

func TestPlaylistID(t *testing.T) {
	id := func(list string, uris ...string) string {
		body := "#EXTM3U\n#EXT-X-TARGETDURATION:10\n"
		for _, u := range uris {
			body += "#EXTINF:10.0,\n" + u + "\n"
		}
		return playlistID(list, parseTestPlaylist(t, body+"#EXT-X-ENDLIST\n"))
	}
	base := id("http://a/720/i.m3u8?t=1", "http://a/x/0.jpg?s=1", "http://a/x/1.js?s=1")
	if base != id("http://b/720/i.m3u8?t=2", "http://b/x/0.ico?s=2", "http://b/x/1.html?s=2") {
		t.Error("a new link to the same video must match")
	}
	if base == id("http://a/1080/i.m3u8", "http://a/x/0.jpg", "http://a/x/1.js") {
		t.Error("another quality must not match")
	}
	if id("http://a/i.m3u8", "/s?n=0", "/s?n=1") == id("http://a/i.m3u8", "/s?n=5", "/s?n=6") {
		t.Error("segments told apart by query must not match")
	}
}
