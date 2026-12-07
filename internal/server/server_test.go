package server

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"airouter/internal/crypto"
	"airouter/internal/domain"
	"airouter/internal/harlog"
	"airouter/internal/observability"
	"airouter/internal/proxy"
	"airouter/internal/store"
)

// noopHandler returns 200 OK without touching CORS headers, so tests can
// assert what cors() added before delegating.
func noopHandler(status int) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
	})
}

func TestCORS_NoOriginPassthrough(t *testing.T) {
	h := cors(noopHandler(http.StatusOK))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/chat/completions", nil)
	h.ServeHTTP(rec, req)

	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
		t.Errorf("ACAO = %q, want none for server-to-server request", got)
	}
	if got := rec.Header().Values("Vary"); len(got) != 0 {
		t.Errorf("Vary = %v, want none", got)
	}
	if rec.Code != http.StatusOK {
		t.Errorf("status = %d, want 200 (delegated to next)", rec.Code)
	}
}

func TestCORS_Preflight(t *testing.T) {
	cases := []struct {
		name     string
		acrh     string
		wantACRH string
		wantACRM string
	}{
		{"default headers", "", "Authorization, Content-Type", "GET, POST, OPTIONS"},
		{"echoed headers", "X-Custom, Authorization", "X-Custom, Authorization", "GET, POST, OPTIONS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := cors(noopHandler(http.StatusOK))
			rec := httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodOptions, "/v1/messages", nil)
			req.Header.Set("Origin", "https://app.example.com")
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			if tc.acrh != "" {
				req.Header.Set("Access-Control-Request-Headers", tc.acrh)
			}
			h.ServeHTTP(rec, req)

			if rec.Code != http.StatusNoContent {
				t.Fatalf("status = %d, want 204 (preflight short-circuit)", rec.Code)
			}
			wantOrigin := "https://app.example.com"
			if got := rec.Header().Get("Access-Control-Allow-Origin"); got != wantOrigin {
				t.Errorf("ACAO = %q, want %q", got, wantOrigin)
			}
			if got := rec.Header().Get("Access-Control-Allow-Methods"); got != tc.wantACRM {
				t.Errorf("ACA-Methods = %q, want %q", got, tc.wantACRM)
			}
			if got := rec.Header().Get("Access-Control-Allow-Headers"); got != tc.wantACRH {
				t.Errorf("ACA-Headers = %q, want %q", got, tc.wantACRH)
			}
			if got := rec.Header().Get("Access-Control-Max-Age"); got != "86400" {
				t.Errorf("ACA-Max-Age = %q, want 86400", got)
			}
			if !containsHeader(rec.Header().Values("Vary"), "Origin") {
				t.Errorf("Vary = %v, want to contain Origin", rec.Header().Values("Vary"))
			}
			if got := rec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, requestIDHeader) {
				t.Errorf("ACEH = %q, want to contain %s", got, requestIDHeader)
			}
			if rec.Body.Len() != 0 {
				t.Errorf("preflight body = %q, want empty", rec.Body.String())
			}
		})
	}
}

func TestCORS_NonPreflightWithOrigin(t *testing.T) {
	h := cors(noopHandler(http.StatusOK))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (delegated to next)", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("ACAO = %q, want reflected origin", got)
	}
	if !containsHeader(rec.Header().Values("Vary"), "Origin") {
		t.Errorf("Vary = %v, want to contain Origin", rec.Header().Values("Vary"))
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "" {
		t.Errorf("ACA-Methods = %q, want none on non-preflight", got)
	}
	if got := rec.Header().Get("Access-Control-Expose-Headers"); !strings.Contains(got, requestIDHeader) {
		t.Errorf("ACEH = %q, want to contain %s", got, requestIDHeader)
	}
}

func TestCORS_BareOptionsWithoutACRMFallsThrough(t *testing.T) {
	h := cors(noopHandler(http.StatusTeapot))
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodOptions, "/v1/chat/completions", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusTeapot {
		t.Fatalf("status = %d, want 418 (bare OPTIONS delegates, not preflight)", rec.Code)
	}
	if got := rec.Header().Get("Access-Control-Allow-Methods"); got != "" {
		t.Errorf("ACA-Methods = %q, want none (not a preflight)", got)
	}
	if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Errorf("ACAO = %q, want reflected origin", got)
	}
}

// The dashboard and /debug/har are unauthenticated, so cors must emit no CORS
// header for them even when an Origin is present; reflecting there would let any
// webpage the operator visits read the plaintext config export and HAR data.
func TestCORS_ScopedToProxyPaths(t *testing.T) {
	const evil = "https://evil.example"

	t.Run("dashboard export gets no CORS headers", func(t *testing.T) {
		h := cors(noopHandler(http.StatusOK))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/dashboard/export", nil)
		req.Header.Set("Origin", evil)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (delegated)", rec.Code)
		}
		assertNoCORS(t, rec)
	})

	t.Run("debug har gets no CORS headers", func(t *testing.T) {
		h := cors(noopHandler(http.StatusOK))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/debug/har", nil)
		req.Header.Set("Origin", evil)
		h.ServeHTTP(rec, req)
		assertNoCORS(t, rec)
	})

	t.Run("proxy chat completions still reflects origin", func(t *testing.T) {
		h := cors(noopHandler(http.StatusOK))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		req.Header.Set("Origin", evil)
		h.ServeHTTP(rec, req)
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != evil {
			t.Errorf("ACAO = %q, want reflected %q", got, evil)
		}
		if !containsHeader(rec.Header().Values("Vary"), "Origin") {
			t.Errorf("Vary = %v, want to contain Origin", rec.Header().Values("Vary"))
		}
	})

	t.Run("preflight on proxy path still 204 with headers", func(t *testing.T) {
		h := cors(noopHandler(http.StatusOK))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/v1/messages", nil)
		req.Header.Set("Origin", evil)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent {
			t.Fatalf("status = %d, want 204 (preflight short-circuit)", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != evil {
			t.Errorf("ACAO = %q, want %q", got, evil)
		}
		if got := rec.Header().Get("Access-Control-Allow-Methods"); got == "" {
			t.Error("missing ACA-Methods on proxy preflight")
		}
	})

	t.Run("preflight on dashboard path delegates without CORS headers", func(t *testing.T) {
		h := cors(noopHandler(http.StatusOK))
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodOptions, "/dashboard/providers", nil)
		req.Header.Set("Origin", evil)
		req.Header.Set("Access-Control-Request-Method", http.MethodPost)
		h.ServeHTTP(rec, req)
		// 200 (delegated), not 204: the middleware must not answer it as a preflight.
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, want 200 (delegated, not answered as preflight)", rec.Code)
		}
		assertNoCORS(t, rec)
	})
}

