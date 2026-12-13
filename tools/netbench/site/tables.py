#!/usr/bin/env python3
"""Print the result tables of the bench report as reStructuredText.

    python3 tools/netbench/site/tables.py tools/netbench/published/2026-12-12
    python3 tools/netbench/site/tables.py tools/netbench/published/2026-12-12 anet

reads the result files of one campaign (lab-*.json, loopback.json; for the
section "ANet end to end", anet-*.json) and prints the tables that
docs/topics/network-bench.rst includes. With "anet" it prints only that
section. Several directories may be given as "dir1,dir2": each file is
read from the first that has it. Values are rounded for reading; the files
keep them in full.
"""
import json
import math
import os
import sys

STACKS = ["tcp", "libp2p", "iroh", "easytier", "ironwood", "pinecone"]
NAT = [("cone-cone", "Cone and cone"), ("cone-sym", "Cone and symmetric"),
       ("sym-sym", "Symmetric and symmetric"), ("pub-sym", "Public and symmetric")]
# p2p-matrix result files of the anet stack: the NAT topologies of the lab,
# and anet-matrix.json for a run outside the lab (loopback).
ANET_MATRIX = NAT + [("matrix", "Loopback")]


def path_of(d, name):
    """The result file name.json in d, or in the first of several
    directories given as "dir1,dir2" that has it (a campaign's files first,
    earlier or provisional ones after them)."""
    for one in d.split(","):
        p = os.path.join(one, name + ".json")
        if os.path.exists(p):
            return p
    return None


def load(d, name):
    p = path_of(d, name)
    if p is None:
        return {}
    out = {}
    for r in json.load(open(p))["rows"]:
        out.setdefault(r["stack"], {})[(r["scenario"], r["metric"])] = r
    return out


def meta(d, name):
    p = path_of(d, name)
    return json.load(open(p)).get("meta", {}) if p else {}


TOPO = {"flat": "two public hosts, 20 ms per uplink", "cone-cone": "two cone NATs, 20 ms per uplink"}


def setting(d, name):
    """Where a result file was measured, for a table title, and whether its
    numbers are provisional: measured on loopback, on a host whose 1-minute
    load average was 4 or more, or marked so in the file."""
    m = meta(d, name)
    mode = m.get("mode", "")
    where = "loopback" if mode == "loopback" else TOPO.get(mode[4:], "lab " + mode[4:]) if mode.startswith("lab:") else mode
    load = m.get("load") or []
    provisional = bool(m.get("provisional")) or mode == "loopback" or not load or max(load) >= 4
    return where, (" (provisional)" if provisional else "")


def val(rows, stack, scenario, metric):
    r = rows.get(stack, {}).get((scenario, metric))
    if r is None or r["value"] is None:
        return None
    v = r["value"]
    return None if isinstance(v, float) and math.isnan(v) else v


def fmt(v, unit="", digits=0):
    if v is None:
        return "–"
    if digits == 0:
        s = f"{v:,.0f}"
    else:
        s = f"{v:,.{digits}f}"
    return s + (" " + unit if unit else "")


def ms(v):
    if v is None:
        return "–"
    if v >= 1000:
        return f"{v / 1000:.1f} s"
    return f"{v:.0f} ms" if v >= 10 else f"{v:.1f} ms"


def table(title, header, rows, widths):
    print(f".. list-table:: {title}")
    print("   :header-rows: 1")
    print("   :widths: " + " ".join(str(w) for w in widths))
    print()
    for i, row in enumerate([header] + rows):
        for j, cell in enumerate(row):
            print(("   * - " if j == 0 else "     - ") + (cell if cell else ""))
    print()


def send(rows, stack, scenario, size):
    return val(rows, stack, scenario, "send." + size)


