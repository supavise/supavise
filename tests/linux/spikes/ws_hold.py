#!/usr/bin/env python3
"""ws_hold.py PORT HOST TOKEN SECONDS: join a Realtime channel and keep the socket open.

Prints "joined" once the server answers phx_join with status ok (or "join-refused: ..." and exits 1), then
watches the socket for SECONDS and prints "closed <ms>" (milliseconds since the join) when the server closes it,
or "open" when it is still open at the end. Realtime closes the sockets of a tenant when its JWT settings change
(`UserSocket.disconnect`); the signing-key spikes use this to see which updates drop connected clients.
"""
import base64
import json
import os
import socket
import struct
import sys
import time

port, host, token, seconds = int(sys.argv[1]), sys.argv[2], sys.argv[3], float(sys.argv[4])
s = socket.create_connection(("127.0.0.1", port), timeout=20)
key = base64.b64encode(os.urandom(16)).decode()
s.sendall((f"GET /socket/websocket?apikey={token}&vsn=1.0.0 HTTP/1.1\r\nHost: {host}\r\nUpgrade: websocket\r\n"
           f"Connection: Upgrade\r\nSec-WebSocket-Key: {key}\r\nSec-WebSocket-Version: 13\r\n\r\n").encode())
buf = b""
while b"\r\n\r\n" not in buf:
    chunk = s.recv(4096)
    if not chunk:
        print("handshake-closed", flush=True)
        sys.exit(1)
    buf += chunk
head, rest = buf.split(b"\r\n\r\n", 1)
if b" 101 " not in head.split(b"\r\n")[0]:
    print("handshake-refused: %r" % head.split(b"\r\n")[0], flush=True)
    sys.exit(1)


def send(text):
    p = text.encode()
    mask = os.urandom(4)
    n = len(p)
    hdr = bytes([0x81]) + (bytes([0x80 | n]) if n < 126 else bytes([0x80 | 126]) + struct.pack(">H", n))
    s.sendall(hdr + mask + bytes(b ^ mask[i % 4] for i, b in enumerate(p)))


def need(n, deadline):
    """n bytes from the stream; None when the deadline passes first; b"" when the peer closed."""
    global rest
    while len(rest) < n:
        left = deadline - time.time()
        if left <= 0:
            return None
        s.settimeout(min(left, 0.5))
        try:
            chunk = s.recv(4096)
        except socket.timeout:
            continue
        except OSError:
            return b""
        if not chunk:
            return b""
        rest += chunk
    out, rest = rest[:n], rest[n:]
    return out


def frame(deadline):
    h = need(2, deadline)
    if h is None or h == b"":
        return h, None
    b0, b1 = h
    n = b1 & 0x7F
    if n == 126:
        e = need(2, deadline)
        if not e:
            return e, None
        n = struct.unpack(">H", e)[0]
    elif n == 127:
        e = need(8, deadline)
        if not e:
            return e, None
        n = struct.unpack(">Q", e)[0]
    payload = need(n, deadline) if n else b""
    if payload is None or payload == b"" and n:
        return payload, None
    return b0 & 0x0F, payload


send(json.dumps({"topic": "realtime:hold", "event": "phx_join", "ref": "1", "join_ref": "1", "payload": {
    "config": {"broadcast": {"self": False, "ack": False}, "presence": {"key": ""}, "postgres_changes": [], "private": False},
    "access_token": token}}))
joined = False
deadline = time.time() + 20
while not joined:
    op, payload = frame(deadline)
    if op is None or op == b"":
        print("join-no-reply", flush=True)
        sys.exit(1)
    if op == 8:
        print("join-closed", flush=True)
        sys.exit(1)
    if op != 1:
        continue
    msg = json.loads(payload)
    if msg.get("event") == "phx_reply" and msg.get("ref") == "1":
        if msg["payload"].get("status") == "ok":
            joined = True
        else:
            print("join-refused: %s" % payload.decode(), flush=True)
            sys.exit(1)
print("joined", flush=True)
t0 = time.time()
end = t0 + seconds
while time.time() < end:
    op, payload = frame(end)
    if op is None:
        break
    if op == b"" or op == 8:
        print("closed %d" % int((time.time() - t0) * 1000), flush=True)
        sys.exit(0)
print("open", flush=True)
