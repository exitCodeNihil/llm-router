//! Routing end to end, over real sockets against stub upstreams: how many
//! upstream attempts a model's routing allows, that a backend's in-flight
//! count is given back however an attempt ends, that latency is sampled, and
//! that a budget is reserved at the price of the backend tried first.
//! internal/gateway holds the same cases for the Go gateway.

use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};
use std::time::{Duration, Instant};

use llmr_gateway::config::{Config, Wire};
use llmr_gateway::server::{self, State};
use llmr_gateway::{health, limits};
use serde_json::{Value, json};
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};

/// What a stub upstream does with each request.
#[derive(Clone, Copy)]
enum Up {
    /// Answers at once with this status: 200 is a chat answer or a whole
    /// stream, anything else an error body.
    Status(u16),
    /// Answers after a delay; a stream sends its first event at once and the
    /// rest after the delay.
    Slow(Duration),
    /// Reads the request and never answers.
    Hang,
}

async fn read_request(conn: &mut TcpStream) -> Option<Vec<u8>> {
    let mut buf = Vec::new();
    let head_end = loop {
        if let Some(at) = buf.windows(4).position(|w| w == b"\r\n\r\n") {
            break at + 4;
        }
        let mut chunk = [0u8; 4096];
        match conn.read(&mut chunk).await {
            Ok(n) if n > 0 => buf.extend_from_slice(&chunk[..n]),
            _ => return None,
        }
    };
    let head = String::from_utf8_lossy(&buf[..head_end]).to_ascii_lowercase();
    let length: usize =
        head.lines().find_map(|l| l.strip_prefix("content-length:")).and_then(|v| v.trim().parse().ok()).unwrap_or(0);
    while buf.len() < head_end + length {
        let mut chunk = [0u8; 4096];
        match conn.read(&mut chunk).await {
            Ok(n) if n > 0 => buf.extend_from_slice(&chunk[..n]),
            _ => return None,
        }
    }
    Some(buf[head_end..].to_vec())
}

const ANSWER: &str =
    r#"{"choices":[{"message":{"content":"hi"}}],"usage":{"prompt_tokens":10,"completion_tokens":100}}"#;
const FIRST: &str = "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n";
const LAST: &str =
    "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":10,\"completion_tokens\":100}}\n\ndata: [DONE]\n\n";

fn chunk(data: &str) -> String {
    format!("{:x}\r\n{data}\r\n", data.len())
}

