package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"airouter/internal/domain"
)

func newExportTestProvider(t *testing.T, st *Store, name string, proto domain.Protocol, key string) *domain.Provider {
	t.Helper()
	p := &domain.Provider{Name: name, BaseURL: "https://" + name + ".example", APIKey: key, Protocol: proto}
	if err := st.CreateProvider(context.Background(), p); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExportSelectionProviderOnlySameProtocol(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	p1 := newExportTestProvider(t, st, "openai-one", domain.ProtocolOpenAI, "key-one")
	p2 := newExportTestProvider(t, st, "openai-two", domain.ProtocolOpenAI, "key-two")

	var buf bytes.Buffer
	if err := st.ExportSelection(ctx, &buf, []int64{p2.ID}, nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, p1.Name) || strings.Contains(out, p1.APIKey) {
		t.Fatalf("unselected provider leaked into export: %s", out)
	}
	if !strings.Contains(out, p2.Name) || !strings.Contains(out, p2.APIKey) {
		t.Fatalf("selected provider missing from export: %s", out)
	}

	var cfg portableConfig
	if err := json.Unmarshal(buf.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if cfg.Version != 1 {
		t.Fatalf("version = %d, want 1", cfg.Version)
	}
	if len(cfg.Providers) != 1 || cfg.Providers[0].Name != p2.Name || cfg.Providers[0].APIKey != p2.APIKey {
		t.Fatalf("providers = %+v, want only %s", cfg.Providers, p2.Name)
	}
	if len(cfg.Combos) != 0 {
		t.Fatalf("combos = %+v, want none", cfg.Combos)
	}
}

func TestExportSelectionPreservesComboAndImportsSubset(t *testing.T) {
	src := testStore(t)
	ctx := context.Background()
	p1 := newExportTestProvider(t, src, "provider-one", domain.ProtocolOpenAI, "key-one")
	p2 := &domain.Provider{
		Name: "provider-two", BaseURL: "https://two.example", APIKey: "key-two",
		Protocol: domain.ProtocolAnthropic, AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: &domain.OAuthCreds{AccessToken: "access-two", RefreshToken: "refresh-two"},
	}
	if err := src.CreateProvider(ctx, p2); err != nil {
		t.Fatal(err)
	}
	p3 := &domain.Provider{
		Name: "provider-three", BaseURL: "https://three.example", APIKey: "key-three",
		Protocol: domain.ProtocolOpenAI, Archived: true,
	}
	if err := src.CreateProvider(ctx, p3); err != nil {
		t.Fatal(err)
	}
	if err := src.CreateCombo(ctx, &domain.Combo{
		Name: "combo-one", Strategy: domain.StrategyFailover,
		Targets: []domain.ComboTarget{{ProviderID: p1.ID, UpstreamModel: "model-one", Enabled: true}},
	}); err != nil {
		t.Fatal(err)
	}
	selectedCombo := &domain.Combo{
		Name: "combo-two", Strategy: domain.StrategyRoundRobin,
		Targets: []domain.ComboTarget{
			{ProviderID: p2.ID, UpstreamModel: "model-two", Enabled: true},
			{ProviderID: p3.ID, UpstreamModel: "model-three", Enabled: false},
		},
	}
	if err := src.CreateCombo(ctx, selectedCombo); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	if err := src.ExportSelection(ctx, &buf, []int64{p2.ID, p3.ID}, []int64{selectedCombo.ID}); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	if strings.Contains(out, p1.Name) || strings.Contains(out, p1.APIKey) || strings.Contains(out, "combo-one") {
		t.Fatalf("unselected records leaked into export: %s", out)
	}

	var cfg portableConfig
	if err := json.Unmarshal(buf.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 2 || len(cfg.Combos) != 1 {
		t.Fatalf("config = %+v, want two providers and one combo", cfg)
	}
	combo := cfg.Combos[0]
	if combo.Name != "combo-two" || combo.Strategy != string(domain.StrategyRoundRobin) {
		t.Fatalf("combo = %+v, want combo-two with roundrobin", combo)
	}
	if len(combo.Targets) != 2 ||
		combo.Targets[0].Provider != p2.Name || combo.Targets[0].UpstreamModel != "model-two" || combo.Targets[0].Disabled ||
		combo.Targets[1].Provider != p3.Name || combo.Targets[1].UpstreamModel != "model-three" || !combo.Targets[1].Disabled {
		t.Fatalf("targets = %+v, want ordered enabled/disabled targets", combo.Targets)
	}

	dst := testStore(t)
	sum, err := dst.Import(ctx, bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	if len(sum.Failures) != 0 || sum.ProvidersCreated != 2 || sum.CombosCreated != 1 {
		t.Fatalf("import summary = %+v", sum)
	}
	providers, err := dst.ListProviders(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(providers) != 2 {
		t.Fatalf("imported providers = %d, want 2", len(providers))
	}
	byName := map[string]*domain.Provider{}
	for _, p := range providers {
		byName[p.Name] = p
	}
	if byName[p1.Name] != nil {
		t.Fatalf("unselected provider %q was imported", p1.Name)
	}
	if byName[p2.Name] == nil || byName[p2.Name].APIKey != p2.APIKey {
		t.Fatalf("selected provider two = %+v", byName[p2.Name])
	}
	if got := byName[p2.Name]; got.Method() != domain.AuthOAuth || got.OAuthCreds == nil || got.OAuthCreds.AccessToken != "access-two" || got.OAuthCreds.RefreshToken != "refresh-two" {
		t.Fatalf("selected provider two oauth = %+v", byName[p2.Name])
	}
	if byName[p3.Name] == nil || byName[p3.Name].APIKey != p3.APIKey || !byName[p3.Name].Archived {
		t.Fatalf("selected archived provider three = %+v", byName[p3.Name])
	}
	if _, err := dst.GetComboByName(ctx, "combo-one"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unselected combo-one err = %v, want ErrNotFound", err)
	}
	got, err := dst.GetComboByName(ctx, "combo-two")
	if err != nil {
		t.Fatal(err)
	}
	if got.Strategy != domain.StrategyRoundRobin || len(got.Targets) != 2 {
		t.Fatalf("imported combo = %+v", got)
	}
	if got.Targets[0].Provider.Name != p2.Name || got.Targets[0].UpstreamModel != "model-two" || !got.Targets[0].Enabled {
		t.Fatalf("target 0 = %+v", got.Targets[0])
	}
	if got.Targets[1].Provider.Name != p3.Name || got.Targets[1].UpstreamModel != "model-three" || got.Targets[1].Enabled {
		t.Fatalf("target 1 = %+v", got.Targets[1])
	}
}

func TestExportSelectionRequiresDisabledTargetProvider(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	p1 := newExportTestProvider(t, st, "enabled-provider", domain.ProtocolOpenAI, "key-one")
	p2 := newExportTestProvider(t, st, "disabled-provider", domain.ProtocolOpenAI, "key-two")
	combo := &domain.Combo{
		Name: "mixed", Strategy: domain.StrategyFailover,
		Targets: []domain.ComboTarget{
			{ProviderID: p1.ID, UpstreamModel: "m1", Enabled: true},
			{ProviderID: p2.ID, UpstreamModel: "m2", Enabled: false},
		},
	}
	if err := st.CreateCombo(ctx, combo); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	err := st.ExportSelection(ctx, &buf, []int64{p1.ID}, []int64{combo.ID})
	if !errors.Is(err, ErrInvalidExportSelection) {
		t.Fatalf("err = %v, want ErrInvalidExportSelection", err)
	}
	if !strings.Contains(err.Error(), p2.Name) {
		t.Fatalf("err = %q, want missing disabled provider name", err)
	}
	if buf.Len() != 0 {
		t.Fatalf("failed selection wrote output: %s", buf.String())
	}

	if err := st.ExportSelection(ctx, &buf, []int64{p1.ID, p2.ID}, []int64{combo.ID}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"disabled": true`) {
		t.Fatalf("disabled target flag missing: %s", buf.String())
	}
}

func TestExportSelectionRejectsInvalidSelections(t *testing.T) {
	ctx := context.Background()
	type setup struct {
		st         *Store
		provider   *domain.Provider
		combo      *domain.Combo
		targetless *domain.Combo
	}
	newSetup := func(t *testing.T) setup {
		t.Helper()
		st := testStore(t)
		p := newExportTestProvider(t, st, "provider-one", domain.ProtocolOpenAI, "key-one")
		c := &domain.Combo{
			Name: "combo", Strategy: domain.StrategyFailover,
			Targets: []domain.ComboTarget{{ProviderID: p.ID, UpstreamModel: "m", Enabled: true}},
		}
		if err := st.CreateCombo(ctx, c); err != nil {
			t.Fatal(err)
		}
		empty := &domain.Combo{Name: "targetless", Strategy: domain.StrategyFailover}
		if err := st.CreateCombo(ctx, empty); err != nil {
			t.Fatal(err)
		}
		return setup{st: st, provider: p, combo: c, targetless: empty}
	}

	t.Run("empty", func(t *testing.T) {
		st := testStore(t)
		var buf bytes.Buffer
		err := st.ExportSelection(ctx, &buf, nil, nil)
		if !errors.Is(err, ErrInvalidExportSelection) {
			t.Fatalf("err = %v, want ErrInvalidExportSelection", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("output = %q, want none", buf.String())
		}
	})

	t.Run("non-positive provider id", func(t *testing.T) {
		st := testStore(t)
		var buf bytes.Buffer
		err := st.ExportSelection(ctx, &buf, []int64{0}, nil)
		if !errors.Is(err, ErrInvalidExportSelection) {
			t.Fatalf("err = %v, want ErrInvalidExportSelection", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("output = %q, want none", buf.String())
		}
	})

	t.Run("unknown provider id", func(t *testing.T) {
		s := newSetup(t)
		var buf bytes.Buffer
		err := s.st.ExportSelection(ctx, &buf, []int64{999999}, []int64{s.combo.ID})
		if !errors.Is(err, ErrInvalidExportSelection) || !strings.Contains(err.Error(), "999999") {
			t.Fatalf("err = %v, want unknown provider error", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("output = %q, want none", buf.String())
		}
	})

	t.Run("unknown combo id", func(t *testing.T) {
		s := newSetup(t)
		var buf bytes.Buffer
		err := s.st.ExportSelection(ctx, &buf, []int64{s.provider.ID}, []int64{999999})
		if !errors.Is(err, ErrInvalidExportSelection) || !strings.Contains(err.Error(), "999999") {
			t.Fatalf("err = %v, want unknown combo error", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("output = %q, want none", buf.String())
		}
	})

	t.Run("targetless combo", func(t *testing.T) {
		s := newSetup(t)
		var buf bytes.Buffer
		err := s.st.ExportSelection(ctx, &buf, nil, []int64{s.targetless.ID})
		if !errors.Is(err, ErrInvalidExportSelection) || !strings.Contains(err.Error(), "no targets") {
			t.Fatalf("err = %v, want targetless combo error", err)
		}
		if buf.Len() != 0 {
			t.Fatalf("output = %q, want none", buf.String())
		}
	})
}

func TestExportCatalogListsInstancesAndDependencies(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	p1 := newExportTestProvider(t, st, "alpha", domain.ProtocolOpenAI, "key-one")
	p2 := &domain.Provider{
		Name: "beta", BaseURL: "https://beta.example", APIKey: "key-two",
		Protocol: domain.ProtocolOpenAI, Archived: true,
	}
	if err := st.CreateProvider(ctx, p2); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(ctx, &domain.Combo{
		Name: "combo", Strategy: domain.StrategyRoundRobin,
		Targets: []domain.ComboTarget{
			{ProviderID: p1.ID, UpstreamModel: "m1", Enabled: true},
			{ProviderID: p2.ID, UpstreamModel: "m2", Enabled: false},
		},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(ctx, &domain.Combo{Name: "empty", Strategy: domain.StrategyFailover}); err != nil {
		t.Fatal(err)
	}

	catalog, err := st.ExportCatalog(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(catalog.Providers) != 2 || catalog.Providers[0].Name != "alpha" || catalog.Providers[0].Archived {
		t.Fatalf("providers = %+v", catalog.Providers)
	}
	if catalog.Providers[1].Name != "beta" || !catalog.Providers[1].Archived {
		t.Fatalf("archived provider = %+v", catalog.Providers[1])
	}
	if len(catalog.Combos) != 2 || catalog.Combos[0].Name != "combo" || catalog.Combos[1].Name != "empty" {
		t.Fatalf("combos = %+v", catalog.Combos)
	}
	deps := catalog.Combos[0].Dependencies
	if len(deps) != 2 || deps[0].Name != "alpha" || deps[0].Disabled || deps[1].Name != "beta" || !deps[1].Disabled {
		t.Fatalf("dependencies = %+v", deps)
	}
	if catalog.Combos[0].Targetless || !catalog.Combos[1].Targetless {
		t.Fatalf("targetless flags = %+v", catalog.Combos)
	}
}

func TestExportFullUnaffectedBySelection(t *testing.T) {
	st := testStore(t)
	ctx := context.Background()
	p1 := newExportTestProvider(t, st, "provider-one", domain.ProtocolOpenAI, "key-one")
	p2 := newExportTestProvider(t, st, "provider-two", domain.ProtocolAnthropic, "key-two")
	comboOne := &domain.Combo{Name: "combo-one", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{{ProviderID: p1.ID, UpstreamModel: "m1", Enabled: true}}}
	comboTwo := &domain.Combo{Name: "combo-two", Strategy: domain.StrategyRoundRobin, Targets: []domain.ComboTarget{{ProviderID: p2.ID, UpstreamModel: "m2", Enabled: true}}}
	for _, c := range []*domain.Combo{comboOne, comboTwo} {
		if err := st.CreateCombo(ctx, c); err != nil {
			t.Fatal(err)
		}
	}

	var selected bytes.Buffer
	if err := st.ExportSelection(ctx, &selected, []int64{p2.ID}, []int64{comboTwo.ID}); err != nil {
		t.Fatal(err)
	}

	var full bytes.Buffer
	if err := st.Export(ctx, &full); err != nil {
		t.Fatal(err)
	}
	var cfg portableConfig
	if err := json.Unmarshal(full.Bytes(), &cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Providers) != 2 || len(cfg.Combos) != 2 {
		t.Fatalf("full export = %+v, want all providers and combos", cfg)
	}
	if !strings.Contains(full.String(), p1.APIKey) || !strings.Contains(full.String(), p2.APIKey) {
		t.Fatalf("full export missing provider credentials: %s", full.String())
	}
}
