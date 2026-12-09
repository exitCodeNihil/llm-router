package gateway

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/exitcodenihil/llm-router/internal/auth"
	"github.com/exitcodenihil/llm-router/internal/pricing"
	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

func inFlight(d *snapshot.Deployment) int64 { return backends.get(d.ID).inFlight.Load() }

// upstream answers with status, content type and body, and records how many
// requests reached it and the in-flight count of d it saw while answering.
type upstream struct {
	*httptest.Server
	hits, seen atomic.Int64
}

func newUpstream(t *testing.T, d **snapshot.Deployment, status int, contentType, body string) *upstream {
	t.Helper()
	u := &upstream{}
	u.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		u.hits.Add(1)
		if *d != nil {
			u.seen.Store(inFlight(*d))
		}
		w.Header().Set("Content-Type", contentType)
		w.WriteHeader(status)
		io.WriteString(w, body)
	}))
	t.Cleanup(u.Close)
	return u
}

const (
	oaiJSON = `{"choices":[{"message":{"content":"hi"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`
	oaiSSE  = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n" +
		"data: {\"choices\":[],\"usage\":{\"prompt_tokens\":1,\"completion_tokens\":1}}\n\ndata: [DONE]\n\n"
	anthJSON = `{"id":"m","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],` +
		`"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`
	anthSSE = "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"usage\":{\"input_tokens\":1}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":\"hi\"}}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":1}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	chatBody   = `{"model":"m","messages":[{"role":"user","content":"hi"}]}`
	streamBody = `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`
	msgBody    = `{"model":"m","max_tokens":5,"messages":[{"role":"user","content":"hi"}]}`
	msgStream  = `{"model":"m","max_tokens":5,"stream":true,"messages":[{"role":"user","content":"hi"}]}`
)

// Vector 6, served responses: every surface and translation path takes the
// attempt off the count once the client has its answer.
func TestInFlightReleasedOnEveryPath(t *testing.T) {
	cases := []struct {
		name, path, body string
		anthUpstream     bool
		status           int
		ct, resp         string
	}{
		{"openai json", "/v1/chat/completions", chatBody, false, 200, "application/json", oaiJSON},
		{"openai stream", "/v1/chat/completions", streamBody, false, 200, "text/event-stream", oaiSSE},
		{"openai upstream 400", "/v1/chat/completions", chatBody, false, 400, "application/json", `{"error":{}}`},
		{"openai to anthropic json", "/v1/chat/completions", chatBody, true, 200, "application/json", anthJSON},
		{"openai to anthropic stream", "/v1/chat/completions", streamBody, true, 200, "text/event-stream", anthSSE},
		{"messages to openai json", "/v1/messages", msgBody, false, 200, "application/json", oaiJSON},
		{"messages to openai stream", "/v1/messages", msgStream, false, 200, "text/event-stream", oaiSSE},
		{"messages passthrough json", "/v1/messages", msgBody, true, 200, "application/json", anthJSON},
		{"messages passthrough stream", "/v1/messages", msgStream, true, 200, "text/event-stream", anthSSE},
		{"messages upstream 400", "/v1/messages", msgBody, false, 400, "application/json", `{"error":{}}`},
	}
	for i, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var d *snapshot.Deployment
			up := newUpstream(t, &d, c.status, c.ct, c.resp)
			if c.anthUpstream {
				d = anthDeployment(up.URL, "m", "inflight-"+string(rune('a'+i)))
			} else {
				d = stubDeployment(up.URL, "m", "inflight-"+string(rune('a'+i)), 0)
			}
			g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {d}})
			rec := doPath(t, g, c.path, key, c.body)
			if rec.Code != c.status {
				t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
			}
			if up.seen.Load() != 1 {
				t.Errorf("in flight while the upstream answered: %d, want 1", up.seen.Load())
			}
			if n := inFlight(d); n != 0 {
				t.Errorf("in flight after the response: %d", n)
			}
		})
	}
}

// firstWrite signals the first byte written to the client.
type firstWrite struct {
	*httptest.ResponseRecorder
	once  sync.Once
	wrote chan struct{}
}

func (f *firstWrite) Write(p []byte) (int, error) {
	n, err := f.ResponseRecorder.Write(p)
	f.once.Do(func() { close(f.wrote) })
	return n, err
}

