//! `role: peer`: one iroh endpoint, one ALPN, the E/S/H services, and the
//! connection-level requests of PROTOCOL.md.

use std::{
    collections::HashMap,
    net::{IpAddr, Ipv4Addr, Ipv6Addr, SocketAddr},
    sync::{
        Arc, Mutex,
        atomic::{AtomicI64, AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

use anyhow::{Context, Result, anyhow, bail};
use iroh::{
    Endpoint, EndpointAddr, EndpointId, RelayConfig, RelayMap, RelayMode, SecretKey, Watcher,
    endpoint::{Connection, PathList, PortmapperConfig, QuicTransportConfig, VarInt, presets},
    tls::CaTlsConfig,
};
use n0_future::StreamExt;
use serde_json::{Value, json};
use tracing::{info, warn};

use crate::{
    Out,
    addr::{self, hex_decode},
    services::{self, HeldStream, ms},
};

pub const ALPN: &[u8] = b"anet-bench/1";

/// Default limit for concurrent bidirectional streams the remote may open.
const DEFAULT_MAX_STREAMS: u32 = 8192;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum PathKind {
    Direct,
    Relay,
    Unknown,
}

impl PathKind {
    pub fn as_str(self) -> &'static str {
        match self {
            PathKind::Direct => "direct",
            PathKind::Relay => "relay",
            PathKind::Unknown => "unknown",
        }
    }
}

/// Kind and RTT of the path the connection currently selects for sending.
fn selected(paths: &PathList<'_>) -> (PathKind, Option<Duration>) {
    for p in paths.iter() {
        if p.is_selected() {
            let kind = if p.is_ip() {
                PathKind::Direct
            } else if p.is_relay() {
                PathKind::Relay
            } else {
                PathKind::Unknown
            };
            return (kind, Some(p.rtt()));
        }
    }
    (PathKind::Unknown, None)
}

#[derive(Debug)]
struct PathTrack {
    kind: PathKind,
    /// First moment the selected path was direct.
    first_direct: Option<Instant>,
    /// Kind last reported to the driver (dial result or `path` event);
    /// `None` until the dial has answered.
    reported: Option<PathKind>,
}

struct ConnEntry {
    conn: Connection,
    remote: EndpointId,
    dial_start: Instant,
    track: Arc<Mutex<PathTrack>>,
    holds: Mutex<Vec<HeldStream>>,
}

pub struct Peer {
    ep: Endpoint,
    out: Out,
    conns: Mutex<HashMap<String, Arc<ConnEntry>>>,
    next_handle: AtomicU64,
    open_conns: Arc<AtomicI64>,
    open_streams: Arc<AtomicI64>,
}

fn opt_u64(v: &Value, key: &str) -> Option<u64> {
    v.get(key)
        .and_then(|x| x.as_u64().or_else(|| x.as_f64().map(|f| f as u64)))
}

fn opt_f64(v: &Value, key: &str) -> Option<f64> {
    v.get(key).and_then(Value::as_f64)
}

fn opt_bool(v: &Value, key: &str) -> Option<bool> {
    v.get(key).and_then(Value::as_bool)
}

impl Peer {
    /// Handles `start` with `role: peer`.
    pub async fn start(req: &Value, out: Out) -> Result<(Arc<Peer>, Value)> {
        let t0 = Instant::now();
        let opts = req.get("opts").cloned().unwrap_or(Value::Null);
        let listen_ip: IpAddr = req
            .get("listen_ip")
            .and_then(Value::as_str)
            .unwrap_or("0.0.0.0")
            .parse()
            .context("listen_ip")?;
        let port = opt_u64(req, "port").unwrap_or(0);
        let port = u16::try_from(port).context("port")?;
        let direct = opt_bool(req, "direct").unwrap_or(true);
        let relay = req
            .get("relay")
            .and_then(Value::as_str)
            .filter(|s| !s.is_empty());

        let max_streams = opt_u64(&opts, "max_streams").unwrap_or(DEFAULT_MAX_STREAMS as u64);
        let transport = QuicTransportConfig::builder()
            .max_concurrent_bidi_streams(VarInt::from_u32(max_streams.min(u32::MAX as u64) as u32))
            .build();

        // presets::Minimal sets only the crypto provider: no address lookup
        // (no n0 DNS, no pkarr publishing) and no relays.
        // `opts.relay_only`: no IP transport at all, so every packet goes
        // through the relay (models a peer that can never get a direct path).
        let relay_only = opt_bool(&opts, "relay_only").unwrap_or(false);
        if relay_only && relay.is_none() {
            bail!("opts.relay_only requires relay");
        }
        let mut b = Endpoint::builder(presets::Minimal)
            .alpns(vec![ALPN.to_vec()])
            .transport_config(transport)
            .clear_ip_transports();
        if !relay_only {
            b = b
                .bind_addr(SocketAddr::new(listen_ip, port))
                .map_err(|e| anyhow!("bind address: {e}"))?;
            // `opts.ipv6`: with an IPv4 wildcard `listen_ip`, also bind `[::]`.
            if listen_ip == IpAddr::V4(Ipv4Addr::UNSPECIFIED)
                && opt_bool(&opts, "ipv6").unwrap_or(false)
            {
                b = b
                    .bind_addr(SocketAddr::new(Ipv6Addr::UNSPECIFIED.into(), port))
                    .map_err(|e| anyhow!("bind address: {e}"))?;
            }
        }
        if !opt_bool(&opts, "portmapper").unwrap_or(false) {
            b = b.portmapper_config(PortmapperConfig::Disabled);
        }
        if let Some(seed) = req.get("key_seed").and_then(Value::as_str) {
            let bytes: [u8; 32] = hex_decode(seed)?
                .try_into()
                .map_err(|_| anyhow!("key_seed must be 64 hexadecimal digits"))?;
            b = b.secret_key(SecretKey::from_bytes(&bytes));
        }
        let relay_addr = match relay {
            Some(s) => Some(addr::parse_relay(s).context("relay")?),
            None => None,
        };
        match &relay_addr {
            Some(r) => {
                // `opts.qad: false` ignores the relay's QUIC address discovery.
                let quic = r
                    .qad_port
                    .filter(|_| opt_bool(&opts, "qad").unwrap_or(true))
                    .map(iroh_relay::RelayQuicConfig::new);
                let cfg = RelayConfig::new(r.url.clone(), quic);
                b = b.relay_mode(RelayMode::Custom(RelayMap::from_iter([cfg])));
                if let Some(ca) = &r.ca_der {
                    let cert = rustls::pki_types::CertificateDer::from(ca.clone());
                    b = b.ca_tls_config(CaTlsConfig::custom_roots([cert]));
                }
            }
            None => b = b.relay_mode(RelayMode::Disabled),
        }

        let ep = b.bind().await.map_err(|e| anyhow!("bind: {e}"))?;
        let bind_ms = ms(t0.elapsed());

        let mut online_ms = None;
        if let Some(r) = &relay_addr {
            let wait = Duration::from_millis(opt_u64(&opts, "online_timeout_ms").unwrap_or(10_000));
            match tokio::time::timeout(wait, ep.online()).await {
                Ok(()) => online_ms = Some(ms(t0.elapsed())),
                Err(_) => {
                    ep.close().await;
                    bail!(
                        "relay {} not reachable within {} ms",
                        r.url,
                        wait.as_millis()
                    );
                }
            }
        }

        let mut ea = EndpointAddr::new(ep.id());
        if let Some(r) = &relay_addr {
            ea = ea.with_relay_url(r.url.clone());
        }
        if direct && !relay_only {
            for ip in direct_addrs(&ep, listen_ip).await {
                ea = ea.with_ip_addr(ip);
            }
        }
        let addr = addr::encode_peer(&ea);
        info!(
            id = %ep.id(),
            bind_ms,
            online_ms,
            bound = ?ep.bound_sockets(),
            "endpoint ready"
        );

        let peer = Arc::new(Peer {
            ep: ep.clone(),
            out,
            conns: Mutex::new(HashMap::new()),
            next_handle: AtomicU64::new(1),
            open_conns: Arc::new(AtomicI64::new(0)),
            open_streams: Arc::new(AtomicI64::new(0)),
        });
        let acceptor = peer.clone();
        tokio::spawn(async move { acceptor.accept_loop().await });
        Ok((
            peer,
            json!({ "peer_id": ep.id().to_string(), "addr": addr }),
        ))
    }

    async fn accept_loop(self: Arc<Self>) {
        while let Some(incoming) = self.ep.accept().await {
            let conns = self.open_conns.clone();
            let streams = self.open_streams.clone();
            tokio::spawn(async move {
                match incoming.await {
                    Ok(conn) => services::serve_connection(conn, conns, streams).await,
                    Err(e) => warn!("incoming connection failed: {e}"),
                }
            });
        }
    }

    fn entry(&self, req: &Value) -> Result<Arc<ConnEntry>> {
        let h = req
            .get("conn")
            .and_then(Value::as_str)
            .ok_or_else(|| anyhow!("missing conn"))?;
        self.conns
            .lock()
            .expect("poisoned")
            .get(h)
            .cloned()
            .ok_or_else(|| anyhow!("unknown conn {h}"))
    }

    pub async fn dial(&self, req: &Value) -> Result<Value> {
        let t0 = Instant::now();
        let target = addr::parse_peer(
            req.get("addr")
                .and_then(Value::as_str)
                .ok_or_else(|| anyhow!("missing addr"))?,
        )?;
        let timeout =
            Duration::from_secs_f64(opt_f64(req, "timeout_ms").unwrap_or(15_000.0) / 1000.0);
        let deadline = tokio::time::Instant::from_std(t0 + timeout);
        let fresh = opt_bool(req, "fresh").unwrap_or(true);

        // fresh=true: drop every handle to this remote (open or already closed);
        // fresh=false: reuse an open one.
        let existing: Vec<(String, Arc<ConnEntry>)> = {
            let mut map = self.conns.lock().expect("poisoned");
            let keys: Vec<String> = map
                .iter()
                .filter(|(_, e)| {
                    e.remote == target.id && (fresh || e.conn.close_reason().is_none())
                })
                .map(|(k, _)| k.clone())
                .collect();
            if fresh {
                keys.iter().filter_map(|k| map.remove_entry(k)).collect()
            } else {
                keys.iter()
                    .filter_map(|k| map.get(k).map(|e| (k.clone(), e.clone())))
                    .collect()
            }
        };
        if !fresh && let Some((h, e)) = existing.first().cloned() {
            tokio::time::timeout_at(deadline, services::empty_echo(&e.conn, &self.open_streams))
                .await
                .map_err(|_| anyhow!("timeout"))??;
            let (kind, _) = selected(&e.conn.paths());
            return Ok(json!({ "conn": h, "ms": ms(t0.elapsed()), "path": kind.as_str() }));
        }
        for (_, e) in existing {
            e.holds.lock().expect("poisoned").clear();
            e.conn.close(VarInt::from_u32(0), b"fresh dial");
        }

        let handle = format!("c{}", self.next_handle.fetch_add(1, Ordering::Relaxed));
        let conn = tokio::time::timeout_at(deadline, self.ep.connect(target.clone(), ALPN))
            .await
            .map_err(|_| anyhow!("timeout"))?
            .map_err(|e| anyhow!("connect: {e}"))?;
        let handshake_ms = ms(t0.elapsed());

        let track = Arc::new(Mutex::new(PathTrack {
            kind: PathKind::Unknown,
            first_direct: None,
            reported: None,
        }));
        self.spawn_path_watcher(handle.clone(), conn.clone(), track.clone(), t0);
        tokio::spawn(services::serve_connection(
            conn.clone(),
            self.open_conns.clone(),
            self.open_streams.clone(),
        ));

        let probe =
            tokio::time::timeout_at(deadline, services::empty_echo(&conn, &self.open_streams))
                .await;
        match probe {
            Ok(Ok(())) => {}
            Ok(Err(e)) => {
                conn.close(VarInt::from_u32(1), b"dial failed");
                return Err(e.context("first echo exchange"));
            }
            Err(_) => {
                conn.close(VarInt::from_u32(1), b"dial timeout");
                bail!("timeout");
            }
        }
        let elapsed = ms(t0.elapsed());
        let kind = {
            // Read the path under the lock the watcher uses, so the reported
            // kind and later `path` events stay in order.
            let mut t = track.lock().expect("poisoned");
            let (kind, _) = selected(&conn.paths());
            t.kind = kind;
            if kind == PathKind::Direct && t.first_direct.is_none() {
                t.first_direct = Some(Instant::now());
            }
            t.reported = Some(kind);
            kind
        };
        info!(conn = %handle, remote = %target.id.fmt_short(), handshake_ms, ms = elapsed, path = kind.as_str(), "dialled");
        let entry = Arc::new(ConnEntry {
            conn,
            remote: target.id,
            dial_start: t0,
            track,
            holds: Mutex::new(Vec::new()),
        });
        self.conns
            .lock()
            .expect("poisoned")
            .insert(handle.clone(), entry);
        Ok(json!({ "conn": handle, "ms": elapsed, "path": kind.as_str() }))
    }

    /// Follows the connection's path list, records the first direct path and
    /// emits `path` events once the dial has answered.
    fn spawn_path_watcher(
        &self,
        handle: String,
        conn: Connection,
        track: Arc<Mutex<PathTrack>>,
        dial_start: Instant,
    ) {
        let out = self.out.clone();
        tokio::spawn(async move {
            let mut stream = conn.paths_stream();
            while stream.next().await.is_some() {
                let now = Instant::now();
                let mut emit = None;
                let kind = {
                    // Re-read the current paths under the lock instead of using
                    // the (possibly older) snapshot from the stream.
                    let mut t = track.lock().expect("poisoned");
                    let (kind, _) = selected(&conn.paths());
                    if kind == t.kind {
                        continue;
                    }
                    t.kind = kind;
                    if kind == PathKind::Direct && t.first_direct.is_none() {
                        t.first_direct = Some(now);
                    }
                    if let Some(rep) = t.reported
                        && rep != kind
                    {
                        t.reported = Some(kind);
                        emit = Some(kind);
                    }
                    kind
                };
                info!(conn = %handle, since_dial_ms = ms(now - dial_start), path = kind.as_str(), "selected path changed");
                if let Some(kind) = emit {
                    out.event(json!({ "event": "path", "conn": handle, "path": kind.as_str() }));
                }
            }
        });
    }

    pub fn path(&self, req: &Value) -> Result<Value> {
        let e = self.entry(req)?;
        let (kind, rtt) = selected(&e.conn.paths());
        Ok(json!({ "path": kind.as_str(), "rtt_ms": rtt.map(ms) }))
    }

    pub async fn wait_direct(&self, req: &Value) -> Result<Value> {
        let t = Instant::now();
        let e = self.entry(req)?;
        let timeout =
            Duration::from_secs_f64(opt_f64(req, "timeout_ms").unwrap_or(15_000.0) / 1000.0);
        let (kind, _) = selected(&e.conn.paths());
        if kind == PathKind::Direct {
            let at = e.track.lock().expect("poisoned").first_direct.unwrap_or(t);
            let since = ms(at.saturating_duration_since(e.dial_start));
            return Ok(json!({ "ms": since, "since_dial_ms": since, "already": true }));
        }
        let conn = e.conn.clone();
        let waited = tokio::time::timeout(timeout, async move {
            let mut s = conn.paths_stream();
            s.wait_any(|p| p.is_selected() && p.is_ip()).await.is_some()
        })
        .await;
        let now = Instant::now();
        match waited {
            Ok(true) => Ok(json!({
                "ms": ms(now - t),
                "since_dial_ms": ms(now - e.dial_start),
                "already": false,
            })),
            Ok(false) => bail!("connection closed"),
            Err(_) => bail!("timeout"),
        }
    }

    pub async fn rtt(&self, req: &Value) -> Result<Value> {
        let e = self.entry(req)?;
        let size = opt_u64(req, "size").unwrap_or(64) as usize;
        let count = opt_u64(req, "count").unwrap_or(100) as usize;
        let interval =
            Duration::from_secs_f64(opt_f64(req, "interval_ms").unwrap_or(0.0).max(0.0) / 1000.0);
        let samples =
            services::echo_rtt(&e.conn, &self.open_streams, size, count, interval).await?;
        Ok(json!({ "samples_ms": samples }))
    }

    pub async fn send(&self, req: &Value) -> Result<Value> {
        let e = self.entry(req)?;
        let bytes = opt_u64(req, "bytes").ok_or_else(|| anyhow!("missing bytes"))?;
        let chunk = opt_u64(req, "chunk").unwrap_or(65536) as usize;
        let (elapsed, count) =
            services::sink_send(&e.conn, &self.open_streams, bytes, chunk).await?;
        Ok(json!({ "ms": elapsed, "bytes": count }))
    }

    pub async fn hold(&self, req: &Value) -> Result<Value> {
        let e = self.entry(req)?;
        let m = opt_u64(req, "streams").ok_or_else(|| anyhow!("missing streams"))? as usize;
        let timeout =
            Duration::from_secs_f64(opt_f64(req, "timeout_ms").unwrap_or(30_000.0) / 1000.0);
        let mut opened = Vec::with_capacity(m);
        let res = tokio::time::timeout(timeout, async {
            for _ in 0..m {
                opened.push(services::open_hold(&e.conn, &self.open_streams).await?);
            }
            // Barrier: one echo round trip after the H streams were queued.
            services::empty_echo(&e.conn, &self.open_streams).await
        })
        .await;
        let n = opened.len();
        e.holds.lock().expect("poisoned").extend(opened);
        match res {
            Ok(Ok(())) => Ok(json!({ "open": n })),
            Ok(Err(err)) => Err(err.context(format!("{n} of {m} streams opened"))),
            Err(_) => bail!("timeout ({n} of {m} streams opened)"),
        }
    }

    pub fn close(&self, req: &Value) -> Result<Value> {
        let h = req
            .get("conn")
            .and_then(Value::as_str)
            .ok_or_else(|| anyhow!("missing conn"))?;
        let e = self
            .conns
            .lock()
            .expect("poisoned")
            .remove(h)
            .ok_or_else(|| anyhow!("unknown conn {h}"))?;
        e.holds.lock().expect("poisoned").clear();
        e.conn.close(VarInt::from_u32(0), b"close");
        Ok(json!({}))
    }

    pub fn stats(&self) -> Value {
        let m = &self.ep.metrics().socket;
        let tx = m.send_ipv4.get() + m.send_ipv6.get() + m.send_relay.get();
        let rx = m.recv_data_ipv4.get() + m.recv_data_ipv6.get() + m.recv_data_relay.get();
        json!({
            "rss_kb": crate::rss_kb(),
            "conns": self.open_conns.load(Ordering::Relaxed).max(0),
            "streams": self.open_streams.load(Ordering::Relaxed).max(0),
            "wire": { "tx": tx, "rx": rx },
        })
    }

    pub async fn shutdown(&self) {
        let entries: Vec<Arc<ConnEntry>> = self
            .conns
            .lock()
            .expect("poisoned")
            .drain()
            .map(|(_, e)| e)
            .collect();
        for e in entries {
            e.holds.lock().expect("poisoned").clear();
            e.conn.close(VarInt::from_u32(0), b"stop");
        }
        let _ = tokio::time::timeout(Duration::from_secs(2), self.ep.close()).await;
    }
}

/// Direct addresses to publish when `direct` is true. A specific bind address
/// is published as bound; a wildcard bind publishes the interface addresses
/// iroh discovered (and QAD reflexive addresses, when a relay is used).
async fn direct_addrs(ep: &Endpoint, listen_ip: IpAddr) -> Vec<SocketAddr> {
    if !listen_ip.is_unspecified() {
        return ep.bound_sockets();
    }
    let mut watch = ep.watch_addr();
    let deadline = tokio::time::Instant::now() + Duration::from_secs(2);
    loop {
        let a = watch.get();
        let ips: Vec<SocketAddr> = a.ip_addrs().copied().collect();
        if !ips.is_empty() {
            return ips;
        }
        match tokio::time::timeout_at(deadline, watch.updated()).await {
            Ok(Ok(_)) => continue,
            _ => return ep.bound_sockets(),
        }
    }
}
