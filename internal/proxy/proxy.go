// Package proxy implements the bidirectional inference proxy: it accepts
// requests on an OpenAI or Anthropic ingress endpoint, resolves the requested
// combo to an upstream provider, translates the payload to the provider's
// protocol when they differ, forwards it, and translates the response back.
package proxy

import (
	"crypto/rand"
	"encoding/hex"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"airouter/internal/domain"
	"airouter/internal/kirocatalog"
	"airouter/internal/oauth"
	"airouter/internal/proxy/anthropic"
	"airouter/internal/proxy/antigravity"
	"airouter/internal/proxy/claudecode"
	"airouter/internal/proxy/cursor"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/kiro"
	"airouter/internal/proxy/openai"
	"airouter/internal/proxy/opencode"
	"airouter/internal/proxy/qoder"
	"airouter/internal/proxy/responses"
	"airouter/internal/proxy/sse"
	"airouter/internal/store"
)

// streamEncoder renders IR stream events into an ingress-format SSE stream.
type streamEncoder interface {
	Encode(ev ir.StreamEvent, w *sse.Writer) error
	// EncodeError writes a terminal in-stream error frame for the ingress format.
	// Callers must not Encode or Close after it.
	EncodeError(w *sse.Writer, message, errType string) error
	Close(w *sse.Writer) error
}

// codec bundles the translation directions plus error rendering and the upstream
// request path for one wire format. It covers both unary and streaming.
//
// id identifies the wire format for the passthrough decision: a request passes
// through only when the ingress and backend ids match. protocol selects the
// backend codec from a provider's protocol. Ingress-only formats (responses)
// share a protocol with a backend but have a distinct id, so they never pass
// through and always translate.
type codec struct {
	id             string
	protocol       domain.Protocol
	decodeRequest  func([]byte) (*ir.Request, error)
	encodeRequest  func(*ir.Request) ([]byte, error)
	decodeResponse func([]byte) (*ir.Response, error)
	encodeResponse func(*ir.Response) ([]byte, error)
	encodeError    func(message, errType string) []byte
	upstreamPath   string // appended to the provider base URL when this is the backend

	decodeStream func(io.Reader, func(ir.StreamEvent) error) error
	// decodeStreamDuplex, when set, marks the backend's upstream stream as
	// bidi (Connect over HTTP/2): the request body stays writable while the
	// response is decoded, and writeFrame sends additional unframed client
	// messages upstream (Cursor AgentService context/KV replies). Mutually
	// exclusive with decodeStream; the transport sends from a pipe.
	decodeStreamDuplex func(io.Reader, func([]byte) error, func(ir.StreamEvent) error) error

	newStreamEncoder func(model string) streamEncoder

	// streamOnly marks a backend whose upstream returns only a stream, even for a
	// non-streaming client request: the proxy sends with the stream Accept and
	// collects the events back into a unary response. Codex and Kiro set this.
	streamOnly bool
	// streamAccept overrides the Accept header sent on a streaming upstream
	// request. Empty means text/event-stream; Kiro sets the binary EventStream
	// media type. Ignored when this codec is an ingress.
	streamAccept string
	image        *imageCodec
}

var openaiCodec = codec{
	id:               "oai-chat",
	protocol:         domain.ProtocolOpenAI,
	decodeRequest:    openai.DecodeRequest,
	encodeRequest:    openai.EncodeRequest,
	decodeResponse:   openai.DecodeResponse,
	encodeResponse:   openai.EncodeResponse,
	encodeError:      openai.EncodeError,
	upstreamPath:     "/chat/completions",
	decodeStream:     openai.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return openai.NewStreamEncoder(model) },
}

var anthropicCodec = codec{
	id:               "anth-msg",
	protocol:         domain.ProtocolAnthropic,
	decodeRequest:    anthropic.DecodeRequest,
	encodeRequest:    anthropic.EncodeRequest,
	decodeResponse:   anthropic.DecodeResponse,
	encodeResponse:   anthropic.EncodeResponse,
	encodeError:      anthropic.EncodeError,
	upstreamPath:     "/messages",
	decodeStream:     anthropic.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return anthropic.NewStreamEncoder(model) },
}

