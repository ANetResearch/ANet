#!/usr/bin/env python3
"""counttap.py: a counting TCP proxy in front of a hub, for scripts/hubpool-bench.sh.

    counttap.py --listen 127.0.0.1:PORT --upstream 127.0.0.1:PORT --stats FILE

It forwards every byte unchanged and counts, per direction, the HTTP requests (method and path
without the query), the bytes, and the WebSocket connections and their bytes after the upgrade.
FILE is rewritten every second as JSON. It records no header and no body.
"""
import argparse
import asyncio
import json
import os
import time

STATS = {"started": time.time(), "connections": 0, "requests": 0, "by_route": {},
         "bytes_up": 0, "bytes_down": 0, "websockets": 0, "ws_bytes_up": 0, "ws_bytes_down": 0}


def route(head):
    line = head.split(b"\r\n", 1)[0].decode("latin-1", "replace")
    parts = line.split(" ")
    if len(parts) < 2:
        return "?", {}
    hdrs = {}
    for l in head.split(b"\r\n")[1:]:
        k, _, v = l.decode("latin-1", "replace").partition(":")
        hdrs[k.strip().lower()] = v.strip()
    return parts[0] + " " + parts[1].split("?", 1)[0], hdrs


async def client_to_upstream(reader, writer, conn):
    buf = b""
    ws = False
    while True:
        data = await reader.read(65536)
        if not data:
            break
        STATS["bytes_up"] += len(data)
        if ws:
            STATS["ws_bytes_up"] += len(data)
            writer.write(data)
            await writer.drain()
            continue
        buf += data
        # Count every complete request head in the buffer; skip its body by Content-Length.
        while True:
            end = buf.find(b"\r\n\r\n")
            if end < 0:
                break
            head = buf[:end]
            r, hdrs = route(head)
            STATS["requests"] += 1
            STATS["by_route"][r] = STATS["by_route"].get(r, 0) + 1
            n = int(hdrs.get("content-length", "0") or 0)
            if "websocket" in hdrs.get("upgrade", "").lower():
                ws = True
                conn["ws"] = True
                STATS["websockets"] += 1
                STATS["ws_bytes_up"] += len(buf) - end - 4
                buf = b""
                break
            if len(buf) < end + 4 + n:
                break
            buf = buf[end + 4 + n:]
        writer.write(data)
        await writer.drain()
    writer.close()


async def upstream_to_client(reader, writer, conn):
    while True:
        data = await reader.read(65536)
        if not data:
            break
        STATS["bytes_down"] += len(data)
        if conn.get("ws"):
            STATS["ws_bytes_down"] += len(data)
        writer.write(data)
        await writer.drain()
    writer.close()


async def handle(creader, cwriter, upstream):
    STATS["connections"] += 1
    host, _, port = upstream.rpartition(":")
    try:
        ureader, uwriter = await asyncio.open_connection(host, int(port))
    except OSError:
        cwriter.close()
        return
    conn = {}
    up = asyncio.ensure_future(client_to_upstream(creader, uwriter, conn))
    down = asyncio.ensure_future(upstream_to_client(ureader, cwriter, conn))
    await asyncio.wait([up, down], return_when=asyncio.FIRST_COMPLETED)
    for t in (up, down):
        t.cancel()
    for w in (cwriter, uwriter):
        try:
            w.close()
        except Exception:
            pass


async def dump(path):
    while True:
        tmp = path + ".tmp"
        with open(tmp, "w") as f:
            json.dump(dict(STATS, at=time.time()), f)
        os.replace(tmp, path)
        await asyncio.sleep(1)


async def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--listen", required=True)
    ap.add_argument("--upstream", required=True)
    ap.add_argument("--stats", required=True)
    a = ap.parse_args()
    host, _, port = a.listen.rpartition(":")
    srv = await asyncio.start_server(lambda r, w: handle(r, w, a.upstream), host, int(port))
    asyncio.ensure_future(dump(a.stats))
    async with srv:
        await srv.serve_forever()


if __name__ == "__main__":
    asyncio.run(main())
