package server

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"sync"
	"testing"
	"time"

	"airouter/internal/harlog"
)

func populateServerHAR(rec *harlog.Recorder, entries int) {
	start := time.Now()
	body := bytes.Repeat([]byte("x"), 64<<10)
	for i := 0; i < entries; i++ {
		pageID := "page_" + strconv.Itoa(i)
		rec.EnsurePage(pageID, "POST /v1/messages", start)
		rec.Record(harlog.RecordInput{
			PageID:     pageID,
			StartedAt:  start,
			Duration:   time.Millisecond,
			Method:     "POST",
			URL:        "http://localhost/v1/messages",
			Status:     200,
			ReqHeaders: http.Header{"Content-Type": []string{"application/json"}},
			ReqBody:    body,
			RespBody:   body,
		})
	}
}

func TestDebugHARHeadDoesNotEncodeBody(t *testing.T) {
	ctrl := harlog.NewController(false, "head-v", nil)
	srv := &Server{har: ctrl}
	do := func(method string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		srv.handleHAR(rr, httptest.NewRequest(method, "/debug/har", nil))
		return rr
	}

	if rr := do(http.MethodHead); rr.Code != http.StatusNotFound {
		t.Fatalf("idle HEAD status = %d, want 404", rr.Code)
	}
	if err := ctrl.Start(); err != nil {
		t.Fatal(err)
	}
	if rr := do(http.MethodHead); rr.Code != http.StatusConflict {
		t.Fatalf("recording HEAD status = %d, want 409", rr.Code)
	}
	if err := ctrl.Stop(); err != nil {
		t.Fatal(err)
	}

	head := do(http.MethodHead)
	if head.Code != http.StatusOK {
		t.Fatalf("stopped HEAD status = %d", head.Code)
	}
	if head.Body.Len() != 0 {
		t.Fatalf("HEAD body = %q, want empty", head.Body.String())
	}
	if ct := head.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("HEAD Content-Type = %q", ct)
	}
	if cd := head.Header().Get("Content-Disposition"); cd != `attachment; filename="airouter.har"` {
		t.Errorf("HEAD Content-Disposition = %q", cd)
	}
	if head.Header().Get("Cache-Control") != "no-store" || head.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("HEAD headers = %v", head.Header())
	}

	get := do(http.MethodGet)
	if get.Code != http.StatusOK {
		t.Fatalf("stopped GET status = %d", get.Code)
	}
	if get.Body.Len() == 0 || !json.Valid(get.Body.Bytes()) {
		t.Fatalf("stopped GET body = %q, want JSON", get.Body.String())
	}
}

type gatedResponseWriter struct {
	http.ResponseWriter
	release    <-chan struct{}
	firstWrite chan<- []byte
	once       sync.Once
}

func (w *gatedResponseWriter) Write(p []byte) (int, error) {
	w.once.Do(func() {
		w.firstWrite <- append([]byte(nil), p...)
		<-w.release
	})
	return w.ResponseWriter.Write(p)
}

