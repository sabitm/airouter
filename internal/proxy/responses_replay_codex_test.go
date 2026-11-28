package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"airouter/internal/codexgrant"
	"airouter/internal/domain"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/ir"
	"airouter/internal/xaigrant"
)

func codexReplayReasoning(id string, cipher *string, summary string) string {
	item := `{"type":"reasoning","id":"` + id + `","status":"completed","summary":[{"type":"summary_text","text":` + grokJSONString(summary) + `}]}`
	if cipher != nil {
		item = item[:len(item)-1] + `,"encrypted_content":` + grokJSONString(*cipher) + `}`
	}
	return item
}

func codexReplayTool(id, callID, name, args string) string {
	return `{"type":"function_call","id":"` + id + `","call_id":"` + callID + `","name":"` + name + `","arguments":` + grokJSONString(args) + `,"status":"completed"}`
}

func codexReplaySSE(items []string, usage string) string {
	var b strings.Builder
	b.WriteString("event: response.created\n")
	b.WriteString(`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n")
	for i, item := range items {
		fmt.Fprintf(&b, "event: response.output_item.done\ndata: {\"type\":\"response.output_item.done\",\"output_index\":%d,\"item\":%s}\n\n", i, item)
	}
	response := `{"id":"resp_up","status":"completed","output":[` + strings.Join(items, ",") + `]`
	if usage != "" {
		response += `,"usage":` + usage
	}
	response += `}`
	fmt.Fprintf(&b, "event: response.completed\ndata: {\"type\":\"response.completed\",\"response\":%s}\n\n", response)
	return b.String()
}

func codexReplaySetSSE(c *codexChatCapture, sse string) {
	c.mu.Lock()
	c.sse = sse
	c.mu.Unlock()
}

func codexReplayLastSession(c *codexChatCapture) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.session) == 0 {
		return ""
	}
	return c.session[len(c.session)-1]
}

func codexReplayLastAuth(c *codexChatCapture) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.auth) == 0 {
		return ""
	}
	return c.auth[len(c.auth)-1]
}

func codexReplayBodyField(t *testing.T, body, field string) string {
	t.Helper()
	var doc map[string]json.RawMessage
	if err := json.Unmarshal([]byte(body), &doc); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, body)
	}
	raw := doc[field]
	var value string
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &value)
	}
	return value
}

func codexReplayProviderMap(a, b *domain.Provider) map[string]string {
	return map[string]string{
		"Bearer " + a.OAuthCreds.AccessToken: codexgrant.ResponsesURL,
		"Bearer " + b.OAuthCreds.AccessToken: codexgrant.ResponsesURL,
	}
}

func TestResponsesReplayCodexRoundRobinABA(t *testing.T) {
	for _, tc := range []struct {
		name   string
		stream bool
		open   bool
	}{
		{name: "unary"},
		{name: "stream", stream: true},
		{name: "open/unary", open: true},
		{name: "open/stream", stream: true, open: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var st = newTestStore(t)
			if tc.open {
				st = openTestStore(t, false)
			}
			a := addCodexChatProvider(t, st, "codex-a", "acct-a", "gen-a")
			b := addCodexChatProvider(t, st, "codex-b", "acct-b", "gen-b")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyRoundRobin, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
				{ProviderID: b.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			var token string
			if !tc.open {
				key, err := st.NewAccessKey(t.Context(), "k")
				if err != nil {
					t.Fatal(err)
				}
				token = key.Token
			}
			capA := &codexChatCapture{}
			capB := &codexChatCapture{}
			srvA := httptest.NewServer(capA)
			srvB := httptest.NewServer(capB)
			t.Cleanup(srvA.Close)
			t.Cleanup(srvB.Close)
			ts, px := startChatProxyTransportWithProxy(t, st, authRouteTransport{byAuth: map[string]string{
				"Bearer " + a.OAuthCreds.AccessToken: srvA.URL,
				"Bearer " + b.OAuthCreds.AccessToken: srvB.URL,
			}})

			a1 := codexReplayReasoning("rs_a1", ptrString("cipher-a1"), "sum-a1")
			a2 := codexReplayReasoning("rs_a2", ptrString("cipher-a2"), "sum-a2")
			b1 := codexReplayReasoning("rs_b1", ptrString("cipher-b1"), "sum-b1")
			codexReplaySetSSE(capA, codexReplaySSE([]string{a1}, ""))
			codexReplaySetSSE(capB, codexReplaySSE([]string{b1}, ""))

			if status, out := replayPost(t, ts.URL, token, "/v1/responses", replayRequest(tc.stream)); status != http.StatusOK {
				t.Fatalf("A1 status %d body %s", status, out)
			}
			if px.responsesReplay.size() != 1 {
				t.Fatalf("A1 records = %d, want 1", px.responsesReplay.size())
			}
			codexReplaySetSSE(capA, codexReplaySSE([]string{a2}, ""))

			if status, out := replayPost(t, ts.URL, token, "/v1/responses", replayRequest(tc.stream, a1)); status != http.StatusOK {
				t.Fatalf("B1 status %d body %s", status, out)
			}
			if sent := capB.lastBody(); strings.Contains(sent, "rs_a1") || strings.Contains(sent, "cipher-a1") || !strings.Contains(sent, "sum-a1") {
				t.Fatalf("B received unprojected A state: %s", sent)
			}
			if status, out := replayPost(t, ts.URL, token, "/v1/responses", replayRequest(tc.stream, a1, b1)); status != http.StatusOK {
				t.Fatalf("A2 status %d body %s", status, out)
			}
			sent := capA.lastBody()
			if !strings.Contains(sent, "rs_a1") || !strings.Contains(sent, "cipher-a1") ||
				!strings.Contains(sent, "sum-a1") || strings.Contains(sent, "rs_b1") ||
				strings.Contains(sent, "cipher-b1") || !strings.Contains(sent, "sum-b1") {
				t.Fatalf("A2 did not keep its own state and project B: %s", sent)
			}
			if strings.Index(sent, "rs_a1") > strings.Index(sent, "sum-b1") {
				t.Fatalf("A2 history order changed: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCodexSameSourceToolHistory(t *testing.T) {
	st := newTestStore(t)
	a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	cap := &codexChatCapture{}
	srv := httptest.NewServer(cap)
	t.Cleanup(srv.Close)
	ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})

	reasoning := codexReplayReasoning("rs_old", ptrString("cipher-old"), "sum-old")
	tool := codexReplayTool("fc_old", "call_old", "read", `{"path":"a"}`)
	// The tool is authoritative only in the terminal output array, like the
	// Codex backend's late tool identity. It must still enroll for replay.
	seed := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":` + reasoning + `}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_up","status":"completed","output":[` + reasoning + `,` + tool + `]}}` + "\n\n"
	codexReplaySetSSE(cap, seed)
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true)); status != http.StatusOK {
		t.Fatalf("seed status %d body %s", status, out)
	}
	old := `{"type":"message","role":"user","content":[{"type":"input_text","text":"older turn"}]}`
	result := `{"type":"function_call_output","call_id":"call_old","output":"file result"}`
	body := `{"model":"combo","store":false,"stream":true,"input":[` + old + `,` + reasoning + `,` + tool + `,` + result + `,{"type":"message","role":"user","content":"next"}]}`
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", body); status != http.StatusOK {
		t.Fatalf("replay status %d body %s", status, out)
	}
	sent := cap.lastBody()
	for _, want := range []string{"rs_old", "cipher-old", `"id":"fc_old"`, `"call_id":"call_old"`, `"arguments":"{\"path\":\"a\"}"`, `"output":"file result"`, `"store":false`, `"stream":true`} {
		if !strings.Contains(sent, want) {
			t.Fatalf("same-source body lost %q: %s", want, sent)
		}
	}
	reasoningAt := strings.Index(sent, `"id":"rs_old"`)
	toolAt := strings.Index(sent, `"id":"fc_old"`)
	resultAt := strings.Index(sent, `"type":"function_call_output"`)
	if reasoningAt < 0 || toolAt < 0 || resultAt < 0 || !(reasoningAt < toolAt && toolAt < resultAt) {
		t.Fatalf("history order changed: %s", sent)
	}
}

