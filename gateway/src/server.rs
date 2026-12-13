//! The /v1 data plane (internal/gateway): auth, limits, routing with failover,
//! and the OpenAI and Anthropic surfaces, plus /healthz, /livez and /metrics.

// Handlers return an error response as Err, which is a large value; it only
// moves on the refusal paths.
#![allow(clippy::result_large_err)]

use std::borrow::Cow;
use std::cell::RefCell;
use std::convert::Infallible;
use std::net::IpAddr;
use std::sync::Arc;
use std::sync::atomic::{AtomicBool, AtomicI64, AtomicU64, Ordering};
use std::time::{Duration, Instant};

use arc_swap::ArcSwapOption;
use bytes::Bytes;
use fastrand::Rng;
use http::{HeaderMap, HeaderValue, Method, Request, Response, StatusCode, header};
use http_body_util::{BodyExt, Full, Limited};
use hyper::body::Incoming;
use hyper::service::service_fn;
use hyper_rustls::HttpsConnector;
use hyper_util::client::legacy::Client;
use hyper_util::client::legacy::connect::HttpConnector;
use hyper_util::rt::{TokioExecutor, TokioIo, TokioTimer};
use hyper_util::server::conn::auto;
use hyper_util::server::graceful::GracefulShutdown;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::body::{Body, InFlight, Sse};
use crate::config::{AuthMode, Config, Deployment, Flavor, Key};
use crate::health::Busy;
use crate::metrics::{self, Attempt, Route};
use crate::routing::{self, Order, Routing, Strategy};
use crate::telemetry::{self, Trace};
use crate::translate::{self, BadRequest, SseTransform};
use crate::upstream::{self, BuildError, Inbound};
use crate::usage::Emit;
use crate::{limits, now_ms};

const MAX_BODY: usize = 10 << 20;

pub struct State {
    pub config: ArcSwapOption<Config>,
    /// Ready once a config is loaded and budgets can be enforced: after the
    /// first sync, or at once when the config came from the state directory
    /// (budgets then run on the saved spend, or are refused until the first
    /// sync when none was saved).
    pub ready: Readiness,
    pub draining: AtomicBool,
    pub max_in_flight: i64,
}

impl State {
    pub fn is_ready(&self) -> bool {
        self.ready.get() && !self.draining.load(Ordering::Relaxed)
    }
}

/// Whether the gateway may serve, as its dealings with the control plane
/// leave it.
pub struct Readiness {
    ready: AtomicBool,
    /// The control plane has refused this gateway's join for long enough that
    /// it dropped its config; cleared by the next join that succeeds.
    pub refused: AtomicBool,
    epoch: Instant,
    /// When the control plane last answered a config poll with 200 or 304,
    /// in milliseconds after `epoch`: negative for a config from the state
    /// directory, confirmed before this process started.
    config_ok_ms: AtomicI64,
    /// LLMR_MAX_CONFIG_AGE in milliseconds; 0 is off.
    max_config_age_ms: AtomicU64,
}

const NEVER: i64 = i64::MIN;

impl Default for Readiness {
    fn default() -> Readiness {
        Readiness {
            ready: AtomicBool::new(false),
            refused: AtomicBool::new(false),
            epoch: Instant::now(),
            config_ok_ms: AtomicI64::new(NEVER),
            max_config_age_ms: AtomicU64::new(0),
        }
    }
}

impl Readiness {
    pub fn get(&self) -> bool {
        self.ready.load(Ordering::Relaxed)
    }

    pub fn set(&self, ready: bool) {
        self.ready.store(ready, Ordering::Relaxed);
    }

    fn now_ms(&self) -> i64 {
        self.epoch.elapsed().as_millis() as i64
    }

    /// The control plane answered a config poll.
    pub fn config_ok(&self) {
        self.config_ok_ms.store(self.now_ms(), Ordering::Relaxed);
    }

    /// The config in use was last confirmed `age` ago.
    pub fn config_ok_ago(&self, age: Duration) {
        self.config_ok_ms.store(self.now_ms() - age.as_millis() as i64, Ordering::Relaxed);
    }

    /// Time since the control plane last answered a config poll; None before
    /// the first.
    pub fn config_age(&self) -> Option<Duration> {
        match self.config_ok_ms.load(Ordering::Relaxed) {
            NEVER => None,
            at => Some(Duration::from_millis((self.now_ms() - at).max(0) as u64)),
        }
    }

    pub fn max_config_age(&self) -> Option<Duration> {
        match self.max_config_age_ms.load(Ordering::Relaxed) {
            0 => None,
            ms => Some(Duration::from_millis(ms)),
        }
    }

    pub fn set_max_config_age(&self, max: Option<Duration>) {
        self.max_config_age_ms.store(max.map_or(0, |d| d.as_millis() as u64), Ordering::Relaxed);
    }

    /// The config is older than LLMR_MAX_CONFIG_AGE allows.
    pub fn stale(&self) -> bool {
        match (self.max_config_age(), self.config_age()) {
            (Some(max), Some(age)) => age > max,
            _ => false,
        }
    }
}

