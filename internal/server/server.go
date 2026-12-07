package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"airouter/internal/harlog"
	"airouter/internal/kirocatalog"
	"airouter/internal/oauth"
	"airouter/internal/observability"
	"airouter/internal/proxy"
	"airouter/internal/store"
	"airouter/internal/web"
)

// requestIDHeader is returned on every response and exposed via CORS so browser
// clients can correlate with terminal logs / HAR pages.
const requestIDHeader = "X-Airouter-Request-ID"

type Server struct {
	mux    *http.ServeMux
	logger *slog.Logger
	// har owns process-wide capture: file mode (always on) or runtime Start/Stop.
	har *harlog.Controller
}

// New builds the HTTP mux. logger may be nil (falls back to slog.Default).
// harFile, when non-empty, enables always-on file-mode HAR capture (creator
// version is creatorVersion). Empty enables runtime dashboard-controlled capture
// when the dashboard is mounted.
// disableDashboard skips constructing and mounting the web handler; proxy
// routes and GET /debug/har remain mounted either way.
func New(s *store.Store, logger *slog.Logger, harFile, creatorVersion string, disableDashboard bool) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	har := harlog.NewController(harFile != "", creatorVersion, logger.With("component", "har"))
	mux := http.NewServeMux()
	httpLog := logger.With("component", "http")
	// One process-wide oauth.Service so proxy requests and dashboard probes
	// coalesce token-endpoint refreshes instead of racing a rotating refresh token.
	oauthSvc := oauth.New(s)
	catalog := kirocatalog.New(nil)
	if !disableDashboard {
		web.NewHandlerWithDeps(s, logger.With("component", "web"), har, oauthSvc, catalog).Mount(mux)
	}
	proxy.NewWithDeps(s, logger.With("component", "proxy"), oauthSvc, catalog).Mount(mux)
	srv := &Server{mux: mux, logger: httpLog, har: har}
	mux.HandleFunc("GET /debug/har", srv.handleHAR)
	return srv
}

// HAR returns the file-mode recorder for shutdown flush, or nil in runtime mode
// (runtime sessions are never written to disk on shutdown).
func (s *Server) HAR() *harlog.Recorder {
	if s == nil || s.har == nil {
		return nil
	}
	return s.har.FileRecorder()
}

// HARController returns the process-wide capture controller.
func (s *Server) HARController() *harlog.Controller {
	if s == nil {
		return nil
	}
	return s.har
}

func (s *Server) Handler() http.Handler {
	h := cors(s.mux)
	// Always attach TraceInfo + request id (and optionally HAR + debug/trace
	// logging). TraceInfo must be present on every request so prepare/header
	// seams can round-trip session ids even when body tracing is off.
	return requestMiddleware(s.logger, s.har, h)
}