func TestResponsesReplayCodexAuthoritativeShapes(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, tc := range []struct {
			name        string
			done        string
			terminal    string
			wantCipher  bool
			wantValue   string
			wantSummary string
		}{
			{name: "explicit empty", done: codexReplayReasoning("rs_empty", ptrString(""), "sum-empty"), terminal: codexReplayReasoning("rs_empty", ptrString(""), "sum-empty"), wantCipher: true, wantValue: "", wantSummary: "sum-empty"},
			{name: "terminal only", done: codexReplayReasoning("rs_late", nil, "sum-late"), terminal: codexReplayReasoning("rs_late", ptrString("cipher-late"), "sum-late"), wantCipher: true, wantValue: "cipher-late", wantSummary: "sum-late"},
			{name: "provisional only", done: codexReplayReasoning("rs_prov", nil, "sum-prov"), terminal: codexReplayReasoning("rs_prov", nil, "sum-prov"), wantCipher: false, wantSummary: "sum-prov"},
		} {
			t.Run(fmt.Sprintf("stream=%t/%s", stream, tc.name), func(t *testing.T) {
				st := newTestStore(t)
				a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
				if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
					{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
				}}); err != nil {
					t.Fatal(err)
				}
				key, err := st.NewAccessKey(t.Context(), "k")
				if err != nil {
					t.Fatal(err)
				}
				cap := &codexChatCapture{}
				srv := httptest.NewServer(cap)
				t.Cleanup(srv.Close)
				ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})

				seed := "event: response.created\n" +
					`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
					"event: response.output_item.added\n" +
					`data: {"type":"response.output_item.added","output_index":0,"item":{"type":"reasoning","id":"` + codexItemID(tc.done) + `","summary":[],"encrypted_content":"provisional"}}` + "\n\n" +
					"event: response.output_item.done\n" +
					`data: {"type":"response.output_item.done","output_index":0,"item":` + tc.done + `}` + "\n\n" +
					"event: response.completed\n" +
					`data: {"type":"response.completed","response":{"id":"resp_up","status":"completed","output":[` + tc.terminal + `]}}` + "\n\n"
				codexReplaySetSSE(cap, seed)
				status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream))
				if status != http.StatusOK {
					t.Fatalf("seed status %d body %s", status, out)
				}
				if tc.wantCipher {
					if !strings.Contains(string(out), `"encrypted_content":`+grokJSONString(tc.wantValue)) {
						t.Fatalf("seed did not deliver authoritative cipher: %s", out)
					}
				} else if strings.Contains(string(out), "provisional") {
					t.Fatalf("provisional cipher was delivered: %s", out)
				}
				codexReplaySetSSE(cap, codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, ""))
				replay := replayRequest(stream, tc.terminal)
				if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replay); status != http.StatusOK {
					t.Fatalf("replay status %d body %s", status, out)
				}
				sent := cap.lastBody()
				if tc.wantCipher {
					if !strings.Contains(sent, `"id":"`+codexItemID(tc.terminal)+`"`) || !strings.Contains(sent, `"encrypted_content":`+grokJSONString(tc.wantValue)) {
						t.Fatalf("authoritative state did not replay: %s", sent)
					}
				} else if strings.Contains(sent, "provisional") || strings.Contains(sent, `"encrypted_content"`) || !strings.Contains(sent, tc.wantSummary) {
					t.Fatalf("unproven ciphertext replayed: %s", sent)
				}
				if !tc.wantCipher && !strings.Contains(sent, `"id":"`+codexItemID(tc.terminal)+`"`) {
					t.Fatalf("authoritative ID-only item was not retained: %s", sent)
				}
			})
		}
	}
}

func codexItemID(item string) string {
	var doc struct {
		ID string `json:"id"`
	}
	_ = json.Unmarshal([]byte(item), &doc)
	return doc.ID
}

func TestResponsesReplayCodexTruncatedDoesNotEnroll(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			st := newTestStore(t)
			a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			item := codexReplayReasoning("rs_trunc", ptrString("cipher-trunc"), "sum-trunc")
			truncated := "event: response.created\n" +
				`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
				"event: response.output_item.done\n" +
				`data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}` + "\n\n"
			up := &replayUpstream{turns: []replayUpstreamTurn{
				{body: truncated},
				{body: codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, "")},
			}}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			ts, px := startChatProxyTransportWithProxy(t, st, codexRouteTransport{base: srv.URL})
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream)); status != http.StatusOK {
				t.Fatalf("truncated status %d body %s", status, out)
			}
			if px.responsesReplay.size() != 0 {
				t.Fatalf("truncated response enrolled %d records", px.responsesReplay.size())
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK {
				t.Fatalf("second status %d body %s", status, out)
			}
			if sent := up.bodyAt(1); strings.Contains(sent, "rs_trunc") || strings.Contains(sent, "cipher-trunc") || !strings.Contains(sent, "sum-trunc") {
				t.Fatalf("truncated stream enrolled source: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCodexWireModelEnvelope(t *testing.T) {
	for _, stream := range []bool{false, true} {
		for _, explicit := range []bool{false, true} {
			t.Run(fmt.Sprintf("stream=%t/explicit=%t", stream, explicit), func(t *testing.T) {
				st := newTestStore(t)
				a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
				if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
					{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex-high", Enabled: true},
				}}); err != nil {
					t.Fatal(err)
				}
				key, err := st.NewAccessKey(t.Context(), "k")
				if err != nil {
					t.Fatal(err)
				}
				cap := &codexChatCapture{}
				srv := httptest.NewServer(cap)
				t.Cleanup(srv.Close)
				ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})

				item := codexReplayReasoning("rs_model", ptrString("cipher-model"), "sum-model")
				codexReplaySetSSE(cap, codexReplaySSE([]string{item}, `{"input_tokens":7,"output_tokens":9,"total_tokens":16}`))
				reasoning := ""
				wantModel := "gpt-5.3-codex"
				if explicit {
					reasoning = `,"reasoning":{"effort":"high"}`
					wantModel = "gpt-5.3-codex-high"
				}
				seed := fmt.Sprintf(`{"model":"combo","store":false,"stream":%t,"input":"hi"%s}`, stream, reasoning)
				status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", seed)
				if status != http.StatusOK {
					t.Fatalf("seed status %d body %s", status, out)
				}
				first := cap.lastBody()
				if got := reqModelFromBody([]byte(first)); got != wantModel {
					t.Fatalf("wire model = %q, want %q: %s", got, wantModel, first)
				}
				for _, want := range []string{`"store":false`, `"stream":true`, `"include":["reasoning.encrypted_content"]`, `"instructions":`} {
					if !strings.Contains(first, want) {
						t.Fatalf("wire envelope lost %q: %s", want, first)
					}
				}
				promptKey := codexReplayBodyField(t, first, "prompt_cache_key")
				if promptKey == "" || promptKey != codexReplayLastSession(cap) {
					t.Fatalf("prompt_cache_key=%q session=%q", promptKey, codexReplayLastSession(cap))
				}
				if !strings.Contains(string(out), `"input_tokens":7`) {
					t.Fatalf("usage lost from client response: %s", out)
				}

				codexReplaySetSSE(cap, codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, ""))
				replay := fmt.Sprintf(`{"model":"combo","store":false,"stream":%t,"input":[%s,{"type":"message","role":"user","content":"next"}]%s}`, stream, item, reasoning)
				if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replay); status != http.StatusOK {
					t.Fatalf("replay status %d body %s", status, out)
				}
				sent := cap.lastBody()
				if got := reqModelFromBody([]byte(sent)); got != wantModel {
					t.Fatalf("replay wire model = %q, want %q: %s", got, wantModel, sent)
				}
				if !strings.Contains(sent, "rs_model") || !strings.Contains(sent, "cipher-model") {
					t.Fatalf("same-source replay lost state: %s", sent)
				}
				if key := codexReplayBodyField(t, sent, "prompt_cache_key"); key == "" || key != codexReplayLastSession(cap) {
					t.Fatalf("replay key=%q session=%q", key, codexReplayLastSession(cap))
				}
			})
		}
	}
}

