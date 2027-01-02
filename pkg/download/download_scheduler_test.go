package download

import (
	"context"
	"testing"
	"time"
)

// TestActiveRunningCount verifies the running-slot counter tracks live tasks.
func TestActiveRunningCount(t *testing.T) {
	resetSchedulerState()
	if got := activeRunningCount(); got != 0 {
		t.Fatalf("expected 0 running, got %d", got)
	}
	tasks.Store(1, noopCancel())
	tasks.Store(2, noopCancel())
	if got := activeRunningCount(); got != 2 {
		t.Fatalf("expected 2 running, got %d", got)
	}
}

// TestNextRunnableQueued picks the queued task with the greatest priority
// among the entries that have no running task (ties -> lower id wins).
func TestNextRunnableQueued(t *testing.T) {
	resetSchedulerState()
	statusMap.Store(1, &Progress{TaskID: 1, Status: Queued, Priority: 5})
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 9})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Queued, Priority: 9}) // tie -> lower id wins
	statusMap.Store(4, &Progress{TaskID: 4, Status: Paused})              // not queued

	if id, _ := nextRunnableQueued(map[string]int{}); id != 2 {
		t.Fatalf("expected task 2 (priority 9, lower id on tie), got %d", id)
	}

	// No queued tasks -> 0.
	statusMap.Range(func(k, v any) bool {
		v.(*Progress).Status = Paused
		return true
	})
	if id, _ := nextRunnableQueued(map[string]int{}); id != 0 {
		t.Fatalf("expected 0 when nothing queued, got %d", id)
	}
}

// TestNextRunnableQueuedSkipsBusyEntry verifies a candidate whose detail
// entry already runs is skipped in favour of a lower-priority runnable one.
func TestNextRunnableQueuedSkipsBusyEntry(t *testing.T) {
	resetSchedulerState()
	statusMap.Store(1, &Progress{TaskID: 1, Status: Queued, Priority: 9, Package: "p", DetailUrl: "d1"})
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 1, Package: "p", DetailUrl: "d2"})

	// d1's slot is busy: the high-priority head is skipped, d2 wins.
	id, _ := nextRunnableQueued(map[string]int{"p|d1": 1})
	if id != 2 {
		t.Fatalf("expected task 2 when task 1's entry is busy, got %d", id)
	}

	// d1's slot free again: the head wins.
	if id, _ := nextRunnableQueued(map[string]int{}); id != 1 {
		t.Fatalf("expected task 1 when d1 is free, got %d", id)
	}
}

// TestConcurrencyCapQueuesWhenFull confirms a new task is Queued (not started)
// when the running count already equals the cap.
func TestConcurrencyCapQueuesWhenFull(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 2

	// Two tasks already running.
	statusMap.Store(10, &Progress{TaskID: 10, Status: Downloading, MediaType: Mp4})
	statusMap.Store(11, &Progress{TaskID: 11, Status: Downloading, MediaType: Mp4})
	tasks.Store(10, noopCancel())
	tasks.Store(11, noopCancel())

	// A third task tries to start.
	statusMap.Store(12, &Progress{TaskID: 12, Status: Downloading, MediaType: Mp4})
	enqueueOrStart(12)

	v, _ := statusMap.Load(12)
	if v.(*Progress).Status != Queued {
		t.Fatalf("expected task 12 to be Queued at capacity, got %s", v.(*Progress).Status)
	}
}

// TestSchedulerPromotesByPriority verifies a freed slot promotes the highest
// priority runnable queued task (and only up to the cap).
func TestSchedulerPromotesByPriority(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 1

	// One running task.
	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4})
	tasks.Store(1, noopCancel())

	// Two queued tasks with different priorities.
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 1, MediaType: Mp4})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Queued, Priority: 7, MediaType: Mp4})

	// Free the slot.
	tasks.Delete(1)
	scheduleDownloads()

	v3, _ := statusMap.Load(3)
	v2, _ := statusMap.Load(2)
	if v3.(*Progress).Status != Downloading {
		t.Fatalf("expected highest-priority task 3 to start, got %s", v3.(*Progress).Status)
	}
	if v2.(*Progress).Status != Queued {
		t.Fatalf("expected lower-priority task 2 to remain Queued, got %s", v2.(*Progress).Status)
	}
	if activeRunningCount() != 1 {
		t.Fatalf("expected exactly 1 running after promotion, got %d", activeRunningCount())
	}
}