// End-to-end through the full handler: the unauthenticated dashboard/debug
// surfaces must not emit CORS headers even with a cross-origin Origin.
func TestCORS_NotEmittedOnDashboardEndToEnd(t *testing.T) {
	srv := New(newTestStore(t), observability.NewLogger(0, io.Discard), "", "test", false)
	h := srv.Handler()
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/dashboard/export"},
		{http.MethodPost, "/dashboard/export/custom"},
		{http.MethodGet, "/dashboard/providers"},
		{http.MethodGet, "/debug/har"},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rr := httptest.NewRecorder()
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Origin", "https://evil.example")
			h.ServeHTTP(rr, req)
			assertNoCORS(t, rr)
		})
	}
}

// assertNoCORS fails if any CORS header (or an Origin Vary entry) is present.
func assertNoCORS(t *testing.T, rec *httptest.ResponseRecorder) {
	t.Helper()
	for _, k := range []string{
		"Access-Control-Allow-Origin",
		"Access-Control-Allow-Methods",
		"Access-Control-Allow-Headers",
		"Access-Control-Expose-Headers",
	} {
		if got := rec.Header().Get(k); got != "" {
			t.Errorf("%s = %q, want none", k, got)
		}
	}
	if containsHeader(rec.Header().Values("Vary"), "Origin") {
		t.Errorf("Vary = %v, want no Origin", rec.Header().Values("Vary"))
	}
}

func containsHeader(vals []string, want string) bool {
	for _, v := range vals {
		if v == want {
			return true
		}
	}
	return false
}

func TestIsProxyPath(t *testing.T) {
	cases := []struct {
		path string
		want bool
	}{
		{"/v1/messages", true},
		{"/v1/chat/completions", true},
		{"/v1/responses", true},
		{"/v1/models", true},
		{"/v1/images/generations", true},
		{"/messages", true},
		{"/chat/completions", true},
		{"/responses", true},
		{"/models", true},
		{"/images/generations", true},
		{"/v1/images/edits", true},
		{"/images/edits", true},
		{"/dashboard/providers", false},
		{"/dashboard", false},
		{"/v1/unknown", false},
		{"/dashboard/logs/clear", false},
		{"/static/dashboard.js", false},
		{"/", false},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			if got := isProxyPath(tc.path); got != tc.want {
				t.Errorf("isProxyPath(%q) = %v, want %v", tc.path, got, tc.want)
			}
		})
	}
}

