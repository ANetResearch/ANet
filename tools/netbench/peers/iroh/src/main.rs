//! peer-iroh: the iroh bench peer of ANet-Network-Bench.
//!
//! Implements `tools/netbench/PROTOCOL.md` (version 1): newline-delimited JSON
//! requests on standard input, responses and events on standard output, logs
//! on standard error.

mod addr;
mod peer;
mod relay;
mod services;

use std::sync::{Arc, Mutex};

use anyhow::{Result, anyhow, bail};
use serde_json::{Map, Value, json};
use tokio::{
    io::{AsyncBufReadExt, AsyncWriteExt, BufReader},
    sync::mpsc,
};
use tracing::{debug, error};

use crate::{peer::Peer, relay::Relay};

const USAGE: &str = "usage: peer-iroh --stdio [--log-level error|warn|info|debug|trace]";

/// Single writer for standard output: one JSON object per line.
#[derive(Clone)]
pub struct Out(mpsc::UnboundedSender<Option<String>>);

impl Out {
    fn line(&self, v: Value) {
        let _ = self.0.send(Some(v.to_string()));
    }

    pub fn event(&self, v: Value) {
        self.line(v);
    }

    fn respond(&self, id: &Value, res: Result<Value>) {
        let mut obj = Map::new();
        obj.insert("id".into(), id.clone());
        match res {
            Ok(Value::Object(fields)) => {
                obj.insert("ok".into(), Value::Bool(true));
                for (k, v) in fields {
                    obj.insert(k, v);
                }
            }
            Ok(other) => {
                obj.insert("ok".into(), Value::Bool(true));
                obj.insert("result".into(), other);
            }
            Err(e) => {
                obj.insert("ok".into(), Value::Bool(false));
                obj.insert("error".into(), Value::String(format!("{e:#}")));
            }
        }
        self.line(Value::Object(obj));
    }

    fn close(&self) {
        let _ = self.0.send(None);
    }
}

/// Resident set size from /proc/self/status (Linux); `None` elsewhere.
pub fn rss_kb() -> Option<u64> {
    let s = std::fs::read_to_string("/proc/self/status").ok()?;
    s.lines()
        .find(|l| l.starts_with("VmRSS:"))
        .and_then(|l| l.split_whitespace().nth(1))
        .and_then(|v| v.parse().ok())
}

#[derive(Clone)]
enum Role {
    Peer(Arc<Peer>),
    Relay(Arc<Relay>),
}

struct App {
    out: Out,
    role: Mutex<Option<Role>>,
}

fn idle_stats() -> Value {
    json!({ "rss_kb": rss_kb(), "conns": 0, "streams": 0, "wire": null })
}

impl App {
    fn role(&self) -> Option<Role> {
        self.role.lock().expect("poisoned").clone()
    }

    fn peer(&self) -> Result<Arc<Peer>> {
        match self.role() {
            Some(Role::Peer(p)) => Ok(p),
            Some(Role::Relay(_)) => bail!("unsupported for role relay"),
            None => bail!("not started"),
        }
    }

    async fn start(&self, req: &Value) -> Result<Value> {
        if self.role().is_some() {
            bail!("already started");
        }
        let role = req.get("role").and_then(Value::as_str).unwrap_or("peer");
        let (r, res) = match role {
            "peer" => {
                let (p, res) = Peer::start(req, self.out.clone()).await?;
                (Role::Peer(p), res)
            }
            "relay" => {
                let (r, res) = Relay::start(req).await?;
                (Role::Relay(Arc::new(r)), res)
            }
            other => bail!("unknown role {other:?}"),
        };
        *self.role.lock().expect("poisoned") = Some(r);
        Ok(res)
    }

    fn stats(&self) -> Value {
        match self.role() {
            Some(Role::Peer(p)) => p.stats(),
            Some(Role::Relay(r)) => r.stats(),
            None => idle_stats(),
        }
    }

    async fn shutdown(&self) {
        match self.role() {
            Some(Role::Peer(p)) => p.shutdown().await,
            Some(Role::Relay(r)) => r.shutdown().await,
            None => {}
        }
    }
}

