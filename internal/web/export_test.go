package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"airouter/internal/domain"
)

type webExportFixture struct {
	providerOne *domain.Provider
	providerTwo *domain.Provider
	combo       *domain.Combo
	targetless  *domain.Combo
}

func newWebExportFixture(t *testing.T, h *Handler) webExportFixture {
	t.Helper()
	ctx := context.Background()
	p1 := &domain.Provider{Name: "openai-alpha", BaseURL: "https://alpha.example", APIKey: "key-one", Protocol: domain.ProtocolOpenAI}
	p2 := &domain.Provider{
		Name: "openai-beta", BaseURL: "https://beta.example", APIKey: "key-two",
		Protocol: domain.ProtocolOpenAI, Archived: true,
	}
	for _, p := range []*domain.Provider{p1, p2} {
		if err := h.store.CreateProvider(ctx, p); err != nil {
			t.Fatal(err)
		}
	}
	combo := &domain.Combo{
		Name: "combo-main", Strategy: domain.StrategyRoundRobin,
		Targets: []domain.ComboTarget{
			{ProviderID: p1.ID, UpstreamModel: "model-one", Enabled: true},
			{ProviderID: p2.ID, UpstreamModel: "model-two", Enabled: false},
		},
	}
	if err := h.store.CreateCombo(ctx, combo); err != nil {
		t.Fatal(err)
	}
	targetless := &domain.Combo{Name: "combo-empty", Strategy: domain.StrategyFailover}
	if err := h.store.CreateCombo(ctx, targetless); err != nil {
		t.Fatal(err)
	}
	return webExportFixture{providerOne: p1, providerTwo: p2, combo: combo, targetless: targetless}
}

func postCustomExport(t *testing.T, h *Handler, form url.Values) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	h.Mount(mux)
	req := httptest.NewRequest(http.MethodPost, "/dashboard/export/custom", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	return rr
}

func exportPickerTag(t *testing.T, body, name string) string {
	t.Helper()
	for _, match := range regexp.MustCompile(`(?s)<select\b([^>]*)>.*?</select>`).FindAllStringSubmatch(body, -1) {
		if strings.Contains(match[1], ` name="`+name+`"`) {
			return match[0]
		}
	}
	t.Fatalf("missing export picker name=%s", name)
	return ""
}

func exportOptionTag(t *testing.T, body, name string, id int64) string {
	t.Helper()
	picker := exportPickerTag(t, body, name)
	value := ` value="` + strconv.FormatInt(id, 10) + `"`
	for _, match := range regexp.MustCompile(`<option\b([^>]*)>[^<]*</option>`).FindAllStringSubmatch(picker, -1) {
		if strings.Contains(match[1], value) {
			return match[0]
		}
	}
	t.Fatalf("missing export option name=%s id=%d", name, id)
	return ""
}

func assertNoAttachment(t *testing.T, rr *httptest.ResponseRecorder) {
	t.Helper()
	if cd := rr.Header().Get("Content-Disposition"); cd != "" {
		t.Fatalf("Content-Disposition = %q, want none on rejected export", cd)
	}
}