func TestImagesCORSAndPinnedHAR(t *testing.T) {
	for _, path := range []string{"/v1/images/generations", "/images/generations"} {
		t.Run(path, func(t *testing.T) {
			ctrl := harlog.NewController(false, "images", nil)
			if err := ctrl.Start(); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			logger := observability.NewLogger(2, &logs)
			st := newTestStore(t)
			var requestID string
			// A signature-valid large fixture exercises capture limits without decoding pixels.
			pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("image-payload"), harlog.MaxBody/8)...)
			png := base64.StdEncoding.EncodeToString(pngBytes)
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/images/generations" || r.Header.Get("Authorization") != "Bearer provider-image-secret" {
					t.Errorf("upstream request=%s %v", r.URL, r.Header)
				}
				_, _ = io.ReadAll(r.Body)
				if err := ctrl.Stop(); err != nil {
					t.Error(err)
				}
				if state := ctrl.Status(); state.State != harlog.StateStopping || state.InFlight != 1 {
					t.Errorf("request lease was not pinned: %+v", state)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"created": 123, "data": []any{map[string]any{"b64_json": png}}})
			}))
			t.Cleanup(up.Close)
			provider := &domain.Provider{Name: "codex-image", BaseURL: up.URL, APIKey: "provider-image-secret", Protocol: domain.ProtocolOpenAICodex}
			if err := st.CreateProvider(t.Context(), provider); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "image-combo", Targets: []domain.ComboTarget{{ProviderID: provider.ID, UpstreamModel: "gpt-image-2.6-flare", Enabled: true}}}); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			proxy.New(st, logger).Mount(mux)
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestID = observability.RequestID(r.Context())
				mux.ServeHTTP(w, r)
			})
			h := requestMiddleware(logger, ctrl, cors(inner))
			preflight := httptest.NewRequest(http.MethodOptions, path, nil)
			preflight.Header.Set("Origin", "https://image-client.example")
			preflight.Header.Set("Access-Control-Request-Method", "POST")
			pre := httptest.NewRecorder()
			// Avoid adding a second capture page for preflight in this pinned request test.
			cors(inner).ServeHTTP(pre, preflight)
			if pre.Code != 204 || pre.Header().Get("Access-Control-Allow-Origin") != "https://image-client.example" {
				t.Fatalf("image preflight=%d %v", pre.Code, pre.Header())
			}
			const prompt = "private-image-prompt-sentinel"
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"image-combo","prompt":"`+prompt+`"}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", "https://image-client.example")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || requestID == "" || w.Header().Get(requestIDHeader) != requestID ||
				w.Header().Get("Access-Control-Allow-Origin") != "https://image-client.example" {
				t.Fatalf("image response=%d %v", w.Code, w.Header())
			}
			if state := ctrl.Status(); state.State != harlog.StateStopped || state.Entries != 2 || state.Pages != 1 {
				t.Fatalf("HAR state=%+v", state)
			}
			data, err := ctrl.Download()
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Log struct {
					Entries []struct {
						PageRef  string `json:"pageref"`
						Response struct {
							Content struct {
								Text string `json:"text"`
								Size int    `json:"size"`
							} `json:"content"`
						} `json:"response"`
					} `json:"entries"`
				} `json:"log"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			for _, entry := range doc.Log.Entries {
				if entry.PageRef != "page_"+requestID || len(entry.Response.Content.Text) != harlog.MaxBody || entry.Response.Content.Size <= harlog.MaxBody {
					t.Fatalf("HAR page/capture mismatch: page=%s bytes=%d size=%d", entry.PageRef, len(entry.Response.Content.Text), entry.Response.Content.Size)
				}
			}
			if !strings.Contains(logs.String(), "request_id="+requestID) || !strings.Contains(logs.String(), "event=ingress_exchange") {
				t.Fatalf("missing correlated trace metadata: %s", logs.String())
			}
			for _, sentinel := range []string{prompt, "provider-image-secret", png[:100]} {
				if strings.Contains(logs.String(), sentinel) {
					t.Fatal("image/auth payload leaked into terminal logs")
				}
			}
		})
	}
}

func TestImageEditsCORSAndPinnedHAR(t *testing.T) {
	for _, path := range []string{"/v1/images/edits", "/images/edits"} {
		t.Run(path, func(t *testing.T) {
			ctrl := harlog.NewController(false, "image-edits", nil)
			if err := ctrl.Start(); err != nil {
				t.Fatal(err)
			}
			var logs bytes.Buffer
			logger := observability.NewLogger(2, &logs)
			st := newTestStore(t)
			var requestID string
			pngBytes := append([]byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}, bytes.Repeat([]byte("image-payload"), harlog.MaxBody/8)...)
			png := base64.StdEncoding.EncodeToString(pngBytes)
			ref := "data:image/png;base64,iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+a7X8AAAAASUVORK5CYII="
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				raw, _ := io.ReadAll(r.Body)
				if r.URL.Path != "/images/edits" || r.Header.Get("Authorization") != "Bearer provider-image-secret" ||
					!bytes.Contains(raw, []byte(ref)) || bytes.Contains(raw, []byte("output_format")) || bytes.Contains(raw, []byte("private-user")) {
					t.Errorf("upstream request=%s body=%s", r.URL, raw)
				}
				if err := ctrl.Stop(); err != nil {
					t.Error(err)
				}
				if state := ctrl.Status(); state.State != harlog.StateStopping || state.InFlight != 1 {
					t.Errorf("request lease was not pinned: %+v", state)
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"created": 123, "data": []any{map[string]any{"b64_json": png}}})
			}))
			t.Cleanup(up.Close)
			provider := &domain.Provider{Name: "codex-image", BaseURL: up.URL, APIKey: "provider-image-secret", Protocol: domain.ProtocolOpenAICodex}
			if err := st.CreateProvider(t.Context(), provider); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "image-combo", Targets: []domain.ComboTarget{{ProviderID: provider.ID, UpstreamModel: "gpt-image-2.6-flare", Enabled: true}}}); err != nil {
				t.Fatal(err)
			}
			mux := http.NewServeMux()
			proxy.New(st, logger).Mount(mux)
			inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requestID = observability.RequestID(r.Context())
				mux.ServeHTTP(w, r)
			})
			h := requestMiddleware(logger, ctrl, cors(inner))
			preflight := httptest.NewRequest(http.MethodOptions, path, nil)
			preflight.Header.Set("Origin", "https://image-client.example")
			preflight.Header.Set("Access-Control-Request-Method", "POST")
			pre := httptest.NewRecorder()
			cors(inner).ServeHTTP(pre, preflight)
			if pre.Code != 204 || pre.Header().Get("Access-Control-Allow-Origin") != "https://image-client.example" {
				t.Fatalf("edit preflight=%d %v", pre.Code, pre.Header())
			}
			const prompt = "private-image-prompt-sentinel"
			r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"model":"image-combo","prompt":"`+prompt+`","user":"private-user","images":[{"image_url":"`+ref+`"}]}`))
			r.Header.Set("Content-Type", "application/json")
			r.Header.Set("Origin", "https://image-client.example")
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != 200 || requestID == "" || w.Header().Get(requestIDHeader) != requestID ||
				w.Header().Get("Access-Control-Allow-Origin") != "https://image-client.example" {
				t.Fatalf("edit response=%d %s %v", w.Code, w.Body.String(), w.Header())
			}
			if state := ctrl.Status(); state.State != harlog.StateStopped || state.Entries != 2 || state.Pages != 1 {
				t.Fatalf("HAR state=%+v", state)
			}
			data, err := ctrl.Download()
			if err != nil {
				t.Fatal(err)
			}
			var doc struct {
				Log struct {
					Entries []struct {
						PageRef  string `json:"pageref"`
						Response struct {
							Content struct {
								Text string `json:"text"`
								Size int    `json:"size"`
							} `json:"content"`
						} `json:"response"`
					} `json:"entries"`
				} `json:"log"`
			}
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			for _, entry := range doc.Log.Entries {
				if entry.PageRef != "page_"+requestID || len(entry.Response.Content.Text) != harlog.MaxBody || entry.Response.Content.Size <= harlog.MaxBody {
					t.Fatalf("HAR page/capture mismatch: page=%s bytes=%d size=%d", entry.PageRef, len(entry.Response.Content.Text), entry.Response.Content.Size)
				}
			}
			if !strings.Contains(logs.String(), "request_id="+requestID) || !strings.Contains(logs.String(), "event=ingress_exchange") {
				t.Fatalf("missing correlated trace metadata: %s", logs.String())
			}
			for _, sentinel := range []string{prompt, "provider-image-secret", png[:80], ref} {
				if strings.Contains(logs.String(), sentinel) {
					t.Fatal("edit image/auth payload leaked into terminal logs")
				}
			}
		})
	}
}

