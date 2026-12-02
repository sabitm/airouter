package responses

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"airouter/internal/proxy/ir"
)

func TestEncodeError(t *testing.T) {
	t.Run("default errType when empty", func(t *testing.T) {
		raw := EncodeError("bad", "")
		var got struct {
			Error struct {
				Message string          `json:"message"`
				Type    string          `json:"type"`
				Code    json.RawMessage `json:"code"`
				Param   json.RawMessage `json:"param"`
			} `json:"error"`
		}
		if err := json.Unmarshal(raw, &got); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if got.Error.Message != "bad" {
			t.Errorf("message = %q, want bad", got.Error.Message)
		}
		if got.Error.Type != "invalid_request_error" {
			t.Errorf("type = %q, want invalid_request_error", got.Error.Type)
		}
		if string(got.Error.Code) != "null" || string(got.Error.Param) != "null" {
			t.Errorf("code/param = %s/%s, want null/null", got.Error.Code, got.Error.Param)
		}
	})
	t.Run("set errType", func(t *testing.T) {
		raw := EncodeError("nope", "server_error")
		var got struct {
			Error struct {
				Type string `json:"type"`
			} `json:"error"`
		}
		_ = json.Unmarshal(raw, &got)
		if got.Error.Type != "server_error" {
			t.Errorf("type = %q, want server_error", got.Error.Type)
		}
	})
}

