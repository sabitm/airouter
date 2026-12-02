package responses

import (
	"bytes"
	"encoding/json"
	"fmt"

	"airouter/internal/domain"
	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/thinking"
)

// DecodeRequest parses an OpenAI Responses request into the IR.
func DecodeRequest(body []byte) (*ir.Request, error) {
	var req request
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, fmt.Errorf("responses: decode request: %w", err)
	}
	out := &ir.Request{
		Model:          req.Model,
		System:         req.Instructions,
		Temperature:    req.Temperature,
		TopP:           req.TopP,
		Stream:         req.Stream,
		PromptCacheKey: req.PromptCacheKey,
		Store:          req.Store,
	}
	if req.Include != nil {
		include, err := decodeInclude(*req.Include)
		if err != nil {
			return nil, err
		}
		out.Include = include
	}
	if req.MaxOutputTokens != nil {
		out.MaxTokens = *req.MaxOutputTokens
	}
	for _, t := range req.Tools {
		if t.Type != "" && t.Type != "function" {
			// Hosted, custom, and unknown definitions have no portable IR form.
			// Mark the request so routing keeps it on a native Responses target.
			out.ResponsesNativeTools = true
			continue
		}
		out.Tools = append(out.Tools, ir.Tool{Name: t.Name, Description: t.Description, Parameters: t.Parameters, Strict: t.Strict})
	}
	choice, nativeChoice := decodeToolChoice(req.ToolChoice)
	out.ToolChoice = choice
	out.ResponsesNativeTools = out.ResponsesNativeTools || nativeChoice
	out.OutputFormat = decodeResponseTextFormat(req.Text)
	msgs, err := decodeInput(req.Input, &out.System)
	if err != nil {
		return nil, err
	}
	out.Messages = msgs
	if req.Reasoning != nil {
		out.Thinking = thinking.ToIR(thinking.FromOpenAIEffort(req.Reasoning.Effort))
	}
	return out, nil
}

// decodeInput converts the Responses `input` (string or item array) to IR
// messages. system/developer message items are folded into systemOut. Supported
// reasoning fields are decoded strictly so malformed opaque state fails the
// request instead of being dropped; every other item kind keeps its legacy
// leniency.
func decodeInput(raw json.RawMessage, systemOut *string) ([]ir.Message, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil && s != "" {
			return []ir.Message{{Role: ir.RoleUser, Content: []ir.ContentBlock{{Type: ir.BlockText, Text: s}}}}, nil
		}
		return nil, nil
	}
	var raws []json.RawMessage
	if json.Unmarshal(raw, &raws) != nil {
		return nil, nil
	}

	var msgs []ir.Message
	// appendBlock attaches a block to a trailing message of the wanted role,
	// creating one if the last message is a different role. This groups adjacent
	// function_call blocks into one assistant turn and function_call_output
	// blocks into one user turn, matching Anthropic's required shape.
	appendBlock := func(role ir.Role, b ir.ContentBlock) {
		if n := len(msgs); n > 0 && msgs[n-1].Role == role {
			msgs[n-1].Content = append(msgs[n-1].Content, b)
			return
		}
		msgs = append(msgs, ir.Message{Role: role, Content: []ir.ContentBlock{b}})
	}

	for _, rawItem := range raws {
		// A non-object or unclassifiable sibling preserves the legacy leniency of
		// skipping that element. It must not discard reasoning state that was
		// already decoded, and it must not hide a malformed reasoning item: those
		// are decoded strictly below and return a payload-free error.
		var head struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(rawItem, &head) != nil {
			continue
		}
		if head.Type == "reasoning" {
			block, err := decodeReasoningInputItem(rawItem)
			if err != nil {
				return nil, err
			}
			appendBlock(ir.RoleAssistant, block)
			continue
		}
		var it inputItem
		if err := json.Unmarshal(rawItem, &it); err != nil {
			if head.Type == "" || head.Type == "message" {
				if msg := malformedRefusalInput(rawItem); msg != "" {
					return nil, fmt.Errorf("%s", msg)
				}
			}
			continue
		}
		switch it.Type {
		case "", "message":
			if it.Role == "system" || it.Role == "developer" {
				if s := contentToText(it.Content); s != "" {
					if *systemOut != "" {
						*systemOut += "\n\n"
					}
					*systemOut += s
				}
				continue
			}
			role := ir.RoleUser
			if it.Role == "assistant" {
				role = ir.RoleAssistant
			}
			if msg := malformedRefusalContent(it.Content); msg != "" {
				return nil, fmt.Errorf("%s", msg)
			}
			blocks := decodeParts(it.Content)
			if role == ir.RoleAssistant && len(msgs) > 0 && msgs[len(msgs)-1].Role == ir.RoleAssistant {
				msgs[len(msgs)-1].Content = append(msgs[len(msgs)-1].Content, blocks...)
			} else {
				msgs = append(msgs, ir.Message{Role: role, Content: blocks})
			}
		case "function_call":
			appendBlock(ir.RoleAssistant, ir.ContentBlock{
				Type: ir.BlockToolUse, ToolID: it.CallID, ToolName: it.Name, ToolInput: rawArgs(it.Arguments),
				ResponsesItemID: it.ID,
			})
		case "function_call_output":
			appendBlock(ir.RoleUser, ir.ContentBlock{
				Type:       ir.BlockToolResult,
				ToolUseID:  it.CallID,
				ToolResult: toolResultBlocks(it.Output),
			})
		}
	}
	return msgs, nil
}