func TestStatusWriter(t *testing.T) {
	const captureLimit = 64

	t.Run("truncated caps capture but counts full bytes", func(t *testing.T) {
		inner := httptest.NewRecorder()
		cap := observability.NewCapture(captureLimit)
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK, capture: cap}
		body := bytes.Repeat([]byte("x"), captureLimit+64)
		n, err := sw.Write(body)
		if err != nil {
			t.Fatalf("Write: %v", err)
		}
		if n != len(body) {
			t.Errorf("wrote %d, want %d", n, len(body))
		}
		if len(cap.Bytes()) != captureLimit {
			t.Errorf("capture = %d bytes, want %d (truncated)", len(cap.Bytes()), captureLimit)
		}
		if sw.bytesWritten != int64(len(body)) {
			t.Errorf("bytesWritten = %d, want %d", sw.bytesWritten, len(body))
		}
		if inner.Body.Len() != len(body) {
			t.Errorf("underlying wrote %d, want %d", inner.Body.Len(), len(body))
		}
	})

	t.Run("nil capture still counts written bytes", func(t *testing.T) {
		inner := httptest.NewRecorder()
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK}
		body := []byte("no capture")
		if _, err := sw.Write(body); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if !bytes.Equal(inner.Body.Bytes(), body) {
			t.Errorf("underlying body = %q, want %q", inner.Body.Bytes(), body)
		}
		if sw.bytesWritten != int64(len(body)) {
			t.Errorf("bytesWritten = %d, want %d", sw.bytesWritten, len(body))
		}
	})

	t.Run("first WriteHeader wins", func(t *testing.T) {
		inner := httptest.NewRecorder()
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK}
		sw.WriteHeader(http.StatusTeapot)
		sw.WriteHeader(http.StatusAccepted)
		if sw.status != http.StatusTeapot {
			t.Errorf("status = %d, want %d", sw.status, http.StatusTeapot)
		}
		if inner.Code != http.StatusTeapot {
			t.Errorf("underlying status = %d, want %d", inner.Code, http.StatusTeapot)
		}
	})

	t.Run("implicit 200 on first Write", func(t *testing.T) {
		inner := httptest.NewRecorder()
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK}
		sw.Write([]byte("hi"))
		if sw.status != http.StatusOK || !sw.wroteHeader {
			t.Errorf("status=%d wroteHeader=%v", sw.status, sw.wroteHeader)
		}
		if inner.Code != http.StatusOK {
			t.Errorf("underlying = %d", inner.Code)
		}
	})

	t.Run("small write under cap captured fully", func(t *testing.T) {
		inner := httptest.NewRecorder()
		cap := observability.NewCapture(captureLimit)
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK, capture: cap}
		body := []byte("hello")
		if _, err := sw.Write(body); err != nil {
			t.Fatalf("Write: %v", err)
		}
		if !bytes.Equal(cap.Bytes(), body) {
			t.Errorf("capture = %q, want %q", cap.Bytes(), body)
		}
		if sw.bytesWritten != int64(len(body)) {
			t.Errorf("bytesWritten = %d, want %d", sw.bytesWritten, len(body))
		}
	})

	t.Run("chunked writes accumulate then truncate", func(t *testing.T) {
		inner := httptest.NewRecorder()
		cap := observability.NewCapture(captureLimit)
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK, capture: cap}
		chunk := bytes.Repeat([]byte("z"), captureLimit/2+10)
		sw.Write(chunk)
		sw.Write(chunk)
		if len(cap.Bytes()) != captureLimit {
			t.Errorf("capture = %d, want %d after overflow", len(cap.Bytes()), captureLimit)
		}
		wantWritten := int64(len(chunk) * 2)
		if sw.bytesWritten != wantWritten {
			t.Errorf("bytesWritten = %d, want %d", sw.bytesWritten, wantWritten)
		}
	})

	t.Run("Flush commits implicit 200", func(t *testing.T) {
		inner := httptest.NewRecorder()
		sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK}
		sw.Flush()
		sw.WriteHeader(http.StatusInternalServerError)
		if !sw.wroteHeader || sw.status != http.StatusOK {
			t.Errorf("status=%d wroteHeader=%v, want committed 200", sw.status, sw.wroteHeader)
		}
		if inner.Code != http.StatusOK {
			t.Errorf("underlying status=%d, want 200", inner.Code)
		}
	})
}

// guard against an accidental header-value duplication regression: ACAO must be
// a single value even when both Origin is present and next writes headers.
func TestCORS_NoDuplicateACAO(t *testing.T) {
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Access-Control-Allow-Origin", "https://app.example.com")
		w.WriteHeader(http.StatusOK)
	})
	h := cors(inner)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	req.Header.Set("Origin", "https://app.example.com")
	h.ServeHTTP(rec, req)

	vals := rec.Header().Values("Access-Control-Allow-Origin")
	if len(vals) != 1 {
		t.Fatalf("ACAO = %v, want exactly one value", vals)
	}
}

