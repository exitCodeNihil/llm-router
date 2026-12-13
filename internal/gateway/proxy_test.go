package gateway

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
	"github.com/exitcodenihil/llm-router/internal/usage"
)

type captureWriter struct {
	mu     sync.Mutex
	events []usage.Event
}

func (c *captureWriter) Write(e usage.Event) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.events = append(c.events, e)
}

func newTestServer(t *testing.T, deployments map[string][]*snapshot.Deployment) (*Server, *captureWriter, string) {
	t.Helper()
	secret := "llmr_testkey"
	in, out := 2.0, 10.0
	snap := &snapshot.Snapshot{
		KeysByHash: map[[32]byte]*snapshot.Key{
			sha256.Sum256([]byte(secret)): {ID: "key1", UserID: "u1"},
		},
		UsersByID:          map[string]*snapshot.User{"u1": {ID: "u1"}},
		TeamsByID:          map[string]*snapshot.Team{},
		DeploymentsByModel: deployments,
		Prices:             map[string]snapshot.Price{},
	}
	_ = in
	_ = out
	h := &snapshot.Holder{}
	h.Set(snap)
	cw := &captureWriter{}
	return &Server{Snapshots: h, Usage: cw}, cw, secret
}

func stubDeployment(baseURL, model, upstream string, priority int) *snapshot.Deployment {
	in, out := 2.0, 10.0 // $/1M custom pricing, vLLM-style
	return &snapshot.Deployment{
		ID:           "dep-" + upstream,
		Provider:     &snapshot.Provider{ID: "prov1", Name: "stub", Type: "openai_compatible", BaseURL: baseURL, AuthMode: "none"},
		ModelName:    model,
		UpstreamName: upstream,
		Priority:     priority,
		InputPer1M:   &in,
		OutputPer1M:  &out,
	}
}

