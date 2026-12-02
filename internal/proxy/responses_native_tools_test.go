package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"airouter/internal/domain"
)

const (
	responsesHostedToolOutputBody = `{"id":"resp_tools","model":"m","status":"completed","output":[{"id":"ws_1","type":"web_search_call","status":"completed","action":{"type":"search","query":"q"}},{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`
	responsesHostedToolRequest    = `{"model":"default","input":"hello","tools":[{"type":"web_search","search_context_size":"high"},{"type":"function","name":"lookup","description":"Find a record","parameters":{"type":"object","properties":{"q":{"type":"string"}},"required":["q"]},"strict":true}],"tool_choice":{"type":"web_search"}}`
	responsesHostedOnlyRequest    = `{"model":"default","input":"hello","tools":[{"type":"web_search"},{"type":"function","name":"lookup","parameters":{"type":"object"}}],"tool_choice":{"type":"web_search"}}`
	responsesCustomToolRequest    = `{"model":"default","input":"hello","tools":[{"type":"custom","name":"freeform","description":"Write text","format":{"type":"text"}}],"tool_choice":{"type":"custom","name":"freeform"}}`
	responsesChoiceOnlyRequest    = `{"model":"default","input":"hello","tool_choice":{"type":"web_search"}}`
)

func responsesToolRequest(stream bool) string {
	if !stream {
		return responsesHostedToolRequest
	}
	return strings.Replace(responsesHostedToolRequest, `"input":"hello"`, `"input":"hello","stream":true`, 1)
}

func newResponsesToolUpstream(t *testing.T, status int, contentType, body string, hits *atomic.Int64, captured *[]byte) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if captured != nil {
			*captured, _ = readAllBody(r)
		}
		if contentType != "" {
			w.Header().Set("Content-Type", contentType)
		}
		if status != 0 {
			w.WriteHeader(status)
		}
		if body != "" {
			_, _ = io.WriteString(w, body)
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func assertResponsesToolWire(t *testing.T, body []byte, wantRequest string) {
	t.Helper()
	var got, want map[string]json.RawMessage
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("upstream body is invalid JSON: %v; body=%s", err, body)
	}
	if err := json.Unmarshal([]byte(wantRequest), &want); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"tools", "tool_choice"} {
		wantRaw, wantPresent := want[key]
		gotRaw, gotPresent := got[key]
		if !wantPresent {
			if gotPresent {
				t.Fatalf("%s invented: %s", key, gotRaw)
			}
			continue
		}
		if !gotPresent {
			t.Fatalf("%s missing; body=%s", key, body)
		}
		var gotValue, wantValue any
		if err := json.Unmarshal(gotRaw, &gotValue); err != nil {
			t.Fatalf("%s invalid in upstream body: %v; body=%s", key, err, body)
		}
		if err := json.Unmarshal(wantRaw, &wantValue); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(gotValue, wantValue) {
			t.Fatalf("%s changed: got %s, want %s", key, gotRaw, wantRaw)
		}
	}
}

func TestResponsesNativeToolsPassthroughUnary(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "hosted and function", body: responsesHostedToolRequest},
		{name: "custom", body: responsesCustomToolRequest},
		{name: "choice only hosted", body: responsesChoiceOnlyRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int64
			var upstreamBody []byte
			up := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &hits, &upstreamBody)
			base, token, _, _ := setupResponsesRouting(t, []routingTarget{{protocol: domain.ProtocolOpenAIResponses, url: up.URL, model: "m"}})

			resp, out := post(t, base+"/v1/responses", token, tc.body)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, out)
			}
			if hits.Load() != 1 {
				t.Fatalf("upstream hits=%d", hits.Load())
			}
			if string(out) != responsesHostedToolOutputBody {
				t.Fatalf("native response changed: %s", out)
			}
			assertResponsesToolWire(t, upstreamBody, tc.body)
		})
	}
}

func TestResponsesNativeToolsPassthroughStream(t *testing.T) {
	var hits atomic.Int64
	var upstreamBody []byte
	up := newResponsesToolUpstream(t, 0, "text/event-stream", responsesSSE, &hits, &upstreamBody)
	base, token, _, _ := setupResponsesRouting(t, []routingTarget{{protocol: domain.ProtocolOpenAIResponses, url: up.URL, model: "m"}})

	request := responsesToolRequest(true)
	resp, out := post(t, base+"/v1/responses", token, request)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, out)
	}
	if hits.Load() != 1 {
		t.Fatalf("upstream hits=%d", hits.Load())
	}
	if string(out) != responsesSSE {
		t.Fatalf("native stream changed: %s", out)
	}
	assertResponsesToolWire(t, upstreamBody, request)
}

