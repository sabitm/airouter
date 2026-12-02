// Package ir defines the canonical intermediate representation that every wire
// format (OpenAI chat completions, Anthropic messages, and later OpenAI
// responses) decodes into and encodes out of. Translating N formats through one
// IR keeps the converter count linear instead of quadratic.
package ir

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
)

type Role string

const (
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
)

type BlockType string

const (
	BlockText      BlockType = "text"
	BlockReasoning BlockType = "reasoning"
	// BlockRedactedReasoning is Anthropic redacted_thinking. It is a distinct
	// block, not a flag on BlockReasoning, because it has no readable text and
	// must not be projected as ordinary reasoning.
	BlockRedactedReasoning BlockType = "redacted_reasoning"
	BlockImage             BlockType = "image"
	BlockFile              BlockType = "file"
	BlockToolUse           BlockType = "tool_use"
	BlockToolResult        BlockType = "tool_result"
	// BlockServer is a provider-owned Anthropic block. AnthropicServer holds
	// the original object. Other codecs must not project it as text.
	BlockServer BlockType = "server"
)

// Image holds an image from exactly one source: inline base64 Data, a remote
// URL, or a provider-owned ID. Filename is not carried. ID is scoped to the
// provider that issued it and is not portable across codec IDs.
type Image struct {
	URL       string
	MediaType string
	Data      string // base64, no data-URI prefix
	ID        string // provider-owned image/file id; not portable across protocols
}

// File holds a non-image attachment. Exactly one source is normally present:
// Data (raw base64 payload, no data-URI prefix), URL, or a provider-owned ID.
// Filename and MediaType are metadata and may accompany any source form.
type File struct {
	Filename  string
	MediaType string
	Data      string // base64, no data-URI prefix
	URL       string
	ID        string // provider-owned file id; not portable across protocols
}

// CacheControl is one caller-supplied Anthropic prompt-cache hint. Type is
// always "ephemeral"; TTL is "" when the caller did not state one, otherwise
// "5m" or "1h". Scope is "" or "global". It is request intent only, never
// response or usage data. Codecs that have no marker slot drop it. Only the
// Claude Code prepare step synthesizes a marker, and only when the caller
// stated no cache policy. EvictOnComplete carries the verified
// evict_on_complete extension: nil means the caller omitted it or sent JSON
// null, and a non-nil pointer preserves an explicit false exactly like an
// explicit true. A synthesized default anchor never sets it.
type CacheControl struct {
	Type  string
	TTL   string
	Scope string
	// EvictOnComplete is nil for absent or null; true and false are explicit
	// caller policy. Presence, not truth, is the distinction that must survive
	// translation and re-preparation.
	EvictOnComplete *bool
}

// SystemBlock is one ordered Anthropic system text block. SystemBlocks exists
// only when the ingress system value is a block array; Request.System remains
// the flat concatenation every non-Anthropic consumer reads.
type SystemBlock struct {
	Text         string
	CacheControl *CacheControl
}

// ReasoningSummaryPart is one ordered summary part of an OpenAI Responses
// reasoning item. Empty parts are preserved because the part boundary is wire
// fidelity, not decoded meaning. Type is normally "summary_text".
type ReasoningSummaryPart struct {
	Type string
	Text string
}

// ResponsesReasoning is the provider-owned envelope of one OpenAI Responses
// reasoning item. It is set on a BlockReasoning that came from (or will be
// encoded as) exactly one reasoning item. ID and EncryptedContent are opaque,
// provider-scoped continuity state and are not portable across providers or
// models. EncryptedContent nil means absent or JSON null; a non-nil pointer
// preserves an explicit empty string. Status is empty when the source omitted
// it. Readable Summary text alone is portable.
type ResponsesReasoning struct {
	ID               string
	Summary          []ReasoningSummaryPart
	EncryptedContent *string
	Status           string
}

// ProviderState reports whether the item carries provider-owned continuity
// state that is unsafe to send to a different provider or model. Readable
// summary text alone does not require a preserving route.
func (r *ResponsesReasoning) ProviderState() bool {
	return r != nil && (r.ID != "" || r.EncryptedContent != nil)
}

// ReadableText returns the ordered summary text projection. Opaque item state
// is never part of the projection.
func (r *ResponsesReasoning) ReadableText() string {
	if r == nil {
		return ""
	}
	var b strings.Builder
	for _, p := range r.Summary {
		b.WriteString(p.Text)
	}
	return b.String()
}