func TestContentToText(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"string", `"hi"`, "hi"},
		{"empty", "", ""},
		{"array text parts", `[{"type":"input_text","text":"a"},{"type":"output_text","text":"b"}]`, "ab"},
		{"invalid json", `{bad`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := contentToText(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestToolResultText(t *testing.T) {
	t.Run("flattens text blocks", func(t *testing.T) {
		b := ir.ContentBlock{ToolResult: []ir.ContentBlock{
			{Type: ir.BlockText, Text: "r "},
			{Type: ir.BlockText, Text: "ok"},
		}}
		if got := toolResultText(b); got != "r ok" {
			t.Errorf("got %q, want r ok", got)
		}
	})
	t.Run("skips non-text", func(t *testing.T) {
		b := ir.ContentBlock{ToolResult: []ir.ContentBlock{
			{Type: ir.BlockText, Text: "keep"},
			{Type: ir.BlockImage},
		}}
		if got := toolResultText(b); got != "keep" {
			t.Errorf("got %q, want keep", got)
		}
	})
	t.Run("empty", func(t *testing.T) {
		if got := toolResultText(ir.ContentBlock{}); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
}

func TestImageURLString(t *testing.T) {
	cases := []struct {
		name string
		raw  string
		want string
	}{
		{"bare string", `"https://e.com/x.png"`, "https://e.com/x.png"},
		{"object", `{"url":"https://e.com/y.png"}`, "https://e.com/y.png"},
		{"empty", "", ""},
		{"invalid object", `{bad`, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := imageURLString(json.RawMessage(tc.raw)); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestImageFromURL(t *testing.T) {
	cases := []struct {
		name       string
		url        string
		wantMedia  string
		wantData   string
		wantURL    string
		wantIsData bool
	}{
		{"data url with mediaType", "data:image/png;base64,abc", "image/png", "abc", "", true},
		// Non-base64 data URLs are rejected at parse; left on URL for InspectRequest.
		{"data without base64 flag", "data:image/gif,raw", "", "", "data:image/gif,raw", false},
		{"plain url", "https://example.com/img.png", "", "", "https://example.com/img.png", false},
		{"empty", "", "", "", "", false},
		{"malformed no comma", "data:image/png;base64", "", "", "data:image/png;base64", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			img := imageFromURL(tc.url)
			if img == nil {
				t.Fatal("nil")
			}
			if tc.wantIsData {
				if img.MediaType != tc.wantMedia {
					t.Errorf("MediaType = %q, want %q", img.MediaType, tc.wantMedia)
				}
				if img.Data != tc.wantData {
					t.Errorf("Data = %q, want %q", img.Data, tc.wantData)
				}
			} else if img.URL != tc.wantURL {
				t.Errorf("URL = %q, want %q", img.URL, tc.wantURL)
			}
		})
	}
}

func TestImageToURL(t *testing.T) {
	t.Run("nil empty", func(t *testing.T) {
		if got := imageToURL(nil); got != "" {
			t.Errorf("got %q, want empty", got)
		}
	})
	t.Run("data round trips", func(t *testing.T) {
		img := &ir.Image{MediaType: "image/png", Data: "abc"}
		if got := imageToURL(img); got != "data:image/png;base64,abc" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("default mediaType", func(t *testing.T) {
		img := &ir.Image{Data: "abc"}
		if got := imageToURL(img); got != "data:image/png;base64,abc" {
			t.Errorf("got %q", got)
		}
	})
	t.Run("url passthrough", func(t *testing.T) {
		img := &ir.Image{URL: "https://e.com/x.png"}
		if got := imageToURL(img); got != "https://e.com/x.png" {
			t.Errorf("got %q", got)
		}
	})
}

func TestMustJSON(t *testing.T) {
	raw := mustJSON(map[string]int{"a": 1})
	var got map[string]int
	if err := json.Unmarshal(raw, &got); err != nil || got["a"] != 1 {
		t.Errorf("mustJSON = %s, err %v", raw, err)
	}
}

func TestRawArgs(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"", "{}"},
		{"   ", "{}"},
		{`{"x":1}`, `{"x":1}`},
	}
	for _, tc := range cases {
		if got := string(rawArgs(tc.in)); got != tc.want {
			t.Errorf("rawArgs(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDecodeToolChoice(t *testing.T) {
	cases := []struct {
		name       string
		raw        string
		want       *ir.ToolChoice
		wantNil    bool
		wantNative bool
	}{
		{"empty", "", nil, true, false},
		{"null", `null`, nil, true, false},
		{"auto", `"auto"`, &ir.ToolChoice{Type: ir.ToolChoiceAuto}, false, false},
		{"none", `"none"`, &ir.ToolChoice{Type: ir.ToolChoiceNone}, false, false},
		{"required", `"required"`, &ir.ToolChoice{Type: ir.ToolChoiceAny}, false, false},
		{"function object", `{"type":"function","name":"get_weather"}`, &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: "get_weather"}, false, false},
		{"function object without name", `{"type":"function"}`, nil, true, true},
		{"hosted object", `{"type":"web_search"}`, nil, true, true},
		{"custom object with name", `{"type":"custom","name":"freeform"}`, nil, true, true},
		{"allowed tools", `{"type":"allowed_tools","mode":"auto","tools":[]}`, nil, true, true},
		{"type-less object with name", `{"name":"get_weather"}`, nil, true, true},
		{"unknown string", `"random"`, nil, true, true},
		{"invalid string", `"bad`, nil, true, true},
		{"invalid object", `{bad`, nil, true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, native := decodeToolChoice(json.RawMessage(tc.raw))
			if native != tc.wantNative {
				t.Errorf("native = %v, want %v", native, tc.wantNative)
			}
			if tc.wantNil {
				if got != nil {
					t.Errorf("got %+v, want nil", got)
				}
				return
			}
			if got == nil {
				t.Fatalf("nil, want %+v", tc.want)
			}
			if got.Type != tc.want.Type || got.Name != tc.want.Name {
				t.Errorf("got %+v, want %+v", got, tc.want)
			}
		})
	}
}

func TestEncodeToolChoice(t *testing.T) {
	cases := []struct {
		name string
		tc   *ir.ToolChoice
		want string
	}{
		{"auto", &ir.ToolChoice{Type: ir.ToolChoiceAuto}, `"auto"`},
		{"none", &ir.ToolChoice{Type: ir.ToolChoiceNone}, `"none"`},
		{"required", &ir.ToolChoice{Type: ir.ToolChoiceAny}, `"required"`},
		{"tool", &ir.ToolChoice{Type: ir.ToolChoiceTool, Name: "f"}, `{"name":"f","type":"function"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			raw, _ := json.Marshal(encodeToolChoice(tc.tc))
			if string(raw) != tc.want {
				t.Errorf("got %s, want %s", raw, tc.want)
			}
		})
	}
	t.Run("unknown nil", func(t *testing.T) {
		if got := encodeToolChoice(&ir.ToolChoice{Type: "x"}); got != nil {
			t.Errorf("got %v, want nil", got)
		}
	})
}

func TestResponsesStopReason(t *testing.T) {
	cases := []struct {
		name       string
		status     string
		reason     string
		sawTool    bool
		sawRefusal bool
		want       ir.StopReason
	}{
		{"incomplete", "incomplete", "", false, false, ir.StopMaxTokens},
		{"incomplete content filter", "incomplete", "content_filter", false, true, ir.StopContentFilter},
		{"completed with tool", "completed", "", true, true, ir.StopToolUse},
		{"completed refusal", "completed", "", false, true, ir.StopRefusal},
		{"completed no tool", "completed", "", false, false, ir.StopEndTurn},
		{"other with tool", "other", "", true, false, ir.StopToolUse},
		{"other no tool", "other", "", false, false, ir.StopEndTurn},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := responsesStopReason(tc.status, tc.reason, tc.sawTool, tc.sawRefusal); got != tc.want {
				t.Errorf("got %q, want %q", got, tc.want)
			}
		})
	}
}

func TestCodexEffortForModel(t *testing.T) {
	cases := []struct {
		model    string
		wantBase string
		wantEff  string
	}{
		{"gpt-5.3-codex-high", "gpt-5.3-codex", "high"},
		{"gpt-5.3-codex-medium", "gpt-5.3-codex", "medium"},
		{"gpt-5.3-codex-none", "gpt-5.3-codex", "none"},
		{"gpt-5.3-codex-xhigh", "gpt-5.3-codex", "xhigh"},
		{"gpt-5.3-codex", "gpt-5.3-codex", "low"},
		{"gpt-5.3-codex-spark", "gpt-5.3-codex-spark", "low"},
		{"single", "single", "low"},
	}
	for _, tc := range cases {
		t.Run(tc.model, func(t *testing.T) {
			base, eff := codexEffortForModel(tc.model)
			if base != tc.wantBase {
				t.Errorf("base = %q, want %q", base, tc.wantBase)
			}
			if eff != tc.wantEff {
				t.Errorf("effort = %q, want %q", eff, tc.wantEff)
			}
		})
	}
}

func TestInjectCodexRequestKey(t *testing.T) {
	t.Run("valid body inserts key", func(t *testing.T) {
		body := []byte(`{"model":"x","input":[]}`)
		out, err := InjectCodexRequestKey(body, "sess-123")
		if err != nil {
			t.Fatal(err)
		}
		var m map[string]any
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatalf("invalid JSON: %v", err)
		}
		if m["prompt_cache_key"] != "sess-123" {
			t.Errorf("prompt_cache_key = %v, want sess-123", m["prompt_cache_key"])
		}
		if m["model"] != "x" {
			t.Errorf("model = %v, want x (preserved)", m["model"])
		}
	})
	t.Run("preserves integer above float64 mantissa", func(t *testing.T) {
		body := []byte(`{"model":"x","tools":[{"type":"function","name":"t","parameters":{"maximum":9007199254740993}}]}`)
		out, err := InjectCodexRequestKey(body, "sess-123")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte("9007199254740993")) {
			t.Fatalf("lost integer token: %s", out)
		}
		if !bytes.Contains(out, []byte(`"prompt_cache_key":"sess-123"`)) {
			t.Fatalf("missing prompt_cache_key: %s", out)
		}
	})
	t.Run("preserves nested 1e400 token", func(t *testing.T) {
		body := []byte(`{"model":"x","tools":[{"parameters":{"x":1e400}}]}`)
		out, err := InjectCodexRequestKey(body, "sess-123")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte("1e400")) {
			t.Fatalf("lost 1e400 token: %s", out)
		}
		if !bytes.Contains(out, []byte(`"prompt_cache_key":"sess-123"`)) {
			t.Fatalf("missing prompt_cache_key: %s", out)
		}
	})
	t.Run("invalid JSON fails closed", func(t *testing.T) {
		if _, err := InjectCodexRequestKey([]byte("not json at all"), "k"); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("top-level null fails closed", func(t *testing.T) {
		if _, err := InjectCodexRequestKey([]byte("null"), "k"); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("non-object fails closed", func(t *testing.T) {
		if _, err := InjectCodexRequestKey([]byte(`[1]`), "k"); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestSyncCodexReasoningInclude(t *testing.T) {
	t.Run("adds encrypted include when effort is set", func(t *testing.T) {
		body := []byte(`{"reasoning":{"effort":"high"},"include":["file_search_call.results"]}`)
		out, err := SyncCodexReasoningInclude(body)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Include []string `json:"include"`
		}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		if len(m.Include) != 2 || m.Include[0] != "file_search_call.results" || m.Include[1] != "reasoning.encrypted_content" {
			t.Fatalf("include = %v", m.Include)
		}
	})
	t.Run("replaces duplicate encrypted include", func(t *testing.T) {
		body := []byte(`{"reasoning":{"effort":"low"},"include":["reasoning.encrypted_content","other","reasoning.encrypted_content"]}`)
		out, err := SyncCodexReasoningInclude(body)
		if err != nil {
			t.Fatal(err)
		}
		var m struct {
			Include []string `json:"include"`
		}
		if err := json.Unmarshal(out, &m); err != nil {
			t.Fatal(err)
		}
		if len(m.Include) != 2 || m.Include[0] != "other" || m.Include[1] != "reasoning.encrypted_content" {
			t.Fatalf("include = %v", m.Include)
		}
	})
	t.Run("none effort drops encrypted include and empty include", func(t *testing.T) {
		body := []byte(`{"reasoning":{"effort":"none"},"include":["reasoning.encrypted_content"]}`)
		out, err := SyncCodexReasoningInclude(body)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(out), "include") {
			t.Fatalf("include should be omitted: %s", out)
		}
	})
	t.Run("preserves nested number tokens", func(t *testing.T) {
		body := []byte(`{"reasoning":{"effort":"high"},"include":["keep_me"],"tools":[{"parameters":{"maximum":9007199254740993,"huge":1e400}}]}`)
		out, err := SyncCodexReasoningInclude(body)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Contains(out, []byte("9007199254740993")) {
			t.Fatalf("lost integer token: %s", out)
		}
		if !bytes.Contains(out, []byte("1e400")) {
			t.Fatalf("lost 1e400 token: %s", out)
		}
		if !bytes.Contains(out, []byte(`"keep_me"`)) {
			t.Fatalf("lost non-target include: %s", out)
		}
		if !bytes.Contains(out, []byte(`"reasoning.encrypted_content"`)) {
			t.Fatalf("missing encrypted include: %s", out)
		}
	})
	t.Run("invalid JSON fails closed", func(t *testing.T) {
		if _, err := SyncCodexReasoningInclude([]byte("not json")); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("top-level null fails closed", func(t *testing.T) {
		if _, err := SyncCodexReasoningInclude([]byte("null")); err == nil {
			t.Fatal("expected error")
		}
	})
	t.Run("non-object fails closed", func(t *testing.T) {
		if _, err := SyncCodexReasoningInclude([]byte(`[1]`)); err == nil {
			t.Fatal("expected error")
		}
	})
}

func TestToolResultBlocks(t *testing.T) {
	png := "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAIAAACQd1Pe"
	cases := []struct {
		name  string
		raw   json.RawMessage
		check func(*testing.T, []ir.ContentBlock)
	}{
		{
			name: "empty",
			raw:  json.RawMessage(``),
			check: func(t *testing.T, got []ir.ContentBlock) {
				assertSingleEmptyText(t, got)
			},
		},
		{
			name: "null",
			raw:  json.RawMessage(`null`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				assertSingleEmptyText(t, got)
			},
		},
		{
			name: "string",
			raw:  json.RawMessage(`"hello"`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				if len(got) != 1 || got[0].Type != ir.BlockText || got[0].Text != "hello" {
					t.Fatalf("got %+v", got)
				}
			},
		},
		{
			name: "text array",
			raw:  json.RawMessage(`[{"type":"input_text","text":"hi "},{"type":"text","text":"there"}]`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				if len(got) != 2 || got[0].Text != "hi " || got[1].Text != "there" {
					t.Fatalf("got %+v", got)
				}
			},
		},
		{
			name: "image data URL",
			raw:  json.RawMessage(`[{"type":"input_image","image_url":"data:image/png;base64,` + png + `"}]`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				if len(got) != 1 || got[0].Type != ir.BlockImage || got[0].Image == nil {
					t.Fatalf("got %+v", got)
				}
				if got[0].Image.MediaType != "image/png" || got[0].Image.Data != png {
					t.Fatalf("image = %+v", got[0].Image)
				}
			},
		},
		{
			name: "file part",
			raw:  json.RawMessage(`[{"type":"input_file","filename":"note.txt","file_data":"data:text/plain;base64,aGVsbG8="}]`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				if len(got) != 1 || got[0].Type != ir.BlockFile || got[0].File == nil {
					t.Fatalf("got %+v", got)
				}
				if got[0].File.Filename != "note.txt" || got[0].File.MediaType != "text/plain" || got[0].File.Data != "aGVsbG8=" {
					t.Fatalf("file = %+v", got[0].File)
				}
			},
		},
		{
			name: "unknown type ignored",
			raw:  json.RawMessage(`[{"type":"image_url"},{"type":"input_text","text":"keep"}]`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				if len(got) != 1 || got[0].Type != ir.BlockText || got[0].Text != "keep" {
					t.Fatalf("got %+v", got)
				}
			},
		},
		{
			name: "invalid json",
			raw:  json.RawMessage(`{bad`),
			check: func(t *testing.T, got []ir.ContentBlock) {
				assertSingleEmptyText(t, got)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.check(t, toolResultBlocks(tc.raw))
		})
	}
}

func assertSingleEmptyText(t *testing.T, got []ir.ContentBlock) {
	t.Helper()
	if len(got) != 1 || got[0].Type != ir.BlockText || got[0].Text != "" {
		t.Fatalf("got %+v, want one empty text block", got)
	}
}