def main(d):
    # NAT traversal.
    nat = {t: load(d, "lab-" + t) for t, _ in NAT}
    body = []
    for s in STACKS[1:]:
        row = [f"``{s}``"]
        for t, _ in NAT:
            direct = val(nat[t], s, "relay", "direct")
            to = val(nat[t], s, "relay", "to_direct.p50")
            if direct is None:
                row.append("–")
            elif direct == 0:
                paths = [r.get("params", {}).get("path") for k, r in nat[t].get(s, {}).items()
                         if k[0] == "relay" and k[1].startswith("send.")]
                row.append("overlay only" if "overlay" in paths else "relayed")
            else:
                row.append(f"{direct:.0f} % in {ms(to)}")
        body.append(row)
    table("Direct paths through NAT (five fresh pairs per topology, wait 20 s)",
          ["Stack"] + [n for _, n in NAT], body, [14, 21, 21, 22, 22])

    body = []
    for s in STACKS[1:]:
        row = [f"``{s}``"]
        for t, _ in NAT[:3]:
            row.append(ms(val(nat[t], s, "relay", "dial.p50")))
        sizes = [k[1] for k in nat["cone-sym"].get(s, {}) if k[0] == "relay" and k[1].startswith("send.")]
        r = nat["cone-sym"].get(s, {}).get(("relay", sizes[0])) if sizes else None
        row.append(fmt(r["value"], "Mbit/s") + f" ({r['params'].get('path', '')})" if r else "–")
        body.append(row)
    table("First connection through the relay (P50) and throughput when relayed",
          ["Stack", "Cone and cone", "Cone and symmetric", "Symmetric and symmetric",
           "Cone and symmetric, 10 MiB"], body, [14, 18, 18, 22, 28])

    # Flat Internet.
    flat = load(d, "lab-flat")
    body = []
    for s in STACKS:
        body.append([f"``{s}``",
                     ms(val(flat, s, "connect", "warm.p50")),
                     ms(val(flat, s, "connect", "warm.p95")),
                     ms(val(flat, s, "connect", "warm.p99")),
                     ms(val(flat, s, "connect", "cold.p50")),
                     ms(val(flat, s, "rtt", "rtt64.p50")),
                     fmt(send(flat, s, "throughput", "100MiB"), "Mbit/s")])
    table("Two public hosts, 20 ms per uplink (40 ms round trip)",
          ["Stack", "Connect, warm P50", "P95", "P99", "Connect, cold P50", "Round trip P50",
           "100 MiB"], body, [14, 14, 10, 10, 14, 14, 14])

    # Loss.
    loss = {t: load(d, "lab-" + t) for t in ("loss1", "loss5", "loss20")}
    body = []
    for s in STACKS:
        row = [f"``{s}``"]
        for t in ("loss1", "loss5", "loss20"):
            row.append(ms(val(loss[t], s, "rtt", "rtt64.p99")))
        for t, size in (("loss1", "10MiB"), ("loss5", "10MiB"), ("loss20", "1MiB")):
            row.append(fmt(send(loss[t], s, "throughput", size), "Mbit/s", 1))
        body.append(row)
    table("Loss on each uplink: round trip P99 and throughput",
          ["Stack", "1 %", "5 %", "20 %", "1 %, 10 MiB", "5 %, 10 MiB", "20 %, 1 MiB"],
          body, [14, 12, 12, 12, 16, 16, 16])

    # Loopback: idle cost, agents, multihop.
    lo = load(d, "loopback")
    if lo:
        body = []
        for s in STACKS:
            row = [f"``{s}``"]
            for n in (16, 64, 256):
                row.append(fmt(val(lo, s, "idle", f"rss.per_neighbor.n{n}"), "KiB"))
            row.append(fmt(val(lo, s, "idle", "keepalive.per_conn.n16"), "KiB/h", 1))
            body.append(row)
        table("Idle cost on the loopback interface: memory per neighbour and keep-alive traffic per connection",
              ["Stack", "16 neighbours", "64", "256", "Keep-alive (16 neighbours)"],
              body, [14, 16, 14, 14, 22])
        body = []
        for s in STACKS:
            row = [f"``{s}``"]
            for m in (10, 100):
                sh = val(lo, s, "agents", f"shared.device_rss.m{m}")
                se = val(lo, s, "agents", f"separate.device_rss.m{m}")
                row.append(fmt(sh / 1024 if sh else None, "MiB", 1))
                row.append(fmt(se / 1024 if se else None, "MiB", 1))
            body.append(row)
        table("Agents on one device: resident memory with one shared endpoint and with one endpoint per agent",
              ["Stack", "10 agents, shared", "10, separate", "100, shared", "100, separate"],
              body, [14, 18, 16, 16, 16])
        body = []
        for s in ("ironwood", "pinecone"):
            row = [f"``{s}``"]
            for h in (2, 4, 8):
                row.append(ms(val(lo, s, "multihop", f"rtt64.p50.h{h}")))
            body.append(row)
        table("Overlays: round trip P50 across a chain of links",
              ["Stack", "2 links", "4 links", "8 links"], body, [16, 16, 16, 16])


