package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"airouter/internal/proxy/ir"
)

type responsesReplayRequest struct {
	scope   string
	comboID int64
}

type responsesReplayInput struct {
	req    *responsesReplayRequest
	unsafe string
}

const responsesReplayUnsafeOpaque = "non-reasoning encrypted Responses state is not supported"

// inspectResponsesReplayRequest accepts only a scoped, explicit
// store:false, inline stateless Responses request. A valid but unsupported
// feature returns no request and no error so the old policy still applies.
// Case-variant wire fields return an unsafe message because the scoped
// inspection and the native scrub must agree on exact field spelling.
func inspectResponsesReplayRequest(body []byte, scope string, comboID int64) (*responsesReplayRequest, string) {
	if scope == "" || comboID == 0 {
		return nil, ""
	}
	root, err := jsonObjectMembers(body)
	if err != nil {
		if jsonTopLevelStoreFalse(body) {
			return nil, "ambiguous JSON object keys"
		}
		return nil, ""
	}
	store, ok := root["store"]
	if !ok || !bytes.Equal(bytes.TrimSpace(store), []byte("false")) {
		// Absent, null, true, and non-boolean store values stay outside this
		// policy. null is not an explicit false.
		return nil, ""
	}
	if err := rejectDuplicateJSONKeys(body); err != nil {
		return nil, "ambiguous JSON object keys"
	}
	if err := rejectNonCanonicalKeys(root, responsesReplayRootFields); err != nil {
		return nil, "ambiguous case-variant field"
	}
	for _, key := range []string{"previous_response_id", "conversation", "background", "context_management"} {
		if raw, ok := root[key]; ok && !jsonNullish(raw) {
			return nil, ""
		}
	}
	if raw, ok := root["tools"]; ok && !jsonNullish(raw) {
		var tools []json.RawMessage
		if json.Unmarshal(raw, &tools) != nil {
			return nil, "tools must be an array"
		}
		for _, rawTool := range tools {
			members, err := jsonObjectMembers(rawTool)
			if err != nil {
				return nil, "tool must be an object"
			}
			if err := rejectNonCanonicalKeys(members, responsesReplayToolFields); err != nil {
				return nil, "tool has ambiguous case-variant fields"
			}
			typ, present, err := replayRawString(members["type"])
			if err != nil {
				return nil, "tool type must be a string"
			}
			if present && typ != "" && typ != "function" {
				return nil, ""
			}
		}
	}
	if raw, ok := root["include"]; ok {
		var includes []json.RawMessage
		if json.Unmarshal(raw, &includes) == nil {
			for _, value := range includes {
				if field, _, err := replayRawString(value); err == nil && strings.EqualFold(field, "output.encrypted_content") {
					return nil, responsesReplayUnsafeOpaque
				}
			}
		}
	}
	input, ok := root["input"]
	if !ok || jsonNullish(input) {
		return &responsesReplayRequest{scope: scope, comboID: comboID}, ""
	}
	trimmedInput := bytes.TrimSpace(input)
	if len(trimmedInput) == 0 {
		return nil, "input must be a string or array"
	}
	if trimmedInput[0] == '"' {
		// A top-level string is initial stateless text. It carries no opaque
		// item reference, so later output can still be tracked normally.
		var text string
		if json.Unmarshal(input, &text) != nil {
			return nil, "input must be a string"
		}
		return &responsesReplayRequest{scope: scope, comboID: comboID}, ""
	}
	var items []json.RawMessage
	if json.Unmarshal(input, &items) != nil {
		return nil, "input must be an array"
	}
	if len(items) > responsesReplayMaxInputItems {
		return nil, "too many input items"
	}
	for _, rawItem := range items {
		trimmed := bytes.TrimSpace(rawItem)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return nil, "input item must be an object"
		}
		members, err := jsonObjectMembers(rawItem)
		if err != nil {
			return nil, "input item must be an object"
		}
		if err := rejectNonCanonicalKeys(members, responsesReplayItemFields); err != nil {
			return nil, "input item has ambiguous case-variant fields"
		}
		typ, present, err := replayRawString(members["type"])
		if err != nil {
			return nil, "input item type must be a string"
		}
		if !present {
			typ = ""
		}
		switch typ {
		case "", "message", "function_call", "function_call_output":
			if rawID, ok := members["id"]; ok {
				if _, _, err := replayRawString(rawID); err != nil {
					return nil, "input item id must be a string"
				}
			}
			// Newer Codex payloads can carry encryption on messages, function
			// calls, or nested tool output. The IR does not model those fields,
			// so admitting the item would silently drop opaque state.
			if hasOpaqueCipherField(rawItem, false) {
				return nil, responsesReplayUnsafeOpaque
			}
		case "reasoning":
			if err := validateReplayReasoningMembers(members); err != nil {
				return nil, err.Error()
			}
			// A reasoning item owns only its top-level encrypted_content.
			if hasOpaqueCipherField(rawItem, true) {
				return nil, responsesReplayUnsafeOpaque
			}
		default:
			return nil, ""
		}
	}
	return &responsesReplayRequest{scope: scope, comboID: comboID}, ""
}

