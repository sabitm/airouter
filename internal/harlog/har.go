// Package harlog records proxied HTTP exchanges as a HAR 1.2 document that
// Chrome DevTools can import. Capture is verbatim: no header or body redaction.
package harlog

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// MaxEntries is the in-memory ring capacity for HAR entries. When full, the
// oldest entry is dropped.
const MaxEntries = 2000

// MaxBody is the per-body capture cap (request postData and response content).
// Bodies larger than this are truncated and annotated via the comment field.
const MaxBody = 1 << 20 // 1 MiB

// Recorder accumulates HAR pages and entries under a mutex. A nil *Recorder is
// treated as disabled by callers; methods on a live recorder are safe for
// concurrent use. Freeze-and-detach makes the recorder immutable and moves its
// document to an untracked snapshot.
type Recorder struct {
	mu      sync.Mutex
	version string
	pages   []harPage
	pageIDs map[string]struct{}
	entries []harEntry
	frozen  atomic.Bool
}

// New returns an empty recorder. creatorVersion is written into log.creator.
func New(creatorVersion string) *Recorder {
	if creatorVersion == "" {
		creatorVersion = "dev"
	}
	return &Recorder{
		version: creatorVersion,
		pageIDs: map[string]struct{}{},
	}
}

// freezeAndDetach permanently rejects new pages and entries and transfers the
// current document to an immutable snapshot. It returns nil for a nil or already
// frozen recorder. Slice ownership moves without a body copy; the recorder
// clears its references so a lease pin cannot retain captured data. An append
// already holding the mutex may finish before cutover, but none may mutate after.
func (r *Recorder) freezeAndDetach() *harLog {
	if r == nil || r.frozen.Load() {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return nil
	}
	r.frozen.Store(true)
	log := newHarLog(r.version, r.pages, r.entries)
	r.pages = nil
	r.entries = nil
	r.pageIDs = nil
	return &log
}

// EnsurePage registers a page with the given id if one is not already present.
// pageID is typically "page_<RequestID>" so ingress and upstream legs share it.
// A frozen recorder rejects late pages.
func (r *Recorder) EnsurePage(pageID, title string, startedAt time.Time) {
	if r == nil || pageID == "" || r.frozen.Load() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return
	}
	if _, ok := r.pageIDs[pageID]; ok {
		return
	}
	if title == "" {
		title = pageID
	}
	r.pageIDs[pageID] = struct{}{}
	r.pages = append(r.pages, harPage{
		StartedDateTime: formatTime(startedAt),
		ID:              pageID,
		Title:           title,
		PageTimings: harPageTimings{
			OnContentLoad: -1,
			OnLoad:        -1,
		},
	})
	if len(r.pages) > MaxEntries {
		old := r.pages[0].ID
		r.pages = r.pages[1:]
		delete(r.pageIDs, old)
	}
}

// RecordInput is the capture payload for one HTTP leg (ingress or upstream).
type RecordInput struct {
	PageID      string
	StartedAt   time.Time
	Duration    time.Duration
	Method      string
	URL         string
	ReqHeaders  http.Header
	ReqBody     []byte
	Status      int
	RespHeaders http.Header
	RespBody    []byte
	// RespMIME, when non-empty, overrides Content-Type for response content.
	RespMIME string
	// ReqBodySize/RespBodySize, when > len of the corresponding body slice,
	// record the original wire length (used when a stream tee already truncated).
	ReqBodySize  int
	RespBodySize int
	// Failure describes a transport or body-read failure. A request that failed
	// before receiving response headers uses status 0, as expected by HAR tools.
	Failure string
}

