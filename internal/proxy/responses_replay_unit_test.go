package proxy

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"airouter/internal/domain"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/ir"
	"airouter/internal/proxy/sse"
	"airouter/internal/xaigrant"
)

func replayTestBinding(scope string, comboID int64, providerID int64, gen, account, wire string) responsesReplayBinding {
	return responsesReplayBinding{
		Scope: scope, ComboID: comboID, Protocol: domain.ProtocolGrokBuild, ProviderID: providerID,
		Generation: gen, Account: account, Endpoint: grokbuild.BaseURL + grokbuild.ResponsesPath,
		RouteModel: wire, WireModel: wire,
	}
}

func replayAttemptForTest(reg *responsesReplayRegistry, scope string, comboID int64, bind responsesReplayBinding) *responsesReplayAttempt {
	return &responsesReplayAttempt{
		plan:        &responsesReplayPlan{scope: scope, comboID: comboID, registry: reg},
		bind:        bind,
		sourceBound: true,
	}
}

func TestResponsesReplayDigestIdentity(t *testing.T) {
	reg := newResponsesReplayRegistry()
	cipher := "cipher"
	empty := ""
	other := "other"
	base := reg.digest("scope", 1, "rs_1", &cipher)
	cases := []struct {
		name          string
		scope         string
		combo         int64
		id            string
		cipher        *string
		wantDifferent bool
	}{
		{"same", "scope", 1, "rs_1", &cipher, false},
		{"caller", "other", 1, "rs_1", &cipher, true},
		{"combo", "scope", 2, "rs_1", &cipher, true},
		{"id", "scope", 1, "rs_2", &cipher, true},
		{"absent", "scope", 1, "rs_1", nil, true},
		{"empty", "scope", 1, "rs_1", &empty, true},
		{"other", "scope", 1, "rs_1", &other, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := reg.digest(tc.scope, tc.combo, tc.id, tc.cipher)
			if (got != base) != tc.wantDifferent {
				t.Fatalf("digest different=%v want %v", got != base, tc.wantDifferent)
			}
		})
	}
}

func TestResponsesReplayRegistryConflictAndExpiry(t *testing.T) {
	reg := newResponsesReplayRegistry()
	now := time.Unix(1000, 0)
	reg.now = func() time.Time { return now }
	cipher := "cipher"
	d := reg.digest("scope", 1, "rs_1", &cipher)
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	reg.record(d, bind)
	if !reg.match(d, bind) {
		t.Fatal("first owner did not match")
	}
	other := bind
	other.ProviderID = 8
	reg.record(d, other)
	if reg.match(d, bind) || reg.match(d, other) {
		t.Fatal("conflict authorized a replay")
	}
	// A repeated digest must not extend the original fixed lifetime.
	now = now.Add(responsesReplayTTL / 2)
	reg.record(d, bind)
	now = now.Add(responsesReplayTTL/2 + time.Nanosecond)
	if reg.match(d, bind) {
		t.Fatal("repeated digest extended expiry")
	}
}

func TestResponsesReplayRegistryCaps(t *testing.T) {
	reg := newResponsesReplayRegistry()
	reg.maxRecords = 4
	reg.maxScope = 2
	now := time.Unix(2000, 0)
	reg.now = func() time.Time { return now }
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	for i, id := range []string{"rs_1", "rs_2", "rs_3"} {
		cipher := id
		now = now.Add(time.Second)
		reg.record(reg.digest("scope", 1, id, &cipher), bind)
		if i == 2 && reg.size() != 2 {
			t.Fatalf("scope cap size = %d, want 2", reg.size())
		}
	}
	old := reg.digest("scope", 1, "rs_1", strPtr("rs_1"))
	if reg.match(old, bind) {
		t.Fatal("oldest scope record was not evicted")
	}
	for i := 0; i < 6; i++ {
		scope := "s" + string(rune('a'+i))
		cipher := "c"
		now = now.Add(time.Second)
		reg.record(reg.digest(scope, 1, "rs", &cipher), replayTestBinding(scope, 1, int64(i+1), "gen", "user", "grok-build"))
	}
	if reg.size() > 4 {
		t.Fatalf("global cap size = %d", reg.size())
	}
}

func TestResponsesReplayRegistryConcurrent(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(n int) {
			defer wg.Done()
			cipher := "c" + string(rune('a'+n%8))
			d := reg.digest("scope", 1, "rs", &cipher)
			reg.record(d, bind)
			_ = reg.match(d, bind)
		}(i)
	}
	wg.Wait()
}

