package download

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	log "github.com/miru-project/miru-core/pkg/logger"

	"github.com/miru-project/miru-core/pkg/network"
)

func downloadMp4(filePath string, url string, header map[string]string, title string, pkg string, key string, detailUrl string, watchUrl string, category Category) (MultipleLinkJson, error) {

	// Derive the saved file name from the REAL upstream target, not from the
	// proxy path placeholder / query string. When url is a miru-core proxy URL
	// (e.g. http://127.0.0.1:3000/proxy/file-16-f2-v1-a1.xls?__u=<b64>...), the
	// original file name lives in the base64url __u param, so we resolve it and
	// use path.Base of that. This fixes the long/garbled file name bug where
	// path.Base(proxyURL) returned the whole query string glued onto the
	// placeholder name.
	fileName := filepath.Join(filePath, network.SanitizeFilename(network.ProxyURLTargetName(url)))

	taskId := genTaskID()
	p := &Progress{
		Progrss:   0,
		Names:     &[]string{network.ProxyURLTargetName(url)},
		Total:     0,
		Status:    Downloading,
		MediaType: Mp4,
		Category:  category,
		TaskID:    taskId,
		Title:     title,
		Package:   pkg,
		Key:       key,
		URL:       []string{url},
		Headers:   header,
		SavePath:  fileName,
		DetailUrl: detailUrl,
		WatchUrl:  watchUrl,
	}
	statusMap.Store(taskId, p)
	p.SyncDB()

	mp4Param := &Mp4TaskParam{
		TaskParam: TaskParam{taskID: taskId},
		filePath:  fileName,
		header:    header,
		url:       url,
		title:     title,
		pkg:       pkg,
		key:       key,
	}
	taskParams.Store(taskId, mp4Param)

	// Honour the concurrency cap, the priority queue and the per-detail-entry
	// slot when first starting: the submit parks as Queued when it may not
	// run yet, exactly like the torrent engine's submit.
	enqueueOrStart(taskId)
	return MultipleLinkJson{IsDownloading: true, TaskID: taskId}, nil
}

func downloadMp4Task(param *Mp4TaskParam, ctx context.Context) {
	err := param.transfer(ctx)
	if ctx.Err() != nil {
		// Paused, requeued or cancelled: whoever stopped the task has already
		// recorded its new status.
		log.Printf("Mp4 download task %d stopped", param.taskID)
		return
	}
	if err != nil {
		log.Println("Error downloading mp4 file:", err)
		failTask(param.taskID, err)
		return
	}
	if v, ok := statusMap.Load(param.taskID); ok {
		// The frontend moves the finished file and completes the task.
		p := v.(*Progress)
		p.Status = Converting
		p.SyncDB()
	}
}

// progressInterval limits how often a transfer publishes and stores progress.
const progressInterval = 500 * time.Millisecond

// transfer downloads the file, continuing after the bytes already on disk.
func (t *Mp4TaskParam) transfer(ctx context.Context) error {
	v, ok := statusMap.Load(t.taskID)
	if !ok {
		return nil // cancelled before it started
	}
	p := v.(*Progress)

	// The file, not the recorded progress, says where to continue. Without
	// progress a file at this path is a leftover of something else.
	var start int64
	if p.Progrss > 0 {
		if info, err := os.Stat(t.filePath); err == nil {
			start = info.Size()
		}
	}
	headers := make(map[string]string, len(t.header)+1)
	for k, v := range t.header {
		if !strings.EqualFold(k, "Range") {
			headers[k] = v
		}
	}
	if start > 0 {
		headers["Range"] = fmt.Sprintf("bytes=%d-", start)
	}

	res, err := network.OpenStream(ctx, t.url, headers)
	if err != nil {
		return err
	}
	defer res.Body.Close()

	total := max(res.ContentLength, 0)
	switch res.StatusCode {
	case http.StatusOK:
		start = 0 // the server sends the whole file, whatever was asked
	case http.StatusPartialContent:
		var from, to int64
		if _, err := fmt.Sscanf(res.Header.Get("Content-Range"), "bytes %d-%d/%d", &from, &to, &total); err != nil && total > 0 {
			total += start // "bytes 5-9/*": the length is that of the rest
		}
		if from != start {
			return fmt.Errorf("server continued at byte %d instead of %d", from, start)
		}
	case http.StatusRequestedRangeNotSatisfiable:
		var size int64
		if _, err := fmt.Sscanf(res.Header.Get("Content-Range"), "bytes */%d", &size); err == nil && size == start && start > 0 {
			return nil // everything was already on disk
		}
		return fmt.Errorf("HTTP %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	default:
		return fmt.Errorf("HTTP %d %s", res.StatusCode, http.StatusText(res.StatusCode))
	}
	if strings.HasPrefix(res.Header.Get("Content-Type"), "text/html") {
		return errors.New("the server returned a web page instead of a video")
	}

	if err := os.MkdirAll(filepath.Dir(t.filePath), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(t.filePath, os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := file.Truncate(start); err != nil {
		return err
	}
	if _, err := file.Seek(start, io.SeekStart); err != nil {
		return err
	}

	p.CurrentDownloading = t.filePath
	p.Error = ""
	p.Status = Downloading
	p.Total = int(total)
	done := start
	p.Progrss = int(done)
	p.SyncDB()

	buf := make([]byte, 256*1024)
	last := time.Now()
	for {
		n, readErr := res.Body.Read(buf)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if n > 0 {
			if _, err := file.Write(buf[:n]); err != nil {
				return err
			}
			done += int64(n)
			p.Progrss = int(done) // current even when a pause stores it
			if time.Since(last) >= progressInterval {
				last = time.Now()
				p.SyncDB()
			}
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return readErr
		}
	}
	if total > 0 && done != total {
		return fmt.Errorf("received %d of %d bytes", done, total)
	}
	p.Total = int(done)
	return file.Close()
}

func resumeMp4Task(taskId int) error {

	tp, _ := taskParams.Load(taskId)
	if tp == nil {
		return fmt.Errorf("task %d not found", taskId)
	}

	mp4TaskParam, ok := tp.(*Mp4TaskParam)
	if !ok {
		return fmt.Errorf("task %d is not a mp4 task", taskId)
	}

	startDownloadTask(mp4TaskParam, downloadMp4Task)

	return nil
}

type Mp4TaskParam struct {
	TaskParam
	filePath string
	header   map[string]string
	url      string
	title    string
	pkg      string
	key      string
}