// responsesCodec is bidirectional: ingress when a client calls /v1/responses,
// and backend when a provider's protocol is openai-responses. Its id differs
// from oai-chat, so a Responses request to a Chat-Completions provider still
// translates; a Responses request to a Responses provider passes through.
var responsesCodec = codec{
	id:               "oai-responses",
	protocol:         domain.ProtocolOpenAIResponses,
	decodeRequest:    responses.DecodeRequest,
	encodeRequest:    responses.EncodeRequest,
	decodeResponse:   responses.DecodeResponse,
	encodeResponse:   responses.EncodeResponse,
	encodeError:      responses.EncodeError,
	upstreamPath:     "/responses",
	decodeStream:     responses.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return responses.NewStreamEncoder(model) },
}

// codexCodec is the ChatGPT-backend Codex provider: same Responses wire format
// as responsesCodec, but the request encoder enforces the Codex envelope
// (store=false, effort suffix, default instructions) and the proxy injects the
// Codex-CLI identity headers. Its id differs from oai-responses so a Responses
// request to a Codex provider still translates through the Codex encoder rather
// than passing through.
var codexCodec = codec{
	id:               "oai-codex",
	protocol:         domain.ProtocolOpenAICodex,
	decodeRequest:    responses.DecodeRequest,
	encodeRequest:    responses.EncodeCodexRequest,
	decodeResponse:   responses.DecodeResponse,
	encodeResponse:   responses.EncodeResponse,
	encodeError:      responses.EncodeError,
	upstreamPath:     "/responses",
	decodeStream:     responses.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return responses.NewStreamEncoder(model) },
	streamOnly:       true,
}

// kiroCodec is the AWS CodeWhisperer-backed Kiro backend. It is backend-only
// (no ingress route and no decodeRequest): every request translates through the
// IR. The upstream returns a binary AWS EventStream, so it is stream-only and
// its streaming Accept differs from the SSE default. There is no unary response
// decoder; unary client requests are collected from the stream.
// kiro-runtime is a distinct opt-in transport. It is not selected by BaseURL.
var kiroCodec = codec{
	id:            "kiro",
	protocol:      domain.ProtocolKiro,
	encodeRequest: kiro.EncodeRequest,
	upstreamPath:  kiro.UpstreamPath,
	decodeStream:  kiro.DecodeStream,
	streamOnly:    true,
	streamAccept:  kiro.EventStreamAccept,
}

var kiroRuntimeCodec = codec{
	id:            "kiro-runtime",
	protocol:      domain.ProtocolKiro,
	encodeRequest: kiro.EncodeRuntimeRequest,
	upstreamPath:  kiro.RuntimeUpstreamPath,
	decodeStream:  kiro.DecodeStream,
	streamOnly:    true,
	streamAccept:  kiro.EventStreamAccept,
}

func kiroBackendCodec(provider *domain.Provider) codec {
	if kiro.UseRuntime(kiro.IdentityFromProvider(provider)) {
		return kiroRuntimeCodec
	}
	return kiroCodec
}

// qoderCodec is the Qoder backend: COSY-signed WAF-encoded chat, SSE-only.
// Backend-only; every request translates through the IR. Unary clients collect
// from the stream. Device tokens do not refresh.
var qoderCodec = codec{
	id:            "qoder",
	protocol:      domain.ProtocolQoder,
	encodeRequest: qoder.EncodeRequest,
	upstreamPath:  qoder.UpstreamPath,
	decodeStream:  qoder.DecodeStream,
	streamOnly:    true,
}

// antigravityCodec is Google Antigravity / Cloud Code: Gemini-in-envelope chat,
// SSE-only. Backend-only; every request translates through the IR.
var antigravityCodec = codec{
	id:            "antigravity",
	protocol:      domain.ProtocolAntigravity,
	encodeRequest: antigravity.EncodeRequest,
	upstreamPath:  antigravity.UpstreamPathStream,
	decodeStream:  antigravity.DecodeStream,
	streamOnly:    true,
}