// Clone returns a deep copy so retained snapshots cannot be mutated through
// the source pointer.
func (r *ResponsesReasoning) Clone() *ResponsesReasoning {
	if r == nil {
		return nil
	}
	out := &ResponsesReasoning{ID: r.ID, Status: r.Status}
	if r.Summary != nil {
		out.Summary = append([]ReasoningSummaryPart(nil), r.Summary...)
	}
	if r.EncryptedContent != nil {
		v := *r.EncryptedContent
		out.EncryptedContent = &v
	}
	return out
}

// Equal reports structural equality including an explicit empty encrypted
// string versus absent. It is used to dedup repeat snapshots.
func (r *ResponsesReasoning) Equal(other *ResponsesReasoning) bool {
	if r == nil || other == nil {
		return r == other
	}
	if r.ID != other.ID || r.Status != other.Status {
		return false
	}
	if (r.EncryptedContent == nil) != (other.EncryptedContent == nil) {
		return false
	}
	if r.EncryptedContent != nil && *r.EncryptedContent != *other.EncryptedContent {
		return false
	}
	if len(r.Summary) != len(other.Summary) {
		return false
	}
	for i := range r.Summary {
		if r.Summary[i] != other.Summary[i] {
			return false
		}
	}
	return true
}

// Citation is one validated Anthropic citation object attached to an ordinary
// text block. Raw preserves every caller/provider field; Type is the validated
// citation kind. It is never a client tool call.
type Citation struct {
	Type string
	Raw  json.RawMessage
}

// ContentBlock is a tagged union over the block kinds. Only the fields relevant
// to Type are meaningful.
type ContentBlock struct {
	Type BlockType

	Text  string // BlockText or BlockReasoning. Empty thinking text is valid.
	Image *Image // BlockImage
	File  *File  // BlockFile

	// Refusal is meaningful only on BlockText. True marks that text segment as
	// a model refusal, including an explicit empty refusal. A zero value is ordinary
	// text, so existing producers stay unchanged. Consecutive same-kind text may
	// merge; a marker change starts a new segment. Do not join mixed segments and
	// then label the whole message as a refusal.
	Refusal bool

	// Citations are provider-issued citation objects on BlockText. They are
	// read-only annotations, not tool calls. Other block kinds ignore them.
	Citations []Citation

	// CacheControl is an explicit caller cache marker. It is meaningful only on
	// request blocks the target format represents. Reasoning and redacted
	// reasoning never carry it.
	CacheControl *CacheControl

	// AnthropicSignature is the opaque Anthropic thinking signature. It is not
	// an OpenAI encrypted_content value or a Gemini thought signature. Empty
	// means the reasoning block is unsigned.
	AnthropicSignature string
	// RedactedData is the opaque Anthropic redacted_thinking data string.
	// Meaningful only on BlockRedactedReasoning.
	RedactedData string

	// ResponsesReasoning, when non-nil, marks a BlockReasoning that came from
	// one OpenAI Responses reasoning item. Text is the readable projection of
	// Summary. Encrypted bytes live only in EncryptedContent and must never be
	// copied to Text, AnthropicSignature, or RedactedData.
	ResponsesReasoning *ResponsesReasoning

	// AnthropicServer is a provider-owned Anthropic block that is not a custom
	// tool. Type is the wire block type (server_tool_use, tool_result variants,
	// tool_reference, compaction, and other known server blocks). Raw is the
	// original object. It is not portable to a non-Anthropic codec.
	AnthropicServer *AnthropicServerBlock

	// BlockToolUse: a model-issued call to a tool.
	ToolID    string
	ToolName  string
	ToolInput json.RawMessage
	// ResponsesItemID is the provider-owned Responses function_call item id
	// (fc_...), distinct from the caller-visible call_id in ToolID. Empty means
	// the source had no item id. Codecs that cannot represent it must not invent
	// one and must not copy it into ToolID.
	ResponsesItemID string

	// BlockToolResult: the caller's response to a prior tool use. Tool results
	// are normalized Anthropic-style: carried as blocks inside a user message.
	ToolUseID  string
	ToolResult []ContentBlock // typically a single text block
	IsError    bool
}

type Message struct {
	Role    Role
	Content []ContentBlock
}

// AnthropicServerBlock is one provider-owned Anthropic content block that
// cannot be represented as text or a custom tool call. Raw is the original
// JSON object. A non-Anthropic target must reject the request before send.
type AnthropicServerBlock struct {
	WireType string
	Raw      json.RawMessage
}

