package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"

	"airouter/internal/domain"
	"airouter/internal/observability"
	"airouter/internal/proxy/anthropic"
	"airouter/internal/proxy/cursor"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/kiro"
	"airouter/internal/proxy/opencode"
	"airouter/internal/proxy/responses"
	"airouter/internal/proxy/sse"
	"airouter/internal/proxy/thinking"
)

const (
	passthroughPendingMaxBytes  = 1 << 20
	passthroughPendingMaxEvents = 1024
	// translatedPendingMaxBytes counts every retained string payload held
	// before commit. It matches the SSE parser event budget so one legal event
	// can be retained, but a run of lifecycle events cannot grow without limit.
	translatedPendingMaxBytes  = 8 << 20
	translatedPendingMaxEvents = 1024
)

// streamPassthrough relays an upstream SSE response of the same codec as the
// ingress, rewriting only the request model. Lifecycle-only events are buffered
// until visible output or a successful terminal so an explicit protocol error
// can still fail over. Once the 200 header is written, native events (including
// a later error frame) are relayed unchanged and failover is forbidden.
func (p *Proxy) streamPassthrough(w http.ResponseWriter, ctx context.Context, res *reqResult, ingress codec, provider *domain.Provider, upstreamModel string, body []byte, clientHeaders http.Header, prep *attachmentPrep) attemptResult {
	if err := p.ensurePassthroughAttachments(ingress, body, prep); err != nil {
		return mediaTerminal(err)
	}
	if reason := prep.checkCompatible(ingress, false); reason != "" {
		return incompatibleSkip(reason)
	}
	if reason := prep.checkThinking(ingress); reason != "" {
		return thinkingSkip(reason)
	}
	if reason := prep.checkResponsesTools(ingress); reason != "" {
		return responsesToolsSkip(reason)
	}
	rewritten, err := finalizeRequestBody(body, upstreamModel, ingress, provider)
	if err != nil {
		return terminal(http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
	}
	// OpenAI Chat streaming omits a terminal usage chunk unless asked; force it
	// on same-id passthrough so logs and clients still see authoritative counts.
	if ingress.id == "oai-chat" {
		rewritten, err = forceOpenAIStreamIncludeUsage(rewritten)
		if err != nil {
			return terminal(http.StatusBadRequest, "invalid JSON body", "invalid_request_error")
		}
	}
	replay, scoped, replayErr := p.responsesReplayAttemptFor(ctx, provider, upstreamModel, reqModelFromBody(rewritten))
	if replayErr != nil {
		return responsesReplayUnavailableResult()
	}
	if scoped {
		rewritten, _, err = projectResponsesReplayNative(rewritten, replay)
		if err != nil {
			return responsesReplayProjectionError()
		}
		ctx = withResponsesReplayAttempt(ctx, replay)
	}
	resp, err := p.forwardStream(ctx, provider, ingress.upstreamPath, rewritten, clientHeaders, ingress.streamAccept)
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		if ar, ok := mapResponsesReplayErr(err); ok {
			return ar
		}
		if ar, ok := mapChatReplayErr(err); ok {
			return ar
		}
		return retryable(http.StatusBadGateway, "upstream request failed: "+err.Error(), "api_error")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, upstreamErrorMax))
		return retryableUpstreamStatus(resp.StatusCode, errBody)
	}

	// Check flusher support without writing headers so a pre-event failure can
	// still fail over. Headers are set only when the first visible/terminal event is relayed.
	if _, ok := w.(http.Flusher); !ok {
		return terminal(http.StatusInternalServerError, "streaming unsupported by server", "api_error")
	}
	var sw *sse.Writer
	committedOut := false
	var pending []sse.Event
	pendingBytes := 0
	reader := sse.NewReader(resp.Body)
	replayTerminalWritten := false

	commit := func() attemptResult {
		if committedOut {
			return attemptResult{}
		}
		var ok bool
		sw, ok = sse.NewWriter(w)
		if !ok {
			return terminal(http.StatusInternalServerError, "streaming unsupported by server", "api_error")
		}
		// Usage is sniffed only from events that are actually relayed so a failed
		// target's counts cannot contaminate a later winning attempt.
		res.status = http.StatusOK
		w.WriteHeader(http.StatusOK)
		committedOut = true
		for _, ev := range pending {
			sniffStreamUsage(ev.Data, res, ingress.id)
			if err := sw.WriteEvent(ev.Name, ev.Data); err != nil {
				return committed()
			}
		}
		pending = nil
		pendingBytes = 0
		return attemptResult{}
	}

	for {
		ev, err := reader.Next()
		if err == io.EOF {
			if !committedOut {
				return retryable(http.StatusBadGateway, "upstream returned an empty stream", "api_error")
			}
			if replay != nil && replayTerminalWritten {
				// The native stream reached a clean end after a written terminal.
				// A later failure frame, read error, or cancellation never reaches
				// this path and therefore cannot enroll.
				replay.commitDelivered(ctx)
			}
			return committed()
		}
		if err != nil {
			// Client disconnects are checked before the commit gate: retrying other
			// targets for a gone client only wastes upstream calls.
			if errors.Is(err, context.Canceled) || errors.Is(ctx.Err(), context.Canceled) {
				observability.Logger(ctx, p.logger).Debug("client_disconnected",
					"event", "client_disconnected",
					"ingress", ingress.id,
				)
				return committed()
			}
			if !committedOut {
				return retryable(http.StatusBadGateway, "upstream stream read failed", "api_error")
			}
			observability.Logger(ctx, p.logger).Error("stream_read_failed",
				"event", "stream_read_failed",
				"ingress", ingress.id,
				"error", err,
			)
			const readFail = "upstream stream read failed"
			res.errMsg = readFail
			res.logErr = readFail
			return committedFailure(http.StatusOK, readFail, readFail)
		}

		terminalEvidence := false
		if replay != nil {
			terminalEvidence = replay.observeNativeSSE(ev)
		}
		class, fail := classifyPassthroughEvent(ingress.id, ev)
		if replay != nil && class == passTerminal && !terminalEvidence {
			replay.rejectNativeTerminal()
		}
		if !committedOut {
			switch class {
			case passLifecycle:
				eventBytes := len(ev.Name) + len(ev.Data)
				if len(pending) < passthroughPendingMaxEvents && eventBytes <= passthroughPendingMaxBytes-pendingBytes {
					pending = append(pending, ev)
					pendingBytes += eventBytes
					continue
				}
				if ar := commit(); ar.written || ar.status != 0 {
					return ar
				}
			case passFailure:
				return retryableStreamFailure(fail)
			}
			if !committedOut {
				if ar := commit(); ar.written || ar.status != 0 {
					return ar
				}
			}
		}

		if class == passFailure {
			sniffStreamUsage(ev.Data, res, ingress.id)
			if err := sw.WriteEvent(ev.Name, ev.Data); err != nil {
				return committed()
			}
			errMsg := "upstream stream failed"
			if fail != nil && fail.Message != "" {
				errMsg = fail.Message
			}
			errMsg = clampErrorMessage(errMsg)
			res.errMsg = errMsg
			res.logErr = "upstream stream failed"
			return committedFailure(http.StatusOK, errMsg, "upstream stream failed")
		}

		sniffStreamUsage(ev.Data, res, ingress.id)
		if err := sw.WriteEvent(ev.Name, ev.Data); err != nil {
			return committed() // client disconnected
		}
		if replay != nil && terminalEvidence && class == passTerminal {
			// Stage only. Publication waits for the existing clean EOF path so a
			// later failure frame, contradictory terminal, read error, or
			// cancellation cannot leave a trusted record.
			replayTerminalWritten = true
		}
	}
}