// cursorCodec is the Cursor backend: agent.v1.AgentService/Run Connect-RPC
// protobuf chat (the endpoint Cursor's CLI and current IDE use; ChatService is
// retired for non-Pro accounts), stream-only and bidi — the upstream asks for
// context/KV replies mid-stream over the still-open request body. Backend-only;
// every request translates through the IR. Auth is an OAuth token + stable
// machine id.
var cursorCodec = codec{
	id:            "cursor",
	protocol:      domain.ProtocolCursor,
	encodeRequest: cursor.EncodeAgentRequest,
	upstreamPath:  cursor.AgentRunURL,
	decodeStreamDuplex: func(r io.Reader, write func([]byte) error, emit func(ir.StreamEvent) error) error {
		return cursor.DecodeAgentStreamTools(nil, r, write, emit)
	},
	streamOnly:   true,
	streamAccept: cursor.StreamAccept,
}

// claudeCodeCodec is the Claude Code CLI backend: Anthropic Messages wire
// format spoken with the pinned CLI profile. It reuses the anthropic encoder
// for the base body. Billing, system identity, and metadata are applied per
// send after token resolution. Its id differs from anth-msg so Anthropic
// ingress never passes through. Anthropic Messages supports unary and SSE, so
// it is not stream-only. Official fidelity does not mean proxy use is supported.
var claudeCodeCodec = codec{
	id:               "claude-code",
	protocol:         domain.ProtocolClaudeCode,
	decodeRequest:    anthropic.DecodeRequest,
	encodeRequest:    anthropic.EncodeRequestClaudeCode,
	decodeResponse:   claudecode.DecodeResponse,
	encodeResponse:   anthropic.EncodeResponse,
	encodeError:      anthropic.EncodeError,
	upstreamPath:     claudecode.UpstreamPath,
	decodeStream:     claudecode.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return anthropic.NewStreamEncoder(model) },
}

// opencodeChatCodec is the opencode.ai Zen backend for most models: the
// standard OpenAI Chat Completions wire format spoken with the opencode client
// fingerprint. Its id differs from oai-chat so an OpenAI ingress request still
// translates (through finalizeEncodedBody and the reasoning-echo patch) rather
// than passing through raw.
var opencodeChatCodec = codec{
	id:               "opencode-chat",
	protocol:         domain.ProtocolOpencode,
	decodeRequest:    openai.DecodeRequest,
	encodeRequest:    openai.EncodeRequest,
	decodeResponse:   openai.DecodeResponse,
	encodeResponse:   openai.EncodeResponse,
	encodeError:      openai.EncodeError,
	upstreamPath:     opencode.ChatPath,
	decodeStream:     openai.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return openai.NewStreamEncoder(model) },
}

// opencodeResponsesCodec is the opencode.ai backend for @ai-sdk/openai models
// (Responses-only upstream): the standard Responses wire format plus the
// muse-spark normalization applied in prepareUpstreamRequest. Its id differs
// from oai-responses so a Responses ingress request still translates.
var opencodeResponsesCodec = codec{
	id:               "opencode-responses",
	protocol:         domain.ProtocolOpencode,
	decodeRequest:    responses.DecodeRequest,
	encodeRequest:    responses.EncodeRequest,
	decodeResponse:   responses.DecodeResponse,
	encodeResponse:   responses.EncodeResponse,
	encodeError:      responses.EncodeError,
	upstreamPath:     opencode.ResponsesPath,
	decodeStream:     responses.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return responses.NewStreamEncoder(model) },
}