// Record appends one HAR entry. Bodies over MaxBody are truncated in place and
// annotated. No-op on a nil receiver, empty PageID, or frozen recorder. The
// frozen check is repeated under the mutex because entry construction happens
// outside it and may race with a concurrent freeze-and-detach.
func (r *Recorder) Record(in RecordInput) {
	if r == nil || in.PageID == "" || r.frozen.Load() {
		return
	}
	waitMS := float64(in.Duration) / float64(time.Millisecond)
	if waitMS < 0 {
		waitMS = 0
	}

	reqOrig := len(in.ReqBody)
	if in.ReqBodySize > reqOrig {
		reqOrig = in.ReqBodySize
	}
	respOrig := len(in.RespBody)
	if in.RespBodySize > respOrig {
		respOrig = in.RespBodySize
	}
	reqBody, reqComment := clipBody(in.ReqBody, reqOrig)
	respBody, respComment := clipBody(in.RespBody, respOrig)
	failure := strings.TrimSpace(in.Failure)
	responseComment := respComment
	if failure != "" {
		failure = "request failed: " + failure
		if responseComment == "" {
			responseComment = failure
		} else {
			responseComment += "; " + failure
		}
	}

	reqMIME := headerMIME(in.ReqHeaders)
	if reqMIME == "" {
		reqMIME = "application/json"
	}
	respMIME := in.RespMIME
	if respMIME == "" {
		respMIME = headerMIME(in.RespHeaders)
	}
	if respMIME == "" {
		respMIME = "application/json"
	}

	entry := harEntry{
		StartedDateTime: formatTime(in.StartedAt),
		Time:            waitMS,
		PageRef:         in.PageID,
		Request: harRequest{
			Method:      in.Method,
			URL:         in.URL,
			HTTPVersion: "HTTP/1.1",
			Headers:     headersFrom(in.ReqHeaders),
			QueryString: queryFromURL(in.URL),
			Cookies:     []nameValue{},
			HeadersSize: -1,
			BodySize:    int64(reqOrig),
			Comment:     reqComment,
		},
		Response: harResponse{
			Status:      in.Status,
			StatusText:  http.StatusText(in.Status),
			HTTPVersion: "HTTP/1.1",
			Headers:     headersFrom(in.RespHeaders),
			Cookies:     []nameValue{},
			Content: harContent{
				Size:     int64(respOrig),
				MimeType: respMIME,
				Text:     string(respBody),
				Comment:  respComment,
			},
			RedirectURL: "",
			HeadersSize: -1,
			BodySize:    int64(respOrig),
			Comment:     responseComment,
		},
		Cache:   harCache{},
		Comment: failure,
		Timings: harTimings{
			Blocked: -1,
			DNS:     -1,
			Connect: -1,
			SSL:     -1,
			Send:    0,
			Wait:    waitMS,
			Receive: 0,
		},
	}
	if len(reqBody) > 0 || reqComment != "" {
		entry.Request.PostData = &harPostData{
			MimeType: reqMIME,
			Text:     string(reqBody),
			Comment:  reqComment,
		}
	}

	r.mu.Lock()
	defer r.mu.Unlock()
	if r.frozen.Load() {
		return
	}
	r.entries = append(r.entries, entry)
	if len(r.entries) > MaxEntries {
		r.entries = r.entries[1:]
	}
}

// Stats returns the current page and entry counts under the recorder mutex.
func (r *Recorder) Stats() (pages, entries int) {
	if r == nil {
		return 0, 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.pages), len(r.entries)
}

// snapshotHAR returns a point-in-time document. It copies only the slice
// headers; records are immutable after append, so encoding can proceed after
// the recorder lock is released.
func (r *Recorder) snapshotHAR() *harLog {
	if r == nil {
		log := newHarLog("dev", nil, nil)
		return &log
	}
	r.mu.Lock()
	pages := append([]harPage(nil), r.pages...)
	entries := append([]harEntry(nil), r.entries...)
	version := r.version
	r.mu.Unlock()
	log := newHarLog(version, pages, entries)
	return &log
}

// MarshalHAR returns a pretty-printed HAR 1.2 document.
func (r *Recorder) MarshalHAR() ([]byte, error) {
	return r.snapshotHAR().marshal()
}