/// Serves `listener` until `shutdown` resolves, then drains: reports not
/// ready, stops accepting, and asks every connection to close once its
/// current request is done. An idle keep-alive connection closes at once, so
/// a client holding one opens a new connection, which reaches another
/// gateway, instead of sending this one requests until the drain runs out and
/// they are cut off. Returns once every connection is closed and no request
/// is in flight, or after `drain`.
pub async fn run(
    listener: tokio::net::TcpListener,
    st: &'static State,
    shutdown: impl Future<Output = ()>,
    drain: Duration,
) {
    let mut builder = auto::Builder::new(TokioExecutor::new());
    builder.http1().timer(TokioTimer::new()).header_read_timeout(Duration::from_secs(10));
    builder.http2().timer(TokioTimer::new());
    let builder = Arc::new(builder);
    let graceful = GracefulShutdown::new();
    tokio::pin!(shutdown);
    loop {
        tokio::select! {
            accepted = listener.accept() => {
                let Ok((stream, peer)) = accepted else { continue };
                let _ = stream.set_nodelay(true);
                let builder = builder.clone();
                let watcher = graceful.watcher();
                let conn = metrics::Connection::open();
                tokio::spawn(async move {
                    let _conn = conn;
                    let svc = service_fn(move |req| handle_from(st, req, Some(peer.ip())));
                    let _ = watcher.watch(builder.serve_connection(TokioIo::new(stream), svc)).await;
                });
            }
            _ = &mut shutdown => break,
        }
    }
    st.draining.store(true, Ordering::Relaxed);
    drop(listener);
    let deadline = Instant::now() + drain;
    let _ = tokio::time::timeout_at(deadline.into(), graceful.shutdown()).await;
    while metrics::IN_FLIGHT.load(Ordering::Relaxed) > 0 && Instant::now() < deadline {
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
}

pub type HttpsClient = Client<HttpsConnector<HttpConnector<crate::dns::Resolver>>, Full<Bytes>>;

/// An HTTP client with its own connection pool, for the control plane or for
/// one worker thread's upstream calls.
pub fn https_client(pool: usize) -> HttpsClient {
    let mut http = HttpConnector::new_with_resolver(crate::dns::Resolver::default());
    http.set_nodelay(true);
    http.set_connect_timeout(Some(Duration::from_secs(5)));
    http.enforce_http(false);
    let https = hyper_rustls::HttpsConnectorBuilder::new()
        .with_native_roots()
        .unwrap_or_else(|_| {
            hyper_rustls::HttpsConnectorBuilder::new().with_tls_config(
                rustls::ClientConfig::builder()
                    .with_root_certificates(rustls::RootCertStore::empty())
                    .with_no_client_auth(),
            )
        })
        .https_or_http()
        .enable_http1()
        .enable_http2()
        .wrap_connector(http);
    Client::builder(TokioExecutor::new())
        .pool_idle_timeout(Duration::from_secs(90))
        .pool_max_idle_per_host(pool)
        .build(https)
}

/// Idle upstream connections a worker keeps per host. A burst opens as many as
/// it needs; afterwards only this many wait for reuse, not thousands for 90 s.
const MAX_IDLE_UPSTREAM: usize = 256;

thread_local! {
    // One pool per worker: a shared pool is one lock every request takes.
    static UPSTREAM: RefCell<Option<HttpsClient>> = const { RefCell::new(None) };
}

pub(crate) fn upstream_client() -> HttpsClient {
    UPSTREAM.with(|c| c.borrow_mut().get_or_insert_with(|| https_client(MAX_IDLE_UPSTREAM)).clone())
}

pub async fn handle(st: &'static State, req: Request<Incoming>) -> Result<Response<Body>, Infallible> {
    handle_from(st, req, None).await
}

/// As `handle`, for a request from the connection whose other end is `peer`.
pub async fn handle_from(
    st: &'static State,
    req: Request<Incoming>,
    peer: Option<IpAddr>,
) -> Result<Response<Body>, Infallible> {
    let (slot, n) = InFlight::take();
    let route = route_of(req.method(), req.uri().path());
    // Probes and the scrape are answered however busy the gateway is: a
    // refused liveness probe would have it restarted with every request in
    // flight, and a refused scrape hides the overload from its own alert.
    let ops = matches!(req.uri().path(), "/livez" | "/healthz" | "/metrics");
    let resp = if n > st.max_in_flight && !ops {
        metrics::SHED.fetch_add(1, Ordering::Relaxed);
        let mut r = oai_error(
            StatusCode::SERVICE_UNAVAILABLE,
            "server_error",
            "overloaded",
            "too many requests in flight; retry shortly",
        );
        r.headers_mut().insert(header::RETRY_AFTER, HeaderValue::from_static("1"));
        r
    } else {
        dispatch(st, req, peer).await
    };
    metrics::request(route, resp.status().as_u16());
    let (parts, body) = resp.into_parts();
    Ok(Response::from_parts(parts, body.holding(slot)))
}

fn route_of(m: &Method, path: &str) -> Route {
    match (m, path) {
        (&Method::POST, "/v1/chat/completions") => Route::Chat,
        (&Method::POST, "/v1/completions") => Route::Completions,
        (&Method::POST, "/v1/embeddings") => Route::Embeddings,
        (&Method::POST, "/v1/messages") => Route::Messages,
        (&Method::GET, "/v1/models") => Route::Models,
        (&Method::POST, "/v1/messages/count_tokens") => Route::CountTokens,
        _ => Route::Other,
    }
}

async fn dispatch(st: &'static State, req: Request<Incoming>, peer: Option<IpAddr>) -> Response<Body> {
    let path = req.uri().path();
    match (req.method(), path) {
        (&Method::GET, "/healthz") => {
            if !st.is_ready() {
                text(StatusCode::SERVICE_UNAVAILABLE, "starting")
            } else if st.ready.stale() {
                text(StatusCode::SERVICE_UNAVAILABLE, "config stale")
            } else {
                text(StatusCode::OK, "ok")
            }
        }
        (&Method::GET, "/livez") => text(StatusCode::OK, "ok"),
        (&Method::GET, "/metrics") => {
            let age = st.ready.config_age().map_or(0, |d| d.as_secs());
            metrics::CONFIG_AGE_SECONDS.store(age as i64, Ordering::Relaxed);
            metrics::CONFIG_STALE.store(st.ready.stale() as i64, Ordering::Relaxed);
            metrics::REFUSED.store(st.ready.refused.load(Ordering::Relaxed) as i64, Ordering::Relaxed);
            let body = metrics::render(
                st.is_ready(),
                crate::usage::queued(),
                crate::usage::capacity(),
                crate::usage::DROPPED.load(Ordering::Relaxed),
            );
            let mut r = Response::new(Body::full(body));
            r.headers_mut().insert(header::CONTENT_TYPE, HeaderValue::from_static("text/plain; version=0.0.4"));
            r
        }
        (
            _,
            "/v1/chat/completions"
            | "/v1/completions"
            | "/v1/embeddings"
            | "/v1/models"
            | "/v1/messages"
            | "/v1/messages/count_tokens",
        ) => {
            if st.ready.refused.load(Ordering::Relaxed) {
                return unavailable(
                    "gateway_refused",
                    "the control plane refused this gateway: its group was deleted or its join token replaced",
                    30,
                );
            }
            let Some(cfg) = st.config.load_full() else {
                return oai_error(
                    StatusCode::SERVICE_UNAVAILABLE,
                    "server_error",
                    "starting_up",
                    "gateway has no config snapshot yet",
                );
            };
            if st.ready.stale() {
                return unavailable(
                    "config_stale",
                    "the control plane has not confirmed this gateway's config for longer than it is allowed to serve",
                    5,
                );
            }
            let (caller, inbound) = match authenticate(&cfg, req.headers()) {
                Ok(v) => v,
                Err(r) => return r,
            };
            let key = match caller {
                Caller::Key(key) => key,
                Caller::Token(token) => match crate::cloud::jwt::identities().authenticate(&cfg, &token).await {
                    Ok(key) => key,
                    Err(e) => return auth_error(&format!("invalid identity token: {e}")),
                },
            };
            // Every authenticated response names its trace, so a caller can
            // find it whether or not it sent a traceparent.
            let trace = Trace::read(req.headers());
            let client_ip = crate::clientip::of(peer, req.headers());
            let mut resp = serve(cfg, key, inbound, req, trace, client_ip).await;
            if let Ok(v) = HeaderValue::from_bytes(&trace.hex()) {
                resp.headers_mut().insert("x-llmr-trace-id", v);
            }
            resp
        }
        _ => not_found(),
    }
}

async fn serve(
    cfg: Arc<Config>,
    key: Arc<Key>,
    inbound: Inbound,
    req: Request<Incoming>,
    trace: Trace,
    client_ip: Option<Box<str>>,
) -> Response<Body> {
    let path = req.uri().path();
    let route = route_of(req.method(), path);
    let rq = Rq { trace, operation: telemetry::operation(path), client_ip };
    match route {
        // These check their limits themselves: a look before the body is
        // read, so a key over its limits costs nothing more, and the real
        // check once the body says which model, when what the request may
        // cost is held against its budgets.
        Route::Chat => proxy_openai(cfg, key, inbound, req, "/chat/completions", rq).await,
        Route::Completions => proxy_openai(cfg, key, inbound, req, "/completions", rq).await,
        Route::Embeddings => proxy_openai(cfg, key, inbound, req, "/embeddings", rq).await,
        Route::Messages => proxy_anthropic(cfg, key, inbound, req, rq).await,
        Route::Models | Route::CountTokens | Route::Other => {
            if let Err(d) = limits::check(&key) {
                return denied(&cfg, &key, String::new(), false, &rq, d);
            }
            match route {
                Route::Models => models(&cfg, &key, &inbound),
                Route::CountTokens => count_tokens(req).await,
                _ => not_found(),
            }
        }
    }
}

/// The answer to a request a budget or rate limit refuses. Recorded, so "how
/// often is this key throttled" has an answer.
fn denied(
    cfg: &Arc<Config>,
    key: &Arc<Key>,
    model: String,
    stream: bool,
    rq: &Rq,
    d: limits::Denial,
) -> Response<Body> {
    metrics::denial(d.code);
    let mut r = oai_error(StatusCode::TOO_MANY_REQUESTS, "insufficient_quota", d.code, &d.message);
    if let Some(s) = d.retry_after_s {
        r.headers_mut().insert(header::RETRY_AFTER, HeaderValue::from(s));
    }
    emit(cfg, key, model, stream, rq).send(429, d.code, Default::default(), 0);
    r
}

/// The answer to a request that ends on its body: unreadable, not JSON, no
/// model. Its limits were only looked at so far (`limits::peek`), so it takes
/// its rate-limit slot here: such requests are throttled like any other.
fn bad_body(key: &Key, r: Response<Body>) -> Response<Body> {
    limits::count_request(key);
    r
}

/// Admit a request for a model: hold what it is expected to cost against its
/// key's budgets, then take its rate-limit slot. In that order, so a request
/// a budget refuses uses no slot. The reservation lives in the request's
/// `Emit` from here on, and is given back when that sends its event or is
/// dropped.
fn admit(
    cfg: &Arc<Config>,
    key: &Arc<Key>,
    first: Option<&Arc<Deployment>>,
    p: &Parsed,
    body: &[u8],
    output: bool,
    rq: &Rq,
) -> Result<limits::Reservation, Response<Body>> {
    // Priced as the deployment tried first would bill it; a model that
    // resolves to nothing costs nothing.
    let expected = match first {
        Some(d) if limits::budgeted(key) => crate::usage::expected_cost(cfg, d, body, max_tokens(body), output),
        _ => 0.0,
    };
    limits::admit(key, expected)
        .and_then(|held| limits::take_rates(key).map(|()| held))
        .map_err(|d| denied(cfg, key, p.model.clone(), p.stream, rq, d))
}

/// The most output tokens a request allows: max_completion_tokens, else
/// max_tokens, the last of each as the upstream reads it.
fn max_tokens(body: &[u8]) -> Option<u64> {
    #[derive(Default)]
    struct Caps {
        max_tokens: Option<u64>,
        max_completion_tokens: Option<u64>,
    }
    impl<'de> Deserialize<'de> for Caps {
        fn deserialize<D: serde::Deserializer<'de>>(d: D) -> Result<Self, D::Error> {
            struct V;
            impl<'de> serde::de::Visitor<'de> for V {
                type Value = Caps;
                fn expecting(&self, f: &mut std::fmt::Formatter) -> std::fmt::Result {
                    f.write_str("an object")
                }
                fn visit_map<M: serde::de::MapAccess<'de>>(self, mut m: M) -> Result<Caps, M::Error> {
                    // A cap that is not a whole number is no cap here.
                    let cap = |v: serde_json::Value| v.as_u64();
                    let mut c = Caps::default();
                    while let Some(k) = m.next_key::<Cow<str>>()? {
                        match k.as_ref() {
                            "max_tokens" => c.max_tokens = cap(m.next_value()?),
                            "max_completion_tokens" => c.max_completion_tokens = cap(m.next_value()?),
                            _ => {
                                m.next_value::<serde::de::IgnoredAny>()?;
                            }
                        }
                    }
                    Ok(c)
                }
            }
            d.deserialize_map(V)
        }
    }
    let c: Caps = serde_json::from_slice(body).ok()?;
    c.max_completion_tokens.or(c.max_tokens)
}