func TestResponsesReplayCodexGrantRefreshAndRebind(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			st := newTestStore(t)
			a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			cap := &codexChatCapture{}
			srv := httptest.NewServer(cap)
			t.Cleanup(srv.Close)
			ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
			item := codexReplayReasoning("rs_ref", ptrString("cipher-ref"), "sum-ref")
			codexReplaySetSSE(cap, codexReplaySSE([]string{item}, ""))
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream)); status != http.StatusOK {
				t.Fatalf("seed status %d body %s", status, out)
			}

			live, err := st.GetProvider(t.Context(), a.ID)
			if err != nil {
				t.Fatal(err)
			}
			live.OAuthCreds.AccessToken = "access-rotated"
			live.OAuthCreds.ExpiresAt = time.Now().Add(time.Hour).Unix()
			if err := st.UpdateProvider(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK {
				t.Fatalf("stable refresh status %d body %s", status, out)
			}
			if sent := cap.lastBody(); !strings.Contains(sent, "rs_ref") || !strings.Contains(sent, "cipher-ref") {
				t.Fatalf("stable refresh lost replay: %s", sent)
			}
			if auth := codexReplayLastAuth(cap); auth != "Bearer access-rotated" {
				t.Fatalf("stable refresh used %q", auth)
			}

			live, _ = st.GetProvider(t.Context(), a.ID)
			live.OAuthCreds.AccountID = "acct-b"
			if err := st.UpdateProvider(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK {
				t.Fatalf("changed account status %d body %s", status, out)
			}
			if sent := cap.lastBody(); strings.Contains(sent, "rs_ref") || strings.Contains(sent, "cipher-ref") || !strings.Contains(sent, "sum-ref") {
				t.Fatalf("changed account replayed old state: %s", sent)
			}

			live, _ = st.GetProvider(t.Context(), a.ID)
			live.OAuthCreds.CodexGrantGeneration = "gen-b"
			if err := st.UpdateProvider(t.Context(), live); err != nil {
				t.Fatal(err)
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK {
				t.Fatalf("changed grant status %d body %s", status, out)
			}
			if sent := cap.lastBody(); strings.Contains(sent, "rs_ref") || strings.Contains(sent, "cipher-ref") || !strings.Contains(sent, "sum-ref") {
				t.Fatalf("changed grant replayed old state: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCodexSendBindingMutationRejects(t *testing.T) {
	for _, mutation := range []string{"generation", "account", "endpoint"} {
		t.Run(mutation, func(t *testing.T) {
			st := newTestStore(t)
			a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			cap := &codexChatCapture{}
			srv := httptest.NewServer(cap)
			t.Cleanup(srv.Close)
			ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
			item := codexReplayReasoning("rs_race", ptrString("cipher-race"), "sum-race")
			codexReplaySetSSE(cap, codexReplaySSE([]string{item}, ""))
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false)); status != http.StatusOK {
				t.Fatalf("seed status %d body %s", status, out)
			}
			before := cap.n
			testResponsesReplayResolved = func(*domain.Provider) {
				live, err := st.GetProvider(t.Context(), a.ID)
				if err != nil {
					return
				}
				switch mutation {
				case "generation":
					live.OAuthCreds.CodexGrantGeneration = "gen-b"
				case "account":
					live.OAuthCreds.AccountID = "acct-b"
				case "endpoint":
					live.BaseURL = "https://example.test/backend-api/codex"
				}
				_ = st.UpdateProvider(t.Context(), live)
				testResponsesReplayResolved = nil
			}
			t.Cleanup(func() { testResponsesReplayResolved = nil })
			status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item))
			if status != http.StatusBadGateway {
				t.Fatalf("mutated send status %d body %s", status, out)
			}
			if cap.n != before {
				t.Fatalf("mutated send contacted upstream: %d -> %d", before, cap.n)
			}
		})
	}
}

