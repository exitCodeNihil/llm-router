package gateway

import (
	"math"
	"net/http"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

// Upstream health is a cooldown per deployment: after a retryable failure the
// deployment is skipped while others are available, and tried again once the
// cooldown lapses. Without this a dead endpoint costs every request a connect
// timeout before failover, and a 429 is hammered until its window resets.
// ponytail: in-process only; each gateway learns independently, which is
// fine — each sees its own failures.
const (
	cooldownBase = 30 * time.Second
	cooldownMax  = 5 * time.Minute
)

type upstreamState struct {
	Until    time.Time
	Failures int // consecutive; doubles the cooldown up to cooldownMax
}

type health struct {
	mu    sync.Mutex
	state map[string]upstreamState
}

var upstreamHealth = &health{state: map[string]upstreamState{}}

func (h *health) cooling(id string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return now.Before(h.state[id].Until)
}

// fail records a retryable failure. retryAfter, when the upstream said so,
// wins over the backoff if it is longer.
func (h *health) fail(id string, retryAfter time.Duration, now time.Time) {
	h.mu.Lock()
	defer h.mu.Unlock()
	st := h.state[id]
	st.Failures++
	d := cooldownBase << (st.Failures - 1)
	if st.Failures > 4 || d > cooldownMax {
		d = cooldownMax
	}
	if retryAfter > d {
		d = retryAfter
	}
	st.Until = now.Add(d)
	h.state[id] = st
}

func (h *health) ok(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	delete(h.state, id)
}

// prune drops the state of deployments not in keep.
func (h *health) prune(keep map[string]struct{}) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for id := range h.state {
		if _, ok := keep[id]; !ok {
			delete(h.state, id)
		}
	}
}

// Latency classes: a stream's headers come back sooner than a whole answer's,
// so the two are estimated apart.
const (
	classPlain = iota
	classStream
)

func latencyClass(stream bool) int {
	if stream {
		return classStream
	}
	return classPlain
}

// backendStats is one deployment's load and speed as this process sees it,
// measured for every model whatever its strategy, so a strategy switched on
// has data at once. Atomics only: the hot path takes no lock for them.
type backendStats struct {
	inFlight atomic.Int64
	// est is the EWMA of ms from sending a request to its response headers, as
	// float64 bits per class; 0 means no sample yet.
	est [2]atomic.Uint64
	// sampled and probeAt are unix nanos of the last sample and the last probe
	// of an unsampled backend under the fastest strategy; 0 means never.
	// sentAt is the last request sent: a probe is used once sentAt reaches it.
	sampled [2]atomic.Int64
	probeAt [2]atomic.Int64
	sentAt  [2]atomic.Int64
}

// probeDue reports whether an unsampled backend may be probed now, with the
// probeAt value to swap out when taking the probe.
func (s *backendStats) probeDue(c int, now time.Time) (at int64, due bool) {
	at = s.probeAt[c].Load()
	since := now.UnixNano() - at
	return at, at == 0 || since > int64(probeEvery) ||
		(s.sentAt[c].Load() < at && since > int64(probeGrace))
}

// sent notes a request going out to the backend.
func (s *backendStats) sent(stream bool, now time.Time) {
	s.sentAt[latencyClass(stream)].Store(now.UnixNano())
}

// refused notes a 4xx answer, which is no latency sample. The next probe
// waits as long as an estimate would last, so a backend that refuses every
// request (wrong key, unknown model) is not put first every ten seconds.
func (s *backendStats) refused(stream bool, now time.Time) {
	c := latencyClass(stream)
	at := now.Add(estimateMaxAge - probeEvery).UnixNano()
	s.probeAt[c].Store(at)
	s.sentAt[c].Store(at)
}

