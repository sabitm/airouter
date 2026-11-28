package proxy

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"net/http"
	"strings"
	"sync"
	"time"

	"airouter/internal/codexgrant"
	"airouter/internal/domain"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/responses"
	"airouter/internal/proxy/thinking"
	"airouter/internal/xaigrant"
)

const (
	responsesReplayDigestVersion = "airouter-responses-source-v1"
	responsesReplayTTL           = 24 * time.Hour
	responsesReplayMaxRecords    = 8192
	responsesReplayMaxScope      = 2048
	responsesReplayMaxInputItems = 4096
	responsesReplayMaxObserved   = 1024
	// responsesReplayCipherKind domain-separates a cipher-only reasoning
	// identity from an item that also has a provider id.
	responsesReplayCipherKind = "reasoning-cipher"
)

var errResponsesReplayUnavailable = errors.New("responses replay source unavailable")

// responsesReplayBinding is the complete destination identity for one source
// record. A digest match is useful only when every field still agrees.
type responsesReplayBinding struct {
	Scope      string
	ComboID    int64
	Protocol   domain.Protocol
	ProviderID int64
	Generation string
	Account    string
	Endpoint   string
	RouteModel string
	WireModel  string
}

type responsesReplayRecord struct {
	binding  responsesReplayBinding
	expires  time.Time
	conflict bool
}

// responsesReplayRegistry stores only keyed digests and destination metadata.
// It never stores prompts, ciphertext, summaries, or credentials.
type responsesReplayRegistry struct {
	key        [32]byte
	mu         sync.Mutex
	records    map[[32]byte]responsesReplayRecord
	now        func() time.Time
	maxRecords int
	maxScope   int
}

func newResponsesReplayRegistry() *responsesReplayRegistry {
	var key [32]byte
	if _, err := rand.Read(key[:]); err != nil {
		panic("proxy: generate Responses replay key: " + err.Error())
	}
	return &responsesReplayRegistry{
		key:        key,
		records:    make(map[[32]byte]responsesReplayRecord),
		now:        time.Now,
		maxRecords: responsesReplayMaxRecords,
		maxScope:   responsesReplayMaxScope,
	}
}

func (r *responsesReplayRegistry) digest(scope string, comboID int64, id string, cipher *string) [32]byte {
	return r.digestItem(scope, comboID, "reasoning", id, cipher)
}

// digestItem scopes one provider-owned item identity by kind. Tool and message
// ids use an absent ciphertext marker so they can never alias a reasoning
// ciphertext record.
func (r *responsesReplayRegistry) digestItem(scope string, comboID int64, kind, id string, cipher *string) [32]byte {
	mac := hmac.New(sha256.New, r.key[:])
	writeReplayString(mac, responsesReplayDigestVersion)
	writeReplayString(mac, scope)
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(comboID))
	_, _ = mac.Write(raw[:])
	writeReplayString(mac, kind)
	writeReplayString(mac, id)
	if cipher == nil {
		_, _ = mac.Write([]byte{0})
	} else {
		_, _ = mac.Write([]byte{1})
		writeReplayString(mac, *cipher)
	}
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

type replayStringWriter interface {
	Write([]byte) (int, error)
}

func writeReplayString(w replayStringWriter, s string) {
	var raw [8]byte
	binary.BigEndian.PutUint64(raw[:], uint64(len(s)))
	_, _ = w.Write(raw[:])
	_, _ = w.Write([]byte(s))
}

func (r *responsesReplayRegistry) expireLocked(now time.Time) {
	for d, rec := range r.records {
		if !now.Before(rec.expires) {
			delete(r.records, d)
		}
	}
}

func (r *responsesReplayRegistry) countScopeLocked(scope string) int {
	n := 0
	for _, rec := range r.records {
		if rec.binding.Scope == scope {
			n++
		}
	}
	return n
}

