//! Opaque dial strings exchanged through the driver.
//!
//! Peer `addr`:  `iroh:?id=<endpoint id, hex>[&relay=<relay URL>][&ip=<socket address>]...`
//! Relay `addr`: `iroh-relay:?url=<relay URL>[&qad=<UDP port>][&ca=<certificate, DER, hex>]`
//!
//! Values are form-urlencoded. The driver treats both strings as opaque.

use std::{net::SocketAddr, str::FromStr};

use anyhow::{Context, Result, anyhow, bail};
use iroh::{EndpointAddr, EndpointId, RelayUrl, TransportAddr};
use url::form_urlencoded;

const PEER_PREFIX: &str = "iroh:?";
const RELAY_PREFIX: &str = "iroh-relay:?";

/// Encodes an endpoint address as a peer `addr` string.
pub fn encode_peer(addr: &EndpointAddr) -> String {
    let mut q = form_urlencoded::Serializer::new(String::new());
    q.append_pair("id", &addr.id.to_string());
    for url in addr.relay_urls() {
        q.append_pair("relay", url.as_str());
    }
    for ip in addr.ip_addrs() {
        q.append_pair("ip", &ip.to_string());
    }
    format!("{PEER_PREFIX}{}", q.finish())
}

/// Parses a peer `addr` string produced by [`encode_peer`].
pub fn parse_peer(s: &str) -> Result<EndpointAddr> {
    let query = s
        .strip_prefix(PEER_PREFIX)
        .ok_or_else(|| anyhow!("not an iroh peer addr"))?;
    let mut id: Option<EndpointId> = None;
    let mut addrs: Vec<TransportAddr> = Vec::new();
    for (k, v) in form_urlencoded::parse(query.as_bytes()) {
        match k.as_ref() {
            "id" => id = Some(EndpointId::from_str(&v).map_err(|e| anyhow!("bad id: {e}"))?),
            "relay" => addrs.push(TransportAddr::Relay(
                RelayUrl::from_str(&v).map_err(|e| anyhow!("bad relay url: {e}"))?,
            )),
            "ip" => addrs.push(TransportAddr::Ip(
                SocketAddr::from_str(&v).context("bad ip address")?,
            )),
            _ => {}
        }
    }
    let id = id.ok_or_else(|| anyhow!("addr has no id"))?;
    Ok(EndpointAddr::from_parts(id, addrs))
}

/// What a peer needs to use a relay started by this program.
#[derive(Debug, Clone)]
pub struct RelayAddr {
    pub url: RelayUrl,
    /// UDP port of the relay's QUIC address discovery (QAD) service.
    pub qad_port: Option<u16>,
    /// Self-signed certificate of the relay, trusted as the only root.
    pub ca_der: Option<Vec<u8>>,
}

pub fn encode_relay(r: &RelayAddr) -> String {
    let mut q = form_urlencoded::Serializer::new(String::new());
    q.append_pair("url", r.url.as_str());
    if let Some(p) = r.qad_port {
        q.append_pair("qad", &p.to_string());
    }
    if let Some(ca) = &r.ca_der {
        q.append_pair("ca", &hex_encode(ca));
    }
    format!("{RELAY_PREFIX}{}", q.finish())
}

/// Parses a relay `addr`. A bare `https://` or `http://` URL is accepted as well;
/// it is then verified against the compiled-in web PKI roots.
pub fn parse_relay(s: &str) -> Result<RelayAddr> {
    if s.starts_with("https://") || s.starts_with("http://") {
        return Ok(RelayAddr {
            url: RelayUrl::from_str(s).map_err(|e| anyhow!("bad relay url: {e}"))?,
            qad_port: None,
            ca_der: None,
        });
    }
    let query = s
        .strip_prefix(RELAY_PREFIX)
        .ok_or_else(|| anyhow!("not an iroh relay addr"))?;
    let mut url = None;
    let mut qad_port = None;
    let mut ca_der = None;
    for (k, v) in form_urlencoded::parse(query.as_bytes()) {
        match k.as_ref() {
            "url" => url = Some(RelayUrl::from_str(&v).map_err(|e| anyhow!("bad relay url: {e}"))?),
            "qad" => qad_port = Some(v.parse::<u16>().context("bad qad port")?),
            "ca" => ca_der = Some(hex_decode(&v)?),
            _ => {}
        }
    }
    Ok(RelayAddr {
        url: url.ok_or_else(|| anyhow!("relay addr has no url"))?,
        qad_port,
        ca_der,
    })
}

pub fn hex_encode(b: &[u8]) -> String {
    const D: &[u8; 16] = b"0123456789abcdef";
    let mut s = String::with_capacity(b.len() * 2);
    for x in b {
        s.push(D[(x >> 4) as usize] as char);
        s.push(D[(x & 15) as usize] as char);
    }
    s
}

pub fn hex_decode(s: &str) -> Result<Vec<u8>> {
    let s = s.trim();
    if !s.len().is_multiple_of(2) {
        bail!("odd number of hexadecimal digits");
    }
    let nib = |c: u8| -> Result<u8> {
        Ok(match c {
            b'0'..=b'9' => c - b'0',
            b'a'..=b'f' => c - b'a' + 10,
            b'A'..=b'F' => c - b'A' + 10,
            _ => bail!("invalid hexadecimal digit"),
        })
    };
    s.as_bytes()
        .chunks(2)
        .map(|p| Ok(nib(p[0])? << 4 | nib(p[1])?))
        .collect()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn hex_roundtrip() {
        let v: Vec<u8> = (0..=255).collect();
        assert_eq!(hex_decode(&hex_encode(&v)).unwrap(), v);
        assert!(hex_decode("abc").is_err());
        assert!(hex_decode("zz").is_err());
    }

    #[test]
    fn peer_addr_roundtrip() {
        let key = iroh::SecretKey::from_bytes(&[7u8; 32]);
        let url = RelayUrl::from_str("https://127.0.0.1:4433/").unwrap();
        let a = EndpointAddr::new(key.public())
            .with_relay_url(url)
            .with_ip_addr("127.0.0.1:5000".parse().unwrap())
            .with_ip_addr("[::1]:5001".parse().unwrap());
        let s = encode_peer(&a);
        assert_eq!(parse_peer(&s).unwrap(), a);
    }

    #[test]
    fn relay_addr_roundtrip() {
        let r = RelayAddr {
            url: RelayUrl::from_str("https://10.0.0.1:4433/").unwrap(),
            qad_port: Some(4433),
            ca_der: Some(vec![1, 2, 3, 250]),
        };
        let p = parse_relay(&encode_relay(&r)).unwrap();
        assert_eq!(p.url, r.url);
        assert_eq!(p.qad_port, r.qad_port);
        assert_eq!(p.ca_der, r.ca_der);
    }
}