var (
	responsesReplayRootFields = []string{
		"store", "input", "tools", "include", "previous_response_id", "conversation",
		"background", "context_management",
	}
	responsesReplayItemFields = []string{
		"type", "id", "encrypted_content", "summary", "call_id", "name",
		"arguments", "role", "content", "output",
	}
	responsesReplayToolFields = []string{"type"}
	responsesReplayPartFields = []string{"type", "text"}
)

// jsonTopLevelStoreFalse is the tolerant duplicate-key probe used only after a
// strict top-level parse fails. It confirms an explicit store:false is present
// before the malformed shape is rejected locally instead of falling back.
func jsonTopLevelStoreFalse(raw []byte) bool {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return false
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return false
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return false
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return false
		}
		if key == "store" && bytes.Equal(bytes.TrimSpace(value), []byte("false")) {
			return true
		}
	}
	return false
}

// rejectNonCanonicalKeys rejects a case-variant spelling of a field that the
// scoped inspector or native scrub reads. A last-wins decoder must not let
// "ID" survive a scrub for "id".
func rejectNonCanonicalKeys(members map[string]json.RawMessage, canonical []string) error {
	for key := range members {
		for _, want := range canonical {
			if key != want && strings.EqualFold(key, want) {
				return errors.New("case-variant field")
			}
		}
	}
	return nil
}

// jsonObjectMembers decodes one JSON object with exact key spellings. Exact
// duplicate keys are rejected so a last-wins map cannot hide store:false.
func jsonObjectMembers(raw []byte) (map[string]json.RawMessage, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return nil, errors.New("not an object")
	}
	out := map[string]json.RawMessage{}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return nil, errors.New("object key is not a string")
		}
		if _, exists := out[key]; exists {
			return nil, errors.New("duplicate object key")
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, err
		}
		out[key] = value
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return nil, errors.New("trailing JSON value")
		}
		return nil, err
	}
	return out, nil
}

func jsonNullish(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null"))
}

func replayRawString(raw json.RawMessage) (string, bool, error) {
	if jsonNullish(raw) {
		return "", false, nil
	}
	var s string
	if json.Unmarshal(raw, &s) != nil {
		return "", false, errors.New("not a string")
	}
	return s, true, nil
}

// hasOpaqueCipherField detects the known encrypted aliases that the IR drops.
// allowRootEncryptedContent exempts only the reasoning item's own supported
// field; every nested occurrence and encrypted_function_args stay unsafe.
func hasOpaqueCipherField(raw json.RawMessage, allowRootEncryptedContent bool) bool {
	// The input has already passed JSON validation. Walk its bounded nesting
	// once; decoding a RawMessage subtree at each level would copy it repeatedly.
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var scan func(bool) bool
	scan = func(root bool) bool {
		tok, err := dec.Token()
		if err != nil {
			return true
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return false
		}
		for dec.More() {
			if delim == '{' {
				tok, err := dec.Token()
				key, ok := tok.(string)
				if err != nil || !ok || strings.EqualFold(key, "encrypted_function_args") ||
					(strings.EqualFold(key, "encrypted_content") && !(root && allowRootEncryptedContent)) {
					return true
				}
			}
			if scan(false) {
				return true
			}
		}
		_, err = dec.Token()
		return err != nil
	}
	return scan(true)
}

