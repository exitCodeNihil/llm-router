//! Upstream cooldown (internal/gateway/health.go): a deployment that fails is
//! tried last for 30 s, doubling per consecutive failure up to 5 minutes, or for
//! as long as the upstream's Retry-After asks if that is longer. State lives
//! in atomics on an Arc each config version shares, so the hot path takes no
//! lock and a config reload doesn't forget who is down.
//!
//! The same record holds what the routing strategies read: requests in
//! flight, and how long the upstream takes to answer.

use std::collections::HashMap;
use std::sync::atomic::{AtomicI64, AtomicU32, AtomicU64, Ordering};
use std::sync::{Arc, Mutex, OnceLock};
use std::time::Duration;

use crate::now_ms;

const BASE: Duration = Duration::from_secs(30);
const MAX: Duration = Duration::from_secs(300);

/// A latency estimate older than this says nothing about the upstream now.
pub const FRESH_MS: i64 = 120_000;
/// How long an upstream without a fresh estimate waits between probes.
pub const PROBE_EVERY_MS: i64 = 10_000;
/// How long a probe that was picked may take to be sent. One that was not
/// sent by then, because its request was refused before any upstream was
/// tried, is given to another request.
pub const PROBE_GRACE_MS: i64 = 1_000;

/// No estimate yet: a NaN no sample can produce.
const NONE: u64 = u64::MAX;

pub struct Health {
    failures: AtomicU32,
    until_ms: AtomicI64,
    in_flight: AtomicU32,
    /// Per class (0 non-stream, 1 stream): the time to response headers in
    /// ms, an EWMA stored as f64 bits, and when it was last sampled.
    est: [AtomicU64; 2],
    sampled_ms: [AtomicI64; 2],
    probe_ms: [AtomicI64; 2],
    /// The last request sent: a probe is used once this reaches it.
    sent_ms: [AtomicI64; 2],
}

impl Default for Health {
    fn default() -> Health {
        Health {
            failures: AtomicU32::new(0),
            until_ms: AtomicI64::new(0),
            in_flight: AtomicU32::new(0),
            est: [AtomicU64::new(NONE), AtomicU64::new(NONE)],
            sampled_ms: Default::default(),
            probe_ms: Default::default(),
            sent_ms: Default::default(),
        }
    }
}

impl Health {
    pub fn cooling(&self, now_ms: i64) -> bool {
        self.until_ms.load(Ordering::Relaxed) > now_ms
    }

    pub fn ok(&self) {
        if self.failures.load(Ordering::Relaxed) != 0 {
            self.failures.store(0, Ordering::Relaxed);
            self.until_ms.store(0, Ordering::Relaxed);
        }
    }

    pub fn fail(&self, retry_after: Option<Duration>) {
        let n = self.failures.fetch_add(1, Ordering::Relaxed) + 1;
        let mut d = if n > 4 { MAX } else { (BASE * (1 << (n - 1))).min(MAX) };
        if let Some(ra) = retry_after
            && ra > d
        {
            d = ra;
        }
        self.until_ms.store(now_ms() + d.as_millis() as i64, Ordering::Relaxed);
    }

    /// Count an upstream attempt as in flight until the guard is dropped.
    pub fn busy(self: &Arc<Self>) -> Busy {
        self.in_flight.fetch_add(1, Ordering::Relaxed);
        Busy(self.clone())
    }

    pub fn in_flight(&self) -> u32 {
        self.in_flight.load(Ordering::Relaxed)
    }

    /// Record how long the upstream took to send its response headers.
    pub fn sample(&self, stream: bool, ms: f64, now_ms: i64) {
        let c = stream as usize;
        let _ = self.est[c].fetch_update(Ordering::Relaxed, Ordering::Relaxed, |old| {
            let next = if old == NONE { ms } else { 0.2 * ms + 0.8 * f64::from_bits(old) };
            Some(next.to_bits())
        });
        self.sampled_ms[c].store(now_ms, Ordering::Relaxed);
    }

    /// The latency estimate for a class, when its last sample is fresh.
    pub fn estimate(&self, stream: bool, now_ms: i64) -> Option<f64> {
        let c = stream as usize;
        let at = self.sampled_ms[c].load(Ordering::Relaxed);
        if at == 0 || now_ms - at > FRESH_MS {
            return None;
        }
        let bits = self.est[c].load(Ordering::Relaxed);
        (bits != NONE).then(|| f64::from_bits(bits))
    }

    /// Whether an upstream without a fresh estimate may be probed now.
    pub fn probe_due(&self, stream: bool, now_ms: i64) -> bool {
        self.due(stream, self.probe_ms[stream as usize].load(Ordering::Relaxed), now_ms)
    }

    fn due(&self, stream: bool, at: i64, now_ms: i64) -> bool {
        at == 0
            || now_ms - at > PROBE_EVERY_MS
            || (self.sent_ms[stream as usize].load(Ordering::Relaxed) < at && now_ms - at > PROBE_GRACE_MS)
    }

    /// A request is going out to the upstream.
    pub fn sent(&self, stream: bool, now_ms: i64) {
        self.sent_ms[stream as usize].store(now_ms, Ordering::Relaxed);
    }