// Vector 6, a body dropped early: the client goes away mid-stream.
func TestInFlightReleasedOnClientDisconnect(t *testing.T) {
	for _, c := range []struct{ name, path, body string }{
		{"openai", "/v1/chat/completions", streamBody},
		{"messages", "/v1/messages", msgStream},
	} {
		t.Run(c.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
				w.(http.Flusher).Flush()
				<-r.Context().Done()
			}))
			defer up.Close()
			d := stubDeployment(up.URL, "m", "disconnect-"+c.name, 0)
			g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {d}})
			mux := http.NewServeMux()
			g.Register(mux)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			req := httptest.NewRequest("POST", c.path, strings.NewReader(c.body)).WithContext(ctx)
			req.Header.Set("Authorization", "Bearer "+key)
			w := &firstWrite{ResponseRecorder: httptest.NewRecorder(), wrote: make(chan struct{})}
			done := make(chan struct{})
			go func() {
				mux.ServeHTTP(w, req)
				close(done)
			}()
			select {
			case <-w.wrote:
			case <-time.After(5 * time.Second):
				t.Fatal("no byte reached the client")
			}
			if n := inFlight(d); n != 1 {
				t.Errorf("in flight mid-stream: %d, want 1", n)
			}
			cancel()
			select {
			case <-done:
			case <-time.After(5 * time.Second):
				t.Fatal("handler did not return after the client left")
			}
			if n := inFlight(d); n != 0 {
				t.Errorf("in flight after the client left: %d", n)
			}
		})
	}
}

// Vector 6, attempts that end before the client gets anything: connect error,
// timeout and a 429 failed over all leave every count at 0.
func TestInFlightReleasedOnFailover(t *testing.T) {
	var good *snapshot.Deployment
	ok := newUpstream(t, &good, 200, "application/json", oaiJSON)

	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	hang := make(chan struct{})
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-hang:
		case <-r.Context().Done():
		}
	}))
	defer hung.Close()
	defer close(hang)
	var limited *snapshot.Deployment
	busy := newUpstream(t, &limited, 429, "application/json", `{}`)

	refused := stubDeployment(down.URL, "m", "fo-refused", 0)
	slow := stubDeployment(hung.URL, "m", "fo-slow", 0)
	ms := 50
	slow.TimeoutMS = &ms
	limited = stubDeployment(busy.URL, "m", "fo-429", 0)
	good = stubDeployment(ok.URL, "m", "fo-good", 1)
	all := []*snapshot.Deployment{refused, slow, limited, good}
	for _, d := range all {
		defer upstreamHealth.ok(d.ID)
	}

	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": all})
	rec := doReq(t, g, key, chatBody)
	if rec.Code != 200 || rec.Header().Get("X-Llmr-Attempts") != "4" {
		t.Fatalf("status %d after %s attempts: %s", rec.Code, rec.Header().Get("X-Llmr-Attempts"), rec.Body.String())
	}
	if busy.seen.Load() != 1 || ok.seen.Load() != 1 {
		t.Errorf("in flight while answering: 429 %d, good %d; want 1 each", busy.seen.Load(), ok.seen.Load())
	}
	for _, d := range all {
		if n := inFlight(d); n != 0 {
			t.Errorf("%s: in flight %d after the request", d.ID, n)
		}
	}

	// The last one returning 429 is the client's answer; its count is released too.
	upstreamHealth.ok(limited.ID)
	g, _, key = newTestServer(t, map[string][]*snapshot.Deployment{"m": {limited}})
	if rec := doReq(t, g, key, chatBody); rec.Code != 429 {
		t.Fatalf("status %d, want the upstream's 429", rec.Code)
	}
	if n := inFlight(limited); n != 0 {
		t.Errorf("in flight after a 429 answer: %d", n)
	}
}

// The release happens once, whether the body is read to the end, closed
// unread, or both.
func TestAttemptBodyReleasesOnce(t *testing.T) {
	var d *snapshot.Deployment
	up := newUpstream(t, &d, 200, "application/json", oaiJSON)
	d = stubDeployment(up.URL, "m", "body-once", 0)
	build := func(*snapshot.Deployment) ([]byte, error) { return []byte(`{}`), nil }

	res, _, _, err := tryDeployments(context.Background(), []*snapshot.Deployment{d}, "/chat/completions", build)
	if err != nil || inFlight(d) != 1 {
		t.Fatalf("err %v, in flight %d with the body open", err, inFlight(d))
	}
	io.ReadAll(res.Body)
	if n := inFlight(d); n != 0 {
		t.Fatalf("in flight %d after reading to the end", n)
	}
	res.Body.Close()
	res.Body.Close()
	if n := inFlight(d); n != 0 {
		t.Fatalf("in flight %d after closing twice", n)
	}

	res, _, _, _ = tryDeployments(context.Background(), []*snapshot.Deployment{d}, "/chat/completions", build)
	res.Body.Close()
	if n := inFlight(d); n != 0 {
		t.Fatalf("in flight %d after closing unread", n)
	}
}

