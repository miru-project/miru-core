package download

import (
	"archive/zip"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	log "github.com/miru-project/miru-core/pkg/logger"
	"github.com/miru-project/miru-core/pkg/network"
)

// PageTaskParam drives one page-list download — manga images (this file) or
// novel text (novel.go). Pages are fetched sequentially into
// [filePath]/NNN.<ext>, then packaged IN the backend: a .cbz (a plain zip of
// the page images) for manga, one concatenated .txt for novel. No frontend
// post-processing.
type PageTaskParam struct {
	TaskParam
	filePath string
	urls     []string
	headers  map[string]string
	title    string
	pkg      string
	key      string
	// resumePoint is how many pages are already on disk when the task
	// resumes; 0 on a fresh start.
	resumePoint int
	// novel marks a text-page task (concatenate to .txt) vs manga (zip to
	// .cbz).
	novel bool
	ctx   context.Context
}

// downloadPages queues a page-list download (manga images or novel text).
// The pages land in [filePath]/NNN.<ext> named by their list position, so the
// final archive order is the list order regardless of server filenames.
func downloadPages(filePath string, urls []string, headers map[string]string, mediaType MediaType, title string, pkg string, key string, detailUrl string, watchUrl string, category Category) (MultipleLinkJson, error) {
	if len(urls) == 0 {
		return MultipleLinkJson{}, fmt.Errorf("no pages to download")
	}
	if err := os.MkdirAll(filePath, 0o755); err != nil {
		return MultipleLinkJson{}, err
	}

	taskId := genTaskID()
	p := &Progress{
		Progrss:   0,
		Total:     len(urls),
		Status:    Downloading,
		MediaType: mediaType,
		Category:  category,
		TaskID:    taskId,
		Title:     title,
		Package:   pkg,
		Key:       key,
		URL:       urls,
		Headers:   headers,
		SavePath:  filePath,
		Names:     &[]string{},
		DetailUrl: detailUrl,
		WatchUrl:  watchUrl,
	}
	statusMap.Store(taskId, p)
	p.SyncDB()

	param := &PageTaskParam{
		TaskParam: TaskParam{taskID: taskId},
		filePath:  filePath,
		urls:      urls,
		headers:   headers,
		title:     title,
		pkg:       pkg,
		key:       key,
		novel:     mediaType == Novel,
	}
	taskParams.Store(taskId, param)

	// Honour the concurrency cap, the priority queue and the per-detail-entry
	// slot when first starting: the submit parks as Queued when it may not
	// run yet, exactly like the torrent engine's submit.
	enqueueOrStart(taskId)

	return MultipleLinkJson{IsDownloading: true, TaskID: taskId}, nil
}

func downloadPagesTask(param *PageTaskParam, ctx context.Context) {
	param.ctx = ctx
	taskId := param.taskID

	v, _ := statusMap.Load(taskId)
	if v == nil {
		log.Printf("Page download task %d: status missing, aborting", taskId)
		return
	}
	p := v.(*Progress)
	if p.Names == nil {
		p.Names = &[]string{}
	}

	// A resumed task re-downloads from the first MISSING page: the DB
	// progress count says how many completed.
	for i := param.resumePoint; i < len(param.urls); i++ {
		select {
		case <-ctx.Done():
			return
		default:
		}

		raw := param.urls[i]
		body, e := fetchPage(raw, param.headers)
		if e != nil {
			p.Status = Failed
			p.Error = fmt.Sprintf("page %d: %v", i, e)
			p.SyncDB()
			log.Printf("Page task %d failed: %v", taskId, e)
			return
		}
		// Written directly, not via network.SaveFile: that re-sanitizes the
		// path and strips the dot from "0000.png" ("0000png"), so the file
		// would land under a different name than pagePath expects. The names
		// here are generated safe (digits + a known extension).
		if err := os.WriteFile(pagePath(param, i), body, 0o644); err != nil {
			p.Status = Failed
			p.Error = fmt.Sprintf("page %d save: %v", i, err)
			p.SyncDB()
			return
		}

		p.Progrss = i + 1
		*p.Names = append(*p.Names, pagePath(param, i))
		p.SyncDB()
	}

	// All pages fetched — package them.
	out, err := packagePages(p, param)
	if err != nil {
		p.Status = Failed
		p.Error = fmt.Sprintf("package: %v", err)
		p.SyncDB()
		log.Printf("Page task %d packaging failed: %v", taskId, err)
		return
	}

	// The archive replaces the page directory as the deliverable.
	if err := os.RemoveAll(param.filePath); err != nil {
		log.Printf("Page task %d: cleanup of page dir failed: %v", taskId, err)
	}

	// Converting is the HAND-OFF state: the finished artifact is on disk and
	// the frontend owns the last hop that moves it into the user's download
	// tree (the temp dir is app-private on Android, so only the app can write
	// to Download/). It therefore has to be fully visible here — an empty
	// CurrentDownloading makes the frontend's move step look for a file at
	// "" and fail, leaving an empty folder behind and the archive in temp.
	// Reaching Completed in the backend instead would land the row on a temp
	// path the user can never open, and the frontend's own terminal update
	// would then be rejected as a downgrade.
	p.SavePath = out
	p.CurrentDownloading = out
	p.Status = Converting
	p.Error = ""
	p.SyncDB()
	log.Printf("Page task %d packaged: %s (awaiting frontend move)", taskId, out)
}