// grokBuildCodec is the Grok Build subscription backend. The wire is Responses,
// but the id is distinct so an oai-responses ingress never passes through.
// store=false and stream=true are applied in encode. The official sampler also
// sets reasoning.summary from model config. This pass does not, because that
// config is not in the account catalog payload used here.
var grokBuildCodec = codec{
	id:             "grok-build",
	protocol:       domain.ProtocolGrokBuild,
	decodeRequest:  responses.DecodeRequest,
	encodeRequest:  grokbuild.EncodeRequest,
	decodeResponse: responses.DecodeResponse,
	encodeResponse: responses.EncodeResponse,
	encodeError:    responses.EncodeError,
	upstreamPath:   grokbuild.ResponsesPath,
	streamOnly:     true,
	// Withhold a function item until its native id arrives, or a terminal
	// snapshot or EOF proves the id is absent. Standard Responses does not.
	decodeStream:     responses.DecodeStreamAwaitingItemID,
	newStreamEncoder: func(model string) streamEncoder { return responses.NewStreamEncoder(model) },
}

// opencodeMessagesCodec is the opencode.ai backend for @ai-sdk/anthropic models.
// Its id differs from anth-msg so an Anthropic ingress request still translates.
var opencodeMessagesCodec = codec{
	id:               "opencode-messages",
	protocol:         domain.ProtocolOpencode,
	decodeRequest:    anthropic.DecodeRequest,
	encodeRequest:    anthropic.EncodeRequest,
	decodeResponse:   anthropic.DecodeResponse,
	encodeResponse:   anthropic.EncodeResponse,
	encodeError:      anthropic.EncodeError,
	upstreamPath:     opencode.MessagesPath,
	decodeStream:     anthropic.DecodeStream,
	newStreamEncoder: func(model string) streamEncoder { return anthropic.NewStreamEncoder(model) },
}

func opencodeCodecFor(baseURL, model string) codec {
	switch opencode.Endpoint(opencode.Tier(baseURL), model) {
	case opencode.EndpointResponses:
		return opencodeResponsesCodec
	case opencode.EndpointMessages:
		return opencodeMessagesCodec
	default:
		return opencodeChatCodec
	}
}

func backendCodec(p domain.Protocol, model string) codec {
	return backendCodecForProvider(p, nil, model)
}

func backendCodecFor(p domain.Protocol, baseURL, model string) codec {
	return backendCodecForProvider(p, &domain.Provider{BaseURL: baseURL, Protocol: p}, model)
}

func backendCodecForProvider(p domain.Protocol, provider *domain.Provider, model string) codec {
	baseURL := ""
	if provider != nil {
		baseURL = provider.BaseURL
	}
	switch p {
	case domain.ProtocolAnthropic:
		return anthropicCodec
	case domain.ProtocolOpenAIResponses:
		return responsesCodec
	case domain.ProtocolOpenAICodex:
		return codexCodec
	case domain.ProtocolKiro:
		return kiroBackendCodec(provider)
	case domain.ProtocolQoder:
		return qoderCodec
	case domain.ProtocolAntigravity:
		return antigravityCodec
	case domain.ProtocolCursor:
		return cursorCodec
	case domain.ProtocolClaudeCode:
		return claudeCodeCodec
	case domain.ProtocolGrokBuild:
		return grokBuildCodec
	case domain.ProtocolOpencode:
		c := opencodeCodecFor(baseURL, model)
		// Free Zen models are stream-only. The shared codec values stay false so
		// a paid model on the same codec is not forced onto the collector.
		if opencode.NeedsFreeTier(baseURL, model) {
			c.streamOnly = true
		}
		return c
	default:
		return openaiCodec
	}
}

