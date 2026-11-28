package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"

	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/sse"
)

type nativeResponsesEvent struct {
	Type        string          `json:"type"`
	OutputIndex *int            `json:"output_index"`
	Item        json.RawMessage `json:"item"`
	Response    *struct {
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
	} `json:"response"`
}

func (a *responsesReplayAttempt) observeIRStream(ev ir.StreamEvent) {
	if a == nil || !a.sourceBound {
		return
	}
	switch ev.Kind {
	case ir.EventReasoningItemDone:
		if ev.Reasoning != nil {
			id := ev.Reasoning.ID
			if id == "" {
				id = ev.ReasoningID
			}
			a.stageReasoning(id, ev.Reasoning.EncryptedContent)
		}
	case ir.EventToolCallStart:
		if ev.ResponsesItemID != "" {
			a.stageItem(ev.ResponsesItemID, "function_call", nil)
		}
	}
}

// noteIRCompletion records an actual completed or supported incomplete
// decoder terminal. A synthesized EventFinish at EOF is not evidence.
func (a *responsesReplayAttempt) noteIRCompletion(status string) {
	if a == nil {
		return
	}
	ok := status == "" || status == "completed" || status == "incomplete"
	a.mu.Lock()
	a.irTerminal = ok
	a.mu.Unlock()
}

// observeCodexTerminal checks raw terminal snapshots independently of the IR
// events that stage delivered items. A late cancellation or empty second
// snapshot can pass through the decoder without changing the delivered IR.
func (a *responsesReplayAttempt) observeCodexTerminal(ev sse.Event, decoded bool) {
	if a == nil || !a.sourceBound {
		return
	}
	var env struct {
		Type     string `json:"type"`
		Response *struct {
			ID     string            `json:"id"`
			Status string            `json:"status"`
			Output []json.RawMessage `json:"output"`
		} `json:"response"`
	}
	if !decoded || json.Unmarshal(ev.Data, &env) != nil || env.Response == nil ||
		(ev.Name != "" && ev.Name != "message" && ev.Name != env.Type) {
		a.rejectNativeTerminal()
		return
	}
	var status string
	switch env.Type {
	case "response.completed":
		status = "completed"
	case "response.incomplete":
		status = "incomplete"
	default:
		a.rejectNativeTerminal()
		return
	}
	if (env.Response.Status != "" && env.Response.Status != status) || len(env.Response.Output) > responsesReplayMaxObserved {
		a.rejectNativeTerminal()
		return
	}
	h := sha256.New()
	writeReplayString(h, status)
	writeReplayString(h, env.Response.ID)
	for _, raw := range env.Response.Output {
		kind, id, cipher, ok := nativeOutputIdentity(raw)
		if !ok {
			// Count untracked slots so removing one cannot hide an order change.
			_, _ = h.Write([]byte{0})
			continue
		}
		_, _ = h.Write([]byte{1})
		_, digest, _, _ := a.identity(kind, id, cipher)
		_, _ = h.Write(digest[:])
	}
	var digest [32]byte
	h.Sum(digest[:0])
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.irTerminal && a.irTerminalDigest != digest {
		a.nativeTerminalConflict = true
		return
	}
	a.irTerminal = true
	a.irTerminalDigest = digest
}

func (a *responsesReplayAttempt) completedIR() bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.irTerminal
}

func (a *responsesReplayAttempt) observeIRResponse(resp *ir.Response) {
	if a == nil || !a.sourceBound || resp == nil {
		return
	}
	var walk func([]ir.ContentBlock)
	walk = func(blocks []ir.ContentBlock) {
		for i := range blocks {
			b := &blocks[i]
			switch b.Type {
			case ir.BlockReasoning:
				if b.ResponsesReasoning != nil {
					a.stageReasoning(b.ResponsesReasoning.ID, b.ResponsesReasoning.EncryptedContent)
				}
			case ir.BlockToolUse:
				if b.ResponsesItemID != "" {
					a.stageItem(b.ResponsesItemID, "function_call", nil)
				}
			case ir.BlockToolResult:
				walk(b.ToolResult)
			}
		}
	}
	walk(resp.Content)
}

// nativeOutputIdentity extracts only provider-owned item identity metadata. It
// never returns the raw item payload.
func nativeOutputIdentity(raw json.RawMessage) (kind, id string, cipher *string, ok bool) {
	var item struct {
		Type             json.RawMessage `json:"type"`
		ID               json.RawMessage `json:"id"`
		EncryptedContent json.RawMessage `json:"encrypted_content"`
	}
	if json.Unmarshal(raw, &item) != nil {
		return "", "", nil, false
	}
	kind, _, err := replayRawString(item.Type)
	if err != nil || kind == "" {
		return "", "", nil, false
	}
	id, _, err = replayRawString(item.ID)
	if err != nil {
		return "", "", nil, false
	}
	if kind == "reasoning" {
		enc, present, err := replayRawString(item.EncryptedContent)
		if err != nil {
			return "", "", nil, false
		}
		if present {
			cipher = &enc
		}
	}
	if id == "" {
		// Only a reasoning ciphertext can identify an item without an id. An
		// absent or explicit empty ciphertext proves nothing. Non-reasoning
		// items still require an id.
		if kind != "reasoning" || cipher == nil || *cipher == "" {
			return "", "", nil, false
		}
		return kind, id, cipher, true
	}
	return kind, id, cipher, true
}

