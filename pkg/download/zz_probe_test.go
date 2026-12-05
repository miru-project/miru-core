package download

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// snap is one published status snapshot, as the frontend would receive it.
type snap struct {
	status string
	cur    string
	save   string
	names  int
}

// TestProbeMangaFrontendView pins the hand-off contract the frontend's move
// step depends on.
//
// The frontend moves the finished artifact into the user's download folder
// when the task reports CONVERTING, and it takes the artifact path from
// `currentDownloading` (the proto DownloadProgress field). The bug this
// guards: the page task reached the hand-off with an EMPTY currentDownloading,
// so the move step looked for a file at "" and failed — the download row
// completed while the user-visible folder stayed empty. Every Converting
// snapshot must carry an existing artifact path.
func TestProbeMangaFrontendView(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "body-%s", filepath.Base(r.URL.Path))
	}))
	t.Cleanup(srv.Close)

	// SyncDB's OnStatusUpdate runs on the task goroutine; guard the append.
	var mu sync.Mutex
	var snaps []snap
	withStatusUpdate(t, func(status map[int]*Progress) {
		mu.Lock()
		defer mu.Unlock()
		for _, p := range status {
			if p.MediaType != Manga {
				continue
			}
			names := 0
			if p.Names != nil {
				names = len(*p.Names)
			}
			snaps = append(snaps, snap{
				status: string(p.Status),
				cur:    p.CurrentDownloading,
				save:   p.SavePath,
				names:  names,
			})
		}
	})

	dir := t.TempDir()
	res, err := downloadPages(
		dir,
		[]string{srv.URL + "/p0.jpg", srv.URL + "/p1.jpg"},
		nil,
		Manga,
		"Probe Manga",
		"probe.pkg",
		"probe-key",
		"https://example.org/detail",
		"https://example.org/watch",
		CategoryManga,
	)
	if err != nil {
		t.Fatal(err)
	}
	p := waitForStatus(t, res.TaskID, Converting)
	// The hand-off state itself is what the frontend consumes.
	if p.SavePath == "" || p.CurrentDownloading == "" {
		t.Fatalf("hand-off not populated: savePath=%q currentDownloading=%q", p.SavePath, p.CurrentDownloading)
	}

	// waitForStatus reads the status map directly and can observe Converting
	// BEFORE SyncDB's OnStatusUpdate callback publishes the snapshot the
	// frontend actually receives — wait for that snapshot explicitly.
	findConverting := func() *snap {
		mu.Lock()
		defer mu.Unlock()
		for i := range snaps {
			if snaps[i].status == string(Converting) {
				return &snaps[i]
			}
		}
		return nil
	}
	deadline := time.Now().Add(5 * time.Second)
	converting := findConverting()
	for converting == nil && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
		converting = findConverting()
	}

	mu.Lock()
	for i, s := range snaps {
		t.Logf("SNAPSHOT %d status=%-10s currentDownloading=%q savePath=%q names=%d",
			i, s.status, s.cur, s.save, s.names)
	}
	mu.Unlock()

	if converting == nil {
		t.Fatalf("no Converting snapshot published at all (snapshots=%d)", len(snaps))
	}
	if converting.cur == "" {
		t.Fatalf("Converting snapshot has EMPTY currentDownloading — the frontend move step cannot run")
	}
	if _, err := os.Stat(converting.cur); err != nil {
		t.Fatalf("Converting currentDownloading does not exist: %v", err)
	}
	t.Logf("OK: Converting currentDownloading=%q exists", converting.cur)
}