func (r *responsesReplayRegistry) evictOldestLocked(scope string) {
	var oldest [32]byte
	var at time.Time
	found := false
	for d, rec := range r.records {
		if scope != "" && rec.binding.Scope != scope {
			continue
		}
		if !found || rec.expires.Before(at) {
			oldest, at, found = d, rec.expires, true
		}
	}
	if found {
		delete(r.records, oldest)
	}
}

func (r *responsesReplayRegistry) record(d [32]byte, binding responsesReplayBinding) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now == nil {
		r.now = time.Now
	}
	now := r.now()
	r.expireLocked(now)
	if existing, ok := r.records[d]; ok {
		// A second owner makes the identity ambiguous. The first owner is kept
		// for diagnostics, but neither can authorize a replay before expiry.
		if existing.binding != binding {
			existing.conflict = true
			r.records[d] = existing
		}
		// A repeated digest never extends the fixed lifetime.
		return
	}
	maxScope := r.maxScope
	if maxScope <= 0 {
		maxScope = responsesReplayMaxScope
	}
	maxRecords := r.maxRecords
	if maxRecords <= 0 {
		maxRecords = responsesReplayMaxRecords
	}
	for r.countScopeLocked(binding.Scope) >= maxScope {
		r.evictOldestLocked(binding.Scope)
	}
	for len(r.records) >= maxRecords {
		r.evictOldestLocked("")
	}
	r.records[d] = responsesReplayRecord{binding: binding, expires: now.Add(responsesReplayTTL)}
}

func (r *responsesReplayRegistry) match(d [32]byte, binding responsesReplayBinding) bool {
	if r == nil {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.now == nil {
		r.now = time.Now
	}
	rec, ok := r.records[d]
	if !ok {
		return false
	}
	if !r.now().Before(rec.expires) {
		delete(r.records, d)
		return false
	}
	return !rec.conflict && rec.binding == binding
}

func (r *responsesReplayRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.records)
}

type responsesReplayPlan struct {
	scope    string
	comboID  int64
	registry *responsesReplayRegistry
}

type responsesReplayPlanKey struct{}

func withResponsesReplayPlan(ctx context.Context, plan *responsesReplayPlan) context.Context {
	if plan == nil {
		return ctx
	}
	return context.WithValue(ctx, responsesReplayPlanKey{}, plan)
}

func responsesReplayPlanFrom(ctx context.Context) *responsesReplayPlan {
	plan, _ := ctx.Value(responsesReplayPlanKey{}).(*responsesReplayPlan)
	return plan
}

type stagedResponsesIdentity struct {
	key       [32]byte
	digest    [32]byte
	hasCipher bool
	conflict  bool
}

type responsesReplayAttempt struct {
	plan *responsesReplayPlan
	bind responsesReplayBinding
	// sourceBound is false for an eligible request whose destination binding
	// could not be verified. Such an attempt still projects opaque state, but
	// it never matches or records a source.
	sourceBound bool
	mu          sync.Mutex
	// stage is keyed by the kind-scoped id-only digest. Values hold only the
	// full HMAC digest, never the provider id or ciphertext.
	stage    map[[32]byte]stagedResponsesIdentity
	overflow bool
	// nativeDone is the last authoritative output_item.done identity keyed by
	// output index. The terminal output array must agree before enrollment.
	nativeDone       map[int]stagedResponsesIdentity
	nativeByID       map[[32]byte]stagedResponsesIdentity
	nativeIDIndex    map[[32]byte]int
	nativeConflict   map[int]bool
	nativeIDConflict map[[32]byte]bool
	// nativeTerminalSeen and nativeFinal hold the first accepted native SSE
	// terminal output. A later terminal must match it exactly or the whole
	// attempt declines enrollment. nativeFinal is bounded like the other maps.
	nativeTerminalSeen     bool
	nativeTerminalConflict bool
	nativeFinal            map[int]stagedResponsesIdentity
	irTerminal             bool
	irTerminalDigest       [32]byte
	committed              bool
}