func TestRequestIDAlwaysSet(t *testing.T) {
	var buf bytes.Buffer
	logger := observability.NewLogger(0, &buf) // info only
	var gotID string
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotID = observability.RequestID(r.Context())
		w.WriteHeader(http.StatusNoContent)
	})
	h := requestMiddleware(logger, nil, inner)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/dashboard", nil)
	h.ServeHTTP(rec, req)

	hdr := rec.Header().Get(requestIDHeader)
	if hdr == "" {
		t.Fatal("missing X-Airouter-Request-ID response header")
	}
	if gotID == "" || gotID != hdr {
		t.Errorf("ctx id=%q header=%q", gotID, hdr)
	}
	// debug=0: no request_completed
	if strings.Contains(buf.String(), "request_completed") {
		t.Errorf("debug=0 should not log request_completed: %s", buf.String())
	}
}

func TestDebugLevels(t *testing.T) {
	body := `{"model":"x","messages":[]}`
	const secretSentinel = "unique-prompt-sentinel-xyz"
	bodyWithSentinel := `{"model":"x","messages":[{"role":"user","content":"` + secretSentinel + `"}]}`

	run := func(level int, path string, reqBody string, handler http.HandlerFunc) string {
		var buf bytes.Buffer
		logger := observability.NewLogger(level, &buf)
		h := requestMiddleware(logger, nil, handler)
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(reqBody))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		return buf.String()
	}

	echo := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(b)
	})

	t.Run("debug0 no access no trace", func(t *testing.T) {
		out := run(0, "/v1/chat/completions", body, echo)
		if strings.Contains(out, "request_completed") || strings.Contains(out, "ingress_exchange") {
			t.Fatalf("unexpected logs: %s", out)
		}
	})

	t.Run("debug1 completion no exchange", func(t *testing.T) {
		out := run(1, "/v1/chat/completions", bodyWithSentinel, echo)
		if !strings.Contains(out, "request_completed") {
			t.Fatalf("missing request_completed: %s", out)
		}
		if strings.Contains(out, "ingress_exchange") {
			t.Fatalf("exchange event at debug=1: %s", out)
		}
		if strings.Contains(out, secretSentinel) || strings.Contains(out, bodyWithSentinel) {
			t.Fatalf("raw body leaked at debug=1: %s", out)
		}
	})

	t.Run("debug2 metadata exchange no body", func(t *testing.T) {
		out := run(2, "/v1/chat/completions", bodyWithSentinel, echo)
		if !strings.Contains(out, "ingress_exchange") {
			t.Fatalf("missing ingress_exchange: %s", out)
		}
		if strings.Contains(out, "ingress_request_body") || strings.Contains(out, "ingress_response_body") {
			t.Fatalf("legacy body events present: %s", out)
		}
		if !strings.Contains(out, "request_bytes=") || !strings.Contains(out, "response_bytes=") {
			t.Fatalf("missing size fields: %s", out)
		}
		if !strings.Contains(out, "request_content_type=application/json") {
			t.Fatalf("missing request content type: %s", out)
		}
		if !strings.Contains(out, "response_content_type=application/json") {
			t.Fatalf("missing response content type: %s", out)
		}
		wantSize := strconv.Itoa(len(bodyWithSentinel))
		if !strings.Contains(out, "request_bytes="+wantSize) {
			t.Fatalf("wrong request_bytes: %s", out)
		}
		if !strings.Contains(out, "response_bytes="+wantSize) {
			t.Fatalf("wrong response_bytes: %s", out)
		}
		if strings.Contains(out, secretSentinel) || strings.Contains(out, " body=") || strings.Contains(out, "textual=") {
			t.Fatalf("body payload leaked at TRACE: %s", out)
		}
	})

	t.Run("non-proxy path no exchange at debug2", func(t *testing.T) {
		out := run(2, "/dashboard", body, echo)
		if strings.Contains(out, "ingress_exchange") {
			t.Fatalf("dashboard should not exchange-trace: %s", out)
		}
		if !strings.Contains(out, "request_completed") {
			t.Fatalf("still want access log: %s", out)
		}
	})
}

func TestIngressExchangeUpstreamURL(t *testing.T) {
	var buf bytes.Buffer
	logger := observability.NewLogger(2, &buf)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req.Header.Set("Content-Type", "application/json")
	sw := &statusWriter{ResponseWriter: httptest.NewRecorder(), status: http.StatusOK, bytesWritten: 12}
	sw.Header().Set("Content-Type", "text/event-stream")
	reqCap := observability.NewCapture(0)
	_, _ = reqCap.Write([]byte("abcdefghij"))
	tinfo := &proxy.TraceInfo{UpstreamURL: "https://provider.example/v1/messages"}
	emitIngressExchange(req.Context(), logger, req, tinfo, reqCap, sw, 0)
	out := buf.String()
	if !strings.Contains(out, "event=ingress_exchange") {
		t.Fatalf("missing event: %s", out)
	}
	if !strings.Contains(out, "upstream_url=https://provider.example/v1/messages") {
		t.Fatalf("missing upstream_url: %s", out)
	}
	if !strings.Contains(out, "request_bytes=10") || !strings.Contains(out, "response_bytes=12") {
		t.Fatalf("wrong sizes: %s", out)
	}
	if strings.Contains(out, " body=") {
		t.Fatalf("body attr present: %s", out)
	}
}

func TestRequestBodyNotEagerlyDrained(t *testing.T) {
	var buf bytes.Buffer
	logger := observability.NewLogger(2, &buf)
	var readN int
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Read only 4 bytes; the rest must not have been pre-consumed.
		p := make([]byte, 4)
		n, _ := r.Body.Read(p)
		readN = n
		w.WriteHeader(http.StatusOK)
	})
	h := requestMiddleware(logger, nil, inner)
	rec := httptest.NewRecorder()
	payload := []byte(`{"model":"default","messages":[{"role":"user","content":"hello world"}]}`)
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(rec, req)
	if readN != 4 {
		t.Fatalf("handler read %d, want 4", readN)
	}
	// Capture should only have observed 4 bytes.
	if !strings.Contains(buf.String(), "request_bytes=4") {
		t.Fatalf("expected observed request_bytes=4 in logs: %s", buf.String())
	}
	if strings.Contains(buf.String(), string(payload)) {
		t.Fatalf("request body leaked into TRACE: %s", buf.String())
	}
}