    /// A 4xx answer, which is no latency sample. The next probe waits as long
    /// as an estimate would last, so an upstream that refuses every request
    /// (wrong key, unknown model) is not put first every ten seconds.
    pub fn refused(&self, stream: bool, now_ms: i64) {
        let at = now_ms + FRESH_MS - PROBE_EVERY_MS;
        self.probe_ms[stream as usize].store(at, Ordering::Relaxed);
        self.sent_ms[stream as usize].store(at, Ordering::Relaxed);
    }

    /// Take the probe that is due: false when another request took it first,
    /// so requests ordered at the same moment do not all probe one upstream.
    pub fn probed(&self, stream: bool, now_ms: i64) -> bool {
        let slot = &self.probe_ms[stream as usize];
        let at = slot.load(Ordering::Relaxed);
        self.due(stream, at, now_ms) && slot.compare_exchange(at, now_ms, Ordering::Relaxed, Ordering::Relaxed).is_ok()
    }
}

/// One upstream attempt in flight: given back exactly once, when dropped.
pub struct Busy(Arc<Health>);

impl Drop for Busy {
    fn drop(&mut self) {
        self.0.in_flight.fetch_sub(1, Ordering::Relaxed);
    }
}

fn registry() -> &'static Mutex<HashMap<String, Arc<Health>>> {
    static R: OnceLock<Mutex<HashMap<String, Arc<Health>>>> = OnceLock::new();
    R.get_or_init(Default::default)
}

/// The health record for a deployment id, shared across config versions.
pub fn get(id: &str) -> Arc<Health> {
    registry().lock().unwrap().entry(id.to_string()).or_default().clone()
}

/// Forget deployments no longer in the config.
pub fn retain(ids: &std::collections::HashSet<&str>) {
    registry().lock().unwrap().retain(|id, _| ids.contains(id.as_str()));
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn backoff_and_retry_after() {
        let h = Health::default();
        let now = now_ms();
        assert!(!h.cooling(now));
        h.fail(None);
        assert!(h.cooling(now + 29_000) && !h.cooling(now + 31_000));
        h.fail(None);
        assert!(h.cooling(now + 59_000));
        h.fail(Some(Duration::from_secs(3600)));
        assert!(h.cooling(now + 3_500_000));
        h.ok();
        assert!(!h.cooling(now));
    }

    // Test vector 9: the first sample sets the estimate, later ones move it a
    // fifth of the way; stream and non-stream are kept apart.
    #[test]
    fn latency_is_an_ewma_per_class() {
        let h = Health::default();
        let now = 1_000_000;
        assert_eq!(h.estimate(false, now), None);
        h.sample(false, 100.0, now);
        assert_eq!(h.estimate(false, now), Some(100.0));
        h.sample(false, 200.0, now);
        assert!((h.estimate(false, now).unwrap() - 120.0).abs() < 1e-9);
        assert_eq!(h.estimate(true, now), None, "a non-stream sample is no stream estimate");
        h.sample(true, 50.0, now);
        assert_eq!(h.estimate(true, now), Some(50.0));
        assert!((h.estimate(false, now).unwrap() - 120.0).abs() < 1e-9);
        // stale after two minutes
        assert!(h.estimate(false, now + FRESH_MS).is_some());
        assert_eq!(h.estimate(false, now + FRESH_MS + 1), None);
    }

    #[test]
    fn probes_are_spaced() {
        let h = Health::default();
        let now = 1_000_000;
        assert!(h.probe_due(false, now));
        assert!(h.probed(false, now));
        assert!(!h.probed(false, now), "taken once");
        h.sent(false, now);
        assert!(!h.probe_due(false, now + PROBE_EVERY_MS));
        assert!(h.probe_due(true, now), "per class");
        assert!(h.probe_due(false, now + PROBE_EVERY_MS + 1));
    }

    #[test]
    fn a_probe_never_sent_is_given_to_another_request() {
        let h = Health::default();
        let now = 1_000_000;
        assert!(h.probed(false, now));
        assert!(!h.probe_due(false, now + PROBE_GRACE_MS), "still time to send it");
        assert!(h.probed(false, now + PROBE_GRACE_MS + 1));
        h.sent(false, now + PROBE_GRACE_MS + 2);
        assert!(!h.probe_due(false, now + PROBE_GRACE_MS + 5_000), "sent: the usual wait");
    }

    #[test]
    fn a_refusal_delays_the_next_probe() {
        let h = Health::default();
        let now = 1_000_000;
        assert!(h.probed(false, now));
        h.sent(false, now);
        h.refused(false, now + 50);
        assert!(!h.probe_due(false, now + 50 + FRESH_MS));
        assert!(h.probe_due(false, now + 51 + FRESH_MS));
        assert!(h.probe_due(true, now), "per class");
    }

    #[test]
    fn busy_is_given_back_once() {
        let h = Arc::new(Health::default());
        let a = h.busy();
        let b = h.busy();
        assert_eq!(h.in_flight(), 2);
        drop(a);
        assert_eq!(h.in_flight(), 1);
        drop(b);
        assert_eq!(h.in_flight(), 0);
    }
}
