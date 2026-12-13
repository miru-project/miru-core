package download

import (
	"testing"

	entDownload "github.com/miru-project/miru-core/ent/download"
)

// TestInitRestoresTasksHeld is the init rule: an app launch must never
// start network work on its own. A task that was mid-transfer when the
// backend stopped comes back Paused — not Downloading, and not Queued
// (the scheduler would promote it). Everything waits; the frontend is the
// brain and starts entries when the user acts.
func TestInitRestoresTasksHeld(t *testing.T) {
	resetSchedulerState()
	client := setupTestDB(t)
	withEntClient(t, client)

	// A pure no-op resume: nothing in this test may start real work.
	resumeFunc = func(id int) error {
		tasks.Store(id, func() {})
		return nil
	}

	dir := t.TempDir()
	// Four entries of different details, all mid-transfer (DB status
	// Downloading) when the backend stopped.
	for i, priority := range []int{4, 3, 2, 1} {
		detailURL := "https://example.org/detail-" + string(rune('1'+i))
		_, err := client.Download.Create().
			SetURL([]string{"https://example.org/playlist.m3u8"}).
			SetWatchUrl("https://example.org/watch-" + string(rune('1'+i))).
			SetDetailUrl(detailURL).
			SetHeaders(map[string]string{}).
			SetPackage("test-pkg").
			SetProgress([]int{1, 2}).
			SetKey("key-" + string(rune('1'+i))).
			SetTitle("Series " + string(rune('1'+i))).
			SetMediaType(entDownload.MediaTypeMp4).
			SetStatus("Downloading").
			SetSavePath(dir + "/missing-" + string(rune('1'+i)) + ".mp4").
			SetPriority(priority).
			Save(t.Context())
		if err != nil {
			t.Fatal(err)
		}
	}
	// A parked entry (Queued): a launch starts nothing either, so it also
	// comes back held — the scheduler pass at the end of Init would
	// otherwise promote it.
	_, err := client.Download.Create().
		SetURL([]string{"https://example.org/playlist.m3u8"}).
		SetWatchUrl("https://example.org/watch-queued").
		SetDetailUrl("https://example.org/detail-queued").
		SetHeaders(map[string]string{}).
		SetPackage("test-pkg").
		SetProgress([]int{1, 2}).
		SetKey("key-queued").
		SetTitle("Queued Series").
		SetMediaType(entDownload.MediaTypeMp4).
		SetStatus("Queued").
		SetSavePath(dir + "/missing-queued.mp4").
		Save(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	// A user-paused entry of yet another detail: pause is user intent and
	// must survive the restore untouched.
	_, err = client.Download.Create().
		SetURL([]string{"https://example.org/playlist.m3u8"}).
		SetWatchUrl("https://example.org/watch-paused").
		SetDetailUrl("https://example.org/detail-paused").
		SetHeaders(map[string]string{}).
		SetPackage("test-pkg").
		SetProgress([]int{1, 2}).
		SetKey("key-paused").
		SetTitle("Paused Series").
		SetMediaType(entDownload.MediaTypeMp4).
		SetStatus("Paused").
		SetSavePath(dir + "/missing-paused.mp4").
		Save(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	Init()

	// Nothing runs: an interrupted transfer is not a running transfer.
	if got := activeRunningCount(); got != 0 {
		t.Fatalf("expected 0 running after init, got %d", got)
	}

	var downloading, paused int
	statusMap.Range(func(_, v any) bool {
		switch v.(*Progress).Status {
		case Downloading:
			downloading++
		case Paused:
			paused++
		}
		return true
	})
	if downloading != 0 {
		t.Fatalf("expected no entry left downloading after init, got %d", downloading)
	}
	// Every entry waits, held and visible — the user starts them.
	if paused != 6 {
		t.Fatalf("expected all 6 entries held (paused) after init, got %d", paused)
	}
}

// TestInitRestoreConvertsInterruptedToHeld covers the semantic directly:
// the DB row says Downloading (it was interrupted), and the restored state
// is Paused so the scheduler will not promote it on its own.
func TestInitRestoreConvertsInterruptedToHeld(t *testing.T) {
	resetSchedulerState()
	client := setupTestDB(t)
	withEntClient(t, client)
	resumeFunc = func(id int) error {
		tasks.Store(id, func() {})
		return nil
	}

	_, err := client.Download.Create().
		SetURL([]string{"https://example.org/playlist.m3u8"}).
		SetWatchUrl("https://example.org/watch-1").
		SetDetailUrl("https://example.org/detail-1").
		SetHeaders(map[string]string{}).
		SetPackage("test-pkg").
		SetProgress([]int{1, 2}).
		SetKey("key-1").
		SetTitle("Series 1").
		SetMediaType(entDownload.MediaTypeMp4).
		SetStatus("Downloading").
		SetSavePath("/nonexistent/video.mp4").
		Save(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	Init()

	statuses := DownloadStatus()
	if len(statuses) != 1 {
		t.Fatalf("expected 1 restored task, got %d", len(statuses))
	}
	for _, p := range statuses {
		if p.Status != Paused {
			t.Fatalf("expected the interrupted task restored as Paused, got %s", p.Status)
		}
	}
	if got := activeRunningCount(); got != 0 {
		t.Fatalf("expected 0 running, got %d", got)
	}
}