func TestResponsesReplayCodexAuthRetryKeepsVerifiedIdentity(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			st := newTestStore(t)
			a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			item := codexReplayReasoning("rs_auth", ptrString("cipher-auth"), "sum-auth")
			up := &replayUpstream{turns: []replayUpstreamTurn{
				{body: codexReplaySSE([]string{item}, "")},
				{status: status},
				{body: codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, "")},
			}}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
			if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false)); got != http.StatusOK {
				t.Fatalf("seed status %d body %s", got, out)
			}
			original := http.DefaultTransport
			http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Host != "auth.openai.com" {
					return original.RoundTrip(r)
				}
				raw, _ := json.Marshal(map[string]any{
					"access_token": "access-rotated", "refresh_token": "refresh-rotated", "expires_in": 600,
				})
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = original })
			if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item)); got != http.StatusOK {
				t.Fatalf("retry status %d body %s", got, out)
			}
			sent := up.bodyAt(2)
			if !strings.Contains(sent, "rs_auth") || !strings.Contains(sent, "cipher-auth") {
				t.Fatalf("auth retry lost verified identity: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCodexRedirectNotFollowed(t *testing.T) {
	for _, mode := range []string{"first-send", "replay"} {
		t.Run(mode, func(t *testing.T) {
			redirected := false
			evil := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				redirected = true
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			}))
			t.Cleanup(evil.Close)
			st := newTestStore(t)
			a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			item := codexReplayReasoning("rs_redir", ptrString("cipher-redir"), "sum-redir")
			up := &replayUpstream{turns: []replayUpstreamTurn{{redirect: evil.URL + "/v1/responses"}}}
			if mode == "replay" {
				up.turns = []replayUpstreamTurn{{body: codexReplaySSE([]string{item}, "")}, {redirect: evil.URL + "/v1/responses"}}
			}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
			if mode == "replay" {
				if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false)); got != http.StatusOK {
					t.Fatalf("seed status %d body %s", got, out)
				}
			}
			status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item))
			if status < 400 {
				t.Fatalf("redirect status %d body %s", status, out)
			}
			if redirected {
				t.Fatal("tracked redirect was followed")
			}
		})
	}
}

func TestResponsesReplayCodexScopesAndLegacyBinding(t *testing.T) {
	t.Run("open", func(t *testing.T) {
		st := openTestStore(t, false)
		a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
		if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
			{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
		}}); err != nil {
			t.Fatal(err)
		}
		cap := &codexChatCapture{}
		srv := httptest.NewServer(cap)
		t.Cleanup(srv.Close)
		ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
		item := codexReplayReasoning("rs_open", ptrString("cipher-open"), "sum-open")
		codexReplaySetSSE(cap, codexReplaySSE([]string{item}, ""))
		if got, out := replayPost(t, ts.URL, "", "/v1/responses", replayRequest(false)); got != http.StatusOK {
			t.Fatalf("seed status %d body %s", got, out)
		}
		codexReplaySetSSE(cap, codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, ""))
		if got, out := replayPost(t, ts.URL, "", "/v1/responses", replayRequest(false, item)); got != http.StatusOK {
			t.Fatalf("replay status %d body %s", got, out)
		}
		if sent := cap.lastBody(); !strings.Contains(sent, "rs_open") || !strings.Contains(sent, "cipher-open") {
			t.Fatalf("open scope lost replay: %s", sent)
		}
	})

	t.Run("key isolation", func(t *testing.T) {
		st := newTestStore(t)
		a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
		if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
			{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
		}}); err != nil {
			t.Fatal(err)
		}
		first, err := st.NewAccessKey(t.Context(), "first")
		if err != nil {
			t.Fatal(err)
		}
		second, err := st.NewAccessKey(t.Context(), "second")
		if err != nil {
			t.Fatal(err)
		}
		cap := &codexChatCapture{}
		srv := httptest.NewServer(cap)
		t.Cleanup(srv.Close)
		ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
		item := codexReplayReasoning("rs_key", ptrString("cipher-key"), "sum-key")
		codexReplaySetSSE(cap, codexReplaySSE([]string{item}, ""))
		if got, out := replayPost(t, ts.URL, first.Token, "/v1/responses", replayRequest(false)); got != http.StatusOK {
			t.Fatalf("seed status %d body %s", got, out)
		}
		codexReplaySetSSE(cap, codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, ""))
		if got, out := replayPost(t, ts.URL, second.Token, "/v1/responses", replayRequest(false, item)); got != http.StatusOK {
			t.Fatalf("other key status %d body %s", got, out)
		}
		if sent := cap.lastBody(); strings.Contains(sent, "rs_key") || strings.Contains(sent, "cipher-key") || !strings.Contains(sent, "sum-key") {
			t.Fatalf("key scope did not project state: %s", sent)
		}
	})

	for _, missing := range []string{"generation", "account"} {
		t.Run("legacy/"+missing, func(t *testing.T) {
			st := newTestStore(t)
			creds := codexChatCreds("acct-a", "gen-a", "access-acct-a")
			if missing == "generation" {
				creds.CodexGrantGeneration = ""
			} else {
				creds.AccountID = ""
			}
			a := &domain.Provider{
				Name: "codex", BaseURL: codexgrant.APIBase, Protocol: domain.ProtocolOpenAICodex,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer, OAuthCreds: creds,
			}
			if err := st.CreateProvider(t.Context(), a); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			cap := &codexChatCapture{}
			srv := httptest.NewServer(cap)
			t.Cleanup(srv.Close)
			ts, px := startChatProxyTransportWithProxy(t, st, codexRouteTransport{base: srv.URL})
			item := codexReplayReasoning("rs_legacy", ptrString("cipher-legacy"), "sum-legacy")
			codexReplaySetSSE(cap, codexReplaySSE([]string{item}, ""))
			if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false)); got != http.StatusOK {
				t.Fatalf("seed status %d body %s", got, out)
			}
			if px.responsesReplay.size() != 0 {
				t.Fatalf("incomplete binding enrolled %d records", px.responsesReplay.size())
			}
			live, err := st.GetProvider(t.Context(), a.ID)
			if err != nil {
				t.Fatal(err)
			}
			if missing == "generation" && live.OAuthCreds.CodexGrantGeneration == "" {
				t.Fatal("lazy Codex generation initialization did not persist")
			}
			responseItem := codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")
			if missing == "generation" {
				responseItem = item
			}
			codexReplaySetSSE(cap, codexReplaySSE([]string{responseItem}, ""))
			if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item)); got != http.StatusOK {
				t.Fatalf("replay status %d body %s", got, out)
			}
			if sent := cap.lastBody(); strings.Contains(sent, "rs_legacy") || strings.Contains(sent, "cipher-legacy") || !strings.Contains(sent, "sum-legacy") {
				t.Fatalf("incomplete binding forwarded opaque state: %s", sent)
			}
			if missing == "generation" {
				if px.responsesReplay.size() == 0 {
					t.Fatal("completed binding did not enroll after the readable turn")
				}
				if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item)); got != http.StatusOK {
					t.Fatalf("completed replay status %d body %s", got, out)
				}
				if sent := cap.lastBody(); !strings.Contains(sent, "rs_legacy") || !strings.Contains(sent, "cipher-legacy") {
					t.Fatalf("completed binding did not replay exact state: %s", sent)
				}
			} else if px.responsesReplay.size() != 0 {
				t.Fatalf("accountless binding enrolled %d records", px.responsesReplay.size())
			}
		})
	}
}