/// A stub upstream: its base URL and how many requests reached it.
async fn upstream(up: Up) -> (String, Arc<AtomicUsize>) {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    let hits = Arc::new(AtomicUsize::new(0));
    let counted = hits.clone();
    tokio::spawn(async move {
        while let Ok((mut conn, _)) = listener.accept().await {
            let hits = counted.clone();
            tokio::spawn(async move {
                let Some(body) = read_request(&mut conn).await else { return };
                hits.fetch_add(1, Ordering::Relaxed);
                let stream = serde_json::from_slice::<Value>(&body).unwrap_or_default()["stream"] == true;
                let sse = "HTTP/1.1 200 OK\r\ncontent-type: text/event-stream\r\ntransfer-encoding: chunked\r\n\r\n";
                let whole = |status: u16, body: &str| {
                    format!(
                        "HTTP/1.1 {status} X\r\ncontent-type: application/json\r\ncontent-length: {}\r\n\r\n{body}",
                        body.len()
                    )
                };
                let out = match up {
                    Up::Hang => {
                        tokio::time::sleep(Duration::from_secs(60)).await;
                        return;
                    }
                    Up::Status(200) if stream => format!("{sse}{}{}0\r\n\r\n", chunk(FIRST), chunk(LAST)),
                    Up::Status(200) => whole(200, ANSWER),
                    Up::Status(s) => whole(s, r#"{"error":{"message":"no"}}"#),
                    Up::Slow(delay) if stream => {
                        let _ = conn.write_all(format!("{sse}{}", chunk(FIRST)).as_bytes()).await;
                        tokio::time::sleep(delay).await;
                        format!("{}0\r\n\r\n", chunk(LAST))
                    }
                    Up::Slow(delay) => {
                        tokio::time::sleep(delay).await;
                        whole(200, ANSWER)
                    }
                };
                let _ = conn.write_all(out.as_bytes()).await;
            });
        }
    });
    (url, hits)
}

/// A base URL where every request fails: connections are closed unanswered.
/// The port stays taken, since a freed one can go to another test's listener,
/// whose answer would then be this upstream's.
async fn dead() -> String {
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let url = format!("http://{}", listener.local_addr().unwrap());
    tokio::spawn(async move {
        while let Ok((conn, _)) = listener.accept().await {
            drop(conn)
        }
    });
    url
}

/// One backend of a model.
#[derive(Clone)]
struct Backend {
    url: String,
    flavor: &'static str,
    tier: i64,
    weight: i64,
    timeout_ms: u64,
    priced: bool,
}

fn backend(url: &str) -> Backend {
    Backend { url: url.to_string(), flavor: "openai", tier: 0, weight: 1, timeout_ms: 0, priced: false }
}

/// A gateway on a schema 4 config: key `llmr_<name>` with `limit`, and
/// each model with its backends, in order, and its routing (null for the
/// default). Backend i of model m has the id "<name>-<m>-<i>" and the
/// upstream name "up<i>"; a priced one costs $1000 per million output tokens.
async fn gateway(name: &str, limit: Value, models: &[(&str, &[Backend], Value)]) -> std::net::SocketAddr {
    let _ = rustls::crypto::ring::default_provider().install_default();
    let digest = ring::digest::digest(&ring::digest::SHA256, format!("llmr_{name}").as_bytes());
    let hash: String = digest.as_ref().iter().map(|b| format!("{b:02x}")).collect();
    let mut key = json!({"hash": hash, "id": name});
    key.as_object_mut().unwrap().extend(limit.as_object().unwrap().clone());
    let (mut providers, mut deployments, mut routing) = (Vec::new(), Vec::new(), serde_json::Map::new());
    for (model, backends, r) in models {
        for (i, b) in backends.iter().enumerate() {
            let p = format!("{name}-{model}-p{i}");
            providers.push(json!({"id": p, "name": p, "type": "openai_compatible", "base_url": b.url,
                "auth_mode": "none"}));
            let mut d = json!({"id": id(name, model, i), "provider_id": p, "model_name": model,
                "upstream_name": format!("up{i}"), "api_flavor": b.flavor, "tier": b.tier, "weight": b.weight});
            if b.timeout_ms > 0 {
                d["timeout_ms"] = b.timeout_ms.into();
            }
            if b.priced {
                d["input_per_1m"] = 0.0.into();
                d["output_per_1m"] = 1000.0.into();
            }
            deployments.push(d);
        }
        if !r.is_null() {
            routing.insert(model.to_string(), r.clone());
        }
    }
    let wire: Wire = serde_json::from_value(json!({
        "schema": 4, "version": 1, "group": {"id": "g", "name": "g"},
        "keys": [key], "providers": providers, "deployments": deployments, "routing": routing,
    }))
    .unwrap();
    let st: &'static State = Box::leak(Box::new(State {
        config: Default::default(),
        ready: Default::default(),
        draining: Default::default(),
        max_in_flight: 1000,
    }));
    st.config.store(Some(Arc::new(Config::build(wire).unwrap())));
    st.ready.set(true);
    st.ready.config_ok();
    let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
    let addr = listener.local_addr().unwrap();
    tokio::spawn(server::run(listener, st, std::future::pending(), Duration::from_secs(1)));
    addr
}

fn id(name: &str, model: &str, i: usize) -> String {
    format!("{name}-{model}-{i}")
}

fn in_flight(name: &str, model: &str, i: usize) -> u32 {
    health::get(&id(name, model, i)).in_flight()
}

/// A request on `path` (chat completions, messages or embeddings) for
/// `model`, of 400 output tokens at most.
fn request(key: &str, path: &str, model: &str, stream: bool) -> Vec<u8> {
    let body = if path.ends_with("embeddings") {
        json!({"model": model, "input": "hello"})
    } else {
        json!({"model": model, "max_tokens": 400, "stream": stream, "messages": [{"role": "user", "content": "hello"}]})
    }
    .to_string();
    format!(
        "POST {path} HTTP/1.1\r\nhost: x\r\nauthorization: Bearer llmr_{key}\r\n\
         content-type: application/json\r\ncontent-length: {}\r\nconnection: close\r\n\r\n{body}",
        body.len()
    )
    .into_bytes()
}

fn chat(key: &str, model: &str, stream: bool) -> Vec<u8> {
    request(key, "/v1/chat/completions", model, stream)
}