/// A request's trace and operation, for its usage event.
struct Rq {
    trace: Trace,
    operation: telemetry::Operation,
    /// The client's address, when the gateway records it.
    client_ip: Option<Box<str>>,
}

/// Who a request says it is: a gateway key, resolved, or an identity token,
/// which needs verifying.
enum Caller {
    Key(Arc<Key>),
    Token(String),
}

/// Resolve the caller (gateway.authenticate): X-Llmr-Key first, so a
/// pass-through client can keep Authorization for its own upstream token, then
/// Authorization, then x-api-key.
fn authenticate(cfg: &Config, h: &HeaderMap) -> Result<(Caller, Inbound), Response<Body>> {
    let header_str = |name: &str| h.get(name).and_then(|v| v.to_str().ok()).filter(|s| !s.is_empty());
    let mut via_authz = false;
    let token = match header_str("x-llmr-key") {
        Some(t) => t,
        None => match header_str("authorization").map(|a| a.strip_prefix("Bearer ").unwrap_or(a)) {
            Some(t) if !t.is_empty() => {
                via_authz = true;
                t
            }
            _ => match header_str("x-api-key") {
                Some(t) => t,
                None => return Err(auth_error("missing API key: send Authorization, x-api-key, or X-Llmr-Key")),
            },
        },
    };
    // A key first, whatever its form: one created with a custom value has no
    // llmr_ prefix and may even look like an identity token.
    let digest = ring::digest::digest(&ring::digest::SHA256, token.as_bytes());
    let mut hash = [0u8; 32];
    hash.copy_from_slice(digest.as_ref());
    let key = cfg.keys.get(&hash).filter(|k| k.expires_at == 0 || now_ms() / 1000 <= k.expires_at);
    let caller = match key {
        Some(k) => Some(Caller::Key(k.clone())),
        None if !token.starts_with("llmr_") && token.bytes().filter(|&b| b == b'.').count() == 2 => {
            Some(Caller::Token(token.to_string()))
        }
        None => None,
    };
    let Some(caller) = caller else { return Err(auth_error("invalid API key")) };
    let inbound = Inbound {
        // Only when it wasn't the gateway key: that must never travel upstream.
        authorization: if via_authz { None } else { h.get(header::AUTHORIZATION).cloned() },
        anthropic_beta: h.get("anthropic-beta").cloned(),
    };
    Ok((caller, inbound))
}

