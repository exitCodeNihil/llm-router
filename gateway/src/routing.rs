//! The order a request tries a model's backends in (internal/gateway's
//! routing): healthy before cooling, lower tiers first, and inside a tier the
//! order the model's strategy picks. Computed once per request, before its
//! budget is reserved, so the reservation is priced from the backend tried
//! first.

use fastrand::Rng;

use crate::health::Health;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Strategy {
    /// The base order: by priority, then list price.
    Cheapest,
    /// At random, in proportion to each backend's weight.
    Weighted,
    /// The fewest requests in flight first.
    LeastBusy,
    /// The quickest to answer first, probing those without a recent sample.
    Fastest,
}

impl Strategy {
    pub fn parse(s: &str) -> Strategy {
        match s {
            "weighted" => Strategy::Weighted,
            "least_busy" => Strategy::LeastBusy,
            "fastest" => Strategy::Fastest,
            _ => Strategy::Cheapest,
        }
    }
}

/// How one model's requests are spread and retried (gwsync.Routing).
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct Routing {
    pub strategy: Strategy,
    pub failover: bool,
    /// 0 for no cap.
    pub max_attempts: u32,
}

impl Routing {
    pub const DEFAULT: Routing = Routing { strategy: Strategy::Cheapest, failover: true, max_attempts: 0 };

    /// How many upstream attempts a request may make.
    pub fn allowed(&self) -> usize {
        match (self.failover, self.max_attempts) {
            (false, _) => 1,
            (true, 0) => usize::MAX,
            (true, n) => n as usize,
        }
    }
}

impl Default for Routing {
    fn default() -> Routing {
        Routing::DEFAULT
    }
}

/// What ordering needs of a backend.
pub trait Backend {
    fn tier(&self) -> u32;
    fn weight(&self) -> u32;
    fn health(&self) -> &Health;
}

/// Backends in the order to try them: the model's own list when that is the
/// order, so the common case allocates nothing.
pub enum Order<'a, B> {
    Base(&'a [B]),
    Picked(Vec<&'a B>),
}

impl<'a, B> Order<'a, B> {
    pub fn len(&self) -> usize {
        match self {
            Order::Base(s) => s.len(),
            Order::Picked(v) => v.len(),
        }
    }

    pub fn is_empty(&self) -> bool {
        self.len() == 0
    }

    pub fn get(&self, i: usize) -> &'a B {
        match self {
            Order::Base(s) => &s[i],
            Order::Picked(v) => v[i],
        }
    }

    pub fn first(&self) -> Option<&'a B> {
        (!self.is_empty()).then(|| self.get(0))
    }

    pub fn iter(&self) -> impl Iterator<Item = &'a B> + '_ {
        (0..self.len()).map(|i| self.get(i))
    }
}

/// Order `ds`, given in base order with tiers ascending (`Config::build`
/// sorts them so), for a request of class `stream` at `now_ms`.
pub fn order<'a, B: Backend>(ds: &'a [B], r: Routing, stream: bool, now_ms: i64, rng: &mut Rng) -> Order<'a, B> {
    if ds.len() <= 1 {
        return Order::Base(ds);
    }
    let cooling = ds.iter().any(|d| d.health().cooling(now_ms));
    let arranged = r.strategy != Strategy::Cheapest && ds.windows(2).any(|w| w[0].tier() == w[1].tier());
    if !cooling && !arranged {
        return Order::Base(ds);
    }
    // One look at each backend's cooldown, so none is listed twice or left out
    // when one changes meanwhile.
    let mut out = Vec::with_capacity(ds.len());
    let mut cold = Vec::new();
    for d in ds {
        if d.health().cooling(now_ms) { cold.push(d) } else { out.push(d) }
    }
    let healthy = out.len();
    out.append(&mut cold);
    if arranged {
        let (warm, cold) = out.split_at_mut(healthy);
        for part in [warm, cold] {
            each_tier(part, |tier| match r.strategy {
                Strategy::Cheapest => {}
                Strategy::Weighted => weighted(tier, rng),
                Strategy::LeastBusy => least_busy(tier, rng),
                Strategy::Fastest => fastest(tier, stream, now_ms, rng),
            });
        }
    }
    Order::Picked(out)
}

/// Call `f` on each run of two or more backends of one tier.
fn each_tier<B: Backend>(mut rest: &mut [&B], mut f: impl FnMut(&mut [&B])) {
    while let Some(first) = rest.first() {
        let t = first.tier();
        let n = rest.iter().take_while(|d| d.tier() == t).count();
        let (tier, tail) = std::mem::take(&mut rest).split_at_mut(n);
        if n > 1 {
            f(tier);
        }
        rest = tail;
    }
}