// sniffStreamUsage extracts token counts from one raw SSE event's data without
// mutating the relayed bytes. OpenAI nests usage top-level; Anthropic under
// message.usage / message_delta usage; Responses under response.usage. OpenAI
// and Responses overwrite a field only when that family yields a nonzero total.
// Anthropic (anth-msg / claude-code) keeps a cumulative partition: present
// fields replace, including explicit zero; omitted fields keep prior values.
// codecID selects one alias family so hybrid objects are not double-counted.
func sniffStreamUsage(data []byte, res *reqResult, codecID string) {
	if len(data) == 0 || data[0] != '{' {
		return
	}
	var u struct {
		Usage   json.RawMessage `json:"usage"`
		Message *struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"message"`
		Response *struct {
			Usage json.RawMessage `json:"usage"`
		} `json:"response"`
	}
	if json.Unmarshal(data, &u) != nil {
		return
	}
	apply := func(raw json.RawMessage) {
		if len(raw) == 0 {
			return
		}
		if codecID == "anth-msg" || codecID == "claude-code" {
			sniffAnthropicStreamUsage(raw, res)
			return
		}
		in, out := parseUsageObject(raw, codecID)
		if in != 0 {
			res.inTok = in
		}
		if out != 0 {
			res.outTok = out
		}
	}
	apply(u.Usage)
	if u.Message != nil {
		apply(u.Message.Usage)
	}
	if u.Response != nil {
		apply(u.Response.Usage)
	}
}

func sniffAnthropicStreamUsage(raw json.RawMessage, res *reqResult) {
	if len(raw) == 0 || raw[0] != '{' {
		return
	}
	var f struct {
		InputTokens              *int `json:"input_tokens"`
		CacheReadInputTokens     *int `json:"cache_read_input_tokens"`
		CacheCreationInputTokens *int `json:"cache_creation_input_tokens"`
		OutputTokens             *int `json:"output_tokens"`
	}
	if json.Unmarshal(raw, &f) != nil {
		return
	}
	if f.InputTokens != nil {
		res.anthOrdinary = *f.InputTokens
	}
	if f.CacheReadInputTokens != nil {
		res.anthCacheRead = *f.CacheReadInputTokens
	}
	if f.CacheCreationInputTokens != nil {
		res.anthCacheWrite = *f.CacheCreationInputTokens
	}
	res.inTok = res.anthOrdinary + res.anthCacheRead + res.anthCacheWrite
	if f.OutputTokens != nil {
		res.outTok = *f.OutputTokens
	}
}

// forceOpenAIStreamIncludeUsage sets stream_options.include_usage=true on an
// OpenAI Chat Completions body so upstream emits a terminal usage chunk. Other
// stream_options keys are preserved; include_usage=false is overridden. No-op
// when stream is not true.
func forceOpenAIStreamIncludeUsage(body []byte) ([]byte, error) {
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(body, &generic); err != nil {
		return nil, err
	}
	var stream bool
	if raw, ok := generic["stream"]; ok {
		_ = json.Unmarshal(raw, &stream)
	}
	if !stream {
		return body, nil
	}
	opts := map[string]json.RawMessage{}
	if raw, ok := generic["stream_options"]; ok && len(raw) > 0 && raw[0] == '{' {
		_ = json.Unmarshal(raw, &opts)
	}
	opts["include_usage"], _ = json.Marshal(true)
	generic["stream_options"], _ = json.Marshal(opts)
	return json.Marshal(generic)
}

// streamTranslated converts an ingress streaming request to the backend
// protocol, then pumps backend SSE events through the IR into ingress-format
// SSE. Pre-commit failures are retryable so the resolution loop can fail over;
// once the 200 header is written, errors mid-stream simply terminate.
func (p *Proxy) streamTranslated(w http.ResponseWriter, ctx context.Context, res *reqResult, ingress, backend codec, provider *domain.Provider, upstreamModel string, body []byte, prep *attachmentPrep) attemptResult {
	if backend.id == "grok-build" {
		if err := grokbuild.RejectUnsupportedIngress(body); err != nil {
			return terminal(http.StatusBadRequest, err.Error(), "invalid_request_error")
		}
	}
	req, err := ingress.decodeRequest(body)
	if err != nil {
		return terminal(http.StatusBadRequest, err.Error(), "invalid_request_error")
	}
	if err := prep.inspectDecoded(req); err != nil {
		return mediaTerminal(err)
	}
	if reason := prep.checkCompatible(backend, true); reason != "" {
		return incompatibleSkip(reason)
	}
	if reason := prep.checkThinking(backend); reason != "" {
		return thinkingSkip(reason)
	}
	if reason := prep.checkResponsesTools(backend); reason != "" {
		return responsesToolsSkip(reason)
	}
	if err := prep.materialize(ctx, req, backend); err != nil {
		return materializeSkip(err)
	}
	// Prefer Capture over typed decode so unfamiliar reasoning fields survive.
	if captured := thinking.Capture(body); captured != nil {
		req.Thinking = thinking.ToIR(captured)
	}
	applyUpstreamModel(req, upstreamModel)
	req.Model = applyClaudeCodeTargetModel(ctx, provider, req.Model)
	provider = p.ensureXAIChatProviderForModel(ctx, provider, req.Model)
	replay, scoped, replayErr := p.responsesReplayAttemptFor(ctx, provider, upstreamModel, responsesReplayWireModelFor(req, backend, provider))
	if replayErr != nil {
		return responsesReplayUnavailableResult()
	}
	if scoped {
		if _, err := projectResponsesReplayIR(req, replay); err != nil {
			return responsesReplayProjectionError()
		}
	}
	req.Stream = true

	upstreamBody, err := backend.encodeRequest(req)
	if err != nil {
		return terminalEncodeError(err)
	}
	// Provider-aware reasoning finalization before protocol prepare/signing.
	upstreamBody, err = finalizeEncodedBody(upstreamBody, req, backend, provider)
	if err != nil {
		if opencodeBudgetError(err) {
			return terminal(http.StatusBadRequest, err.Error(), "invalid_request_error")
		}
		return terminal(http.StatusInternalServerError, "failed to finalize upstream request", "api_error")
	}
	ctx, upstreamBody, err = restoreChatReplay(ctx, req, backend, provider, upstreamModel, upstreamBody)
	if err != nil {
		return chatReplayBuildError(err)
	}
	upstreamBody, err = p.prepareXAIChatBody(ctx, upstreamBody, provider)
	if err != nil {
		return terminal(http.StatusInternalServerError, "failed to prepare upstream request", "api_error")
	}
	upstreamBody, err = p.prepareUpstreamRequestFor(ctx, backend, provider, req, upstreamBody)
	if err != nil {
		if kiroPrepareCanceled(ctx, backend, err) {
			return callerCanceledResult()
		}
		return terminal(http.StatusBadRequest, err.Error(), "invalid_request_error")
	}
	if scoped {
		if reqModelFromBody(upstreamBody) != replay.bind.WireModel {
			return responsesReplayUnavailableResult()
		}
		ctx = withResponsesReplayAttempt(ctx, replay)
	}
	ctx = p.xaiChatAttemptContext(ctx, provider, upstreamModel, upstreamBody)
	var writeFrame func([]byte) error
	closeWrite := func() {}
	var resp *http.Response
	if backend.decodeStreamDuplex != nil {
		resp, writeFrame, closeWrite, err = p.forwardStreamDuplex(ctx, provider, backend.upstreamPath, upstreamBody, nil, backend.streamAccept)
	} else {
		resp, err = p.forwardStream(ctx, provider, backend.upstreamPath, upstreamBody, nil, backend.streamAccept)
	}
	defer closeWrite()
	if err != nil {
		if resp != nil {
			resp.Body.Close()
		}
		if ar, ok := mapResponsesReplayErr(err); ok {
			return ar
		}
		if ar, ok := mapChatReplayErr(err); ok {
			return ar
		}
		return retryable(http.StatusBadGateway, "upstream request failed: "+err.Error(), "api_error")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		errBody, _ := io.ReadAll(io.LimitReader(resp.Body, upstreamErrorMax))
		return retryableUpstreamStatus(resp.StatusCode, errBody)
	}

	// Check flusher support without writing headers so pre-commit decode failures
	// can still fail over to the next target.
	if _, ok := w.(http.Flusher); !ok {
		return terminal(http.StatusInternalServerError, "streaming unsupported by server", "api_error")
	}

	order := p.chatOrder(ctx, ingress, backend, provider, upstreamModel, reqModelFromBody(upstreamBody), res)
	// Codex and Grok Build may publish the authoritative reasoning snapshot only
	// in the terminal response, so the Responses encoder must keep that item open
	// and the decoder must reconcile it. Grok Build also keeps its late native
	// tool item-id ordering. Both halves are gated to these pairs. Chat capture
	// reconciles in the decoder only and does not use that encoder.
	codexReconcile := ingress.id == responsesCodec.id && backend.id == codexCodec.id
	grokReconcile := ingress.id == responsesCodec.id && backend.id == grokBuildCodec.id
	enc := ingress.newStreamEncoder(upstreamModel)
	if codexReconcile || grokReconcile {
		enc = responses.NewReconciledStreamEncoder(upstreamModel)
	}
	enc = wrapGrokChatEncoder(enc, order)
	sink := &translatedSink{w: w, res: res, enc: enc, ingressID: ingress.id, logger: observability.Logger(ctx, p.logger), grokChatRetains: order != nil}
	var inTok, outTok int
	publishUsage := func() {
		res.inTok = inTok
		res.outTok = outTok
	}
	decode := backend.decodeStream
	switch {
	case backend.decodeStreamDuplex != nil:
		decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
			if backend.protocol == domain.ProtocolCursor {
				return cursor.DecodeAgentStreamTools(req.Tools, r, writeFrame, emit)
			}
			return backend.decodeStreamDuplex(r, writeFrame, emit)
		}
	case backend.protocol == domain.ProtocolKiro:
		decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
			return kiro.DecodeStreamToolsTransport(req.Tools, r, emit, backend.id == "kiro-runtime")
		}
	}
	if isOpencodeCodec(backend.id) {
		decode = opencode.DecodeStream(decode, opencodeToolMapFrom(ctx))
	}
	switch {
	case codexReconcile:
		if replay != nil {
			decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
				return responses.DecodeStreamCodexReconciledTerminal(r, emit, replay.observeCodexTerminal)
			}
		} else {
			decode = responses.DecodeStreamCodexReconciled
		}
	case grokReconcile:
		if replay != nil {
			decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
				return responses.DecodeStreamAwaitingItemIDReconciledTerminal(r, emit, replay.noteIRCompletion)
			}
		} else {
			decode = responses.DecodeStreamAwaitingItemIDReconciled
		}
	case order != nil && backend.id == codexCodec.id:
		// Chat observation uses the Codex reconcile policy without the Grok
		// tool-id wait and without the Responses encoder lifecycle hold.
		decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
			return responses.DecodeStreamCodexReconciledObserved(r, emit, order.observe)
		}
	case order != nil && backend.id == responsesCodec.id:
		// Public xAI uses native function ids and reports reasoning ciphertext
		// only on a completion or terminal snapshot. The observer never sees an
		// added-frame ciphertext as authoritative. Unsupported original output
		// declines the optional marker through the same side channel.
		decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
			return responses.DecodeStreamXAIReconciledObserved(r, emit, order.xaiObserve, order.xaiUnsupported)
		}
	case order != nil:
		// Snapshots and source indexes go to attempt-local retention. They do
		// not enter the pending lifecycle queue and do not change native decode.
		decode = func(r io.Reader, emit func(ir.StreamEvent) error) error {
			return responses.DecodeStreamAwaitingItemIDObserved(r, emit, order.observe)
		}
	}
	cursorBackend := backend.protocol == domain.ProtocolCursor
	cursorReported := false
	claudeBackend := backend.protocol == domain.ProtocolClaudeCode
	claudeReported := false
	emit := func(ev ir.StreamEvent) error {
		switch {
		case cursorBackend && ev.Kind == ir.EventFinish:
			if ev.UsageReported {
				// Inclusive totals can exceed the request body. Cursor adds
				// context the proxy did not send, so do not apply the byte heuristic.
				ev.CacheReadTokens, ev.CacheWriteTokens = ir.ClampCacheTokens(ev.InputTokens, ev.CacheReadTokens, ev.CacheWriteTokens)
				inTok = ev.InputTokens
				outTok = ev.OutputTokens
				cursorReported = true
				res.usageEstimated = false
			} else {
				// No complete turn_ended pair. Estimate before the encoder writes
				// usage, and do not keep a partial cache bucket.
				inEst, outEst := estimateUsage(req, sink.response())
				if inEst == 0 && len(upstreamBody) > 0 {
					inEst = charsToTokens(len(upstreamBody))
				}
				ev.InputTokens = inEst
				ev.OutputTokens = outEst
				ev.CacheReadTokens = 0
				ev.CacheWriteTokens = 0
				ev.UsageReported = false
				inTok = inEst
				outTok = outEst
				cursorReported = false
				res.usageEstimated = true
			}
		case claudeBackend && ev.Kind == ir.EventFinish && ev.UsageReported:
			// A marked Claude Code finish is the log snapshot, including explicit
			// zero and a partial report. Do not replace a zero partition with an
			// estimate. The request-size heuristic runs only for an unmarked finish.
			// Failure and cancel paths do not use this branch.
			inTok = ev.InputTokens
			outTok = ev.OutputTokens
			claudeReported = true
			res.usageEstimated = false
		default:
			switch ev.Kind {
			case ir.EventMessageStart:
				if ev.InputTokens != 0 {
					inTok = ev.InputTokens
				}
			case ir.EventFinish:
				if ev.InputTokens != 0 {
					inTok = ev.InputTokens
				}
				outTok = ev.OutputTokens
			}
		}
		if replay != nil {
			replay.observeIRStream(ev)
		}
		if err := sink.handle(ev); err != nil {
			return err
		}
		if replay != nil && ev.Kind == ir.EventFinish && replay.completedIR() {
			// Publication follows successful delivery of the terminal frame.
			replay.commitDelivered(ctx)
		}
		if sink.committed {
			publishUsage()
		}
		return nil
	}
	err = decode(resp.Body, emit)
	if err != nil {
		// A canceled context means the client disconnected after receiving the
		// response; that is routine, not a server error, so do not log it as one.
		// Duplex streams surface cancel as a body-closed read error (the HTTP/2
		// client cannot cancel a read while the request body is open), so key on
		// ctx rather than the error value alone.
		if ctx.Err() != nil || errors.Is(err, context.Canceled) {
			observability.Logger(ctx, p.logger).Debug("client_disconnected",
				"event", "client_disconnected",
				"ingress", ingress.id,
				"backend", backend.id,
			)
			if sink.committed {
				publishUsage()
			}
			return committed().withTokens(inTok, outTok)
		}
		if !sink.committed {
			if _, ok := ir.AsStreamFailure(err); ok {
				return retryableStreamFailure(err).withTokens(inTok, outTok)
			}
			return retryableStreamDecode(err).withTokens(inTok, outTok)
		}
		// Post-commit: emit an ingress error frame and record the failure. Close is
		// skipped so no finish_reason/usage/[DONE] follows; the error frame is terminal.
		errMsg := "upstream stream decode failed"
		errType := "api_error"
		if sf, ok := ir.AsStreamFailure(err); ok {
			if sf.Message != "" {
				errMsg = sf.Message
			}
			if sf.Type != "" {
				errType = sf.Type
			}
		} else if err.Error() != "" {
			errMsg = err.Error()
		}
		errMsg = clampErrorMessage(errMsg)
		observability.Logger(ctx, p.logger).Error("stream_decode_failed",
			"event", "stream_decode_failed",
			"ingress", ingress.id,
			"backend", backend.id,
			"error", "upstream stream decode failed",
		)
		if sink.sw != nil {
			_ = sink.enc.EncodeError(sink.sw, errMsg, errType)
		}
		res.errMsg = errMsg
		res.logErr = "upstream stream decode failed"
		publishUsage()
		return committedFailure(http.StatusOK, errMsg, "upstream stream decode failed").withTokens(inTok, outTok)
	}
	if !sink.committed {
		return retryable(http.StatusBadGateway, "upstream returned an empty stream", "api_error").withTokens(inTok, outTok)
	}
	// Clean decode with a committed stream: Close emits format trailers ([DONE],
	// etc.). Skipped on post-commit failure so the error frame stays terminal.
	if err := enc.Close(sink.sw); err != nil {
		observability.Logger(ctx, p.logger).Error("stream_encode_close_failed",
			"event", "stream_encode_close_failed",
			"ingress", ingress.id,
			"backend", backend.id,
			"error", err,
		)
	}
	publishUsage()
	if cursorBackend {
		if cursorReported {
			return committed().withTokens(inTok, outTok)
		}
		return committed().withEstimatedTokens(inTok, outTok)
	}
	if claudeReported {
		// Successful marked finish only. Unmarked Claude usage keeps the
		// heuristic and the both-zero estimate below.
		return committed().withTokens(inTok, outTok)
	}
	if !usageInputPlausible(len(upstreamBody), inTok) {
		// A decoded input count that cannot fit the sent request is not usage.
		inTok = 0
		res.inTok = 0
	}
	if inTok == 0 && outTok == 0 {
		inEst, outEst := estimateUsage(req, sink.response())
		res.inTok = inEst
		res.outTok = outEst
		res.usageEstimated = true
		return committed().withEstimatedTokens(inEst, outEst)
	}
	return committed().withTokens(inTok, outTok)
}

// translatedSink buffers lifecycle preamble until the first client-visible byte,
// then commits SSE headers and replays. Commitment is deferred past
// EventMessageStart so an upstream error before real output can still fail over.
//
// Anthropic-capable ingress treats signature and redacted payloads as visible
// content. Other ingress formats project those payloads away and must not
// commit or retain them without bound. Lifecycle-only events stay buffered
// until a bound is exceeded; exceeding the bound is an error, not a silent drop.
type translatedSink struct {
	w            http.ResponseWriter
	res          *reqResult
	enc          streamEncoder
	sw           *sse.Writer
	pending      []ir.StreamEvent
	pendingBytes int
	committed    bool
	ingressID    string
	logger       *slog.Logger
	// grokChatRetains means the Chat observer already holds reasoning
	// snapshots. Those events stay out of the pending queue and are not an
	// omission until the optional marker is actually skipped.
	grokChatRetains bool
	text            strings.Builder
	tools           map[int]*translatedToolState
	toolOrder       []int
	stopReason      ir.StopReason
}

// translatedToolState accumulates one streamed tool call for usage estimation.
// It is keyed by the IR tool index and addressed through a pointer so the
// embedded builder is never copied by map growth.
type translatedToolState struct {
	id     string
	itemID string
	name   string
	args   strings.Builder
}

func (s *translatedSink) anthropicIngress() bool {
	return preservesAnthropicThinking(s.ingressID)
}

func (s *translatedSink) handle(ev ir.StreamEvent) error {
	// Reject provider-owned blocks before buffering or noting them. A
	// non-Anthropic encoder cannot represent them, and a later visible event
	// would otherwise commit the stream before replay of the buffered block
	// fails. Rejecting here keeps the failure before commitment so failover can
	// run.
	if !s.anthropicIngress() {
		switch ev.Kind {
		case ir.EventServerBlock, ir.EventServerStart, ir.EventServerDelta, ir.EventServerEnd, ir.EventServerUpdate:
			return ir.ProtocolError("server block is not supported by this format")
		}
	}
	if s.projectAway(ev) {
		// Drop before note and pending so a projected-away payload cannot grow
		// the buffer or the usage estimate. Log only an actual opaque omission,
		// not an empty thinking lifecycle frame.
		s.noteProjectedOmission(ev)
		return nil
	}
	// A readable start is kept, but its initial signature is not a projecting
	// field. Record that omission without copying the signature forward.
	if !s.anthropicIngress() && ev.Kind == ir.EventReasoningStart && ev.Signature != "" {
		s.noteProjectedOmission(ev)
		ev.Signature = ""
	}
	s.note(ev)
	if !s.committed {
		if !s.visible(ev) {
			return s.buffer(ev)
		}
		if err := s.commit(); err != nil {
			return err
		}
	}
	return s.enc.Encode(ev, s.sw)
}

// projectAway reports whether this ingress cannot represent the event. OpenAI
// and Responses keep readable reasoning text and discard signature, redacted,
// and empty thinking lifecycle frames. A Responses-preserving ingress keeps
// structured reasoning item snapshots; every other ingress drops them and any
// encrypted bytes they carry. The Responses family is projected independently
// first, so an Anthropic-capable ingress never retains a snapshot it cannot
// represent. The drop decision is separate from whether the event actually
// carried opaque bytes.
func (s *translatedSink) projectAway(ev ir.StreamEvent) bool {
	if ev.Kind == ir.EventReasoningItemDone {
		// The Chat bridge reads the snapshot from its observer. Keeping it here
		// would put bridge-only bytes in the mandatory pre-commit queue.
		if s.grokChatRetains {
			return true
		}
		return !preservesResponsesReasoning(s.ingressID)
	}
	if s.anthropicIngress() {
		return false
	}
	switch ev.Kind {
	case ir.EventReasoningItemStart:
		return !preservesResponsesReasoning(s.ingressID)
	case ir.EventReasoningSignature, ir.EventReasoningEnd, ir.EventRedactedReasoning:
		return true
	case ir.EventReasoningStart:
		return ev.Text == ""
	case ir.EventReasoningDelta:
		// An empty indexed delta is the Anthropic preamble before signature_delta.
		// It is not readable output for a projecting ingress.
		return ev.Indexed && ev.Text == ""
	default:
		return false
	}
}

// visible reports whether ev must commit the client stream. An empty indexed
// thinking delta is the normal preamble before signature_delta, so it stays
// pending. Anthropic-capable ingress commits on an initial signature even when
// the start text is empty. A projecting ingress commits a start only for
// readable text and discards its signature.
func (s *translatedSink) visible(ev ir.StreamEvent) bool {
	switch ev.Kind {
	case ir.EventToolCallStart, ir.EventToolCallDelta, ir.EventFinish:
		return true
	case ir.EventTextDelta:
		// An explicit empty refusal is successful metadata, not visible bytes.
		// Buffer it until a nonempty fragment or Finish commits the stream.
		return ev.Text != ""
	case ir.EventTextStart:
		return ev.Text != ""
	case ir.EventTextEnd:
		return false
	case ir.EventReasoningDelta:
		return ev.Text != "" || !ev.Indexed
	case ir.EventReasoningItemDone:
		// A Responses-preserving ingress needs the snapshot frame (and any
		// encrypted state it carries) to finish the reasoning item.
		return preservesResponsesReasoning(s.ingressID) && ev.Reasoning != nil
	case ir.EventReasoningStart:
		if ev.Text != "" {
			return true
		}
		return ev.Signature != "" && s.anthropicIngress()
	case ir.EventReasoningSignature, ir.EventRedactedReasoning:
		return s.anthropicIngress()
	case ir.EventReasoningEnd:
		return false
	default:
		return false
	}
}

func (s *translatedSink) noteProjectedOmission(ev ir.StreamEvent) {
	if s.grokChatRetains && ev.Kind == ir.EventReasoningItemDone {
		return
	}
	if responsesOpaqueOmitted(ev) {
		noteResponsesOmission(s.res, s.logger, s.ingressID)
		return
	}
	if opaqueThinkingOmitted(ev) {
		noteAnthropicOmission(s.res, s.logger, s.ingressID)
	}
}

func (s *translatedSink) buffer(ev ir.StreamEvent) error {
	n := pendingEventBytes(ev)
	if len(s.pending) >= translatedPendingMaxEvents || n > translatedPendingMaxBytes-s.pendingBytes {
		return ir.ProtocolError("pending stream lifecycle exceeded limit")
	}
	s.pending = append(s.pending, ev)
	s.pendingBytes += n
	return nil
}

func pendingEventBytes(ev ir.StreamEvent) int {
	n := len(ev.ID) + len(ev.Model) + len(ev.Text) + len(ev.ToolID) + len(ev.ToolName) +
		len(ev.ResponsesItemID) +
		len(ev.ArgsFrag) + len(ev.Signature) + len(ev.Data) + len(ev.ReasoningID) +
		len(ev.ServerType) + len(ev.Container) + len(ev.ContextManagement) +
		len(ev.StopDetails) + len(ev.InputTransformations)
	if ev.StopSequence != nil {
		n += len(*ev.StopSequence)
	}
	if ev.Reasoning != nil {
		n += len(ev.Reasoning.ID) + len(ev.Reasoning.Status)
		if ev.Reasoning.EncryptedContent != nil {
			n += len(*ev.Reasoning.EncryptedContent)
		}
		for _, p := range ev.Reasoning.Summary {
			n += len(p.Type) + len(p.Text)
		}
	}
	return n
}

func (s *translatedSink) note(ev ir.StreamEvent) {
	switch ev.Kind {
	case ir.EventTextStart, ir.EventTextDelta:
		// Readable text only. A refusal marker does not add a second copy.
		s.text.WriteString(ev.Text)
	case ir.EventReasoningDelta, ir.EventReasoningStart:
		// Readable reasoning contributes to usage estimates. Signature and
		// redacted bytes do not, and projected-away events never reach here.
		s.text.WriteString(ev.Text)
	case ir.EventToolCallStart:
		st := s.toolState(ev.Index)
		// Start carries identity only. Update nonempty fields so a split or
		// repeated Start never drops a learned name or id and never counts the
		// same name twice. ArgsFrag on Start is ignored per the IR contract.
		if ev.ToolID != "" {
			st.id = ev.ToolID
		}
		if ev.ResponsesItemID != "" {
			st.itemID = ev.ResponsesItemID
		}
		if ev.ToolName != "" {
			st.name = ev.ToolName
		}
	case ir.EventToolCallDelta:
		st := s.toolState(ev.Index)
		if ev.ResponsesItemID != "" {
			st.itemID = ev.ResponsesItemID
		}
		st.args.WriteString(ev.ArgsFrag)
	case ir.EventFinish:
		s.stopReason = ev.StopReason
	}
}

func (s *translatedSink) response() *ir.Response {
	if s == nil {
		return nil
	}
	resp := &ir.Response{StopReason: s.stopReason}
	if s.text.Len() > 0 {
		resp.Content = append(resp.Content, ir.ContentBlock{Type: ir.BlockText, Text: s.text.String()})
	}
	for _, index := range s.toolOrder {
		st := s.tools[index]
		// Raw concatenated fragments, unvalidated and unrepaired. Incomplete or
		// malformed JSON still counts toward the character estimate.
		resp.Content = append(resp.Content, ir.ContentBlock{
			Type:            ir.BlockToolUse,
			ToolID:          st.id,
			ToolName:        st.name,
			ResponsesItemID: st.itemID,
			ToolInput:       json.RawMessage(st.args.String()),
		})
	}
	return resp
}

// toolState returns the accumulator for an IR tool index and records that
// index in first-seen order. Indices are opaque keys, so sparse or negative
// values are valid and never allocate based on the numeric index.
func (s *translatedSink) toolState(index int) *translatedToolState {
	if st, ok := s.tools[index]; ok {
		return st
	}
	if s.tools == nil {
		s.tools = make(map[int]*translatedToolState)
	}
	st := &translatedToolState{}
	s.tools[index] = st
	s.toolOrder = append(s.toolOrder, index)
	return st
}

func (s *translatedSink) commit() error {
	if s.committed {
		return nil
	}
	sw, ok := sse.NewWriter(s.w)
	if !ok {
		return errors.New("streaming unsupported by server")
	}
	s.sw = sw
	s.res.status = http.StatusOK
	s.w.WriteHeader(http.StatusOK)
	s.committed = true
	for _, ev := range s.pending {
		if err := s.enc.Encode(ev, s.sw); err != nil {
			return err
		}
	}
	s.pending = nil
	s.pendingBytes = 0
	return nil
}

// rewriteModel replaces the top-level "model" field, preserving all other fields.
func rewriteModel(body []byte, model string) ([]byte, error) {
	var generic map[string]json.RawMessage
	if err := json.Unmarshal(body, &generic); err != nil {
		return nil, err
	}
	generic["model"], _ = json.Marshal(model)
	return json.Marshal(generic)
}

// applyUpstreamModel sets the backend model from a combo target, applying a
// model(level) thinking suffix override when present (suffix wins over body).
// Intensity only; outgoing dialect is applied later by the provider-aware finalizer.
func applyUpstreamModel(req *ir.Request, upstreamModel string) {
	base, override := thinking.ParseSuffix(upstreamModel)
	req.Model = base
	if override != nil {
		req.Thinking = thinking.ToIR(thinking.Merge(thinking.FromIR(req.Thinking), override))
	}
}

// finalizeRequestBody is the shared passthrough finalizer: suffix > body intent >
// required default > model-only rewrite. Uses the target provider's dialect.
func finalizeRequestBody(body []byte, upstreamModel string, ingress codec, provider *domain.Provider) ([]byte, error) {
	dialect := domain.ReasoningNone
	proto := domain.ProtocolOpenAI
	if provider != nil {
		dialect = provider.Reasoning()
		proto = provider.Protocol
	}
	// Passthrough shares ingress transport with the backend.
	if proto == "" {
		proto = protocolForCodec(ingress)
	}
	return thinking.FinalizeBody(body, upstreamModel, ingress.id, proto, dialect)
}

// finalizeEncodedBody normalizes reasoning on an already-encoded backend body
// using the target provider dialect. Runs before prepareUpstreamRequest so
// WAF/signing/cloak see the final bytes. Special protocol-managed dialects
// (none/cursor/kiro/...) leave the body unchanged aside from model already set.
func finalizeEncodedBody(body []byte, req *ir.Request, backend codec, provider *domain.Provider) ([]byte, error) {
	if provider == nil {
		return body, nil
	}
	dialect := provider.Reasoning()
	// Protocol-managed: codecs own their shape; do not run the generic writer.
	switch provider.Protocol {
	case domain.ProtocolKiro, domain.ProtocolQoder, domain.ProtocolAntigravity, domain.ProtocolCursor, domain.ProtocolGrokBuild:
		return body, nil
	}
	// Explicit none: strip any transport-default reasoning the encoder may have
	// written so the generic writer stays disabled.
	if dialect == domain.ReasoningNone {
		return thinking.ApplyWireForTier(backend.id, body, req.Model, nil, provider.Protocol, dialect, opencode.Tier(provider.BaseURL))
	}
	// Codex keeps the encoder's required default and native hyphen suffix when no
	// unified body/suffix intent exists. Explicit intent is selectively patched.
	cfg := thinking.FromIR(req.Thinking)
	if provider.Protocol == domain.ProtocolOpenAICodex && cfg == nil {
		return body, nil
	}
	tier := ""
	if provider.Protocol == domain.ProtocolOpencode {
		tier = opencode.Tier(provider.BaseURL)
	}
	caps := thinking.CapsFor(req.Model, provider.Protocol, dialect)
	if provider.Protocol == domain.ProtocolOpencode {
		if spec, ok := opencode.Lookup(tier, req.Model); ok {
			caps = thinking.OpencodeCaps(spec, true)
		} else {
			caps = thinking.OpencodeCaps(opencode.ModelSpec{}, false)
		}
	}
	// Chat/Responses encoders write transport-default reasoning fields using
	// OpenAI caps. Non-reasoning targets must drop those controls even when
	// IR still carries ingress intent.
	if !caps.Reasoning || caps.Format == thinking.FormatNone {
		return thinking.ApplyWireForTier(backend.id, body, req.Model, nil, provider.Protocol, dialect, tier)
	}
	eff := thinking.ResolveIntent(cfg, nil, caps, dialect)
	// Grok omits none/auto instead of upgrading them. The encoder already wrote
	// a transport-default effort, so ApplyWire must still strip that field.
	if eff == nil && caps.RequiredDefault == "" && dialect != domain.ReasoningGrok {
		body, err := reconcileOpencodeMessagesBudget(body, req, backend, provider)
		if err != nil {
			return nil, err
		}
		body, err = restoreOpencodeQwenCap(body, req, backend, provider)
		if err != nil {
			return nil, err
		}
		return restoreOpencodeMiniMaxToggleCap(body, req, backend, provider)
	}
	if err := rejectOpencodeExplicitBudget(req, backend, provider, eff); err != nil {
		return nil, err
	}
	out, err := thinking.ApplyWireForTier(backend.id, body, req.Model, eff, provider.Protocol, dialect, tier)
	if err != nil {
		return nil, err
	}
	if provider.Protocol == domain.ProtocolOpenAICodex {
		out, err = responses.SyncCodexReasoningInclude(out)
		if err != nil {
			return nil, err
		}
	}
	out, err = reconcileOpencodeMessagesBudget(out, req, backend, provider)
	if err != nil {
		return nil, err
	}
	out, err = restoreOpencodeQwenCap(out, req, backend, provider)
	if err != nil {
		return nil, err
	}
	out, err = restoreOpencodeMiniMaxToggleCap(out, req, backend, provider)
	if err != nil {
		return nil, err
	}
	return restoreOpencodeClaudeDisableCap(out, req, backend, provider)
}

// errOpencodeThinkingBudget rejects an enabled OpenCode Messages budget that
// cannot fit the caller's explicit cap or the selected catalog output ceiling.
// The budget itself is not remapped. An out-of-range explicit numeric budget
// uses the same static sentinel so both paths stay HTTP 400 without a payload.
var errOpencodeThinkingBudget = errors.New("thinking budget exceeds max_tokens or model output limit")

func opencodeBudgetError(err error) bool {
	return errors.Is(err, errOpencodeThinkingBudget) || errors.Is(err, thinking.ErrOpencodeExplicitBudget)
}

// rejectOpencodeExplicitBudget validates the effective numeric budget before
// the writer runs. It uses the same catalog, protocol, codec, and final-user
// gates as the writer. A suffix or effort that replaces ModeBudget is not
// validated here, and an assistant-final body does not acquire a range error.
func rejectOpencodeExplicitBudget(req *ir.Request, backend codec, provider *domain.Provider, eff *thinking.Config) error {
	if provider == nil || provider.Protocol != domain.ProtocolOpencode || provider.Reasoning() != domain.ReasoningOpencode || backend.id != codecOpencodeMessages || req == nil || eff == nil {
		return nil
	}
	if !opencodeRequestEndsWithUser(req) {
		return nil
	}
	spec, ok := opencode.Lookup(opencode.Tier(provider.BaseURL), req.Model)
	if !ok {
		return nil
	}
	// An explicit disable on an approved exact row wins over a numeric budget
	// suffix. The scoped writer emits the disabled shape and sends no budget,
	// so no budget can overflow. Other rows keep their existing validation.
	if thinking.OpencodeAnthropicDisableDecision(spec, eff) {
		return nil
	}
	if !thinking.OpencodeExplicitBudgetInvalid(spec, eff, req.MaxTokens) {
		return nil
	}
	return thinking.ErrOpencodeExplicitBudget
}

func opencodeRequestEndsWithUser(req *ir.Request) bool {
	if req == nil || len(req.Messages) == 0 {
		return false
	}
	return req.Messages[len(req.Messages)-1].Role == ir.RoleUser
}

// reconcileOpencodeMessagesBudget runs only after the OpenCode writer has
// selected the final budget. An explicit positive IR cap is preserved and is
// never clamped or raised. A generated cap starts from the encoded value, or
// the Anthropic default when that value is absent, and may grow for 1024 tokens
// of headroom. Only that generated cap is clamped to the catalog ceiling.
// The final budget, request, and provider are not changed.
func reconcileOpencodeMessagesBudget(body []byte, req *ir.Request, backend codec, provider *domain.Provider) ([]byte, error) {
	if provider == nil || provider.Protocol != domain.ProtocolOpencode || backend.id != codecOpencodeMessages || req == nil {
		return body, nil
	}
	spec, ok := opencode.Lookup(opencode.Tier(provider.BaseURL), req.Model)
	if !ok {
		return body, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	budget, enabled := opencodeMessagesEnabledBudget(doc["thinking"])
	if !enabled || budget <= 0 {
		return body, nil
	}
	encodedCap, capIsNumber := positiveJSONInt(doc["max_tokens"])
	cap := encodedCap
	if req.MaxTokens > 0 {
		// The generic encoder may already have raised max_tokens. The IR value is
		// the caller cap and must not be silently changed.
		cap = req.MaxTokens
	} else {
		if cap <= 0 {
			cap = anthropic.DefaultMaxTokens
		}
		need := budget + 1024
		if spec.Output > 0 && need > spec.Output {
			need = spec.Output
		}
		if cap < need {
			cap = need
		}
		// A generated cap above the selected ceiling is clamped. An explicit cap is not.
		if spec.Output > 0 && cap > spec.Output {
			cap = spec.Output
		}
	}
	if budget >= cap || (spec.Output > 0 && cap > spec.Output) {
		return nil, errOpencodeThinkingBudget
	}
	if capIsNumber && cap == encodedCap {
		return body, nil
	}
	encoded, err := json.Marshal(cap)
	if err != nil {
		return nil, err
	}
	doc["max_tokens"] = encoded
	return json.Marshal(doc)
}

// restoreOpencodeQwenCap restores a positive caller cap after the generic
// encoder changes max_tokens. It runs only for the final effort-only or
// disabled shape of a pinned Qwen Anthropic Messages row. An omitted or
// nonpositive IR cap, and every other shape, stays unchanged. The
// qwen3.8-max form also allows preserved output_config siblings, which are
// not reasoning controls.
func restoreOpencodeQwenCap(body []byte, req *ir.Request, backend codec, provider *domain.Provider) ([]byte, error) {
	if !qwenEffortOnlyFinal(body, req, backend, provider) {
		return body, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	encodedCap, capIsNumber := positiveJSONInt(doc["max_tokens"])
	if capIsNumber && encodedCap == req.MaxTokens {
		return body, nil
	}
	encoded, err := json.Marshal(req.MaxTokens)
	if err != nil {
		return nil, err
	}
	doc["max_tokens"] = encoded
	return json.Marshal(doc)
}

// restoreOpencodeMiniMaxToggleCap restores a positive caller cap after the
// generic encoder changes max_tokens. It runs only for the final thinking
// toggle on the selected MiniMax Messages rows. Other shapes stay unchanged.
func restoreOpencodeMiniMaxToggleCap(body []byte, req *ir.Request, backend codec, provider *domain.Provider) ([]byte, error) {
	if !miniMaxToggleFinal(body, req, backend, provider) {
		return body, nil
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	encodedCap, capIsNumber := positiveJSONInt(doc["max_tokens"])
	if capIsNumber && encodedCap == req.MaxTokens {
		return body, nil
	}
	encoded, err := json.Marshal(req.MaxTokens)
	if err != nil {
		return nil, err
	}
	doc["max_tokens"] = encoded
	return json.Marshal(doc)
}

func miniMaxToggleFinal(body []byte, req *ir.Request, backend codec, provider *domain.Provider) bool {
	if provider == nil || provider.Protocol != domain.ProtocolOpencode || backend.id != codecOpencodeMessages || req == nil || req.MaxTokens <= 0 {
		return false
	}
	spec, ok := opencode.Lookup(opencode.Tier(provider.BaseURL), req.Model)
	if !ok || !thinking.OpencodeMiniMaxToggle(spec) {
		return false
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil || !miniMaxToggleThinking(doc) {
		return false
	}
	return true
}

func miniMaxToggleThinking(doc map[string]json.RawMessage) bool {
	raw := doc["thinking"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var thinkingObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &thinkingObj); err != nil || len(thinkingObj) != 1 {
		return false
	}
	typ := thinkingObj["type"]
	if len(typ) == 0 || typ[0] != '"' {
		return false
	}
	var value string
	if err := json.Unmarshal(typ, &value); err != nil {
		return false
	}
	return value == "adaptive" || value == "disabled"
}

// restoreOpencodeClaudeDisableCap rewrites max_tokens after the generic
// Anthropic encoder changed it for a disabled selected Claude row. A caller
// cap is restored exactly. An omitted cap resets to the Anthropic default so a
// raised budget cap does not survive. The disabled shape carries no budget, so
// no generated cap is needed.
func restoreOpencodeClaudeDisableCap(body []byte, req *ir.Request, backend codec, provider *domain.Provider) ([]byte, error) {
	if !opencodeClaudeDisableFinal(body, req, backend, provider) {
		return body, nil
	}
	want := req.MaxTokens
	if want <= 0 {
		want = anthropic.DefaultMaxTokens
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, err
	}
	encodedCap, capIsNumber := positiveJSONInt(doc["max_tokens"])
	if capIsNumber && encodedCap == want {
		return body, nil
	}
	encoded, err := json.Marshal(want)
	if err != nil {
		return nil, err
	}
	doc["max_tokens"] = encoded
	return json.Marshal(doc)
}

// opencodeClaudeDisableFinal reports whether the finalized body is the exact
// disabled thinking shape for a selected Claude OpenCode Messages row. It
// scopes to the OpenCode protocol, OpenCode dialect, Messages codec, a
// final-user request, the pinned catalog ids, and the same explicit-disable
// decision as the writer. A positive, no-intent, assistant-final, empty, or
// unmatched body stays false.
func opencodeClaudeDisableFinal(body []byte, req *ir.Request, backend codec, provider *domain.Provider) bool {
	if provider == nil || provider.Protocol != domain.ProtocolOpencode || provider.Reasoning() != domain.ReasoningOpencode || backend.id != codecOpencodeMessages || req == nil {
		return false
	}
	if !opencodeRequestEndsWithUser(req) {
		return false
	}
	spec, ok := opencode.Lookup(opencode.Tier(provider.BaseURL), req.Model)
	if !ok || !thinking.OpencodeAnthropicDisableDecision(spec, thinking.FromIR(req.Thinking)) {
		return false
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return false
	}
	return disabledThinkingShape(doc)
}

// qwenEffortOnlyFinal reports the final effort-only or disabled shape of a
// pinned Qwen Anthropic Messages row. qwen3.8-flash keeps the exact
// effort-only shape. qwen3.8-max also tolerates output_config siblings such as
// format and task_budget because they are not reasoning controls. The model
// must match the catalog row in the selected tier, not only the requested id,
// so the Zen Chat qwen3.8-max row stays out of this Anthropic-only cap restore.
func qwenEffortOnlyFinal(body []byte, req *ir.Request, backend codec, provider *domain.Provider) bool {
	if provider == nil || provider.Protocol != domain.ProtocolOpencode || backend.id != codecOpencodeMessages || req == nil || req.MaxTokens <= 0 {
		return false
	}
	tier := opencode.Tier(provider.BaseURL)
	spec, ok := opencode.Lookup(tier, req.Model)
	if !ok || spec.SDK != "anthropic" || spec.ID != opencode.NormalizeModelID(req.Model) || opencode.AnthropicEffort(spec.ID) != opencode.AnthropicEffortOnly {
		return false
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(body, &doc); err != nil {
		return false
	}
	if spec.ID == "qwen3.8-max" {
		return effortOnlyOutputConfigWithSiblings(doc) || disabledThinkingShape(doc)
	}
	return effortOnlyOutputConfig(doc) || disabledThinkingShape(doc)
}

func disabledThinkingShape(doc map[string]json.RawMessage) bool {
	raw := doc["thinking"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var thinkingObj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &thinkingObj); err != nil || len(thinkingObj) != 1 {
		return false
	}
	typ := thinkingObj["type"]
	if len(typ) == 0 || typ[0] != '"' {
		return false
	}
	var value string
	if err := json.Unmarshal(typ, &value); err != nil || value != "disabled" {
		return false
	}
	if oc, ok := doc["output_config"]; ok && len(oc) > 0 && string(oc) != "null" {
		var output map[string]json.RawMessage
		if err := json.Unmarshal(oc, &output); err != nil {
			return false
		}
		if _, has := output["effort"]; has {
			return false
		}
	}
	return true
}

func effortOnlyOutputConfig(doc map[string]json.RawMessage) bool {
	if len(doc["thinking"]) > 0 && string(doc["thinking"]) != "null" {
		return false
	}
	raw := doc["output_config"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var oc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &oc); err != nil || len(oc) != 1 {
		return false
	}
	effort := oc["effort"]
	if len(effort) == 0 || effort[0] != '"' {
		return false
	}
	var value string
	if err := json.Unmarshal(effort, &value); err != nil || strings.TrimSpace(value) == "" {
		return false
	}
	return true
}

// effortOnlyOutputConfigWithSiblings requires the same effort-only reasoning
// shape but allows other output_config members. A preserved format or task
// budget is caller data, not a reasoning control, so it must not disable cap
// restoration.
func effortOnlyOutputConfigWithSiblings(doc map[string]json.RawMessage) bool {
	if len(doc["thinking"]) > 0 && string(doc["thinking"]) != "null" {
		return false
	}
	raw := doc["output_config"]
	if len(raw) == 0 || string(raw) == "null" {
		return false
	}
	var oc map[string]json.RawMessage
	if err := json.Unmarshal(raw, &oc); err != nil {
		return false
	}
	effort := oc["effort"]
	if len(effort) == 0 || effort[0] != '"' {
		return false
	}
	var value string
	if err := json.Unmarshal(effort, &value); err != nil || strings.TrimSpace(value) == "" {
		return false
	}
	return true
}

func opencodeMessagesEnabledBudget(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var thinkingObj struct {
		Type         string          `json:"type"`
		BudgetTokens json.RawMessage `json:"budget_tokens"`
	}
	if err := json.Unmarshal(raw, &thinkingObj); err != nil {
		return 0, false
	}
	if thinkingObj.Type != "enabled" {
		return 0, false
	}
	return positiveJSONInt(thinkingObj.BudgetTokens)
}

func positiveJSONInt(raw json.RawMessage) (int, bool) {
	if len(raw) == 0 || string(raw) == "null" {
		return 0, false
	}
	var n int
	if err := json.Unmarshal(raw, &n); err != nil || n <= 0 {
		return 0, false
	}
	return n, true
}

// protocolForCodec maps a codec id to a domain protocol for caps resolution.
func protocolForCodec(c codec) domain.Protocol {
	switch c.id {
	case "oai-chat":
		return domain.ProtocolOpenAI
	case "anth-msg":
		return domain.ProtocolAnthropic
	case "oai-responses":
		return domain.ProtocolOpenAIResponses
	case "oai-codex":
		return domain.ProtocolOpenAICodex
	case "claude-code":
		return domain.ProtocolClaudeCode
	case "opencode-chat", "opencode-responses", "opencode-messages":
		return domain.ProtocolOpencode
	case "cursor":
		return domain.ProtocolCursor
	case "kiro":
		return domain.ProtocolKiro
	case "qoder":
		return domain.ProtocolQoder
	case "antigravity":
		return domain.ProtocolAntigravity
	default:
		return domain.ProtocolOpenAI
	}
}

// rewriteModelWithThinking is retained for tests; delegates to FinalizeBody with
// OpenAI protocol defaults when no provider is in scope.
func rewriteModelWithThinking(body []byte, upstreamModel, formatID string) ([]byte, error) {
	proto := domain.ProtocolOpenAI
	dialect := domain.ReasoningOpenAI
	switch formatID {
	case "anth-msg":
		proto = domain.ProtocolAnthropic
		dialect = domain.ReasoningClaude
	case "oai-responses":
		proto = domain.ProtocolOpenAIResponses
	case "oai-codex":
		proto = domain.ProtocolOpenAICodex
		dialect = domain.ReasoningCodex
	}
	return thinking.FinalizeBody(body, upstreamModel, formatID, proto, dialect)
}
