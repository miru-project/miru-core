package download

import (
	"archive/zip"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/miru-project/miru-core/pkg/db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pageServer serves n pages at /page<i>.<ext> with distinct bodies, so a test
// can prove the packaged order and content.
func pageServer(t *testing.T, n int, ext string) *httptest.Server {
	t.Helper()
	mux := http.NewServeMux()
	for i := 0; i < n; i++ {
		i := i
		mux.HandleFunc(fmt.Sprintf("/page%d.%s", i, ext), func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "body-%d", i)
		})
	}
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv
}

// waitForStatus polls the status map until the task reaches want or fails.
func waitForStatus(t *testing.T, taskID int, want Status) *Progress {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range DownloadStatus() {
			if p.TaskID != taskID {
				continue
			}
			if p.Status == want {
				return p
			}
			if p.Status == Failed {
				t.Fatalf("task %d failed: %s", taskID, p.Error)
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("task %d did not reach %s in time", taskID, want)
	return nil
}

// TestMangaDownloadPackagesCbz drives the full manga path: Download() with
// mediaType manga → pages fetched in order → .cbz written → page dir removed
// → Converting hand-off with SavePath AND CurrentDownloading on the archive
// (the frontend move pass needs both visible; it performs the final
// Completed update).
func TestMangaDownloadPackagesCbz(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	const n = 3
	srv := pageServer(t, n, "jpg")
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("%s/page%d.jpg", srv.URL, i)
	}

	dir := t.TempDir()
	res, err := downloadPages(dir, urls, nil, Manga, "Manga Chapter 1", "test.pkg", "manga-key", "https://example.org/detail", "https://example.org/watch", CategoryManga)
	require.NoError(t, err)
	require.True(t, res.IsDownloading)

	p := waitForStatus(t, res.TaskID, Converting)

	// The hand-off must be fully populated: the frontend's move step reads
	// currentDownloading (an empty value sent it to "" and produced the
	// empty-folder symptom) and the terminal savePath comes from SavePath.
	assert.True(t, strings.HasSuffix(p.SavePath, ".cbz"), "save path %s", p.SavePath)
	assert.Equal(t, "Manga Chapter 1.cbz", filepath.Base(p.SavePath))
	assert.Equal(t, p.SavePath, p.CurrentDownloading,
		"converting hand-off must expose the artifact as currentDownloading")
	_, err = os.Stat(p.SavePath)
	require.NoError(t, err, "cbz should exist")

	// The archive holds every page, in list order, with the right bytes.
	zr, err := zip.OpenReader(p.SavePath)
	require.NoError(t, err)
	defer zr.Close()
	require.Len(t, zr.File, n)
	for i, f := range zr.File {
		assert.Equal(t, fmt.Sprintf("%04d.jpg", i), f.Name)
		rc, err := f.Open()
		require.NoError(t, err)
		body, err := io.ReadAll(rc)
		rc.Close()
		require.NoError(t, err)
		assert.Equal(t, fmt.Sprintf("body-%d", i), string(body))
	}

	// DB row reflects the packaged hand-off with the manga category.
	d, err := db.GetDownloadByKey("manga-key")
	require.NoError(t, err)
	assert.Equal(t, string(Converting), d.Status)
	assert.Equal(t, "manga", string(d.Category))
	assert.Equal(t, p.SavePath, d.SavePath)
}

// TestNovelDownloadPackagesTxt drives the fikushon path: pages concatenated
// into ONE .txt in list order, page dir removed, Converting hand-off.
func TestNovelDownloadPackagesTxt(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	const n = 3
	srv := pageServer(t, n, "html")
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("%s/page%d.html", srv.URL, i)
	}

	dir := t.TempDir()
	res, err := downloadPages(dir, urls, nil, Novel, "Novel Chapter 1", "test.pkg", "novel-key", "https://example.org/detail", "https://example.org/watch", CategoryNovel)
	require.NoError(t, err)
	require.True(t, res.IsDownloading)

	p := waitForStatus(t, res.TaskID, Converting)

	assert.True(t, strings.HasSuffix(p.SavePath, ".txt"), "save path %s", p.SavePath)
	assert.Equal(t, "Novel Chapter 1.txt", filepath.Base(p.SavePath))
	assert.Equal(t, p.SavePath, p.CurrentDownloading)
	data, err := os.ReadFile(p.SavePath)
	require.NoError(t, err)
	assert.Equal(t, "body-0\n\nbody-1\n\nbody-2", string(data))

	d, err := db.GetDownloadByKey("novel-key")
	require.NoError(t, err)
	assert.Equal(t, string(Converting), d.Status)
	assert.Equal(t, "novel", string(d.Category))
}