type Proxy struct {
	store *store.Store
	// oauth resolves the effective upstream bearer token for oauth providers,
	// refreshing access tokens as needed. apikey providers pass through unchanged.
	oauth *oauth.Service
	// client bounds unary requests; streamClient has no total timeout so long
	// SSE streams are governed by the request context instead.
	client       *http.Client
	streamClient *http.Client
	// baseUnaryClient and baseStreamClient are the clients built in New. A
	// caller that replaces client or streamClient (tests inject capture and
	// redirect transports) is detected by pointer inequality and wins verbatim,
	// so the OpenCode free-tier TLS client below never bypasses injection.
	baseUnaryClient  *http.Client
	baseStreamClient *http.Client
	// freeTierClient speaks the OpenCode free-tier TLS fingerprint for official
	// free-model inference POSTs only. It has no total timeout: stream lifetime
	// is governed by the request context.
	freeTierClient *http.Client
	logger         *slog.Logger
	// kiroCatalog resolves live Kiro model capabilities. It is not a global cache.
	kiroCatalog *kirocatalog.Service

	// rr holds per-combo round-robin counters, keyed by combo id. In-memory only:
	// the rotation resets on restart, which is acceptable for load spreading.
	rrMu sync.Mutex
	rr   map[int64]uint64

	// bo holds per-provider failover backoff state, keyed by provider id. A
	// provider that fails over (before committing any bytes) is deferred behind
	// healthy providers for an exponentially growing number of subsequent requests,
	// so a persistently failing target (e.g. out of balance) is not retried first
	// on every request. Keyed by provider, not combo target, because a provider's
	// health is shared across every combo it appears in. In-memory only: it resets
	// on restart.
	boMu sync.Mutex
	bo   map[int64]*backoffState

	// opencodeNonce namespaces OpenCode fallback session ids for this Proxy.
	// It is generated in New so instances and process restarts do not share
	// Zen/public first-turn ids. Explicit client sessions ignore it.
	opencodeNonce string
	// opencodeSessions maps free-tier client and fallback keys to generated
	// native session ids. Restart and LRU eviction reset generated affinity.
	// Paid and probe resolution does not use it.
	opencodeSessions *opencode.SessionMap

	// responsesReplay is the process-local, bounded digest registry for native
	// Responses reasoning provenance. It never stores prompt or ciphertext bytes.
	responsesReplay *responsesReplayRegistry

	// qoderQueuePolicy overrides Qoder queue-recovery timing for tests. The
	// zero value uses production defaults (see qoderQueueDefaults). Read-only
	// while requests run; tests set it before serving.
	qoderQueuePolicy qoderQueuePolicy
}

// backoffState tracks a provider's consecutive pre-commit failures and the number
// of subsequent requests for which it should still be deferred behind healthy
// targets. skips is consumed one credit per request that resolves the combo.
type backoffState struct {
	failures int
	skips    int
}

const (
	// A provider's first failure defers it for backoffBaseSkips requests, doubling
	// per consecutive failure up to backoffMaxSkips.
	backoffBaseSkips = 2
	backoffMaxSkips  = 256
	// backoffShiftCap bounds the exponent so base<<shift cannot overflow int; the
	// result is clamped to backoffMaxSkips well before this anyway.
	backoffShiftCap = 30
)

// New builds a Proxy with its own oauth.Service. logger may be nil (falls back
// to slog.Default). Prefer a component=proxy logger from the server constructor
// so attrs stay consistent. HAR capture is request-pinned via TraceInfo.HAR set
// by server middleware.
func New(s *store.Store, logger *slog.Logger) *Proxy {
	return NewWithOAuth(s, logger, nil)
}

// NewWithOAuth builds a Proxy that uses oauthSvc for token resolution. A nil
// oauthSvc constructs a new service from s, matching New. Production injects
// the process-wide service so proxy and dashboard coalesce refreshes together.
func NewWithOAuth(s *store.Store, logger *slog.Logger, oauthSvc *oauth.Service) *Proxy {
	return NewWithDeps(s, logger, oauthSvc, nil)
}