func TestResponsesReplayCodexUnsafeAndIneligibleShapes(t *testing.T) {
	t.Run("unsafe non-reasoning cipher", func(t *testing.T) {
		st := newTestStore(t)
		a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
		if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
			{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
		}}); err != nil {
			t.Fatal(err)
		}
		key, err := st.NewAccessKey(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		cap := &codexChatCapture{sse: codexReplaySSE([]string{codexReplayReasoning("rs_safe", ptrString("cipher-safe"), "sum-safe")}, "")}
		srv := httptest.NewServer(cap)
		t.Cleanup(srv.Close)
		ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
		for _, body := range []string{
			`{"model":"combo","store":false,"input":[{"type":"message","role":"user","content":"hi","encrypted_content":"cipher-message"}]}`,
			`{"model":"combo","store":false,"input":"hi","include":["reasoning.encrypted_content","output.encrypted_content"]}`,
			`{"model":"combo","store":false,"include":["output.encrypted_content"]}`,
		} {
			status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", body)
			if status != http.StatusBadRequest || cap.n != 0 || !strings.Contains(out, responsesReplayUnsafeOpaque) {
				t.Fatalf("unsafe status=%d hits=%d body=%s", status, cap.n, out)
			}
		}
	})

	t.Run("ineligible mixed target", func(t *testing.T) {
		st := newTestStore(t)
		a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
		plain := &domain.Provider{
			Name: "plain", BaseURL: "https://plain.example", Protocol: domain.ProtocolOpenAIResponses, APIKey: "plain-key",
		}
		if err := st.CreateProvider(t.Context(), plain); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
			{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
			{ProviderID: plain.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
		}}); err != nil {
			t.Fatal(err)
		}
		key, err := st.NewAccessKey(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		cap := &codexChatCapture{}
		srv := httptest.NewServer(cap)
		t.Cleanup(srv.Close)
		ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
		item := codexReplayReasoning("rs_mixed", ptrString("cipher-mixed"), "sum-mixed")
		status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item))
		if status != http.StatusBadRequest || cap.n != 0 || !strings.Contains(string(out), "ambiguous across multiple providers") {
			t.Fatalf("ineligible mix status=%d hits=%d body=%s", status, cap.n, out)
		}
	})
}

func TestResponsesReplayCodexObservationUsesBoundedRegistry(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := responsesReplayBinding{
		Scope: "scope", ComboID: 1, Protocol: domain.ProtocolOpenAICodex, ProviderID: 7,
		Generation: "gen", Account: "acct", Endpoint: codexgrant.ResponsesURL,
		RouteModel: "gpt-5.3-codex", WireModel: "gpt-5.3-codex",
	}
	attempt := &responsesReplayAttempt{
		plan: &responsesReplayPlan{scope: "scope", comboID: 1, registry: reg},
		bind: bind, sourceBound: true,
	}
	for i := 0; i <= responsesReplayMaxObserved; i++ {
		attempt.stageItem(fmt.Sprintf("fc_%d", i), "function_call", nil)
	}
	attempt.commit()
	if reg.size() != 0 {
		t.Fatalf("overflow enrolled %d records", reg.size())
	}
}

func TestResponsesReplayCodexUnsafeShapesKeepLegacyForExcludedItems(t *testing.T) {
	body := `{"model":"combo","store":false,"input":[{"type":"compaction","encrypted_content":"opaque"}]}`
	req, unsafe := inspectResponsesReplayRequest([]byte(body), "scope", 1)
	if req != nil || unsafe != "" {
		t.Fatalf("unsupported item entered scoped policy: req=%+v unsafe=%q", req, unsafe)
	}
	body = `{"model":"combo","store":false,"input":[{"type":"reasoning","id":"rs","encrypted_content":"cipher","summary":[],"content":[{"type":"reasoning_text","text":"x"}]}]}`
	req, unsafe = inspectResponsesReplayRequest([]byte(body), "scope", 1)
	if req == nil || unsafe != "" {
		t.Fatalf("supported reasoning rejected: req=%+v unsafe=%q", req, unsafe)
	}
}

func ptrString(value string) *string { return &value }