func (w *gatedResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestDebugHARStreamsFirstBytesBeforeCompletion(t *testing.T) {
	ctrl := harlog.NewController(true, "stream-v", nil)
	populateServerHAR(ctrl.FileRecorder(), 2)
	srv := &Server{har: ctrl}

	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }

	firstWrite := make(chan []byte, 1)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.handleHAR(&gatedResponseWriter{
			ResponseWriter: w,
			release:        release,
			firstWrite:     firstWrite,
		}, r)
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)
	t.Cleanup(unblock)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(ts.URL + "/debug/har")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	if cd := resp.Header.Get("Content-Disposition"); cd != `attachment; filename="airouter.har"` {
		t.Fatalf("Content-Disposition = %q", cd)
	}

	var first []byte
	select {
	case first = <-firstWrite:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not reach the first body write")
	}
	// GET returned after the handler's initial flush while the first body write
	// is still gated. That write must be only the compact JSON prefix.
	wantPrefix := []byte(`{"log":{"version":"1.2","creator":{"name":"airouter","version":"stream-v"},"pages":[`)
	if !bytes.Equal(first, wantPrefix) {
		t.Fatalf("first write = %q, want prefix %q", first, wantPrefix)
	}

	unblock()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if !json.Valid(body) {
		t.Fatalf("streamed body is not valid JSON: %s", body)
	}
	var doc struct {
		Log struct {
			Version string `json:"version"`
			Pages   []any  `json:"pages"`
			Entries []any  `json:"entries"`
		} `json:"log"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		t.Fatal(err)
	}
	if doc.Log.Version != "1.2" || len(doc.Log.Pages) != 2 || len(doc.Log.Entries) != 2 {
		t.Fatalf("streamed document = version %q pages %d entries %d",
			doc.Log.Version, len(doc.Log.Pages), len(doc.Log.Entries))
	}
}

type failingResponseWriter struct {
	http.ResponseWriter
	writes int
	failAt int
	err    error
}

func (w *failingResponseWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes >= w.failAt {
		return 0, w.err
	}
	return w.ResponseWriter.Write(p)
}

func (w *failingResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func TestDebugHARAbortsPartialDownload(t *testing.T) {
	ctrl := harlog.NewController(true, "abort-v", nil)
	populateServerHAR(ctrl.FileRecorder(), 2)
	srv := &Server{har: ctrl}
	injected := errors.New("injected write failure")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		srv.handleHAR(&failingResponseWriter{ResponseWriter: w, failAt: 2, err: injected}, r)
	})
	ts := httptest.NewServer(handler)
	defer ts.Close()

	resp, err := ts.Client().Get(ts.URL + "/debug/har")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want committed 200", resp.StatusCode)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("partial download read without error, body: %s", body)
	}
	if json.Valid(body) {
		t.Fatalf("partial download is valid JSON: %s", body)
	}
	if len(body) > 0 && !bytes.HasPrefix(body, []byte(`{"log":`)) {
		t.Fatalf("partial body = %q, want committed prefix", body)
	}
}

type flushErrorResponseWriter struct {
	http.ResponseWriter
	mu              sync.Mutex
	calls           int
	failAt          int
	flushBeforeFail bool
	err             error
}

func (w *flushErrorResponseWriter) FlushError() error {
	w.mu.Lock()
	w.calls++
	call := w.calls
	w.mu.Unlock()
	if call == w.failAt {
		if w.flushBeforeFail {
			if err := http.NewResponseController(w.ResponseWriter).Flush(); err != nil {
				return err
			}
		}
		return w.err
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush deliberately succeeds without surfacing err. A statusWriter that
// ignored FlushError would therefore let the download finish.
func (w *flushErrorResponseWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func runHARFlushErrorTest(t *testing.T, failAt int, flushBeforeFail bool) []byte {
	t.Helper()
	ctrl := harlog.NewController(true, "flush-error-v", nil)
	populateServerHAR(ctrl.FileRecorder(), 2)
	srv := &Server{har: ctrl}
	injected := errors.New("injected flush failure")
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		inner := &flushErrorResponseWriter{
			ResponseWriter:  w,
			failAt:          failAt,
			flushBeforeFail: flushBeforeFail,
			err:             injected,
		}
		srv.handleHAR(&statusWriter{ResponseWriter: inner, status: http.StatusOK}, r)
	})
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	client := &http.Client{Timeout: 5 * time.Second}
	resp, err := client.Get(ts.URL + "/debug/har")
	if err != nil {
		t.Fatalf("GET: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want committed 200", resp.StatusCode)
	}
	body, readErr := io.ReadAll(resp.Body)
	if readErr == nil {
		t.Fatalf("flush failure read without error, body length %d", len(body))
	}
	return body
}

func TestDebugHARAbortsOnInitialFlushError(t *testing.T) {
	body := runHARFlushErrorTest(t, 1, true)
	if len(body) != 0 {
		t.Fatalf("body after initial flush failure = %q, want none", body)
	}
}

func TestDebugHARAbortsOnFinalFlushError(t *testing.T) {
	body := runHARFlushErrorTest(t, 2, false)
	if len(body) == 0 {
		t.Fatal("final flush failure sent no prior body bytes")
	}
	if !bytes.HasPrefix(body, []byte(`{"log":`)) {
		t.Fatalf("partial body = %q, want committed prefix", body)
	}
}
