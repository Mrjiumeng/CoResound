#!/usr/bin/env python3
"""Windows WASAPI loopback capture helper for CoResound.

Writes raw interleaved s16le PCM to stdout. Diagnostics go to stderr.
Requires: pip install PyAudioWPatch
"""

import argparse
import sys
import time

import pyaudiowpatch as pyaudio


def main() -> int:
    ap = argparse.ArgumentParser(description="Capture Windows system audio loopback")
    ap.add_argument("--rate", type=int, default=48_000)
    ap.add_argument("--channels", type=int, default=2)
    ap.add_argument("--frames", type=int, default=960)
    ap.add_argument("--device-index", type=int, default=None)
    args = ap.parse_args()

    pa = pyaudio.PyAudio()
    try:
        wasapi = pa.get_host_api_info_by_type(pyaudio.paWASAPI)
        out_name = pa.get_device_info_by_index(wasapi["defaultOutputDevice"])["name"]
        loopbacks = list(pa.get_loopback_device_info_generator())

        if args.device_index is None:
            match = next((d for d in loopbacks if out_name in d["name"]), None)
            if match is None and loopbacks:
                match = loopbacks[0]
            if match is None:
                print("no WASAPI loopback device found", file=sys.stderr)
                return 1
            index = match["index"]
        else:
            index = args.device_index

        info = pa.get_device_info_by_index(index)
        print(
            f"capture loopback: {info['name']} "
            f"rate={args.rate} ch={args.channels} frames={args.frames}",
            file=sys.stderr,
        )

        stream = pa.open(
            format=pyaudio.paInt16,
            channels=args.channels,
            rate=args.rate,
            input=True,
            input_device_index=index,
            frames_per_buffer=args.frames,
        )
        silence = b"\x00\x00" * (args.frames * args.channels)
        frame_seconds = args.frames / args.rate
        next_at = time.monotonic()
        try:
            while True:
                available = stream.get_read_available()
                if available >= args.frames:
                    data = stream.read(args.frames, exception_on_overflow=False)
                elif available > 0:
                    data = stream.read(available, exception_on_overflow=False)
                    data += silence[len(data):]
                else:
                    data = silence
                sys.stdout.buffer.write(data)
                sys.stdout.buffer.flush()

                next_at += frame_seconds
                delay = next_at - time.monotonic()
                if delay > 0:
                    time.sleep(delay)
                else:
                    next_at = time.monotonic()
        except KeyboardInterrupt:
            pass
        finally:
            stream.stop_stream()
            stream.close()
    except Exception as exc:  # noqa: BLE001
        print(f"capture error: {exc}", file=sys.stderr)
        return 1
    finally:
        pa.terminate()
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