// A sample is taken from response headers below 400 only, per class.
func TestLatencySampledFromAttempts(t *testing.T) {
	var d *snapshot.Deployment
	var status atomic.Int32
	status.Store(400)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(int(status.Load()))
	}))
	defer up.Close()
	d = stubDeployment(up.URL, "m", "sampled", 0)
	build := func(*snapshot.Deployment) ([]byte, error) { return []byte(`{}`), nil }
	try := func(stream bool) {
		res, _, _, err := tryInOrder(context.Background(), []*snapshot.Deployment{d}, snapshot.DefaultRouting, stream,
			"/chat/completions", build)
		if err != nil {
			t.Fatal(err)
		}
		res.Body.Close()
	}
	st := backends.get(d.ID)
	try(false)
	if _, known := st.estimate(false, time.Now()); known {
		t.Fatal("a 400 was sampled")
	}
	status.Store(200)
	try(false)
	if _, known := st.estimate(false, time.Now()); !known {
		t.Fatal("a 200 was not sampled")
	}
	if _, known := st.estimate(true, time.Now()); known {
		t.Fatal("a non-stream request sampled the stream class")
	}
	try(true)
	if _, known := st.estimate(true, time.Now()); !known {
		t.Fatal("a stream request was not sampled")
	}
}

// routed sets a model's routing on the server's snapshot.
func routed(g *Server, model string, rt snapshot.Routing) {
	g.Snapshots.Get().Routing = map[string]snapshot.Routing{model: rt}
}

// Vector 10.
func TestFailoverOffAndMaxAttempts(t *testing.T) {
	var first, second, third *snapshot.Deployment
	limited := newUpstream(t, &first, 429, "application/json", `{"error":"first"}`)
	spare := newUpstream(t, &second, 200, "application/json", oaiJSON)
	first = stubDeployment(limited.URL, "m", "nofo-first", 0)
	second = stubDeployment(spare.URL, "m", "nofo-second", 1)
	defer upstreamHealth.ok(first.ID)

	for _, path := range []string{"/v1/chat/completions", "/v1/messages"} {
		upstreamHealth.ok(first.ID)
		g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {first, second}})
		routed(g, "m", snapshot.Routing{Strategy: "cheapest", Failover: false})
		body := chatBody
		if path == "/v1/messages" {
			body = msgBody
		}
		rec := doPath(t, g, path, key, body)
		if rec.Code != 429 || rec.Header().Get("X-Llmr-Attempts") != "1" || !strings.Contains(rec.Body.String(), "first") {
			t.Errorf("%s: status %d, attempts %s: %s", path, rec.Code, rec.Header().Get("X-Llmr-Attempts"), rec.Body.String())
		}
	}
	if spare.hits.Load() != 0 {
		t.Errorf("failover off, yet the second backend was called %d times", spare.hits.Load())
	}

	// A connect error on the only attempt allowed is the usual 502.
	down := httptest.NewServer(http.NotFoundHandler())
	down.Close()
	refused := stubDeployment(down.URL, "m", "nofo-refused", 0)
	defer upstreamHealth.ok(refused.ID)
	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {refused, second}})
	routed(g, "m", snapshot.Routing{Strategy: "cheapest", Failover: false})
	if rec := doReq(t, g, key, chatBody); rec.Code != 502 || !strings.Contains(rec.Body.String(), "upstream_unavailable") {
		t.Errorf("status %d, want 502 upstream_unavailable: %s", rec.Code, rec.Body.String())
	}
	if spare.hits.Load() != 0 {
		t.Errorf("failover off, yet the second backend was called after a connect error")
	}

	// max_attempts 2 over three failing backends: the second one's 503 is the answer.
	var ds [3]*snapshot.Deployment
	ups := make([]*upstream, 3)
	for i, name := range []string{"one", "two", "three"} {
		ups[i] = newUpstream(t, &ds[i], 503, "application/json", `{"error":"`+name+`"}`)
		ds[i] = stubDeployment(ups[i].URL, "m", "cap-"+name, i)
		defer upstreamHealth.ok(ds[i].ID)
	}
	third = ds[2]
	g, _, key = newTestServer(t, map[string][]*snapshot.Deployment{"m": ds[:]})
	routed(g, "m", snapshot.Routing{Strategy: "cheapest", Failover: true, MaxAttempts: 2})
	rec := doReq(t, g, key, chatBody)
	if rec.Code != 503 || rec.Header().Get("X-Llmr-Upstream") != "cap-two" || !strings.Contains(rec.Body.String(), "two") {
		t.Errorf("status %d from %s: %s; want the second backend's 503", rec.Code, rec.Header().Get("X-Llmr-Upstream"),
			rec.Body.String())
	}
	if ups[2].hits.Load() != 0 {
		t.Errorf("%s called with max_attempts 2", third.ID)
	}
	if !upstreamHealth.cooling(ds[1].ID, time.Now()) {
		t.Error("the final attempt's 503 did not cool its backend")
	}
}