func doReq(t *testing.T, g *Server, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	g.Register(mux)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestNonStreamingUsageAndCost(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got map[string]any
		json.NewDecoder(r.Body).Decode(&got)
		if got["model"] != "upstream-name" {
			t.Errorf("model not rewritten, got %v", got["model"])
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"id":"x","usage":{"prompt_tokens":1000,"completion_tokens":500}}`))
	}))
	defer upstream.Close()

	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"my-model": {stubDeployment(upstream.URL, "my-model", "upstream-name", 0)},
	})
	rec := doReq(t, g, key, `{"model":"my-model","messages":[]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d, body %s", rec.Code, rec.Body.String())
	}
	if len(cw.events) != 1 {
		t.Fatalf("events = %d", len(cw.events))
	}
	e := cw.events[0]
	if e.PromptTokens != 1000 || e.CompletionTokens != 500 {
		t.Errorf("tokens = %d/%d", e.PromptTokens, e.CompletionTokens)
	}
	// 1000*2/1e6 + 500*10/1e6 = 0.002 + 0.005
	if want := 0.007; e.CostUSD < want-1e-9 || e.CostUSD > want+1e-9 {
		t.Errorf("cost = %v, want %v", e.CostUSD, want)
	}
	if e.UserID != "u1" || e.APIKeyID != "key1" {
		t.Errorf("identity not stamped: %+v", e)
	}
	if e.ClientIP != "" {
		t.Errorf("client address %q recorded with the setting off", e.ClientIP)
	}

	// On, the address is the client's, or what a trusted proxy forwarded for.
	g.RecordClientIP = true
	g.TrustedProxies = []netip.Prefix{netip.MustParsePrefix("192.0.2.0/24")} // httptest's RemoteAddr
	mux := http.NewServeMux()
	g.Register(mux)
	for _, c := range []struct{ xff, want string }{{"", "192.0.2.1"}, {"198.51.100.9", "198.51.100.9"}} {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"my-model","messages":[]}`))
		req.Header.Set("Authorization", "Bearer "+key)
		if c.xff != "" {
			req.Header.Set("X-Forwarded-For", c.xff)
		}
		mux.ServeHTTP(httptest.NewRecorder(), req)
		if got := cw.events[len(cw.events)-1].ClientIP; got != c.want {
			t.Errorf("X-Forwarded-For %q: client address %q, want %q", c.xff, got, c.want)
		}
	}
}

func TestStreamingInjectsAndStripsUsage(t *testing.T) {
	sse := "data: {\"id\":\"c1\",\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"id\":\"c1\",\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":5}}\n\n" +
		"data: [DONE]\n\n"
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var got struct {
			StreamOptions struct {
				IncludeUsage bool `json:"include_usage"`
			} `json:"stream_options"`
		}
		json.NewDecoder(r.Body).Decode(&got)
		if !got.StreamOptions.IncludeUsage {
			t.Error("include_usage was not injected upstream")
		}
		w.Header().Set("Content-Type", "text/event-stream")
		w.Write([]byte(sse))
	}))
	defer upstream.Close()

	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"m": {stubDeployment(upstream.URL, "m", "up", 0)},
	})
	rec := doReq(t, g, key, `{"model":"m","stream":true,"messages":[]}`)
	if rec.Code != 200 {
		t.Fatalf("status = %d", rec.Code)
	}
	out := rec.Body.String()
	if strings.Contains(out, `"usage"`) {
		t.Errorf("injected usage chunk leaked to client:\n%s", out)
	}
	if !strings.Contains(out, "data: [DONE]") || !strings.Contains(out, `"content":"hi"`) {
		t.Errorf("stream content mangled:\n%s", out)
	}
	if len(cw.events) != 1 || cw.events[0].PromptTokens != 10 || cw.events[0].CompletionTokens != 5 {
		t.Fatalf("usage not captured: %+v", cw.events)
	}
}

func TestFailover(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer good.Close()

	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"m": {stubDeployment(bad.URL, "m", "primary", 0), stubDeployment(good.URL, "m", "backup", 1)},
	})
	rec := doReq(t, g, key, `{"model":"m","messages":[]}`)
	if rec.Code != 200 {
		t.Fatalf("failover did not happen, status = %d", rec.Code)
	}
	if len(cw.events) != 1 || cw.events[0].DeploymentID != "dep-backup" {
		t.Fatalf("expected backup deployment in event, got %+v", cw.events)
	}
}

// With pass-through the credential is the caller's: a 401 or 403 is theirs to
// see, and their 429 moves on without cooling the backend for others.
func TestRetryable(t *testing.T) {
	type rc struct{ retry, cool bool }
	for _, c := range []struct {
		status           int
		own, passthrough rc
	}{
		{500, rc{true, true}, rc{true, true}}, {503, rc{true, true}, rc{true, true}},
		{404, rc{true, true}, rc{true, true}}, {429, rc{true, true}, rc{true, false}},
		{401, rc{true, true}, rc{false, false}}, {403, rc{true, true}, rc{false, false}},
		{400, rc{}, rc{}}, {422, rc{}, rc{}}, {200, rc{}, rc{}},
	} {
		if r, cool := retryable(c.status, false); (rc{r, cool}) != c.own {
			t.Errorf("%d: retry %t cool %t", c.status, r, cool)
		}
		if r, cool := retryable(c.status, true); (rc{r, cool}) != c.passthrough {
			t.Errorf("%d with pass-through: retry %t cool %t", c.status, r, cool)
		}
	}
}

// A backend with a wrong credential or model name (401, 403, 404) is passed
// over like a failing one and cooled down; a 400 is the client's to see, and
// so is the refusal of a model's only backend.
func TestFailoverOnBackendRefusal(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Write([]byte(`{"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
	}))
	defer good.Close()
	for _, c := range []struct{ status, want int }{{401, 200}, {403, 200}, {404, 200}, {400, 400}, {422, 422}} {
		name := fmt.Sprintf("m-%d", c.status)
		bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(c.status)
		}))
		first := stubDeployment(bad.URL, name, name+"-primary", 0)
		alone := stubDeployment(bad.URL, name+"-alone", name+"-alone", 0)
		g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{
			name:            {first, stubDeployment(good.URL, name, name+"-backup", 1)},
			name + "-alone": {alone},
		})
		rec := doReq(t, g, key, `{"model":"`+name+`","messages":[]}`)
		if rec.Code != c.want {
			t.Errorf("%s: status %d, want %d", name, rec.Code, c.want)
		}
		if moved := c.want == 200; moved != (cw.events[0].DeploymentID == "dep-"+name+"-backup") {
			t.Errorf("%s: served by %s", name, cw.events[0].DeploymentID)
		}
		if cooled := c.want == 200; cooled != upstreamHealth.cooling(first.ID, time.Now()) {
			t.Errorf("%s: cooling = %t, want %t", name, !cooled, cooled)
		}
		if rec := doReq(t, g, key, `{"model":"`+name+`-alone","messages":[]}`); rec.Code != c.status {
			t.Errorf("%s alone: status %d, want the backend's %d", name, rec.Code, c.status)
		}
		bad.Close()
	}
}

