#!/usr/bin/env python3
"""Print the result tables of the bench report as reStructuredText.

    python3 tools/netbench/site/tables.py tools/netbench/published/2026-12-12

reads the result files of one campaign (lab-*.json, loopback.json) and
prints the tables that docs/topics/network-bench.rst includes. Values are
rounded for reading; the files keep them in full.
"""
import json
import math
import os
import sys

STACKS = ["tcp", "libp2p", "iroh", "easytier", "ironwood", "pinecone"]
NAT = [("cone-cone", "Cone and cone"), ("cone-sym", "Cone and symmetric"),
       ("sym-sym", "Symmetric and symmetric"), ("pub-sym", "Public and symmetric")]


def load(d, name):
    p = os.path.join(d, name + ".json")
    if not os.path.exists(p):
        return {}
    out = {}
    for r in json.load(open(p))["rows"]:
        out.setdefault(r["stack"], {})[(r["scenario"], r["metric"])] = r
    return out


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


if __name__ == "__main__":
    main(sys.argv[1] if len(sys.argv) > 1 else "results")
