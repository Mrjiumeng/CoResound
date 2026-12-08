#!/usr/bin/env python3
"""Send interleaved s16le PCM from stdin to a CoResound host as a source.

Wire format matches core/transport.go:
  frame = u32be(length) + u8(kind) + payload
  control payload = JSON envelope
  audio payload   = u32be(header_len) + JSON header + raw s16le PCM
"""

import argparse
import json
import socket
import struct
import sys
import time

FRAME_CONTROL = 1
FRAME_AUDIO = 2
FRAMES = 960
CHANNELS = 2
SAMPLE_RATE = 48_000


def send_frame(sock: socket.socket, kind: int, payload: bytes) -> None:
    sock.sendall(struct.pack(">IB", len(payload), kind) + payload)


def send_control(sock: socket.socket, msg_type: str, payload: dict) -> None:
    envelope = {"type": msg_type, "payload": payload}
    send_frame(sock, FRAME_CONTROL, json.dumps(envelope).encode("utf-8"))


def main() -> int:
    ap = argparse.ArgumentParser(description="Stream s16le PCM to a CoResound host")
    ap.add_argument("--host", default="127.0.0.1")
    ap.add_argument("--port", type=int, default=8900)
    ap.add_argument("--id", default="android-source")
    ap.add_argument("--name", default="Android Source")
    args = ap.parse_args()

    frame_bytes = FRAMES * CHANNELS * 2
    sock = socket.create_connection((args.host, args.port), timeout=5)
    sock.settimeout(None)

    send_control(sock, "hello", {
        "device_id": args.id,
        "name": args.name,
        "roles": ["source"],
    })
    send_control(sock, "stream_start", {
        "codec": "pcm_s16le",
        "sample_rate": SAMPLE_RATE,
        "channels": CHANNELS,
        "lead_ms": 200,
        "generation": 1,
    })

    seq = 0
    try:
        while True:
            data = sys.stdin.buffer.read(frame_bytes)
            if not data:
                break
            if len(data) < frame_bytes:
                data += b"\x00\x00" * ((frame_bytes - len(data)) // 2)
            seq += 1
            header = json.dumps({
                "seq": seq,
                "source_ts_us": time.monotonic_ns() // 1000,
                "generation": 1,
                "frames": FRAMES,
                "bytes": len(data),
            }, separators=(",", ":")).encode("utf-8")
            payload = struct.pack(">I", len(header)) + header + data
            send_frame(sock, FRAME_AUDIO, payload)
    except (BrokenPipeError, ConnectionResetError):
        pass
    finally:
        sock.close()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
