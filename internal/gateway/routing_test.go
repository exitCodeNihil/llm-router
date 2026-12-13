package gateway

import (
	"context"
	"math"
	"math/rand/v2"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

// tryDeployments is the attempt loop with default routing, healthy first.
func tryDeployments(ctx context.Context, ds []*snapshot.Deployment, upstreamPath string,
	buildBody func(*snapshot.Deployment) ([]byte, error)) (*http.Response, *snapshot.Deployment, int, error) {
	return tryInOrder(ctx, orderByHealth(ds, time.Now()), snapshot.DefaultRouting, false, upstreamPath, buildBody)
}

func orderByHealth(ds []*snapshot.Deployment, now time.Time) []*snapshot.Deployment {
	return upstreamHealth.orderByHealth(ds, now)
}

// backend builds a deployment for the ordering tests; tier is its priority.
func backend(id string, tier, weight int) *snapshot.Deployment {
	return &snapshot.Deployment{ID: id, UpstreamName: id, Priority: tier, Weight: weight}
}

func ids(ds []*snapshot.Deployment) string {
	var b strings.Builder
	for _, d := range ds {
		b.WriteString(d.ID)
	}
	return b.String()
}

type orderEnv struct {
	h    *health
	reg  *backendRegistry
	intN func(int) int
	now  time.Time
}

func newOrderEnv(seed uint64) *orderEnv {
	return &orderEnv{h: &health{state: map[string]upstreamState{}}, reg: &backendRegistry{},
		intN: rand.New(rand.NewPCG(seed, seed^0x9e3779b9)).IntN, now: time.Unix(1_700_000_000, 0)}
}

func (e *orderEnv) order(ds []*snapshot.Deployment, strategy string, stream bool) string {
	rt := snapshot.Routing{Strategy: strategy, Failover: true}
	return ids(order(slices.Clone(ds), rt, stream, e.now, e.intN, e.h, e.reg))
}

// firstShare runs order n times and counts how often each backend came first.
func (e *orderEnv) firstShare(ds []*snapshot.Deployment, strategy string, n int) map[byte]float64 {
	counts := map[byte]int{}
	for range n {
		counts[e.order(ds, strategy, false)[0]]++
	}
	out := map[byte]float64{}
	for k, v := range counts {
		out[k] = float64(v) / float64(n)
	}
	return out
}

func near(got, want, tol float64) bool { return math.Abs(got-want) <= tol }

// Vector 1: a lower tier always goes first while healthy; cooling backends go
// after every healthy tier.
func TestOrderTiers(t *testing.T) {
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1), backend("C", 1, 1)}
	for _, s := range []string{"cheapest", "weighted", "least_busy", "fastest"} {
		e := newOrderEnv(1)
		e.reg.get("A").observe(false, 300*time.Millisecond, e.now)
		e.reg.get("C").observe(false, time.Millisecond, e.now) // fastest of all, still tier 1
		for range 1000 {
			if got := e.order(ds, s, false); got[2] != 'C' {
				t.Fatalf("%s: order %s puts tier 1 before tier 0", s, got)
			}
		}
		e.h.fail("A", 0, e.now)
		for range 100 {
			if got := e.order(ds, s, false); got != "BCA" {
				t.Fatalf("%s with A cooling: order %s, want BCA", s, got)
			}
		}
	}
}

// Vector 2.
func TestOrderCheapestKeepsBaseOrder(t *testing.T) {
	e := newOrderEnv(2)
	ds := []*snapshot.Deployment{backend("A", 0, 5), backend("B", 0, 1), backend("C", 0, 9), backend("D", 1, 1)}
	if got := e.order(ds, "cheapest", false); got != "ABCD" {
		t.Fatalf("order %s", got)
	}
	// Today's behaviour exactly: the same slice back, nothing allocated.
	allocs := testing.AllocsPerRun(100, func() {
		got := order(ds, snapshot.DefaultRouting, false, e.now, e.intN, e.h, e.reg)
		if &got[0] != &ds[0] {
			t.Fatal("default routing copied the list")
		}
	})
	if allocs != 0 {
		t.Fatalf("default routing allocates %v times per request", allocs)
	}
}