type responsesReplayAttemptKey struct{}

func withResponsesReplayAttempt(ctx context.Context, attempt *responsesReplayAttempt) context.Context {
	if attempt == nil {
		return ctx
	}
	return context.WithValue(ctx, responsesReplayAttemptKey{}, attempt)
}

func responsesReplayAttemptFrom(ctx context.Context) *responsesReplayAttempt {
	attempt, _ := ctx.Value(responsesReplayAttemptKey{}).(*responsesReplayAttempt)
	return attempt
}

func (a *responsesReplayAttempt) matchesItem(kind, id string, cipher *string) bool {
	if a == nil || a.plan == nil || a.plan.registry == nil || !a.sourceBound {
		return false
	}
	if id == "" {
		if kind != "reasoning" || cipher == nil || *cipher == "" {
			return false
		}
		d := a.plan.registry.digestItem(a.plan.scope, a.plan.comboID, responsesReplayCipherKind, "", cipher)
		return a.plan.registry.match(d, a.bind)
	}
	return a.plan.registry.match(a.plan.registry.digestItem(a.plan.scope, a.plan.comboID, kind, id, cipher), a.bind)
}

func (a *responsesReplayAttempt) matchesReasoning(id string, cipher *string) bool {
	return a.matchesItem("reasoning", id, cipher)
}

func (a *responsesReplayAttempt) matchesToolID(id string) bool {
	return a.matchesItem("function_call", id, nil)
}

// identity computes the kind-scoped id-only key and full identity digest. The
// id-only key binds an index association even when a later authoritative
// frame supplies ciphertext.
func (a *responsesReplayAttempt) identity(kind, id string, cipher *string) (key, digest [32]byte, hasCipher, ok bool) {
	if a == nil || a.plan == nil || a.plan.registry == nil {
		return [32]byte{}, [32]byte{}, false, false
	}
	if id == "" {
		// A nonempty ciphertext is the only identity a cipher-only reasoning
		// item can prove. It never anchors a tool or message item.
		if kind != "reasoning" || cipher == nil || *cipher == "" {
			return [32]byte{}, [32]byte{}, false, false
		}
		key = a.plan.registry.digestItem(a.plan.scope, a.plan.comboID, responsesReplayCipherKind, "", cipher)
		return key, key, true, true
	}
	key = a.plan.registry.digestItem(a.plan.scope, a.plan.comboID, kind, id, nil)
	digest = key
	if cipher != nil {
		digest = a.plan.registry.digestItem(a.plan.scope, a.plan.comboID, kind, id, cipher)
		hasCipher = true
	}
	return key, digest, hasCipher, true
}

func mergeStagedIdentity(existing, next stagedResponsesIdentity) (merged stagedResponsesIdentity, conflict, replace bool) {
	if existing.hasCipher && next.hasCipher && existing.digest != next.digest {
		return existing, true, false
	}
	if existing.hasCipher && !next.hasCipher {
		return existing, true, false
	}
	if !existing.hasCipher && next.hasCipher {
		return next, false, true
	}
	return existing, false, false
}