func validateReplayReasoningMembers(members map[string]json.RawMessage) error {
	if _, _, err := replayRawString(members["id"]); err != nil {
		return errors.New("reasoning item id must be a string")
	}
	if _, _, err := replayRawString(members["encrypted_content"]); err != nil {
		return errors.New("reasoning item encrypted_content must be a string")
	}
	summary := members["summary"]
	if jsonNullish(summary) {
		return nil
	}
	var parts []json.RawMessage
	if json.Unmarshal(summary, &parts) != nil {
		return errors.New("reasoning item summary must be an array")
	}
	for _, rawPart := range parts {
		trimmed := bytes.TrimSpace(rawPart)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return errors.New("reasoning summary part must be an object")
		}
		members, err := jsonObjectMembers(rawPart)
		if err != nil {
			return errors.New("reasoning summary part must be an object")
		}
		if err := rejectNonCanonicalKeys(members, responsesReplayPartFields); err != nil {
			return errors.New("reasoning summary part has ambiguous case-variant fields")
		}
		if _, _, err := replayRawString(members["type"]); err != nil {
			return errors.New("reasoning summary type must be a string")
		}
		if _, _, err := replayRawString(members["text"]); err != nil {
			return errors.New("reasoning summary text must be a string")
		}
	}
	return nil
}

// rejectDuplicateJSONKeys rejects exact and case-insensitive duplicate object
// keys at every nesting level. A last-wins decoder must not hide state.
func rejectDuplicateJSONKeys(raw []byte) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var walk func() error
	walk = func() error {
		tok, err := dec.Token()
		if err != nil {
			return err
		}
		delim, ok := tok.(json.Delim)
		if !ok {
			return nil
		}
		switch delim {
		case '{':
			seen := map[string]bool{}
			for dec.More() {
				keyTok, err := dec.Token()
				if err != nil {
					return err
				}
				key, ok := keyTok.(string)
				if !ok {
					return errors.New("object key is not a string")
				}
				folded := strings.ToLower(key)
				if seen[folded] {
					return errors.New("duplicate object key")
				}
				seen[folded] = true
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		case '[':
			for dec.More() {
				if err := walk(); err != nil {
					return err
				}
			}
			_, err = dec.Token()
			return err
		default:
			return errors.New("unexpected JSON delimiter")
		}
	}
	if err := walk(); err != nil {
		return err
	}
	if _, err := dec.Token(); err != io.EOF {
		if err == nil {
			return errors.New("trailing JSON value")
		}
		return err
	}
	return nil
}

// jsonFieldValueSpan locates one top-level object member without reordering or
// normalizing any other bytes.
func jsonFieldValueSpan(body []byte, field string) (start, end int, ok bool, err error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	tok, err := dec.Token()
	if err != nil {
		return 0, 0, false, err
	}
	if delim, ok := tok.(json.Delim); !ok || delim != '{' {
		return 0, 0, false, errors.New("not an object")
	}
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return 0, 0, false, err
		}
		key, _ := keyTok.(string)
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return 0, 0, false, err
		}
		if key != field {
			continue
		}
		end64 := dec.InputOffset()
		start64 := end64 - int64(len(value))
		if start64 < 0 || end64 > int64(len(body)) {
			return 0, 0, false, errors.New("invalid field span")
		}
		return int(start64), int(end64), true, nil
	}
	return 0, 0, false, nil
}

type nativeReplayInputItem struct {
	raw      json.RawMessage
	typ      string
	id       string
	cipher   *string
	hasState bool
	visible  bool
}

