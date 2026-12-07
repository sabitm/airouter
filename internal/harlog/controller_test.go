package harlog

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestControllerRuntimeLifecycle(t *testing.T) {
	c := NewController(false, "v", discardLogger())
	if c.Mode() != ModeRuntime {
		t.Fatalf("mode = %v", c.Mode())
	}
	st := c.Status()
	if st.State != StateIdle || st.InFlight != 0 {
		t.Fatalf("idle status = %+v", st)
	}
	if c.Acquire() != nil {
		t.Fatal("idle acquire should be nil")
	}
	if _, err := c.Download(); !errors.Is(err, ErrNotAvailable) {
		t.Fatalf("idle download = %v", err)
	}
	if err := c.Stop(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("stop idle = %v", err)
	}

	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	st = c.Status()
	if st.State != StateRecording || st.StartedAt.IsZero() {
		t.Fatalf("recording status = %+v", st)
	}
	if _, err := c.Download(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("recording download = %v", err)
	}
	if err := c.Start(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("start while recording = %v", err)
	}

	l1 := c.Acquire()
	if l1 == nil || l1.Recorder() == nil {
		t.Fatal("expected lease")
	}
	l1.Recorder().EnsurePage("page_a", "t", time.Now())
	l1.Recorder().Record(RecordInput{
		PageID: "page_a", Method: "GET", URL: "http://x", Status: 200, StartedAt: time.Now(),
	})
	if st := c.Status(); st.InFlight != 1 || st.Pages != 1 || st.Entries != 1 {
		t.Fatalf("in-flight status = %+v", st)
	}

	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	st = c.Status()
	if st.State != StateStopping || st.InFlight != 1 {
		t.Fatalf("stopping status = %+v", st)
	}
	if c.Acquire() != nil {
		t.Fatal("acquire after stop should be nil")
	}
	if _, err := c.Download(); !errors.Is(err, ErrNotReady) {
		t.Fatalf("stopping download = %v", err)
	}
	if err := c.Start(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("start while stopping = %v", err)
	}
	if err := c.Stop(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("double stop = %v", err)
	}

	l1.Release()
	l1.Release() // exactly once
	st = c.Status()
	if st.State != StateStopped || st.InFlight != 0 || st.StoppedAt.IsZero() {
		t.Fatalf("stopped status = %+v", st)
	}
	if st.InFlightAtCutoff != 0 {
		t.Fatalf("clean stop cutoff = %d", st.InFlightAtCutoff)
	}
	if c.timer != nil {
		t.Fatal("clean stop left a timer armed")
	}
	if c.rec != nil || c.snapshot == nil {
		t.Fatalf("stopped ownership rec=%v snapshot=%v", c.rec, c.snapshot)
	}
	data, err := c.Download()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}

	// Start replaces stopped recorder and drops the retained snapshot.
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if c.snapshot != nil {
		t.Fatal("Start retained the stopped snapshot")
	}
	st = c.Status()
	if st.State != StateRecording || st.Entries != 0 || st.Pages != 0 || !st.StoppedAt.IsZero() {
		t.Fatalf("fresh start status = %+v", st)
	}
	if st.InFlightAtCutoff != 0 {
		t.Fatalf("fresh start cutoff = %d", st.InFlightAtCutoff)
	}
	// Immediate stop with no in-flight goes Stopped.
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	if st := c.Status(); st.State != StateStopped {
		t.Fatalf("empty stop = %+v", st)
	}
	if err := c.Stop(); !errors.Is(err, ErrInvalidTransition) {
		t.Fatalf("stop stopped = %v", err)
	}
}

func TestControllerFileMode(t *testing.T) {
	c := NewController(true, "fv", discardLogger())
	if c.Mode() != ModeFile {
		t.Fatalf("mode = %v", c.Mode())
	}
	if st := c.Status(); st.State != StateRecording || st.Mode != ModeFile {
		t.Fatalf("status = %+v", st)
	}
	if err := c.Start(); !errors.Is(err, ErrFileMode) {
		t.Fatalf("Start = %v", err)
	}
	if err := c.Stop(); !errors.Is(err, ErrFileMode) {
		t.Fatalf("Stop = %v", err)
	}
	l := c.Acquire()
	if l == nil {
		t.Fatal("file acquire nil")
	}
	l.Recorder().EnsurePage("page_f", "t", time.Now())
	l.Release()
	data, err := c.Download()
	if err != nil {
		t.Fatal(err)
	}
	if len(data) == 0 {
		t.Fatal("empty download")
	}
	if c.FileRecorder() == nil {
		t.Fatal("FileRecorder nil")
	}
	// Runtime controller has no file recorder.
	rt := NewController(false, "v", discardLogger())
	if rt.FileRecorder() != nil {
		t.Fatal("runtime FileRecorder should be nil")
	}
}