// pagePath is where page [i] lands inside the task's page directory. The
// extension comes from the REAL target so the image type survives; novel
// pages (plain text/HTML) fall back to .txt.
func pagePath(param *PageTaskParam, i int) string {
	ext := ".txt"
	if !param.novel {
		ext = strings.ToLower(filepath.Ext(network.ProxyURLTargetName(param.urls[i])))
		if ext == "" || len(ext) > 6 {
			ext = ".bin"
		}
	}
	return filepath.Join(param.filePath, fmt.Sprintf("%04d%s", i, ext))
}

// packagePages zips (manga) or concatenates (novel) the downloaded pages.
// Returns the final artifact path.
func packagePages(p *Progress, param *PageTaskParam) (string, error) {
	if p.MediaType == Novel {
		return packageNovelText(param)
	}
	return packageCbz(p, param)
}

// packageCbz zips the downloaded manga pages into a .cbz — a plain zip the
// zero-padded numeric names keep the reading order equal to the list order.
func packageCbz(p *Progress, param *PageTaskParam) (string, error) {
	out := artifactPath(p, param, ".cbz")
	archive, err := os.Create(out)
	if err != nil {
		return "", err
	}
	defer archive.Close()
	w := zip.NewWriter(archive)
	for i := range param.urls {
		data, err := os.ReadFile(pagePath(param, i))
		if err != nil {
			w.Close()
			return "", fmt.Errorf("read page %d: %w", i, err)
		}
		// Zero-padded numeric names keep the reading order == list order.
		entry, err := w.Create(fmt.Sprintf("%04d%s", i, filepath.Ext(pagePath(param, i))))
		if err != nil {
			w.Close()
			return "", err
		}
		if _, err := entry.Write(data); err != nil {
			w.Close()
			return "", err
		}
	}
	if err := w.Close(); err != nil {
		return "", err
	}
	return out, nil
}

// artifactPath is where the packaged deliverable lands: next to the page
// directory, named by the sanitized title.
func artifactPath(p *Progress, param *PageTaskParam, ext string) string {
	parent := filepath.Dir(param.filePath)
	base := network.SanitizeFilename(param.title)
	if base == "" || base == "." {
		base = fmt.Sprintf("download-%d", p.TaskID)
	}
	return filepath.Join(parent, base+ext)
}

// fetchPage performs a GET of one page. Mirrors the HLS segment fetch
// (network.ReadAll handles the size cap and decompression): the extension's
// playback headers apply to every page.
func fetchPage(raw string, headers map[string]string) ([]byte, error) {
	opts := &network.RequestOptions{Headers: headers, Method: "GET"}
	res, err := network.Request[[]byte](raw, opts, network.ReadAll)
	if err != nil {
		return nil, err
	}
	if res.StatusCode >= 400 {
		return nil, fmt.Errorf("fetch %s: HTTP status %d", raw, res.StatusCode)
	}
	return res.Body, nil
}

func resumePagesTask(taskId int) error {
	tp, _ := taskParams.Load(taskId)
	if tp == nil {
		return fmt.Errorf("task %d not found", taskId)
	}
	param, ok := tp.(*PageTaskParam)
	if !ok {
		return fmt.Errorf("task %d is not a page task", taskId)
	}
	sv, _ := statusMap.Load(taskId)
	completed := sv.(*Progress).Progrss
	if completed > len(param.urls) {
		completed = 0
	}
	param.resumePoint = completed
	startDownloadTask(param, downloadPagesTask)
	return nil
}
