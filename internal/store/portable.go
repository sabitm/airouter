package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"airouter/internal/codexgrant"
	"airouter/internal/domain"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/opencode"
	"airouter/internal/xaigrant"
)

// Portable config formats. API keys are exported in PLAINTEXT so the config can
// be moved between instances with different encryption secrets. Treat exported
// files as secrets. Access keys cannot be exported (only their hashes exist),
// so they are intentionally omitted.

type portableProvider struct {
	Name     string `json:"name"`
	BaseURL  string `json:"base_url"`
	APIKey   string `json:"api_key"`
	Protocol string `json:"protocol"`
	// AuthScheme is the effective credential header. Export always writes the
	// resolved value (never empty); import also accepts "" or "default" as an
	// alias for the protocol's scheme (see Provider.Auth).
	AuthScheme string `json:"auth_scheme"`
	// AuthMethod selects apikey vs oauth. Export always writes the resolved value;
	// import also accepts "" or "default" as an alias for apikey (see
	// Provider.Method).
	AuthMethod string `json:"auth_method"`
	// ReasoningDialect is optional. Export writes the effective canonical dialect.
	// Omitted/empty on import keeps the protocol default; aliases are accepted.
	ReasoningDialect string             `json:"reasoning_dialect,omitempty"`
	OAuth            *domain.OAuthCreds `json:"oauth,omitempty"`
	Archived         bool               `json:"archived,omitempty"`
	// Tags is optional. Export omits an empty list. Missing tags on import
	// become empty and replace any existing tags on upsert.
	Tags []string `json:"tags,omitempty"`
}

type portableTarget struct {
	Provider      string `json:"provider"` // provider name, not id, for portability
	UpstreamModel string `json:"upstream_model"`
	Disabled      bool   `json:"disabled,omitempty"`
}

type portableCombo struct {
	Name     string           `json:"name"`
	Strategy string           `json:"strategy,omitempty"`
	Targets  []portableTarget `json:"targets,omitempty"`

	// Legacy single-target fields, accepted on import for backward compatibility.
	Provider      string `json:"provider,omitempty"`
	UpstreamModel string `json:"upstream_model,omitempty"`
}

// resolveTargets returns the combo's targets, folding the legacy single-provider
// fields into one target when the new targets array is absent.
func (pc portableCombo) resolveTargets() []portableTarget {
	if len(pc.Targets) > 0 {
		return pc.Targets
	}
	if pc.Provider != "" {
		return []portableTarget{{Provider: pc.Provider, UpstreamModel: pc.UpstreamModel}}
	}
	return nil
}

type portableConfig struct {
	Version   int                `json:"version"`
	Providers []portableProvider `json:"providers"`
	Combos    []portableCombo    `json:"combos"`
}

// ErrInvalidExportSelection reports a custom export request that cannot be
// satisfied exactly: no selection, an unknown ID, or a selected combo whose
// target providers were not selected. The wrapped text names the missing
// metadata and is safe to show in the dashboard.
var ErrInvalidExportSelection = errors.New("invalid export selection")

// ExportCatalog is the metadata shown in the custom export form. It never reads
// or decrypts credential columns.
type ExportCatalog struct {
	Providers []ExportProviderOption
	Combos    []ExportComboOption
}

type ExportProviderOption struct {
	ID       int64
	Name     string
	Archived bool
}

type ExportComboOption struct {
	ID           int64
	Name         string
	Dependencies []ExportDependency
	// Targetless means the combo has no targets and import would reject it.
	Targetless bool
}

type ExportDependency struct {
	Name     string
	Disabled bool
}

func (s *Store) Export(ctx context.Context, w io.Writer) error {
	providers, err := s.ListProviders(ctx)
	if err != nil {
		return err
	}
	combos, err := s.ListCombos(ctx)
	if err != nil {
		return err
	}
	return writePortableConfig(w, buildPortableConfig(providers, combos))
}

func buildPortableConfig(providers []*domain.Provider, combos []*domain.Combo) portableConfig {
	cfg := portableConfig{Version: 1}
	for _, p := range providers {
		pp := portableProvider{
			Name: p.Name, BaseURL: p.BaseURL, APIKey: p.APIKey, Protocol: string(p.Protocol),
			AuthScheme: string(p.Auth()), AuthMethod: string(p.Method()),
			ReasoningDialect: string(p.Reasoning()), Archived: p.Archived, Tags: p.Tags,
		}
		if p.Method() == domain.AuthOAuth {
			pp.OAuth = p.OAuthCreds
		} else if cfg := portableKiroAPIKeyConfig(p); cfg != nil {
			pp.OAuth = cfg
		}
		cfg.Providers = append(cfg.Providers, pp)
	}
	for _, c := range combos {
		pc := portableCombo{Name: c.Name, Strategy: string(c.Strategy)}
		for _, t := range c.Targets {
			pc.Targets = append(pc.Targets, portableTarget{
				Provider: t.Provider.Name, UpstreamModel: t.UpstreamModel, Disabled: !t.Enabled,
			})
		}
		cfg.Combos = append(cfg.Combos, pc)
	}
	return cfg
}