func TestHARBoundedBodySizes(t *testing.T) {
	ctrl := harlog.NewController(false, "test", nil)
	if err := ctrl.Start(); err != nil {
		t.Fatal(err)
	}
	logger := observability.NewLogger(0, io.Discard)
	payload := bytes.Repeat([]byte("p"), 100)
	respBody := bytes.Repeat([]byte("r"), 80)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "text/plain")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(respBody)
	})
	h := requestMiddleware(logger, ctrl, inner)
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewReader(payload))
	req.Header.Set("Content-Type", "text/plain")
	req.Host = "localhost:31415"
	h.ServeHTTP(rr, req)

	if err := ctrl.Stop(); err != nil {
		t.Fatal(err)
	}
	data, err := ctrl.Download()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Log struct {
			Pages []struct {
				Title string `json:"title"`
			} `json:"pages"`
			Entries []struct {
				Request struct {
					BodySize int64 `json:"bodySize"`
					PostData *struct {
						Text string `json:"text"`
					} `json:"postData"`
				} `json:"request"`
				Response struct {
					Content struct {
						Size int64  `json:"size"`
						Text string `json:"text"`
					} `json:"content"`
				} `json:"response"`
				PageRef string `json:"pageref"`
			} `json:"entries"`
		} `json:"log"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Log.Pages) != 1 || doc.Log.Pages[0].Title != "POST /v1/chat/completions" {
		t.Fatalf("pages = %+v", doc.Log.Pages)
	}
	if len(doc.Log.Entries) != 1 {
		t.Fatalf("entries = %d", len(doc.Log.Entries))
	}
	e := doc.Log.Entries[0]
	if e.Request.BodySize != int64(len(payload)) {
		t.Errorf("req bodySize = %d, want %d", e.Request.BodySize, len(payload))
	}
	if e.Response.Content.Size != int64(len(respBody)) {
		t.Errorf("resp size = %d, want %d", e.Response.Content.Size, len(respBody))
	}
	if e.PageRef == "" || !strings.HasPrefix(e.PageRef, "page_") {
		t.Errorf("pageref = %q", e.PageRef)
	}
	// Request id header matches page suffix.
	rid := rr.Header().Get(requestIDHeader)
	if e.PageRef != "page_"+rid {
		t.Errorf("pageref %q != page_%s", e.PageRef, rid)
	}
}

func TestMiddlewareSSEFlush(t *testing.T) {
	logger := observability.NewLogger(1, io.Discard)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fl, ok := w.(http.Flusher)
		if !ok {
			t.Error("ResponseWriter is not a Flusher")
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("data: hi\n\n"))
		fl.Flush()
	})
	h := requestMiddleware(logger, nil, inner)
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "data: hi") {
		t.Fatalf("body = %q", rec.Body.String())
	}
}

func TestPartialWriteCountsActual(t *testing.T) {
	cap := observability.NewCapture(100)
	inner := &partialRW{n: 3}
	sw := &statusWriter{ResponseWriter: inner, status: http.StatusOK, capture: cap}
	body := []byte("abcdef")
	n, err := sw.Write(body)
	if err != nil {
		t.Fatalf("Write: %v", err)
	}
	if n != 3 {
		t.Fatalf("n = %d, want 3", n)
	}
	if sw.bytesWritten != 3 {
		t.Errorf("bytesWritten = %d, want 3", sw.bytesWritten)
	}
	if string(cap.Bytes()) != "abc" {
		t.Errorf("capture = %q, want abc", cap.Bytes())
	}
}

type partialRW struct {
	n   int
	hdr http.Header
}

func (p *partialRW) Header() http.Header {
	if p.hdr == nil {
		p.hdr = http.Header{}
	}
	return p.hdr
}
func (p *partialRW) WriteHeader(int) {}
func (p *partialRW) Write(b []byte) (int, error) {
	if len(b) > p.n {
		return p.n, nil
	}
	return len(b), nil
}

func TestRuntimeHARLifecycle(t *testing.T) {
	ctrl := harlog.NewController(false, "test", nil)
	logger := observability.NewLogger(0, io.Discard)
	inner := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	h := requestMiddleware(logger, ctrl, inner)
	do := func(path string) *httptest.ResponseRecorder {
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(`{"m":1}`))
		req.Header.Set("Content-Type", "application/json")
		req.Host = "localhost"
		h.ServeHTTP(rr, req)
		return rr
	}

	// Idle: no capture.
	rr := do("/v1/chat/completions")
	if st := ctrl.Status(); st.Entries != 0 || st.State != harlog.StateIdle {
		t.Fatalf("idle status = %+v", st)
	}
	if _, err := ctrl.Download(); !errors.Is(err, harlog.ErrNotAvailable) {
		t.Fatalf("idle download err = %v", err)
	}
	rid := rr.Header().Get(requestIDHeader)
	if rid == "" {
		t.Fatal("missing request id")
	}

	if err := ctrl.Start(); err != nil {
		t.Fatal(err)
	}
	rr = do("/v1/chat/completions")
	if st := ctrl.Status(); st.Entries != 1 || st.State != harlog.StateRecording || st.Pages != 1 {
		t.Fatalf("recording status = %+v", st)
	}
	if _, err := ctrl.Download(); !errors.Is(err, harlog.ErrNotReady) {
		t.Fatalf("recording download err = %v", err)
	}
	if page := "page_" + rr.Header().Get(requestIDHeader); ctrl.Status().Pages != 1 {
		t.Fatalf("pages=%d page=%s", ctrl.Status().Pages, page)
	}

	// Block one request across Stop so Stopping waits for Release.
	releaseGate := make(chan struct{})
	entered := make(chan struct{})
	blocking := requestMiddleware(logger, ctrl, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(entered)
		<-releaseGate
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("done"))
	}))
	done := make(chan struct{})
	go func() {
		defer close(done)
		brr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")
		blocking.ServeHTTP(brr, req)
	}()
	<-entered
	if err := ctrl.Stop(); err != nil {
		t.Fatal(err)
	}
	if st := ctrl.Status(); st.State != harlog.StateStopping || st.InFlight != 1 {
		t.Fatalf("stopping status = %+v", st)
	}
	if _, err := ctrl.Download(); !errors.Is(err, harlog.ErrNotReady) {
		t.Fatalf("stopping download err = %v", err)
	}
	// New requests after Stop are not captured.
	before := ctrl.Status().Entries
	do("/v1/chat/completions")
	if st := ctrl.Status(); st.Entries != before {
		t.Fatalf("post-stop capture entries %d -> %d", before, st.Entries)
	}
	close(releaseGate)
	<-done
	if st := ctrl.Status(); st.State != harlog.StateStopped {
		t.Fatalf("want stopped, got %+v", st)
	}
	// Pre-Stop blocked request completed into stopped session (+ earlier recording entry).
	if st := ctrl.Status(); st.Entries < 2 {
		t.Fatalf("entries = %d, want >= 2", st.Entries)
	}
	data, err := ctrl.Download()
	if err != nil {
		t.Fatalf("stopped download: %v", err)
	}
	if !json.Valid(data) {
		t.Fatalf("download not JSON")
	}
}

func TestRuntimeHARStopCutoffKeepsProxyRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctrl := harlog.NewController(false, "test", nil)
		logger := observability.NewLogger(0, io.Discard)

		prior := requestMiddleware(logger, ctrl, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		if err := ctrl.Start(); err != nil {
			t.Fatal(err)
		}
		rr := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"m":1}`))
		req.Header.Set("Content-Type", "application/json")
		prior.ServeHTTP(rr, req)
		if st := ctrl.Status(); st.Entries != 1 || st.Pages != 1 {
			t.Fatalf("prior status = %+v", st)
		}

		releaseGate := make(chan struct{})
		entered := make(chan struct{})
		ctxErr := make(chan error, 1)
		lateHandler := requestMiddleware(logger, ctrl, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			close(entered)
			<-releaseGate
			ctxErr <- r.Context().Err()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("late-ok"))
		}))
		lateDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			lrr := httptest.NewRecorder()
			lreq := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{}`))
			lreq.Header.Set("Content-Type", "application/json")
			lateHandler.ServeHTTP(lrr, lreq)
			lateDone <- lrr
		}()
		<-entered
		if err := ctrl.Stop(); err != nil {
			t.Fatal(err)
		}
		if st := ctrl.Status(); st.State != harlog.StateStopping || st.InFlight != 1 {
			t.Fatalf("stopping status = %+v", st)
		}

		time.Sleep(5*time.Second + time.Millisecond)
		synctest.Wait()
		st := ctrl.Status()
		if st.State != harlog.StateStopped || st.InFlight != 0 || st.InFlightAtCutoff != 1 {
			t.Fatalf("cutoff status = %+v", st)
		}
		if st.Pages != 2 || st.Entries != 1 {
			t.Fatalf("cutoff stats = %+v", st)
		}

		srv := &Server{har: ctrl, logger: logger}
		before := httptest.NewRecorder()
		srv.handleHAR(before, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
		if before.Code != http.StatusOK {
			t.Fatalf("HAR before status = %d body=%s", before.Code, before.Body.String())
		}
		if !json.Valid(before.Body.Bytes()) || !bytes.Contains(before.Body.Bytes(), []byte("/v1/chat/completions")) {
			t.Fatalf("HAR before missing prior entry: %s", before.Body.String())
		}
		first := append([]byte(nil), before.Body.Bytes()...)

		close(releaseGate)
		lateRR := <-lateDone
		if err := <-ctxErr; err != nil {
			t.Fatalf("late request context canceled: %v", err)
		}
		if lateRR.Code != http.StatusOK || lateRR.Body.String() != "late-ok" {
			t.Fatalf("late response status=%d body=%q", lateRR.Code, lateRR.Body.String())
		}

		st = ctrl.Status()
		if st.State != harlog.StateStopped || st.InFlight != 0 || st.InFlightAtCutoff != 1 {
			t.Fatalf("post-completion status = %+v", st)
		}
		if st.Pages != 2 || st.Entries != 1 {
			t.Fatalf("late completion changed stats = %+v", st)
		}
		after := httptest.NewRecorder()
		srv.handleHAR(after, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
		if after.Code != http.StatusOK {
			t.Fatalf("HAR after status = %d body=%s", after.Code, after.Body.String())
		}
		if !bytes.Equal(first, after.Body.Bytes()) {
			t.Fatalf("HAR changed after late completion")
		}
	})
}

func TestFileModeHARDownload(t *testing.T) {
	ctrl := harlog.NewController(true, "file", nil)
	logger := observability.NewLogger(0, io.Discard)
	h := requestMiddleware(logger, ctrl, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/models", strings.NewReader(""))
	h.ServeHTTP(rr, req)

	srv := &Server{har: ctrl, logger: logger}
	drr := httptest.NewRecorder()
	srv.handleHAR(drr, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
	if drr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", drr.Code, drr.Body.String())
	}
	if ct := drr.Header().Get("Content-Type"); ct != "application/json" {
		t.Errorf("Content-Type = %q", ct)
	}
	if drr.Header().Get("Content-Disposition") != `attachment; filename="airouter.har"` {
		t.Errorf("Content-Disposition = %q", drr.Header().Get("Content-Disposition"))
	}
	if drr.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("Cache-Control = %q", drr.Header().Get("Cache-Control"))
	}
	if drr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Errorf("X-Content-Type-Options = %q", drr.Header().Get("X-Content-Type-Options"))
	}
	if ctrl.FileRecorder() == nil {
		t.Fatal("file recorder nil")
	}
	if err := ctrl.Start(); !errors.Is(err, harlog.ErrFileMode) {
		t.Fatalf("Start err = %v", err)
	}
	if err := ctrl.Stop(); !errors.Is(err, harlog.ErrFileMode) {
		t.Fatalf("Stop err = %v", err)
	}
}

func TestDebugHARStateContract(t *testing.T) {
	ctrl := harlog.NewController(false, "rt", nil)
	srv := &Server{har: ctrl, logger: observability.NewLogger(0, io.Discard)}

	// Idle -> 404
	rr := httptest.NewRecorder()
	srv.handleHAR(rr, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
	if rr.Code != http.StatusNotFound {
		t.Fatalf("idle status = %d", rr.Code)
	}

	if err := ctrl.Start(); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	srv.handleHAR(rr, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
	if rr.Code != http.StatusConflict {
		t.Fatalf("recording status = %d", rr.Code)
	}

	if err := ctrl.Stop(); err != nil {
		t.Fatal(err)
	}
	rr = httptest.NewRecorder()
	srv.handleHAR(rr, httptest.NewRequest(http.MethodGet, "/debug/har", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("stopped status = %d body=%s", rr.Code, rr.Body.String())
	}
	if rr.Header().Get("Cache-Control") != "no-store" || rr.Header().Get("X-Content-Type-Options") != "nosniff" {
		t.Fatalf("missing security headers: %v", rr.Header())
	}
}

func newTestStore(t *testing.T) *store.Store {
	t.Helper()
	c, err := crypto.New("test-secret")
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.Open(filepath.Join(t.TempDir(), "test.db"), c)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	return st
}

func servePath(t *testing.T, h http.Handler, method, path string) *httptest.ResponseRecorder {
	t.Helper()
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(method, path, nil)
	h.ServeHTTP(rr, req)
	return rr
}

func TestDashboardDisabledUnregistersWebRoutes(t *testing.T) {
	srv := New(newTestStore(t), observability.NewLogger(0, io.Discard), "", "test", true)
	h := srv.Handler()

	dashboardPaths := []struct {
		method, path string
	}{
		{http.MethodGet, "/"},
		{http.MethodGet, "/dashboard"},
		{http.MethodGet, "/dashboard/providers"},
		{http.MethodGet, "/dashboard/settings"},
		{http.MethodPost, "/dashboard/providers"},
		{http.MethodPost, "/dashboard/export/custom"},
		{http.MethodPost, "/dashboard/import"},
		{http.MethodPost, "/dashboard/har/start"},
		{http.MethodGet, "/static/dashboard.js"},
	}
	for _, tc := range dashboardPaths {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rr := servePath(t, h, tc.method, tc.path)
			if rr.Code != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", rr.Code)
			}
		})
	}
}

func TestDashboardDisabledKeepsProxyAndDebugHAR(t *testing.T) {
	srv := New(newTestStore(t), observability.NewLogger(0, io.Discard), "", "test", true)
	h := srv.Handler()

	rr := servePath(t, h, http.MethodGet, "/v1/models")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, want 200 (proxy still mounted)", rr.Code)
	}
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "application/json") {
		t.Fatalf("GET /v1/models Content-Type = %q, want JSON", ct)
	}

	rr = servePath(t, h, http.MethodPost, "/v1/chat/completions")
	if rr.Code == http.StatusNotFound {
		t.Fatal("POST /v1/chat/completions returned 404; proxy route is unregistered")
	}

	// Idle runtime HAR also 404s; start a session so a registered /debug/har
	// answers 409 instead of the mux 404 for an unregistered path.
	if err := srv.HARController().Start(); err != nil {
		t.Fatal(err)
	}
	rr = servePath(t, h, http.MethodGet, "/debug/har")
	if rr.Code != http.StatusConflict {
		t.Fatalf("GET /debug/har status = %d, want 409 (route remains mounted)", rr.Code)
	}
}

func TestDashboardEnabledByDefault(t *testing.T) {
	srv := New(newTestStore(t), observability.NewLogger(0, io.Discard), "", "test", false)
	h := srv.Handler()

	rr := servePath(t, h, http.MethodGet, "/")
	if rr.Code != http.StatusFound {
		t.Fatalf("GET / status = %d, want 302", rr.Code)
	}
	if loc := rr.Header().Get("Location"); loc != "/dashboard/providers" {
		t.Fatalf("GET / Location = %q, want /dashboard/providers", loc)
	}

	rr = servePath(t, h, http.MethodGet, "/dashboard")
	if rr.Code != http.StatusFound {
		t.Fatalf("GET /dashboard status = %d, want 302", rr.Code)
	}

	rr = servePath(t, h, http.MethodGet, "/dashboard/providers")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /dashboard/providers status = %d, want 200", rr.Code)
	}

	rr = servePath(t, h, http.MethodGet, "/static/dashboard.js")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /static/dashboard.js status = %d, want 200", rr.Code)
	}

	rr = servePath(t, h, http.MethodGet, "/v1/models")
	if rr.Code != http.StatusOK {
		t.Fatalf("GET /v1/models status = %d, want 200", rr.Code)
	}
}