// Vectors 3 and 4.
func TestOrderWeighted(t *testing.T) {
	e := newOrderEnv(3)
	ab := []*snapshot.Deployment{backend("A", 0, 70), backend("B", 0, 30)}
	if got := e.firstShare(ab, "weighted", 100_000); !near(got['A'], 0.70, 0.02) {
		t.Errorf("A first %.3f of the time, want 0.70", got['A'])
	}

	abc := []*snapshot.Deployment{backend("C", 0, 0), backend("A", 0, 70), backend("B", 0, 30)}
	for range 10_000 {
		if got := e.order(abc, "weighted", false); got[2] != 'C' {
			t.Fatalf("weight 0 must come last: %s", got)
		}
	}
	// Only weight 0: base order.
	zeros := []*snapshot.Deployment{backend("A", 0, 0), backend("B", 0, 0), backend("C", 0, 0)}
	if got := e.order(zeros, "weighted", false); got != "ABC" {
		t.Errorf("all weight 0: %s", got)
	}

	even := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1), backend("C", 0, 1)}
	perms := map[string]int{}
	firsts := map[byte]int{}
	const n = 100_000
	for range n {
		got := e.order(even, "weighted", false)
		perms[got]++
		firsts[got[0]]++
	}
	for _, k := range []byte("ABC") {
		if share := float64(firsts[k]) / n; !near(share, 1.0/3, 0.02) {
			t.Errorf("%c first %.3f of the time, want 0.333", k, share)
		}
	}
	if len(perms) != 6 {
		t.Errorf("permutations seen: %v", perms)
	}
}

// Vector 5.
func TestOrderLeastBusy(t *testing.T) {
	e := newOrderEnv(5)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1), backend("C", 0, 1)}
	e.reg.get("A").inFlight.Store(3)
	e.reg.get("B").inFlight.Store(1)
	e.reg.get("C").inFlight.Store(1)
	firsts := map[byte]int{}
	const n = 10_000
	for range n {
		got := e.order(ds, "least_busy", false)
		if got[2] != 'A' {
			t.Fatalf("busiest not last: %s", got)
		}
		firsts[got[0]]++
	}
	if b := float64(firsts['B']) / n; !near(b, 0.5, 0.03) {
		t.Errorf("B first %.3f of the time, want 0.5", b)
	}
}

// Vector 7.
func TestOrderFastestKnown(t *testing.T) {
	e := newOrderEnv(7)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1), backend("C", 0, 1)}
	for id, ms := range map[string]int{"A": 100, "B": 105, "C": 300} {
		e.reg.get(id).observe(false, time.Duration(ms)*time.Millisecond, e.now)
	}
	firsts := map[byte]int{}
	const n = 10_000
	for range n {
		got := e.order(ds, "fastest", false)
		if got[2] != 'C' {
			t.Fatalf("slowest not last: %s", got)
		}
		firsts[got[0]]++
	}
	if a := float64(firsts['A']) / n; !near(a, 0.5, 0.03) {
		t.Errorf("A first %.3f of the time, want 0.5", a)
	}

	e = newOrderEnv(8)
	e.reg.get("A").observe(false, 100*time.Millisecond, e.now)
	e.reg.get("B").observe(false, 200*time.Millisecond, e.now)
	for range 1000 {
		if got := e.order(ds[:2], "fastest", false); got != "AB" {
			t.Fatalf("order %s, want AB", got)
		}
	}
}

// Vector 8: an unsampled backend is probed first once per ten seconds, and a
// stale estimate counts as none.
func TestOrderFastestProbes(t *testing.T) {
	e := newOrderEnv(9)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1)}
	start := e.now
	e.reg.get("A").observe(false, 100*time.Millisecond, start)

	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("first request: %s, want the unsampled B probed first", got)
	}
	e.reg.get("B").sent(false, start)
	for _, s := range []int{0, 1, 5, 10} {
		e.now = start.Add(time.Duration(s) * time.Second)
		if got := e.order(ds, "fastest", false); got != "AB" {
			t.Fatalf("%ds after the probe: %s, want AB", s, got)
		}
	}
	e.now = start.Add(10*time.Second + time.Millisecond)
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("probe not repeated after 10s: %s", got)
	}
	// A sample arrived for B: it is ranked by its estimate, not probed.
	e.reg.get("B").observe(false, 300*time.Millisecond, e.now)
	e.now = e.now.Add(30 * time.Second)
	for range 100 {
		if got := e.order(ds, "fastest", false); got != "AB" {
			t.Fatalf("both sampled: %s, want AB", got)
		}
	}

	// A's estimate is 140 s old, B's 30 s: A is unknown again and probed first,
	// even though its stale estimate was the better one.
	e.reg.get("B").observe(false, 300*time.Millisecond, start.Add(110*time.Second))
	e.now = start.Add(140 * time.Second)
	if got := e.order(ds, "fastest", false); got != "AB" {
		t.Fatalf("stale A: %s, want A probed first", got)
	}
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("stale A after its probe: %s, want the known B first", got)
	}
}

// A probe whose request was refused before any upstream was tried goes to
// another request after a second, not after ten.
func TestOrderFastestProbeNeverSent(t *testing.T) {
	e := newOrderEnv(9)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1)}
	start := e.now
	e.reg.get("A").observe(false, 100*time.Millisecond, start)
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("first request: %s, want B probed first", got)
	}
	e.now = start.Add(probeGrace)
	if got := e.order(ds, "fastest", false); got != "AB" {
		t.Fatalf("within the grace: %s, want AB", got)
	}
	e.now = start.Add(probeGrace + time.Millisecond)
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("unsent probe not given again: %s", got)
	}
	e.reg.get("B").sent(false, e.now)
	e.now = start.Add(5 * time.Second)
	if got := e.order(ds, "fastest", false); got != "AB" {
		t.Fatalf("sent probe: %s, want the usual wait", got)
	}
}