// TestPageDownloadResume runs the resume path: resumePagesTask adopts the
// DB's progress count and only fetches the missing pages.
func TestPageDownloadResume(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	const n = 4
	srv := pageServer(t, n, "png")
	urls := make([]string, n)
	for i := range urls {
		urls[i] = fmt.Sprintf("%s/page%d.png", srv.URL, i)
	}

	dir := t.TempDir()
	res, err := downloadPages(dir, urls, nil, Manga, "Resume Test", "test.pkg", "resume-key", "", "", CategoryManga)
	require.NoError(t, err)

	// Drive the interrupted state directly (CancelTask wipes the status):
	// stop the running goroutine, pre-seed pages 0..1 into the task's own
	// page dir, and adopt a 2-page progress.
	tp, _ := taskParams.Load(res.TaskID)
	param := tp.(*PageTaskParam)
	if cancel, ok := tasks.Load(res.TaskID); ok {
		cancel.(context.CancelFunc)()
		tasks.Delete(res.TaskID)
	}
	v, _ := statusMap.Load(res.TaskID)
	p := v.(*Progress)
	pageDir := p.SavePath
	for i := 0; i < 2; i++ {
		require.NoError(t, os.WriteFile(filepath.Join(pageDir, fmt.Sprintf("%04d.png", i)), []byte(fmt.Sprintf("body-%d", i)), 0o644))
	}
	p.Progrss = 2
	p.Status = Paused
	p.SyncDB()
	param.resumePoint = 2

	downloadPagesTask(param, context.Background())
	done := waitForStatus(t, res.TaskID, Converting)

	zr, err := zip.OpenReader(done.SavePath)
	require.NoError(t, err)
	defer zr.Close()
	require.Len(t, zr.File, n)
	for i, f := range zr.File {
		assert.Equal(t, fmt.Sprintf("%04d.png", i), f.Name)
	}
}

// TestPageDownloadFetchFailure marks the task Failed with the page index.
func TestPageDownloadFetchFailure(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "boom", http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	res, err := downloadPages(dir, []string{srv.URL + "/page0.jpg"}, nil, Manga, "Fail Test", "test.pkg", "fail-key", "", "", CategoryManga)
	require.NoError(t, err)

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		for _, p := range DownloadStatus() {
			if p.TaskID == res.TaskID && p.Status == Failed {
				assert.Contains(t, p.Error, "page 0")
				return
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("task did not fail in time")
}

// TestDownloadRoutesMangaAndNovel proves bangumi.go Download() dispatches
// the page types from the mediaType string.
func TestDownloadRoutesMangaAndNovel(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	srv := pageServer(t, 1, "jpg")
	dir := t.TempDir()

	res, err := Download(dir, srv.URL+"/page0.jpg", nil, "manga", "Route Manga", "test.pkg", "route-manga", "", "", CategoryManga)
	require.NoError(t, err)
	waitForStatus(t, res.TaskID, Converting)

	srv2 := pageServer(t, 1, "html")
	res2, err := Download(dir, srv2.URL+"/page0.html", nil, "novel", "Route Novel", "test.pkg", "route-novel", "", "", CategoryNovel)
	require.NoError(t, err)
	p2 := waitForStatus(t, res2.TaskID, Converting)
	assert.True(t, strings.HasSuffix(p2.SavePath, ".txt"))
}

// TestPageDownloadCancel stops the task mid-flight via the context.
func TestPageDownloadCancel(t *testing.T) {
	resetSchedulerState()
	withEntClient(t, setupTestDB(t))
	t.Cleanup(ClearActiveProgressForTest)

	// A server that blocks until the request context dies.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)

	dir := t.TempDir()
	res, err := downloadPages(dir, []string{srv.URL + "/page0.jpg"}, nil, Manga, "Cancel Test", "test.pkg", "cancel-key", "", "", CategoryManga)
	require.NoError(t, err)

	time.Sleep(50 * time.Millisecond)
	require.NoError(t, CancelTask(res.TaskID))

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		found := false
		for _, p := range DownloadStatus() {
			if p.TaskID == res.TaskID {
				found = true
			}
		}
		if !found {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("task did not cancel in time")
}

var _ = context.Background