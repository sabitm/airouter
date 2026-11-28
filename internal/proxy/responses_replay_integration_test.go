package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"airouter/internal/domain"
	"airouter/internal/proxy/grokbuild"
	"airouter/internal/proxy/sse"
	"airouter/internal/xaigrant"
)

type replayUpstreamTurn struct {
	status      int
	contentType string
	body        string
	redirect    string
}

type replayUpstream struct {
	mu     sync.Mutex
	turns  []replayUpstreamTurn
	bodies []string
	auth   []string
	hits   int
}

func (u *replayUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	u.mu.Lock()
	n := u.hits
	u.hits++
	u.bodies = append(u.bodies, string(body))
	u.auth = append(u.auth, r.Header.Get("Authorization"))
	turn := replayUpstreamTurn{contentType: "text/event-stream"}
	if len(u.turns) > 0 {
		if n >= len(u.turns) {
			n = len(u.turns) - 1
		}
		turn = u.turns[n]
	}
	u.mu.Unlock()
	if turn.redirect != "" {
		http.Redirect(w, r, turn.redirect, http.StatusTemporaryRedirect)
		return
	}
	if turn.status != 0 && (turn.status < 200 || turn.status >= 300) {
		http.Error(w, "upstream failure", turn.status)
		return
	}
	ctype := turn.contentType
	if ctype == "" {
		ctype = "text/event-stream"
	}
	w.Header().Set("Content-Type", ctype)
	w.WriteHeader(http.StatusOK)
	_, _ = io.WriteString(w, turn.body)
}

func (u *replayUpstream) bodyAt(i int) string {
	u.mu.Lock()
	defer u.mu.Unlock()
	if i < 0 || i >= len(u.bodies) {
		return ""
	}
	return u.bodies[i]
}

func (u *replayUpstream) count() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return u.hits
}

type replayRouteTransport struct {
	buildBase string
	xaiBase   string
}

func (t replayRouteTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if grokbuild.IsFixedInferenceURL(r.URL.String()) {
		return grokBuildRewriteTransport{base: t.buildBase}.RoundTrip(r)
	}
	if xaigrant.IsStandardResponsesURL(r.URL.String()) {
		return xaiRouteTransport{base: t.xaiBase}.RoundTrip(r)
	}
	return nil, io.ErrUnexpectedEOF
}

func replayReasoningJSON(id, cipher, summary string) string {
	return `{"type":"reasoning","id":"` + id + `","encrypted_content":"` + cipher + `","status":"completed","summary":[{"type":"summary_text","text":"` + summary + `"}]}`
}

