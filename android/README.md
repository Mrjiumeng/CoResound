# CoResound — Android

**Author:** Chu Minghao (楚明昊) · **3174546481@qq.com** · [serve.kesug.com](https://serve.kesug.com)

A phone can be the **source** (streams whatever it is playing to everyone else) or a **follower** (plays another device's sound in sync). It is fully symmetric with the PC build — no master/slave roles.

## Requirements

- Android 10 (API 29) or newer
- All devices on the same Wi-Fi **without client isolation** (home routers are fine by default; campus / public Wi-Fi usually isolate clients)
- Building requires JDK 17 + Android SDK

## Build

Run Gradle from an ASCII path if your project lives under a non-ASCII directory (AGP refuses non-ASCII project paths):

```bash
source /d/AndroidDev/env.sh
cd /d/AndroidDev/coresound-android      # ASCII junction pointing at the real project
./gradlew.bat assembleDebug
```

Artifacts:

| Variant | Path | Notes |
|---|---|---|
| debug | `app/build/outputs/apk/debug/app-debug.apk` → `../dist/coresound-source-debug.apk` | debuggable |
| release | `app/build/outputs/apk/release/app-release.apk` → `../dist/coresound-release.apk` | not debuggable, properly self-signed — use this for daily installs |

Release signing reads `android/keystore.properties` (never committed — see the main README for how to create your own key). Debug and release signatures differ, so switching from a debug install to release needs one uninstall:

```bash
./gradlew.bat assembleRelease
adb uninstall com.coresound.source          # only needed when switching from debug
adb install app/build/outputs/apk/release/app-release.apk
```

## Usage

PC:

```bash
bin/coresound.exe room -capture      # join the room; auto-claim when this PC plays
```

Phone: **opening the app is enough — you are already in the room.** No "join" button, no IP entry, no host selection. The status screen shows live who you are following and how many chunks were played, buffered and dropped.

- PC plays music → the phone follows automatically
- Phone plays in any app → the phone takes over as source and the PC follows
- Whoever stays silent for 3 seconds automatically steps down; the room goes idle

To make the phone a source, tap "Use this phone's sound" once and accept the system dialog — that dialog is the only legitimate way Android allows capturing **other apps' audio** (audio only, no screen). A phone that is only a follower never sees it.

## On-screen buttons

| Button | What it does |
|---|---|
| Use this phone's sound as source | Requests the audio-capture permission, then auto-claims when the phone plays |
| Stop using this phone's sound | Stops capture and releases the source role |
| Mode: Low-latency / Quality (tap to switch) | Switches the room-wide latency profile; only effective when this device is the source, followers follow automatically |
| Play a 10 s test tone | Makes some noise locally to verify sync |
| Leave the room | Full exit |

**There is no "join room" button** — opening the app joins automatically. The capture permission is only requested when the phone wants to be a source; a pure follower never triggers any prompt.

### Modes & adaptive timing

The source owns the room-wide timing and ships it in `stream_start` (`lead_ms` + `drop_ms`); followers need zero interaction:

| Mode | Lead | Drop window | Effect |
|---|---|---|---|
| Low-latency (default) | 30 ms | 60 ms | Tightest alignment; converges to the 30 ms floor on a clean network |
| Quality | 120 ms | 250 ms | Deep buffers that ride out jitter without stuttering |

`Follower.kt` reports `sink_report` every second (played / dropped / queue depth / drift / current lead); `LocalHost.kt` aggregates them and adapts: any fresh dropout widens the lead and drop window immediately, and 10 s of stable playback tightens the lead by 10 ms back toward 30 ms. Updates are re-announced with the **same generation**, so followers never reset their queue or restart the `AudioTrack`. While claiming, the status screen shows the live `lead` / `drop` values.

## Implementation notes

- `Discovery.kt` — UDP 8901 broadcast announcements + unicast echo, wire-compatible with `core/discovery.go`
- `LocalHost.kt` — TCP server for the source role (default port 8910): answers clock probes, pushes PCM, aggregates `sink_report`, adapts lead/drop and re-announces `stream_start`
- `Follower.kt` — follower: 8-probe bursts with best-sample selection and least-squares drift fitting; writes frames into `AudioTrack` at the scheduled instant; drops late chunks per the source's `drop_ms` and reports play health every second
- `RoomService.kt` — foreground service running the "elect source → follow / claim / release" decision loop
- Frame format matches `core/transport.go` exactly: `u32be(length) + u8(kind) + payload`
- Default stream is `pcm_s16le` (48 kHz / stereo / 20 ms / 960 frames), so the phone needs no Opus decoder; add `-codec opus` on the PC side to save bandwidth

## Known limitations

- Capture covers all capturable MEDIA/GAME/UNKNOWN audio; per-app selection is not implemented yet
- Apps that set `allowAudioPlaybackCapture="false"` cannot be captured (platform restriction)
- Some ROMs freeze foreground services in the background — disable battery optimization for this app
- One source per room at any moment; multi-source mixing is not done yet
- Reconnects are automatic; bitrate adaptation is not implemented (latency/buffer adaptation is)

## USB debugging (when Wi-Fi has client isolation)

```bash
adb reverse tcp:8900 tcp:8900    # phone → PC
adb forward tcp:8910 tcp:8910    # PC → phone

# phone joins as a follower through the USB tunnel
adb shell am start -n com.coresound.source/.MainActivity --es bridge 127.0.0.1:8900

# PC follows the phone through the USB tunnel
bin/coresound.exe room -bridge 127.0.0.1:8910
```