// Claude Code's shape: authenticate on X-Llmr-Key, forward the caller's own
// Authorization and anthropic-beta upstream, and never price the traffic.
func TestOAuthPassthrough(t *testing.T) {
	var gotAuth, gotBeta string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth, gotBeta = r.Header.Get("Authorization"), r.Header.Get("anthropic-beta")
		w.Write([]byte(`{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":3,"output_tokens":4,` +
			`"cache_read_input_tokens":7,"cache_creation_input_tokens":11}}`))
	}))
	defer upstream.Close()

	d := stubDeployment(upstream.URL, "claude-sonnet-5", "claude-sonnet-5", 0)
	d.Provider.AuthMode = "oauth_passthrough"
	d.APIFlavor = "anthropic"
	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{"claude-sonnet-5": {d}})
	mux := http.NewServeMux()
	g.Register(mux)

	raw := func(headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest("POST", "/v1/messages",
			strings.NewReader(`{"model":"claude-sonnet-5","max_tokens":10,"messages":[{"role":"user","content":"hi"}]}`))
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec
	}
	send := func(headers map[string]string) *httptest.ResponseRecorder {
		t.Helper()
		rec := raw(headers)
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		return rec
	}

	send(map[string]string{
		"X-Llmr-Key":     key,
		"Authorization":  "Bearer sk-ant-oat01-subscription",
		"anthropic-beta": "oauth-2025-04-20,claude-code-20250219",
	})
	if gotAuth != "Bearer sk-ant-oat01-subscription" {
		t.Errorf("caller credential not forwarded upstream: %q", gotAuth)
	}
	if gotBeta != "oauth-2025-04-20,claude-code-20250219" {
		t.Errorf("anthropic-beta not forwarded upstream: %q", gotBeta)
	}
	// stubDeployment carries custom pricing, which pass-through must override.
	if len(cw.events) != 1 || !cw.events[0].Unpriced || cw.events[0].CostUSD != 0 {
		t.Errorf("subscription traffic should be unpriced: %+v", cw.events)
	}
	// both cache buckets are prompt tokens; only reads count as cached
	if e := cw.events[0]; e.PromptTokens != 21 || e.CachedTokens != 7 || e.CompletionTokens != 4 {
		t.Errorf("token counts = %d prompt / %d cached / %d completion, want 21/7/4",
			e.PromptTokens, e.CachedTokens, e.CompletionTokens)
	}

	// With the gateway key in Authorization there is no caller credential to
	// forward. That must be refused outright rather than calling the upstream
	// unauthenticated (whose own "x-api-key header is required" explains nothing),
	// and the gateway key must not travel upstream either way.
	gotAuth = ""
	rec := raw(map[string]string{"Authorization": "Bearer " + key})
	if rec.Code != 400 {
		t.Errorf("want 400 when no caller credential is present, got %d: %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), "X-Llmr-Key") {
		t.Errorf("error should say how to fix it, got %s", rec.Body.String())
	}
	if gotAuth != "" {
		t.Errorf("gateway key leaked upstream: %q", gotAuth)
	}
	// The refusal is recorded, so an operator sees who tried to use the
	// subscription without one: on both surfaces.
	if rec := doReq(t, g, key, `{"model":"claude-sonnet-5","messages":[]}`); rec.Code != 400 {
		t.Errorf("/v1/chat/completions: want 400, got %d", rec.Code)
	}
	if n := len(cw.events); n != 3 {
		t.Fatalf("want 3 usage rows (1 served, 2 refused), got %d", n)
	}
	for _, e := range cw.events[1:] {
		if e.StatusCode != 400 || e.ErrorCode != "missing_credential" || e.ModelName != "claude-sonnet-5" {
			t.Errorf("refusal row = %d %q %q, want 400 missing_credential claude-sonnet-5",
				e.StatusCode, e.ErrorCode, e.ModelName)
		}
	}
}