func TestSettingsPageAdvancedExportMetadata(t *testing.T) {
	h := testHandler(t)
	fx := newWebExportFixture(t, h)
	rr := httptest.NewRecorder()
	h.settingsPage(rr, httptest.NewRequest(http.MethodGet, "/dashboard/settings", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	body := rr.Body.String()
	for _, want := range []string{
		"plaintext",
		`action="/dashboard/export/custom"`,
		`<script src="/static/settings.js" defer></script>`,
		"Add provider",
		"Add combo",
		"Download selected config",
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("settings page missing %q: %s", want, body)
		}
	}
	for _, name := range []string{"providers", "combos"} {
		if picker := exportPickerTag(t, body, name); !strings.Contains(picker, ` multiple size="5"`) {
			t.Fatalf("%s picker must support compact multi-select without JavaScript: %s", name, picker)
		}
	}
	for _, p := range []*domain.Provider{fx.providerOne, fx.providerTwo} {
		tag := exportOptionTag(t, body, "providers", p.ID)
		if !strings.Contains(tag, p.Name) || strings.Contains(tag, " selected") {
			t.Fatalf("provider option must show the provider name and start unselected: %s", tag)
		}
		if strings.Contains(body, p.APIKey) {
			t.Fatalf("settings page contains provider credentials")
		}
	}
	if tag := exportOptionTag(t, body, "providers", fx.providerTwo.ID); !strings.Contains(tag, "(archived)") {
		t.Fatalf("archived provider option must be labeled: %s", tag)
	}
	tag := exportOptionTag(t, body, "combos", fx.combo.ID)
	if strings.Contains(tag, " selected") || !strings.Contains(tag, fx.combo.Name) ||
		!strings.Contains(tag, `title="Requires: `+fx.providerOne.Name+", "+fx.providerTwo.Name+` (disabled target)"`) {
		t.Fatalf("combo option must start unselected and show required providers: %s", tag)
	}
	if tag := exportOptionTag(t, body, "combos", fx.targetless.ID); !strings.Contains(tag, " disabled") ||
		!strings.Contains(tag, fx.targetless.Name+" (no targets)") {
		t.Fatalf("targetless combo option must be disabled and labeled: %s", tag)
	}
}

func TestCustomExportProviderOnlyAmongSameProtocol(t *testing.T) {
	h := testHandler(t)
	fx := newWebExportFixture(t, h)
	form := url.Values{"providers": {strconv.FormatInt(fx.providerTwo.ID, 10)}}
	rr := postCustomExport(t, h, form)
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if ct := rr.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	if cd := rr.Header().Get("Content-Disposition"); !strings.Contains(cd, "attachment") || !strings.Contains(cd, ".json") {
		t.Fatalf("Content-Disposition = %q, want JSON attachment", cd)
	}
	if got := rr.Header().Get("Cache-Control"); got != "no-store" {
		t.Fatalf("Cache-Control = %q, want no-store", got)
	}
	body := rr.Body.String()
	if strings.Contains(body, fx.providerOne.Name) || strings.Contains(body, fx.providerOne.APIKey) {
		t.Fatalf("unselected provider leaked: %s", body)
	}
	if strings.Contains(body, fx.combo.Name) {
		t.Fatalf("unselected combo leaked: %s", body)
	}
	var cfg struct {
		Version   int `json:"version"`
		Providers []struct {
			Name   string `json:"name"`
			APIKey string `json:"api_key"`
		} `json:"providers"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 1 || len(cfg.Providers) != 1 {
		t.Fatalf("config = %+v", cfg)
	}
	if cfg.Providers[0].Name != fx.providerTwo.Name || cfg.Providers[0].APIKey != fx.providerTwo.APIKey {
		t.Fatalf("provider = %+v", cfg.Providers[0])
	}
}

func TestCustomExportMissingDependencyPreservesSelection(t *testing.T) {
	h := testHandler(t)
	fx := newWebExportFixture(t, h)
	form := url.Values{
		"providers": {strconv.FormatInt(fx.providerOne.ID, 10)},
		"combos":    {strconv.FormatInt(fx.combo.ID, 10)},
	}
	rr := postCustomExport(t, h, form)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertNoAttachment(t, rr)
	if ct := rr.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Fatalf("Content-Type = %q, want HTML error page", ct)
	}
	body := rr.Body.String()
	if !strings.Contains(body, fx.providerTwo.Name) || !strings.Contains(body, "requires these providers selected") {
		t.Fatalf("error does not name missing dependency: %s", body)
	}
	if strings.Contains(body, fx.providerOne.APIKey) || strings.Contains(body, fx.providerTwo.APIKey) {
		t.Fatalf("error page leaked a provider credential: %s", body)
	}
	if !strings.Contains(exportOptionTag(t, body, "providers", fx.providerOne.ID), " selected") {
		t.Fatalf("selected provider not preserved")
	}
	if !strings.Contains(exportOptionTag(t, body, "combos", fx.combo.ID), " selected") {
		t.Fatalf("selected combo not preserved")
	}
	if strings.Contains(exportOptionTag(t, body, "providers", fx.providerTwo.ID), " selected") {
		t.Fatalf("missing provider must not be auto-selected")
	}
}

func TestCustomExportRejectsInvalidSelections(t *testing.T) {
	h := testHandler(t)
	fx := newWebExportFixture(t, h)
	cases := []struct {
		name string
		form url.Values
		want string
	}{
		{"empty", url.Values{}, "select at least one provider or combo"},
		{"malformed provider", url.Values{"providers": {"not-an-id"}}, "invalid ID"},
		{"zero provider", url.Values{"providers": {"0"}}, "invalid ID"},
		{"stale provider", url.Values{"providers": {"999999"}}, "not available"},
		{"stale provider with valid", url.Values{"providers": {strconv.FormatInt(fx.providerOne.ID, 10), "999999"}}, "not available"},
		{"stale combo", url.Values{"providers": {strconv.FormatInt(fx.providerOne.ID, 10)}, "combos": {"999999"}}, "not available"},
		{"targetless combo", url.Values{"combos": {strconv.FormatInt(fx.targetless.ID, 10)}}, "no targets"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rr := postCustomExport(t, h, tc.form)
			if rr.Code != http.StatusBadRequest {
				t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
			}
			assertNoAttachment(t, rr)
			if !strings.Contains(rr.Body.String(), tc.want) {
				t.Fatalf("body missing %q: %s", tc.want, rr.Body.String())
			}
		})
	}
}

func TestCustomExportRejectsOversizedForm(t *testing.T) {
	h := testHandler(t)
	mux := http.NewServeMux()
	h.Mount(mux)
	body := "providers=" + strings.Repeat("1", maxCustomExportFormBytes+1)
	req := httptest.NewRequest(http.MethodPost, "/dashboard/export/custom", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, req)
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	assertNoAttachment(t, rr)
}

func TestFullExportRouteStillExportsEverything(t *testing.T) {
	h := testHandler(t)
	fx := newWebExportFixture(t, h)
	mux := http.NewServeMux()
	h.Mount(mux)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/dashboard/export", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("status = %d body=%s", rr.Code, rr.Body.String())
	}
	if cd := rr.Header().Get("Content-Disposition"); !strings.Contains(cd, "airouter-config.json") {
		t.Fatalf("Content-Disposition = %q", cd)
	}
	if got := rr.Header().Get("Cache-Control"); got != "" {
		t.Fatalf("full export Cache-Control = %q, want unchanged", got)
	}
	body := rr.Body.String()
	for _, want := range []string{fx.providerOne.Name, fx.providerTwo.Name, fx.providerOne.APIKey, fx.providerTwo.APIKey, fx.combo.Name} {
		if !strings.Contains(body, want) {
			t.Fatalf("full export missing %q: %s", want, body)
		}
	}
}
