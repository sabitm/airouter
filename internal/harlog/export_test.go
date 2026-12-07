package harlog

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"
)

func populateExportTest(t *testing.T, r *Recorder) {
	t.Helper()
	start := time.Date(2024, 6, 1, 12, 0, 0, 0, time.UTC)
	pageIDs := []string{"page_one", "page_two"}
	for i, pageID := range pageIDs {
		r.EnsurePage(pageID, "POST /v1/messages \"quoted\" \\ line\n"+string(rune('a'+i)), start)
	}
	inputs := []RecordInput{
		{
			PageID:    "page_one",
			StartedAt: start,
			Duration:  50 * time.Millisecond,
			Method:    "POST",
			URL:       "http://localhost/v1/messages?q=%22quote%22&slash=%5C",
			ReqHeaders: http.Header{
				"Content-Type": []string{"application/json"},
				"X-Escape":     []string{"quote\" backslash\\ newline\n"},
			},
			ReqBody: []byte("{\"text\":\"quote \\\" slash \\\\ newline\\n cafe\u0301\"}"),
			Status:  200,
			RespHeaders: http.Header{
				"Content-Type": []string{"text/plain; charset=utf-8"},
			},
			RespBody: []byte("response \"quoted\" \\ escaped\nline <tag>&"),
		},
		{
			PageID:    "page_two",
			StartedAt: start.Add(time.Second),
			Duration:  2 * time.Millisecond,
			Method:    "GET",
			URL:       "https://example.test/v1/models?model=a%2Fb",
			ReqHeaders: http.Header{
				"Accept": []string{"application/json"},
			},
			Status:      201,
			RespHeaders: http.Header{"Content-Type": []string{"application/json"}},
			RespBody:    []byte(`{"ok":true}`),
		},
		{
			PageID:    "page_two",
			StartedAt: start.Add(2 * time.Second),
			Duration:  3 * time.Millisecond,
			Method:    "POST",
			URL:       "https://example.test/v1/messages",
			ReqHeaders: http.Header{
				"Content-Type": []string{"application/json"},
			},
			ReqBody:     []byte(`{"model":"x"}`),
			Status:      500,
			RespHeaders: http.Header{"Content-Type": []string{"application/json"}},
			RespBody:    []byte(`{"error":"failed"}`),
			Failure:     "upstream reset",
		},
	}
	for _, in := range inputs {
		r.Record(in)
	}
}

func streamExport(t *testing.T, export *DownloadExport) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := export.WriteJSON(context.Background(), &buf); err != nil {
		t.Fatalf("WriteJSON: %v", err)
	}
	return buf.Bytes()
}

func assertExportEquivalent(t *testing.T, streamed, buffered []byte) {
	t.Helper()
	var got, want any
	if err := json.Unmarshal(streamed, &got); err != nil {
		t.Fatalf("streamed JSON: %v\n%s", err, streamed)
	}
	if err := json.Unmarshal(buffered, &want); err != nil {
		t.Fatalf("buffered JSON: %v", err)
	}
	gotJSON, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	wantJSON, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(gotJSON, wantJSON) {
		t.Fatalf("streamed document differs from buffered document\nstreamed:\n%s\nbuffered:\n%s", gotJSON, wantJSON)
	}
}

func assertExportCompact(t *testing.T, streamed []byte, export *DownloadExport) {
	t.Helper()
	want, err := json.Marshal(harDoc{Log: *export.log})
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(streamed, want) {
		t.Fatalf("streamed compact JSON mismatch\nstreamed:\n%s\nwant:\n%s", streamed, want)
	}
}

func TestDownloadExportMatchesBuffered(t *testing.T) {
	t.Run("file mode point in time", func(t *testing.T) {
		ctrl := NewController(true, "export-v", discardLogger())
		rec := ctrl.FileRecorder()
		populateExportTest(t, rec)

		export, err := ctrl.PrepareDownload()
		if err != nil {
			t.Fatal(err)
		}
		buffered, err := ctrl.Download()
		if err != nil {
			t.Fatal(err)
		}

		// The selected file-mode export must not change when capture continues.
		rec.EnsurePage("page_after", "after", time.Now())
		rec.Record(RecordInput{
			PageID: "page_after", Method: "GET", URL: "http://after", Status: 200, StartedAt: time.Now(),
		})

		streamed := streamExport(t, export)
		assertExportEquivalent(t, streamed, buffered)
		assertExportCompact(t, streamed, export)

		current, err := ctrl.Download()
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Equal(current, buffered) {
			t.Fatal("later capture did not change the live buffered download")
		}
	})

	t.Run("stopped runtime survives restart", func(t *testing.T) {
		ctrl := NewController(false, "export-v", discardLogger())
		if err := ctrl.Start(); err != nil {
			t.Fatal(err)
		}
		lease := ctrl.Acquire()
		if lease == nil {
			t.Fatal("acquire returned nil")
		}
		populateExportTest(t, lease.Recorder())
		lease.Release()
		if err := ctrl.Stop(); err != nil {
			t.Fatal(err)
		}

		export, err := ctrl.PrepareDownload()
		if err != nil {
			t.Fatal(err)
		}
		buffered, err := ctrl.Download()
		if err != nil {
			t.Fatal(err)
		}

		if err := ctrl.Start(); err != nil {
			t.Fatal(err)
		}
		fresh := ctrl.Acquire()
		if fresh == nil {
			t.Fatal("fresh acquire returned nil")
		}
		populateExportTest(t, fresh.Recorder())
		fresh.Release()

		streamed := streamExport(t, export)
		assertExportEquivalent(t, streamed, buffered)
		assertExportCompact(t, streamed, export)
	})
}