/// Send a request and read the whole answer: its status, head and body.
async fn send(addr: std::net::SocketAddr, request: Vec<u8>) -> (u16, String, String) {
    let mut c = TcpStream::connect(addr).await.unwrap();
    c.write_all(&request).await.unwrap();
    let mut out = Vec::new();
    c.read_to_end(&mut out).await.unwrap();
    let out = String::from_utf8_lossy(&out).into_owned();
    let (head, body) = out.split_once("\r\n\r\n").unwrap();
    (head[9..12].parse().unwrap(), head.to_ascii_lowercase(), body.to_string())
}

fn header<'a>(head: &'a str, name: &str) -> Option<&'a str> {
    head.lines().find_map(|l| l.strip_prefix(name)?.strip_prefix(':')).map(str::trim)
}

async fn until(what: &str, cond: impl Fn() -> bool) {
    let deadline = Instant::now() + Duration::from_secs(10);
    while !cond() {
        assert!(Instant::now() < deadline, "timed out waiting until {what}");
        tokio::time::sleep(Duration::from_millis(5)).await;
    }
}

// Vector 6: a backend counts an attempt in flight while it runs, and gives it
// back once however the attempt ends.
#[tokio::test]
async fn in_flight_is_given_back_on_every_path() {
    let (slow, slow_hits) = upstream(Up::Slow(Duration::from_millis(1500))).await;
    let (ok, _) = upstream(Up::Status(200)).await;
    let (limited, _) = upstream(Up::Status(429)).await;
    let (failing, _) = upstream(Up::Status(503)).await;
    let (hang, _) = upstream(Up::Hang).await;
    let down = dead().await;
    let n = "inflight";
    let timeout = Backend { timeout_ms: 200, ..backend(&hang) };
    let addr = gateway(
        n,
        json!({}),
        &[
            ("slow", &[backend(&slow)], Value::Null),
            ("connect", &[backend(&down), backend(&ok)], Value::Null),
            ("timeout", &[timeout, backend(&ok)], Value::Null),
            ("limited", &[backend(&limited), backend(&ok)], Value::Null),
            ("failing", &[backend(&failing)], Value::Null),
        ],
    )
    .await;

    // a success read to the end, whole and streamed, on both surfaces
    for (path, stream) in [
        ("/v1/chat/completions", false),
        ("/v1/chat/completions", true),
        ("/v1/messages", false),
        ("/v1/messages", true),
    ] {
        let before = slow_hits.load(Ordering::Relaxed);
        let running = tokio::spawn(send(addr, request(n, path, "slow", stream)));
        until("it is with the upstream", || slow_hits.load(Ordering::Relaxed) == before + 1).await;
        assert_eq!(in_flight(n, "slow", 0), 1, "{path} stream={stream}: counted while it runs");
        let (status, _, body) = running.await.unwrap();
        assert_eq!(status, 200, "{path} stream={stream}: {body}");
        assert_eq!(in_flight(n, "slow", 0), 0, "{path} stream={stream}");
    }

    // a stream the client drops after its first bytes
    for path in ["/v1/chat/completions", "/v1/messages"] {
        let mut c = TcpStream::connect(addr).await.unwrap();
        c.write_all(&request(n, path, "slow", true)).await.unwrap();
        let mut first = [0u8; 16];
        c.read_exact(&mut first).await.unwrap();
        assert_eq!(in_flight(n, "slow", 0), 1, "{path}");
        let gone = Instant::now();
        drop(c);
        until("the dropped stream gives it back", || in_flight(n, "slow", 0) == 0).await;
        assert!(gone.elapsed() < Duration::from_millis(1000), "{path}: without waiting for the upstream");
    }

    // a client gone before the upstream answered
    let before = slow_hits.load(Ordering::Relaxed);
    let mut c = TcpStream::connect(addr).await.unwrap();
    c.write_all(&chat(n, "slow", false)).await.unwrap();
    until("it is with the upstream", || slow_hits.load(Ordering::Relaxed) == before + 1).await;
    assert_eq!(in_flight(n, "slow", 0), 1);
    drop(c);
    until("the abandoned request gives it back", || in_flight(n, "slow", 0) == 0).await;

    // a connect error, a timeout and a 429, each failed over to a backend that serves
    for model in ["connect", "timeout", "limited"] {
        let (status, head, body) = send(addr, chat(n, model, false)).await;
        assert_eq!(status, 200, "{model}: {body}");
        assert_eq!(header(&head, "x-llmr-attempts"), Some("2"), "{model}");
        assert_eq!((in_flight(n, model, 0), in_flight(n, model, 1)), (0, 0), "{model}");
    }

    // an error answer handed to the client
    for path in ["/v1/chat/completions", "/v1/messages"] {
        for stream in [false, true] {
            let (status, _, _) = send(addr, request(n, path, "failing", stream)).await;
            assert_eq!(status, 503, "{path} stream={stream}");
            assert_eq!(in_flight(n, "failing", 0), 0, "{path} stream={stream}");
        }
    }
}

