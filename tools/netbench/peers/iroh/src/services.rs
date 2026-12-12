//! The three stream services of PROTOCOL.md ("Streams between peers") and the
//! client side of each exchange.
//!
//! Every stream is a QUIC bidirectional stream whose first byte selects the
//! service: `E` echo, `S` sink, `H` hold.

use std::{
    sync::{
        Arc,
        atomic::{AtomicI64, Ordering},
    },
    time::{Duration, Instant},
};

use anyhow::{Result, anyhow, bail};
use iroh::endpoint::{Connection, ReadExactError, RecvStream, SendStream, VarInt};
use tracing::debug;

pub const SVC_ECHO: u8 = b'E';
pub const SVC_SINK: u8 = b'S';
pub const SVC_HOLD: u8 = b'H';

/// Largest echo frame accepted (the length prefix is 32 bits).
const MAX_ECHO_FRAME: usize = 64 << 20;

/// Increments a shared gauge on creation and decrements it on drop.
#[derive(Debug)]
pub struct Gauge(Arc<AtomicI64>);

impl Gauge {
    pub fn new(counter: &Arc<AtomicI64>) -> Self {
        counter.fetch_add(1, Ordering::Relaxed);
        Self(counter.clone())
    }
}

impl Drop for Gauge {
    fn drop(&mut self) {
        self.0.fetch_sub(1, Ordering::Relaxed);
    }
}

pub fn ms(d: Duration) -> f64 {
    d.as_secs_f64() * 1000.0
}

/// Serves every bidirectional stream the remote opens on `conn` until the
/// connection closes. Holds one `conns` gauge for the connection's lifetime.
pub async fn serve_connection(conn: Connection, conns: Arc<AtomicI64>, streams: Arc<AtomicI64>) {
    let _conn_gauge = Gauge::new(&conns);
    loop {
        match conn.accept_bi().await {
            Ok((send, recv)) => {
                let g = Gauge::new(&streams);
                tokio::spawn(async move {
                    let _g = g;
                    if let Err(e) = serve_stream(send, recv).await {
                        debug!("stream service ended: {e:#}");
                    }
                });
            }
            Err(e) => {
                debug!(remote = %conn.remote_id().fmt_short(), "connection ended: {e}");
                break;
            }
        }
    }
}

/// Reads exactly `buf.len()` bytes. Returns `Ok(false)` on a clean end of
/// stream before the first byte.
async fn read_exact_or_eof(recv: &mut RecvStream, buf: &mut [u8]) -> Result<bool> {
    match recv.read_exact(buf).await {
        Ok(()) => Ok(true),
        Err(ReadExactError::FinishedEarly(0)) => Ok(false),
        Err(e) => Err(e.into()),
    }
}

async fn serve_stream(mut send: SendStream, mut recv: RecvStream) -> Result<()> {
    let mut svc = [0u8; 1];
    if !read_exact_or_eof(&mut recv, &mut svc).await? {
        send.finish()?;
        return Ok(());
    }
    match svc[0] {
        SVC_ECHO => {
            let mut hdr = [0u8; 4];
            let mut buf = Vec::new();
            while read_exact_or_eof(&mut recv, &mut hdr).await? {
                let n = u32::from_be_bytes(hdr) as usize;
                if n > MAX_ECHO_FRAME {
                    send.reset(VarInt::from_u32(2))?;
                    bail!("echo frame of {n} bytes is too large");
                }
                buf.resize(n, 0);
                recv.read_exact(&mut buf).await?;
                send.write_all(&hdr).await?;
                send.write_all(&buf).await?;
            }
            send.finish()?;
        }
        SVC_SINK => {
            let mut hdr = [0u8; 8];
            recv.read_exact(&mut hdr).await?;
            let want = u64::from_be_bytes(hdr);
            let mut got: u64 = 0;
            while got < want {
                let max = (want - got).min(1 << 20) as usize;
                match recv.read_chunk(max).await {
                    Ok(Some(chunk)) => got += chunk.len() as u64,
                    Ok(None) => break,
                    Err(e) => {
                        debug!("sink read ended after {got} bytes: {e}");
                        break;
                    }
                }
            }
            send.write_all(&got.to_be_bytes()).await?;
            send.finish()?;
        }
        SVC_HOLD => {
            while let Ok(Some(_)) = recv.read_chunk(64 * 1024).await {}
            let _ = send.finish();
        }
        other => {
            let _ = recv.stop(VarInt::from_u32(1));
            let _ = send.reset(VarInt::from_u32(1));
            bail!("unknown service byte 0x{other:02x}");
        }
    }
    Ok(())
}

