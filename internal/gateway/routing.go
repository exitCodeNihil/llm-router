package gateway

import (
	"cmp"
	"slices"
	"time"

	"github.com/exitcodenihil/llm-router/internal/snapshot"
)

const (
	// estimateMaxAge is how long a latency estimate is trusted without a new
	// sample; after that the backend is probed again like a new one.
	estimateMaxAge = 120 * time.Second
	// probeEvery spaces the probes of one unsampled backend, so a slow new
	// backend isn't put first on every request until it answers.
	probeEvery = 10 * time.Second
	// probeGrace is how long a probe that was picked may take to be sent. One
	// that was not sent by then, because its request was refused before any
	// upstream was tried, is given to another request.
	probeGrace = time.Second
	// fastestBand: backends within this factor of the best estimate count as
	// equally fast and share the traffic.
	fastestBand = 1.10
)

// order is the try order for one request: healthy backends before cooling
// ones, inside each of those tier by tier, and inside a tier the strategy's
// order. A tier is a run of equal priority; ds comes sorted by priority, so
// that is its dense rank. Randomness and time are parameters so tests can fix
// them. The default strategy keeps ds as is unless something is cooling, as
// before routing strategies existed.
func order(ds []*snapshot.Deployment, rt snapshot.Routing, stream bool, now time.Time,
	intN func(int) int, h *health, reg *backendRegistry) []*snapshot.Deployment {
	switch rt.Strategy {
	case "weighted", "least_busy", "fastest":
	default:
		return h.orderByHealth(ds, now)
	}
	if len(ds) < 2 {
		return ds
	}
	out := make([]*snapshot.Deployment, 0, len(ds))
	var cooling []*snapshot.Deployment
	for _, d := range ds {
		if h.cooling(d.ID, now) {
			cooling = append(cooling, d)
		} else {
			out = append(out, d)
		}
	}
	healthy := len(out)
	out = append(out, cooling...)
	for _, part := range [2][]*snapshot.Deployment{out[:healthy], out[healthy:]} {
		for i := 0; i < len(part); {
			j := i + 1
			for j < len(part) && part[j].Priority == part[i].Priority {
				j++
			}
			if j-i > 1 {
				orderTier(part[i:j], rt.Strategy, stream, now, intN, reg)
			}
			i = j
		}
	}
	return out
}

// orderTier reorders one tier in place.
func orderTier(t []*snapshot.Deployment, strategy string, stream bool, now time.Time,
	intN func(int) int, reg *backendRegistry) {
	switch strategy {
	case "weighted":
		orderWeighted(t, intN)
	case "least_busy":
		rs := ranks(t, reg)
		for i := range rs {
			rs[i].k = float64(rs[i].st.inFlight.Load())
		}
		shuffle(rs, intN) // equal counts in random order
		slices.SortStableFunc(rs, byKey)
		put(t, rs)
	case "fastest":
		orderFastest(t, stream, now, intN, reg)
	}
}

// orderWeighted draws backends with weight > 0 without replacement, each with
// probability weight / remaining weight; weight 0 ones follow in base order.
func orderWeighted(t []*snapshot.Deployment, intN func(int) int) {
	// Positive weights to the front, keeping base order on both sides.
	n := 0
	for i, d := range t {
		if d.Weight > 0 {
			copy(t[n+1:i+1], t[n:i])
			t[n] = d
			n++
		}
	}
	sum := 0
	for _, d := range t[:n] {
		sum += d.Weight
	}
	for i := 0; i < n-1; i++ {
		r, k := intN(sum), i
		for r >= t[k].Weight {
			r -= t[k].Weight
			k++
		}
		t[i], t[k] = t[k], t[i]
		sum -= t[i].Weight
	}
}

// orderFastest puts first one unsampled backend that is due a probe, then the
// sampled ones (those near the best in random order, the rest by estimate),
// then the other unsampled ones in random order.
func orderFastest(t []*snapshot.Deployment, stream bool, now time.Time, intN func(int) int, reg *backendRegistry) {
	c := latencyClass(stream)
	var known, unknown []ranked
	for _, r := range ranks(t, reg) {
		var ok bool
		if r.k, ok = r.st.estimate(stream, now); ok {
			known = append(known, r)
		} else {
			unknown = append(unknown, r)
		}
	}
	shuffle(unknown, intN)
	// The first one due in random order is a uniform pick among those due. The
	// swap claims it, so requests at the same moment don't all probe it.
	probe := -1
	for i, r := range unknown {
		if at, due := r.st.probeDue(c, now); due && r.st.probeAt[c].CompareAndSwap(at, now.UnixNano()) {
			probe = i
			break
		}
	}
	slices.SortFunc(known, byKey)
	band := 0
	for band < len(known) && known[band].k <= known[0].k*fastestBand {
		band++
	}
	shuffle(known[:band], intN)

	out := t[:0]
	if probe >= 0 {
		out = append(out, unknown[probe].d)
	}
	for _, r := range known {
		out = append(out, r.d)
	}
	for i, r := range unknown {
		if i != probe {
			out = append(out, r.d)
		}
	}
}

// ranked is a backend with its stats and a sort key.
type ranked struct {
	d  *snapshot.Deployment
	st *backendStats
	k  float64
}

func ranks(t []*snapshot.Deployment, reg *backendRegistry) []ranked {
	rs := make([]ranked, len(t))
	for i, d := range t {
		rs[i] = ranked{d: d, st: reg.get(d.ID)}
	}
	return rs
}

func byKey(a, b ranked) int { return cmp.Compare(a.k, b.k) }

func put(t []*snapshot.Deployment, rs []ranked) {
	for i, r := range rs {
		t[i] = r.d
	}
}

func shuffle[T any](s []T, intN func(int) int) {
	for i := len(s) - 1; i > 0; i-- {
		j := intN(i + 1)
		s[i], s[j] = s[j], s[i]
	}
}