func TestResponsesNativeToolsOnlyIncompatibleIs400(t *testing.T) {
	cases := []struct {
		name     string
		protocol domain.Protocol
		model    string
		request  string
	}{
		{name: "chat unary", protocol: domain.ProtocolOpenAI, model: "gpt-4o", request: responsesHostedToolRequest},
		{name: "chat stream", protocol: domain.ProtocolOpenAI, model: "gpt-4o", request: responsesToolRequest(true)},
		{name: "chat choice only", protocol: domain.ProtocolOpenAI, model: "gpt-4o", request: responsesChoiceOnlyRequest},
		{name: "anthropic unary", protocol: domain.ProtocolAnthropic, model: "claude-sonnet-5", request: responsesHostedToolRequest},
		{name: "codex unary", protocol: domain.ProtocolOpenAICodex, model: "gpt-5-codex", request: responsesHostedToolRequest},
		{name: "codex custom", protocol: domain.ProtocolOpenAICodex, model: "gpt-5-codex", request: responsesCustomToolRequest},
		{name: "codex choice only", protocol: domain.ProtocolOpenAICodex, model: "gpt-5-codex", request: responsesChoiceOnlyRequest},
		{name: "codex stream", protocol: domain.ProtocolOpenAICodex, model: "gpt-5-codex", request: responsesToolRequest(true)},
		{name: "grok build unary", protocol: domain.ProtocolGrokBuild, model: "grok-4.7", request: responsesHostedOnlyRequest},
		{name: "opencode responses unary", protocol: domain.ProtocolOpencode, model: "gpt-6.1-sol", request: responsesHostedToolRequest},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hits atomic.Int64
			up := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &hits, nil)
			base, token, _, _ := setupResponsesRouting(t, []routingTarget{{protocol: tc.protocol, url: up.URL, model: tc.model}})

			resp, out := post(t, base+"/v1/responses", token, tc.request)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status=%d body=%s", resp.StatusCode, out)
			}
			if hits.Load() != 0 {
				t.Fatalf("incompatible target contacted: %d", hits.Load())
			}
			if !strings.Contains(string(out), `"invalid_request_error"`) || !strings.Contains(string(out), "hosted or custom Responses tools") {
				t.Fatalf("error envelope = %s", out)
			}
		})
	}
}

func TestResponsesNativeToolsMixedComboSkipsIncompatible(t *testing.T) {
	cases := []struct {
		name     string
		protocol domain.Protocol
		model    string
	}{
		{name: "grok build first", protocol: domain.ProtocolGrokBuild, model: "grok-4.7"},
		{name: "chat first", protocol: domain.ProtocolOpenAI, model: "gpt-4o"},
		{name: "codex first", protocol: domain.ProtocolOpenAICodex, model: "gpt-5-codex"},
		{name: "opencode responses first", protocol: domain.ProtocolOpencode, model: "gpt-6.1-sol"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var incompatibleHits, nativeHits atomic.Int64
			incompatible := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &incompatibleHits, nil)
			var nativeBody []byte
			native := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &nativeHits, &nativeBody)
			base, token, px, ids := setupResponsesRouting(t, []routingTarget{
				{protocol: tc.protocol, url: incompatible.URL, model: tc.model},
				{protocol: domain.ProtocolOpenAIResponses, url: native.URL, model: "m"},
			})
			px.penalizeProvider(ids[0])
			before := backoffSkips(px, ids[0])

			resp, out := post(t, base+"/v1/responses", token, responsesHostedOnlyRequest)
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status=%d body=%s", resp.StatusCode, out)
			}
			if incompatibleHits.Load() != 0 || nativeHits.Load() != 1 {
				t.Fatalf("hits incompatible=%d native=%d", incompatibleHits.Load(), nativeHits.Load())
			}
			if got := backoffSkips(px, ids[0]); got != before {
				t.Fatalf("incompatible backoff credit consumed: %d -> %d", before, got)
			}
			if string(out) != responsesHostedToolOutputBody {
				t.Fatalf("native response changed: %s", out)
			}
			assertResponsesToolWire(t, nativeBody, responsesHostedOnlyRequest)
		})
	}
}

func TestResponsesNativeToolsDoNotTriggerAmbiguousRoute(t *testing.T) {
	var firstHits, secondHits atomic.Int64
	first := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &firstHits, nil)
	second := newResponsesToolUpstream(t, 0, "application/json", responsesHostedToolOutputBody, &secondHits, nil)
	base, token, _, _ := setupResponsesRouting(t, []routingTarget{
		{protocol: domain.ProtocolOpenAIResponses, url: first.URL, model: "model-a"},
		{protocol: domain.ProtocolOpenAIResponses, url: second.URL, model: "model-b"},
	})

	resp, out := post(t, base+"/v1/responses", token, responsesHostedOnlyRequest)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status=%d body=%s", resp.StatusCode, out)
	}
	if firstHits.Load() != 1 || secondHits.Load() != 0 {
		t.Fatalf("hits first=%d second=%d", firstHits.Load(), secondHits.Load())
	}
}

func TestResponsesNativeToolsCompatibleFailureDoesNotFallThrough(t *testing.T) {
	var nativeHits, chatHits atomic.Int64
	native := newResponsesToolUpstream(t, http.StatusServiceUnavailable, "application/json", `{"error":{"message":"native unavailable","type":"server_error"}}`, &nativeHits, nil)
	chat := newResponsesToolUpstream(t, 0, "application/json", openaiUpstreamBody, &chatHits, nil)
	base, token, _, _ := setupResponsesRouting(t, []routingTarget{
		{protocol: domain.ProtocolOpenAIResponses, url: native.URL, model: "m"},
		{protocol: domain.ProtocolOpenAI, url: chat.URL, model: "gpt-4o"},
	})

	resp, out := post(t, base+"/v1/responses", token, responsesHostedToolRequest)
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("status=%d body=%s", resp.StatusCode, out)
	}
	if nativeHits.Load() != 1 || chatHits.Load() != 0 {
		t.Fatalf("hits native=%d lossy=%d", nativeHits.Load(), chatHits.Load())
	}
	if strings.Contains(string(out), "hello from openai") {
		t.Fatalf("lossy fallback response used: %s", out)
	}
}