// observe adds one latency sample: the first sets the estimate, later ones
// move it a fifth of the way.
func (s *backendStats) observe(stream bool, took time.Duration, now time.Time) {
	c := latencyClass(stream)
	// Kept above zero, since 0 bits stands for no sample.
	ms := max(float64(took)/float64(time.Millisecond), 1e-6)
	for {
		old := s.est[c].Load()
		next := ms
		if old != 0 {
			next = 0.2*ms + 0.8*math.Float64frombits(old)
		}
		if s.est[c].CompareAndSwap(old, math.Float64bits(next)) {
			break
		}
	}
	s.sampled[c].Store(now.UnixNano())
}

// estimate is the latency estimate for a class, and whether it is recent
// enough to be trusted.
func (s *backendStats) estimate(stream bool, now time.Time) (ms float64, known bool) {
	c := latencyClass(stream)
	bits, at := s.est[c].Load(), s.sampled[c].Load()
	return math.Float64frombits(bits), bits != 0 && at != 0 && now.UnixNano()-at <= int64(estimateMaxAge)
}

// backendRegistry maps deployment ids to their stats. Reads load a map that
// is replaced, never changed, so a lookup is one atomic load; writers copy it
// under mu, which happens once per new id and on pruning.
type backendRegistry struct {
	mu sync.Mutex
	m  atomic.Pointer[map[string]*backendStats]
}

var backends = &backendRegistry{}

func (r *backendRegistry) get(id string) *backendStats {
	if m := r.m.Load(); m != nil {
		if s := (*m)[id]; s != nil {
			return s
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	var old map[string]*backendStats
	if m := r.m.Load(); m != nil {
		old = *m
	}
	if s := old[id]; s != nil {
		return s
	}
	next := make(map[string]*backendStats, len(old)+1)
	for k, v := range old {
		next[k] = v
	}
	s := &backendStats{}
	next[id] = s
	r.m.Store(&next)
	return s
}

// prune drops the stats of deployments not in keep. An attempt still running
// on a dropped one keeps its own pointer and settles on that.
func (r *backendRegistry) prune(keep map[string]struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	m := r.m.Load()
	if m == nil {
		return
	}
	next := make(map[string]*backendStats, len(keep))
	for k, v := range *m {
		if _, ok := keep[k]; ok {
			next[k] = v
		}
	}
	r.m.Store(&next)
}

// prunedFor is the snapshot the state was last pruned against.
var prunedFor atomic.Pointer[snapshot.Snapshot]

// forgetRemoved drops cooldown and stats of deployments that are no longer
// configured, once per snapshot and only for the one in use. Before this a
// deleted deployment's cooldown stayed in memory for the life of the process.
func forgetRemoved(h *snapshot.Holder, snap *snapshot.Snapshot) {
	old := prunedFor.Load()
	if old == snap || h.Get() != snap || !prunedFor.CompareAndSwap(old, snap) {
		return
	}
	keep := map[string]struct{}{}
	for _, ds := range snap.DeploymentsByModel {
		for _, d := range ds {
			keep[d.ID] = struct{}{}
		}
	}
	upstreamHealth.prune(keep)
	backends.prune(keep)
}

// retryAfter reads the upstream's own advice on a 429/503.
func retryAfter(resp *http.Response) time.Duration {
	v := resp.Header.Get("Retry-After")
	if v == "" {
		return 0
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(v); err == nil {
		return time.Until(t)
	}
	return 0
}

// Cooling is one deployment currently held out of routing.
type Cooling struct {
	DeploymentID string    `json:"deployment_id"`
	Until        time.Time `json:"until"`
	Failures     int       `json:"failures"`
}

// CoolingDeployments lists the deployments in cooldown, for the console.
func CoolingDeployments() []Cooling {
	now := time.Now()
	upstreamHealth.mu.Lock()
	defer upstreamHealth.mu.Unlock()
	out := []Cooling{}
	for id, st := range upstreamHealth.state {
		if now.Before(st.Until) {
			out = append(out, Cooling{DeploymentID: id, Until: st.Until, Failures: st.Failures})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeploymentID < out[j].DeploymentID })
	return out
}