func TestInspectResponsesReplayRequest(t *testing.T) {
	ok := `{"model":"c","store":false,"input":[{"type":"message","role":"user","content":"hi"},{"type":"reasoning","id":"rs","encrypted_content":"c","summary":[]}]}`
	if req, unsafe := inspectResponsesReplayRequest([]byte(ok), "scope", 1); req == nil || unsafe != "" {
		t.Fatalf("eligible rejected: req=%v unsafe=%q", req != nil, unsafe)
	}
	excluded := []string{
		`{"model":"c","input":[]}`,
		`{"model":"c","store":true,"input":[]}`,
		`{"model":"c","store":false,"previous_response_id":"r","input":[]}`,
		`{"model":"c","store":false,"conversation":{},"input":[]}`,
		`{"model":"c","store":false,"background":false,"input":[]}`,
		`{"model":"c","store":false,"tools":[{"type":"web_search"}],"input":[]}`,
		`{"model":"c","store":false,"input":[{"type":"item_reference","id":"rs"}]}`,
	}
	for _, body := range excluded {
		if req, unsafe := inspectResponsesReplayRequest([]byte(body), "scope", 1); req != nil || unsafe != "" {
			t.Fatalf("excluded body accepted: %s", body)
		}
	}
	unsafe := []string{
		`{"model":"c","store":false,"input":[],"input":[]}`,
		`{"model":"c","store":false,"input":[]","store":true}`,
		`{"model":"c","store":false,"input":[{"type":"reasoning","id":7}]}`,
		`{"model":"c","store":false,"input":[{"type":"reasoning","summary":[null]}]}`,
	}
	for _, body := range unsafe {
		if req, msg := inspectResponsesReplayRequest([]byte(body), "scope", 1); req != nil || msg == "" {
			t.Fatalf("unsafe body accepted: %s", body)
		}
	}
}