// malformedRefusalInput reports a message item whose recognized refusal part
// has an invalid supported field. The message names the family only.
func malformedRefusalInput(rawItem json.RawMessage) string {
	var item struct {
		Content json.RawMessage `json:"content"`
	}
	if json.Unmarshal(rawItem, &item) != nil {
		return ""
	}
	return malformedRefusalContent(item.Content)
}

func malformedRefusalContent(raw json.RawMessage) string {
	if len(raw) == 0 || raw[0] != '[' {
		return ""
	}
	var parts []json.RawMessage
	if json.Unmarshal(raw, &parts) != nil {
		return ""
	}
	for _, rawPart := range parts {
		var head struct {
			Type    string          `json:"type"`
			Refusal json.RawMessage `json:"refusal"`
		}
		if json.Unmarshal(rawPart, &head) != nil || head.Type != "refusal" {
			continue
		}
		if !isNullish(head.Refusal) {
			var s string
			if json.Unmarshal(head.Refusal, &s) != nil {
				return "responses: malformed refusal content"
			}
		}
	}
	return ""
}

func decodeParts(raw json.RawMessage) []ir.ContentBlock {
	if len(raw) == 0 {
		return nil
	}
	if raw[0] == '"' {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return []ir.ContentBlock{{Type: ir.BlockText, Text: s}}
		}
		return nil
	}
	var parts []contentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		return nil
	}
	var blocks []ir.ContentBlock
	for _, p := range parts {
		block, ok := contentPartBlock(p)
		if !ok {
			continue
		}
		blocks = append(blocks, block)
	}
	return blocks
}

// decodeToolChoice maps only portable function choices to IR. A non-function or
// unknown shape sets native because the original tool_choice bytes are the only
// faithful representation. Absent and null mean no choice.
func decodeToolChoice(raw json.RawMessage) (*ir.ToolChoice, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil, false
	}
	if trimmed[0] == '"' {
		var s string
		if json.Unmarshal(trimmed, &s) != nil {
			return nil, true
		}
		switch s {
		case "auto":
			return &ir.ToolChoice{Type: ir.ToolChoiceAuto}, false
		case "none":
			return &ir.ToolChoice{Type: ir.ToolChoiceNone}, false
		case "required":
			return &ir.ToolChoice{Type: ir.ToolChoiceAny}, false
		}
		return nil, true
	}
	var obj struct {
		Type string `json:"type"`
		Name string `json:"name"`
	}
	if trimmed[0] != '{' || json.Unmarshal(trimmed, &obj) != nil {
		return nil, true
	}
	if obj.Type != "function" || obj.Name == "" {
		return nil, true
	}
	return &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: obj.Name}, false
}

// decodeInclude validates each Responses include entry as a JSON string and
// returns them in caller order. An invalid entry reports its index only; it
// never echoes the caller's value.
func decodeInclude(raws []json.RawMessage) (*[]string, error) {
	out := make([]string, 0, len(raws))
	for i, raw := range raws {
		var v any
		err := json.Unmarshal(raw, &v)
		s, ok := v.(string)
		if err != nil || !ok {
			return nil, fmt.Errorf("responses: decode request: include[%d]: expected a JSON string", i)
		}
		out = append(out, s)
	}
	return &out, nil
}