def row_of(rows, stack, scenario, metric):
    return rows.get(stack, {}).get((scenario, metric))


def note_of(rows, stack, scenario, metric):
    r = row_of(rows, stack, scenario, metric)
    return (r or {}).get("note", "")


def when(note):
    """The phrase of a failover note that says when something happened."""
    for phrase in ("while the home hub was down", "while the recipient's home hub was down",
                   "only after the home hub returned", "only after the recipient's home hub returned",
                   "never within the run"):
        if phrase in note:
            return phrase
    return ""


def anet_send(rows):
    """The p2p-matrix row of the larger message, whatever its size: (size
    label, Mbit/s, path)."""
    for (sc, m), r in rows.get("anet", {}).items():
        if sc == "p2p-matrix" and m.startswith("send.") and r.get("value") is not None:
            v = r["value"]
            if isinstance(v, float) and math.isnan(v):
                continue
            return m[5:].replace("MiB", " MiB").replace("KiB", " KiB"), v, r.get("params", {}).get("path")
    return None


def anet_targets(d):
    """Section 8.4 of the connectivity design: every acceptance row with the
    value this bench measured on the configuration under test ("–" where the
    campaign has not produced it, a phrase where the configuration has no
    such path)."""
    st = "anet"
    flat, idle, bh = load(d, "anet-flat"), load(d, "anet-idle"), load(d, "anet-blackhole")
    loss = {t: load(d, "anet-" + t) for t in ("loss1", "loss5", "loss20")}
    nat = {t: load(d, "anet-" + t) for t, _ in ANET_MATRIX}

    def v(rows, sc, m, unit="", digits=0):
        return fmt(val(rows, st, sc, m), unit, digits)

    def failover(m):
        x = val(flat, st, "failover", m)
        w = when(note_of(flat, st, "failover", m))
        return "–" if x is None else f"{ms(x)}, {w}"

    def matrix(metric, f):
        """One p2p-matrix value per NAT topology that has one."""
        out = []
        for t, name in ANET_MATRIX:
            if nat[t]:
                x = val(nat[t], st, "p2p-matrix", metric)
                note = note_of(nat[t], st, "p2p-matrix", metric).replace(
                    "not measured: no peer-to-peer configuration", "does not apply, no peer-to-peer configuration")
                if metric == "send":
                    snd = anet_send(nat[t])
                    if snd:
                        size, x, path = snd
                        out.append(f"{name}: {f(x)} ({size})" + (f" through the {path}" if path else ""))
                    continue
                out.append(f"{name}: " + (f(x) if x is not None else (note or "–")))
        # The same phrase for every network is said once.
        texts = {o.split(": ", 1)[1] for o in out}
        if len(out) > 1 and len(texts) == 1:
            names = ", ".join(o.split(": ", 1)[0].lower() for o in out)
            return f"{texts.pop()} ({names})"
        return "; ".join(out) or "–"

    stalls = [val(loss[t], st, "loss-dial", "stalls") for t in loss]
    stalls_txt = "–" if any(x is None for x in stalls) else f"{int(sum(stalls))} stalls in {len(stalls)} runs"
    direct = [(name, val(nat[t], st, "p2p-matrix", "share.direct")) for t, name in NAT if t in ("cone-cone", "pub-sym")]
    direct_txt = "–" if all(x is None for _, x in direct) else "; ".join(
        f"{n}: " + ("–" if x is None else f"{x:.0f} % of messages") for n, x in direct)
    long_ = val(flat, st, "failover-7h", "sending_continued_s")
    long_out = ((row_of(flat, st, "failover-7h", "sending_continued_s") or {}).get("params", {}).get("outage_s") or 0) / 60
    if long_ is None:
        long_txt = "–"
    elif long_ == 0:
        long_txt = f"none during an outage of {long_out:.0f} min"
    else:
        long_txt = f"{long_ / 3600:.1f} h of an outage of {long_out / 60:.1f} h"
    p50 = val(flat, st, "push", "commit_to_pipeline.p50")
    p99 = val(flat, st, "push", "commit_to_pipeline.p99")
    pings = val(idle, st, "idle-hub", "push_pings_per_h_to_hub.i1")
    if pings is not None:
        push_txt = (f"{pings:.0f} pings per hour to the hub, {v(idle, 'idle-hub', 'push_pings_per_h_from_hub.i1')} from it, "
                    f"{v(idle, 'idle-hub', 'push_kb_per_h_per_conn.i1', 'KB/h', 1)}")
    elif val(idle, st, "idle-hub", "push_connections.i1") == 0:
        push_txt = "no push channel: the node polls"
    else:
        push_txt = "–"
    applicable = val(bh, st, "relay-blackhole", "applicable")
    if applicable == 0:
        bh_txt = "does not apply: no pair reached a direct path"
    else:
        w5 = val(bh, st, "relay-blackhole", "completed_within_5s")
        bh_txt = "–" if w5 is None else f"{w5:.0f} % within 5 s, maximum {ms(val(bh, st, 'relay-blackhole', 'complete_after_blackhole.p99'))}"
    node_kb = val(idle, st, "idle-hub", "node_kb_per_h.i1")
    tp = load(d, "anet-tp-flat") or load(d, "anet-tp-cone-cone")
    if tp:
        t_ = val(tp, st, "peer-throughput", "t_ms")
        b_ = val(tp, st, "peer-throughput", "b_ms")
        tp_txt = f"T {ms(t_)}, B {ms(b_)}: {tp_verdict(tp)}"
    else:
        tp_txt = "–"
    rows = [
        ["Hub HTTP requests per idle node per hour, 1 identity", v(idle, "idle-hub", "requests_per_h.i1"), "at most 12"],
        ["Same, 16 identities", v(idle, "idle-hub", "requests_per_h.i16"), "at most 12, plus one WebSocket per mailbox hub"],
        ["Hub database writes per idle identity per hour",
         v(idle, "idle-hub", "sqlite_writes_per_h_per_identity.i1") + " (derived from the polls)", "at most 1"],
        ["Push traffic per idle connection", push_txt, "at most 150 pings per hour each way, at most 60 KB/h"],
        ["Hub commit to the recipient's pipeline, P50 / P99",
         "–" if p50 is None else f"{ms(p50)} / {ms(p99)}", "at most RTT + 50 ms / RTT + 500 ms"],
        ["Request to delivery confirmation, both online, P50", ms(val(flat, st, "push", "send_to_confirmed.p50")), "at most 400 ms"],
        ["Sending after the home hub fails", failover("sends_resume_ms"), "resumes within 15 s (P95)"],
        ["Mail to an identity whose home hub is down", failover("mail_arrives_ms"), "arrives through the standby within 60 s (P95)"],
        ["Sending during a long outage of the home hub", long_txt, "continues for at least 5.5 h, then stops"],
        ["Direct paths, cone and cone / public and symmetric", direct_txt, "5 of 5 pairs, direct within 1 s"],
        ["First delivery through the relay, P50", matrix("first_delivery_relay.p50", ms), "at most 300 ms"],
        ["Throughput of one pair (one large message)", matrix("send", lambda x: f"{x:.1f} Mbit/s"),
         "at least 30 Mbit/s through the relay"],
        ["Direct-path call of 4 MiB, submit to dack", tp_txt,
         "T at most 1.12 s (30 Mbit/s on the payload) and T - B at most 0.35 s on links shaped to 100 Mbit/s"],
        ["Repeated dials under 1 to 20 % loss", stalls_txt, "no stall; each completes or falls back within 3 s"],
        ["Relay path after a stable direct path", matrix("relay_retired.max", lambda x: f"closed after {x:.0f} s"),
         "closed within 35 s of the direct path's selection"],
        ["Delivery in flight when the direct path is black-holed", bh_txt, "completes over the reopened relay path within 5 s"],
        ["Idle node's own traffic (node uplink)", fmt(node_kb, "KB/h"), "at most 50 KB/h with a relay connection"],
        ["Hub with 10,000 subscribed idle nodes", "not measured here: load test of ANetHub 0.4.0",
         "at most 1 GiB, at most 1 CPU core-second per second"],
    ]
    prov = setting(d, "anet-flat")[1] or setting(d, "anet-idle")[1]
    table(f"Acceptance numbers of ANet 0.4.0 and the baseline measured here{prov}",
          ["Measure", "anet 0.3.9 and anet-hub 0.3.3, measured", "Target for 0.4.0"], rows, [34, 36, 30])