async fn handle(app: Arc<App>, op: String, req: Value) -> Result<Value> {
    match op.as_str() {
        "dial" => app.peer()?.dial(&req).await,
        "path" => app.peer()?.path(&req),
        "wait_direct" => app.peer()?.wait_direct(&req).await,
        "rtt" => app.peer()?.rtt(&req).await,
        "send" => app.peer()?.send(&req).await,
        "hold" => app.peer()?.hold(&req).await,
        "close" => app.peer()?.close(&req),
        "stats" => Ok(app.stats()),
        other => bail!("unknown op {other:?}"),
    }
}

async fn run() -> Result<()> {
    let (tx, mut rx) = mpsc::unbounded_channel::<Option<String>>();
    let writer = tokio::spawn(async move {
        let mut stdout = tokio::io::stdout();
        while let Some(Some(line)) = rx.recv().await {
            let mut buf = line.into_bytes();
            buf.push(b'\n');
            if stdout.write_all(&buf).await.is_err() || stdout.flush().await.is_err() {
                break;
            }
        }
        let _ = stdout.flush().await;
    });
    let out = Out(tx);
    let app = Arc::new(App {
        out: out.clone(),
        role: Mutex::new(None),
    });

    let mut lines = BufReader::new(tokio::io::stdin()).lines();
    loop {
        let line = match lines.next_line().await {
            Ok(Some(l)) => l,
            Ok(None) => break,
            Err(e) => {
                error!("stdin: {e}");
                break;
            }
        };
        if line.trim().is_empty() {
            continue;
        }
        let req: Value = match serde_json::from_str(&line) {
            Ok(v @ Value::Object(_)) => v,
            Ok(_) => {
                out.respond(&Value::Null, Err(anyhow!("request is not a JSON object")));
                continue;
            }
            Err(e) => {
                out.respond(&Value::Null, Err(anyhow!("invalid JSON: {e}")));
                continue;
            }
        };
        let id = req.get("id").cloned().unwrap_or(Value::Null);
        let op = req
            .get("op")
            .and_then(Value::as_str)
            .unwrap_or("")
            .to_string();
        debug!(%op, "request");
        match op.as_str() {
            // `start` runs before the next request is read, so requests
            // pipelined behind it see the started endpoint.
            "start" => {
                let res = app.start(&req).await;
                out.respond(&id, res);
            }
            "stop" => {
                app.shutdown().await;
                out.respond(&id, Ok(json!({})));
                break;
            }
            _ => {
                let app = app.clone();
                let out = out.clone();
                tokio::spawn(async move {
                    let res = handle(app, op, req).await;
                    out.respond(&id, res);
                });
            }
        }
    }
    app.shutdown().await;
    out.close();
    let _ = writer.await;
    Ok(())
}

fn main() {
    let mut stdio = false;
    let mut level = "info".to_string();
    let mut args = std::env::args().skip(1);
    while let Some(a) = args.next() {
        match a.as_str() {
            "--stdio" => stdio = true,
            "--log-level" => match args.next() {
                Some(l) => level = l,
                None => {
                    eprintln!("{USAGE}");
                    std::process::exit(2);
                }
            },
            "--version" | "-V" => {
                println!(
                    "peer-iroh {} (iroh 1.7, protocol 1)",
                    env!("CARGO_PKG_VERSION")
                );
                return;
            }
            "--help" | "-h" => {
                println!("{USAGE}");
                return;
            }
            other => {
                eprintln!("unknown argument {other:?}\n{USAGE}");
                std::process::exit(2);
            }
        }
    }
    if !stdio {
        eprintln!("{USAGE}");
        std::process::exit(2);
    }

    let filter = std::env::var("RUST_LOG").unwrap_or_else(|_| format!("warn,peer_iroh={level}"));
    tracing_subscriber::fmt()
        .with_env_filter(tracing_subscriber::EnvFilter::new(filter))
        .with_writer(std::io::stderr)
        .with_ansi(false)
        .init();

    let mut rt = tokio::runtime::Builder::new_multi_thread();
    rt.enable_all();
    if let Some(n) = std::env::var("PEER_IROH_WORKERS")
        .ok()
        .and_then(|v| v.parse::<usize>().ok())
    {
        rt.worker_threads(n.max(1));
    }
    let rt = rt.build().expect("tokio runtime");
    let code = match rt.block_on(run()) {
        Ok(()) => 0,
        Err(e) => {
            error!("{e:#}");
            1
        }
    };
    // Standard input is read on a blocking thread that cannot be interrupted;
    // exit without waiting for it.
    std::process::exit(code);
}