fn emit(cfg: &Arc<Config>, key: &Arc<Key>, model: String, stream: bool, rq: &Rq) -> Emit {
    let request_id = format!("req_{:016x}", fastrand::u64(..));
    let verdict = telemetry::decide(&cfg.telemetry, cfg.data_rule, key, &request_id);
    Emit {
        cfg: cfg.clone(),
        key: key.clone(),
        model,
        request_id,
        stream,
        start: Instant::now(),
        // The control plane's clock, so a gateway's own skew can't move usage
        // into another day or month.
        ts_ms: limits::cp_now_ms(),
        deployment: None,
        attempts: 0,
        trace: rq.trace,
        operation: rq.operation,
        verdict,
        content: None,
        output: Default::default(),
        reserved: Default::default(),
        budget: Default::default(),
        client_ip: rq.client_ip.clone(),
    }
}

/// The few fields the router reads from a request body. Everything else is
/// passed through untouched, and a duplicate "model" is refused rather than
/// letting the allowlist check one name and the upstream read another.
#[derive(Deserialize)]
struct Peek<'a> {
    #[serde(borrow)]
    model: Option<&'a RawValue>,
    #[serde(borrow)]
    stream: Option<&'a RawValue>,
    #[serde(borrow)]
    stream_options: Option<&'a RawValue>,
}

struct Parsed<'a> {
    model: String,
    model_raw: Option<&'a RawValue>,
    stream: bool,
    include_usage: bool,
    stream_options: Option<&'a RawValue>,
}

fn peek(body: &[u8]) -> Result<Parsed<'_>, String> {
    let p: Peek = serde_json::from_slice(body).map_err(|e| format!("invalid JSON body: {e}"))?;
    let model = match p.model {
        Some(raw) => {
            serde_json::from_str::<Cow<str>>(raw.get()).map_err(|e| format!("invalid model field: {e}"))?.into_owned()
        }
        None => String::new(),
    };
    let stream = p.stream.is_some_and(|s| s.get() == "true");
    #[derive(Deserialize)]
    struct Opts {
        include_usage: Option<bool>,
    }
    let include_usage = p
        .stream_options
        .and_then(|o| serde_json::from_str::<Opts>(o.get()).ok())
        .and_then(|o| o.include_usage)
        .unwrap_or(false);
    Ok(Parsed { model, model_raw: p.model, stream, include_usage, stream_options: p.stream_options })
}

/// The request body for an upstream: the original bytes with the model name
/// replaced and, when asked, stream usage turned on. Spliced, not re-encoded:
/// a large prompt is copied once at most, and not at all when nothing changes.
fn splice(body: &Bytes, p: &Parsed, upstream: &str, inject_usage: bool) -> Bytes {
    let base = body.as_ptr() as usize;
    let mut edits: Vec<(usize, usize, Vec<u8>)> = Vec::new();
    if let Some(raw) = p.model_raw {
        let start = raw.get().as_ptr() as usize - base;
        if p.model != upstream {
            edits.push((start, start + raw.get().len(), serde_json::to_vec(upstream).unwrap_or_default()));
        }
    }
    if inject_usage {
        match p.stream_options {
            Some(raw) => {
                let start = raw.get().as_ptr() as usize - base;
                let mut opts: serde_json::Map<String, serde_json::Value> =
                    serde_json::from_str(raw.get()).unwrap_or_default();
                opts.insert("include_usage".into(), serde_json::Value::Bool(true));
                edits.push((start, start + raw.get().len(), serde_json::to_vec(&opts).unwrap_or_default()));
            }
            None => {
                // before the closing brace of the top-level object
                if let Some(end) = body.iter().rposition(|&c| c == b'}') {
                    let empty = body[..end].iter().rev().find(|c| !c.is_ascii_whitespace()) == Some(&b'{');
                    let ins: &[u8] = if empty {
                        br#""stream_options":{"include_usage":true}"#
                    } else {
                        br#","stream_options":{"include_usage":true}"#
                    };
                    edits.push((end, end, ins.to_vec()));
                }
            }
        }
    }
    if edits.is_empty() {
        return body.clone();
    }
    edits.sort_by_key(|e| e.0);
    let mut out = Vec::with_capacity(body.len() + 64);
    let mut at = 0;
    for (start, end, rep) in edits {
        out.extend_from_slice(&body[at..start]);
        out.extend_from_slice(&rep);
        at = end;
    }
    out.extend_from_slice(&body[at..]);
    out.into()
}

async fn read_body(req: Request<Incoming>) -> Result<Bytes, Response<Body>> {
    match Limited::new(req.into_body(), MAX_BODY).collect().await {
        Ok(b) => Ok(b.to_bytes()),
        Err(e) if e.downcast_ref::<http_body_util::LengthLimitError>().is_some() => Err(oai_error(
            StatusCode::PAYLOAD_TOO_LARGE,
            "invalid_request_error",
            "body_too_large",
            "request body exceeds 10MB",
        )),
        Err(_) => Err(oai_error(
            StatusCode::BAD_REQUEST,
            "invalid_request_error",
            "invalid_body",
            "could not read request body",
        )),
    }
}