/// Draw without replacement, each in proportion to its weight; weight 0 last,
/// in base order.
fn weighted<B: Backend>(tier: &mut [&B], rng: &mut Rng) {
    let mut total: u64 = tier.iter().map(|d| u64::from(d.weight())).sum();
    for k in 0..tier.len() {
        if total == 0 {
            break;
        }
        let mut x = rng.u64(0..total);
        let mut pick = k;
        for (j, d) in tier.iter().enumerate().skip(k) {
            let w = u64::from(d.weight());
            if x < w {
                pick = j;
                break;
            }
            x -= w;
        }
        total -= u64::from(tier[pick].weight());
        // moves the pick to k and keeps the rest in their order
        tier[k..=pick].rotate_right(1);
    }
}

/// Fewest in flight first, ties at random. The counts are read once: they
/// move while sorting.
fn least_busy<B: Backend>(tier: &mut [&B], rng: &mut Rng) {
    let mut keyed: Vec<((u32, u32), &B)> = tier.iter().map(|d| ((d.health().in_flight(), rng.u32(..)), *d)).collect();
    keyed.sort_unstable_by_key(|k| k.0);
    for (slot, (_, d)) in tier.iter_mut().zip(keyed) {
        *slot = d;
    }
}

/// One due probe of a backend without a fresh estimate first; then those
/// within 10% of the quickest at random, the other known ones quickest
/// first; then the rest of the unknown at random.
fn fastest<B: Backend>(tier: &mut [&B], stream: bool, now_ms: i64, rng: &mut Rng) {
    const PROBE: u8 = 0;
    const NEAR: u8 = 1;
    const KNOWN: u8 = 2;
    const UNKNOWN: u8 = 3;
    struct Keyed<'b, B> {
        group: u8,
        est: f64,
        r: u32,
        due: bool,
        d: &'b B,
    }
    let mut keyed: Vec<Keyed<B>> = tier
        .iter()
        .map(|d| {
            let h = d.health();
            let est = h.estimate(stream, now_ms);
            Keyed {
                group: if est.is_some() { KNOWN } else { UNKNOWN },
                est: est.unwrap_or(0.0),
                r: rng.u32(..),
                due: est.is_none() && h.probe_due(stream, now_ms),
                d: *d,
            }
        })
        .collect();
    let due = keyed.iter().filter(|k| k.due).count();
    if due > 0 {
        let n = rng.usize(0..due);
        if let Some(k) = keyed.iter_mut().filter(|k| k.due).nth(n)
            && k.d.health().probed(stream, now_ms)
        {
            k.group = PROBE;
        }
    }
    let best = keyed.iter().filter(|k| k.group == KNOWN).map(|k| k.est).fold(f64::INFINITY, f64::min);
    for k in keyed.iter_mut().filter(|k| k.group == KNOWN && k.est <= best * 1.10) {
        k.group = NEAR;
    }
    keyed.sort_unstable_by(|a, b| {
        a.group.cmp(&b.group).then_with(|| if a.group == KNOWN { a.est.total_cmp(&b.est) } else { a.r.cmp(&b.r) })
    });
    for (slot, k) in tier.iter_mut().zip(keyed) {
        *slot = k.d;
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::collections::{HashMap, HashSet};

    struct B {
        name: &'static str,
        tier: u32,
        weight: u32,
        health: std::sync::Arc<Health>,
    }

    impl Backend for B {
        fn tier(&self) -> u32 {
            self.tier
        }
        fn weight(&self) -> u32 {
            self.weight
        }
        fn health(&self) -> &Health {
            &self.health
        }
    }

    fn b(name: &'static str, tier: u32, weight: u32) -> B {
        B { name, tier, weight, health: Default::default() }
    }

    const NOW: i64 = 1_000_000_000;

    fn routing(strategy: Strategy) -> Routing {
        Routing { strategy, ..Routing::DEFAULT }
    }

    fn names(ds: &[B], r: Routing, rng: &mut Rng) -> Vec<&'static str> {
        names_at(ds, r, false, NOW, rng)
    }

    fn names_at(ds: &[B], r: Routing, stream: bool, now: i64, rng: &mut Rng) -> Vec<&'static str> {
        order(ds, r, stream, now, rng).iter().map(|d| d.name).collect()
    }

    /// How often each backend comes first in `n` orders.
    fn firsts(ds: &[B], r: Routing, n: usize, rng: &mut Rng) -> HashMap<&'static str, usize> {
        let mut m = HashMap::new();
        for _ in 0..n {
            *m.entry(names(ds, r, rng)[0]).or_default() += 1;
        }
        m
    }

    fn share(m: &HashMap<&str, usize>, name: &str, n: usize) -> f64 {
        *m.get(name).unwrap_or(&0) as f64 / n as f64
    }

    const ALL: [Strategy; 4] = [Strategy::Cheapest, Strategy::Weighted, Strategy::LeastBusy, Strategy::Fastest];

    // Vector 1: a lower tier always comes first while healthy; cooling
    // backends go last whatever their tier.
    #[test]
    fn tiers_then_cooling() {
        let mut rng = Rng::with_seed(1);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 1, 1)];
        for s in ALL {
            for _ in 0..200 {
                assert_eq!(names(&ds, routing(s), &mut rng)[2], "C", "{s:?}");
            }
        }
        ds[0].health.fail(None);
        for s in ALL {
            assert_eq!(names_at(&ds, routing(s), false, crate::now_ms(), &mut rng), ["B", "C", "A"], "{s:?}");
        }
    }

    // Vector 2.
    #[test]
    fn cheapest_is_the_base_order() {
        let mut rng = Rng::with_seed(2);
        let ds = [b("A", 0, 5), b("B", 0, 1), b("C", 0, 0), b("D", 1, 9)];
        assert!(matches!(order(&ds, Routing::DEFAULT, false, NOW, &mut rng), Order::Base(_)));
        assert_eq!(names(&ds, Routing::DEFAULT, &mut rng), ["A", "B", "C", "D"]);
    }

    #[test]
    fn one_backend_is_its_own_order() {
        let mut rng = Rng::with_seed(3);
        let ds = [b("A", 0, 0)];
        for s in ALL {
            assert!(matches!(order(&ds, routing(s), false, NOW, &mut rng), Order::Base(_)));
        }
        let none: [B; 0] = [];
        assert!(order(&none, Routing::DEFAULT, false, NOW, &mut rng).first().is_none());
    }

    // Vector 3.
    #[test]
    fn weighted_follows_the_weights() {
        let mut rng = Rng::with_seed(4);
        let n = 100_000;
        let ds = [b("A", 0, 70), b("B", 0, 30)];
        let m = firsts(&ds, routing(Strategy::Weighted), n, &mut rng);
        assert!((share(&m, "A", n) - 0.70).abs() < 0.02, "{m:?}");

        let ds = [b("A", 0, 70), b("C", 0, 0), b("B", 0, 30)];
        for _ in 0..10_000 {
            assert_eq!(names(&ds, routing(Strategy::Weighted), &mut rng)[2], "C");
        }
        // weight 0 only: the base order
        let ds = [b("A", 0, 0), b("B", 0, 0), b("C", 0, 0)];
        assert_eq!(names(&ds, routing(Strategy::Weighted), &mut rng), ["A", "B", "C"]);
    }

    // Vector 4.
    #[test]
    fn equal_weights_are_uniform_and_reach_every_permutation() {
        let mut rng = Rng::with_seed(5);
        let n = 100_000;
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 0, 1)];
        let mut first = HashMap::new();
        let mut perms = HashSet::new();
        for _ in 0..n {
            let o = names(&ds, routing(Strategy::Weighted), &mut rng);
            *first.entry(o[0]).or_insert(0usize) += 1;
            perms.insert(o);
        }
        for name in ["A", "B", "C"] {
            assert!((share(&first, name, n) - 1.0 / 3.0).abs() < 0.02, "{first:?}");
        }
        assert_eq!(perms.len(), 6);
    }

    // Vector 5.
    #[test]
    fn least_busy_prefers_the_idle() {
        let mut rng = Rng::with_seed(6);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 0, 1)];
        let held: Vec<_> = [(0, 3), (1, 1), (2, 1)]
            .iter()
            .flat_map(|&(i, n)| (0..n).map(move |_| i))
            .map(|i| ds[i].health.busy())
            .collect();
        let n = 10_000;
        let mut first = HashMap::new();
        for _ in 0..n {
            let o = names(&ds, routing(Strategy::LeastBusy), &mut rng);
            assert_eq!(o[2], "A");
            *first.entry(o[0]).or_insert(0usize) += 1;
        }
        assert!((share(&first, "B", n) - 0.5).abs() < 0.03, "{first:?}");
        drop(held);
        assert!(ds.iter().all(|d| d.health.in_flight() == 0));
    }

    // Vector 7.
    #[test]
    fn fastest_prefers_the_quickest() {
        let mut rng = Rng::with_seed(7);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 0, 1)];
        for (d, ms) in ds.iter().zip([100.0, 105.0, 300.0]) {
            d.health.sample(false, ms, NOW);
        }
        let n = 10_000;
        let mut first = HashMap::new();
        for _ in 0..n {
            let o = names(&ds, routing(Strategy::Fastest), &mut rng);
            assert_eq!(o[2], "C");
            *first.entry(o[0]).or_insert(0usize) += 1;
        }
        assert!((share(&first, "A", n) - 0.5).abs() < 0.03, "{first:?}");

        let ds = [b("B", 0, 1), b("A", 0, 1)];
        ds[0].health.sample(false, 200.0, NOW);
        ds[1].health.sample(false, 100.0, NOW);
        for _ in 0..1000 {
            assert_eq!(names(&ds, routing(Strategy::Fastest), &mut rng), ["A", "B"]);
        }
        // a stream request has no estimate for either: no order between them
        // beyond probing
        assert_eq!(names_at(&ds, routing(Strategy::Fastest), true, NOW, &mut rng).len(), 2);
    }

    // Vector 8: an unknown backend is probed once, then waits 10 s unless a
    // sample comes in; a stale estimate is unknown.
    #[test]
    fn fastest_probes_the_unknown() {
        let mut rng = Rng::with_seed(8);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 0, 1)];
        ds[0].health.sample(false, 100.0, NOW);
        ds[2].health.sample(false, 300.0, NOW);
        let r = routing(Strategy::Fastest);
        assert_eq!(names(&ds, r, &mut rng), ["B", "A", "C"]);
        ds[1].health.sent(false, NOW);
        for t in (1..=10).map(|s| NOW + s * 1000) {
            assert_eq!(names_at(&ds, r, false, t, &mut rng), ["A", "C", "B"], "at +{}ms", t - NOW);
        }
        assert_eq!(names_at(&ds, r, false, NOW + 10_001, &mut rng)[0], "B", "probed again after 10 s");
        // with a sample it is known: 50 ms beats A
        ds[1].health.sample(false, 50.0, NOW + 10_002);
        for _ in 0..100 {
            assert_eq!(names_at(&ds, r, false, NOW + 10_003, &mut rng), ["B", "A", "C"]);
        }

        // older than 120 s: unknown again, and probed
        let ds = [b("A", 0, 1), b("B", 0, 1)];
        ds[0].health.sample(false, 100.0, NOW);
        ds[1].health.sample(false, 10.0, NOW - 120_001);
        assert_eq!(names(&ds, r, &mut rng), ["B", "A"], "probe first");
        assert_eq!(names_at(&ds, r, false, NOW + 1, &mut rng), ["A", "B"], "then known before unknown");
    }

    // Two unknown backends due for a probe: one is probed, the other waits
    // with the unknown.
    #[test]
    fn fastest_probes_one_at_a_time() {
        let mut rng = Rng::with_seed(9);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 0, 1)];
        ds[0].health.sample(false, 100.0, NOW);
        let r = routing(Strategy::Fastest);
        let o = names(&ds, r, &mut rng);
        assert_eq!(o[1], "A");
        let o2 = names(&ds, r, &mut rng);
        assert_eq!(o2[1], "A");
        assert_ne!(o[0], o2[0], "the other one is probed next");
        assert_eq!(names(&ds, r, &mut rng)[0], "A", "both probed: the known one first");
    }

    #[test]
    fn strategies_order_inside_each_tier() {
        let mut rng = Rng::with_seed(10);
        let ds = [b("A", 0, 1), b("B", 0, 1), b("C", 1, 1), b("D", 1, 1), b("E", 2, 1)];
        let mut seen = HashSet::new();
        for _ in 0..1000 {
            let o = names(&ds, routing(Strategy::Weighted), &mut rng);
            let mut tier0 = o[..2].to_vec();
            let mut tier1 = o[2..4].to_vec();
            tier0.sort();
            tier1.sort();
            assert_eq!((tier0, tier1), (vec!["A", "B"], vec!["C", "D"]));
            assert_eq!(o[4], "E");
            seen.insert(o);
        }
        assert_eq!(seen.len(), 4);
    }

    #[test]
    fn attempts_allowed() {
        assert_eq!(Routing::DEFAULT.allowed(), usize::MAX);
        assert_eq!(Routing { failover: false, max_attempts: 3, ..Routing::DEFAULT }.allowed(), 1);
        assert_eq!(Routing { max_attempts: 2, ..Routing::DEFAULT }.allowed(), 2);
        assert_eq!(Strategy::parse("least_busy"), Strategy::LeastBusy);
        assert_eq!(Strategy::parse("something-new"), Strategy::Cheapest);
    }
}