// A provider that can't be reached at all, such as a refused workload identity
// exchange, still leaves a usage row on both surfaces.
func TestUnreachableProviderIsRecorded(t *testing.T) {
	d := &snapshot.Deployment{ID: "dep-wif", ModelName: "wif", UpstreamName: "claude-x", APIFlavor: "anthropic",
		Provider: &snapshot.Provider{ID: "prov-wif", Name: "wif", Type: "anthropic", BaseURL: "http://127.0.0.1:9",
			AuthMode: "anthropic_wif", WIF: snapshot.AnthropicWIF{FederationRuleID: "fdrl_1", OrganizationID: "o",
				ServiceAccountID: "svac_1", IdentityTokenFile: filepath.Join(t.TempDir(), "missing")}}}
	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{"wif": {d}})
	if rec := doReq(t, g, key, `{"model":"wif","messages":[{"role":"user","content":"hi"}]}`); rec.Code != 500 {
		t.Fatalf("/v1/chat/completions: status %d: %s", rec.Code, rec.Body.String())
	}
	if rec := doAnthReq(t, g, key, `{"model":"wif","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`); rec.Code != 500 {
		t.Fatalf("/v1/messages: status %d: %s", rec.Code, rec.Body.String())
	}
	if len(cw.events) != 2 {
		t.Fatalf("want 2 usage rows, got %d", len(cw.events))
	}
	for _, e := range cw.events {
		if e.StatusCode != 500 || e.ErrorCode != "internal_error" || e.ModelName != "wif" {
			t.Errorf("row = %d %q %q, want 500 internal_error wif", e.StatusCode, e.ErrorCode, e.ModelName)
		}
	}
}

func TestAuthAndModelACL(t *testing.T) {
	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{})
	if rec := doReq(t, g, "llmr_wrong", `{"model":"m"}`); rec.Code != 401 {
		t.Errorf("bad key: status = %d, want 401", rec.Code)
	}
	if rec := doReq(t, g, key, `{"model":"nope","messages":[]}`); rec.Code != 404 {
		t.Errorf("unknown model: status = %d, want 404", rec.Code)
	}
}

