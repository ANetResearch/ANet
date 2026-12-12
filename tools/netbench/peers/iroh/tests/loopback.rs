//! End-to-end tests of `peer-iroh` on 127.0.0.1.
//!
//! Each test starts real `peer-iroh --stdio` processes and drives them with
//! PROTOCOL.md requests. Measured values are printed as `RESULT` lines.
//!
//! ```sh
//! CARGO_TARGET_DIR=... cargo test --release -- --nocapture --test-threads=1
//! ```
//!
//! Environment:
//! - `PEER_IROH_TEST_LOGS=<dir>`: write each process's standard error there.
//! - `PEER_IROH_IDLE_SECS=<n>`: idle period for the keep-alive measurement
//!   (default 10; 0 skips it).

use std::{
    collections::HashMap,
    process::Stdio,
    str::FromStr,
    sync::{
        Arc, Mutex,
        atomic::{AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use iroh::{
    Endpoint, EndpointAddr, EndpointId, SecretKey, TransportAddr,
    endpoint::{PortmapperConfig, presets},
};
use serde_json::{Value, json};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    process::{Child, ChildStdin, Command},
    sync::oneshot,
};

const BIN: &str = env!("CARGO_BIN_EXE_peer-iroh");
const ALPN: &[u8] = b"anet-bench/1";
const MIB: f64 = 1024.0 * 1024.0;

/// One `peer-iroh --stdio` process.
struct Proc {
    name: String,
    child: Child,
    stdin: tokio::sync::Mutex<ChildStdin>,
    pending: Arc<Mutex<HashMap<u64, oneshot::Sender<Value>>>>,
    events: Arc<Mutex<Vec<Value>>>,
    next: AtomicU64,
}

impl Proc {
    fn spawn(name: &str) -> Proc {
        let stderr = match std::env::var_os("PEER_IROH_TEST_LOGS") {
            Some(dir) => {
                std::fs::create_dir_all(&dir).unwrap();
                let f =
                    std::fs::File::create(std::path::Path::new(&dir).join(format!("{name}.log")))
                        .unwrap();
                Stdio::from(f)
            }
            None => Stdio::null(),
        };
        let mut child = Command::new(BIN)
            .arg("--stdio")
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .stderr(stderr)
            .kill_on_drop(true)
            .spawn()
            .expect("spawn peer-iroh");
        let stdin = child.stdin.take().unwrap();
        let stdout = child.stdout.take().unwrap();
        let pending: Arc<Mutex<HashMap<u64, oneshot::Sender<Value>>>> = Default::default();
        let events: Arc<Mutex<Vec<Value>>> = Default::default();
        let (p, e, n) = (pending.clone(), events.clone(), name.to_string());
        tokio::spawn(async move {
            let mut lines = BufReader::new(stdout).lines();
            while let Ok(Some(line)) = lines.next_line().await {
                let v: Value = serde_json::from_str(&line)
                    .unwrap_or_else(|err| panic!("{n}: stdout is not JSON ({err}): {line}"));
                match v.get("id").and_then(Value::as_u64) {
                    Some(id) => {
                        if let Some(tx) = p.lock().unwrap().remove(&id) {
                            let _ = tx.send(v);
                        }
                    }
                    None => {
                        assert!(
                            v.get("event").is_some(),
                            "{n}: line without id or event: {line}"
                        );
                        e.lock().unwrap().push(v);
                    }
                }
            }
        });
        Proc {
            name: name.to_string(),
            child,
            stdin: tokio::sync::Mutex::new(stdin),
            pending,
            events,
            next: AtomicU64::new(1),
        }
    }

    async fn req(&self, op: &str, args: Value) -> Value {
        let id = self.next.fetch_add(1, Ordering::Relaxed);
        let mut msg = args.as_object().cloned().unwrap_or_default();
        msg.insert("id".into(), json!(id));
        msg.insert("op".into(), json!(op));
        let (tx, rx) = oneshot::channel();
        self.pending.lock().unwrap().insert(id, tx);
        {
            let mut w = self.stdin.lock().await;
            w.write_all(format!("{}\n", Value::Object(msg)).as_bytes())
                .await
                .unwrap();
            w.flush().await.unwrap();
        }
        let v = tokio::time::timeout(Duration::from_secs(180), rx)
            .await
            .unwrap_or_else(|_| panic!("{}: no answer to {op}", self.name))
            .unwrap();
        assert_eq!(v["id"], json!(id));
        v
    }

    async fn ok(&self, op: &str, args: Value) -> Value {
        let v = self.req(op, args).await;
        assert_eq!(v["ok"], json!(true), "{}: {op} failed: {v}", self.name);
        v
    }

    async fn stop(mut self) {
        self.ok("stop", json!({})).await;
        let st = tokio::time::timeout(Duration::from_secs(10), self.child.wait())
            .await
            .expect("process did not exit after stop")
            .unwrap();
        assert!(st.success(), "{}: exit status {st}", self.name);
    }
}

fn p50(v: &[f64]) -> f64 {
    let mut s = v.to_vec();
    s.sort_by(|a, b| a.partial_cmp(b).unwrap());
    s[s.len() / 2]
}

fn mib_s(bytes: u64, ms: f64) -> f64 {
    bytes as f64 / MIB / (ms / 1000.0)
}

#[tokio::test(flavor = "multi_thread")]
async fn direct_pair() {
    let a = Proc::spawn("direct-a");
    let b = Proc::spawn("direct-b");

    // Deterministic identity from key_seed.
    let seed = "11".repeat(32);
    let expected = SecretKey::from_bytes(&[0x11; 32]).public().to_string();
    let sa = a
        .ok(
            "start",
            json!({"role": "peer", "listen_ip": "127.0.0.1", "key_seed": seed}),
        )
        .await;
    assert_eq!(sa["peer_id"], json!(expected));
    let sb = b
        .ok("start", json!({"role": "peer", "listen_ip": "127.0.0.1"}))
        .await;
    let idle = b.ok("stats", json!({})).await;
    assert_eq!(idle["conns"], json!(0));

    // A second start is refused; a request on an unknown handle fails.
    assert_eq!(a.req("start", json!({})).await["ok"], json!(false));
    assert_eq!(
        a.req("path", json!({"conn": "nope"})).await["ok"],
        json!(false)
    );

    let d = a.ok("dial", json!({"addr": sb["addr"]})).await;
    let conn = d["conn"].as_str().unwrap().to_string();
    assert_eq!(d["path"], json!("direct"));
    let path = a.ok("path", json!({"conn": conn})).await;
    assert_eq!(path["path"], json!("direct"));
    let wd = a
        .ok("wait_direct", json!({"conn": conn, "timeout_ms": 1000}))
        .await;

    let rtt = a
        .ok(
            "rtt",
            json!({"conn": conn, "size": 64, "count": 100, "interval_ms": 0}),
        )
        .await;
    let samples: Vec<f64> = rtt["samples_ms"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| x.as_f64().unwrap())
        .collect();
    assert_eq!(samples.len(), 100);

    let n: u64 = 100 * 1024 * 1024;
    let s = a
        .ok("send", json!({"conn": conn, "bytes": n, "chunk": 65536}))
        .await;
    assert_eq!(s["bytes"], json!(n));
    let send_ms = s["ms"].as_f64().unwrap();

    let h = a.ok("hold", json!({"conn": conn, "streams": 100})).await;
    assert_eq!(h["open"], json!(100));
    let st_a = a.ok("stats", json!({})).await;
    let st_b = b.ok("stats", json!({})).await;
    assert_eq!(st_a["conns"], json!(1));
    assert_eq!(st_b["conns"], json!(1));
    assert_eq!(st_a["streams"], json!(100));
    assert_eq!(st_b["streams"], json!(100));
    assert!(st_a["rss_kb"].as_u64().unwrap() > 0);
    assert!(st_a["wire"]["tx"].as_u64().unwrap() >= n);
    assert!(st_b["wire"]["rx"].as_u64().unwrap() >= n);

    // Other requests still work while 100 H streams are held.
    a.ok("rtt", json!({"conn": conn, "size": 1024, "count": 5}))
        .await;

    // Idle keep-alive cost of one open connection (wire bytes per hour).
    let idle_secs: u64 = std::env::var("PEER_IROH_IDLE_SECS")
        .ok()
        .and_then(|v| v.parse().ok())
        .unwrap_or(10);
    if idle_secs > 0 {
        let w0 = a.ok("stats", json!({})).await["wire"].clone();
        tokio::time::sleep(Duration::from_secs(idle_secs)).await;
        let w1 = a.ok("stats", json!({})).await["wire"].clone();
        let per_h = 3600.0 / idle_secs as f64;
        let tx = (w1["tx"].as_u64().unwrap() - w0["tx"].as_u64().unwrap()) as f64;
        let rx = (w1["rx"].as_u64().unwrap() - w0["rx"].as_u64().unwrap()) as f64;
        println!(
            "RESULT direct idle_conn secs={idle_secs} tx_bytes={tx} rx_bytes={rx} tx_per_hour={:.0} rx_per_hour={:.0}",
            tx * per_h,
            rx * per_h
        );
    }

    a.ok("close", json!({"conn": conn})).await;
    assert_eq!(
        a.req("path", json!({"conn": conn})).await["ok"],
        json!(false)
    );
    tokio::time::sleep(Duration::from_millis(300)).await;
    let after_a = a.ok("stats", json!({})).await;
    let after_b = b.ok("stats", json!({})).await;
    assert_eq!(after_a["conns"], json!(0));
    assert_eq!(after_a["streams"], json!(0));
    assert_eq!(
        after_b["conns"],
        json!(0),
        "remote still counts the closed connection"
    );
    assert_eq!(after_b["streams"], json!(0));

    // fresh=false reuses the connection; fresh=true replaces it.
    let d1 = a.ok("dial", json!({"addr": sb["addr"]})).await;
    let d2 = a
        .ok("dial", json!({"addr": sb["addr"], "fresh": false}))
        .await;
    assert_eq!(d1["conn"], d2["conn"]);
    let d3 = a
        .ok("dial", json!({"addr": sb["addr"], "fresh": true}))
        .await;
    assert_ne!(d1["conn"], d3["conn"]);
    assert_eq!(
        a.req("path", json!({"conn": d1["conn"]})).await["ok"],
        json!(false)
    );

    println!(
        "RESULT direct dial_ms={:.2} redial_ms={:.2} rtt64_p50_ms={:.3} rtt64_min_ms={:.3} send_100MiB_ms={:.1} MiB_s={:.1} wait_direct={} idle_rss_kb={} rss_after_kb_a={} rss_after_kb_b={}",
        d["ms"].as_f64().unwrap(),
        d3["ms"].as_f64().unwrap(),
        p50(&samples),
        samples.iter().fold(f64::MAX, |m, &x| m.min(x)),
        send_ms,
        mib_s(n, send_ms),
        wd,
        idle["rss_kb"],
        after_a["rss_kb"],
        after_b["rss_kb"],
    );
    a.stop().await;
    b.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn relay_pair() {
    let r = Proc::spawn("relay");
    let sr = r
        .ok(
            "start",
            json!({"role": "relay", "listen_ip": "127.0.0.1", "port": 0}),
        )
        .await;
    let relay = sr["addr"].clone();
    let r_idle = r.ok("stats", json!({})).await;

    // A relay answers peer requests with an error.
    assert_eq!(
        r.req("dial", json!({"addr": "x"})).await["ok"],
        json!(false)
    );

    let a = Proc::spawn("relay-a");
    let b = Proc::spawn("relay-b");
    let t = Instant::now();
    let sa = a
        .ok(
            "start",
            json!({"role": "peer", "listen_ip": "127.0.0.1", "relay": relay, "direct": false}),
        )
        .await;
    let start_ms = t.elapsed().as_secs_f64() * 1000.0;
    let sb = b
        .ok(
            "start",
            json!({"role": "peer", "listen_ip": "127.0.0.1", "relay": relay, "direct": false}),
        )
        .await;
    for s in [&sa, &sb] {
        let addr = s["addr"].as_str().unwrap();
        assert!(addr.contains("relay="), "addr without relay: {addr}");
        assert!(
            !addr.contains("ip="),
            "direct:false addr lists IP addresses: {addr}"
        );
    }
    let idle_relay_rss = b.ok("stats", json!({})).await["rss_kb"].clone();

    // Relay-first dial: the only address is the relay.
    let d = a.ok("dial", json!({"addr": sb["addr"]})).await;
    let conn = d["conn"].as_str().unwrap().to_string();
    assert_eq!(
        d["path"],
        json!("relay"),
        "first path of a relay-only addr must be the relay"
    );
    let wd = a
        .req("wait_direct", json!({"conn": conn, "timeout_ms": 10000}))
        .await;
    println!("RESULT relay wait_direct={wd}");
    let after = a.ok("path", json!({"conn": conn})).await;
    let n: u64 = 10 * 1024 * 1024;
    let s = a.ok("send", json!({"conn": conn, "bytes": n})).await;
    assert_eq!(s["bytes"], json!(n));
    let rtt = a.ok("rtt", json!({"conn": conn, "count": 50})).await;
    let samples: Vec<f64> = rtt["samples_ms"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| x.as_f64().unwrap())
        .collect();
    let events = a.events.lock().unwrap().clone();

    // A second relay-first dial to the same peer, after closing the first.
    a.ok("close", json!({"conn": conn})).await;
    let d2 = a.ok("dial", json!({"addr": sb["addr"]})).await;
    let wd2 = a
        .req(
            "wait_direct",
            json!({"conn": d2["conn"], "timeout_ms": 10000}),
        )
        .await;
    a.ok("close", json!({"conn": d2["conn"]})).await;

    // Relayed throughput: a peer without IP transports can only use the relay.
    let c = Proc::spawn("relay-c");
    c.ok(
        "start",
        json!({"role": "peer", "relay": relay, "opts": {"relay_only": true}}),
    )
    .await;
    let dc = c.ok("dial", json!({"addr": sb["addr"]})).await;
    let cconn = dc["conn"].as_str().unwrap().to_string();
    assert_eq!(dc["path"], json!("relay"));
    let rtt_c = c.ok("rtt", json!({"conn": cconn, "count": 50})).await;
    let rs: Vec<f64> = rtt_c["samples_ms"]
        .as_array()
        .unwrap()
        .iter()
        .map(|x| x.as_f64().unwrap())
        .collect();
    let sc = c.ok("send", json!({"conn": cconn, "bytes": n})).await;
    assert_eq!(sc["bytes"], json!(n));
    let pc = c.ok("path", json!({"conn": cconn})).await;
    assert_eq!(pc["path"], json!("relay"));
    let wdc = c
        .req("wait_direct", json!({"conn": cconn, "timeout_ms": 2000}))
        .await;
    assert_eq!(wdc["error"], json!("timeout"));
    let r_stats = r.ok("stats", json!({})).await;

    println!(
        "RESULT relay start_with_relay_ms={:.1} dial_ms={:.2} dial_path={} path_after={} events={} send_10MiB_ms={:.1} MiB_s={:.1} rtt64_p50_ms={:.3} idle_rss_kb_with_relay={}",
        start_ms,
        d["ms"].as_f64().unwrap(),
        d["path"],
        after["path"],
        Value::Array(events),
        s["ms"].as_f64().unwrap(),
        mib_s(n, s["ms"].as_f64().unwrap()),
        p50(&samples),
        idle_relay_rss,
    );
    println!("RESULT relay second_dial={d2} wait_direct={wd2}");
    println!(
        "RESULT relay_only dial_ms={:.2} rtt64_p50_ms={:.3} send_10MiB_ms={:.1} MiB_s={:.1}",
        dc["ms"].as_f64().unwrap(),
        p50(&rs),
        sc["ms"].as_f64().unwrap(),
        mib_s(n, sc["ms"].as_f64().unwrap()),
    );
    println!("RESULT relay_server idle={r_idle} after={r_stats}");
    c.stop().await;
    a.stop().await;
    b.stop().await;
    r.stop().await;
}

/// Decodes a peer `addr` (`iroh:?id=..&relay=..&ip=..`) for the in-process clients.
fn parse_peer_addr(s: &str) -> EndpointAddr {
    let q = s.strip_prefix("iroh:?").expect("iroh addr");
    let mut id = None;
    let mut addrs = vec![];
    for (k, v) in url::form_urlencoded::parse(q.as_bytes()) {
        match k.as_ref() {
            "id" => id = Some(EndpointId::from_str(&v).unwrap()),
            "ip" => addrs.push(TransportAddr::Ip(v.parse().unwrap())),
            _ => {}
        }
    }
    EndpointAddr::from_parts(id.unwrap(), addrs)
}

#[tokio::test(flavor = "multi_thread")]
async fn fan_in_256() {
    const N: usize = 256;
    let b = Proc::spawn("fanin-b");
    let sb = b
        .ok("start", json!({"role": "peer", "listen_ip": "127.0.0.1"}))
        .await;
    let target = parse_peer_addr(sb["addr"].as_str().unwrap());
    let rss0 = b.ok("stats", json!({})).await["rss_kb"].as_u64().unwrap();

    // N independent endpoints in this test process, each with one connection.
    let mut eps = Vec::with_capacity(N);
    for _ in 0..N {
        let ep = Endpoint::builder(presets::Minimal)
            .clear_ip_transports()
            .bind_addr("127.0.0.1:0")
            .unwrap()
            .portmapper_config(PortmapperConfig::Disabled)
            .bind()
            .await
            .unwrap();
        eps.push(ep);
    }
    let t = Instant::now();
    let mut set = tokio::task::JoinSet::new();
    for ep in &eps {
        let ep = ep.clone();
        let target = target.clone();
        set.spawn(async move {
            let conn = ep.connect(target, ALPN).await.expect("connect");
            let (mut s, mut r) = conn.open_bi().await.unwrap();
            let payload = b"0123456789abcdef";
            s.write_all(b"E").await.unwrap();
            s.write_all(&(payload.len() as u32).to_be_bytes())
                .await
                .unwrap();
            s.write_all(payload).await.unwrap();
            let mut back = [0u8; 20];
            r.read_exact(&mut back).await.unwrap();
            assert_eq!(&back[4..], payload);
            s.finish().unwrap();
            conn
        });
    }
    let mut conns = vec![];
    while let Some(c) = set.join_next().await {
        conns.push(c.unwrap());
    }
    let all_ms = t.elapsed().as_secs_f64() * 1000.0;
    tokio::time::sleep(Duration::from_millis(500)).await;
    let st = b.ok("stats", json!({})).await;
    assert_eq!(st["conns"], json!(N), "inbound connections: {st}");
    println!(
        "RESULT fan_in conns={} all_connected_and_echoed_ms={:.0} rss_before_kb={} rss_after_kb={} per_conn_kb={:.0}",
        st["conns"],
        all_ms,
        rss0,
        st["rss_kb"],
        (st["rss_kb"].as_u64().unwrap() as f64 - rss0 as f64) / N as f64
    );
    for c in &conns {
        c.close(0u32.into(), b"done");
    }
    for ep in &eps {
        ep.close().await;
    }
    tokio::time::sleep(Duration::from_millis(500)).await;
    let st = b.ok("stats", json!({})).await;
    assert_eq!(st["conns"], json!(0), "connections left after close: {st}");
    b.stop().await;
}

#[tokio::test(flavor = "multi_thread")]
async fn protocol_errors_and_exit() {
    let p = Proc::spawn("errors");
    // Requests before start fail; stats works.
    assert_eq!(
        p.req("dial", json!({"addr": "iroh:?id=00"})).await["ok"],
        json!(false)
    );
    assert_eq!(p.req("bogus", json!({})).await["ok"], json!(false));
    p.ok("stats", json!({})).await;
    // relay_only without a relay is refused.
    assert_eq!(
        p.req("start", json!({"opts": {"relay_only": true}})).await["ok"],
        json!(false)
    );
    p.ok("start", json!({"listen_ip": "127.0.0.1"})).await;
    // Unreachable peer: the dial times out.
    let ghost = SecretKey::from_bytes(&[9; 32]).public();
    let ghost_addr = format!("iroh:?id={ghost}&ip=127.0.0.1%3A9");
    let d = p
        .req("dial", json!({"addr": ghost_addr, "timeout_ms": 1000}))
        .await;
    assert_eq!(d["ok"], json!(false), "{d}");
    p.stop().await;

    // The process also exits when standard input closes.
    let mut q = Proc::spawn("eof");
    q.ok("start", json!({"listen_ip": "127.0.0.1"})).await;
    drop(q.stdin.into_inner());
    let st = tokio::time::timeout(Duration::from_secs(10), q.child.wait())
        .await
        .expect("exit on EOF")
        .unwrap();
    assert!(st.success());
}