/// One `E` stream with no frames: open, send the service byte, finish, and
/// wait for the remote to finish. Proves the connection carries a stream.
pub async fn empty_echo(conn: &Connection, streams: &Arc<AtomicI64>) -> Result<()> {
    let _g = Gauge::new(streams);
    let (mut send, mut recv) = conn.open_bi().await?;
    send.write_all(&[SVC_ECHO]).await?;
    send.finish()?;
    let rest = recv.read_to_end(16).await?;
    if !rest.is_empty() {
        bail!("empty echo returned {} bytes", rest.len());
    }
    Ok(())
}

/// `rtt`: one `E` stream, `count` round trips of `size`-byte frames.
pub async fn echo_rtt(
    conn: &Connection,
    streams: &Arc<AtomicI64>,
    size: usize,
    count: usize,
    interval: Duration,
) -> Result<Vec<f64>> {
    if size > MAX_ECHO_FRAME {
        bail!("size exceeds {MAX_ECHO_FRAME} bytes");
    }
    let _g = Gauge::new(streams);
    let (mut send, mut recv) = conn.open_bi().await?;
    send.write_all(&[SVC_ECHO]).await?;
    let mut frame = Vec::with_capacity(4 + size);
    frame.extend_from_slice(&(size as u32).to_be_bytes());
    frame.extend((0..size).map(|i| (i % 251) as u8));
    let mut back = vec![0u8; frame.len()];
    let mut samples = Vec::with_capacity(count);
    for i in 0..count {
        let t = Instant::now();
        send.write_all(&frame).await?;
        recv.read_exact(&mut back).await?;
        samples.push(ms(t.elapsed()));
        if back != frame {
            bail!("echo frame {i} came back altered");
        }
        if !interval.is_zero() && i + 1 < count {
            tokio::time::sleep(interval).await;
        }
    }
    send.finish()?;
    let _ = recv.read_to_end(16).await;
    Ok(samples)
}

/// `send`: one `S` stream carrying `total` bytes in `chunk`-byte writes.
/// Returns the elapsed time from the first byte written until the receiver's
/// count arrived, and that count.
pub async fn sink_send(
    conn: &Connection,
    streams: &Arc<AtomicI64>,
    total: u64,
    chunk: usize,
) -> Result<(f64, u64)> {
    let chunk = chunk.max(1);
    let data = bytes::Bytes::from(vec![0x5au8; (total.min(chunk as u64)) as usize]);
    let _g = Gauge::new(streams);
    let (mut send, mut recv) = conn.open_bi().await?;
    let t = Instant::now();
    let mut hdr = [0u8; 9];
    hdr[0] = SVC_SINK;
    hdr[1..].copy_from_slice(&total.to_be_bytes());
    send.write_all(&hdr).await?;
    let mut left = total;
    while left > 0 {
        let k = left.min(chunk as u64) as usize;
        send.write_chunk(data.slice(..k)).await?;
        left -= k as u64;
    }
    send.finish()?;
    let mut count = [0u8; 8];
    recv.read_exact(&mut count)
        .await
        .map_err(|e| anyhow!("waiting for the receiver's count: {e}"))?;
    let elapsed = ms(t.elapsed());
    Ok((elapsed, u64::from_be_bytes(count)))
}

/// A held `H` stream; dropping it ends the stream and releases its gauge.
#[derive(Debug)]
pub struct HeldStream {
    _send: SendStream,
    _recv: RecvStream,
    _gauge: Gauge,
}

/// Opens one `H` stream.
pub async fn open_hold(conn: &Connection, streams: &Arc<AtomicI64>) -> Result<HeldStream> {
    let gauge = Gauge::new(streams);
    let (mut send, recv) = conn.open_bi().await?;
    send.write_all(&[SVC_HOLD]).await?;
    Ok(HeldStream {
        _send: send,
        _recv: recv,
        _gauge: gauge,
    })
}