// Streaming is the path Claude Code actually uses, and it once carried its own
// copy of the prompt-token math which drifted from counts(): cache-creation
// tokens were dropped, undercounting a cache-heavy request by ~99%.
func TestAnthropicStreamCountsCacheCreation(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `event: message_start
data: {"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-sonnet-5","content":[],"usage":{"input_tokens":8,"cache_creation_input_tokens":1096,"cache_read_input_tokens":40,"output_tokens":1}}}

event: content_block_delta
data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}

event: message_delta
data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":4}}

event: message_stop
data: {"type":"message_stop"}

`)
	}))
	defer upstream.Close()

	d := stubDeployment(upstream.URL, "claude-sonnet-5", "claude-sonnet-5", 0)
	d.APIFlavor = "anthropic"
	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{"claude-sonnet-5": {d}})
	mux := http.NewServeMux()
	g.Register(mux)

	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(
		`{"model":"claude-sonnet-5","max_tokens":10,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(cw.events) != 1 {
		t.Fatalf("want 1 usage event, got %d", len(cw.events))
	}
	// 8 fresh + 1096 written to cache + 40 read from cache are all prompt tokens
	if e := cw.events[0]; e.PromptTokens != 1144 || e.CachedTokens != 40 || e.CompletionTokens != 4 {
		t.Errorf("streamed counts = %d prompt / %d cached / %d completion, want 1144/40/4",
			e.PromptTokens, e.CachedTokens, e.CompletionTokens)
	}
}

// TTFT is measured from the client's request, not from when the upstream's
// headers arrived. Measuring from the stream function reported ~2ms against an
// 8s request, because the wait before headers — most of the latency — was
// excluded.
func TestTTFTIncludesUpstreamWait(t *testing.T) {
	const upstreamDelay = 120 * time.Millisecond
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(upstreamDelay) // thinking before any byte is sent
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n"+
			"data: {\"usage\":{\"prompt_tokens\":5,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n")
	}))
	defer upstream.Close()

	d := stubDeployment(upstream.URL, "m", "m", 0)
	g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {d}})
	mux := http.NewServeMux()
	g.Register(mux)

	req := httptest.NewRequest("POST", "/v1/chat/completions",
		strings.NewReader(`{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if len(cw.events) != 1 {
		t.Fatalf("want 1 event, got %d", len(cw.events))
	}
	if got := cw.events[0].TTFTMs; got < int(upstreamDelay.Milliseconds()) {
		t.Errorf("ttft = %dms, want >= %dms (the upstream's own wait must count)",
			got, upstreamDelay.Milliseconds())
	}
}

// /v1/models only advertises a pass-through model to a caller that brought
// its own upstream token; a plain gateway key would get a 400 from it.
func TestModelsHidesPassthroughWithoutCallerCredential(t *testing.T) {
	sub := stubDeployment("http://x", "claude-sonnet-5", "claude-sonnet-5", 0)
	sub.Provider.AuthMode = "oauth_passthrough"
	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"claude-sonnet-5": {sub},
		"m":               {stubDeployment("http://x", "m", "m", 0)},
	})
	mux := http.NewServeMux()
	g.Register(mux)
	list := func(headers map[string]string) string {
		t.Helper()
		req := httptest.NewRequest("GET", "/v1/models", nil)
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		if rec.Code != 200 {
			t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
		}
		return rec.Body.String()
	}
	if got := list(map[string]string{"Authorization": "Bearer " + key}); strings.Contains(got, "claude-sonnet-5") || !strings.Contains(got, `"m"`) {
		t.Errorf("gateway key in Authorization should see only m, got %s", got)
	}
	if got := list(map[string]string{"X-Llmr-Key": key, "Authorization": "Bearer sk-ant-oat01-x"}); !strings.Contains(got, "claude-sonnet-5") {
		t.Errorf("caller with its own token should see the pass-through model, got %s", got)
	}
}

func doPath(t *testing.T, g *Server, path, key, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	g.Register(mux)
	req := httptest.NewRequest("POST", path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+key)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

// rateLimitUpstream answers like a real provider of the given flavor, streaming
// when asked, with rate-limit headers next to ones that must stay upstream.
func rateLimitUpstream(t *testing.T, flavor string) *httptest.Server {
	t.Helper()
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Stream bool `json:"stream"`
		}
		json.Unmarshal(raw, &req)
		h := w.Header()
		h.Set("anthropic-ratelimit-requests-remaining", "41")
		h.Set("anthropic-ratelimit-unified-status", "allowed")
		h.Set("x-ratelimit-remaining-tokens", "900")
		h.Add("x-ratelimit-limit", "a")
		h.Add("x-ratelimit-limit", "b")
		h.Set("anthropic-organization-id", "org-secret")
		h.Set("set-cookie", "session=upstream")
		switch {
		case req.Stream && flavor == "anthropic":
			h.Set("Content-Type", "text/event-stream")
			io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"usage\":{\"input_tokens\":1}}}\n\n"+
				"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")
		case req.Stream:
			h.Set("Content-Type", "text/event-stream")
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\ndata: [DONE]\n\n")
		case flavor == "anthropic":
			io.WriteString(w, `{"content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
		default:
			io.WriteString(w, `{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
		}
	}))
	t.Cleanup(s.Close)
	return s
}

