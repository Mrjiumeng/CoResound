# CoResound (音源共响)

**Author:** Chu Minghao (楚明昊) · **3174546481@qq.com** · [serve.kesug.com](https://serve.kesug.com)

A personal learning / research project (non-commercial). The core is written in Go, and Opus encoding uses a pure-Go module bundled at `third_party/opus-go` (no cgo, no compiler needed).

**CoResound turns any group of Android phones and Windows PCs connected to the same Wi-Fi network into one big synchronized speaker. Everything runs over Wi-Fi (your local LAN) — no internet, no central server, no IP addresses to type.**

## How it works

- **It runs on Wi-Fi.** All audio and synchronization traffic stays on your local Wi-Fi / LAN. Nothing ever leaves your network.
- **Open the app and you are in.** On the same network, any device — phone or PC — automatically joins the same room the moment the app opens. No "join" button, no IP entry, no fixed host.
- **Any device can play.** The moment a device starts producing sound (music app, video, game...), it automatically becomes the sync source of the room, and every other device follows it in sync. You never have to nominate a "master".
- **Auto release.** When the playing device goes silent for about 3 seconds it automatically releases the source role, and the room returns to idle, ready for whoever plays next.
- Fully decentralized: the source is elected by a deterministic rule `(playing, generation, device id)` that every device evaluates independently — there is no coordinator to install and no single point of failure.

## Two modes

The **source decides the timing for the whole room** and ships it inside `stream_start`; followers need zero configuration.

| Mode | Latency (lead) | Output buffers | Drop window | Best for |
|---|---|---|---|---|
| **Low-latency** (default) | **as low as ~30 ms** | 2 × 20 ms | 60 ms | Good home Wi-Fi; the tightest alignment |
| **Quality** | 120 ms | 5 × 20 ms | 250 ms | **Prioritizes audio quality**: deep buffers ride out network jitter instead of stuttering |

- PC: `coresound room -mode quality` (or `-mode sync`)
- Android: tap the **Mode** button on the main screen. It takes effect when this device is the source; as a follower you simply inherit whatever the source chose.

### Adaptive timing

Receivers report their playout health every second (`sink_report`: played / dropped / queue depth / drift / current lead). The source adjusts the room lead and drop window, then re-announces `stream_start` **with the same generation** — no queue resets, no decoder restarts:

- Any new dropout → lead +20 ms and drop window +40 ms immediately (kill the stutter first)
- 10 s of clean playback → lead −10 ms, converging back to the **30 ms floor**
- Devices gone for 15 s are dropped from the statistics, so one stale device can't pin the whole room at a large buffer

So a bad network automatically drifts toward "quality", and a good one slides back to "low-latency". Nothing to tune by hand.

## About "absolutely synchronized"

Every audio chunk carries the instant it must be **heard**, so all followers play in lock-step regardless of network speed — typically within a few milliseconds of each other.

One physical limit remains: the device that is playing (the source) sounds through **its own speaker directly from the media app** — we can neither delay nor mute it, so its own speaker runs ahead of the followers by roughly the lead.

**Tip: if you want everything perfectly unified, simply turn off (or plug headphones into) the playing device's speaker.** All the remaining synchronized devices are then absolutely in sync, because each of them plays through the same timed pipeline. Syncing the source device's own speaker is not possible yet — it is a known limitation and an active roadmap item.

## Latency breakdown (low-latency mode)

| Stage | Before | Now | How it was compressed |
|---|---|---|---|
| Playout lead | 200 ms | **30 ms** | shorter = tighter; 30 ms still absorbs Wi-Fi jitter |
| Device output queue | 160 ms (8 buffers) | **~40 ms (2 buffers)** | smaller driver queue + measured-latency compensation |
| Capture pipeline | uncompensated | **−30 ms** | timestamps rolled back to the true emission moment |

Measured scheduling error (`lag`) went from tens-to-hundreds of ms to within ±15 ms; followers typically agree with each other within ~3 ms.

## Roadmap

- **Bluetooth + Wi-Fi LAN mode** — combine Bluetooth links with the Wi-Fi LAN transport so more device types can join
- **Quality and low-latency at the same time** — let both modes coexist per device instead of being a room-wide choice
- Acoustic calibration (first-arrival alignment, sub-millisecond phase across devices)
- Multi-source mixing (today a room has exactly one source at any moment)

## Try it

### Windows

Double-click `bin\coresound.exe` — it joins the room automatically, offers this PC's sound when it plays, and keeps a live status console open. CLI equivalents:

```bash
bin/coresound.exe room -capture              # join room; auto-claim when this PC plays
bin/coresound.exe room -mode quality         # quality-first mode
bin/coresound.exe room -play=false           # receive only
```

Capturing needs Python 3 + `pip install PyAudioWPatch` (the app scans every Python on the machine automatically). **Playing back needs nothing at all** — it uses the native `waveOut` API.

### Android

Install the APK and open it — you are already in the room. Tap "Use this phone's sound" to let it become a source (grants the system audio-capture permission once; receiving never asks for anything).

Requirements: Android 10+ and Windows 10+, all devices on the same Wi-Fi **without client isolation** (home routers are fine; campus/public Wi-Fi usually isolate clients — see the USB bridge below).

### Build from source

```bash
# Windows PC (Go 1.27+)
go build -o bin/coresound.exe ./cmd/coresound
go test ./...

# Android (JDK 17 + Android SDK)
cd android
./gradlew.bat assembleDebug          # debug APK
./gradlew.bat assembleRelease        # release APK (see Signing below)
```

The Opus codec is vendored at `third_party/opus-go`, so a fresh clone builds with no network dependency.

### Signing (release APK)

Release signing is intentionally **not** committed to git. Create your own key once:

```bash
keytool -genkeypair -v -keystore android/app/release.keystore -alias mykey \
  -keyalg RSA -keysize 2048 -validity 10000 \
  -storepass YOUR_PASS -keypass YOUR_PASS \
  -dname "CN=Your Name, C=CN"

# then create android/keystore.properties (never commit it):
#   storeFile=release.keystore
#   storePassword=YOUR_PASS
#   keyAlias=mykey
#   keyPassword=YOUR_PASS
```

With that file present, `assembleRelease` produces a signed, installable APK; without it, the release build still compiles but stays unsigned.

## Network troubleshooting (Wi-Fi client isolation)

Some networks (campus / public Wi-Fi) drop device-to-device unicast while still passing broadcasts, so discovery works but connecting times out. The app detects this, explains it in the log, and can tunnel the link over USB:

```bash
adb reverse tcp:8900 tcp:8900    # phone follows PC over USB
adb forward tcp:8910 tcp:8910    # PC follows phone over USB

adb shell am start -n com.coresound.source/.MainActivity --es bridge 127.0.0.1:8900
bin/coresound.exe room -bridge 127.0.0.1:8910
```

## Repository layout

- `core/` — Go core: Kalman clock sync, timestamp-sorted chunk scheduling, codec, zero-config discovery, decentralized room/host/sink, native `waveOut` playback
- `cmd/coresound/` — Windows desktop entry point
- `android/` — fully symmetric Android app (source and follower), see `android/README.md`
- `tools/` — Python capture/playback helpers (only capture needs Python)
- `third_party/opus-go/` — vendored pure-Go Opus codec (BSD-3-Clause, no cgo)
- `NOTICE.md` — algorithm/code provenance and licenses
- `README.zh-CN.md` — 中文说明

## Contributing

This project is published so that people can **download it, study it, and iterate on it together**. If you have a better approach to clock sync, latency, audio routing or anything else — open an issue or a pull request. Better ideas are always welcome; let's build it together.

## License & provenance

Personal learning / research use, non-commercial. Third-party algorithm sources and their licenses are documented in `NOTICE.md`.