func TestResponsesReplayMixedCodexGrokRoundRobin(t *testing.T) {
	st := newTestStore(t)
	codex := addCodexChatProvider(t, st, "codex", "acct-c", "gen-c")
	build := &domain.Provider{
		Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: chatCreds("conn-g", "user-g", "access-g"),
	}
	if err := st.CreateProvider(t.Context(), build); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyRoundRobin, Targets: []domain.ComboTarget{
		{ProviderID: codex.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
		{ProviderID: build.ID, UpstreamModel: "grok-4.7", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	codexCap := &codexChatCapture{}
	codexSrv := httptest.NewServer(codexCap)
	t.Cleanup(codexSrv.Close)
	buildUp := &replayUpstream{turns: []replayUpstreamTurn{
		{body: replaySSE(replayReasoningJSON("rs_g1", "cipher-g1", "sum-g1"))},
	}}
	buildSrv := httptest.NewServer(buildUp)
	t.Cleanup(buildSrv.Close)
	ts, _ := startChatProxyTransportWithProxy(t, st, authRouteTransport{byAuth: map[string]string{
		"Bearer " + codex.OAuthCreds.AccessToken: codexSrv.URL,
		"Bearer access-g":                        buildSrv.URL,
	}})

	c1 := codexReplayReasoning("rs_c1", ptrString("cipher-c1"), "sum-c1")
	c2 := codexReplayReasoning("rs_c2", ptrString("cipher-c2"), "sum-c2")
	codexReplaySetSSE(codexCap, codexReplaySSE([]string{c1}, ""))
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true)); status != http.StatusOK {
		t.Fatalf("C1 status %d body %s", status, out)
	}
	codexReplaySetSSE(codexCap, codexReplaySSE([]string{c2}, ""))
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true, c1)); status != http.StatusOK {
		t.Fatalf("G1 status %d body %s", status, out)
	}
	if sent := buildUp.bodyAt(0); strings.Contains(sent, "rs_c1") || strings.Contains(sent, "cipher-c1") || !strings.Contains(sent, "sum-c1") {
		t.Fatalf("Grok received unprojected Codex state: %s", sent)
	}
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true, c1, replayReasoningJSON("rs_g1", "cipher-g1", "sum-g1"))); status != http.StatusOK {
		t.Fatalf("C2 status %d body %s", status, out)
	}
	sent := codexCap.lastBody()
	if !strings.Contains(sent, "rs_c1") || !strings.Contains(sent, "cipher-c1") || strings.Contains(sent, "rs_g1") ||
		strings.Contains(sent, "cipher-g1") || !strings.Contains(sent, "sum-g1") {
		t.Fatalf("Codex did not keep its own state and project Grok: %s", sent)
	}
}

func TestResponsesReplayMixedCodexGrokPrecommitFailover(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			st := newTestStore(t)
			codex := addCodexChatProvider(t, st, "codex", "acct-c", "gen-c")
			build := &domain.Provider{
				Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: chatCreds("conn-g", "user-g", "access-g"),
			}
			if err := st.CreateProvider(t.Context(), build); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: codex.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
				{ProviderID: build.ID, UpstreamModel: "grok-4.7", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			codexCap := &codexChatCapture{}
			codexSrv := httptest.NewServer(codexCap)
			t.Cleanup(codexSrv.Close)
			g1JSON := replayReasoningJSON("rs_g1", "cipher-g1", "sum-g1")
			buildUp := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(g1JSON)}}}
			buildSrv := httptest.NewServer(buildUp)
			t.Cleanup(buildSrv.Close)
			ts, px := startChatProxyTransportWithProxy(t, st, authRouteTransport{byAuth: map[string]string{
				"Bearer " + codex.OAuthCreds.AccessToken: codexSrv.URL,
				"Bearer access-g":                        buildSrv.URL,
			}})

			c1 := codexReplayReasoning("rs_c1", ptrString("cipher-c1"), "sum-c1")
			c2 := codexReplayReasoning("rs_c2", ptrString("cipher-c2"), "sum-c2")
			codexReplaySetSSE(codexCap, codexReplaySSE([]string{c1}, ""))
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream)); status != http.StatusOK {
				t.Fatalf("seed status %d body %s", status, out)
			}
			codexCap.mu.Lock()
			codexCap.failN = 2
			codexCap.mu.Unlock()
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, c1)); status != http.StatusOK {
				t.Fatalf("failover status %d body %s", status, out)
			}
			if sent := buildUp.bodyAt(0); strings.Contains(sent, "rs_c1") || strings.Contains(sent, "cipher-c1") || !strings.Contains(sent, "sum-c1") {
				t.Fatalf("failover did not rebuild from original history: %s", sent)
			}
			px.clearBackoff(codex.ID)
			codexCap.mu.Lock()
			codexCap.failN = 0
			codexCap.sse = codexReplaySSE([]string{c2}, "")
			codexCap.mu.Unlock()
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, c1, g1JSON)); status != http.StatusOK {
				t.Fatalf("return status %d body %s", status, out)
			}
			sent := codexCap.lastBody()
			if !strings.Contains(sent, "rs_c1") || !strings.Contains(sent, "cipher-c1") || strings.Contains(sent, "rs_g1") ||
				strings.Contains(sent, "cipher-g1") || !strings.Contains(sent, "sum-g1") {
				t.Fatalf("return did not keep Codex and project Grok: %s", sent)
			}
			if buildUp.count() != 1 {
				t.Fatalf("failover contacted Grok %d times", buildUp.count())
			}
		})
	}
}