async fn proxy_openai(
    cfg: Arc<Config>,
    key: Arc<Key>,
    inbound: Inbound,
    req: Request<Incoming>,
    path: &str,
    rq: Rq,
) -> Response<Body> {
    if let Err(d) = limits::peek(&key) {
        return denied(&cfg, &key, String::new(), false, &rq, d);
    }
    let body = match read_body(req).await {
        Ok(b) => b,
        Err(r) => return bad_body(&key, r),
    };
    let p = match peek(&body) {
        Ok(p) => p,
        Err(m) => {
            return bad_body(&key, oai_error(StatusCode::BAD_REQUEST, "invalid_request_error", "invalid_body", &m));
        }
    };
    if p.model.is_empty() {
        let r = oai_error(StatusCode::BAD_REQUEST, "invalid_request_error", "missing_model", "model field is required");
        return bad_body(&key, r);
    }
    let resolved = cfg.resolve(&p.model);
    let order = resolved.as_ref().map(|r| order_for(r, p.stream));
    let held = match admit(&cfg, &key, order.as_ref().and_then(Order::first), &p, &body, path != "/embeddings", &rq) {
        Ok(held) => held,
        Err(r) => return r,
    };
    let mut em = emit(&cfg, &key, p.model.clone(), p.stream, &rq);
    em.budget = held;
    let (Some(resolved), Some(order)) = (resolved.as_ref(), order) else {
        if !key.model_allowed(&[&p.model]) {
            return refuse_oai(em, "model_not_allowed");
        }
        return refuse_oai(em, "model_not_found");
    };
    if !key.model_allowed(&[&p.model, &resolved.alias]) {
        return refuse_oai(em, "model_not_allowed");
    }
    let inject = p.stream && !p.include_usage;
    let outcome = try_deployments(&order, resolved.routing, p.stream, path, &inbound, |d| match d.flavor {
        Flavor::Anthropic => translate::oai_req_to_anth(&body, &d.upstream_name).map(Bytes::from),
        Flavor::OpenAI => Ok(splice(&body, &p, &d.upstream_name, inject)),
    })
    .await;
    let (resp, dep, attempts, busy) = match outcome {
        Outcome::Served { resp, dep, attempts, busy } => (resp, dep, attempts, busy),
        Outcome::BadBody(m) => return oai_error(StatusCode::BAD_REQUEST, "invalid_request_error", "invalid_body", &m),
        Outcome::Failed { attempts, build } => {
            em.attempts = attempts;
            return match build {
                Some(BuildError::NoCallerCredential(m)) => {
                    em.send(400, "missing_credential", Default::default(), 0);
                    oai_error(StatusCode::BAD_REQUEST, "invalid_request_error", "missing_credential", &m)
                }
                Some(BuildError::UnsupportedRoute(m)) => {
                    em.send(400, "unsupported_route", Default::default(), 0);
                    oai_error(StatusCode::BAD_REQUEST, "invalid_request_error", "unsupported_route", &m)
                }
                Some(BuildError::Unsupported(m)) => {
                    // Recorded too, or a provider that can't be reached (a refused
                    // token exchange, say) would fail requests without a trace.
                    em.send(500, "internal_error", Default::default(), 0);
                    oai_error(StatusCode::INTERNAL_SERVER_ERROR, "server_error", "internal_error", &m)
                }
                None => {
                    em.send(502, "upstream_unavailable", Default::default(), 0);
                    oai_error(
                        StatusCode::BAD_GATEWAY,
                        "server_error",
                        "upstream_unavailable",
                        &format!("all deployments for model {} failed", p.model),
                    )
                }
            };
        }
    };
    em.deployment = Some(dep.clone());
    em.attempts = attempts;
    em.capture_request(&body, false);
    let capture = em.verdict.capture;
    let status = resp.status();
    let mut out = routed(status, &em.request_id, &dep, attempts, resp.headers());
    let sse = p.stream && status == StatusCode::OK;
    match (dep.flavor, sse) {
        (Flavor::Anthropic, true) => {
            let t = translate::AnthToOaiStream::new(&p.model, &em.request_id).capturing(capture);
            stream(out, resp, Box::new(t), em, busy)
        }
        (Flavor::OpenAI, true) => {
            stream(out, resp, Box::new(translate::OaiPassthrough::new(inject).capturing(capture)), em, busy)
        }
        (flavor, false) => {
            let ct = resp.headers().get(header::CONTENT_TYPE).cloned();
            let bytes = collect(resp).await;
            // the upstream call is over once its body is read
            drop(busy);
            let bytes = match bytes {
                Ok(b) => b,
                Err(r) => return r,
            };
            if capture > 0 && status == StatusCode::OK {
                em.set_output(match flavor {
                    Flavor::Anthropic => translate::anth_json_text(&bytes, capture),
                    Flavor::OpenAI => translate::oai_json_text(&bytes, capture),
                });
            }
            let (bytes, usage) = if status != StatusCode::OK {
                (bytes, Default::default())
            } else if flavor == Flavor::Anthropic {
                let (b, u) = translate::anth_resp_to_oai(&bytes, &p.model, &em.request_id);
                (Bytes::from(b), u)
            } else {
                let u = translate::oai_json_usage(&bytes);
                (bytes, u)
            };
            let ct = if flavor == Flavor::Anthropic && status == StatusCode::OK {
                Some(HeaderValue::from_static("application/json"))
            } else {
                ct
            };
            if let Some(ct) = ct {
                out.headers_mut().insert(header::CONTENT_TYPE, ct);
            }
            em.send(status.as_u16(), upstream_error_code(status), usage, 0);
            body_response(out, Body::full(bytes))
        }
    }
}