TP_NETS = [("flat", "Two public hosts"), ("cone-cone", "Cone and cone")]


def tp_verdict(rows):
    """The verdict row of peer-throughput as a phrase."""
    r = row_of(rows, "anet", "peer-throughput", "verdict")
    if r is None:
        return "–"
    v = r.get("value")
    note = r.get("note") or ""
    if v is None or (isinstance(v, float) and math.isnan(v)):
        return note.replace("not judged: ", "not judged, ") if note else "not judged"
    judged = "T-B only" if "T-B only" in note else "T and T-B"
    return ("pass" if v == 1 else "fail") + f" ({judged})"


def anet_throughput(d):
    """The peer throughput acceptance of 8.4 (rev 5): anet-tp-<network>.json."""
    st = "anet"
    files = [(t, name, load(d, "anet-tp-" + t)) for t, name in TP_NETS]
    files = [f for f in files if f[2]]
    if not files:
        return
    v = lambda rows, m: val(rows, st, "peer-throughput", m)
    prov = setting(d, "anet-tp-" + files[0][0])[1]
    rates = {meta(d, "anet-tp-" + t).get("lab_rate") or "" for t, _, _ in files}
    rate = rates.pop() if len(rates) == 1 else ""
    link = f"links shaped to {rate.replace('mbit', ' Mbit/s')}" if rate else "links not shaped"
    body = []
    for t, name, rows in files:
        r = row_of(rows, st, "peer-throughput", "t_ms") or {}
        path = r.get("params", {}).get("path", "–")
        body.append([name, path, ms(v(rows, "t_ms")), ms(v(rows, "b_ms")), ms(v(rows, "t_minus_b_ms")),
                     fmt(v(rows, "payload_mbit_s"), "Mbit/s", 1), tp_verdict(rows)])
    table(f"Peer throughput: one call with a 4 MiB attachment, {link}, medians{prov}",
          ["Network", "Path", "T", "B (go-iroh)", "T - B", "On the payload", "Verdict"], body, [18, 10, 12, 14, 12, 14, 20])
    body = []
    for t, name, rows in files:
        mb = lambda m: fmt((v(rows, m) or 0) / 1e6 if v(rows, m) is not None else None, "MB", 2)
        body.append([name, mb("envelope_bytes"), mb("wire_tx_bytes"), ms(v(rows, "split_sender_ms")),
                     ms(v(rows, "split_transfer_ms")), ms(v(rows, "split_receiver_ms")), ms(v(rows, "split_confirm_ms")),
                     ms(v(rows, "base64_t_ms"))])
    table(f"Peer throughput: bytes and the split of T{prov}",
          ["Network", "Envelope", "Sender's link", "Sender", "Transfer", "Receiver", "Confirmation",
           "Base64 variant (not judged)"], body, [16, 11, 11, 11, 11, 11, 13, 16])