func writePortableConfig(w io.Writer, cfg portableConfig) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(cfg)
}

// ExportCatalog returns the provider names and combo dependencies shown in the
// settings form. The query deliberately omits api_key and oauth_creds so
// opening Settings does not decrypt credentials for display.
func (s *Store) ExportCatalog(ctx context.Context) (*ExportCatalog, error) {
	providers, err := s.exportProviderOptions(ctx)
	if err != nil {
		return nil, err
	}
	combos, err := s.exportComboOptions(ctx)
	if err != nil {
		return nil, err
	}
	return &ExportCatalog{Providers: providers, Combos: combos}, nil
}

func (s *Store) exportProviderOptions(ctx context.Context) ([]ExportProviderOption, error) {
	rows, err := s.db.QueryContext(ctx, "SELECT id, name, archived FROM providers ORDER BY name")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportProviderOption
	for rows.Next() {
		var p ExportProviderOption
		if err := rows.Scan(&p.ID, &p.Name, &p.Archived); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) exportComboOptions(ctx context.Context) ([]ExportComboOption, error) {
	const q = `
SELECT c.id, c.name, p.name, t.enabled
FROM combos c
LEFT JOIN combo_targets t ON t.combo_id = c.id
LEFT JOIN providers p ON p.id = t.provider_id
ORDER BY c.name, t.position, t.id`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []ExportComboOption
	var current *ExportComboOption
	for rows.Next() {
		var comboID int64
		var comboName string
		var depName sql.NullString
		var enabled sql.NullBool
		if err := rows.Scan(&comboID, &comboName, &depName, &enabled); err != nil {
			return nil, err
		}
		if current == nil || current.ID != comboID {
			out = append(out, ExportComboOption{ID: comboID, Name: comboName})
			current = &out[len(out)-1]
		}
		if depName.Valid {
			current.Dependencies = append(current.Dependencies, ExportDependency{
				Name: depName.String, Disabled: enabled.Valid && !enabled.Bool,
			})
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i := range out {
		out[i].Targetless = len(out[i].Dependencies) == 0
	}
	return out, nil
}

// ExportSelection writes a portable config containing exactly the selected
// provider instances and combos. A selected combo must include every provider
// referenced by its targets, including disabled targets; the selection is never
// widened and target lists are never trimmed. Credentials are decrypted only
// for selected providers.
func (s *Store) ExportSelection(ctx context.Context, w io.Writer, providerIDs, comboIDs []int64) error {
	providerIDs, err := normalizeExportSelectionIDs("provider", providerIDs)
	if err != nil {
		return err
	}
	comboIDs, err = normalizeExportSelectionIDs("combo", comboIDs)
	if err != nil {
		return err
	}
	if len(providerIDs) == 0 && len(comboIDs) == 0 {
		return fmt.Errorf("%w: select at least one provider or combo", ErrInvalidExportSelection)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	providers, err := s.selectedExportProviders(ctx, tx, providerIDs)
	if err != nil {
		return err
	}
	providerByID := make(map[int64]*domain.Provider, len(providers))
	for _, p := range providers {
		providerByID[p.ID] = p
	}
	for _, id := range providerIDs {
		if _, ok := providerByID[id]; !ok {
			return fmt.Errorf("%w: provider ID %d is not available; refresh the settings page and select again", ErrInvalidExportSelection, id)
		}
	}

	combos, err := s.selectedExportCombos(ctx, tx, comboIDs, providerByID)
	if err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	return writePortableConfig(w, buildPortableConfig(providers, combos))
}

func normalizeExportSelectionIDs(kind string, ids []int64) ([]int64, error) {
	seen := make(map[int64]bool, len(ids))
	out := make([]int64, 0, len(ids))
	for _, id := range ids {
		if id <= 0 {
			return nil, fmt.Errorf("%w: %s IDs must be positive integers", ErrInvalidExportSelection, kind)
		}
		if seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out, nil
}

func exportIDPlaceholders(n int) string {
	return strings.TrimSuffix(strings.Repeat("?,", n), ",")
}

func exportIDArgs(ids []int64) []any {
	args := make([]any, len(ids))
	for i, id := range ids {
		args[i] = id
	}
	return args
}

func (s *Store) selectedExportProviders(ctx context.Context, ex executor, ids []int64) ([]*domain.Provider, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	q := "SELECT " + providerCols + " FROM providers WHERE id IN (" + exportIDPlaceholders(len(ids)) + ") ORDER BY name"
	rows, err := ex.QueryContext(ctx, q, exportIDArgs(ids)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*domain.Provider
	for rows.Next() {
		p, err := s.scanProvider(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

func (s *Store) selectedExportCombos(ctx context.Context, ex executor, ids []int64, providersByID map[int64]*domain.Provider) ([]*domain.Combo, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	q := "SELECT id, name, strategy FROM combos WHERE id IN (" + exportIDPlaceholders(len(ids)) + ") ORDER BY name"
	rows, err := ex.QueryContext(ctx, q, exportIDArgs(ids)...)
	if err != nil {
		return nil, err
	}
	var out []*domain.Combo
	byID := make(map[int64]*domain.Combo, len(ids))
	for rows.Next() {
		var c domain.Combo
		if err := rows.Scan(&c.ID, &c.Name, &c.Strategy); err != nil {
			rows.Close()
			return nil, err
		}
		out = append(out, &c)
		byID[c.ID] = &c
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	if err := rows.Close(); err != nil {
		return nil, err
	}
	for _, id := range ids {
		if _, ok := byID[id]; !ok {
			return nil, fmt.Errorf("%w: combo ID %d is not available; refresh the settings page and select again", ErrInvalidExportSelection, id)
		}
	}

	const targetQuery = `
SELECT t.combo_id, t.provider_id, p.name, t.upstream_model, t.enabled
FROM combo_targets t JOIN providers p ON p.id = t.provider_id
WHERE t.combo_id IN (`
	targetRows, err := ex.QueryContext(ctx, targetQuery+exportIDPlaceholders(len(ids))+")"+
		" ORDER BY t.combo_id, t.position, t.id", exportIDArgs(ids)...)
	if err != nil {
		return nil, err
	}
	defer targetRows.Close()
	missing := make(map[int64][]string)
	missingSeen := make(map[int64]map[string]bool)
	for targetRows.Next() {
		var comboID, providerID int64
		var providerName, upstreamModel string
		var enabled bool
		if err := targetRows.Scan(&comboID, &providerID, &providerName, &upstreamModel, &enabled); err != nil {
			return nil, err
		}
		c, ok := byID[comboID]
		if !ok {
			continue
		}
		provider, ok := providersByID[providerID]
		if !ok {
			if missingSeen[comboID] == nil {
				missingSeen[comboID] = make(map[string]bool)
			}
			if !missingSeen[comboID][providerName] {
				missingSeen[comboID][providerName] = true
				missing[comboID] = append(missing[comboID], fmt.Sprintf("%q", providerName))
			}
			provider = &domain.Provider{ID: providerID, Name: providerName}
		}
		c.Targets = append(c.Targets, domain.ComboTarget{
			ProviderID: providerID, UpstreamModel: upstreamModel, Enabled: enabled, Provider: provider,
		})
	}
	if err := targetRows.Err(); err != nil {
		return nil, err
	}
	for _, c := range out {
		if len(c.Targets) == 0 {
			return nil, fmt.Errorf("%w: combo %q has no targets; add a target before exporting it", ErrInvalidExportSelection, c.Name)
		}
		if names := missing[c.ID]; len(names) > 0 {
			return nil, fmt.Errorf("%w: combo %q also requires these providers selected: %s", ErrInvalidExportSelection, c.Name, strings.Join(names, ", "))
		}
	}
	return out, nil
}

// portableKiroAPIKeyConfig copies only the token-less Kiro settings that an
// API-key provider stores in the OAuth credential container. Tokens, client
// registration, and unrelated OAuth settings are dropped even if a stale import
// left them in that container. Other protocols do not export this container.
func portableKiroAPIKeyConfig(p *domain.Provider) *domain.OAuthCreds {
	if p == nil || p.Protocol != domain.ProtocolKiro || p.OAuthCreds == nil {
		return nil
	}
	c := p.OAuthCreds
	out := &domain.OAuthCreds{
		ProfileArn:        c.ProfileArn,
		Region:            c.Region,
		KiroAuth:          c.KiroAuth,
		KiroIDP:           c.KiroIDP,
		KiroContentOptOut: c.KiroContentOptOut,
		KiroAgentMode:     c.KiroAgentMode,
		KiroTransport:     c.KiroTransport,
		KiroDiscovery:     c.KiroDiscovery,
	}
	if out.ProfileArn == "" && out.Region == "" && out.KiroAuth == "" && out.KiroIDP == "" &&
		!out.KiroContentOptOut && out.KiroAgentMode == "" && out.KiroTransport == "" && out.KiroDiscovery == "" {
		return nil
	}
	return out
}

// ImportSummary reports the outcome of an Import: per-entity counts plus one
// entry per skipped/failed row. A single bad row no longer aborts the import;
// only read/decode/transactions errors return a non-nil error.
type ImportSummary struct {
	ProvidersCreated int
	ProvidersUpdated int
	CombosCreated    int
	CombosUpdated    int
	// Failures holds human-readable "name: reason" entries for skipped rows.
	Failures []string
}

// Total returns the number of entities successfully imported.
func (s *ImportSummary) Total() int {
	return s.ProvidersCreated + s.ProvidersUpdated + s.CombosCreated + s.CombosUpdated
}

// Import upserts providers and combos by name. Existing entries with the same
// name are updated; others are created. It does not delete anything.
//
// The whole import runs in a single transaction: either every importable row
// commits together or (on a transaction/read/decode error) nothing does, so a
// failure can no longer leave providers imported but combos missing. Bad rows
// (invalid protocol, unknown provider reference, ...) are skipped and recorded
// in the returned summary rather than aborting the rest.
func (s *Store) Import(ctx context.Context, r io.Reader) (*ImportSummary, error) {
	var cfg portableConfig
	if err := json.NewDecoder(r).Decode(&cfg); err != nil {
		return nil, fmt.Errorf("decode config: %w", err)
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()

	sum := &ImportSummary{}

	existingProviders, err := s.listProviders(ctx, tx)
	if err != nil {
		return nil, err
	}
	byName := map[string]*domain.Provider{}
	for _, p := range existingProviders {
		byName[p.Name] = p
	}

	for _, pp := range cfg.Providers {
		if fail := s.importProvider(ctx, tx, pp, byName, sum); fail != "" {
			sum.Failures = append(sum.Failures, fail)
		}
	}

	existingCombos, err := s.listCombos(ctx, tx)
	if err != nil {
		return nil, err
	}
	comboByName := map[string]*domain.Combo{}
	for _, c := range existingCombos {
		comboByName[c.Name] = c
	}

	for _, pc := range cfg.Combos {
		if fail := s.importCombo(ctx, tx, pc, byName, comboByName, sum); fail != "" {
			sum.Failures = append(sum.Failures, fail)
		}
	}

	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit import: %w", err)
	}
	return sum, nil
}

// importProvider validates and upserts one provider inside the import tx.
// Returns a non-empty failure string (recorded, not fatal) when the row is
// rejected; on success it bumps the summary counter.
func (s *Store) importProvider(ctx context.Context, ex executor, pp portableProvider, byName map[string]*domain.Provider, sum *ImportSummary) string {
	proto := domain.Protocol(pp.Protocol)
	if !proto.Valid() {
		return fmt.Sprintf("provider %q: invalid protocol %q", pp.Name, pp.Protocol)
	}
	// "", "default" mean the protocol's sensible scheme; any other non-scheme
	// value is rejected. The alias is expanded to a concrete value below.
	auth := domain.AuthScheme(pp.AuthScheme)
	if auth == "default" {
		auth = ""
	}
	if auth != "" && !auth.Valid() {
		return fmt.Sprintf("provider %q: invalid auth_scheme %q", pp.Name, pp.AuthScheme)
	}
	// "", "default" mean apikey; only apikey/oauth are accepted.
	method := domain.AuthMethod(pp.AuthMethod)
	if method == "default" {
		method = ""
	}
	if method != "" && !method.Valid() {
		return fmt.Sprintf("provider %q: invalid auth_method %q", pp.Name, pp.AuthMethod)
	}
	if method == domain.AuthOAuth && pp.OAuth == nil {
		return fmt.Sprintf("provider %q: auth_method oauth requires oauth credentials", pp.Name)
	}
	dialect, ok := domain.ParseReasoningDialect(pp.ReasoningDialect)
	if !ok {
		return fmt.Sprintf("provider %q: invalid reasoning_dialect %q", pp.Name, pp.ReasoningDialect)
	}
	tags, err := domain.NormalizeTags(pp.Tags)
	if err != nil {
		return fmt.Sprintf("provider %q: %v", pp.Name, err)
	}
	if cur, ok := byName[pp.Name]; ok {
		cur.BaseURL, cur.APIKey, cur.Protocol = pp.BaseURL, pp.APIKey, proto
		cur.AuthScheme, cur.AuthMethod, cur.OAuthCreds, cur.Archived = auth, method, pp.OAuth, pp.Archived
		cur.ReasoningDialect = dialect
		cur.Tags = tags
		cur.AuthScheme = cur.Auth()   // expand the default alias to a concrete scheme
		cur.AuthMethod = cur.Method() // expand the default alias to a concrete method
		if err := opencode.ValidateConsoleImport(cur); err != nil {
			return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
		}
		if err := grokbuild.ValidateProvider(cur); err != nil {
			return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
		}
		if err := rotateImportedCodexGrant(cur); err != nil {
			return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
		}
		if err := rotateImportedXAIGrant(cur); err != nil {
			return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
		}
		if err := s.updateProvider(ctx, ex, cur); err != nil {
			return fmt.Sprintf("provider %q: %v", pp.Name, err)
		}
		sum.ProvidersUpdated++
		return ""
	}
	np := &domain.Provider{
		Name: pp.Name, BaseURL: pp.BaseURL, APIKey: pp.APIKey, Protocol: proto,
		AuthScheme: auth, AuthMethod: method, OAuthCreds: pp.OAuth, Archived: pp.Archived,
		ReasoningDialect: dialect, Tags: tags,
	}
	np.AuthScheme = np.Auth()   // expand the default alias to a concrete scheme
	np.AuthMethod = np.Method() // expand the default alias to a concrete method
	if err := opencode.ValidateConsoleImport(np); err != nil {
		return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
	}
	if err := grokbuild.ValidateProvider(np); err != nil {
		return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
	}
	if err := rotateImportedCodexGrant(np); err != nil {
		return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
	}
	if err := rotateImportedXAIGrant(np); err != nil {
		return fmt.Sprintf("provider %q: %s", pp.Name, err.Error())
	}
	if err := s.createProvider(ctx, ex, np); err != nil {
		return fmt.Sprintf("provider %q: %v", pp.Name, err)
	}
	byName[np.Name] = np
	sum.ProvidersCreated++
	return ""
}

// importCombo validates and upserts one combo inside the import tx; see
// importProvider for the failure-string contract.
func (s *Store) importCombo(ctx context.Context, ex executor, pc portableCombo, byName map[string]*domain.Provider, comboByName map[string]*domain.Combo, sum *ImportSummary) string {
	var targets []domain.ComboTarget
	for _, pt := range pc.resolveTargets() {
		prov, ok := byName[pt.Provider]
		if !ok {
			return fmt.Sprintf("combo %q references unknown provider %q", pc.Name, pt.Provider)
		}
		targets = append(targets, domain.ComboTarget{
			ProviderID: prov.ID, UpstreamModel: pt.UpstreamModel, Enabled: !pt.Disabled,
		})
	}
	if len(targets) == 0 {
		return fmt.Sprintf("combo %q has no targets", pc.Name)
	}
	strategy := domain.ComboStrategy(pc.Strategy)
	if strategy == "" {
		strategy = domain.StrategyFailover
	}
	if !strategy.Valid() {
		return fmt.Sprintf("combo %q: invalid strategy %q", pc.Name, pc.Strategy)
	}
	if cur, ok := comboByName[pc.Name]; ok {
		cur.Strategy, cur.Targets = strategy, targets
		if err := s.updateCombo(ctx, ex, cur); err != nil {
			return fmt.Sprintf("combo %q: %v", pc.Name, err)
		}
		sum.CombosUpdated++
		return ""
	}
	nc := &domain.Combo{Name: pc.Name, Strategy: strategy, Targets: targets}
	if err := s.createCombo(ctx, ex, nc); err != nil {
		return fmt.Sprintf("combo %q: %v", pc.Name, err)
	}
	comboByName[nc.Name] = nc
	sum.CombosCreated++
	return ""
}

// rotateImportedCodexGrant discards a portable generation. An imported id is
// not a local login and must not keep ciphertext affinity. Tokens stay.
func rotateImportedCodexGrant(p *domain.Provider) error {
	if p == nil || p.Protocol != domain.ProtocolOpenAICodex || p.Method() != domain.AuthOAuth || p.OAuthCreds == nil {
		return nil
	}
	return codexgrant.Rotate(p.OAuthCreds)
}

// rotateImportedXAIGrant discards a portable generation for the public xAI
// grant. Tokens and transport stay.
func rotateImportedXAIGrant(p *domain.Provider) error {
	if p == nil || !xaigrant.IsGrant(p.OAuthCreds) {
		return nil
	}
	return xaigrant.Rotate(p.OAuthCreds)
}