func TestResponsesReplayCodexDeliveryFailureDoesNotEnroll(t *testing.T) {
	st := newTestStore(t)
	a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	item := codexReplayReasoning("rs_fail", ptrString("cipher-fail"), "sum-fail")
	up := &replayUpstream{turns: []replayUpstreamTurn{{body: codexReplaySSE([]string{item}, "")}}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	mux := http.NewServeMux()
	px := New(st, nil)
	px.streamClient = &http.Client{Transport: codexRouteTransport{base: srv.URL}}
	px.client = px.streamClient
	px.Mount(mux)
	req := httptest.NewRequest(http.MethodPost, "http://proxy/v1/responses", strings.NewReader(replayRequest(true)))
	req.Header.Set("Authorization", "Bearer "+key.Token)
	req.Header.Set("Content-Type", "application/json")
	w := &replayTerminalFailWriter{err: context.Canceled, failOn: `"type":"response.completed"`}
	mux.ServeHTTP(w, req)
	if px.responsesReplay.size() != 0 {
		t.Fatalf("failed terminal write enrolled %d records", px.responsesReplay.size())
	}
}

func TestResponsesReplayCodexTerminalAgreement(t *testing.T) {
	item := codexReplayReasoning("rs_finish", ptrString("cipher-finish"), "readable")
	seed := codexReplaySSE([]string{item}, "")
	for _, tc := range []struct {
		name, tail string
		want       int
	}{
		{name: "single terminal", want: 1},
		{name: "matching terminal", tail: `data: {"response":{"output":[` + item + `],"status":"completed","id":"resp_up"},"type":"response.completed"}` + "\n\n", want: 1},
		{name: "missing terminal item", tail: `data: {"type":"response.completed","response":{"id":"resp_up","status":"completed","output":[]}}` + "\n\n"},
		{name: "terminal status conflict", tail: `data: {"type":"response.completed","response":{"id":"resp_up","status":"incomplete","output":[` + item + `]}}` + "\n\n"},
		{name: "late cancellation", tail: `data: {"type":"response.cancelled","response":{"status":"cancelled"}}` + "\n\n"},
		{name: "late canceled status", tail: `data: {"type":"response.updated","response":{"status":"canceled"}}` + "\n\n"},
		{name: "malformed named completion", tail: "event: response.completed\ndata: {}\n\n"},
	} {
		for _, stream := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/stream=%t", tc.name, stream), func(t *testing.T) {
				st := newTestStore(t)
				p := addCodexChatProvider(t, st, "codex", "acct", "gen")
				if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
					{ProviderID: p.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
				}}); err != nil {
					t.Fatal(err)
				}
				key := xaiAccessKey(t, st)
				up := &replayUpstream{turns: []replayUpstreamTurn{{body: seed + tc.tail}}}
				srv := httptest.NewServer(up)
				t.Cleanup(srv.Close)
				ts, px := startChatProxyTransportWithProxy(t, st, codexRouteTransport{base: srv.URL})
				status, out := replayPost(t, ts.URL, key, "/v1/responses", replayRequest(stream))
				if status != http.StatusOK || !strings.Contains(out, "cipher-finish") || up.count() != 1 {
					t.Fatalf("observer changed delivery: status=%d, calls=%d, body=%s", status, up.count(), out)
				}
				if got := px.responsesReplay.size(); got != tc.want {
					t.Fatalf("record count = %d, want %d", got, tc.want)
				}
				if tc.want > 0 {
					if status, _ := replayPost(t, ts.URL, key, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK || !strings.Contains(up.bodyAt(1), `"encrypted_content":"cipher-finish"`) {
						t.Fatalf("matching terminal did not allow replay: status=%d body=%s", status, up.bodyAt(1))
					}
				}
			})
		}
	}
}

func TestResponsesReplayCodexProfileAdmission(t *testing.T) {
	official := func() *domain.Provider {
		return &domain.Provider{
			ID: 1, BaseURL: codexgrant.APIBase, Protocol: domain.ProtocolOpenAICodex,
			AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
			OAuthCreds: codexChatCreds("acct", "gen", "access"),
		}
	}
	if !responsesReplayProfile(domain.ComboTarget{Provider: official(), UpstreamModel: "gpt-5.3-codex"}) {
		t.Fatal("official Codex grant was not admitted")
	}
	custom := official()
	custom.BaseURL = "https://example.test/backend-api/codex"
	if responsesReplayProfile(domain.ComboTarget{Provider: custom, UpstreamModel: "gpt-5.3-codex"}) {
		t.Fatal("custom Codex host was admitted")
	}
	apiKey := official()
	apiKey.AuthMethod = domain.AuthAPIKey
	if responsesReplayProfile(domain.ComboTarget{Provider: apiKey, UpstreamModel: "gpt-5.3-codex"}) {
		t.Fatal("Codex API key was admitted")
	}
	mixed := official()
	mixed.OAuthCreds.GrokBuildAuth = true
	if responsesReplayProfile(domain.ComboTarget{Provider: mixed, UpstreamModel: "gpt-5.3-codex"}) {
		t.Fatal("mixed Codex grant was admitted")
	}
	legacy := official()
	legacy.OAuthCreds.CodexGrantGeneration = ""
	if !responsesReplayProfile(domain.ComboTarget{Provider: legacy, UpstreamModel: "gpt-5.3-codex"}) {
		t.Fatal("legacy Codex grant was excluded before readable projection")
	}
}