// TestEnqueueParksSecondTaskOfSameDetail is the A/B half of the reported
// scenario: A and B are download entries registered under the SAME detail
// url, C under another. A starts; B — though the global cap has room — must
// park, so the second slot stays free for C's detail.
func TestEnqueueParksSecondTaskOfSameDetail(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 3

	// A running.
	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "detail-1"})
	tasks.Store(1, noopCancel())

	// B submitted under the SAME detail url.
	statusMap.Store(2, &Progress{TaskID: 2, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "detail-1"})
	enqueueOrStart(2)

	v2, _ := statusMap.Load(2)
	if v2.(*Progress).Status != Queued {
		t.Fatalf("expected task 2 (same detail as running task 1) to be Queued, got %s", v2.(*Progress).Status)
	}
	if activeRunningCount() != 1 {
		t.Fatalf("expected 1 running slot occupied, got %d", activeRunningCount())
	}

	// C submitted under ANOTHER detail url takes the second slot.
	statusMap.Store(3, &Progress{TaskID: 3, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "detail-2"})
	enqueueOrStart(3)

	v3, _ := statusMap.Load(3)
	if v3.(*Progress).Status != Downloading {
		t.Fatalf("expected task 3 (different detail) to start, got %s", v3.(*Progress).Status)
	}
	if activeRunningCount() != 2 {
		t.Fatalf("expected 2 running slots occupied, got %d", activeRunningCount())
	}
}

// TestSchedulerPromotesSiblingAfterEntryFrees is the release half: when A
// finishes, B (parked under the same detail url) is promoted on the next
// scheduler pass.
func TestSchedulerPromotesSiblingAfterEntryFrees(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 3

	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "detail-1"})
	tasks.Store(1, noopCancel())
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 5, MediaType: Mp4, Package: "p", DetailUrl: "detail-1"})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "detail-2"})
	tasks.Store(3, noopCancel())

	// A (task 1) finishes: its goroutine and slot go away.
	tasks.Delete(1)
	scheduleDownloads()

	v2, _ := statusMap.Load(2)
	if v2.(*Progress).Status != Downloading {
		t.Fatalf("expected task 2 promoted after its entry's slot freed, got %s", v2.(*Progress).Status)
	}
}

// TestSchedulerSkipsBlockedHeadForOtherDetail covers the queue-shaped case:
// a blocked head must not stop lower-priority tasks of OTHER entries from
// using a free slot.
func TestSchedulerSkipsBlockedHeadForOtherDetail(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 2

	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4, Package: "p", DetailUrl: "d1"})
	tasks.Store(1, noopCancel())
	// High-priority head blocked by d1's running task, plus a runnable task
	// of another entry.
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 9, MediaType: Mp4, Package: "p", DetailUrl: "d1"})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Queued, Priority: 1, MediaType: Mp4, Package: "p", DetailUrl: "d2"})

	scheduleDownloads()

	v3, _ := statusMap.Load(3)
	if v3.(*Progress).Status != Downloading {
		t.Fatalf("expected task 3 (other entry) to take the free slot, got %s", v3.(*Progress).Status)
	}
	v2, _ := statusMap.Load(2)
	if v2.(*Progress).Status != Queued {
		t.Fatalf("expected blocked head 2 to stay Queued, got %s", v2.(*Progress).Status)
	}
}

// TestReorderTasksAssignsPriorities checks that the requested order maps to
// descending priorities (front = highest).
func TestReorderTasksAssignsPriorities(t *testing.T) {
	resetSchedulerState()
	statusMap.Store(1, &Progress{TaskID: 1, Status: Paused, MediaType: Mp4})
	statusMap.Store(2, &Progress{TaskID: 2, Status: Paused, MediaType: Mp4})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Paused, MediaType: Mp4})

	if err := ReorderTasks([]int{3, 1, 2}); err != nil {
		t.Fatalf("ReorderTasks returned error: %v", err)
	}
	v3, _ := statusMap.Load(3)
	v1, _ := statusMap.Load(1)
	v2, _ := statusMap.Load(2)
	if v3.(*Progress).Priority != 3 {
		t.Fatalf("expected task 3 (front) priority 3, got %d", v3.(*Progress).Priority)
	}
	if v1.(*Progress).Priority != 2 {
		t.Fatalf("expected task 1 (middle) priority 2, got %d", v1.(*Progress).Priority)
	}
	if v2.(*Progress).Priority != 1 {
		t.Fatalf("expected task 2 (back) priority 1, got %d", v2.(*Progress).Priority)
	}
}