async fn proxy_anthropic(
    cfg: Arc<Config>,
    key: Arc<Key>,
    inbound: Inbound,
    req: Request<Incoming>,
    rq: Rq,
) -> Response<Body> {
    if let Err(d) = limits::peek(&key) {
        return denied(&cfg, &key, String::new(), false, &rq, d);
    }
    let bad = |message: &str| bad_body(&key, anth_error(StatusCode::BAD_REQUEST, "invalid_request_error", message));
    let body = match read_body(req).await {
        Ok(b) => b,
        Err(_) => return bad("unreadable or oversized body"),
    };
    let p = match peek(&body) {
        Ok(p) => p,
        Err(m) => return bad(&m),
    };
    if p.model.is_empty() {
        return bad("model is required");
    }
    let resolved = cfg.resolve(&p.model);
    let order = resolved.as_ref().map(|r| order_for(r, p.stream));
    let held = match admit(&cfg, &key, order.as_ref().and_then(Order::first), &p, &body, true, &rq) {
        Ok(held) => held,
        Err(r) => return r,
    };
    let mut em = emit(&cfg, &key, p.model.clone(), p.stream, &rq);
    em.budget = held;
    let refuse = |em: Emit, code: &'static str| {
        let why = if code == "model_not_allowed" { "is not available for this API key" } else { "does not exist" };
        em.send(404, code, Default::default(), 0);
        anth_error(StatusCode::NOT_FOUND, "not_found_error", &format!("model {} {why}", p.model))
    };
    let (Some(resolved), Some(order)) = (resolved.as_ref(), order) else {
        let code = if key.model_allowed(&[&p.model]) { "model_not_found" } else { "model_not_allowed" };
        return refuse(em, code);
    };
    if !key.model_allowed(&[&p.model, &resolved.alias]) {
        return refuse(em, "model_not_allowed");
    }
    let path = "/chat/completions";
    let outcome = try_deployments(&order, resolved.routing, p.stream, path, &inbound, |d| match d.flavor {
        // Anthropic to Anthropic: the body passes through with only the model
        // swapped, keeping thinking, cache_control and tool streaming intact.
        Flavor::Anthropic => Ok(splice(&body, &p, &d.upstream_name, false)),
        Flavor::OpenAI => translate::anth_req_to_oai(&body, &d.upstream_name).map(Bytes::from),
    })
    .await;
    let (resp, dep, attempts, busy) = match outcome {
        Outcome::Served { resp, dep, attempts, busy } => (resp, dep, attempts, busy),
        Outcome::BadBody(m) => return anth_error(StatusCode::BAD_REQUEST, "invalid_request_error", &m),
        Outcome::Failed { attempts, build } => {
            em.attempts = attempts;
            return match build {
                Some(BuildError::NoCallerCredential(m)) => {
                    em.send(400, "missing_credential", Default::default(), 0);
                    anth_error(StatusCode::BAD_REQUEST, "invalid_request_error", &m)
                }
                Some(BuildError::UnsupportedRoute(m)) => {
                    em.send(400, "unsupported_route", Default::default(), 0);
                    anth_error(StatusCode::BAD_REQUEST, "invalid_request_error", &m)
                }
                Some(BuildError::Unsupported(m)) => {
                    em.send(500, "internal_error", Default::default(), 0);
                    anth_error(StatusCode::INTERNAL_SERVER_ERROR, "api_error", &m)
                }
                None => {
                    em.send(502, "upstream_unavailable", Default::default(), 0);
                    anth_error(
                        StatusCode::BAD_GATEWAY,
                        "api_error",
                        &format!("all deployments for model {} failed", p.model),
                    )
                }
            };
        }
    };
    em.deployment = Some(dep.clone());
    em.attempts = attempts;
    // The request's own bytes, not a re-encoding.
    em.capture_request(&body, true);
    let capture = em.verdict.capture;
    let status = resp.status();
    let mut out = routed(status, &em.request_id, &dep, attempts, resp.headers());
    if status != StatusCode::OK {
        // the upstream's error, in Anthropic's shape
        let bytes = collect(resp).await.unwrap_or_default();
        drop(busy);
        let msg = String::from_utf8_lossy(&bytes[..bytes.len().min(4096)]).trim().to_string();
        em.send(status.as_u16(), upstream_error_code(status), Default::default(), 0);
        let mut r = anth_error(status, "api_error", &msg);
        for (k, v) in out.headers() {
            r.headers_mut().insert(k.clone(), v.clone());
        }
        return r;
    }
    match (dep.flavor, p.stream) {
        (Flavor::Anthropic, true) => {
            stream(out, resp, Box::new(translate::AnthPassthrough::new().capturing(capture)), em, busy)
        }
        (Flavor::OpenAI, true) => {
            let t = translate::OaiToAnthStream::new(&p.model, &em.request_id).capturing(capture);
            stream(out, resp, Box::new(t), em, busy)
        }
        (flavor, false) => {
            let ct = resp.headers().get(header::CONTENT_TYPE).cloned();
            let bytes = collect(resp).await;
            drop(busy);
            let bytes = match bytes {
                Ok(b) => b,
                Err(r) => return r,
            };
            if capture > 0 {
                em.set_output(match flavor {
                    Flavor::Anthropic => translate::anth_json_text(&bytes, capture),
                    Flavor::OpenAI => translate::oai_json_text(&bytes, capture),
                });
            }
            let (bytes, usage) = if flavor == Flavor::Anthropic {
                let u = translate::anth_json_usage(&bytes);
                (bytes, u)
            } else {
                let (b, u) = translate::oai_resp_to_anth(&bytes, &p.model, &em.request_id);
                (Bytes::from(b), u)
            };
            let ct = if flavor == Flavor::Anthropic { ct } else { Some(HeaderValue::from_static("application/json")) };
            if let Some(ct) = ct {
                out.headers_mut().insert(header::CONTENT_TYPE, ct);
            }
            em.send(200, "", usage, 0);
            body_response(out, Body::full(bytes))
        }
    }
}

fn refuse_oai(em: Emit, code: &'static str) -> Response<Body> {
    let model = em.model.clone();
    em.send(404, code, Default::default(), 0);
    let msg = if code == "model_not_allowed" {
        format!("model {model} is not available for this API key")
    } else {
        format!("model {model} does not exist")
    };
    oai_error(StatusCode::NOT_FOUND, "invalid_request_error", code, &msg)
}

fn stream(
    out: Response<Body>,
    resp: Response<Incoming>,
    t: Box<dyn SseTransform>,
    em: Emit,
    busy: Busy,
) -> Response<Body> {
    let (mut parts, _) = out.into_parts();
    parts.headers.insert(header::CONTENT_TYPE, HeaderValue::from_static("text/event-stream"));
    parts.headers.insert(header::CACHE_CONTROL, HeaderValue::from_static("no-cache"));
    Response::from_parts(parts, Body::sse(Sse::new(resp.into_body(), t, em, busy)))
}

fn body_response(out: Response<Body>, body: Body) -> Response<Body> {
    let (parts, _) = out.into_parts();
    Response::from_parts(parts, body)
}

async fn collect(resp: Response<Incoming>) -> Result<Bytes, Response<Body>> {
    match Limited::new(resp.into_body(), MAX_BODY).collect().await {
        Ok(b) => Ok(b.to_bytes()),
        Err(_) => Err(oai_error(
            StatusCode::BAD_GATEWAY,
            "server_error",
            "upstream_error",
            "upstream response unreadable or over 10MB",
        )),
    }
}