// EncodeRequest renders the IR as an OpenAI Responses request body. Used when
// Responses is the backend format. Tools are flattened (the Responses function
// tool keeps name/description/parameters at the top level, unlike Chat).
func EncodeRequest(req *ir.Request) ([]byte, error) {
	out := map[string]any{
		"model":  req.Model,
		"input":  encodeInput(req),
		"stream": req.Stream,
	}
	if req.System != "" {
		out["instructions"] = req.System
	}
	if req.MaxTokens > 0 {
		out["max_output_tokens"] = req.MaxTokens
	}
	if req.Temperature != nil {
		out["temperature"] = *req.Temperature
	}
	if req.TopP != nil {
		out["top_p"] = *req.TopP
	}
	if req.PromptCacheKey != nil {
		out["prompt_cache_key"] = *req.PromptCacheKey
	}
	if req.Store != nil {
		out["store"] = *req.Store
	}
	if req.Include != nil {
		// A non-nil pointer with a nil slice is an explicit empty list. Emit []
		// from a local copy so the caller's IR is not normalized in place.
		include := *req.Include
		if include == nil {
			include = []string{}
		}
		out["include"] = include
	}
	if len(req.Tools) > 0 {
		tools := make([]map[string]any, 0, len(req.Tools))
		for _, t := range req.Tools {
			if err := rejectProviderOwnedTool(t); err != nil {
				return nil, err
			}
			params := json.RawMessage(t.Parameters)
			if len(params) == 0 {
				params = json.RawMessage("{}")
			}
			entry := map[string]any{
				"type":        "function",
				"name":        t.Name,
				"description": t.Description,
				"parameters":  params,
			}
			if t.Strict != nil {
				entry["strict"] = *t.Strict
			}
			tools = append(tools, entry)
		}
		out["tools"] = tools
	}
	if req.ToolChoice != nil {
		out["tool_choice"] = encodeToolChoice(req.ToolChoice)
	}
	if req.Anthropic != nil && len(req.Anthropic.Metadata) > 0 {
		out["metadata"] = json.RawMessage(req.Anthropic.Metadata)
	}
	text, err := encodeTextFormat(req)
	if err != nil {
		return nil, err
	}
	if len(text) > 0 {
		out["text"] = text
	}
	caps := thinking.CapsFor(req.Model, domain.ProtocolOpenAIResponses, domain.ReasoningOpenAI)
	if cfg := thinking.Effective(thinking.FromIR(req.Thinking), caps); cfg != nil {
		switch cfg.Mode {
		case thinking.ModeNone:
			out["reasoning"] = map[string]any{"effort": "none"}
		default:
			if level := thinking.LevelFor(cfg); level != "" && level != "none" {
				out["reasoning"] = map[string]any{"effort": level}
			}
		}
	}
	return json.Marshal(out)
}

// encodeInput converts IR messages into the Responses `input` item array. Each
// IR message may expand into several items: a tool_use block becomes a top-level
// function_call item separate from any assistant message text, and a user
// message's tool_result blocks become function_call_output items emitted before
// the user's own text, mirroring the chat-completions tool ordering.
func encodeInput(req *ir.Request) []map[string]any {
	var items []map[string]any
	for _, m := range req.Messages {
		if m.Role == ir.RoleAssistant {
			// Consecutive assistant text blocks stay one message item. A
			// reasoning or function_call block flushes the text first so the
			// emitted items keep the IR content order.
			var textParts []map[string]any
			flushText := func() {
				if len(textParts) == 0 {
					return
				}
				items = append(items, map[string]any{"type": "message", "role": "assistant", "content": textParts})
				textParts = nil
			}
			for _, b := range m.Content {
				switch b.Type {
				case ir.BlockReasoning:
					if b.ResponsesReasoning != nil {
						flushText()
						items = append(items, reasoningOutputItem(b.ResponsesReasoning, b.Text, false))
						continue
					}
					if b.Text != "" {
						// Readable summary only. Anthropic signatures are not Responses
						// encrypted_content, and redacted data is not emitted as text.
						flushText()
						items = append(items, reasoningOutputItem(nil, b.Text, false))
					}
				case ir.BlockText:
					textParts = append(textParts, outputTextPart(b))
				case ir.BlockToolUse:
					flushText()
					args := string(b.ToolInput)
					if args == "" {
						args = "{}"
					}
					item := map[string]any{
						"type": "function_call", "call_id": b.ToolID, "name": b.ToolName, "arguments": args,
					}
					if b.ResponsesItemID != "" {
						item["id"] = b.ResponsesItemID
					}
					items = append(items, item)
				}
			}
			flushText()
			continue
		}
		// user role: tool results first, then the user's text/image parts.
		for _, b := range m.Content {
			if b.Type == ir.BlockToolResult {
				items = append(items, map[string]any{
					"type": "function_call_output", "call_id": b.ToolUseID, "output": toolResultOutput(b),
				})
			}
		}
		var parts []map[string]any
		for _, b := range m.Content {
			switch b.Type {
			case ir.BlockText:
				parts = append(parts, map[string]any{"type": "input_text", "text": b.Text})
			case ir.BlockImage:
				parts = append(parts, inputImagePart(b.Image))
			case ir.BlockFile:
				parts = append(parts, inputFilePart(b.File))
			}
		}
		if len(parts) > 0 {
			items = append(items, map[string]any{"type": "message", "role": "user", "content": parts})
		}
	}
	return items
}

func encodeToolChoice(tc *ir.ToolChoice) any {
	switch tc.Type {
	case ir.ToolChoiceAuto:
		return "auto"
	case ir.ToolChoiceNone:
		return "none"
	case ir.ToolChoiceAny:
		return "required"
	case ir.ToolChoiceTool:
		return map[string]any{"type": "function", "name": tc.Name}
	}
	return nil
}