// TestSetPriorityUpdatesAndReschedules verifies SetPriority changes the value
// and that a higher priority can be promoted when a slot is free.
func TestSetPriorityUpdatesAndReschedules(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 1

	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4})
	tasks.Store(1, noopCancel())
	statusMap.Store(2, &Progress{TaskID: 2, Status: Queued, Priority: 0, MediaType: Mp4})

	// Free the slot, then bump task 2's priority and reschedule.
	tasks.Delete(1)
	if err := SetPriority(2, 100); err != nil {
		t.Fatalf("SetPriority returned error: %v", err)
	}
	v2, _ := statusMap.Load(2)
	if v2.(*Progress).Status != Downloading {
		t.Fatalf("expected task 2 promoted after priority bump, got %s", v2.(*Progress).Status)
	}
	if v2.(*Progress).Priority != 100 {
		t.Fatalf("expected priority 100, got %d", v2.(*Progress).Priority)
	}
}

// TestCapShrinkDemotesLowestPriority parks the excess running task back in
// the queue when the cap drops below the running count — the lowest-priority
// task first — and never re-promotes it on the same pass.
func TestCapShrinkDemotesLowestPriority(t *testing.T) {
	resetSchedulerState()
	canceled := map[int]bool{}
	trackCancel := func(id int) context.CancelFunc {
		return func() { canceled[id] = true }
	}
	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4, Priority: 10, Package: "p", DetailUrl: "d1"})
	statusMap.Store(2, &Progress{TaskID: 2, Status: Downloading, MediaType: Mp4, Priority: 9, Package: "p", DetailUrl: "d2"})
	statusMap.Store(3, &Progress{TaskID: 3, Status: Downloading, MediaType: Mp4, Priority: 1, Package: "p", DetailUrl: "d3"})
	statusMap.Store(4, &Progress{TaskID: 4, Status: Queued, Priority: 5, MediaType: Mp4, Package: "p", DetailUrl: "d4"})
	for _, id := range []int{1, 2, 3} {
		tasks.Store(id, trackCancel(id))
	}
	maxConcurrent = 4

	// Cap matches the running count: nothing to demote.
	demoteToConcurrencyCap()
	if activeRunningCount() != 3 {
		t.Fatalf("expected 3 still running, got %d", activeRunningCount())
	}

	// 4 -> 2: task 3 (lowest priority) yields its slot.
	maxConcurrent = 2
	demoteToConcurrencyCap()
	if !canceled[3] {
		t.Fatal("expected task 3's goroutine to be cancelled")
	}
	v3, _ := statusMap.Load(3)
	if v3.(*Progress).Status != Queued {
		t.Fatalf("expected task 3 Queued (back in the queue), got %s", v3.(*Progress).Status)
	}
	for _, id := range []int{1, 2} {
		if _, running := tasks.Load(id); !running {
			t.Fatalf("expected task %d (higher priority) to keep running", id)
		}
	}
	if canceled[1] || canceled[2] {
		t.Fatal("a higher-priority task was demoted")
	}
	// The queued task must NOT sneak into the freed slot on the same pass.
	v4, _ := statusMap.Load(4)
	if v4.(*Progress).Status != Queued {
		t.Fatalf("expected task 4 to stay Queued while at cap, got %s", v4.(*Progress).Status)
	}

	// 2 -> 1: the next victim is the next-lowest priority (task 2).
	maxConcurrent = 1
	demoteToConcurrencyCap()
	v2, _ := statusMap.Load(2)
	if v2.(*Progress).Status != Queued {
		t.Fatalf("expected task 2 Queued on the second shrink, got %s", v2.(*Progress).Status)
	}
	if activeRunningCount() != 1 {
		t.Fatalf("expected 1 running slot, got %d", activeRunningCount())
	}

	// Cap back up to 3 with task 1 still running: promotion respects
	// priority, so task 2 (9) and task 4 (5) take the two free slots and the
	// demoted task 3 (1) — the lowest priority — stays queued.
	maxConcurrent = 3
	scheduleDownloads()
	for _, tc := range []struct {
		id   int
		want Status
	}{{2, Downloading}, {4, Downloading}, {3, Queued}} {
		v, _ := statusMap.Load(tc.id)
		if v.(*Progress).Status != tc.want {
			t.Fatalf("expected task %d %s after the cap raised, got %s", tc.id, tc.want, v.(*Progress).Status)
		}
	}
}