// TypeString returns the wire type, or "" for a nil block. It is used in
// payload-free error messages when a target cannot represent the block.
func (s *AnthropicServerBlock) TypeString() string {
	if s == nil {
		return ""
	}
	return s.WireType
}

type Tool struct {
	Name         string
	Description  string
	Parameters   json.RawMessage // JSON schema
	CacheControl *CacheControl
	// Strict requests strict schema enforcement. OpenAI and Responses emit
	// their native strict field. Cursor accepts the same custom tool but has
	// no strict flag, so the caller must not treat Cursor as enforcing it.
	// Nil means omitted; false is the default and may be omitted on the wire.
	Strict *bool
	// AnthropicTool is set for an Anthropic server or typed tool definition.
	// Nil means a custom function tool. A non-Anthropic target must reject a
	// non-empty server Type or an active provider-only control before send
	// rather than converting it to a custom tool. Explicit false controls are
	// equivalent to omission.
	AnthropicTool *AnthropicTool
}

// AnthropicTool is the provider-owned portion of an Anthropic tool definition.
// Type is empty for a custom tool and set for server tools (web_search_*,
// and other reserved types). EagerInput and DeferLoading are Anthropic-specific
// provider controls; a target that cannot honor a true value must reject the
// request before send. Raw is retained only for a verified server-tool object.
// Portable strict intent lives on Tool.Strict.
type AnthropicTool struct {
	Type           string
	EagerInput     *bool
	DeferLoading   *bool
	MaxUses        *int
	AllowedDomains []string
	BlockedDomains []string
	// Raw is retained only for a verified server-tool object. It is not an
	// unvalidated passthrough of unknown ingress fields.
	Raw json.RawMessage
}

type ToolChoiceType string

const (
	ToolChoiceAuto ToolChoiceType = "auto"
	ToolChoiceAny  ToolChoiceType = "any" // model must call some tool
	ToolChoiceTool ToolChoiceType = "tool"
	ToolChoiceNone ToolChoiceType = "none"
)

type ToolChoice struct {
	Type ToolChoiceType
	Name string // set when Type == ToolChoiceTool
	// DisableParallel is Anthropic tool_choice.disable_parallel_tool_use.
	// Nil means the caller omitted it.
	DisableParallel *bool
}

// ThinkingMode is the unified reasoning/thinking intent kind on a request.
type ThinkingMode string

const (
	ThinkingNone   ThinkingMode = "none"
	ThinkingAuto   ThinkingMode = "auto"
	ThinkingLevel  ThinkingMode = "level"
	ThinkingBudget ThinkingMode = "budget"
)

// ThinkingEnable is an independent enable or disable request. It is absent
// when the client did not state one. Intensity fields do not imply it.
type ThinkingEnable string

const (
	ThinkingEnableUnset    ThinkingEnable = ""
	ThinkingEnableEnabled  ThinkingEnable = "enabled"
	ThinkingEnableDisabled ThinkingEnable = "disabled"
)

// Thinking captures request-side reasoning effort. Nil on Request means the
// client expressed no intent; Mode none is an explicit intensity disable.
// Effort, Enable, and BudgetSet retain independent intent for schema-driven
// consumers. Existing writers keep Mode, Level, and Budget precedence.
type Thinking struct {
	Mode      ThinkingMode
	Level     string // minimal|low|medium|high|xhigh|max when Mode==level
	Budget    int    // token budget when Mode==budget
	Enable    ThinkingEnable
	Effort    string
	BudgetSet bool
	// Display is Anthropic thinking.display (omitted, summarized, or a
	// caller-supplied known value). Empty means the caller omitted it.
	Display string
}