func TestDownloadExportEmpty(t *testing.T) {
	ctrl := NewController(true, "empty-v", discardLogger())
	export, err := ctrl.PrepareDownload()
	if err != nil {
		t.Fatal(err)
	}
	streamed := streamExport(t, export)
	const want = `{"log":{"version":"1.2","creator":{"name":"airouter","version":"empty-v"},"pages":[],"entries":[]}}`
	if string(streamed) != want {
		t.Fatalf("empty streamed document = %s, want %s", streamed, want)
	}
	if bytes.Contains(streamed, []byte("null")) {
		t.Fatalf("empty document contains null: %s", streamed)
	}
	buffered, err := ctrl.Download()
	if err != nil {
		t.Fatal(err)
	}
	assertExportEquivalent(t, streamed, buffered)
}

type cancelAfterWriter struct {
	writes int
	after  int
	cancel context.CancelFunc
}

func (w *cancelAfterWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.after {
		w.cancel()
	}
	return len(p), nil
}

type failAfterWriter struct {
	writes int
	after  int
	err    error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes == w.after {
		return 0, w.err
	}
	return len(p), nil
}

func TestDownloadExportStopsOnCancelAndWriteError(t *testing.T) {
	ctrl := NewController(true, "stop-v", discardLogger())
	populateExportTest(t, ctrl.FileRecorder())
	export, err := ctrl.PrepareDownload()
	if err != nil {
		t.Fatal(err)
	}
	records := len(export.log.Pages) + len(export.log.Entries)
	if records < 3 {
		t.Fatalf("test document has only %d records", records)
	}

	t.Run("already canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		w := &cancelAfterWriter{after: 1, cancel: cancel}
		if err := export.WriteJSON(ctx, w); !errors.Is(err, context.Canceled) {
			t.Fatalf("WriteJSON err = %v, want context.Canceled", err)
		}
		if w.writes != 0 {
			t.Fatalf("writes = %d, want 0", w.writes)
		}
	})

	t.Run("cancel between records", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		w := &cancelAfterWriter{after: 2, cancel: cancel}
		if err := export.WriteJSON(ctx, w); !errors.Is(err, context.Canceled) {
			t.Fatalf("WriteJSON err = %v, want context.Canceled", err)
		}
		if w.writes >= records || w.writes > 2 {
			t.Fatalf("writes = %d after cancellation, want early stop", w.writes)
		}
	})

	t.Run("writer error", func(t *testing.T) {
		injected := errors.New("injected write failure")
		w := &failAfterWriter{after: 3, err: injected}
		err := export.WriteJSON(context.Background(), w)
		if !errors.Is(err, injected) {
			t.Fatalf("WriteJSON err = %v, want injected failure", err)
		}
		if w.writes != 3 {
			t.Fatalf("writes = %d, want 3", w.writes)
		}
	})
}

func TestDownloadExportEscapesLikeEncodingJSON(t *testing.T) {
	ctrl := NewController(true, "escape-v", discardLogger())
	populateExportTest(t, ctrl.FileRecorder())
	export, err := ctrl.PrepareDownload()
	if err != nil {
		t.Fatal(err)
	}
	streamed := streamExport(t, export)
	for _, fragment := range []string{
		`\"quoted\"`,
		`backslash\\`,
		`newline\n`,
		`cafe`,
		`\u003ctag\u003e`,
	} {
		if !bytes.Contains(streamed, []byte(fragment)) {
			t.Errorf("streamed JSON missing escaped fragment %q", fragment)
		}
	}
	if strings.Contains(string(streamed), "\n\t") {
		t.Fatal("streamed document is not compact")
	}
}
