//! `role: relay`: an in-process iroh-relay server (relay over HTTPS plus the
//! QUIC address discovery service) with a self-signed certificate generated
//! at start. The certificate travels inside the relay `addr`, and peers trust
//! it as their only root, so no certificate files or system trust changes are
//! needed.

use std::{
    net::{IpAddr, SocketAddr, TcpListener, UdpSocket},
    str::FromStr,
    sync::Mutex,
};

use anyhow::{Context, Result, anyhow};
use iroh::RelayUrl;
use iroh_relay::server::{self, CertConfig, QuicConfig, RelayUrls, Server, TlsConfig};
use serde_json::{Value, json};
use tracing::info;

use crate::addr::{self, RelayAddr};

pub struct Relay {
    server: Mutex<Option<Server>>,
}

fn tcp_listener(addr: SocketAddr) -> Result<TcpListener> {
    let l = TcpListener::bind(addr).with_context(|| format!("bind tcp {addr}"))?;
    l.set_nonblocking(true)?;
    Ok(l)
}

impl Relay {
    pub async fn start(req: &Value) -> Result<(Relay, Value)> {
        let opts = req.get("opts").cloned().unwrap_or(Value::Null);
        let listen_ip: IpAddr = req
            .get("listen_ip")
            .and_then(Value::as_str)
            .unwrap_or("0.0.0.0")
            .parse()
            .context("listen_ip")?;
        let port = req.get("port").and_then(Value::as_u64).unwrap_or(0);
        let port = u16::try_from(port).context("port")?;
        // Host name or address written into the relay URL and the certificate.
        let host = match opts.get("relay_host").and_then(Value::as_str) {
            Some(h) => h.to_string(),
            None if listen_ip.is_unspecified() => "127.0.0.1".to_string(),
            None => listen_ip.to_string(),
        };

        // Relay protocol over HTTPS (TCP) on `port`; QAD (UDP) on the same port
        // number when it is free, else on any port.
        let https = tcp_listener(SocketAddr::new(listen_ip, port))?;
        let https_port = https.local_addr()?.port();
        let qad_port = match opts.get("qad_port").and_then(Value::as_u64) {
            Some(p) => u16::try_from(p).context("qad_port")?,
            None => match UdpSocket::bind(SocketAddr::new(listen_ip, https_port)) {
                Ok(s) => {
                    drop(s);
                    https_port
                }
                Err(_) => 0,
            },
        };
        // Plain HTTP (captive-portal probe) on any port.
        let http = tcp_listener(SocketAddr::new(listen_ip, 0))?;

        let url_host = match IpAddr::from_str(&host) {
            Ok(IpAddr::V6(v6)) => format!("[{v6}]"),
            _ => host.clone(),
        };
        let url = RelayUrl::from_str(&format!("https://{url_host}:{https_port}/"))
            .map_err(|e| anyhow!("relay url: {e}"))?;

        let mut names = vec![host.clone()];
        for n in ["localhost", "127.0.0.1"] {
            if !names.iter().any(|x| x == n) {
                names.push(n.to_string());
            }
        }
        let certified = rcgen::generate_simple_self_signed(names).context("certificate")?;
        let cert_der = certified.cert.der().clone();
        let key = rustls::pki_types::PrivateKeyDer::Pkcs8(
            rustls::pki_types::PrivatePkcs8KeyDer::from(certified.signing_key.serialize_der()),
        );
        let tls_server =
            rustls::ServerConfig::builder_with_provider(iroh_relay::tls::default_provider())
                .with_safe_default_protocol_versions()
                .context("tls versions")?
                .with_no_client_auth()
                .with_single_cert(vec![cert_der.clone()], key)
                .context("tls certificate")?;

        let mut relay_cfg = server::RelayConfig::from_http_listener(http)?;
        relay_cfg.tls = Some(TlsConfig::from_https_listener(
            https,
            CertConfig::Manual {
                server_config: tls_server,
            },
        )?);
        relay_cfg.key_cache_capacity = Some(4096);
        // Setting the relay URL enables relay protocol v3.
        relay_cfg.relay_urls =
            Some(RelayUrls::new([url.clone()]).map_err(|e| anyhow!("relay urls: {e}"))?);
        let mut cfg = server::ServerConfig::default();
        cfg.relay = Some(relay_cfg);
        // The QAD server reuses the HTTPS TLS configuration.
        cfg.quic = Some(QuicConfig::new(SocketAddr::new(listen_ip, qad_port)));

        let server = Server::spawn(cfg)
            .await
            .map_err(|e| anyhow!("relay server: {e}"))?;
        let qad = server.quic_addr().map(|a| a.port());
        let ra = RelayAddr {
            url: url.clone(),
            qad_port: qad,
            ca_der: Some(cert_der.to_vec()),
        };
        info!(
            %url,
            https = ?server.https_addr(),
            http = ?server.http_addr(),
            qad = ?server.quic_addr(),
            "relay ready"
        );
        Ok((
            Relay {
                server: Mutex::new(Some(server)),
            },
            json!({ "peer_id": url.to_string(), "addr": addr::encode_relay(&ra) }),
        ))
    }

    pub fn stats(&self) -> Value {
        let guard = self.server.lock().expect("poisoned");
        let Some(server) = guard.as_ref() else {
            return json!({ "rss_kb": crate::rss_kb(), "conns": 0, "streams": 0, "wire": null });
        };
        let m = &server.metrics().server;
        let conns = m.accepts.get().saturating_sub(m.disconnects.get());
        json!({
            "rss_kb": crate::rss_kb(),
            "conns": conns,
            "streams": 0,
            "wire": { "tx": m.bytes_sent.get(), "rx": m.bytes_recv.get() },
        })
    }

    pub async fn shutdown(&self) {
        let server = self.server.lock().expect("poisoned").take();
        if let Some(server) = server {
            let m = &server.metrics().server;
            info!(
                accepts = m.accepts.get(),
                bytes_relayed = m.bytes_sent.get(),
                dropped_recipient_queue = m.send_packets_dropped_recipient_queue.get(),
                qad_connections = m.qad_connections.get(),
                "relay stopping"
            );
            let _ =
                tokio::time::timeout(std::time::Duration::from_secs(2), server.shutdown()).await;
        }
    }
}