/// A response carrying the routing attribution: the request id, and which
/// deployment served it after how many attempts.
fn routed(status: StatusCode, req_id: &str, d: &Deployment, attempts: i64, upstream: &HeaderMap) -> Response<Body> {
    let mut r = Response::new(Body::empty());
    *r.status_mut() = status;
    let h = r.headers_mut();
    if let Ok(v) = HeaderValue::try_from(req_id) {
        h.insert("x-request-id", v);
    }
    if let Ok(v) = HeaderValue::try_from(d.provider.name.as_str()) {
        h.insert("x-llmr-provider", v);
    }
    if let Ok(v) = HeaderValue::try_from(d.upstream_name.as_str()) {
        h.insert("x-llmr-upstream", v);
    }
    h.insert("x-llmr-attempts", HeaderValue::from(attempts));
    h.insert(
        "access-control-expose-headers",
        HeaderValue::from_static("X-Request-Id, X-Llmr-Trace-Id, X-Llmr-Provider, X-Llmr-Upstream, X-Llmr-Attempts"),
    );
    // The upstream's advice on a 429 or 503, so the client knows when to come back.
    if (status == StatusCode::TOO_MANY_REQUESTS || status == StatusCode::SERVICE_UNAVAILABLE)
        && let Some(ra) = upstream.get(header::RETRY_AFTER)
    {
        h.insert(header::RETRY_AFTER, ra.clone());
    }
    // The upstream's rate-limit state with a successful response: Anthropic's
    // anthropic-ratelimit-* (which Claude Code reads for plan usage) and the
    // x-ratelimit-* that OpenAI, Azure and OpenRouter send. `upstream` is the
    // deployment that answered, so a failed-over attempt's state never gets here.
    if status.is_success() {
        for (name, value) in upstream {
            if name.as_str().starts_with("anthropic-ratelimit-") || name.as_str().starts_with("x-ratelimit-") {
                h.append(name.clone(), value.clone());
            }
        }
    }
    r
}

fn upstream_error_code(s: StatusCode) -> &'static str {
    match s.as_u16() {
        0..400 => "",
        429 => "upstream_rate_limited",
        500.. => "upstream_error",
        _ => "upstream_rejected",
    }
}

enum Outcome {
    Served {
        resp: Response<Incoming>,
        dep: Arc<Deployment>,
        attempts: i64,
        /// The attempt's in-flight count, held until its body is done.
        busy: Busy,
    },
    /// Every deployment failed; `build` is set when none could even be asked.
    Failed {
        attempts: i64,
        build: Option<BuildError>,
    },
    BadBody(String),
}

/// Whether an upstream's answer sends the request on to the next backend, and
/// whether it also cools the backend down. 401, 403 and 404 are the backend's
/// own fault here, a wrong credential or model name, since the gateway chose
/// both. With pass-through the credential is the caller's: a 401 or 403 is
/// theirs to see, and their 429 is their own plan's limit, so cooling the
/// shared row would mark it down for everyone.
fn retryable(status: u16, passthrough: bool) -> (bool, bool) {
    match status {
        500.. | 404 => (true, true),
        429 => (true, !passthrough),
        401 | 403 => (!passthrough, !passthrough),
        _ => (false, false),
    }
}

/// The order a request tries its model's deployments in.
fn order_for(r: &crate::config::Resolved, stream: bool) -> Order<'_, Arc<Deployment>> {
    // The base order draws nothing: no need to seed from the thread's RNG.
    let mut rng = if r.routing.strategy == Strategy::Cheapest { Rng::with_seed(0) } else { Rng::new() };
    routing::order(&r.deployments, r.routing, stream, now_ms(), &mut rng)
}

/// Try each deployment in `order`, failing over on connect errors, timeouts,
/// 429 and 5xx, before any byte reaches the client, for as many upstream
/// attempts as `routing` allows. A deployment the request can't be built for
/// is skipped without using one.
async fn try_deployments(
    order: &Order<'_, Arc<Deployment>>,
    routing: Routing,
    stream: bool,
    path: &str,
    inbound: &Inbound,
    build: impl Fn(&Deployment) -> Result<Bytes, BadRequest>,
) -> Outcome {
    let allowed = routing.allowed();
    let mut sent = 0;
    let mut attempts = 0;
    let mut last_build = None;
    let mut reached = false;
    for (i, d) in order.iter().enumerate() {
        attempts += 1;
        // Before the body: an /embeddings body isn't a chat request, so translating
        // it could fail and hide the actual reason.
        let (url, mut headers) = match upstream::request_parts(d, path, inbound) {
            Ok(v) => v,
            Err(e) => {
                last_build = Some(e);
                continue;
            }
        };
        if let Some(token) = &d.provider.token {
            match token.bearer().await {
                Ok(v) => {
                    headers.insert(header::AUTHORIZATION, v);
                }
                Err(e) => {
                    last_build = Some(BuildError::Unsupported(e));
                    continue;
                }
            }
        }
        let (url, body) = match build(d).and_then(|b| upstream::finish(d, url, b)) {
            Ok(v) => v,
            Err(BadRequest(m)) => return Outcome::BadBody(m),
        };
        let mut req = match Request::post(url).body(Full::new(body)) {
            Ok(r) => r,
            Err(e) => {
                last_build = Some(BuildError::Unsupported(format!("bad upstream URL for {}: {e}", d.provider.name)));
                continue;
            }
        };
        *req.headers_mut() = headers;
        reached = true;
        sent += 1;
        // The last one there is, or the last one allowed: its answer is the
        // client's, and nothing is tried after it.
        let last = i == order.len() - 1 || sent >= allowed;
        // Dropped with the attempt, unless its response goes to the client.
        let busy = d.health.busy();
        let start = Instant::now();
        d.health.sent(stream, now_ms());
        let resp = match tokio::time::timeout(d.timeout, upstream_client().request(req)).await {
            Err(_) => {
                d.health.fail(None);
                metrics::attempt(Attempt::Timeout);
                if last {
                    break;
                }
                continue;
            }
            Ok(Err(_)) => {
                d.health.fail(None);
                metrics::attempt(Attempt::Error);
                if last {
                    break;
                }
                continue;
            }
            Ok(Ok(r)) => r,
        };
        let s = resp.status().as_u16();
        if s < 400 {
            let ms = start.elapsed().as_secs_f64() * 1000.0;
            d.health.sample(stream, ms, now_ms());
        } else if s < 500 && s != 429 {
            d.health.refused(stream, now_ms());
        }
        let (retry, cool) = retryable(s, d.provider.auth_mode == AuthMode::OAuthPassthrough);
        if retry {
            if cool {
                d.health.fail(retry_after(resp.headers()));
            }
            if !last {
                metrics::attempt(Attempt::Retryable);
                continue;
            }
        } else {
            d.health.ok();
        }
        metrics::attempt(Attempt::Ok);
        return Outcome::Served { resp, dep: d.clone(), attempts, busy };
    }
    Outcome::Failed { attempts, build: if reached { None } else { last_build } }
}