// DownloadExport is a pinned HAR document selected for one download. Its pages
// and entries are immutable, so encoding and writes never hold controller or
// recorder locks. A file-mode export keeps its point-in-time slices even while
// capture continues on the recorder.
type DownloadExport struct {
	log *harLog
}

func (e *DownloadExport) marshal() ([]byte, error) {
	return e.log.marshal()
}

// WriteJSON streams compact HAR 1.2 JSON to w. It writes the envelope and
// creator metadata once, then encodes and writes each page and entry separately.
// Encoding scratch is bounded by the largest page or entry. It does not flush;
// the HTTP handler owns response flushing.
func (e *DownloadExport) WriteJSON(ctx context.Context, w io.Writer) error {
	if e == nil || e.log == nil {
		return ErrNotAvailable
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	version, err := json.Marshal(e.log.Version)
	if err != nil {
		return err
	}
	creator, err := json.Marshal(e.log.Creator)
	if err != nil {
		return err
	}
	prefix := make([]byte, 0, len(version)+len(creator)+len(`{"log":{"version":,"creator":,"pages":[`))
	prefix = append(prefix, `{"log":{"version":`...)
	prefix = append(prefix, version...)
	prefix = append(prefix, `,"creator":`...)
	prefix = append(prefix, creator...)
	prefix = append(prefix, `,"pages":[`...)
	if err := writeHARChunk(ctx, w, prefix); err != nil {
		return err
	}
	if err := writeHARArray(ctx, w, e.log.Pages); err != nil {
		return err
	}
	if err := writeHARChunk(ctx, w, []byte(`],"entries":[`)); err != nil {
		return err
	}
	if err := writeHARArray(ctx, w, e.log.Entries); err != nil {
		return err
	}
	if err := writeHARChunk(ctx, w, []byte(`]}}`)); err != nil {
		return err
	}
	return nil
}

func writeHARArray[T any](ctx context.Context, w io.Writer, items []T) error {
	for i := range items {
		if err := ctx.Err(); err != nil {
			return err
		}
		data, err := json.Marshal(items[i])
		if err != nil {
			return err
		}
		if i > 0 {
			if err := writeHARChunk(ctx, w, []byte(",")); err != nil {
				return err
			}
		}
		if err := writeHARChunk(ctx, w, data); err != nil {
			return err
		}
	}
	return nil
}

func writeHARChunk(ctx context.Context, w io.Writer, p []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	n, err := w.Write(p)
	if err != nil {
		return err
	}
	if n != len(p) {
		return io.ErrShortWrite
	}
	return nil
}

// WriteFile writes the current HAR document to path via a temp file + rename.
func (r *Recorder) WriteFile(path string) error {
	data, err := r.MarshalHAR()
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return nil
}

// clipBody returns at most MaxBody bytes of b. orig is the full wire length
// (may exceed len(b) when the caller already truncated).
func clipBody(b []byte, orig int) (clipped []byte, comment string) {
	if orig < len(b) {
		orig = len(b)
	}
	if len(b) > MaxBody {
		b = b[:MaxBody]
	}
	if b == nil {
		if orig > MaxBody {
			return nil, "truncated from " + itoa(orig) + " bytes"
		}
		return nil, ""
	}
	out := make([]byte, len(b))
	copy(out, b)
	if orig > len(out) {
		return out, "truncated from " + itoa(orig) + " bytes"
	}
	return out, ""
}

func headersFrom(h http.Header) []nameValue {
	if len(h) == 0 {
		return []nameValue{}
	}
	out := make([]nameValue, 0, len(h))
	for name, vals := range h {
		for _, v := range vals {
			out = append(out, nameValue{Name: name, Value: v})
		}
	}
	return out
}

func queryFromURL(raw string) []nameValue {
	u, err := url.Parse(raw)
	if err != nil || u.RawQuery == "" {
		return []nameValue{}
	}
	q := u.Query()
	out := make([]nameValue, 0, len(q))
	for k, vs := range q {
		for _, v := range vs {
			out = append(out, nameValue{Name: k, Value: v})
		}
	}
	return out
}

func headerMIME(h http.Header) string {
	if h == nil {
		return ""
	}
	return h.Get("Content-Type")
}

func formatTime(t time.Time) string {
	if t.IsZero() {
		t = time.Now()
	}
	// RFC3339 with millis (HAR 1.2 / Chrome).
	return t.UTC().Format("2006-01-02T15:04:05.000Z07:00")
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}

// HAR 1.2 wire types. Field names match the spec / Chrome DevTools import.

// newHarLog builds the HAR log envelope. It normalizes absent slices to empty
// JSON arrays; all document producers share this shape and indentation.
func newHarLog(version string, pages []harPage, entries []harEntry) harLog {
	if pages == nil {
		pages = []harPage{}
	}
	if entries == nil {
		entries = []harEntry{}
	}
	return harLog{
		Version: "1.2",
		Creator: harCreator{Name: "airouter", Version: version},
		Pages:   pages,
		Entries: entries,
	}
}

func (l harLog) marshal() ([]byte, error) {
	return json.MarshalIndent(harDoc{Log: l}, "", "  ")
}

type harDoc struct {
	Log harLog `json:"log"`
}

// harLog is both the HAR wire log and the immutable snapshot detached from a
// stopped recorder. No code mutates a snapshot after detachment.
type harLog struct {
	Version string     `json:"version"`
	Creator harCreator `json:"creator"`
	Pages   []harPage  `json:"pages"`
	Entries []harEntry `json:"entries"`
}

type harCreator struct {
	Name    string `json:"name"`
	Version string `json:"version"`
}

type harPage struct {
	StartedDateTime string         `json:"startedDateTime"`
	ID              string         `json:"id"`
	Title           string         `json:"title"`
	PageTimings     harPageTimings `json:"pageTimings"`
}

type harPageTimings struct {
	OnContentLoad float64 `json:"onContentLoad"`
	OnLoad        float64 `json:"onLoad"`
}

type harEntry struct {
	StartedDateTime string      `json:"startedDateTime"`
	Time            float64     `json:"time"`
	Request         harRequest  `json:"request"`
	Response        harResponse `json:"response"`
	Cache           harCache    `json:"cache"`
	Timings         harTimings  `json:"timings"`
	PageRef         string      `json:"pageref"`
	Comment         string      `json:"comment,omitempty"`
}

type harRequest struct {
	Method      string       `json:"method"`
	URL         string       `json:"url"`
	HTTPVersion string       `json:"httpVersion"`
	Headers     []nameValue  `json:"headers"`
	QueryString []nameValue  `json:"queryString"`
	Cookies     []nameValue  `json:"cookies"`
	HeadersSize int          `json:"headersSize"`
	BodySize    int64        `json:"bodySize"`
	PostData    *harPostData `json:"postData,omitempty"`
	Comment     string       `json:"comment,omitempty"`
}

type harPostData struct {
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Comment  string `json:"comment,omitempty"`
}

type harResponse struct {
	Status      int         `json:"status"`
	StatusText  string      `json:"statusText"`
	HTTPVersion string      `json:"httpVersion"`
	Headers     []nameValue `json:"headers"`
	Cookies     []nameValue `json:"cookies"`
	Content     harContent  `json:"content"`
	RedirectURL string      `json:"redirectURL"`
	HeadersSize int         `json:"headersSize"`
	BodySize    int64       `json:"bodySize"`
	Comment     string      `json:"comment,omitempty"`
}

type harContent struct {
	Size     int64  `json:"size"`
	MimeType string `json:"mimeType"`
	Text     string `json:"text"`
	Comment  string `json:"comment,omitempty"`
}

type harCache struct{}

type harTimings struct {
	Blocked float64 `json:"blocked"`
	DNS     float64 `json:"dns"`
	Connect float64 `json:"connect"`
	SSL     float64 `json:"ssl"`
	Send    float64 `json:"send"`
	Wait    float64 `json:"wait"`
	Receive float64 `json:"receive"`
}

type nameValue struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}