func (a *responsesReplayAttempt) stageLocked(key [32]byte, next stagedResponsesIdentity) {
	if !a.sourceBound || a.overflow {
		return
	}
	if a.stage == nil {
		a.stage = make(map[[32]byte]stagedResponsesIdentity)
	}
	existing, ok := a.stage[key]
	if !ok {
		if len(a.stage) >= responsesReplayMaxObserved {
			a.overflow = true
			return
		}
		a.stage[key] = next
		return
	}
	if existing.conflict {
		return
	}
	merged, conflict, replace := mergeStagedIdentity(existing, next)
	if conflict {
		existing.conflict = true
		a.stage[key] = existing
		return
	}
	if replace {
		a.stage[key] = merged
	}
}

func (a *responsesReplayAttempt) markConflictKeyLocked(key [32]byte) {
	if key == ([32]byte{}) || a.overflow {
		return
	}
	if a.stage == nil {
		a.stage = make(map[[32]byte]stagedResponsesIdentity)
	}
	item, ok := a.stage[key]
	if !ok {
		if len(a.stage) >= responsesReplayMaxObserved {
			a.overflow = true
			return
		}
		item.key = key
	}
	item.conflict = true
	a.stage[key] = item
}

// observeNativeSSE stages only authoritative output_item.done snapshots. The
// terminal output array validates them and supplies terminal-only items.
func (a *responsesReplayAttempt) observeNativeSSE(ev sse.Event) (terminal bool) {
	if a == nil || !a.sourceBound {
		return false
	}
	data := bytes.TrimSpace(ev.Data)
	if len(data) == 0 || data[0] != '{' {
		return false
	}
	var env nativeResponsesEvent
	if json.Unmarshal(data, &env) != nil {
		return false
	}
	typ := env.Type
	if typ == "" {
		typ = ev.Name
	}
	switch {
	case typ == "response.output_item.done":
		kind, id, cipher, ok := nativeOutputIdentity(env.Item)
		if !ok {
			return false
		}
		key, digest, hasCipher, ok := a.identity(kind, id, cipher)
		if !ok {
			return false
		}
		next := stagedResponsesIdentity{key: key, digest: digest, hasCipher: hasCipher}
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.nativeTerminalSeen {
			// A done frame after the terminal must agree with the terminal
			// identity at the same index; it never expands enrollment.
			if env.OutputIndex != nil {
				if final, exists := a.nativeFinal[*env.OutputIndex]; !exists || final.key != key || final.digest != digest || final.hasCipher != hasCipher {
					a.nativeTerminalConflict = true
				}
			} else {
				// An indexless snapshot can confirm but cannot add to the final identities.
				matches := 0
				for _, final := range a.nativeFinal {
					if final.key == key && final.digest == digest && final.hasCipher == hasCipher {
						matches++
					}
				}
				if matches != 1 {
					a.nativeTerminalConflict = true
				}
			}
			return false
		}
		if a.nativeDone == nil {
			a.nativeDone = make(map[int]stagedResponsesIdentity)
			a.nativeByID = make(map[[32]byte]stagedResponsesIdentity)
			a.nativeIDIndex = make(map[[32]byte]int)
			a.nativeConflict = make(map[int]bool)
			a.nativeIDConflict = make(map[[32]byte]bool)
		}
		if env.OutputIndex != nil {
			index := *env.OutputIndex
			if _, exists := a.nativeDone[index]; !exists && len(a.nativeDone) >= responsesReplayMaxObserved {
				a.overflow = true
				return false
			}
			if old, exists := a.nativeDone[index]; exists {
				if old.key != key {
					a.nativeConflict[index] = true
				} else if merged, conflict, replace := mergeStagedIdentity(old, next); conflict {
					a.nativeConflict[index] = true
				} else if replace {
					next = merged
				}
			}
			a.nativeDone[index] = next
			if previous, exists := a.nativeIDIndex[key]; exists {
				if previous != index {
					a.nativeIDConflict[key] = true
				}
			} else {
				a.nativeIDIndex[key] = index
			}
		}
		if _, exists := a.nativeByID[key]; !exists && len(a.nativeByID) >= responsesReplayMaxObserved {
			a.overflow = true
			return false
		}
		if old, exists := a.nativeByID[key]; exists {
			if merged, conflict, replace := mergeStagedIdentity(old, next); conflict {
				a.nativeIDConflict[key] = true
			} else if replace {
				a.nativeByID[key] = merged
			}
		} else {
			a.nativeByID[key] = next
		}
		return false
	case typ == "response.completed" || typ == "response.incomplete":
		if env.Response == nil {
			return false
		}
		switch env.Response.Status {
		case "", "completed", "incomplete":
		default:
			return false
		}
		a.stageNativeTerminal(env.Response.Output)
		return true
	default:
		return false
	}
}