func TestProjectResponsesReplayNative(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	match := "match"
	reg.record(reg.digest("scope", 1, "rs_a", &match), bind)
	body := `{"model":"m","store":false,"prompt_cache_key":"k","input":[` +
		`{"type":"reasoning","id":"rs_a","encrypted_content":"match","status":"completed","summary":[{"type":"summary_text","text":"a"}]},` +
		`{"type":"reasoning","id":"rs_b","encrypted_content":"foreign","status":"completed","summary":[{"type":"summary_text","text":"b"}]},` +
		`{"type":"function_call","id":"fc_b","call_id":"call_b","name":"read","arguments":"{}"},` +
		`{"type":"message","role":"user","content":"next"}]}`
	out, changed, err := projectResponsesReplayNative([]byte(body), attempt)
	if err != nil || !changed {
		t.Fatalf("project changed=%v err=%v", changed, err)
	}
	text := string(out)
	for _, want := range []string{`"id":"rs_a"`, `"encrypted_content":"match"`, `"text":"b"`, `"call_id":"call_b"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s: %s", want, text)
		}
	}
	for _, bad := range []string{`"rs_b"`, `"foreign"`, `"fc_b"`} {
		if strings.Contains(text, bad) {
			t.Fatalf("foreign state survived %s: %s", bad, text)
		}
	}
	if !strings.Contains(text, `"prompt_cache_key":"k"`) || !strings.HasPrefix(text, `{"model":"m"`) {
		t.Fatalf("non-history bytes changed: %s", text)
	}

	allMatch := `{"model":"m","store":false,"input":[{"type":"reasoning","id":"rs_a","encrypted_content":"match","summary":[]}]}`
	again, changed, err := projectResponsesReplayNative([]byte(allMatch), attempt)
	if err != nil || changed || string(again) != allMatch {
		t.Fatalf("all-match body changed: changed=%v err=%v %s", changed, err, again)
	}

	drop := `{"model":"m","store":false,"input":[{"type":"reasoning","id":"rs_x","encrypted_content":"x","summary":[{"type":"summary_text","text":""}]},{"type":"message","role":"user","content":"n"}]}`
	got, changed, err := projectResponsesReplayNative([]byte(drop), attempt)
	if err != nil || !changed || strings.Contains(string(got), `"rs_x"`) || strings.Contains(string(got), `"type":"reasoning"`) {
		t.Fatalf("empty-summary item not dropped: %s err=%v", got, err)
	}
}

func TestProjectResponsesReplayIR(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	match := "match"
	reg.record(reg.digest("scope", 1, "rs_a", &match), bind)
	foreign := "foreign"
	req := &ir.Request{Messages: []ir.Message{{Role: ir.RoleAssistant, Content: []ir.ContentBlock{
		{Type: ir.BlockReasoning, Text: "a", ResponsesReasoning: &ir.ResponsesReasoning{ID: "rs_a", EncryptedContent: &match, Status: "completed", Summary: []ir.ReasoningSummaryPart{{Type: "summary_text", Text: "a"}}}},
		{Type: ir.BlockReasoning, Text: "b", ResponsesReasoning: &ir.ResponsesReasoning{ID: "rs_b", EncryptedContent: &foreign, Status: "completed", Summary: []ir.ReasoningSummaryPart{{Type: "summary_text", Text: "b"}}}},
		{Type: ir.BlockToolUse, ToolID: "call", ToolName: "read", ResponsesItemID: "fc_b"},
	}}}}
	changed, err := projectResponsesReplayIR(req, attempt)
	if err != nil || !changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	content := req.Messages[0].Content
	if len(content) != 3 || content[0].ResponsesReasoning.ID != "rs_a" || *content[0].ResponsesReasoning.EncryptedContent != "match" {
		t.Fatalf("matching item changed: %+v", content[0])
	}
	if content[1].ResponsesReasoning.ID != "" || content[1].ResponsesReasoning.EncryptedContent != nil || content[1].Text != "b" {
		t.Fatalf("foreign item not projected: %+v", content[1])
	}
	if content[2].ResponsesItemID != "" || content[2].ToolID != "call" {
		t.Fatalf("tool link changed: %+v", content[2])
	}
}

func replaySSEEvent(t *testing.T, typ, item string) sse.Event {
	t.Helper()
	data := `{"type":"` + typ + `"`
	if item != "" {
		data += `,"item":` + item
	}
	data += `}`
	return sse.Event{Data: []byte(data)}
}

func TestResponsesReplayNativeObservationAuthority(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	added := `{"type":"reasoning","id":"rs_added","encrypted_content":"provisional","summary":[]}`
	if attempt.observeNativeSSE(replaySSEEvent(t, "response.output_item.added", added)) {
		t.Fatal("added event was terminal")
	}
	attempt.commit()
	if attempt.matchesReasoning("rs_added", strPtr("provisional")) {
		t.Fatal("provisional item enrolled")
	}

	done := `{"type":"reasoning","id":"rs_done","encrypted_content":"cipher","summary":[{"type":"summary_text","text":"s"}]}`
	attempt = replayAttemptForTest(reg, "scope", 1, bind)
	if attempt.observeNativeSSE(replaySSEEvent(t, "response.output_item.done", done)) {
		t.Fatal("done event was terminal")
	}
	terminal := sse.Event{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + done + `]}}`)}
	if !attempt.observeNativeSSE(terminal) {
		t.Fatal("terminal event not recognized")
	}
	attempt.commit()
	if !attempt.matchesReasoning("rs_done", strPtr("cipher")) {
		t.Fatal("authoritative done+terminal did not enroll")
	}

	// Terminal only.
	only := `{"type":"reasoning","id":"rs_only","encrypted_content":"only","summary":[]}`
	attempt = replayAttemptForTest(reg, "scope", 1, bind)
	terminal = sse.Event{Data: []byte(`{"type":"response.incomplete","response":{"status":"incomplete","output":[` + only + `]}}`)}
	attempt.observeNativeSSE(terminal)
	attempt.commit()
	if !attempt.matchesReasoning("rs_only", strPtr("only")) {
		t.Fatal("terminal-only item did not enroll")
	}

	// A ciphertext that disappears or changes at the terminal contradicts the
	// authoritative done snapshot.
	for _, terminalItem := range []string{
		`{"type":"reasoning","id":"rs_conflict","summary":[]}`,
		`{"type":"reasoning","id":"rs_conflict","encrypted_content":"changed","summary":[]}`,
	} {
		attempt = replayAttemptForTest(reg, "scope", 1, bind)
		done := `{"type":"reasoning","id":"rs_conflict","encrypted_content":"original","summary":[]}`
		attempt.observeNativeSSE(replaySSEEvent(t, "response.output_item.done", done))
		attempt.observeNativeSSE(sse.Event{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + terminalItem + `]}}`)})
		attempt.commit()
		if attempt.matchesReasoning("rs_conflict", strPtr("original")) || attempt.matchesReasoning("rs_conflict", strPtr("changed")) || attempt.matchesReasoning("rs_conflict", nil) {
			t.Fatal("contradictory terminal enrolled", terminalItem)
		}
	}

	// Explicit empty ciphertext is distinct from absent.
	attempt = replayAttemptForTest(reg, "scope", 1, bind)
	emptyItem := `{"type":"reasoning","id":"rs_empty","encrypted_content":"","summary":[]}`
	attempt.observeNativeSSE(sse.Event{Data: []byte(`{"type":"response.completed","response":{"status":"completed","output":[` + emptyItem + `]}}`)})
	attempt.commit()
	if !attempt.matchesReasoning("rs_empty", strPtr("")) || attempt.matchesReasoning("rs_empty", nil) {
		t.Fatal("empty ciphertext identity was not preserved")
	}

	// A staged done item without terminal evidence never enrolls.
	fresh := newResponsesReplayRegistry()
	attempt = replayAttemptForTest(fresh, "scope", 1, bind)
	doneOnly := `{"type":"reasoning","id":"rs_done_only","encrypted_content":"cipher","summary":[]}`
	attempt.observeNativeSSE(replaySSEEvent(t, "response.output_item.done", doneOnly))
	attempt.commit()
	if attempt.matchesReasoning("rs_done_only", strPtr("cipher")) || fresh.size() != 0 {
		t.Fatal("done-only evidence enrolled")
	}
}

func TestResponsesReplayNativeUnaryObservation(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	if attempt.observeNativeUnary([]byte(`{"status":"failed","output":[{"type":"reasoning","id":"rs_bad","encrypted_content":"x"}]}`)) {
		t.Fatal("failed unary response was accepted")
	}
	if reg.size() != 0 {
		t.Fatal("failed unary output enrolled")
	}
	attempt = replayAttemptForTest(reg, "scope", 1, bind)
	if !attempt.observeNativeUnary([]byte(`{"status":"completed","output":[{"type":"reasoning","id":"rs_ok","encrypted_content":"x"}]}`)) {
		t.Fatal("completed unary response rejected")
	}
	attempt.commit()
	if !attempt.matchesReasoning("rs_ok", strPtr("x")) {
		t.Fatal("completed unary output did not enroll")
	}
}

func TestResponsesReplayGuardRechecksLiveBinding(t *testing.T) {
	st := newTestStore(t)
	ctx := context.Background()
	creds := chatCreds("conn-1", "user-1", "access-1")
	provider := &domain.Provider{
		Name: "gb", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer, APIKey: "access-1", OAuthCreds: creds,
	}
	if err := st.CreateProvider(ctx, provider); err != nil {
		t.Fatal(err)
	}
	plan := &responsesReplayPlan{scope: "scope", comboID: 1, registry: newResponsesReplayRegistry()}
	bind, ok := responsesReplayBindingFor(provider, plan.scope, plan.comboID, "grok-build", "grok-build")
	if !ok {
		t.Fatal("binding rejected")
	}
	attempt := &responsesReplayAttempt{plan: plan, bind: bind, sourceBound: true}
	attemptCtx := withResponsesReplayAttempt(ctx, attempt)
	url := grokbuild.BaseURL + grokbuild.ResponsesPath
	body := []byte(`{"model":"grok-build","input":[]}`)
	px := New(st, nil)
	if err := px.guardResponsesReplay(attemptCtx, provider, url, body); err != nil {
		t.Fatalf("valid guard: %v", err)
	}
	live, err := st.GetProvider(ctx, provider.ID)
	if err != nil {
		t.Fatal(err)
	}
	live.OAuthCreds = chatCreds("conn-2", "user-1", "access-2")
	live.APIKey = "access-2"
	if err := st.UpdateProvider(ctx, live); err != nil {
		t.Fatal(err)
	}
	if err := px.guardResponsesReplay(attemptCtx, provider, url, body); err == nil {
		t.Fatal("reconnected provider passed the guard")
	}
}

func TestResponsesReplayBindingProfiles(t *testing.T) {
	xai := &domain.Provider{
		ID: 2, BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
		AuthMethod: domain.AuthOAuth, OAuthCreds: xaiTestCreds("gen", "user"),
	}
	if _, ok := responsesReplayBindingFor(xai, "scope", 1, "grok-4.7", "grok-4.7"); !ok {
		t.Fatal("official xAI binding rejected")
	}
	if _, ok := responsesReplayBindingFor(xai, "scope", 1, "grok-4", "grok-4"); ok {
		t.Fatal("unsupported xAI wire model accepted")
	}
	xai.BaseURL = "https://api.x.ai.evil/v1"
	if _, ok := responsesReplayBindingFor(xai, "scope", 1, "grok-4.7", "grok-4.7"); ok {
		t.Fatal("custom xAI endpoint accepted")
	}
}

func strPtr(s string) *string { return &s }