// Every way a successful response leaves the gateway. Reads the headers as of
// the first body byte, so a header set too late for a stream fails here.
func TestForwardsRateLimitHeadersOnSuccess(t *testing.T) {
	const messages = `"max_tokens":5,"messages":[{"role":"user","content":"hi"}]`
	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		for _, flavor := range []string{"openai", "anthropic"} {
			for _, stream := range []string{"false", "true"} {
				t.Run(path+"/"+flavor+"/stream="+stream, func(t *testing.T) {
					d := stubDeployment(rateLimitUpstream(t, flavor).URL, "m", "rl-ok", 0)
					if flavor == "anthropic" {
						d.APIFlavor = "anthropic"
					}
					g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {d}})
					rec := doPath(t, g, path, key, `{"model":"m","stream":`+stream+`,`+messages+`}`)
					if rec.Code != 200 {
						t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
					}
					h := rec.Result().Header
					for name, want := range map[string]string{
						"anthropic-ratelimit-requests-remaining": "41",
						"anthropic-ratelimit-unified-status":     "allowed",
						"x-ratelimit-remaining-tokens":           "900",
					} {
						if got := h.Get(name); got != want {
							t.Errorf("%s = %q, want %q", name, got, want)
						}
					}
					if got := h.Values("x-ratelimit-limit"); len(got) != 2 || got[0] != "a" || got[1] != "b" {
						t.Errorf("repeated header = %q, want both values", got)
					}
					for _, name := range []string{"anthropic-organization-id", "set-cookie"} {
						if got := h.Get(name); got != "" {
							t.Errorf("%s leaked to the client: %q", name, got)
						}
					}
				})
			}
		}
	}
}