// NewWithDeps builds a Proxy with optional shared services. A nil oauthSvc or
// catalog constructs an isolated service, matching NewWithOAuth. Production
// injects the process-wide services so proxy and dashboard share them.
func NewWithDeps(s *store.Store, logger *slog.Logger, oauthSvc *oauth.Service, catalog *kirocatalog.Service) *Proxy {
	if logger == nil {
		logger = slog.Default()
	}
	if oauthSvc == nil {
		oauthSvc = oauth.New(s)
	}
	if catalog == nil {
		catalog = kirocatalog.New(nil)
	}
	nonce, err := newOpencodeNonce()
	if err != nil {
		panic("proxy: generate OpenCode session nonce: " + err.Error())
	}
	baseUnary := &http.Client{Timeout: 5 * time.Minute}
	baseStream := &http.Client{}
	return &Proxy{
		store:            s,
		oauth:            oauthSvc,
		client:           baseUnary,
		streamClient:     baseStream,
		baseUnaryClient:  baseUnary,
		baseStreamClient: baseStream,
		freeTierClient:   opencode.NewFreeTierClient(),
		logger:           logger,
		kiroCatalog:      catalog,
		rr:               map[int64]uint64{},
		bo:               map[int64]*backoffState{},
		opencodeNonce:    nonce,
		opencodeSessions: opencode.NewSessionMap(opencode.SessionMapCapacity),
		responsesReplay:  newResponsesReplayRegistry(),
	}
}

func newOpencodeNonce() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}

// nextRoundRobin returns the starting target index for a round-robin combo with
// n targets, advancing the per-combo counter so successive requests rotate.
func (p *Proxy) nextRoundRobin(comboID int64, n int) int {
	if n <= 1 {
		return 0
	}
	p.rrMu.Lock()
	i := p.rr[comboID]
	p.rr[comboID] = i + 1
	p.rrMu.Unlock()
	return int(i % uint64(n))
}

// providerBackedOff reports whether a provider should be deferred behind healthy
// targets for this request, consuming one skip credit when it is. Consuming here
// means each call represents one request's worth of deferral, so a provider
// penalized for N skips is deferred for exactly the next N requests that consult
// it, after which it becomes eligible again (and is re-probed).
func (p *Proxy) providerBackedOff(providerID int64) bool {
	p.boMu.Lock()
	defer p.boMu.Unlock()
	st, ok := p.bo[providerID]
	if !ok || st.skips <= 0 {
		return false
	}
	st.skips--
	return true
}

// penalizeProvider records a failover for a provider, setting the number of
// subsequent requests it is deferred for exponentially with the consecutive
// failure count (backoffBaseSkips * 2^(n-1), clamped to backoffMaxSkips). Called
// when an attempt fails before committing bytes.
func (p *Proxy) penalizeProvider(providerID int64) {
	p.boMu.Lock()
	defer p.boMu.Unlock()
	st := p.bo[providerID]
	if st == nil {
		st = &backoffState{}
		p.bo[providerID] = st
	}
	st.failures++
	shift := st.failures - 1
	if shift > backoffShiftCap {
		shift = backoffShiftCap
	}
	n := backoffBaseSkips << uint(shift)
	if n > backoffMaxSkips || n <= 0 {
		n = backoffMaxSkips
	}
	st.skips = n
}

// clearBackoff resets a provider's penalty state after a committed success, so a
// recovered provider is immediately eligible again.
func (p *Proxy) clearBackoff(providerID int64) {
	p.boMu.Lock()
	delete(p.bo, providerID)
	p.boMu.Unlock()
}

// Mount registers the proxy ingress endpoints. Each is mounted under both the
// canonical /v1 prefix and a bare path: clients disagree on whether the base URL
// already includes /v1 (the Anthropic SDK hardcodes /v1/messages, while model
// discovery appends a bare /models), so accepting both spares the user from
// guessing which prefix to put in the provider URL.
func (p *Proxy) Mount(mux *http.ServeMux) {
	serve := func(c codec) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) { p.serve(w, r, c) }
	}
	routes := []struct {
		method, path string
		handler      http.HandlerFunc
	}{
		{"POST", "/chat/completions", serve(openaiCodec)},
		{"POST", "/messages", serve(anthropicCodec)},
		{"POST", "/responses", serve(responsesCodec)},
		{"POST", "/images/generations", serve(imagesCodec)},
		{"POST", "/images/edits", serve(imagesEditsCodec)},
		{"GET", "/models", p.handleModels},
	}
	for _, rt := range routes {
		mux.HandleFunc(rt.method+" /v1"+rt.path, rt.handler)
		mux.HandleFunc(rt.method+" "+rt.path, rt.handler)
	}
}