fn retry_after(h: &HeaderMap) -> Option<Duration> {
    h.get(header::RETRY_AFTER)?.to_str().ok()?.trim().parse::<u64>().ok().map(Duration::from_secs)
}

/// One list for both dialects: OpenAI clients read object/owned_by, Anthropic
/// clients read type/display_name. Pass-through models are only listed for a
/// caller that brought its own upstream token.
fn models(cfg: &Config, key: &Key, inbound: &Inbound) -> Response<Body> {
    let has_credential = inbound.authorization.is_some();
    let data: Vec<serde_json::Value> = cfg
        .names
        .iter()
        .filter(|n| key.model_allowed(&[n.as_str()]))
        .filter(|n| has_credential || !cfg.caller_credential_only(n))
        .map(|n| serde_json::json!({"id": n, "object": "model", "type": "model", "display_name": n, "owned_by": "llm-router"}))
        .collect();
    let first = data.first().map(|m| m["id"].clone()).unwrap_or(serde_json::Value::Null);
    let last = data.last().map(|m| m["id"].clone()).unwrap_or(serde_json::Value::Null);
    json(
        StatusCode::OK,
        serde_json::json!({"object": "list", "data": data, "has_more": false, "first_id": first, "last_id": last}),
    )
}

/// A cheap estimate so Anthropic clients that call it don't break.
async fn count_tokens(req: Request<Incoming>) -> Response<Body> {
    match read_body(req).await {
        Ok(b) => json(StatusCode::OK, serde_json::json!({"input_tokens": b.len() / 4})),
        Err(_) => anth_error(StatusCode::BAD_REQUEST, "invalid_request_error", "unreadable body"),
    }
}

fn json(status: StatusCode, v: serde_json::Value) -> Response<Body> {
    let mut r = Response::new(Body::full(serde_json::to_vec(&v).unwrap_or_default()));
    *r.status_mut() = status;
    r.headers_mut().insert(header::CONTENT_TYPE, HeaderValue::from_static("application/json"));
    r
}

fn text(status: StatusCode, s: &'static str) -> Response<Body> {
    let mut r = Response::new(Body::full(s));
    *r.status_mut() = status;
    r
}

pub fn oai_error(status: StatusCode, kind: &str, code: &str, message: &str) -> Response<Body> {
    json(status, serde_json::json!({"error": {"message": message, "type": kind, "code": code}}))
}

/// A 503 the client may retry after `retry_after_s`.
fn unavailable(code: &str, message: &str, retry_after_s: u64) -> Response<Body> {
    let mut r = oai_error(StatusCode::SERVICE_UNAVAILABLE, "server_error", code, message);
    r.headers_mut().insert(header::RETRY_AFTER, HeaderValue::from(retry_after_s));
    r
}

fn auth_error(message: &str) -> Response<Body> {
    oai_error(StatusCode::UNAUTHORIZED, "invalid_request_error", "invalid_api_key", message)
}

fn anth_error(status: StatusCode, kind: &str, message: &str) -> Response<Body> {
    json(status, serde_json::json!({"type": "error", "error": {"type": kind, "message": message}}))
}

fn not_found() -> Response<Body> {
    json(StatusCode::NOT_FOUND, serde_json::json!({"error": "not found"}))
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn answers_that_move_on_to_the_next_backend() {
        for (status, own, passthrough) in [
            (500, (true, true), (true, true)),
            (503, (true, true), (true, true)),
            (404, (true, true), (true, true)),
            (429, (true, true), (true, false)),
            (401, (true, true), (false, false)),
            (403, (true, true), (false, false)),
            (400, (false, false), (false, false)),
            (422, (false, false), (false, false)),
            (200, (false, false), (false, false)),
        ] {
            assert_eq!(retryable(status, false), own, "{status}");
            assert_eq!(retryable(status, true), passthrough, "{status} with pass-through");
        }
    }

    fn sp(body: &str, upstream: &str, inject: bool) -> String {
        let b = Bytes::from(body.to_string());
        let p = peek(&b).unwrap();
        String::from_utf8(splice(&b, &p, upstream, inject).to_vec()).unwrap()
    }

    #[test]
    fn splices_without_reencoding() {
        let body = r#"{"messages":[{"role":"user","content":"hi \"there\""}], "model" : "gpt-a","x":1}"#;
        assert_eq!(
            sp(body, "up", false),
            r#"{"messages":[{"role":"user","content":"hi \"there\""}], "model" : "up","x":1}"#
        );
        // nothing to change: the same bytes
        assert_eq!(sp(body, "gpt-a", false), body);
        // escaped model names are compared decoded and written encoded
        assert_eq!(sp(r#"{"model":"a\/b"}"#, "a/b", false), r#"{"model":"a\/b"}"#);
        assert_eq!(sp(r#"{"model":"a"}"#, "q\"x", false), r#"{"model":"q\"x"}"#);
    }

    #[test]
    fn injects_stream_usage() {
        let v: serde_json::Value = serde_json::from_str(&sp(r#"{"model":"m","stream":true }"#, "m", true)).unwrap();
        assert_eq!(v["stream_options"]["include_usage"], true);
        let v: serde_json::Value = serde_json::from_str(&sp(
            r#"{"model":"m","stream":true,"stream_options":{"include_usage":false,"x":2}}"#,
            "u",
            true,
        ))
        .unwrap();
        assert_eq!(v["stream_options"]["include_usage"], true);
        assert_eq!(v["stream_options"]["x"], 2);
        assert_eq!(v["model"], "u");
    }

    #[test]
    fn reads_the_output_cap() {
        assert_eq!(max_tokens(br#"{"model":"m","max_tokens":100}"#), Some(100));
        assert_eq!(max_tokens(br#"{"max_tokens":100,"max_completion_tokens":50}"#), Some(50));
        assert_eq!(max_tokens(br#"{"max_tokens":100,"max_tokens":7}"#), Some(7), "the last, as the upstream reads it");
        for none in [&br#"{"model":"m"}"#[..], br#"{"max_tokens":"many"}"#, br#"{"max_tokens":-1}"#, b"[1]", b"{"] {
            assert_eq!(max_tokens(none), None);
        }
    }

    #[test]
    fn refuses_duplicate_model() {
        assert!(peek(br#"{"model":"allowed","model":"other"}"#).is_err());
        assert!(peek(br#"{"model":7}"#).is_err());
        assert!(peek(b"not json").is_err());
        let p = peek(br#"{"model":"m","stream":"true"}"#).unwrap();
        assert!(!p.stream, "a non-boolean stream is not a stream, as in Go");
    }
}