type Request struct {
	Model  string
	System string
	// SystemBlocks preserves the ordered Anthropic system text blocks and their
	// explicit cache hints from a block-array ingress. It is nil for a string
	// system or a non-Anthropic ingress. The Anthropic encoder uses it only when
	// at least one hint survives and the concatenated text equals System.
	SystemBlocks  []SystemBlock
	Messages      []Message
	MaxTokens     int
	Temperature   *float64
	TopP          *float64
	StopSequences []string
	Stream        bool
	Tools         []Tool
	ToolChoice    *ToolChoice
	// ResponsesNativeTools is true when a Responses ingress carried a tool
	// definition or tool_choice the shared IR cannot represent. The original
	// body remains the source of truth, so only a native Responses target may
	// serve the request; translated targets must be filtered before send.
	ResponsesNativeTools bool
	Thinking             *Thinking
	// PromptCacheKey is the caller's explicit Responses prompt-cache key.
	// Nil means absent or null; a non-nil pointer preserves an explicit empty
	// string. It is body field intent, never session identity.
	PromptCacheKey *string
	// Store is the caller's explicit Responses store intent. Nil means absent
	// or null; a non-nil pointer preserves an explicit false. It is request
	// intent only, never a retention or privacy guarantee.
	Store *bool
	// Include is the caller's explicit Responses include list. Nil means absent
	// or null; a non-nil pointer preserves an explicit empty list. Entries keep
	// caller order and are not filtered; unknown entries pass through.
	Include *[]string
	// OutputFormat is portable structured-output intent from an OpenAI Chat
	// response_format or Responses text.format. Source records the ingress codec
	// so a native passthrough preserves unknown or provider-native shapes. It is
	// distinct from Anthropic.OutputFormat, which remains provider-owned state.
	OutputFormat *OutputFormat
	// Anthropic is provider-owned Messages state. Nil means the caller sent no
	// Anthropic-only field. A non-Anthropic target must reject it before send.
	Anthropic *AnthropicRequest
}

// AnthropicRequest holds Messages fields that are not portable across codecs.
// Raw fields are validated JSON objects or arrays. Unknown keys inside a known
// object are preserved. A non-Anthropic encoder must not drop these silently.
type AnthropicRequest struct {
	Metadata          json.RawMessage
	ContextManagement json.RawMessage
	OutputFormat      json.RawMessage
	// TaskBudget is output_config.task_budget. Nil means absent or null.
	TaskBudget *AnthropicTaskBudget
	// Fallbacks is the validated server-side fallback selector: the string
	// "default" or an array of objects that carry a model name.
	Fallbacks json.RawMessage
	// Container is the validated code-execution container selector: a string
	// id or an object with an optional id and provider-owned extra fields.
	Container     json.RawMessage
	TopLevelCache *CacheControl
	// CachePolicySet is true when the caller sent any cache_control, including
	// a top-level marker. Claude Code uses it to avoid adding a default anchor.
	CachePolicySet bool
	// Speed is the Messages-only speed selector exactly as the caller sent it.
	// Nil means absent or JSON null; any non-null value (string, bool, object,
	// or any other JSON shape, known or unknown) is retained verbatim so a
	// target can honor or reject it. It is body intent, not a capability flag,
	// and only the native Anthropic Messages codec carries it.
	Speed json.RawMessage
}

// OutputFormatJSONSchema returns the schema from output_config.format when the
// value is the verified {type:"json_schema", schema?} object. ok is false when
// no format is set. An unsupported format is a client validation error, so a
// target that cannot honor it fails before send instead of dropping it.
func (a *AnthropicRequest) OutputFormatJSONSchema() (json.RawMessage, bool, error) {
	if a == nil || len(a.OutputFormat) == 0 {
		return nil, false, nil
	}
	var wire struct {
		Type   string          `json:"type"`
		Schema json.RawMessage `json:"schema"`
	}
	if err := json.Unmarshal(a.OutputFormat, &wire); err != nil || wire.Type == "" {
		return nil, false, InvalidRequest("output_config.format is malformed")
	}
	if wire.Type != "json_schema" {
		return nil, false, InvalidRequest("output_config.format type is not supported by this target")
	}
	if len(wire.Schema) > 0 {
		trimmed := bytes.TrimSpace(wire.Schema)
		if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
			return nil, false, InvalidRequest("output_config.format.schema must be an object")
		}
		wire.Schema = trimmed
	}
	return wire.Schema, true, nil
}

// AnthropicTaskBudget is the source-backed output_config.task_budget shape:
// {type:"tokens", total, remaining?}. Total is always present; Remaining keeps
// an explicit zero distinct from an omitted field.
type AnthropicTaskBudget struct {
	Total     int
	Remaining *int
}

// AnthropicResponseState holds provider-owned response continuity fields that
// only the Anthropic wire format can carry. Each Raw value is a validated JSON
// object or array from the backend. Other ingress formats ignore it.
type AnthropicResponseState struct {
	Container            json.RawMessage
	ContextManagement    json.RawMessage
	StopDetails          json.RawMessage
	InputTransformations json.RawMessage
}

type StopReason string

