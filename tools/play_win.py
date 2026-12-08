#!/usr/bin/env python3
"""Windows audio output helper for CoResound.

Reads interleaved s16le PCM from stdin and writes it to the default output
device. Requires: pip install PyAudioWPatch
"""

import argparse
import sys

import pyaudiowpatch as pyaudio


def main() -> int:
    ap = argparse.ArgumentParser(description="Play s16le PCM from stdin")
    ap.add_argument("--rate", type=int, default=48_000)
    ap.add_argument("--channels", type=int, default=2)
    ap.add_argument("--frames", type=int, default=960)
    ap.add_argument("--device-index", type=int, default=None)
    args = ap.parse_args()

    frame_bytes = args.frames * args.channels * 2
    pa = pyaudio.PyAudio()
    try:
        stream = pa.open(
            format=pyaudio.paInt16,
            channels=args.channels,
            rate=args.rate,
            output=True,
            output_device_index=args.device_index,
            frames_per_buffer=args.frames,
        )
        print(
            f"playback: {args.rate}Hz ch={args.channels} frames={args.frames}",
            file=sys.stderr,
        )
        try:
            while True:
                data = sys.stdin.buffer.read(frame_bytes)
                if not data:
                    break
                if len(data) < frame_bytes:
                    data += b"\x00\x00" * ((frame_bytes - len(data)) // 2)
                stream.write(data, exception_on_underflow=False)
        except KeyboardInterrupt:
            pass
        finally:
            stream.stop_stream()
            stream.close()
    except Exception as exc:  # noqa: BLE001
        print(f"playback error: {exc}", file=sys.stderr)
        return 1
    finally:
        pa.terminate()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