func (i nativeReplayInputItem) keeps(attempt *responsesReplayAttempt) bool {
	return attempt.matchesReasoning(i.id, i.cipher)
}

func (i nativeReplayInputItem) keepsID(attempt *responsesReplayAttempt) bool {
	if i.id == "" {
		return true
	}
	if i.typ == "reasoning" {
		return i.keeps(attempt)
	}
	return attempt.matchesItem(i.typ, i.id, nil)
}

func parseNativeReplayInputItem(raw json.RawMessage) (nativeReplayInputItem, error) {
	item := nativeReplayInputItem{raw: append(json.RawMessage(nil), raw...)}
	members, err := jsonObjectMembers(raw)
	if err != nil {
		return item, errors.New("input item must be an object")
	}
	item.typ, _, err = replayRawString(members["type"])
	if err != nil {
		return item, err
	}
	item.id, _, err = replayRawString(members["id"])
	if err != nil {
		return item, err
	}
	if item.typ != "reasoning" {
		return item, nil
	}
	cipher, present, err := replayRawString(members["encrypted_content"])
	if err != nil {
		return item, err
	}
	if present {
		item.cipher = &cipher
	}
	item.hasState = item.id != "" || item.cipher != nil
	item.visible, err = reasoningSummaryVisible(members["summary"])
	return item, err
}

func reasoningSummaryVisible(raw json.RawMessage) (bool, error) {
	if jsonNullish(raw) {
		return false, nil
	}
	var parts []struct {
		Text string `json:"text"`
	}
	if json.Unmarshal(raw, &parts) != nil {
		return false, errors.New("reasoning summary must be an array")
	}
	for _, part := range parts {
		if part.Text != "" {
			return true, nil
		}
	}
	return false, nil
}

func fallbackNativeReasoning(raw json.RawMessage) (json.RawMessage, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return nil, errors.New("reasoning item must be an object")
	}
	delete(obj, "id")
	delete(obj, "encrypted_content")
	delete(obj, "status")
	return json.Marshal(obj)
}

func stripNativeItemID(raw json.RawMessage) (json.RawMessage, bool, error) {
	var obj map[string]json.RawMessage
	if json.Unmarshal(raw, &obj) != nil {
		return raw, false, errors.New("input item must be an object")
	}
	if _, ok := obj["id"]; !ok {
		return raw, false, nil
	}
	delete(obj, "id")
	out, err := json.Marshal(obj)
	return out, true, err
}

func projectResponsesReplayNative(body []byte, attempt *responsesReplayAttempt) ([]byte, bool, error) {
	if attempt == nil {
		return body, false, nil
	}
	start, end, ok, err := jsonFieldValueSpan(body, "input")
	if err != nil {
		return nil, false, err
	}
	if !ok {
		return body, false, nil
	}
	input := body[start:end]
	if len(bytes.TrimSpace(input)) == 0 || bytes.TrimSpace(input)[0] != '[' {
		return body, false, nil
	}
	var raws []json.RawMessage
	if json.Unmarshal(input, &raws) != nil {
		return nil, false, errors.New("input must be an array")
	}
	items := make([]nativeReplayInputItem, len(raws))
	needsProjection := false
	for i, raw := range raws {
		item, err := parseNativeReplayInputItem(raw)
		if err != nil {
			return nil, false, err
		}
		items[i] = item
		if item.typ == "reasoning" && item.hasState && !item.keeps(attempt) {
			needsProjection = true
		}
		if item.typ != "reasoning" && item.id != "" && !item.keepsID(attempt) {
			needsProjection = true
		}
	}
	if !needsProjection {
		return body, false, nil
	}
	kept := make([]json.RawMessage, 0, len(items))
	for _, item := range items {
		switch item.typ {
		case "reasoning":
			if !item.hasState || item.keeps(attempt) {
				kept = append(kept, item.raw)
				continue
			}
			if !item.visible {
				continue
			}
			fallback, err := fallbackNativeReasoning(item.raw)
			if err != nil {
				return nil, false, err
			}
			kept = append(kept, fallback)
		default:
			if item.id != "" && !item.keepsID(attempt) {
				stripped, _, err := stripNativeItemID(item.raw)
				if err != nil {
					return nil, false, err
				}
				kept = append(kept, stripped)
				continue
			}
			kept = append(kept, item.raw)
		}
	}
	var out bytes.Buffer
	out.WriteByte('[')
	for i, raw := range kept {
		if i > 0 {
			out.WriteByte(',')
		}
		out.Write(raw)
	}
	out.WriteByte(']')
	next := make([]byte, 0, len(body)-(end-start)+out.Len())
	next = append(next, body[:start]...)
	next = append(next, out.Bytes()...)
	next = append(next, body[end:]...)
	return next, true, nil
}