// A backend that answers 4xx gives no sample: its next probe waits two
// minutes, per class.
func TestOrderFastestRefusedProbe(t *testing.T) {
	e := newOrderEnv(9)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 0, 1)}
	start := e.now
	keepA := func() { e.reg.get("A").observe(false, 100*time.Millisecond, e.now) }
	keepA()
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("first request: %s, want B probed first", got)
	}
	b := e.reg.get("B")
	b.sent(false, start)
	b.refused(false, start)
	for _, s := range []int{11, 60, 120} {
		e.now = start.Add(time.Duration(s) * time.Second)
		keepA()
		if got := e.order(ds, "fastest", false); got != "AB" {
			t.Fatalf("%ds after the refusal: %s, want AB", s, got)
		}
	}
	e.now = start.Add(estimateMaxAge + time.Millisecond)
	keepA()
	if got := e.order(ds, "fastest", false); got != "BA" {
		t.Fatalf("after two minutes: %s, want B probed again", got)
	}
	if _, due := b.probeDue(latencyClass(true), start); !due {
		t.Fatal("the stream class was not refused: its probe stays due")
	}
}

// Vector 9.
func TestLatencyEWMA(t *testing.T) {
	var s backendStats
	now := time.Unix(1_700_000_000, 0)
	if _, known := s.estimate(false, now); known {
		t.Fatal("estimate before any sample")
	}
	s.observe(false, 100*time.Millisecond, now)
	s.observe(false, 200*time.Millisecond, now)
	if ms, known := s.estimate(false, now); !known || !near(ms, 120, 1e-9) {
		t.Fatalf("estimate %v (%v), want 120", ms, known)
	}
	if _, known := s.estimate(true, now); known {
		t.Fatal("a non-stream sample set the stream estimate")
	}
	s.observe(true, 50*time.Millisecond, now)
	if ms, _ := s.estimate(true, now); !near(ms, 50, 1e-9) {
		t.Fatalf("stream estimate %v, want 50", ms)
	}
	if ms, _ := s.estimate(false, now); !near(ms, 120, 1e-9) {
		t.Fatalf("stream sample moved the non-stream estimate to %v", ms)
	}
	if _, known := s.estimate(false, now.Add(estimateMaxAge+time.Second)); known {
		t.Fatal("estimate older than 120 s still trusted")
	}
}

func TestForgetRemoved(t *testing.T) {
	keep := backend("dep-forget-keep", 0, 1)
	gone := &snapshot.Deployment{ID: "dep-forget-gone"}
	now := time.Now()
	upstreamHealth.fail(keep.ID, 0, now)
	upstreamHealth.fail(gone.ID, 0, now)
	defer upstreamHealth.ok(keep.ID)
	kept, dropped := backends.get(keep.ID), backends.get(gone.ID)
	kept.inFlight.Store(2)
	defer kept.inFlight.Store(0)

	h := &snapshot.Holder{}
	old := &snapshot.Snapshot{DeploymentsByModel: map[string][]*snapshot.Deployment{"m": {keep, gone}}}
	cur := &snapshot.Snapshot{DeploymentsByModel: map[string][]*snapshot.Deployment{"m": {keep}}}
	h.Set(cur)
	forgetRemoved(h, old) // not the snapshot in use: nothing happens
	if !upstreamHealth.cooling(gone.ID, now) {
		t.Fatal("pruned against a snapshot that is no longer in use")
	}
	forgetRemoved(h, cur)
	if upstreamHealth.cooling(gone.ID, now) || !upstreamHealth.cooling(keep.ID, now) {
		t.Fatal("cooldown not pruned to the configured deployments")
	}
	if backends.get(gone.ID) == dropped || backends.get(keep.ID) != kept || kept.inFlight.Load() != 2 {
		t.Fatal("stats not pruned to the configured deployments")
	}
}

func BenchmarkOrderDefault(b *testing.B) {
	e := newOrderEnv(1)
	ds := []*snapshot.Deployment{backend("A", 0, 1), backend("B", 1, 1), backend("C", 2, 1)}
	b.ReportAllocs()
	for b.Loop() {
		order(ds, snapshot.DefaultRouting, false, e.now, e.intN, e.h, e.reg)
	}
}

func BenchmarkOrderWeighted(b *testing.B) {
	e := newOrderEnv(1)
	ds := []*snapshot.Deployment{backend("A", 0, 3), backend("B", 0, 2), backend("C", 0, 1)}
	rt := snapshot.Routing{Strategy: "weighted", Failover: true}
	b.ReportAllocs()
	for b.Loop() {
		order(ds, rt, false, e.now, e.intN, e.h, e.reg)
	}
}