func TestControllerDownloadDoesNotBlockAcquire(t *testing.T) {
	c := NewController(true, "file", discardLogger())
	rec := c.FileRecorder()
	rec.mu.Lock()

	downloadStarted := make(chan struct{})
	downloadDone := make(chan error, 1)
	go func() {
		close(downloadStarted)
		_, err := c.Download()
		downloadDone <- err
	}()
	<-downloadStarted
	// Give Download time to select the recorder and block on its mutex.
	time.Sleep(20 * time.Millisecond)

	acquireDone := make(chan *Lease, 1)
	go func() { acquireDone <- c.Acquire() }()
	select {
	case lease := <-acquireDone:
		if lease == nil {
			t.Fatal("file acquire nil")
		}
		lease.Release()
	case <-time.After(500 * time.Millisecond):
		rec.mu.Unlock()
		t.Fatal("live download blocked request acquisition")
	}

	rec.mu.Unlock()
	if err := <-downloadDone; err != nil {
		t.Fatalf("Download: %v", err)
	}
}

func TestControllerConcurrentAcquireStop(t *testing.T) {
	c := NewController(false, "race", discardLogger())
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	const n = 64
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			l := c.Acquire()
			if l == nil {
				return
			}
			l.Recorder().EnsurePage("page_x", "t", time.Now())
			l.Recorder().Record(RecordInput{
				PageID: "page_x", Method: "POST", URL: "http://x", Status: 200, StartedAt: time.Now(),
			})
			time.Sleep(time.Millisecond)
			l.Release()
			l.Release()
		}()
	}
	// Concurrent status/download while recording.
	done := make(chan struct{})
	go func() {
		defer close(done)
		for i := 0; i < 100; i++ {
			_ = c.Status()
			_, _ = c.Download()
		}
	}()
	time.Sleep(2 * time.Millisecond)
	if err := c.Stop(); err != nil && !errors.Is(err, ErrInvalidTransition) {
		// Stop may race with a prior Stop only if called twice; single call ok.
		t.Fatalf("Stop: %v", err)
	}
	wg.Wait()
	<-done
	// Drain if still stopping.
	deadline := time.Now().Add(2 * time.Second)
	for c.Status().State == StateStopping && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	st := c.Status()
	if st.State != StateStopped {
		t.Fatalf("final state = %+v", st)
	}
	if st.InFlight != 0 {
		t.Fatalf("inFlight = %d", st.InFlight)
	}
	if _, err := c.Download(); err != nil {
		t.Fatalf("download: %v", err)
	}
}

func TestControllerStopWithoutLeases(t *testing.T) {
	c := NewController(false, "v", discardLogger())
	if err := c.Start(); err != nil {
		t.Fatal(err)
	}
	if err := c.Stop(); err != nil {
		t.Fatal(err)
	}
	st := c.Status()
	if st.State != StateStopped || st.InFlight != 0 || st.InFlightAtCutoff != 0 {
		t.Fatalf("status = %+v", st)
	}
	if c.timer != nil {
		t.Fatal("timer armed without leases")
	}
	if c.rec != nil || c.snapshot == nil {
		t.Fatalf("empty stop ownership rec=%v snapshot=%v", c.rec, c.snapshot)
	}
	data, err := c.Download()
	if err != nil {
		t.Fatalf("Download: %v", err)
	}
	empty, err := New("v").MarshalHAR()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, empty) {
		t.Fatalf("empty stopped download differs from empty document\ngot:\n%s\nwant:\n%s", data, empty)
	}
}

func TestControllerStopDrainsBeforeGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewController(false, "v", discardLogger())
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		lease := c.Acquire()
		lease.Recorder().EnsurePage("page_a", "t", time.Now())
		lease.Recorder().Record(RecordInput{
			PageID: "page_a", Method: "GET", URL: "http://x", Status: 200, StartedAt: time.Now(),
		})
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		if st := c.Status(); st.State != StateStopping || st.InFlight != 1 {
			t.Fatalf("stopping status = %+v", st)
		}
		lease.Release()
		st := c.Status()
		if st.State != StateStopped || st.InFlight != 0 || st.InFlightAtCutoff != 0 {
			t.Fatalf("drained status = %+v", st)
		}
		if c.timer != nil {
			t.Fatal("drain left a timer armed")
		}
		// A stopped timer must not change the clean cutoff later.
		time.Sleep(2 * stopGrace)
		synctest.Wait()
		st = c.Status()
		if st.State != StateStopped || st.InFlightAtCutoff != 0 {
			t.Fatalf("status after grace = %+v", st)
		}
	})
}

func TestControllerStopGraceTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewController(false, "v", discardLogger())
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		l1 := c.Acquire()
		l2 := c.Acquire()
		l1.Recorder().EnsurePage("page_before", "before", time.Now())
		l1.Recorder().Record(RecordInput{
			PageID: "page_before", Method: "GET", URL: "http://before", Status: 200, StartedAt: time.Now(),
		})
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		if st := c.Status(); st.State != StateStopping || st.InFlight != 2 {
			t.Fatalf("stopping status = %+v", st)
		}
		if _, err := c.Download(); !errors.Is(err, ErrNotReady) {
			t.Fatalf("stopping download = %v", err)
		}

		time.Sleep(stopGrace + time.Millisecond)
		synctest.Wait()
		st := c.Status()
		if st.State != StateStopped || st.InFlight != 0 || st.InFlightAtCutoff != 2 {
			t.Fatalf("cutoff status = %+v", st)
		}
		if st.StoppedAt.IsZero() || st.Pages != 1 || st.Entries != 1 {
			t.Fatalf("cutoff stats = %+v", st)
		}
		if c.timer != nil {
			t.Fatal("cutoff left a timer armed")
		}
		if c.rec != nil || c.snapshot == nil {
			t.Fatalf("cutoff ownership rec=%v snapshot=%v", c.rec, c.snapshot)
		}

		data, err := c.Download()
		if err != nil {
			t.Fatalf("stopped Download: %v", err)
		}
		var doc struct {
			Log struct {
				Pages []struct {
					ID string `json:"id"`
				} `json:"pages"`
				Entries []struct {
					PageRef string `json:"pageref"`
				} `json:"entries"`
			} `json:"log"`
		}
		if err := json.Unmarshal(data, &doc); err != nil {
			t.Fatalf("download JSON: %v", err)
		}
		if len(doc.Log.Pages) != 1 || len(doc.Log.Entries) != 1 || doc.Log.Entries[0].PageRef != "page_before" {
			t.Fatalf("download contents = %+v", doc.Log)
		}

		// An old release after cutoff is a no-op for the stopped session.
		l1.Release()
		st = c.Status()
		if st.State != StateStopped || st.InFlightAtCutoff != 2 || st.Entries != 1 {
			t.Fatalf("late release changed stopped status = %+v", st)
		}

		// Old leases must not touch the next recording's counters or state.
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		l3 := c.Acquire()
		l2.Release()
		st = c.Status()
		if st.State != StateRecording || st.InFlight != 1 || st.InFlightAtCutoff != 0 {
			t.Fatalf("new session after late releases = %+v", st)
		}
		l3.Release()
		if st := c.Status(); st.State != StateRecording || st.InFlight != 0 {
			t.Fatalf("new session after drain = %+v", st)
		}
	})
}