func TestResponsesReplayCodexWireModelMatchesFinalBody(t *testing.T) {
	for _, tc := range []struct {
		name      string
		upstream  string
		thinking  *ir.Thinking
		reasoning domain.ReasoningDialect
		wantModel string
	}{
		{name: "suffix without intent", upstream: "gpt-5.3-codex-high", wantModel: "gpt-5.3-codex"},
		{name: "suffix with intent", upstream: "gpt-5.3-codex-high", thinking: &ir.Thinking{Mode: ir.ThinkingLevel, Level: "high"}, wantModel: "gpt-5.3-codex-high"},
		{name: "unrecognized suffix", upstream: "gpt-5.3-codex-spark", wantModel: "gpt-5.3-codex-spark"},
		{name: "parenthetical suffix", upstream: "gpt-5.3-codex(ultra)", wantModel: "gpt-5.3-codex"},
		{name: "dialect none", upstream: "gpt-5.3-codex-high", reasoning: domain.ReasoningNone, wantModel: "gpt-5.3-codex-high"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			provider := &domain.Provider{Protocol: domain.ProtocolOpenAICodex, ReasoningDialect: tc.reasoning}
			req := &ir.Request{Model: "combo", Thinking: tc.thinking}
			applyUpstreamModel(req, tc.upstream)
			predicted := responsesReplayWireModelFor(req, codexCodec, provider)
			encoded, err := codexCodec.encodeRequest(req)
			if err != nil {
				t.Fatal(err)
			}
			finalized, err := finalizeEncodedBody(encoded, req, codexCodec, provider)
			if err != nil {
				t.Fatal(err)
			}
			actual := reqModelFromBody(finalized)
			if predicted != actual || actual != tc.wantModel {
				t.Fatalf("predicted=%q actual=%q want=%q body=%s", predicted, actual, tc.wantModel, finalized)
			}
		})
	}
}
func TestResponsesReplayMixedCodexPublicXAIRoundRobin(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			st := newTestStore(t)
			codex := addCodexChatProvider(t, st, "codex", "acct-c", "gen-c")
			xai := &domain.Provider{
				Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: xaiTestCreds("gen-x", "user-x"),
			}
			if err := st.CreateProvider(t.Context(), xai); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyRoundRobin, Targets: []domain.ComboTarget{
				{ProviderID: codex.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
				{ProviderID: xai.ID, UpstreamModel: "grok-4.7", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			codexCap := &codexChatCapture{}
			codexSrv := httptest.NewServer(codexCap)
			t.Cleanup(codexSrv.Close)
			x1 := replayReasoningJSON("rs_x1", "cipher-x1", "sum-x1")
			xaiBody, xaiType := replaySSE(x1), "text/event-stream"
			if !stream {
				xaiBody, xaiType = replayUnary(x1), "application/json"
			}
			xaiUp := &replayUpstream{turns: []replayUpstreamTurn{{body: xaiBody, contentType: xaiType}}}
			xaiSrv := httptest.NewServer(xaiUp)
			t.Cleanup(xaiSrv.Close)
			ts, _ := startChatProxyTransportWithProxy(t, st, authRouteTransport{byAuth: map[string]string{
				"Bearer " + codex.OAuthCreds.AccessToken: codexSrv.URL,
				"Bearer " + xai.OAuthCreds.AccessToken:   xaiSrv.URL,
			}})
			c1 := codexReplayReasoning("rs_c1", ptrString("cipher-c1"), "sum-c1")
			c2 := codexReplayReasoning("rs_c2", ptrString("cipher-c2"), "sum-c2")
			codexReplaySetSSE(codexCap, codexReplaySSE([]string{c1}, ""))
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream)); status != http.StatusOK {
				t.Fatalf("C1 status %d body %s", status, out)
			}
			codexReplaySetSSE(codexCap, codexReplaySSE([]string{c2}, ""))
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, c1)); status != http.StatusOK {
				t.Fatalf("X1 status %d body %s", status, out)
			}
			if sent := xaiUp.bodyAt(0); strings.Contains(sent, "rs_c1") || strings.Contains(sent, "cipher-c1") || !strings.Contains(sent, "sum-c1") {
				t.Fatalf("xAI received unprojected Codex state: %s", sent)
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, c1, x1)); status != http.StatusOK {
				t.Fatalf("C2 status %d body %s", status, out)
			}
			sent := codexCap.lastBody()
			if !strings.Contains(sent, "rs_c1") || !strings.Contains(sent, "cipher-c1") || strings.Contains(sent, "rs_x1") ||
				strings.Contains(sent, "cipher-x1") || !strings.Contains(sent, "sum-x1") {
				t.Fatalf("Codex did not keep its own state and project xAI: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCodexAuthRetryRejectsChangedGrant(t *testing.T) {
	st := newTestStore(t)
	a := addCodexChatProvider(t, st, "codex", "acct-a", "gen-a")
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: a.ID, UpstreamModel: "gpt-5.3-codex", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	item := codexReplayReasoning("rs_retry", ptrString("cipher-retry"), "sum-retry")
	up := &replayUpstream{turns: []replayUpstreamTurn{
		{body: codexReplaySSE([]string{item}, "")},
		{status: http.StatusUnauthorized},
		{body: codexReplaySSE([]string{codexReplayReasoning("rs_next", ptrString("cipher-next"), "sum-next")}, "")},
	}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	ts := startChatProxyTransport(t, st, codexRouteTransport{base: srv.URL})
	if got, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false)); got != http.StatusOK {
		t.Fatalf("seed status %d body %s", got, out)
	}
	original := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "auth.openai.com" {
			return original.RoundTrip(r)
		}
		raw, _ := json.Marshal(map[string]any{
			"access_token": "access-rotated", "refresh_token": "refresh-rotated", "expires_in": 600,
		})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = original })
	guards := 0
	testResponsesReplayResolved = func(*domain.Provider) {
		guards++
		if guards != 2 {
			return
		}
		live, err := st.GetProvider(t.Context(), a.ID)
		if err != nil {
			return
		}
		live.OAuthCreds.CodexGrantGeneration = "gen-b"
		_ = st.UpdateProvider(t.Context(), live)
		testResponsesReplayResolved = nil
	}
	t.Cleanup(func() { testResponsesReplayResolved = nil })
	status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(false, item))
	if status != http.StatusBadGateway {
		t.Fatalf("changed grant retry status %d body %s", status, out)
	}
	if up.count() != 2 {
		t.Fatalf("changed grant retry contacted upstream %d times, want 2", up.count())
	}
}

func TestResponsesReplayCodexUnsafeCipherAliases(t *testing.T) {
	t.Run("reasoning include and ordinary text", func(t *testing.T) {
		body := []byte(`{"store":false,"include":["reasoning.encrypted_content"],"input":[` +
			`{"type":"reasoning","id":"rs","encrypted_content":"cipher","summary":[{"type":"summary_text","text":"encrypted_content"}]},` +
			`{"type":"function_call_output","call_id":"call","output":"{\"encrypted_function_args\":\"plain text\"}"}]}`)
		req, unsafe := inspectResponsesReplayRequest(body, "scope", 1)
		if req == nil || unsafe != "" {
			t.Fatalf("rejected supported reasoning or treated tool text as wire state: %q", unsafe)
		}
	})
	for _, tc := range []struct {
		name string
		item string
	}{
		{name: "message encrypts", item: `{"type":"message","role":"user","content":"hi","encrypted_content":"c"}`},
		{name: "function encrypts", item: `{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":"{}","encrypted_content":"c"}`},
		{name: "encrypted function args", item: `{"type":"function_call","id":"fc","call_id":"call","name":"f","arguments":"{}","encrypted_function_args":["c"]}`},
		{name: "tool output encrypts", item: `{"type":"function_call_output","call_id":"call","output":[{"type":"encrypted_content","encrypted_content":"c"}]}`},
		{name: "reasoning nested encrypts", item: `{"type":"reasoning","id":"rs","summary":[{"type":"summary_text","text":"s"}],"content":[{"type":"reasoning_text","encrypted_content":"c"}]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := `{"model":"combo","store":false,"input":[` + tc.item + `]}`
			req, unsafe := inspectResponsesReplayRequest([]byte(body), "scope", 1)
			if req != nil || unsafe != responsesReplayUnsafeOpaque {
				t.Fatalf("unsafe alias not rejected: req=%+v unsafe=%q", req, unsafe)
			}
		})
	}
}