// The attempt that failed over describes a deployment that didn't answer.
func TestRateLimitHeadersNotForwardedFromFailedOverDeployment(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		h.Set("anthropic-ratelimit-requests-remaining", "0")
		h.Set("anthropic-ratelimit-unified-status", "rejected")
		h.Set("x-ratelimit-reset-requests", "9s")
		h.Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("anthropic-ratelimit-requests-remaining", "41")
		io.WriteString(w, `{"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer good.Close()

	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"m": {stubDeployment(limited.URL, "m", "rl-limited", 0), stubDeployment(good.URL, "m", "rl-backup", 1)},
	})
	rec := doReq(t, g, key, `{"model":"m","messages":[]}`)
	h := rec.Result().Header
	if rec.Code != 200 || h.Get("X-Llmr-Attempts") != "2" {
		t.Fatalf("status %d after %s attempts, want 200 after 2", rec.Code, h.Get("X-Llmr-Attempts"))
	}
	if got := h.Values("anthropic-ratelimit-requests-remaining"); len(got) != 1 || got[0] != "41" {
		t.Errorf("remaining = %q, want only the backup's 41", got)
	}
	for _, name := range []string{"anthropic-ratelimit-unified-status", "x-ratelimit-reset-requests", "Retry-After"} {
		if got := h.Get(name); got != "" {
			t.Errorf("%s from the failed attempt reached the client: %q", name, got)
		}
	}
}

func TestRateLimitHeadersOnlyOnSuccess(t *testing.T) {
	limited := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("anthropic-ratelimit-requests-remaining", "0")
		w.Header().Set("Retry-After", "9")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer limited.Close()
	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"m": {stubDeployment(limited.URL, "m", "rl-final-429", 0)},
	})
	rec := doReq(t, g, key, `{"model":"m","messages":[]}`)
	h := rec.Result().Header
	if rec.Code != 429 || h.Get("Retry-After") != "9" {
		t.Fatalf("status %d Retry-After %q, want 429 and 9", rec.Code, h.Get("Retry-After"))
	}
	if got := h.Get("anthropic-ratelimit-requests-remaining"); got != "" {
		t.Errorf("forwarded on a 429: %q", got)
	}
}

func TestUnsupportedRouteIsTheCallersMistake(t *testing.T) {
	hits := 0
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits++ }))
	defer upstream.Close()

	anthropic := stubDeployment(upstream.URL, "m", "route-anth", 0)
	anthropic.APIFlavor = "anthropic"
	passthrough := stubDeployment(upstream.URL, "m", "route-pass", 0)
	passthrough.APIFlavor = "anthropic"
	passthrough.Provider.AuthMode = "oauth_passthrough"
	vertex := stubDeployment("", "m", "route-vertex", 0)
	vertex.Provider.Type, vertex.Provider.Project = "gcp_vertex", "proj"

	cases := []struct {
		name, path, body string
		d                *snapshot.Deployment
	}{
		{"embeddings", "/v1/embeddings", `{"model":"m","input":"hi"}`, anthropic},
		{"completions", "/v1/completions", `{"model":"m","prompt":"hi"}`, anthropic},
		// A body that can't translate doesn't get to hide the actual reason.
		{"untranslatable body", "/v1/embeddings", `{"model":"m","messages":"nope"}`, anthropic},
		// Nor does a missing credential: bringing one wouldn't help.
		{"no caller credential", "/v1/embeddings", `{"model":"m","input":"hi"}`, passthrough},
		{"vertex", "/v1/embeddings", `{"model":"m","input":"hi"}`, vertex},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			g, cw, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {c.d}})
			rec := doPath(t, g, c.path, key, c.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status %d, want 400: %s", rec.Code, rec.Body.String())
			}
			var got struct {
				Error struct{ Message, Type, Code string } `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
				t.Fatal(err)
			}
			if got.Error.Type != "invalid_request_error" || got.Error.Code != "unsupported_route" ||
				!strings.Contains(got.Error.Message, "is not supported") {
				t.Errorf("error = %+v", got.Error)
			}
			if len(cw.events) != 1 || cw.events[0].StatusCode != 400 || cw.events[0].ErrorCode != "unsupported_route" {
				t.Errorf("usage rows = %+v, want one 400 unsupported_route", cw.events)
			}
		})
	}
	if hits != 0 {
		t.Errorf("upstream called %d times", hits)
	}
}

// The route is only the caller's mistake when no deployment could have served
// it: a model that also has one that can isn't refused for its other one.
func TestUnsupportedRouteWithAnotherDeployment(t *testing.T) {
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"data":[],"usage":{"prompt_tokens":1}}`)
	}))
	defer good.Close()
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()

	anthropic := func(name string) *snapshot.Deployment {
		d := stubDeployment(good.URL, "m", name, 0)
		d.APIFlavor = "anthropic"
		return d
	}
	body := `{"model":"m","input":"hi"}`

	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{
		"m": {anthropic("mix-anth-1"), stubDeployment(good.URL, "m", "mix-good", 1)},
	})
	rec := doPath(t, g, "/v1/embeddings", key, body)
	if rec.Code != 200 || rec.Header().Get("X-Llmr-Upstream") != "mix-good" {
		t.Errorf("status %d from %q, want 200 from mix-good", rec.Code, rec.Header().Get("X-Llmr-Upstream"))
	}

	for name, ds := range map[string][]*snapshot.Deployment{
		"unsupported first": {anthropic("mix-anth-2"), stubDeployment(down.URL, "m", "mix-down-2", 1)},
		"unsupported last":  {stubDeployment(down.URL, "m", "mix-down-3", 0), anthropic("mix-anth-3")},
	} {
		t.Run(name, func(t *testing.T) {
			g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": ds})
			rec := doPath(t, g, "/v1/embeddings", key, body)
			if rec.Code != http.StatusBadGateway || !strings.Contains(rec.Body.String(), "upstream_unavailable") {
				t.Errorf("status %d, want 502 upstream_unavailable: %s", rec.Code, rec.Body.String())
			}
		})
	}
}
