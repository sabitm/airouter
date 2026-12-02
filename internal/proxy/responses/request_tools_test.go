package responses

import (
	"encoding/json"
	"testing"

	"airouter/internal/proxy/ir"
)

func TestDecodeRequestResponsesNativeToolDefinitions(t *testing.T) {
	cases := []struct {
		name       string
		members    string
		wantNative bool
		wantNames  []string
	}{
		{name: "absent"},
		{name: "null", members: `,"tools":null`},
		{name: "empty", members: `,"tools":[]`},
		{name: "function", members: `,"tools":[{"type":"function","name":"lookup"}]`, wantNames: []string{"lookup"}},
		{name: "type-less function", members: `,"tools":[{"name":"legacy"}]`, wantNames: []string{"legacy"}},
		{name: "hosted", members: `,"tools":[{"type":"web_search"}]`, wantNative: true},
		{name: "custom", members: `,"tools":[{"type":"custom","name":"freeform"}]`, wantNative: true},
		{name: "unknown", members: `,"tools":[{"type":"future_tool"}]`, wantNative: true},
		{name: "hosted plus function", members: `,"tools":[{"type":"web_search"},{"type":"function","name":"lookup"}]`, wantNative: true, wantNames: []string{"lookup"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"m","input":"hi"` + tc.members + `}`
			req, err := DecodeRequest([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if req.ResponsesNativeTools != tc.wantNative {
				t.Fatalf("native tools = %v, want %v", req.ResponsesNativeTools, tc.wantNative)
			}
			names := make([]string, 0, len(req.Tools))
			for _, tool := range req.Tools {
				names = append(names, tool.Name)
			}
			if len(names) != len(tc.wantNames) {
				t.Fatalf("decoded tools = %v, want %v", names, tc.wantNames)
			}
			for i := range names {
				if names[i] != tc.wantNames[i] {
					t.Fatalf("decoded tools = %v, want %v", names, tc.wantNames)
				}
			}
		})
	}
}

func TestDecodeRequestPortableFunctionToolsUnchanged(t *testing.T) {
	body := `{"model":"m","input":"hi","tools":[` +
		`{"type":"function","name":"lookup","description":"Find a record","parameters":{"type":"object"},"strict":true},` +
		`{"name":"legacy","description":"Old client"}]}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	if req.ResponsesNativeTools {
		t.Fatal("portable function tools marked native")
	}
	if len(req.Tools) != 2 {
		t.Fatalf("decoded tools = %+v", req.Tools)
	}
	first := req.Tools[0]
	if first.Name != "lookup" || first.Description != "Find a record" || string(first.Parameters) != `{"type":"object"}` || first.Strict == nil || !*first.Strict {
		t.Fatalf("explicit function changed: %+v", first)
	}
	second := req.Tools[1]
	if second.Name != "legacy" || second.Description != "Old client" {
		t.Fatalf("type-less function changed: %+v", second)
	}
}

func TestDecodeRequestResponsesNativeToolChoices(t *testing.T) {
	cases := []struct {
		name       string
		members    string
		wantNative bool
		want       *ir.ToolChoice
	}{
		{name: "absent"},
		{name: "null", members: `,"tool_choice":null`},
		{name: "auto", members: `,"tool_choice":"auto"`, want: &ir.ToolChoice{Type: ir.ToolChoiceAuto}},
		{name: "none", members: `,"tool_choice":"none"`, want: &ir.ToolChoice{Type: ir.ToolChoiceNone}},
		{name: "required", members: `,"tool_choice":"required"`, want: &ir.ToolChoice{Type: ir.ToolChoiceAny}},
		{name: "function name", members: `,"tool_choice":{"type":"function","name":"lookup"}`, want: &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: "lookup"}},
		{name: "function without name", members: `,"tool_choice":{"type":"function"}`, wantNative: true},
		{name: "hosted", members: `,"tool_choice":{"type":"web_search"}`, wantNative: true},
		{name: "custom with name", members: `,"tool_choice":{"type":"custom","name":"freeform"}`, wantNative: true},
		{name: "allowed tools", members: `,"tool_choice":{"type":"allowed_tools","mode":"auto","tools":[]}`, wantNative: true},
		{name: "type-less with name", members: `,"tool_choice":{"name":"lookup"}`, wantNative: true},
		{name: "unknown string", members: `,"tool_choice":"future_mode"`, wantNative: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"m","input":"hi"` + tc.members + `}`
			req, err := DecodeRequest([]byte(body))
			if err != nil {
				t.Fatal(err)
			}
			if req.ResponsesNativeTools != tc.wantNative {
				t.Fatalf("native tools = %v, want %v", req.ResponsesNativeTools, tc.wantNative)
			}
			if (req.ToolChoice == nil) != (tc.want == nil) {
				t.Fatalf("choice = %+v, want %+v", req.ToolChoice, tc.want)
			}
			if req.ToolChoice != nil && (req.ToolChoice.Type != tc.want.Type || req.ToolChoice.Name != tc.want.Name) {
				t.Fatalf("choice = %+v, want %+v", req.ToolChoice, tc.want)
			}
		})
	}
}

func TestEncodeRequestPortableToolsAndChoiceUnchanged(t *testing.T) {
	body := `{"model":"m","input":"hi","tools":[{"type":"function","name":"lookup","description":"Find a record","parameters":{"type":"object"},"strict":true}],"tool_choice":{"type":"function","name":"lookup"}}`
	req, err := DecodeRequest([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	out, err := EncodeRequest(req)
	if err != nil {
		t.Fatal(err)
	}
	var got struct {
		Tools []struct {
			Type        string          `json:"type"`
			Name        string          `json:"name"`
			Description string          `json:"description"`
			Parameters  json.RawMessage `json:"parameters"`
			Strict      *bool           `json:"strict"`
		} `json:"tools"`
		ToolChoice struct {
			Type string `json:"type"`
			Name string `json:"name"`
		} `json:"tool_choice"`
	}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Tools) != 1 || got.Tools[0].Type != "function" || got.Tools[0].Name != "lookup" ||
		got.Tools[0].Description != "Find a record" || string(got.Tools[0].Parameters) != `{"type":"object"}` ||
		got.Tools[0].Strict == nil || !*got.Tools[0].Strict {
		t.Fatalf("encoded tools changed: %s", out)
	}
	if got.ToolChoice.Type != "function" || got.ToolChoice.Name != "lookup" {
		t.Fatalf("encoded choice changed: %s", out)
	}
}