// Vector 11.
func TestSkippedBackendIsNotAnAttempt(t *testing.T) {
	var good *snapshot.Deployment
	ok := newUpstream(t, &good, 200, "application/json", `{"data":[],"usage":{"prompt_tokens":1}}`)
	anth := stubDeployment(ok.URL, "m", "skip-anth", 0)
	anth.APIFlavor = "anthropic" // can't serve /embeddings
	good = stubDeployment(ok.URL, "m", "skip-good", 1)
	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {anth, good}})
	routed(g, "m", snapshot.Routing{Strategy: "cheapest", Failover: false})
	rec := doPath(t, g, "/v1/embeddings", key, `{"model":"m","input":"hi"}`)
	if rec.Code != 200 || rec.Header().Get("X-Llmr-Upstream") != "skip-good" {
		t.Fatalf("status %d from %q: %s", rec.Code, rec.Header().Get("X-Llmr-Upstream"), rec.Body.String())
	}

	// With two attempts allowed, the skipped one leaves both to the others.
	var sick *snapshot.Deployment
	bad := newUpstream(t, &sick, 503, "application/json", `{}`)
	sick = stubDeployment(bad.URL, "m", "skip-sick", 1)
	defer upstreamHealth.ok(sick.ID)
	good.Priority = 2
	g, _, key = newTestServer(t, map[string][]*snapshot.Deployment{"m": {anth, sick, good}})
	routed(g, "m", snapshot.Routing{Strategy: "cheapest", Failover: true, MaxAttempts: 2})
	rec = doPath(t, g, "/v1/embeddings", key, `{"model":"m","input":"hi"}`)
	if rec.Code != 200 || rec.Header().Get("X-Llmr-Upstream") != "skip-good" || rec.Header().Get("X-Llmr-Attempts") != "3" {
		t.Fatalf("status %d from %q after %s: %s", rec.Code, rec.Header().Get("X-Llmr-Upstream"),
			rec.Header().Get("X-Llmr-Attempts"), rec.Body.String())
	}
}

type reserveSpy struct {
	mu  sync.Mutex
	usd []float64
}

func (r *reserveSpy) Check(*auth.Identity, *snapshot.Snapshot) (bool, int, string, string) {
	return true, 0, "", ""
}
func (r *reserveSpy) RecordUsage(*auth.Identity, int, float64) {}
func (r *reserveSpy) Reserve(_ *auth.Identity, usd float64) (func(), bool, string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.usd = append(r.usd, usd)
	return func() {}, true, ""
}

// Vector 12: the reservation is priced from the backend tried first, which
// the strategy or a cooldown can make another than the first in base order.
func TestReservationPricedFromFirstInOrder(t *testing.T) {
	var cheap, dear *snapshot.Deployment
	cu := newUpstream(t, &cheap, 200, "application/json", oaiJSON)
	du := newUpstream(t, &dear, 200, "application/json", oaiJSON)
	cheap = stubDeployment(cu.URL, "m", "res-cheap", 0)
	cheap.Weight = 0
	dear = stubDeployment(du.URL, "m", "res-dear", 0)
	in, out := 20.0, 100.0
	dear.InputPer1M, dear.OutputPer1M, dear.Weight = &in, &out, 1
	defer upstreamHealth.ok(cheap.ID)

	body := `{"model":"m","max_tokens":1000,"messages":[{"role":"user","content":"hi"}]}`
	tokens := pricing.Tokens{Prompt: textTokens([]byte(body)), Completion: 1000}
	check := func(name string, g *Server, key string) {
		t.Helper()
		spy := &reserveSpy{}
		g.Limits = spy
		snap := g.Snapshots.Get()
		want, _ := pricing.Cost(snap, dear, tokens)
		other, _ := pricing.Cost(snap, cheap, tokens)
		rec := doReq(t, g, key, body)
		if rec.Code != 200 || rec.Header().Get("X-Llmr-Upstream") != "res-dear" {
			t.Fatalf("%s: status %d from %q", name, rec.Code, rec.Header().Get("X-Llmr-Upstream"))
		}
		if len(spy.usd) != 1 || spy.usd[0] != want || want == other {
			t.Errorf("%s: reserved %v, want %v (the first backend tried)", name, spy.usd, want)
		}
	}

	g, _, key := newTestServer(t, map[string][]*snapshot.Deployment{"m": {cheap, dear}})
	routed(g, "m", snapshot.Routing{Strategy: "weighted", Failover: true})
	check("weighted", g, key)

	g, _, key = newTestServer(t, map[string][]*snapshot.Deployment{"m": {cheap, dear}})
	upstreamHealth.fail(cheap.ID, 0, time.Now())
	check("first cooling", g, key)
}