func (a *responsesReplayAttempt) rejectNativeTerminal() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.nativeTerminalConflict = true
}

func (a *responsesReplayAttempt) stageNativeTerminal(output []json.RawMessage) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.sourceBound || a.overflow || a.nativeTerminalConflict {
		return
	}
	if a.nativeTerminalSeen {
		if len(output) > responsesReplayMaxObserved {
			a.overflow = true
			return
		}
		if !a.nativeTerminalMatchesLocked(output) {
			a.nativeTerminalConflict = true
		}
		return
	}
	a.nativeTerminalSeen = true
	a.stage = make(map[[32]byte]stagedResponsesIdentity)
	if len(output) > responsesReplayMaxObserved {
		a.overflow = true
		return
	}
	if a.nativeDone == nil {
		a.nativeDone = make(map[int]stagedResponsesIdentity)
		a.nativeByID = make(map[[32]byte]stagedResponsesIdentity)
		a.nativeIDIndex = make(map[[32]byte]int)
		a.nativeConflict = make(map[int]bool)
		a.nativeIDConflict = make(map[[32]byte]bool)
	}
	final := make(map[int]stagedResponsesIdentity, len(output))
	terminalIndex := make(map[[32]byte]int, len(output))
	for index, raw := range output {
		kind, id, cipher, ok := nativeOutputIdentity(raw)
		if !ok {
			continue
		}
		key, digest, hasCipher, ok := a.identity(kind, id, cipher)
		if !ok {
			continue
		}
		next := stagedResponsesIdentity{key: key, digest: digest, hasCipher: hasCipher}
		final[index] = next
		conflict := a.nativeConflict[index] || a.nativeIDConflict[key]
		if done, exists := a.nativeDone[index]; exists {
			if done.key != key || (done.hasCipher && (!hasCipher || done.digest != digest)) {
				conflict = true
			}
		}
		if previous, exists := a.nativeIDIndex[key]; exists && previous != index {
			conflict = true
		}
		if previous, exists := terminalIndex[key]; exists && previous != index {
			conflict = true
		}
		if done, exists := a.nativeByID[key]; exists && done.hasCipher && (!hasCipher || done.digest != digest) {
			conflict = true
		}
		terminalIndex[key] = index
		if conflict {
			a.markConflictKeyLocked(key)
			continue
		}
		a.stageLocked(key, next)
	}
	a.nativeFinal = final
}

// nativeTerminalMatchesLocked requires every later terminal to repeat exactly
// the first terminal identities at the same output indexes.
func (a *responsesReplayAttempt) nativeTerminalMatchesLocked(output []json.RawMessage) bool {
	seen := make(map[int]bool, len(output))
	for index, raw := range output {
		kind, id, cipher, ok := nativeOutputIdentity(raw)
		if !ok {
			continue
		}
		key, digest, hasCipher, ok := a.identity(kind, id, cipher)
		if !ok {
			continue
		}
		final, exists := a.nativeFinal[index]
		if !exists || final.key != key || final.digest != digest || final.hasCipher != hasCipher {
			return false
		}
		seen[index] = true
	}
	return len(seen) == len(a.nativeFinal)
}

// observeNativeUnary stages the final unary output. Only an explicit completed
// or incomplete status is authoritative, and no response bytes are modified.
func (a *responsesReplayAttempt) observeNativeUnary(body []byte) bool {
	if a == nil || !a.sourceBound {
		return false
	}
	var resp struct {
		Status string            `json:"status"`
		Output []json.RawMessage `json:"output"`
	}
	if json.Unmarshal(body, &resp) != nil {
		return false
	}
	if resp.Status != "completed" && resp.Status != "incomplete" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.stage = make(map[[32]byte]stagedResponsesIdentity)
	a.nativeDone = make(map[int]stagedResponsesIdentity)
	a.nativeByID = make(map[[32]byte]stagedResponsesIdentity)
	a.nativeIDIndex = make(map[[32]byte]int)
	a.nativeConflict = make(map[int]bool)
	a.nativeIDConflict = make(map[[32]byte]bool)
	if a.overflow || len(resp.Output) > responsesReplayMaxObserved {
		a.overflow = true
		return false
	}
	terminalIndex := make(map[[32]byte]int, len(resp.Output))
	for index, raw := range resp.Output {
		kind, id, cipher, ok := nativeOutputIdentity(raw)
		if !ok {
			continue
		}
		key, digest, hasCipher, ok := a.identity(kind, id, cipher)
		if !ok {
			continue
		}
		conflict := a.nativeIDConflict[key]
		if previous, exists := terminalIndex[key]; exists && previous != index {
			conflict = true
		}
		terminalIndex[key] = index
		if conflict {
			a.markConflictKeyLocked(key)
			continue
		}
		a.stageLocked(key, stagedResponsesIdentity{key: key, digest: digest, hasCipher: hasCipher})
	}
	return !a.overflow
}
