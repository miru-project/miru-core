package download

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/miru-project/miru-core/pkg/network"
)

var mp4Body = bytes.Repeat([]byte("0123456789abcdef"), 200_000) // 3.2 MB

func serveMp4(t *testing.T, handler http.HandlerFunc) string {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return server.URL + "/video.mp4"
}

func serveRanges(w http.ResponseWriter, r *http.Request) {
	http.ServeContent(w, r, "video.mp4", time.Time{}, bytes.NewReader(mp4Body))
}

func startMp4(t *testing.T, url string, headers map[string]string) *Progress {
	t.Helper()
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)
	res, err := Download(t.TempDir(), url, headers, "mp4", "Video", "pkg", "key", "detail", "watch", "")
	if err != nil {
		t.Fatal(err)
	}
	v, _ := statusMap.Load(res.TaskID)
	return v.(*Progress)
}

func waitStopped(t *testing.T, p *Progress) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		if _, running := tasks.Load(p.TaskID); !running {
			return
		}
	}
	t.Fatal("task did not stop")
}

func assertFinished(t *testing.T, p *Progress) {
	t.Helper()
	waitStopped(t, p)
	if p.Status != Converting {
		t.Fatalf("status = %s (%s), want Converting", p.Status, p.Error)
	}
	got, err := os.ReadFile(p.CurrentDownloading)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, mp4Body) {
		t.Fatalf("file has %d bytes and differs from the %d byte source", len(got), len(mp4Body))
	}
	if p.Progrss != len(mp4Body) || p.Total != len(mp4Body) {
		t.Errorf("progress = %d/%d, want %d", p.Progrss, p.Total, len(mp4Body))
	}
}

// Every direct download used to crash the process on a nil body stream.
func TestMp4Download(t *testing.T) {
	assertFinished(t, startMp4(t, serveMp4(t, serveRanges), nil))
}

func TestMp4DownloadUnknownLength(t *testing.T) {
	assertFinished(t, startMp4(t, serveMp4(t, func(w http.ResponseWriter, r *http.Request) {
		w.(http.Flusher).Flush() // chunked: no Content-Length
		w.Write(mp4Body)
	}), nil))
}

// A proxied link is fetched from its target with the headers it carries.
func TestMp4DownloadThroughProxyURL(t *testing.T) {
	target := serveMp4(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Referer") != "https://site.example" {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		serveRanges(w, r)
	})
	for _, profile := range []string{"", "chrome_133"} {
		url := network.BuildProxyURL(network.ProxyOrigin(), target, map[string]string{"Referer": "https://site.example"}, profile)
		assertFinished(t, startMp4(t, url, nil))
	}
}

func TestMp4DownloadReportsServerErrors(t *testing.T) {
	for want, handler := range map[string]http.HandlerFunc{
		"HTTP 404 Not Found": http.NotFound,
		"web page": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			fmt.Fprint(w, "<html>login</html>")
		},
		"unexpected EOF": func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", "1000")
			fmt.Fprint(w, "short")
		},
	} {
		p := startMp4(t, serveMp4(t, handler), nil)
		waitStopped(t, p)
		if p.Status != Failed || !strings.Contains(p.Error, want) {
			t.Errorf("status = %s, error = %q, want Failed with %q", p.Status, p.Error, want)
		}
		if p.Key != "key" || len(p.URL) != 1 {
			t.Errorf("failed task lost its identity: %+v", p)
		}
	}
}

// Pausing stops a transfer that is waiting for data and stays Paused; resuming
// completes the file whether or not the server supports ranges.
func TestMp4PauseAndResume(t *testing.T) {
	for _, ranges := range []bool{true, false} {
		first := true
		release := make(chan struct{})
		var resumedAt string
		p := startMp4(t, serveMp4(t, func(w http.ResponseWriter, r *http.Request) {
			if first {
				first = false
				w.Header().Set("Content-Length", fmt.Sprint(len(mp4Body)))
				w.Write(mp4Body[:1_000_000])
				w.(http.Flusher).Flush()
				select {
				case <-release:
				case <-r.Context().Done():
				}
				return
			}
			resumedAt = r.Header.Get("Range")
			if !ranges {
				r.Header.Del("Range")
			}
			serveRanges(w, r)
		}), nil)
		for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
			if info, err := os.Stat(p.SavePath); err == nil && info.Size() == 1_000_000 {
				break
			}
		}
		if err := PauseTask(p.TaskID); err != nil {
			t.Fatal(err)
		}
		time.Sleep(100 * time.Millisecond)
		if p.Status != Paused {
			t.Fatalf("status after pause = %s, want Paused", p.Status)
		}
		if err := ResumeTask(p.TaskID); err != nil {
			t.Fatal(err)
		}
		assertFinished(t, p)
		if resumedAt != "bytes=1000000-" {
			t.Errorf("resumed with Range %q", resumedAt)
		}
		close(release)
	}
}

func TestDownloadPanicFailsTheTask(t *testing.T) {
	resetSchedulerState()
	t.Cleanup(ClearActiveProgressForTest)
	p := &Progress{TaskID: genTaskID(), Status: Downloading, Key: "panic"}
	statusMap.Store(p.TaskID, p)
	startDownloadTask(&Mp4TaskParam{TaskParam: TaskParam{taskID: p.TaskID}}, func(*Mp4TaskParam, context.Context) {
		panic("boom")
	})
	waitStopped(t, p)
	if p.Status != Failed || !strings.Contains(p.Error, "boom") {
		t.Errorf("status = %s, error = %q", p.Status, p.Error)
	}
}