// A backend with a wrong credential or model name is passed over like a
// failing one, and skipped while it cools down; a 400 is the client's to see,
// and so is the refusal of a model's only backend.
#[tokio::test]
async fn a_backend_refusal_moves_on_to_the_next_backend() {
    let (ok, ok_hits) = upstream(Up::Status(200)).await;
    let n = "refusal";
    for status in [401, 403, 404] {
        let (bad, bad_hits) = upstream(Up::Status(status)).await;
        let (model, alone) = (format!("m{status}"), format!("alone{status}"));
        let addr = gateway(
            n,
            json!({}),
            &[
                (model.as_str(), &[backend(&bad), backend(&ok)], Value::Null),
                (alone.as_str(), &[backend(&bad)], Value::Null),
            ],
        )
        .await;
        let before = ok_hits.load(Ordering::Relaxed);
        let (code, head, body) = send(addr, chat(n, &model, false)).await;
        assert_eq!(code, 200, "{status}: {body}");
        assert_eq!(header(&head, "x-llmr-attempts"), Some("2"), "{status}");
        // cooling: the next request does not try it
        let (code, head, _) = send(addr, chat(n, &model, false)).await;
        assert_eq!((code, header(&head, "x-llmr-attempts")), (200, Some("1")), "{status}");
        assert_eq!((bad_hits.load(Ordering::Relaxed), ok_hits.load(Ordering::Relaxed) - before), (1, 2), "{status}");
        let (code, _, _) = send(addr, chat(n, &alone, false)).await;
        assert_eq!(code, status, "the only backend's answer");
    }
    let (bad, _) = upstream(Up::Status(400)).await;
    let addr = gateway(n, json!({}), &[("m400", &[backend(&bad), backend(&ok)], Value::Null)]).await;
    let (code, head, _) = send(addr, chat(n, "m400", false)).await;
    assert_eq!((code, header(&head, "x-llmr-attempts")), (400, Some("1")));
}

// Vector 10: with failover off the first answer is the client's; with a cap
// of two attempts the second is.
#[tokio::test]
async fn routing_caps_the_upstream_attempts() {
    let (limited, limited_hits) = upstream(Up::Status(429)).await;
    let (ok, ok_hits) = upstream(Up::Status(200)).await;
    let failing: Vec<_> = futures(3, || upstream(Up::Status(503))).await;
    let down = dead().await;
    let n = "caps";
    let no_failover = json!({"strategy": "cheapest", "failover": false, "max_attempts": 0});
    let two = json!({"strategy": "cheapest", "failover": true, "max_attempts": 2});
    let failing_backends: Vec<Backend> = failing.iter().map(|(u, _)| backend(u)).collect();
    let addr = gateway(
        n,
        json!({}),
        &[
            ("once", &[backend(&limited), backend(&ok)], no_failover.clone()),
            ("twice", &failing_backends, two.clone()),
            ("twice-down", &[backend(&down), backend(&down), backend(&ok)], two),
            ("once-down", &[backend(&down), backend(&ok)], no_failover),
        ],
    )
    .await;

    let (status, head, _) = send(addr, chat(n, "once", false)).await;
    assert_eq!(status, 429);
    assert_eq!(header(&head, "x-llmr-attempts"), Some("1"));
    assert_eq!((limited_hits.load(Ordering::Relaxed), ok_hits.load(Ordering::Relaxed)), (1, 0));

    let (status, head, _) = send(addr, chat(n, "twice", false)).await;
    assert_eq!(status, 503);
    assert_eq!(header(&head, "x-llmr-upstream"), Some("up1"), "the second backend's answer");
    assert_eq!(header(&head, "x-llmr-attempts"), Some("2"));
    let hits: Vec<usize> = failing.iter().map(|(_, h)| h.load(Ordering::Relaxed)).collect();
    assert_eq!(hits, [1, 1, 0]);

    // a connect error on the last attempt allowed ends the request
    for model in ["twice-down", "once-down"] {
        let (status, _, body) = send(addr, chat(n, model, false)).await;
        assert!(status == 502 && body.contains("upstream_unavailable"), "{model}: {body}");
    }
    assert_eq!(ok_hits.load(Ordering::Relaxed), 0);
}