func TestControllerStopDetachesPinnedRecorder(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		c := NewController(false, "v", discardLogger())
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		late := c.Acquire()
		old := late.Recorder()
		old.EnsurePage("page_old", "old", time.Now())
		old.Record(RecordInput{
			PageID: "page_old", Method: "GET", URL: "http://old", Status: 200, StartedAt: time.Now(),
		})
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		time.Sleep(stopGrace + time.Millisecond)
		synctest.Wait()

		st := c.Status()
		if st.State != StateStopped || st.InFlightAtCutoff != 1 || st.Pages != 1 || st.Entries != 1 {
			t.Fatalf("stopped status = %+v", st)
		}
		if c.rec != nil || c.snapshot == nil {
			t.Fatalf("stopped ownership rec=%v snapshot=%v", c.rec, c.snapshot)
		}
		if len(old.pages) != 0 || len(old.entries) != 0 || len(old.pageIDs) != 0 {
			t.Fatalf("detached recorder retains document: pages=%d entries=%d pageIDs=%d",
				len(old.pages), len(old.entries), len(old.pageIDs))
		}
		if len(c.snapshot.Pages) != 1 || c.snapshot.Pages[0].ID != "page_old" ||
			len(c.snapshot.Entries) != 1 || c.snapshot.Entries[0].Request.URL != "http://old" {
			t.Fatalf("snapshot does not retain old session: %+v", c.snapshot)
		}

		// Late writes on the pinned recorder are no-ops; the snapshot is unchanged.
		old.EnsurePage("page_late", "late", time.Now())
		old.Record(RecordInput{
			PageID: "page_old", Method: "GET", URL: "http://late", Status: 200, StartedAt: time.Now(),
		})
		if pages, entries := old.Stats(); pages != 0 || entries != 0 {
			t.Fatalf("late writes changed detached recorder stats pages=%d entries=%d", pages, entries)
		}
		if len(c.snapshot.Pages) != 1 || len(c.snapshot.Entries) != 1 ||
			c.snapshot.Entries[0].Request.URL != "http://old" {
			t.Fatalf("late writes changed snapshot: %+v", c.snapshot)
		}

		// Pin the download source through the same selection boundary as Download.
		c.mu.Lock()
		rec, snapshot, err := c.selectDownloadLocked()
		c.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
		if rec != nil || snapshot == nil {
			t.Fatalf("stopped download selection rec=%v snapshot=%v", rec, snapshot)
		}
		selected, err := snapshot.marshal()
		if err != nil {
			t.Fatal(err)
		}
		downloaded, err := c.Download()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(downloaded, selected) {
			t.Fatal("Download did not encode the selected stopped snapshot")
		}

		// Start replaces the session and drops the controller's snapshot pointer.
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		if c.snapshot != nil {
			t.Fatal("Start retained the stopped snapshot")
		}
		if st := c.Status(); st.State != StateRecording || st.InFlight != 0 || st.Pages != 0 || st.Entries != 0 {
			t.Fatalf("new session status = %+v", st)
		}

		// The old lease remains pinned to the detached recorder only.
		old.EnsurePage("page_late", "late", time.Now())
		old.Record(RecordInput{
			PageID: "page_old", Method: "GET", URL: "http://late", Status: 200, StartedAt: time.Now(),
		})
		late.Release()
		if st := c.Status(); st.State != StateRecording || st.InFlight != 0 || st.Pages != 0 || st.Entries != 0 {
			t.Fatalf("old lease changed new session: %+v", st)
		}

		// The selected snapshot still encodes the old session after replacement.
		afterRestart, err := snapshot.marshal()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(afterRestart, selected) {
			t.Fatal("selected snapshot changed after restart")
		}
		var doc struct {
			Log struct {
				Pages []struct {
					ID string `json:"id"`
				} `json:"pages"`
				Entries []struct {
					PageRef string `json:"pageref"`
					Request struct {
						URL string `json:"url"`
					} `json:"request"`
				} `json:"entries"`
			} `json:"log"`
		}
		if err := json.Unmarshal(afterRestart, &doc); err != nil {
			t.Fatal(err)
		}
		if len(doc.Log.Pages) != 1 || doc.Log.Pages[0].ID != "page_old" ||
			len(doc.Log.Entries) != 1 || doc.Log.Entries[0].PageRef != "page_old" ||
			doc.Log.Entries[0].Request.URL != "http://old" {
			t.Fatalf("selected snapshot contents = %+v", doc.Log)
		}

		// A fresh session records its own document only.
		fresh := c.Acquire()
		if fresh == nil {
			t.Fatal("fresh acquire nil")
		}
		fresh.Recorder().EnsurePage("page_new", "new", time.Now())
		fresh.Recorder().Record(RecordInput{
			PageID: "page_new", Method: "GET", URL: "http://new", Status: 200, StartedAt: time.Now(),
		})
		if err := c.Stop(); err != nil {
			t.Fatal(err)
		}
		fresh.Release()
		st = c.Status()
		if st.State != StateStopped || st.Pages != 1 || st.Entries != 1 {
			t.Fatalf("fresh stopped status = %+v", st)
		}
		if c.snapshot == nil || len(c.snapshot.Pages) != 1 || c.snapshot.Pages[0].ID != "page_new" ||
			len(c.snapshot.Entries) != 1 || c.snapshot.Entries[0].Request.URL != "http://new" {
			t.Fatalf("fresh snapshot = %+v", c.snapshot)
		}
	})
}

func TestRecorderStats(t *testing.T) {
	r := New("s")
	if p, e := r.Stats(); p != 0 || e != 0 {
		t.Fatalf("empty stats %d %d", p, e)
	}
	r.EnsurePage("page_1", "a", time.Now())
	r.Record(RecordInput{PageID: "page_1", Method: "GET", URL: "http://a", Status: 200, StartedAt: time.Now()})
	r.Record(RecordInput{PageID: "page_1", Method: "GET", URL: "http://b", Status: 200, StartedAt: time.Now()})
	p, e := r.Stats()
	if p != 1 || e != 2 {
		t.Fatalf("stats pages=%d entries=%d", p, e)
	}
	var nilR *Recorder
	if p, e := nilR.Stats(); p != 0 || e != 0 {
		t.Fatalf("nil stats %d %d", p, e)
	}
}