func blocksNeedResponsesReplayProjection(blocks []ir.ContentBlock, attempt *responsesReplayAttempt) bool {
	for i := range blocks {
		b := &blocks[i]
		switch b.Type {
		case ir.BlockReasoning:
			rr := b.ResponsesReasoning
			if rr != nil && rr.ProviderState() && !attempt.matchesReasoning(rr.ID, rr.EncryptedContent) {
				return true
			}
		case ir.BlockToolUse:
			if b.ResponsesItemID != "" && !attempt.matchesToolID(b.ResponsesItemID) {
				return true
			}
		case ir.BlockToolResult:
			if blocksNeedResponsesReplayProjection(b.ToolResult, attempt) {
				return true
			}
		}
	}
	return false
}

func projectResponsesReplayBlock(block ir.ContentBlock, attempt *responsesReplayAttempt) (ir.ContentBlock, bool) {
	switch block.Type {
	case ir.BlockReasoning:
		rr := block.ResponsesReasoning
		if rr == nil || !rr.ProviderState() || attempt.matchesReasoning(rr.ID, rr.EncryptedContent) {
			return block, true
		}
		parts := append([]ir.ReasoningSummaryPart(nil), rr.Summary...)
		if len(parts) == 0 && block.Text != "" {
			parts = []ir.ReasoningSummaryPart{{Type: "summary_text", Text: block.Text}}
		}
		summary := (&ir.ResponsesReasoning{Summary: parts}).ReadableText()
		if summary == "" {
			return ir.ContentBlock{}, false
		}
		block.Text = summary
		block.ResponsesReasoning = &ir.ResponsesReasoning{Summary: parts}
		return block, true
	case ir.BlockToolUse:
		if block.ResponsesItemID != "" && !attempt.matchesToolID(block.ResponsesItemID) {
			block.ResponsesItemID = ""
		}
		return block, true
	case ir.BlockToolResult:
		next := make([]ir.ContentBlock, 0, len(block.ToolResult))
		for _, nested := range block.ToolResult {
			projected, keep := projectResponsesReplayBlock(nested, attempt)
			if keep {
				next = append(next, projected)
			}
		}
		block.ToolResult = next
		return block, true
	default:
		return block, true
	}
}

// projectResponsesReplayIR keeps opaque reasoning only when the selected
// destination owns that exact identity. A miss becomes the existing portable
// summary representation; an item with no visible summary is omitted.
func projectResponsesReplayIR(req *ir.Request, attempt *responsesReplayAttempt) (bool, error) {
	if req == nil || attempt == nil {
		return false, nil
	}
	needed := false
	for i := range req.Messages {
		if blocksNeedResponsesReplayProjection(req.Messages[i].Content, attempt) {
			needed = true
			break
		}
	}
	if !needed {
		return false, nil
	}
	for i := range req.Messages {
		content := make([]ir.ContentBlock, 0, len(req.Messages[i].Content))
		for _, block := range req.Messages[i].Content {
			projected, keep := projectResponsesReplayBlock(block, attempt)
			if keep {
				content = append(content, projected)
			}
		}
		req.Messages[i].Content = content
	}
	return true, nil
}

func responsesReplayProjectionError() attemptResult {
	return terminal(http.StatusBadRequest, "invalid stateless Responses projection", "invalid_request_error")
}