func (s *Server) handleHAR(w http.ResponseWriter, r *http.Request) {
	if s.har == nil {
		http.NotFound(w, r)
		return
	}
	export, err := s.har.PrepareDownload()
	if err != nil {
		switch {
		case errors.Is(err, harlog.ErrNotAvailable):
			http.NotFound(w, r)
		case errors.Is(err, harlog.ErrNotReady):
			http.Error(w, "HAR download unavailable while recording is active or stopping", http.StatusConflict)
		default:
			http.Error(w, "HAR download failed", http.StatusInternalServerError)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Disposition", `attachment; filename="airouter.har"`)
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	controller := http.NewResponseController(w)
	// Flush headers before encoding so the client can observe an in-progress
	// download. The exporter does not flush; net/http batches records until the
	// final flush.
	if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.abortHARDownload(r, err)
	}
	if err := export.WriteJSON(r.Context(), w); err != nil {
		s.abortHARDownload(r, err)
	}
	if err := controller.Flush(); err != nil && !errors.Is(err, http.ErrNotSupported) {
		s.abortHARDownload(r, err)
	}
}

// abortHARDownload logs a post-commit HAR export failure and aborts the HTTP
// stream so a partial document cannot look complete. It never logs capture
// data, and the response headers are already committed.
func (s *Server) abortHARDownload(r *http.Request, err error) {
	if s.logger != nil {
		if r.Context().Err() != nil {
			s.logger.Debug("har_download_canceled", "event", "har_download_canceled")
		} else {
			s.logger.Warn("har_download_aborted", "event", "har_download_aborted", "error", err)
		}
	}
	panic(http.ErrAbortHandler)
}

// cors handles browser cross-origin requests. The proxy mounts routes with
// method-specific patterns (POST /messages, ...), so an OPTIONS preflight finds
// the path but no method handler and gets an auto 405 from the mux before any
// handler runs; this middleware answers the preflight itself and adds the
// response headers the browser requires.
//
// It only engages when an Origin header is present, leaving server-to-server
// traffic untouched, and only for proxy ingress paths (isProxyPath). The Origin
// is reflected rather than set to "*" so the headers stay valid if a caller ever
// uses credentialed requests. Reflection is safe on the proxy surface because it
// requires an access key. The dashboard and /debug/har are unauthenticated, so
// they must not receive any CORS header: reflecting an arbitrary origin there
// would disable the browser's same-origin read protection and let any webpage
// the operator visits read the plaintext config export and captured HAR data.
func cors(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Non-proxy surfaces are same-origin HTMX apps with no auth; skip CORS so
		// the browser blocks cross-origin reads instead of being handed them.
		if !isProxyPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		origin := r.Header.Get("Origin")
		if origin == "" {
			next.ServeHTTP(w, r)
			return
		}
		h := w.Header()
		h.Set("Access-Control-Allow-Origin", origin)
		h.Add("Vary", "Origin")
		// Expose the correlation header so browser JS can read it.
		exposeRequestID(h)

		// A real preflight carries Access-Control-Request-Method; a bare OPTIONS
		// without it is not a preflight and falls through to the mux.
		if r.Method == http.MethodOptions && r.Header.Get("Access-Control-Request-Method") != "" {
			h.Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			reqHeaders := r.Header.Get("Access-Control-Request-Headers")
			if reqHeaders == "" {
				reqHeaders = "Authorization, Content-Type"
			}
			h.Set("Access-Control-Allow-Headers", reqHeaders)
			h.Set("Access-Control-Max-Age", "86400")
			w.WriteHeader(http.StatusNoContent)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// exposeRequestID merges X-Airouter-Request-ID into Access-Control-Expose-Headers
// without clobbering any value already present.
func exposeRequestID(h http.Header) {
	const expose = "Access-Control-Expose-Headers"
	cur := h.Get(expose)
	if cur == "" {
		h.Set(expose, requestIDHeader)
		return
	}
	for _, p := range strings.Split(cur, ",") {
		if strings.EqualFold(strings.TrimSpace(p), requestIDHeader) {
			return
		}
	}
	h.Set(expose, cur+", "+requestIDHeader)
}

// requestMiddleware attaches TraceInfo and a request id to every request,
// optionally records the ingress HAR leg, and emits access/trace logs gated by
// the logger level. HAR capture is independent of log level.
//
// For provider-facing paths the middleware acquires a recording lease once at
// ingress and pins that recorder on TraceInfo so upstream legs use the same
// session even if Stop runs mid-request. Release runs after the ingress entry
// is written (or immediately when no capture).
func requestMiddleware(logger *slog.Logger, har *harlog.Controller, next http.Handler) http.Handler {
	if logger == nil {
		logger = slog.Default()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		reqID := newRequestID()

		// Body observation only for provider-facing ingress paths; dashboard asset
		// and HTMX-fragment exchanges would only clutter the log / HAR.
		proxyPath := isProxyPath(r.URL.Path)
		traceOn := proxyPath && logger.Enabled(r.Context(), observability.LevelTrace)

		var lease *harlog.Lease
		var pinned *harlog.Recorder
		if proxyPath && har != nil {
			lease = har.Acquire()
			if lease != nil {
				pinned = lease.Recorder()
			}
		}
		// Release exactly once after ingress HAR recording (or immediately when
		// the path never acquired).
		if lease != nil {
			defer func() { lease.Release() }()
		}

		// HAR retains bodies up to harlog.MaxBody. TRACE-only counts bytes the
		// handler actually reads without retaining them (Capture(0)).
		var reqCap *observability.Capture
		switch {
		case pinned != nil:
			reqCap = observability.NewCapture(harlog.MaxBody)
		case traceOn:
			reqCap = observability.NewCapture(0)
		}
		if reqCap != nil && r.Body != nil {
			r.Body = &teeReadCloser{rc: r.Body, cap: reqCap}
		}

		// TraceInfo carries per-request cross-stage state. RequestID is always
		// populated so terminal logs, HAR pages, and the response header share it.
		// HAR is the request-pinned recorder (nil when not capturing).
		tinfo := &proxy.TraceInfo{RequestID: reqID, HAR: pinned}
		ctx := proxy.WithTraceInfo(r.Context(), tinfo)
		ctx = observability.WithRequestID(ctx, reqID)
		r = r.WithContext(ctx)

		if pinned != nil {
			pageID := "page_" + reqID
			title := r.Method + " " + r.URL.RequestURI()
			// Register before forwarding so the page reflects ingress start/title;
			// upstream recording may otherwise win EnsurePage's first-call rule.
			pinned.EnsurePage(pageID, title, start)
		}

		// Set the correlation header before the handler runs so even early
		// rejections carry it.
		w.Header().Set(requestIDHeader, reqID)

		var respCap *observability.Capture
		if pinned != nil {
			respCap = observability.NewCapture(harlog.MaxBody)
		}
		sw := &statusWriter{ResponseWriter: w, status: http.StatusOK, capture: respCap}
		next.ServeHTTP(sw, r)

		log := observability.Logger(r.Context(), logger)
		dur := time.Since(start)
		if log.Enabled(r.Context(), slog.LevelDebug) {
			log.Debug("request_completed",
				"event", "request_completed",
				"method", r.Method,
				"path", r.URL.Path,
				"status", sw.status,
				"duration_ms", dur.Milliseconds(),
			)
		}
		if traceOn {
			emitIngressExchange(r.Context(), log, r, tinfo, reqCap, sw, dur)
		}
		if pinned != nil {
			pageID := "page_" + reqID
			var reqBody []byte
			var reqSize int
			if reqCap != nil {
				reqBody = reqCap.Bytes()
				reqSize = int(reqCap.Total())
			}
			var respBody []byte
			var respSize int
			if respCap != nil {
				respBody = respCap.Bytes()
				respSize = int(respCap.Total())
			}
			pinned.Record(harlog.RecordInput{
				PageID:       pageID,
				StartedAt:    start,
				Duration:     dur,
				Method:       r.Method,
				URL:          absoluteRequestURL(r),
				ReqHeaders:   r.Header.Clone(),
				ReqBody:      reqBody,
				ReqBodySize:  reqSize,
				Status:       sw.status,
				RespHeaders:  sw.Header().Clone(),
				RespBody:     respBody,
				RespBodySize: respSize,
			})
		}
	})
}

// emitIngressExchange writes a metadata-only ingress_exchange TRACE event.
// Request byte counts come from the tee Capture (bytes the handler consumed);
// response byte counts use statusWriter.bytesWritten (no response body retention
// for TRACE alone).
func emitIngressExchange(ctx context.Context, log *slog.Logger, r *http.Request, tinfo *proxy.TraceInfo, reqCap *observability.Capture, sw *statusWriter, dur time.Duration) {
	var reqBytes int64
	if reqCap != nil {
		reqBytes = reqCap.Total()
	}
	attrs := []any{
		"event", "ingress_exchange",
		"method", r.Method,
		"path", r.URL.Path,
		"status", sw.status,
		"duration_ms", dur.Milliseconds(),
		"request_content_type", r.Header.Get("Content-Type"),
		"request_bytes", reqBytes,
		"response_content_type", sw.Header().Get("Content-Type"),
		"response_bytes", sw.bytesWritten,
	}
	if tinfo != nil && tinfo.UpstreamURL != "" {
		attrs = append(attrs, "upstream_url", tinfo.UpstreamURL)
	}
	log.Log(ctx, observability.LevelTrace, "ingress_exchange", attrs...)
}

// absoluteRequestURL builds an absolute URL for the ingress HAR entry.
func absoluteRequestURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	if v := r.Header.Get("X-Forwarded-Proto"); v != "" {
		scheme = v
	}
	host := r.Host
	if host == "" {
		host = "localhost"
	}
	return scheme + "://" + host + r.URL.RequestURI()
}

// newRequestID returns a short random hex id used as TraceInfo.RequestID /
// HAR page suffix / X-Airouter-Request-ID.
func newRequestID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// isProxyPath reports whether a path is a provider-facing ingress endpoint, the
// only traffic worth tracing. It mirrors the routes mounted in proxy.Mount; a
// new ingress route must be added here to be traced.
func isProxyPath(p string) bool {
	switch strings.TrimPrefix(p, "/v1") {
	case "/messages", "/chat/completions", "/responses", "/models", "/images/generations", "/images/edits":
		return true
	}
	return false
}

// teeReadCloser observes bytes as the handler reads them without reading ahead.
// This keeps MaxBytesReader and partial-body rejects honest for logging/HAR.
type teeReadCloser struct {
	rc  io.ReadCloser
	cap *observability.Capture
}

func (t *teeReadCloser) Read(p []byte) (int, error) {
	n, err := t.rc.Read(p)
	if n > 0 && t.cap != nil {
		_, _ = t.cap.Write(p[:n])
	}
	return n, err
}

func (t *teeReadCloser) Close() error { return t.rc.Close() }

type statusWriter struct {
	http.ResponseWriter
	status       int
	wroteHeader  bool
	capture      *observability.Capture
	bytesWritten int64
}

func (w *statusWriter) WriteHeader(code int) {
	if w.wroteHeader {
		return
	}
	w.wroteHeader = true
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusWriter) Write(b []byte) (int, error) {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	n, err := w.ResponseWriter.Write(b)
	// Count and capture only bytes actually accepted by the underlying writer.
	if n > 0 {
		w.bytesWritten += int64(n)
		if w.capture != nil {
			_, _ = w.capture.Write(b[:n])
		}
	}
	return n, err
}

// FlushError reports flush failures from the underlying writer. The
// ResponseController checks this method before the legacy Flusher interface, so
// handlers can abort a committed response when the transport has failed.
func (w *statusWriter) FlushError() error {
	if !w.wroteHeader {
		w.WriteHeader(http.StatusOK)
	}
	return http.NewResponseController(w.ResponseWriter).Flush()
}

// Flush keeps the legacy http.Flusher contract used by SSE handlers. It
// discards the error because http.Flusher cannot return one.
func (w *statusWriter) Flush() {
	_ = w.FlushError()
}