func (a *responsesReplayAttempt) stageItem(id string, kind string, cipher *string) {
	if a == nil || !a.sourceBound {
		return
	}
	key, digest, hasCipher, ok := a.identity(kind, id, cipher)
	if !ok {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stageLocked(key, stagedResponsesIdentity{key: key, digest: digest, hasCipher: hasCipher})
}

func (a *responsesReplayAttempt) stageReasoning(id string, cipher *string) {
	a.stageItem(id, "reasoning", cipher)
}

func (a *responsesReplayAttempt) commit() {
	a.commitDelivered(context.Background())
}

// commitDelivered records staged identities only after the caller delivered the
// successful terminal result and no cancellation is observable. A successful
// writer call or flush is not proof that the end client received the bytes:
// Flusher.Flush has no error return and the transport may still fail later.
func (a *responsesReplayAttempt) commitDelivered(ctx context.Context) {
	if a == nil || a.plan == nil || a.plan.registry == nil || !a.sourceBound || ctx == nil || ctx.Err() != nil {
		return
	}
	a.mu.Lock()
	if a.committed {
		a.mu.Unlock()
		return
	}
	a.committed = true
	stage := a.stage
	overflow := a.overflow
	terminalConflict := a.nativeTerminalConflict
	a.stage = nil
	a.mu.Unlock()
	if overflow || terminalConflict {
		return
	}
	for _, item := range stage {
		if ctx.Err() != nil {
			return
		}
		if item.conflict {
			continue
		}
		a.plan.registry.record(item.digest, a.bind)
	}
}

func responsesReplayUnavailableResult() attemptResult {
	return terminal(http.StatusBadGateway, "responses replay source unavailable", "api_error")
}

func mapResponsesReplayErr(err error) (attemptResult, bool) {
	if errors.Is(err, errResponsesReplayUnavailable) {
		return responsesReplayUnavailableResult(), true
	}
	return attemptResult{}, false
}

func responsesReplayRouteModel(model string) string {
	return thinking.StripSuffix(strings.TrimSpace(model))
}

func responsesReplayProfile(t domain.ComboTarget) bool {
	if t.Provider == nil {
		return false
	}
	switch t.Provider.Protocol {
	case domain.ProtocolGrokBuild:
		return grokbuild.Involved(t.Provider) && t.Provider.Method() == domain.AuthOAuth
	case domain.ProtocolOpenAIResponses:
		return xaigrant.Official(t.Provider) && xaigrant.IsWireModel(responsesReplayRouteModel(t.UpstreamModel))
	case domain.ProtocolOpenAICodex:
		return responsesReplayCodexProfile(t.Provider)
	default:
		return false
	}
}

// responsesReplayCodexProfile admits only the official Codex OAuth recipe on
// the fixed ChatGPT Codex endpoint. Account and generation completeness are
// separate binding checks so a legacy grant can still project readable state.
func responsesReplayCodexProfile(provider *domain.Provider) bool {
	if provider == nil || provider.Archived ||
		provider.Protocol != domain.ProtocolOpenAICodex ||
		provider.Method() != domain.AuthOAuth {
		return false
	}
	if _, ok := codexgrant.NormalizeEndpoint(provider.BaseURL); !ok {
		return false
	}
	return codexgrant.IsGrant(provider.OAuthCreds)
}

func responsesReplayProfiles(targets []domain.ComboTarget) bool {
	if len(targets) == 0 {
		return false
	}
	for _, t := range targets {
		if !responsesReplayProfile(t) {
			return false
		}
	}
	return true
}

func responsesReplayPartialBindingFor(provider *domain.Provider, scope string, comboID int64, routeModel, wireModel string) (responsesReplayBinding, bool) {
	if provider == nil || provider.ID == 0 || provider.Archived || scope == "" || comboID == 0 {
		return responsesReplayBinding{}, false
	}
	wireModel = strings.TrimSpace(wireModel)
	if wireModel == "" || provider.Method() != domain.AuthOAuth || provider.OAuthCreds == nil {
		return responsesReplayBinding{}, false
	}
	creds := provider.OAuthCreds
	switch provider.Protocol {
	case domain.ProtocolGrokBuild:
		if !grokbuild.Involved(provider) || !creds.GrokBuildAuth {
			return responsesReplayBinding{}, false
		}
		return responsesReplayBinding{
			Scope: scope, ComboID: comboID, Protocol: provider.Protocol, ProviderID: provider.ID,
			Generation: strings.TrimSpace(creds.GrokBuildConnection),
			Account:    strings.TrimSpace(creds.UserID),
			Endpoint:   grokbuild.BaseURL + grokbuild.ResponsesPath,
			RouteModel: routeModel, WireModel: wireModel,
		}, true
	case domain.ProtocolOpenAIResponses:
		// A legacy grant without a generation is still an eligible profile. A
		// missing binding degrades to safe projection instead of falling back.
		if !xaigrant.Official(provider) || !xaigrant.IsWireModel(wireModel) {
			return responsesReplayBinding{}, false
		}
		endpoint, ok := xaigrant.NormalizeEndpoint(provider.BaseURL)
		if !ok {
			return responsesReplayBinding{}, false
		}
		return responsesReplayBinding{
			Scope: scope, ComboID: comboID, Protocol: provider.Protocol, ProviderID: provider.ID,
			Generation: strings.TrimSpace(creds.XAIGrantGeneration),
			Account:    xaigrant.Principal(creds),
			Endpoint:   endpoint + "/responses",
			RouteModel: routeModel, WireModel: wireModel,
		}, true
	case domain.ProtocolOpenAICodex:
		// Missing account or generation cannot prove ownership. The attempt
		// projects readable history and never enrolls until the OAuth resolver
		// has established a complete binding.
		if !responsesReplayCodexProfile(provider) {
			return responsesReplayBinding{}, false
		}
		endpoint, ok := codexgrant.NormalizeEndpoint(provider.BaseURL)
		if !ok {
			return responsesReplayBinding{}, false
		}
		return responsesReplayBinding{
			Scope: scope, ComboID: comboID, Protocol: provider.Protocol, ProviderID: provider.ID,
			Generation: strings.TrimSpace(creds.CodexGrantGeneration),
			Account:    strings.TrimSpace(creds.AccountID),
			Endpoint:   endpoint + "/responses",
			RouteModel: routeModel, WireModel: wireModel,
		}, true
	default:
		return responsesReplayBinding{}, false
	}
}

func responsesReplayBindingFor(provider *domain.Provider, scope string, comboID int64, routeModel, wireModel string) (responsesReplayBinding, bool) {
	bind, ok := responsesReplayPartialBindingFor(provider, scope, comboID, routeModel, wireModel)
	if !ok {
		return responsesReplayBinding{}, false
	}
	creds := provider.OAuthCreds
	switch bind.Protocol {
	case domain.ProtocolGrokBuild:
		if bind.Generation == "" || bind.Account == "" {
			return responsesReplayBinding{}, false
		}
		return bind, true
	case domain.ProtocolOpenAIResponses:
		if bind.Generation == "" || bind.Account == "" || strings.TrimSpace(creds.AccessToken) == "" {
			return responsesReplayBinding{}, false
		}
		return bind, true
	case domain.ProtocolOpenAICodex:
		if bind.Generation == "" || bind.Account == "" || strings.TrimSpace(creds.AccessToken) == "" {
			return responsesReplayBinding{}, false
		}
		return bind, true
	default:
		return responsesReplayBinding{}, false
	}
}

// buildResponsesReplayPlan enables the policy only after every structurally
// compatible target is a supported profile. Legacy public xAI grants get the
// existing conditional generation initializer; no bulk migration is done.
func (p *Proxy) buildResponsesReplayPlan(ctx context.Context, req *responsesReplayRequest, targets []domain.ComboTarget) (*responsesReplayPlan, []domain.ComboTarget, bool) {
	if p == nil || req == nil || !responsesReplayProfiles(targets) {
		return nil, targets, false
	}
	updated := make([]domain.ComboTarget, len(targets))
	copy(updated, targets)
	for i := range updated {
		t := &updated[i]
		if t.Provider == nil || t.Provider.Protocol != domain.ProtocolOpenAIResponses || t.Provider.OAuthCreds == nil {
			continue
		}
		if strings.TrimSpace(t.Provider.OAuthCreds.XAIGrantGeneration) != "" || p.oauth == nil {
			continue
		}
		creds, err := p.oauth.EnsureXAIGeneration(ctx, t.Provider)
		if err != nil || creds == nil {
			// The attempt still runs in scoped degraded mode. It projects only
			// readable state and never records a source.
			continue
		}
		cp := *t.Provider
		cp.OAuthCreds = creds
		t.Provider = &cp
	}
	return &responsesReplayPlan{scope: req.scope, comboID: req.comboID, registry: p.responsesReplay}, updated, true
}

func (p *Proxy) responsesReplayAttemptFor(ctx context.Context, provider *domain.Provider, upstreamModel, wireModel string) (*responsesReplayAttempt, bool, error) {
	plan := responsesReplayPlanFrom(ctx)
	if plan == nil {
		return nil, false, nil
	}
	if !responsesReplayProfile(domain.ComboTarget{Provider: provider, UpstreamModel: upstreamModel}) {
		return nil, true, errResponsesReplayUnavailable
	}
	bind, ok := responsesReplayBindingFor(provider, plan.scope, plan.comboID, strings.TrimSpace(upstreamModel), wireModel)
	if ok && plan.registry != nil {
		return &responsesReplayAttempt{plan: plan, bind: bind, sourceBound: true}, true, nil
	}
	partial, ok := responsesReplayPartialBindingFor(provider, plan.scope, plan.comboID, strings.TrimSpace(upstreamModel), wireModel)
	if !ok {
		return nil, true, errResponsesReplayUnavailable
	}
	return &responsesReplayAttempt{plan: plan, bind: partial}, true, nil
}

// testResponsesReplayResolved, when set, runs after token resolution and before
// the native guard compares the send binding. Production leaves it nil.
var testResponsesReplayResolved func(*domain.Provider)

func (p *Proxy) guardResponsesReplay(ctx context.Context, provider *domain.Provider, requestURL string, body []byte) error {
	attempt := responsesReplayAttemptFrom(ctx)
	if attempt == nil {
		return nil
	}
	if testResponsesReplayResolved != nil {
		testResponsesReplayResolved(provider)
	}
	if !attempt.sourceBound {
		if !responsesReplayPartialProviderMatches(provider, attempt.bind, requestURL, reqModelFromBody(body)) {
			return errResponsesReplayUnavailable
		}
		return nil
	}
	bind := attempt.bind
	if !responsesReplayProviderMatches(provider, bind, requestURL, reqModelFromBody(body)) {
		return errResponsesReplayUnavailable
	}
	if p == nil || p.store == nil {
		return errResponsesReplayUnavailable
	}
	live, err := p.store.GetProvider(ctx, bind.ProviderID)
	if err != nil || live == nil {
		return errResponsesReplayUnavailable
	}
	if !responsesReplayProviderMatches(live, bind, requestURL, reqModelFromBody(body)) {
		return errResponsesReplayUnavailable
	}
	if provider.ID != live.ID || provider.APIKey == "" || provider.APIKey != live.OAuthCreds.AccessToken {
		return errResponsesReplayUnavailable
	}
	if provider.OAuthCreds == nil || provider.OAuthCreds.AccessToken != live.OAuthCreds.AccessToken {
		return errResponsesReplayUnavailable
	}
	return nil
}

// responsesReplayPartialProviderMatches verifies only the fixed host, protocol
// profile, and final wire model. It is used when no account/generation binding
// exists: no opaque state is sent, so no source equality can be checked.
func responsesReplayPartialProviderMatches(provider *domain.Provider, bind responsesReplayBinding, requestURL, wireModel string) bool {
	if provider == nil || provider.ID != bind.ProviderID || provider.Archived || provider.Method() != domain.AuthOAuth || provider.OAuthCreds == nil {
		return false
	}
	if strings.TrimSpace(wireModel) != bind.WireModel {
		return false
	}
	creds := provider.OAuthCreds
	switch bind.Protocol {
	case domain.ProtocolGrokBuild:
		return provider.Protocol == domain.ProtocolGrokBuild &&
			grokbuild.Involved(provider) && creds.GrokBuildAuth &&
			strings.TrimRight(requestURL, "/") == strings.TrimRight(bind.Endpoint, "/")
	case domain.ProtocolOpenAIResponses:
		if provider.Protocol != domain.ProtocolOpenAIResponses || !xaigrant.Official(provider) {
			return false
		}
		endpoint, ok := xaigrant.NormalizeEndpoint(provider.BaseURL)
		return ok && endpoint+"/responses" == bind.Endpoint && xaigrant.IsStandardResponsesURL(requestURL)
	case domain.ProtocolOpenAICodex:
		if !responsesReplayCodexProfile(provider) {
			return false
		}
		endpoint, ok := codexgrant.NormalizeEndpoint(provider.BaseURL)
		return ok && endpoint+"/responses" == bind.Endpoint && codexgrant.IsStandardResponsesURL(requestURL)
	default:
		return false
	}
}

func responsesReplayProviderMatches(provider *domain.Provider, bind responsesReplayBinding, requestURL, wireModel string) bool {
	if provider == nil || provider.ID != bind.ProviderID || provider.Archived || provider.Method() != domain.AuthOAuth || provider.OAuthCreds == nil {
		return false
	}
	if strings.TrimSpace(wireModel) != bind.WireModel {
		return false
	}
	creds := provider.OAuthCreds
	switch bind.Protocol {
	case domain.ProtocolGrokBuild:
		return provider.Protocol == domain.ProtocolGrokBuild &&
			grokbuild.Involved(provider) && creds.GrokBuildAuth &&
			strings.TrimSpace(creds.GrokBuildConnection) == bind.Generation &&
			strings.TrimSpace(creds.UserID) == bind.Account &&
			strings.TrimRight(requestURL, "/") == strings.TrimRight(bind.Endpoint, "/")
	case domain.ProtocolOpenAIResponses:
		if provider.Protocol != domain.ProtocolOpenAIResponses || !xaigrant.Eligible(provider) {
			return false
		}
		if strings.TrimSpace(creds.XAIGrantGeneration) != bind.Generation || xaigrant.Principal(creds) != bind.Account {
			return false
		}
		endpoint, ok := xaigrant.NormalizeEndpoint(provider.BaseURL)
		return ok && endpoint+"/responses" == bind.Endpoint && xaigrant.IsStandardResponsesURL(requestURL)
	case domain.ProtocolOpenAICodex:
		if provider.Protocol != domain.ProtocolOpenAICodex || !codexgrant.Eligible(provider) {
			return false
		}
		if strings.TrimSpace(creds.CodexGrantGeneration) != bind.Generation ||
			strings.TrimSpace(creds.AccountID) != bind.Account {
			return false
		}
		endpoint, ok := codexgrant.NormalizeEndpoint(provider.BaseURL)
		return ok && endpoint+"/responses" == bind.Endpoint && codexgrant.IsStandardResponsesURL(requestURL)
	default:
		return false
	}
}

func responsesReplayNoRedirect(base *http.Client) *http.Client {
	if base == nil {
		return nil
	}
	clone := *base
	clone.CheckRedirect = func(*http.Request, []*http.Request) error {
		return errResponsesReplayUnavailable
	}
	return &clone
}

// responsesReplayWireModelFor returns the model the final upstream body will
// carry. Codex strips a recognized hyphen effort suffix unless explicit
// thinking makes the finalizer write the prepared model verbatim.
func responsesReplayWireModelFor(req *ir.Request, backend codec, provider *domain.Provider) string {
	if req == nil {
		return ""
	}
	model := strings.TrimSpace(req.Model)
	if backend.id != codexCodec.id || provider == nil {
		return model
	}
	if provider.Reasoning() == domain.ReasoningNone || thinking.FromIR(req.Thinking) != nil {
		return model
	}
	return responses.CodexWireModel(model)
}