func replaySSE(item string) string {
	return "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_up","status":"completed","output":[` + item + `]}}` + "\n\n"
}

func replayUnary(item string) string {
	return `{"id":"resp_up","status":"completed","output":[` + item + `]}`
}

func replayRequest(stream bool, items ...string) string {
	input := append(append([]string(nil), items...), `{"type":"message","role":"user","content":"next"}`)
	return fmt.Sprintf(`{"model":"combo","store":false,"stream":%v,"input":[%s]}`, stream, strings.Join(input, ","))
}

func replayPost(t *testing.T, base, token, path, body string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, base+path, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(out)
}

func TestResponsesReplayRoundRobinABAB(t *testing.T) {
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
			stream := tc.stream
			st := newTestStore(t)
			buildProv := &domain.Provider{
				Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
			}
			if err := st.CreateProvider(t.Context(), buildProv); err != nil {
				t.Fatal(err)
			}
			xaiProv := &domain.Provider{
				Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: xaiTestCreds("gen-b", "user-b"),
			}
			if err := st.CreateProvider(t.Context(), xaiProv); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyRoundRobin, Targets: []domain.ComboTarget{
				{ProviderID: buildProv.ID, UpstreamModel: "grok-4.7", Enabled: true},
				{ProviderID: xaiProv.ID, UpstreamModel: "grok-4.7", Enabled: true},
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
			a1 := replayReasoningJSON("rs_a1", "cipher-a1", "sum-a1")
			a2 := replayReasoningJSON("rs_a2", "cipher-a2", "sum-a2")
			b1 := replayReasoningJSON("rs_b1", "cipher-b1", "sum-b1")
			b2 := replayReasoningJSON("rs_b2", "cipher-b2", "sum-b2")
			buildUp := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(a1)}, {body: replaySSE(a2)}}}
			buildSrv := httptest.NewServer(buildUp)
			t.Cleanup(buildSrv.Close)
			b1Body, b2Body, bType := replaySSE(b1), replaySSE(b2), "text/event-stream"
			if !stream {
				b1Body, b2Body, bType = replayUnary(b1), replayUnary(b2), "application/json"
			}
			xaiUp := &replayUpstream{turns: []replayUpstreamTurn{
				{body: b1Body, contentType: bType},
				{body: b2Body, contentType: bType},
			}}
			xaiSrv := httptest.NewServer(xaiUp)
			t.Cleanup(xaiSrv.Close)
			mux := http.NewServeMux()
			px := New(st, nil)
			px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: buildSrv.URL, xaiBase: xaiSrv.URL}}
			px.client = px.streamClient
			px.Mount(mux)
			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)

			status, out := replayPost(t, ts.URL, token, "/v1/responses", replayRequest(stream))
			if status != http.StatusOK {
				t.Fatalf("turn A1 status %d body %s", status, out)
			}
			status, out = replayPost(t, ts.URL, token, "/v1/responses", replayRequest(stream, a1))
			if status != http.StatusOK {
				t.Fatalf("turn B1 status %d body %s", status, out)
			}
			if sent := xaiUp.bodyAt(0); !strings.Contains(sent, `"sum-a1"`) || strings.Contains(sent, "rs_a1") || strings.Contains(sent, "cipher-a1") {
				t.Fatalf("B received unprojected A state: %s", sent)
			}
			status, out = replayPost(t, ts.URL, token, "/v1/responses", replayRequest(stream, a1, b1))
			if status != http.StatusOK {
				t.Fatalf("turn A2 status %d body %s", status, out)
			}
			if sent := buildUp.bodyAt(1); !strings.Contains(sent, `"rs_a1"`) || !strings.Contains(sent, `"cipher-a1"`) ||
				!strings.Contains(sent, `"sum-b1"`) || strings.Contains(sent, "rs_b1") || strings.Contains(sent, "cipher-b1") {
				t.Fatalf("A replay projection wrong: %s", sent)
			}
			status, out = replayPost(t, ts.URL, token, "/v1/responses", replayRequest(stream, a1, b1, a2))
			if status != http.StatusOK {
				t.Fatalf("turn B2 status %d body %s", status, out)
			}
			if sent := xaiUp.bodyAt(1); !strings.Contains(sent, `"rs_b1"`) || !strings.Contains(sent, `"cipher-b1"`) ||
				!strings.Contains(sent, `"sum-a1"`) || !strings.Contains(sent, `"sum-a2"`) ||
				strings.Contains(sent, "rs_a1") || strings.Contains(sent, "cipher-a1") ||
				strings.Contains(sent, "rs_a2") || strings.Contains(sent, "cipher-a2") {
				t.Fatalf("B replay projection wrong: %s", sent)
			}
			if buildUp.count() != 2 || xaiUp.count() != 2 {
				t.Fatalf("upstream counts build=%d xai=%d", buildUp.count(), xaiUp.count())
			}
		})
	}
}

func TestResponsesReplayOpenScopeIsolation(t *testing.T) {
	st := newTestStore(t)
	prov := addXAIChatProvider(t, st, "public", "gen-scope", "user-scope")
	xaiCombo(t, st, domain.ComboTarget{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true})
	openItem := replayReasoningJSON("rs_open", "cipher-open", "summary-open")
	keyItem := replayReasoningJSON("rs_key", "cipher-key", "summary-key")
	up := &replayUpstream{turns: []replayUpstreamTurn{
		{contentType: "application/json", body: replayUnary(openItem)},
		{contentType: "application/json", body: replayUnary(keyItem)},
		{contentType: "application/json", body: replayUnary(`{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}`)},
	}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	px := New(st, nil)
	px.client = &http.Client{Transport: replayRouteTransport{xaiBase: srv.URL}}
	mux := http.NewServeMux()
	px.Mount(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	post := func(token string, want int, items ...string) {
		t.Helper()
		status, out := replayPost(t, ts.URL, token, "/v1/responses", replayRequest(false, items...))
		if status != want {
			t.Fatalf("status %d, want %d: %s", status, want, out)
		}
	}
	check := func(n int, scope string, retained bool) {
		t.Helper()
		sent := up.bodyAt(n)
		if !strings.Contains(sent, `"summary-`+scope+`"`) ||
			strings.Contains(sent, `"rs_`+scope+`"`) != retained ||
			strings.Contains(sent, `"cipher-`+scope+`"`) != retained {
			t.Fatalf("attempt %d: incorrect %s projection (retain=%t): %s", n, scope, retained, sent)
		}
	}

	const unverifiedBearer = "unverified-client-token"
	post(unverifiedBearer, http.StatusOK)
	keyA, err := st.NewAccessKey(t.Context(), "key-a")
	if err != nil {
		t.Fatal(err)
	}
	post("", http.StatusUnauthorized, openItem)
	post(unverifiedBearer, http.StatusUnauthorized, openItem)
	if hits := up.count(); hits != 1 {
		t.Fatalf("unauthorized requests reached upstream: %d total hits, want 1", hits)
	}
	post(keyA.Token, http.StatusOK, openItem)
	check(1, "open", false)
	post(keyA.Token, http.StatusOK, keyItem)
	check(2, "key", true)

	keyB, err := st.NewAccessKey(t.Context(), "key-b")
	if err != nil {
		t.Fatal(err)
	}
	post(keyB.Token, http.StatusOK, openItem, keyItem)
	check(3, "open", false)
	check(3, "key", false)

	for _, id := range []int64{keyA.ID, keyB.ID} {
		if err := st.DeleteAccessKey(t.Context(), id); err != nil {
			t.Fatal(err)
		}
	}
	post("", http.StatusOK, openItem, keyItem)
	check(4, "open", true)
	check(4, "key", false)
	if hits := up.count(); hits != 5 {
		t.Fatalf("upstream hits = %d, want 5", hits)
	}
}

func TestResponsesReplayForeignToolIDWithoutReasoning(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	body := `{"model":"m","store":false,"input":[` +
		`{"type":"function_call","id":"fc_foreign","call_id":"call_1","name":"read","arguments":"{}"},` +
		`{"type":"function_call_output","call_id":"call_1","output":"ok"}]}`
	out, changed, err := projectResponsesReplayNative([]byte(body), attempt)
	if err != nil || !changed {
		t.Fatalf("foreign tool id changed=%v err=%v", changed, err)
	}
	text := string(out)
	for _, want := range []string{`"call_id":"call_1"`, `"name":"read"`, `"arguments":"{}"`, `"output":"ok"`} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %s: %s", want, text)
		}
	}
	if strings.Contains(text, "fc_foreign") {
		t.Fatalf("foreign tool id survived: %s", text)
	}
	reg.record(reg.digestItem("scope", 1, "function_call", "fc_owned", nil), bind)
	owned := `{"model":"m","store":false,"input":[{"type":"function_call","id":"fc_owned","call_id":"call_1","name":"read","arguments":"{}"}]}`
	out, changed, err = projectResponsesReplayNative([]byte(owned), attempt)
	if err != nil || changed || string(out) != owned {
		t.Fatalf("proved tool id changed: changed=%v err=%v %s", changed, err, out)
	}
}

func TestResponsesReplayNativeTerminalIndexContradiction(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	item := replayReasoningJSON("rs_move", "cipher-move", "sum")
	attempt.observeNativeSSE(sseEvent("response.output_item.done", `{"output_index":0,"item":`+item+`}`))
	attempt.observeNativeSSE(sseEvent("response.completed", `{"response":{"status":"completed","output":[`+item+`]}}`))
	attempt.commit()
	if attempt.matchesReasoning("rs_move", strPtr("cipher-move")) || reg.size() != 0 {
		t.Fatal("terminal index contradiction enrolled")
	}
}

func sseEvent(typ, fields string) sse.Event {
	return sse.Event{Data: []byte(`{"type":"` + typ + `",` + strings.TrimPrefix(fields, "{") + `}`)}
}

func TestResponsesReplayExactStoreAndCaseAliases(t *testing.T) {
	cases := []struct {
		body   string
		unsafe bool
		scoped bool
	}{
		{`{"model":"m","store":false,"input":[]}`, false, true},
		{`{"model":"m","store":null,"input":[]}`, false, false},
		{`{"model":"m","store":true,"input":[]}`, false, false},
		{`{"model":"m","store":"false","input":[]}`, false, false},
		{`{"model":"m","store":false,"Input":[{"type":"reasoning","id":"rs","encrypted_content":"c","summary":[]}]}`, true, false},
		{`{"model":"m","store":false,"input":[{"type":"reasoning","ID":"rs","Encrypted_Content":"c","summary":[]}]}`, true, false},
		{`{"model":"m","store":false,"input":[],"input":[]}`, true, false},
	}
	for _, tc := range cases {
		req, unsafe := inspectResponsesReplayRequest([]byte(tc.body), "scope", 1)
		if (unsafe != "") != tc.unsafe || (req != nil) != tc.scoped {
			t.Fatalf("inspect %s => req=%v unsafe=%q", tc.body, req != nil, unsafe)
		}
	}
}

func TestResponsesReplayMissingBindingProjectsAndNeverRecords(t *testing.T) {
	reg := newResponsesReplayRegistry()
	creds := chatCreds("conn", "", "access")
	provider := &domain.Provider{
		ID: 7, Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer, OAuthCreds: creds,
	}
	plan := &responsesReplayPlan{scope: "scope", comboID: 1, registry: reg}
	attemptCtx := withResponsesReplayPlan(t.Context(), plan)
	attempt, scoped, err := New(newTestStore(t), nil).responsesReplayAttemptFor(attemptCtx, provider, "grok-4.7", "grok-4.7")
	if err != nil || !scoped || attempt == nil || attempt.sourceBound {
		t.Fatalf("missing binding scoped=%v attempt=%+v err=%v", scoped, attempt, err)
	}
	item := replayReasoningJSON("rs_x", "cipher-x", "sum-x")
	body := []byte(`{"model":"m","store":false,"input":[` + item + `]}`)
	out, changed, err := projectResponsesReplayNative(body, attempt)
	if err != nil || !changed || strings.Contains(string(out), "rs_x") || strings.Contains(string(out), "cipher-x") || !strings.Contains(string(out), "sum-x") {
		t.Fatalf("missing binding projection changed=%v err=%v %s", changed, err, out)
	}
	attempt.observeNativeUnary([]byte(replayUnary(item)))
	attempt.commit()
	if reg.size() != 0 {
		t.Fatal("unbound attempt recorded a source")
	}
	if err := New(newTestStore(t), nil).guardResponsesReplay(withResponsesReplayAttempt(t.Context(), attempt), provider, grokbuild.BaseURL+grokbuild.ResponsesPath, []byte(`{"model":"grok-4.7","input":[]}`)); err != nil {
		t.Fatalf("degraded fixed-host guard rejected: %v", err)
	}
}

func TestResponsesReplayOpaqueXAITokenWithoutAccountIsDegraded(t *testing.T) {
	creds := xaiTestCreds("gen", "user")
	creds.AccessToken = "opaque-test-token"
	provider := &domain.Provider{
		ID: 8, Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer, OAuthCreds: creds,
	}
	plan := &responsesReplayPlan{scope: "scope", comboID: 1, registry: newResponsesReplayRegistry()}
	attempt, scoped, err := New(newTestStore(t), nil).responsesReplayAttemptFor(withResponsesReplayPlan(t.Context(), plan), provider, "grok-4.7", "grok-4.7")
	if err != nil || !scoped || attempt == nil || attempt.sourceBound {
		t.Fatalf("opaque token account scoped=%v attempt=%+v err=%v", scoped, attempt, err)
	}
	body := []byte(`{"model":"m","store":false,"input":[{"type":"reasoning","id":"rs_y","encrypted_content":"cipher-y","summary":[{"type":"summary_text","text":"sum-y"}]}]}`)
	out, changed, err := projectResponsesReplayNative(body, attempt)
	if err != nil || !changed || strings.Contains(string(out), "rs_y") || strings.Contains(string(out), "cipher-y") {
		t.Fatalf("opaque token projection changed=%v err=%v %s", changed, err, out)
	}
}

func TestResponsesReplayMissingXAIGenerationIsDegraded(t *testing.T) {
	creds := xaiTestCreds("", "user-a")
	provider := &domain.Provider{
		ID: 8, Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer, OAuthCreds: creds,
	}
	plan := &responsesReplayPlan{scope: "scope", comboID: 1, registry: newResponsesReplayRegistry()}
	px := New(newTestStore(t), nil)
	px.oauth = nil
	attempt, scoped, err := px.responsesReplayAttemptFor(withResponsesReplayPlan(t.Context(), plan), provider, "grok-4.7", "grok-4.7")
	if err != nil || !scoped || attempt == nil || attempt.sourceBound {
		t.Fatalf("missing generation scoped=%v attempt=%+v err=%v", scoped, attempt, err)
	}
	body := []byte(`{"model":"m","store":false,"input":[{"type":"reasoning","id":"rs_g","encrypted_content":"cipher-g","summary":[{"type":"summary_text","text":"sum-g"}]}]}`)
	out, changed, err := projectResponsesReplayNative(body, attempt)
	if err != nil || !changed || strings.Contains(string(out), "rs_g") || strings.Contains(string(out), "cipher-g") || !strings.Contains(string(out), "sum-g") {
		t.Fatalf("missing generation projection changed=%v err=%v %s", changed, err, out)
	}
	if err := px.guardResponsesReplay(withResponsesReplayAttempt(t.Context(), attempt), provider, xaigrant.ResponsesURL, []byte(`{"model":"grok-4.7","input":[]}`)); err != nil {
		t.Fatalf("degraded xAI fixed-host guard rejected: %v", err)
	}
}

func TestResponsesReplayTruncatedGrokBuildEOFDoesNotEnroll(t *testing.T) {
	item := replayReasoningJSON("rs_trunc", "cipher-trunc", "sum-trunc")
	truncated := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
		"event: response.output_item.done\n" +
		`data: {"type":"response.output_item.done","output_index":0,"item":` + item + `}` + "\n\n"
	for _, stream := range []bool{true, false} {
		name := "unary"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			st := newTestStore(t)
			prov := &domain.Provider{
				Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
			}
			if err := st.CreateProvider(t.Context(), prov); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			up := &replayUpstream{turns: []replayUpstreamTurn{{body: truncated}, {body: replaySSE(replayReasoningJSON("rs_next", "cipher-next", "sum-next"))}}}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			mux := http.NewServeMux()
			px := New(st, nil)
			px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: srv.URL}}
			px.client = px.streamClient
			px.Mount(mux)
			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)
			status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item))
			if status != http.StatusOK {
				t.Fatalf("truncated status %d body %s", status, out)
			}
			status, out = replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item))
			if status != http.StatusOK {
				t.Fatalf("second status %d body %s", status, out)
			}
			if sent := up.bodyAt(1); strings.Contains(sent, "rs_trunc") || strings.Contains(sent, "cipher-trunc") || !strings.Contains(sent, "sum-trunc") {
				t.Fatalf("truncated stream enrolled source: %s", sent)
			}
		})
	}
}

func TestResponsesReplayObservationBounds(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	for i := 0; i <= responsesReplayMaxObserved; i++ {
		item := fmt.Sprintf(`{"type":"reasoning","id":"rs_%d","encrypted_content":"c_%d","summary":[]}`, i, i)
		attempt.observeNativeSSE(sse.Event{Data: []byte(`{"type":"response.output_item.done","output_index":` + fmt.Sprint(i) + `,"item":` + item + `}`)})
	}
	attempt.mu.Lock()
	done, byID, stage, overflow := len(attempt.nativeDone), len(attempt.nativeByID), len(attempt.stage), attempt.overflow
	attempt.mu.Unlock()
	if !overflow || done > responsesReplayMaxObserved || byID > responsesReplayMaxObserved || stage > responsesReplayMaxObserved {
		t.Fatalf("bounds overflow=%v done=%d byID=%d stage=%d", overflow, done, byID, stage)
	}
	attempt.commit()
	if reg.size() != 0 {
		t.Fatalf("overflow enrolled %d records", reg.size())
	}
}

func TestResponsesReplayUnaryRequiresExplicitCompletion(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	for _, body := range []string{
		`{"output":[{"type":"reasoning","id":"rs_no","encrypted_content":"c"}]}`,
		`{"status":"canceled","output":[{"type":"reasoning","id":"rs_cancel","encrypted_content":"c"}]}`,
		`{"status":"in_progress","output":[{"type":"reasoning","id":"rs_prog","encrypted_content":"c"}]}`,
	} {
		if attempt.observeNativeUnary([]byte(body)) {
			t.Fatalf("non-terminal unary body accepted: %s", body)
		}
	}
	attempt.commit()
	if reg.size() != 0 {
		t.Fatal("non-terminal unary body enrolled")
	}
}

func TestResponsesReplayForeignMessageIDOmitted(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	body := `{"model":"m","store":false,"input":[{"type":"message","id":"msg_foreign","role":"user","content":"hi"}]}`
	out, changed, err := projectResponsesReplayNative([]byte(body), attempt)
	if err != nil || !changed {
		t.Fatalf("foreign message id changed=%v err=%v", changed, err)
	}
	var doc struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	if _, ok := doc.Input[0]["id"]; ok || doc.Input[0]["content"] != "hi" {
		t.Fatalf("foreign message id survived: %s", out)
	}
}

func TestResponsesReplayPrecommitFailoverUsesOriginalHistory(t *testing.T) {
	st := newTestStore(t)
	buildProv := &domain.Provider{
		Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
	}
	if err := st.CreateProvider(t.Context(), buildProv); err != nil {
		t.Fatal(err)
	}
	xaiProv := &domain.Provider{
		Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: xaiTestCreds("gen-b", "user-b"),
	}
	if err := st.CreateProvider(t.Context(), xaiProv); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: buildProv.ID, UpstreamModel: "grok-4.7", Enabled: true},
		{ProviderID: xaiProv.ID, UpstreamModel: "grok-4.7", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	a1 := replayReasoningJSON("rs_a1", "cipher-a1", "sum-a1")
	b1 := replayReasoningJSON("rs_b1", "cipher-b1", "sum-b1")
	buildUp := &replayUpstream{turns: []replayUpstreamTurn{
		{body: replaySSE(a1)},
		{status: http.StatusInternalServerError},
		{status: http.StatusInternalServerError},
	}}
	buildSrv := httptest.NewServer(buildUp)
	t.Cleanup(buildSrv.Close)
	xaiUp := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(b1)}, {body: replaySSE(b1)}}}
	xaiSrv := httptest.NewServer(xaiUp)
	t.Cleanup(xaiSrv.Close)
	mux := http.NewServeMux()
	px := New(st, nil)
	px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: buildSrv.URL, xaiBase: xaiSrv.URL}}
	px.client = px.streamClient
	px.Mount(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)

	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true)); status != http.StatusOK {
		t.Fatalf("A1 status %d body %s", status, out)
	}
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true, a1)); status != http.StatusOK {
		t.Fatalf("B1 status %d body %s", status, out)
	}
	if sent := xaiUp.bodyAt(0); strings.Contains(sent, "rs_a1") || strings.Contains(sent, "cipher-a1") || !strings.Contains(sent, "sum-a1") {
		t.Fatalf("B1 received unsafe A projection: %s", sent)
	}
	px.clearBackoff(buildProv.ID)
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true, a1, b1)); status != http.StatusOK {
		t.Fatalf("B2 status %d body %s", status, out)
	}
	if sent := xaiUp.bodyAt(1); !strings.Contains(sent, "rs_b1") || !strings.Contains(sent, "cipher-b1") ||
		strings.Contains(sent, "rs_a1") || strings.Contains(sent, "cipher-a1") || !strings.Contains(sent, "sum-a1") {
		t.Fatalf("failover did not start from original history: %s", sent)
	}
}

func TestResponsesReplayRedirectIsNotFollowed(t *testing.T) {
	st := newTestStore(t)
	prov := &domain.Provider{
		Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
	}
	if err := st.CreateProvider(t.Context(), prov); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	foreign := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(replayReasoningJSON("rs_foreign", "cipher-foreign", "sum-foreign"))}}}
	foreignSrv := httptest.NewServer(foreign)
	t.Cleanup(foreignSrv.Close)
	origin := &replayUpstream{turns: []replayUpstreamTurn{{redirect: foreignSrv.URL + "/v1/responses"}}}
	originSrv := httptest.NewServer(origin)
	t.Cleanup(originSrv.Close)
	mux := http.NewServeMux()
	px := New(st, nil)
	px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: originSrv.URL}}
	px.client = px.streamClient
	px.Mount(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true))
	if status < 400 {
		t.Fatalf("redirect status %d body %s", status, out)
	}
	if foreign.count() != 0 {
		t.Fatal("tracked redirect was followed")
	}
	if px.responsesReplay.size() != 0 {
		t.Fatal("redirected response enrolled a source")
	}
}

type replayTerminalFailWriter struct {
	header http.Header
	code   int
	err    error
	failOn string
	writes int
}

func (w *replayTerminalFailWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}

func (w *replayTerminalFailWriter) WriteHeader(code int) { w.code = code }

func (w *replayTerminalFailWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.failOn == "" || strings.Contains(string(p), w.failOn) {
		return 0, w.err
	}
	return len(p), nil
}

func (w *replayTerminalFailWriter) Flush() {}

func TestResponsesReplayDeliveryFailureDoesNotEnroll(t *testing.T) {
	for _, backend := range []string{"build", "xai"} {
		t.Run(backend, func(t *testing.T) {
			st := newTestStore(t)
			prov := &domain.Provider{
				Name: backend, BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
			}
			if backend == "xai" {
				prov.BaseURL = xaigrant.APIBase
				prov.Protocol = domain.ProtocolOpenAIResponses
				prov.OAuthCreds = xaiTestCreds("gen-a", "user-a")
			}
			if err := st.CreateProvider(t.Context(), prov); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			item := replayReasoningJSON("rs_"+backend, "cipher-"+backend, "sum-"+backend)
			up := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(item)}}}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			mux := http.NewServeMux()
			px := New(st, nil)
			rt := http.RoundTripper(replayRouteTransport{buildBase: srv.URL, xaiBase: srv.URL})
			px.streamClient = &http.Client{Transport: rt}
			px.client = px.streamClient
			px.Mount(mux)
			req := httptest.NewRequest(http.MethodPost, "http://proxy/v1/responses", strings.NewReader(replayRequest(true)))
			req.Header.Set("Authorization", "Bearer "+key.Token)
			req.Header.Set("Content-Type", "application/json")
			w := &replayTerminalFailWriter{err: context.Canceled, failOn: `"type":"response.completed"`}
			mux.ServeHTTP(w, req)
			if px.responsesReplay.size() != 0 {
				t.Fatalf("%s terminal write failure enrolled a source", backend)
			}
		})
	}
}

func TestResponsesReplayAuthRetryKeepsVerifiedIdentity(t *testing.T) {
	st := newTestStore(t)
	prov := &domain.Provider{
		Name: "xai", BaseURL: xaigrant.APIBase, Protocol: domain.ProtocolOpenAIResponses,
		AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
		OAuthCreds: xaiTestCreds("gen-a", "user-a"),
	}
	if err := st.CreateProvider(t.Context(), prov); err != nil {
		t.Fatal(err)
	}
	if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
		{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
	}}); err != nil {
		t.Fatal(err)
	}
	key, err := st.NewAccessKey(t.Context(), "k")
	if err != nil {
		t.Fatal(err)
	}
	b1 := replayReasoningJSON("rs_b1", "cipher-b1", "sum-b1")
	up := &replayUpstream{turns: []replayUpstreamTurn{
		{body: replaySSE(b1)},
		{status: http.StatusUnauthorized},
		{body: replaySSE(replayReasoningJSON("rs_b2", "cipher-b2", "sum-b2"))},
	}}
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	mux := http.NewServeMux()
	px := New(st, nil)
	px.streamClient = &http.Client{Transport: xaiRouteTransport{base: srv.URL}}
	px.client = px.streamClient
	px.Mount(mux)
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true)); status != http.StatusOK {
		t.Fatalf("first status %d body %s", status, out)
	}
	originalTransport := http.DefaultTransport
	http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "auth.x.ai" {
			return originalTransport.RoundTrip(r)
		}
		raw, _ := json.Marshal(map[string]any{
			"access_token": xaiJWTAccess("user-a"), "refresh_token": "refresh-rotated", "expires_in": 600,
		})
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(string(raw))), Header: make(http.Header)}, nil
	})
	t.Cleanup(func() { http.DefaultTransport = originalTransport })
	status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(true, b1))
	if status != http.StatusOK {
		t.Fatalf("retry status %d body %s", status, out)
	}
	if sent := up.bodyAt(2); !strings.Contains(sent, "rs_b1") || !strings.Contains(sent, "cipher-b1") {
		t.Fatalf("auth retry lost verified identity: %s", sent)
	}
}

func TestResponsesReplayTranslatedTerminalOnlyEnrolls(t *testing.T) {
	item := replayReasoningJSON("rs_terminal", "cipher-terminal", "sum-terminal")
	terminalOnly := "event: response.created\n" +
		`data: {"type":"response.created","response":{"id":"resp_up","status":"in_progress"}}` + "\n\n" +
		"event: response.completed\n" +
		`data: {"type":"response.completed","response":{"id":"resp_up","status":"completed","output":[` + item + `]}}` + "\n\n"
	for _, stream := range []bool{true, false} {
		name := "unary"
		if stream {
			name = "stream"
		}
		t.Run(name, func(t *testing.T) {
			st := newTestStore(t)
			prov := &domain.Provider{
				Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
				AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
				OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
			}
			if err := st.CreateProvider(t.Context(), prov); err != nil {
				t.Fatal(err)
			}
			if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
				{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
			}}); err != nil {
				t.Fatal(err)
			}
			key, err := st.NewAccessKey(t.Context(), "k")
			if err != nil {
				t.Fatal(err)
			}
			up := &replayUpstream{turns: []replayUpstreamTurn{{body: terminalOnly}, {body: replaySSE(replayReasoningJSON("rs_next", "cipher-next", "sum-next"))}}}
			srv := httptest.NewServer(up)
			t.Cleanup(srv.Close)
			mux := http.NewServeMux()
			px := New(st, nil)
			px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: srv.URL}}
			px.client = px.streamClient
			px.Mount(mux)
			ts := httptest.NewServer(mux)
			t.Cleanup(ts.Close)
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream)); status != http.StatusOK {
				t.Fatalf("first status %d body %s", status, out)
			}
			if status, out := replayPost(t, ts.URL, key.Token, "/v1/responses", replayRequest(stream, item)); status != http.StatusOK {
				t.Fatalf("second status %d body %s", status, out)
			}
			if sent := up.bodyAt(1); !strings.Contains(sent, "rs_terminal") || !strings.Contains(sent, "cipher-terminal") {
				t.Fatalf("terminal-only identity did not enroll: %s", sent)
			}
		})
	}
}

func TestResponsesReplayCanceledNativeTerminalDoesNotEnroll(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	item := replayReasoningJSON("rs_cancel", "cipher-cancel", "sum")
	if attempt.observeNativeSSE(sse.Event{Data: []byte(`{"type":"response.completed","response":{"status":"canceled","output":[` + item + `]}}`)}) {
		t.Fatal("canceled terminal was treated as authoritative")
	}
	attempt.commit()
	if reg.size() != 0 {
		t.Fatal("canceled terminal enrolled")
	}
}

func TestResponsesReplayStageBudgetDeclinesEnrollment(t *testing.T) {
	reg := newResponsesReplayRegistry()
	bind := replayTestBinding("scope", 1, 7, "gen", "user", "grok-build")
	attempt := replayAttemptForTest(reg, "scope", 1, bind)
	for i := 0; i <= responsesReplayMaxObserved; i++ {
		attempt.stageItem(fmt.Sprintf("fc_%d", i), "function_call", nil)
	}
	attempt.mu.Lock()
	stage, overflow := len(attempt.stage), attempt.overflow
	attempt.mu.Unlock()
	if !overflow || stage > responsesReplayMaxObserved {
		t.Fatalf("stage overflow=%v size=%d", overflow, stage)
	}
	attempt.commit()
	if reg.size() != 0 {
		t.Fatalf("stage overflow enrolled %d records", reg.size())
	}
}

func TestResponsesReplayCaseAliasIsRejectedButNullStoreKeepsOldPolicy(t *testing.T) {
	setup := func(t *testing.T) (*httptest.Server, string, *replayUpstream, *Proxy) {
		t.Helper()
		st := newTestStore(t)
		prov := &domain.Provider{
			Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
			AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
			OAuthCreds: chatCreds("conn-a", "user-a", "access-a"),
		}
		if err := st.CreateProvider(t.Context(), prov); err != nil {
			t.Fatal(err)
		}
		if err := st.CreateCombo(t.Context(), &domain.Combo{Name: "combo", Strategy: domain.StrategyFailover, Targets: []domain.ComboTarget{
			{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true},
		}}); err != nil {
			t.Fatal(err)
		}
		key, err := st.NewAccessKey(t.Context(), "k")
		if err != nil {
			t.Fatal(err)
		}
		item := replayReasoningJSON("rs_old", "cipher-old", "sum-old")
		up := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(item)}}}
		srv := httptest.NewServer(up)
		t.Cleanup(srv.Close)
		mux := http.NewServeMux()
		px := New(st, nil)
		px.streamClient = &http.Client{Transport: replayRouteTransport{buildBase: srv.URL}}
		px.client = px.streamClient
		px.Mount(mux)
		ts := httptest.NewServer(mux)
		t.Cleanup(ts.Close)
		return ts, key.Token, up, px
	}
	t.Run("case alias", func(t *testing.T) {
		ts, token, up, _ := setup(t)
		body := `{"model":"combo","store":false,"input":[{"type":"reasoning","ID":"rs_alias","Encrypted_Content":"cipher-alias","summary":[{"type":"summary_text","text":"s"}]}]}`
		status, out := replayPost(t, ts.URL, token, "/v1/responses", body)
		if status != http.StatusBadRequest || up.count() != 0 {
			t.Fatalf("case alias status %d hits %d body %s", status, up.count(), out)
		}
	})
	t.Run("null store", func(t *testing.T) {
		ts, token, up, _ := setup(t)
		body := `{"model":"combo","store":null,"input":[{"type":"reasoning","id":"rs_old","encrypted_content":"cipher-old","summary":[{"type":"summary_text","text":"sum-old"}]}]}`
		status, out := replayPost(t, ts.URL, token, "/v1/responses", body)
		if status != http.StatusOK || up.count() != 1 {
			t.Fatalf("null store status %d hits %d body %s", status, up.count(), out)
		}
		if sent := up.bodyAt(0); !strings.Contains(sent, "rs_old") || !strings.Contains(sent, "cipher-old") {
			t.Fatalf("null store changed old policy: %s", sent)
		}
	})
}

func replayCompletionTestProxy(t *testing.T, build bool, up *replayUpstream) (*Proxy, http.Handler, string) {
	t.Helper()
	st := newTestStore(t)
	prov := addXAIChatProvider(t, st, "public", "gen-review", "user-review")
	if build {
		prov = &domain.Provider{
			Name: "build", BaseURL: grokbuild.BaseURL, Protocol: domain.ProtocolGrokBuild,
			AuthMethod: domain.AuthOAuth, AuthScheme: domain.AuthBearer,
			OAuthCreds: chatCreds("build-review", "user-review", "test-bearer"),
		}
		if err := st.CreateProvider(t.Context(), prov); err != nil {
			t.Fatal(err)
		}
	}
	xaiCombo(t, st, domain.ComboTarget{ProviderID: prov.ID, UpstreamModel: "grok-4.7", Enabled: true})
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	px := New(st, nil)
	px.client = &http.Client{Transport: replayRouteTransport{buildBase: srv.URL, xaiBase: srv.URL}}
	px.streamClient = px.client
	mux := http.NewServeMux()
	px.Mount(mux)
	return px, mux, xaiAccessKey(t, st)
}

func replayCompletionTestRequest(ctx context.Context, token, body string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/v1/responses", strings.NewReader(body)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", "application/json")
	return r
}

type replayCancelOnWrite struct {
	http.ResponseWriter
	cancel context.CancelFunc
	marker string
}

func (w replayCancelOnWrite) Flush() { w.ResponseWriter.(http.Flusher).Flush() }

func (w replayCancelOnWrite) Write(p []byte) (int, error) {
	n, err := w.ResponseWriter.Write(p)
	if strings.Contains(string(p), w.marker) {
		w.cancel()
	}
	return n, err
}

func TestResponsesReplayCancellationDuringSuccessfulWrite(t *testing.T) {
	for _, build := range []bool{false, true} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("build=%t/stream=%t", build, stream), func(t *testing.T) {
				item := replayReasoningJSON("rs_cancel_review", "mock-cancel-review", "readable")
				turn := replayUpstreamTurn{contentType: "application/json", body: replayUnary(item)}
				if stream || build {
					turn = replayUpstreamTurn{body: replaySSE(item)}
				}
				marker := `"status":"completed"`
				if stream {
					marker = `"type":"response.completed"`
				}
				up := &replayUpstream{turns: []replayUpstreamTurn{turn}}
				px, h, key := replayCompletionTestProxy(t, build, up)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				w := replayCancelOnWrite{httptest.NewRecorder(), cancel, marker}
				h.ServeHTTP(w, replayCompletionTestRequest(ctx, key, replayRequest(stream)))
				if ctx.Err() == nil || up.count() != 1 {
					t.Fatal("test did not reach the canceled terminal delivery")
				}
				if got := px.responsesReplay.size(); got != 0 {
					t.Fatalf("canceled delivery enrolled %d records", got)
				}
			})
		}
	}
}

func TestResponsesReplayPublicCompletionRequiresCleanEnd(t *testing.T) {
	item := replayReasoningJSON("rs_finish", "mock-finish", "readable")
	other := replayReasoningJSON("rs_finish", "mock-conflict", "readable")
	follow := func(typ, body string) string { return "event: " + typ + "\ndata: " + body + "\n\n" }
	for _, tc := range []struct {
		name string
		tail string
		want int
	}{
		{name: "clean EOF", want: 1},
		{name: "clean DONE", tail: "data: [DONE]\n\n", want: 1},
		{name: "late failure", tail: follow("response.failed", `{"type":"response.failed","response":{"status":"failed"}}`)},
		{name: "late canceled terminal", tail: follow("response.completed", `{"type":"response.completed","response":{"status":"canceled"}}`)},
		{name: "contradictory terminal", tail: follow("response.completed", `{"type":"response.completed","response":`+replayUnary(other)+`}`)},
		{name: "contradictory indexless done", tail: follow("response.output_item.done", `{"type":"response.output_item.done","item":`+other+`}`)},
		{name: "identical indexless done", tail: follow("response.output_item.done", `{"type":"response.output_item.done","item":`+item+`}`), want: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := &replayUpstream{turns: []replayUpstreamTurn{{body: replaySSE(item) + tc.tail}}}
			px, h, key := replayCompletionTestProxy(t, false, up)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, replayCompletionTestRequest(t.Context(), key, replayRequest(true)))
			if w.Code != http.StatusOK || up.count() != 1 || !strings.Contains(w.Body.String(), "response.completed") {
				t.Fatalf("recorded status=%d hits=%d", w.Code, up.count())
			}
			if got := px.responsesReplay.size(); got != tc.want {
				t.Fatalf("enrolled %d records, want %d", got, tc.want)
			}
		})
	}
}

func TestResponsesReplayStringInputAndCipherOnlyIdentity(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			item := `{"type":"reasoning","encrypted_content":"mock-cipher-only","summary":[{"type":"summary_text","text":"readable"}]}`
			turn := replayUpstreamTurn{contentType: "application/json", body: replayUnary(item)}
			if stream {
				turn = replayUpstreamTurn{body: replaySSE(item)}
			}
			up := &replayUpstream{turns: []replayUpstreamTurn{turn}}
			px, h, key := replayCompletionTestProxy(t, false, up)
			send := func(body string) {
				t.Helper()
				w := httptest.NewRecorder()
				h.ServeHTTP(w, replayCompletionTestRequest(t.Context(), key, body))
				if w.Code != http.StatusOK {
					t.Fatalf("status %d, body %s", w.Code, w.Body.String())
				}
			}
			send(fmt.Sprintf(`{"model":"combo","stream":%t,"store":false,"input":"first prompt"}`, stream))
			if px.responsesReplay.size() != 1 || !strings.Contains(up.bodyAt(0), `"input":"first prompt"`) {
				t.Fatal("string input was changed or did not enroll its result")
			}
			send(replayRequest(stream, item))
			if !strings.Contains(up.bodyAt(1), item) {
				t.Fatalf("verified item changed in replay: %s", up.bodyAt(1))
			}
			send(replayRequest(stream, strings.Replace(item, "mock-cipher-only", "mock-foreign", 1)))
			if body := up.bodyAt(2); strings.Contains(body, "mock-foreign") || !strings.Contains(body, "readable") {
				t.Fatalf("unknown cipher did not fall back to its readable summary: %s", body)
			}
		})
	}
}