// TestPauseTaskIsIdempotent covers the pause of an entry the backend
// already holds: a Converting task lost its goroutine (FFmpeg runs on the
// frontend), a demoted entry was requeued, and the frontend's view still
// shows both as running. Pausing them must be a no-op success, not a
// "task not found" error — that error is what produced the giant toast.
func TestPauseTaskIsIdempotent(t *testing.T) {
	resetSchedulerState()

	// A task with no goroutine (Converting/Paused/Queued all lose theirs).
	statusMap.Store(1, &Progress{TaskID: 1, Status: Converting, MediaType: Mp4})
	if err := PauseTask(1); err != nil {
		t.Fatalf("pausing an already-held task must not error, got %v", err)
	}
	v, _ := statusMap.Load(1)
	if v.(*Progress).Status != Paused {
		t.Fatalf("expected the held task marked Paused, got %s", v.(*Progress).Status)
	}

	// An unknown task is still a genuine error.
	if err := PauseTask(999); err == nil {
		t.Fatal("expected an error for an unknown task")
	}

	// A running task really stops.
	statusMap.Store(2, &Progress{TaskID: 2, Status: Downloading, MediaType: Mp4})
	canceled := false
	var stop context.CancelFunc = func() { canceled = true }
	tasks.Store(2, stop)
	if err := PauseTask(2); err != nil {
		t.Fatalf("pausing a running task failed: %v", err)
	}
	if !canceled {
		t.Fatal("expected the running task's goroutine to be cancelled")
	}
	if _, running := tasks.Load(2); running {
		t.Fatal("expected the task removed from the running set")
	}
}

// TestResumeTaskIsIdempotent pins the mirror: resuming an entry that is
// already transferring succeeds instead of erroring, because the frontend
// re-asserts its whole queue on every cap change.
func TestResumeTaskIsIdempotent(t *testing.T) {
	resetSchedulerState()
	statusMap.Store(1, &Progress{TaskID: 1, Status: Downloading, MediaType: Mp4})
	tasks.Store(1, noopCancel())

	if err := ResumeTask(1); err != nil {
		t.Fatalf("resuming an already-running task must not error, got %v", err)
	}
	// Still exactly one goroutine — no duplicate start.
	count := 0
	tasks.Range(func(_, _ any) bool { count++; return true })
	if count != 1 {
		t.Fatalf("expected 1 running task, got %d", count)
	}
}

// TestGetMaxConcurrentBounds ensures the cap is never below 1.
func TestGetMaxConcurrentBounds(t *testing.T) {
	resetSchedulerState()
	maxConcurrent = 0
	if got := GetMaxConcurrent(); got != 1 {
		t.Fatalf("expected min cap 1, got %d", got)
	}
	maxConcurrent = 5
	if got := GetMaxConcurrent(); got != 5 {
		t.Fatalf("expected cap 5, got %d", got)
	}
}

// A paused run can outlive the pause (a stream finishes its segment request
// first). Ending after the resume, it must not take the new run with it.
func TestOldRunEndingLateLeavesTheResumedRunAlone(t *testing.T) {
	resetSchedulerState()
	t.Cleanup(ClearActiveProgressForTest)
	p := &Progress{TaskID: genTaskID(), Status: Downloading, MediaType: Hls, Key: "late"}
	statusMap.Store(p.TaskID, p)
	param := &Mp4TaskParam{TaskParam: TaskParam{taskID: p.TaskID}}

	oldMayEnd, oldEnded := make(chan struct{}), make(chan struct{})
	startDownloadTask(param, func(*Mp4TaskParam, context.Context) {
		defer close(oldEnded)
		<-oldMayEnd
	})
	if err := PauseTask(p.TaskID); err != nil {
		t.Fatal(err)
	}

	newStopped := make(chan struct{})
	p.Status = Downloading
	startDownloadTask(param, func(_ *Mp4TaskParam, ctx context.Context) {
		<-ctx.Done()
		close(newStopped)
	})
	close(oldMayEnd)
	<-oldEnded
	time.Sleep(50 * time.Millisecond)

	if _, running := tasks.Load(p.TaskID); !running {
		t.Error("the resumed run is no longer tracked")
	}
	if err := PauseTask(p.TaskID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-newStopped:
	case <-time.After(2 * time.Second):
		t.Fatal("pause did not stop the resumed run")
	}
}