const (
	StopEndTurn      StopReason = "end_turn"
	StopMaxTokens    StopReason = "max_tokens"
	StopStopSequence StopReason = "stop_sequence"
	StopToolUse      StopReason = "tool_use"
	StopRefusal      StopReason = "refusal"
	// StopContentFilter is a content-filter truncation, not a completed model
	// refusal. A completed refusal uses StopRefusal. Explicit truncation and tool
	// stops outrank a refusal part. Anthropic has no native content-filter stop,
	// so this reason projects to its refusal stop as a vocabulary approximation.
	StopContentFilter StopReason = "content_filter"
	StopPauseTurn     StopReason = "pause_turn"
)

// ProjectUnaryRefusal returns content for one known unary Anthropic refusal.
// StopRefusal with no explicit refusal marker and no tool or server block marks
// every unmarked text segment in a local copy. Boundaries, order, and reasoning
// stay unchanged. An explicit marker, a tool, a server block, or any other stop
// returns the original slice. A textless refusal appends one empty marked block.
// The input is not mutated.
func ProjectUnaryRefusal(resp *Response) []ContentBlock {
	if resp == nil {
		return nil
	}
	if resp.StopReason != StopRefusal {
		return resp.Content
	}
	textCount := 0
	for _, b := range resp.Content {
		if b.Type == BlockText && b.Refusal {
			return resp.Content
		}
		if b.Type == BlockToolUse || b.Type == BlockServer {
			return resp.Content
		}
		if b.Type == BlockText {
			textCount++
		}
	}
	if textCount == 0 {
		out := make([]ContentBlock, len(resp.Content)+1)
		copy(out, resp.Content)
		out[len(resp.Content)] = ContentBlock{Type: BlockText, Refusal: true}
		return out
	}
	out := make([]ContentBlock, len(resp.Content))
	copy(out, resp.Content)
	for i := range out {
		if out[i].Type == BlockText {
			out[i].Refusal = true
		}
	}
	return out
}

// Usage is token accounting for a completed turn.
//
// InputTokens is the inclusive prompt/input total. CacheReadTokens and
// CacheWriteTokens are subsets of that total and must never be added again.
//
// UsageReported is an internal marker, not a wire field. False is the
// default and must not be read as missing usage. Cursor sets it only on a
// normal Connect completion whose turn_ended carried both input and output
// counters, including explicit zero. A missing counter, a partial pair, or
// an immediate MCP handoff leaves it false so callers can estimate instead
// of mixing buckets. Claude Code sets it on a successful stream finish when
// any supported non-null numeric counter was present, including explicit
// zero and a partial report. Other codecs leave it false.
type Usage struct {
	InputTokens      int
	OutputTokens     int
	CacheReadTokens  int
	CacheWriteTokens int
	UsageReported    bool
}

// ClampCacheTokens bounds cache read/write so they cannot exceed inclusive
// input. Negative buckets become 0. An overlarge sum keeps reads first, then
// clamps writes to the remainder. Input itself is not modified.
func ClampCacheTokens(input, read, write int) (int, int) {
	if read < 0 {
		read = 0
	}
	if write < 0 {
		write = 0
	}
	if input < 0 {
		return 0, 0
	}
	if read > input {
		read = input
	}
	rem := input - read
	if write > rem {
		write = rem
	}
	return read, write
}

// Clamped returns a copy with cache buckets bounded by inclusive InputTokens.
func (u Usage) Clamped() Usage {
	u.CacheReadTokens, u.CacheWriteTokens = ClampCacheTokens(u.InputTokens, u.CacheReadTokens, u.CacheWriteTokens)
	return u
}

// OrdinaryInputTokens is inclusive input minus clamped cache read/write.
func (u Usage) OrdinaryInputTokens() int {
	u = u.Clamped()
	n := u.InputTokens - u.CacheReadTokens - u.CacheWriteTokens
	if n < 0 {
		return 0
	}
	return n
}

type Response struct {
	ID    string
	Model string
	// CreatedAt is the upstream creation time in Unix seconds. Zero means the
	// source did not supply a positive timestamp.
	CreatedAt  int64
	Content    []ContentBlock // text, reasoning, and tool_use blocks
	StopReason StopReason
	// StopSequence preserves an explicit matched stop sequence. Nil means the
	// backend did not report one; an explicit empty string stays non-nil.
	StopSequence *string
	Usage        Usage
	// Anthropic is provider-owned response continuity state. Nil when absent.
	Anthropic *AnthropicResponseState
}

// NewID returns a random hex id with the given prefix, used when a target
// format requires an id the source format did not supply.
func NewID(prefix string) string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return prefix + hex.EncodeToString(b)
}