async fn futures<T: Send + 'static, F: Future<Output = T> + Send + 'static>(n: usize, make: impl Fn() -> F) -> Vec<T> {
    let mut out = Vec::new();
    for t in (0..n).map(|_| tokio::spawn(make())).collect::<Vec<_>>() {
        out.push(t.await.unwrap());
    }
    out
}

// Vector 11: a backend the route can't be built for uses no attempt.
#[tokio::test]
async fn a_backend_that_cannot_serve_the_route_uses_no_attempt() {
    let (ok, hits) = upstream(Up::Status(200)).await;
    let (failing, _) = upstream(Up::Status(503)).await;
    let n = "route";
    let anthropic = Backend { flavor: "anthropic", ..backend(&ok) };
    let no_failover = json!({"strategy": "cheapest", "failover": false, "max_attempts": 0});
    let two = json!({"strategy": "cheapest", "failover": true, "max_attempts": 2});
    let addr = gateway(
        n,
        json!({}),
        &[
            ("m", &[anthropic.clone(), backend(&ok)], no_failover),
            ("m2", &[anthropic, backend(&failing), backend(&ok)], two),
        ],
    )
    .await;
    let (status, head, body) = send(addr, request(n, "/v1/embeddings", "m", false)).await;
    assert_eq!(status, 200, "{body}");
    assert_eq!(header(&head, "x-llmr-upstream"), Some("up1"));
    assert_eq!(hits.load(Ordering::Relaxed), 1);
    // the 503 is the first of two attempts, not the second
    let (status, head, body) = send(addr, request(n, "/v1/embeddings", "m2", false)).await;
    assert_eq!(status, 200, "{body}");
    assert_eq!(header(&head, "x-llmr-upstream"), Some("up2"));
    assert_eq!(header(&head, "x-llmr-attempts"), Some("3"), "the attempts header still counts every backend tried");
}

// Vector 9 over the wire: an answer under 400 is a latency sample of its
// class; an error is none.
#[tokio::test]
async fn answers_are_latency_samples() {
    let (ok, _) = upstream(Up::Status(200)).await;
    let (limited, _) = upstream(Up::Status(429)).await;
    let n = "latency";
    let addr =
        gateway(n, json!({}), &[("ok", &[backend(&ok)], Value::Null), ("limited", &[backend(&limited)], Value::Null)])
            .await;
    let now = llmr_gateway::now_ms;
    assert_eq!(send(addr, chat(n, "ok", false)).await.0, 200);
    let h = health::get(&id(n, "ok", 0));
    assert!(h.estimate(false, now()).is_some_and(|ms| ms >= 0.0));
    assert!(h.estimate(true, now()).is_none(), "a non-stream answer is no stream sample");
    assert_eq!(send(addr, chat(n, "ok", true)).await.0, 200);
    assert!(h.estimate(true, now()).is_some());

    assert_eq!(send(addr, chat(n, "limited", false)).await.0, 429);
    assert!(health::get(&id(n, "limited", 0)).estimate(false, now()).is_none());
}

// Vector 12: the budget is held at the price of the backend the computed
// order tries first, which the weights decide here, not the list order.
#[tokio::test]
async fn the_reservation_is_priced_from_the_backend_tried_first() {
    let (slow, hits) = upstream(Up::Slow(Duration::from_millis(400))).await;
    let n = "price";
    let weighted = json!({"strategy": "weighted", "failover": true, "max_attempts": 0});
    let priced = |weight| Backend { priced: true, weight, ..backend(&slow) };
    let free = |weight| Backend { weight, ..backend(&slow) };
    let addr = gateway(
        n,
        json!({"budget_usd": 10.0}),
        &[("free-first", &[priced(0), free(1)], weighted.clone()), ("priced-first", &[free(0), priced(1)], weighted)],
    )
    .await;
    for (model, held) in [("free-first", 0.0), ("priced-first", 0.4)] {
        let before = hits.load(Ordering::Relaxed);
        let running = tokio::spawn(send(addr, chat(n, model, false)));
        until("it is with the upstream", || hits.load(Ordering::Relaxed) == before + 1).await;
        assert!((limits::reserved_usd() - held).abs() < 1e-9, "{model}: {}", limits::reserved_usd());
        let (status, head, _) = running.await.unwrap();
        assert_eq!(status, 200);
        assert_eq!(header(&head, "x-llmr-upstream"), Some("up1"), "{model}: weight 0 is only a fallback");
        assert!(limits::reserved_usd().abs() < 1e-9);
    }
}