def anet(d):
    """The section "ANet end to end": the anet stack's result files."""
    flat = load(d, "anet-flat")
    idle = load(d, "anet-idle")
    st = "anet"
    if flat:
        body = []
        late = row_of(flat, st, "push", "send_to_confirmed_late_reply.p50")
        late_s = ((late or {}).get("params", {}).get("reply_after_ms") or 0) / 1000
        for metric, label in (("commit_to_pipeline", "Hub commit to the recipient's pipeline"),
                              ("send_to_commit", "Request to the hub's commit"),
                              ("send_to_confirmed", "Request to the delivery confirmation"),
                              ("send_to_confirmed_late_reply", f"The same, result {late_s:.0f} s later"),
                              ("round_trip", "Request to the result (round trip)")):
            body.append([label] + [ms(val(flat, st, "push", f"{metric}.p{p}")) for p in (50, 95, 99)])
        where, prov = setting(d, "anet-flat")
        table(f"Hub path, {where}: one message at a time{prov}",
              ["Interval", "P50", "P95", "P99"], body, [46, 18, 18, 18])
    if idle:
        body = []
        for n in (1, 4, 16):
            k = f".i{n}"
            body.append([str(n),
                         fmt(val(idle, st, "idle-hub", "requests_per_h" + k)),
                         fmt(val(idle, st, "idle-hub", "requests_per_h_per_identity" + k)),
                         fmt(val(idle, st, "idle-hub", "http_kb_per_h" + k), "KB"),
                         fmt(val(idle, st, "idle-hub", "node_kb_per_h" + k), "KB"),
                         fmt(val(idle, st, "idle-hub", "sqlite_writes_per_h_per_identity" + k)),
                         fmt((val(idle, st, "idle-hub", "node_rss_per_identity" + k) or 0) / 1024 or None, "MiB", 1)])
        where, prov = setting(d, "anet-idle")
        table(f"Idle node ({where}): what one node costs its hub per hour{prov}",
              ["Identities", "Hub requests", "Per identity", "HTTP at the hub", "Node uplink",
               "Hub writes per identity", "Memory per identity"], body, [12, 14, 13, 15, 14, 16, 16])
    if flat:
        body = []
        for scenario, metric, label in (("failover", "sends_resume_ms", "Sending by an identity of the stopped hub, from the stop"),
                                        ("failover", "mail_arrives_ms", "Mail from another hub to an identity of the stopped hub, from the stop"),
                                        ("failover-3hub", "mail_arrives_ms", "Three hubs, the sender's hub restarted cold: mail, from the send"),
                                        ("failover", "home_reconnect_ms", "Polling again, from the hub's return")):
            v = val(flat, st, scenario, metric)
            body.append([label, ms(v), when(note_of(flat, st, scenario, metric))])
        long_ = val(flat, st, "failover-7h", "sending_continued_s")
        if long_ is not None:
            r = row_of(flat, st, "failover-7h", "sending_continued_s")
            out = r["params"].get("outage_s", 0) / 60
            body.append([f"Sending while the home hub stays down ({out:.0f} min outage)",
                         "none" if long_ == 0 else f"{long_ / 60:.0f} min",
                         f"{val(flat, st, 'failover-7h', 'received_share'):.0f} % of the mail to it arrived"])
        fo = row_of(flat, st, "failover", "sends_resume_ms")
        out_s = (fo or {}).get("params", {}).get("outage_s") or 0
        where, prov = setting(d, "anet-flat")
        table(f"Hub failure ({where}, outage {out_s:.0f} s){prov}",
              ["Event", "Time", "When"], body, [50, 14, 36])
    loss = {t: load(d, "anet-" + t) for t in ("loss1", "loss5", "loss20")}
    if any(loss.values()):
        body = []
        for t, label in (("loss1", "1 %"), ("loss5", "5 %"), ("loss20", "20 %")):
            rows = loss[t]
            c = val(rows, st, "loss-dial", "completed")
            body.append([label, fmt(c, "%"), ms(val(rows, st, "loss-dial", "dial.p50")),
                         ms(val(rows, st, "loss-dial", "dial.p95")), ms(val(rows, st, "loss-dial", "dial.max")),
                         fmt(val(rows, st, "loss-dial", "stalls"))])
        table("Repeated dials to a known peer under loss (first message until confirmed, 15 s limit)",
              ["Loss per uplink", "Completed", "P50", "P95", "Maximum", "Stalls"], body, [18, 14, 14, 14, 14, 12])
    nat = {t: load(d, "anet-" + t) for t, _ in ANET_MATRIX}
    if any(nat.values()):
        body = []
        prov = ""
        lab = any(nat[t] for t, _ in NAT)
        for t, name in ANET_MATRIX:
            rows = nat[t]
            if not rows and (t == "matrix" or not lab):
                continue
            prov = prov or (setting(d, "anet-" + t)[1] if rows else "")
            body.append([name] + [fmt(val(rows, st, "p2p-matrix", "share." + p), "%")
                                  for p in ("direct", "relay", "hub")]
                        + [ms(val(rows, st, "p2p-matrix", "first_delivery.p50")),
                           (lambda x: "–" if not x else f"{x[1]:.1f} Mbit/s ({x[0]})")(anet_send(rows))])
        table(f"Paths that delivered, by network (fresh pairs, a few messages each){prov}",
              ["Network", "Direct", "Relay", "Hub", "First delivery, P50", "One large message"], body, [24, 12, 12, 12, 20, 20])
    soak = load(d, "anet-soak")
    if soak:
        r = row_of(soak, st, "soak", "messages")
        prm = (r or {}).get("params", {})
        hours, every = prm.get("hours"), prm.get("every_s") or 60
        body = [["Messages", fmt(val(soak, st, "soak", "messages"))],
                ["Not completed within 5 minutes", fmt(val(soak, st, "soak", "failed"))],
                ["Round trip, P50 / P99", ms(val(soak, st, "soak", "round_trip.p50")) + " / "
                 + ms(val(soak, st, "soak", "round_trip.p99"))]]
        for k, label in (("node_a", "node A"), ("node_b", "node B"), ("hub", "hub")):
            v = val(soak, st, "soak", "rss_growth." + k)
            body.append([f"Memory growth, {label}", fmt(v / 1024 if v is not None else None, "MiB", 1)])
        where, prov = setting(d, "anet-soak")
        span = f"{hours:g} h" if hours and hours >= 1 else f"{(hours or 0) * 60:.0f} min"
        changes = prm.get("network_changes", 0)
        restarts = prm.get("hub_restarts", 0)
        table(f"Soak ({where}): two nodes and a hub for {span}, a message each way every {every:.0f} s, "
              f"{changes or 'no'} network outage{'' if changes == 1 else 's'} of one side, "
              f"{restarts or 'no'} hub restart{'' if restarts == 1 else 's'}{prov}",
              ["Measure", "Value"], body, [60, 40])


if __name__ == "__main__":
    d = sys.argv[1] if len(sys.argv) > 1 else "results"
    if len(sys.argv) > 2 and sys.argv[2] == "anet":
        anet(d)
        anet_throughput(d)
        anet_targets(d)
    else:
        main(d)
