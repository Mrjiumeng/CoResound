# 音源共响 CoResound

作者：**楚明昊** ｜ 官网：<https://serve.kesug.com>

个人学习研究用途，非商用。核心为 Go；Opus 编解码使用本地纯 Go 模块 `opus-go`（无 cgo、无需编译器）。

## 架构：没有中心服务器，谁在放谁就是同步源

设备打开软件就自动加入同一个房间，**不需要输入 IP，不需要指定哪台是主机**：

1. 每台设备用 UDP 广播（`8901`）持续播报自己的 ID、名称、监听端口、是否正在播放
2. 整个房间同时只有一个"同步源"，由 `(是否在播放, 申领代次, 设备 ID)` 决定优先级，所有设备用同一套规则独立算出同一个结果，不需要协商
3. 某台设备开始出台声，就自动申领为源（`gen+1`）；停声 3 秒自动让位
4. 其余设备自动连到当前源，做时钟同步并在时间戳到点时出声
5. 任何一台设备退出后，剩下的设备重新选出新源

这意味着"电脑放歌 → 手机同步响"和"手机放歌 → 电脑同步响"是同一套代码、同一个方向，不是两套逻辑。

### 关于"投屏"

抓取**别的 App 正在播放的声音**（内部音频）在 Android 上只有 MediaProjection 这一条合法通道，没有第二条。但请注意它的真实边界：

- 它**只抓音频，不推画面**，不是投屏
- **只有手机要当音源时才需要授权**；手机只当接收端时完全不弹
- 授权由系统弹窗完成，每个会话一次，应用无法绕过（这是系统级隐私门）

之前的版本把它做成了"必须先授权才能用"，这是设计错误，现在已经改成按需。

## 代码结构

- `core/clock.go`：二维 Kalman 时钟滤波器（offset + drift）
- `core/audio.go`：时间戳排序队列（并发安全）、滞回纠偏调度器、均匀分散增删帧
- `core/spatial.go`：PCM 域声道矩阵、平衡、独立增益、软削顶
- `core/protocol.go`：控制消息模型（含 `stream_start` / `stream_stop`）
- `core/transport.go`：二进制帧封装、音频块编解码
- `core/codec.go`：Opus 编解码；以及 PCM 打包/解包
- `core/discovery.go`：**零配置发现**，UDP 广播 + 单播回声
- `core/room.go`：**去中心房间**，自动申领、自动让位、自动跟随、防回声
- `core/host.go`：当本机是源时的 TCP 服务端（时钟应答 + PCM 推流）
- `core/sink.go`：当本机是接收端时的客户端（时钟探测 + 定时播放）
- `core/audioout.go` / `audioout_windows.go`：**原生 waveOut 播放**，不依赖 Python / PyAudio
- `core/monotonic.go`：进程起点单调时钟
- `tools/capture_win.py`：Windows WASAPI 回环采集 helper（输出 s16le 到 stdout，采集仍需要它）
- `android/`：Android 端（与 PC 完全对称，既能当源也能当接收端）

代码来源与许可见 `NOTICE.md`。

### 依赖

| 功能 | 需要什么 |
|---|---|
| 播放（当接收端出声） | **什么都不用装**，直接调 Windows `waveOut` |
| 采集（当音源） | Python 3 + `pip install PyAudioWPatch` |

程序会自动在机器上所有 Python 里找一个装了 PyAudioWPatch 的；找不到时会明确提示，并且仍然可以正常当接收端（照样有声音）。

### 网络受限时的自动回退

某些网络（校园网、开了客户端隔离的 Wi-Fi）会丢弃设备间单播：广播发现正常，但一端连不上另一端。此时程序会打完直连地址后自动尝试同端口的 `127.0.0.1`，也就是 `adb forward` 暴露的通道，并在日志里说明原因：

```text
[room] 连不上 10.245.33.215:8910：dial tcp ... i/o timeout（若网络隔离设备间通信，用 -bridge 或开启 USB 通道）
playback: waveOut (local device)
```

### 多设备时的两个坑（已修）

1. **地址在两张网卡之间来回跳**。一台机器同时有 Wi-Fi（`10.245.40.78`）和虚拟网卡（`172.30.210.63`）时，广播从不同接口出去，源地址随之不同。以前用「数据包来源地址」当对方地址，于是对方地址每 1.2 秒在两个 IP 之间翻转，连接时通时不通——三台设备时最容易表现为"全都没声音"。现在每台设备把自己的 LAN IP 写进广播内容里（`ip` 字段），地址稳定不跳。
2. **同机同名设备会互相当成"自己"**。双击两次会起两个实例，ID 都是主机名，互相忽略广播。现在默认 ID 带端口后缀（`laptop-jiumeng-8900`），两个实例能正确互认。

另外补了两个容错：

- 主机在**接受连接时立刻下发格式**，不再等对端 hello，避免一次丢消息导致对方永久静音
- 接收端如果没收到 `stream_start`，按默认的 `pcm_s16le` 继续放，而不是静音
- 直连失败会自动尝试同端口的 `127.0.0.1`（`adb reverse/forward` 通道）

## 同步是怎么做到对齐的

每个音频块都带一个"应该在什么时候被听到"的时间戳，所有设备按同一个时间戳排期，所以**接收端之间严格对齐**，与网络快慢无关。

延迟由三段组成，代码里逐段压掉：

| 段 | 之前 | 现在（同步优先） | 怎么压的 |
|---|---|---|---|
| 播放缓冲 `lead` | 200ms | **30ms** | 越短越紧；30ms 是还能吸收 Wi-Fi 抖动的下限 |
| 设备输出队列 | 160ms（waveOut 8 块） | **≈40ms**（2 块） | 减缓冲，并按实测队列深度提前排期 |
| 采集管线延迟 | 未补偿 | **-30ms** | 抓到的一帧其实已经响了约 30ms，时间戳按发声时刻回推 |

实测调度误差（`lag`）从正的几十到几百毫秒压到 **±15ms 以内**，接收端之间差 3ms 左右。

### 两种模式：同步优先 / 音质优先

源端决定全屋参数，通过 `stream_start` 下发，接收端**不需要任何设置**：

| 模式 | lead | 输出缓冲 | 丢弃窗 | 适用 |
|---|---|---|---|---|
| `sync`（默认） | 30ms | 2 块 | 60ms | 家用路由器、追求最低延迟 |
| `quality` | 120ms | 5 块 | 250ms | 网络抖动大、宁可稍晚也绝不卡顿 |

电脑：`coresound room -mode quality`。手机：App 首页点"模式：…（点切换）"。只有当本机是源时切换才会改变全屋；当接收端时自动跟随源的设置。

### 自适应补偿：卡顿自动放宽，稳定后自动收紧

接收端每秒上报 `sink_report`（已播放数、丢弃数、队列深度、播放偏差、当前 lead）。源端汇总后统一调整，再重新下发 `stream_start`（**不改变 gen**，接收端不重置队列、不重启解码器）：

- 任意设备出现新的丢弃 → 立即把 lead +20ms、丢弃窗 +40ms（上限 250ms / 400ms），先消灭卡顿
- 播放偏差 > 20ms → 暂停收紧
- 连续 10 秒无丢弃且偏差正常 → lead −10ms，一路收敛回 **30ms** 下限
- 设备离线 15 秒后从统计里移除，避免一条陈旧数据把全屋钉在大缓冲

网络差时自动变"音质优先"，网络好时自动回到"同步优先"，不用手动调。状态页和日志里能看到实时 `lead` / `drop` 值。

### 关于"源设备自己也在响"

物理上限在这里：源设备的声音是**别的 App 直接送到喇叭**的，我们既不能让它等 60ms，也不能把它静音。所以：

- **接收端之间**：严格对齐（同一时间戳、同一 lead）
- **接收端 vs 源设备自己的喇叭**：差一个 `lead + 设备输出队列`，同步优先档现在约 **30–70ms**

想要 0 差只有一个办法：**源设备自身静音**（手机音量关掉 / 电脑用耳机），由其他设备出声。这不是代码能绕过的，任何同类产品（AirPlay、Snapcast、Sonos）都一样——它们的源设备本身不发声。

### 微调

```bash
bin/coresound.exe room -mode quality          # 网络抖动大时切音质优先
bin/coresound.exe room -lead 45               # 手动指定 lead；默认按 -mode 取 30/120
bin/coresound.exe room -capture-lag 30        # 源端采集延迟补偿，声音偏晚就调大
bin/coresound.exe room -trim -20              # 本机整体提前 20ms，用来听感对齐
```

`-lead` 只影响**本机当源时**下发的房间参数；当接收端时一律以源端的 `stream_start` 为准。留空（`-lead 0`）则由 `-mode` 和自适应循环接管。

## 运行

**最简单：直接双击 `bin\coresound.exe`。** 它会自己加入房间、开始采集系统声音，窗口保持打开并显示实时状态，关窗口即退出。

命令行等价形式：

```bash
# 电脑：加入房间，播放声音时自动接管为同步源
bin/coresound.exe room -capture

# 只做接收端（不出声）
bin/coresound.exe room -play=false

# 只用合成音源压测（不碰真实声卡）
bin/coresound.exe serve -addr :8900
bin/coresound.exe sink  -addr 127.0.0.1:8900 -id lab-1

go test ./...            # 单元测试
bin/coresound.exe selftest  # 时钟同步仿真
```

`room` 常用参数：`-mode sync|quality`、`-name`、`-capture`、`-play`、`-codec pcm|opus`（默认 `pcm`，无解码器依赖）、`-disc-port`、`-bridge`。完整参数见 `coresound help`。

手机端：装 `dist/coresound-source-debug.apk`，**打开即自动入房**，不用点"加入"、不用填 IP。要让手机当源再点"用本机声音当同步源"；首页的"模式"按钮切换同步优先 / 音质优先。状态页实时显示当前模式、`lead`/`drop` 实测值、已播放块数、缓冲块数和丢弃数。

## 实测结果

时钟同步仿真：1 秒内不确定度收敛到约 37µs，4 秒后约 20µs，60ppm 晶振漂移被正确估计。

同机双实例（零配置发现 + 自动申领）：

```text
[room] peers: PC-B(idle,172.30.210.63:8902)
[room] claimed as source (gen 1)
[room] role=SOURCE peers=1
```

```text
[room] peers: PC-A(playing,172.30.210.63:8900)
[room] following PC-A at 127.0.0.1:8900
stream started: codec=pcm_s16le rate=48000 ch=2 lead=30ms drop=60ms gen=1
sink devB: queue=3 err=1us drift=0.0ppm dropped=0 played=664 peak=1.000 lag=-14ms lead=30ms ctl=12 audio=664/664
```

电脑 → 手机（真机 PGEM10 / Android 16）：

```text
I CoResoundDisc: peer PC-GAME 10.245.40.78:8900 playing=true gen=1
I CoResoundRoom: following PC-GAME at 127.0.0.1:8900
I CoResoundRoom: stream started (48000Hz, lead 30ms, drop 60ms, gen 1)
I CoResoundFollower: played=295 dropped=0 queue=3 synced=true outLat=20ms lead=30ms drop=60ms
```

手机 → 电脑：

```text
I CoResoundHost: stream_start gen=1
I CoResoundRoom: claimed as source gen=1
I CoResoundHost: sink connected from 127.0.0.1
```

```text
[room] following PGEM10 at 127.0.0.1:8910
stream started: codec=pcm_s16le rate=48000 ch=2 lead=30ms drop=60ms gen=1
sink pc: queue=3 err=3902us drift=0.0ppm dropped=0 played=321 peak=0.238 lag=-13ms lead=30ms
```

双向都做到 **丢弃 0**、队列稳定 2–4 块（约 40–80ms 缓冲）、峰值与原始幅度吻合（0.25 → 0.238/0.251）。以下日志为典型形态，具体数值随网络与声卡而变。

### 已知限制：Wi-Fi 客户端隔离

本次真机验证所在网络（校园网 `TSNU-Student`）开启了 **AP 客户端隔离**：广播能到，但任何设备间单播（TCP / UDP / ICMP）全部被丢弃。实测证据：

- 电脑 ping 手机、手机 ping 电脑，100% 丢包
- 两端 TCP `connect` 均 3000ms 超时
- 但双方都能收到对方的广播播报（所以发现能成功）

这是网络策略，不是代码问题。因此在隔离网络里真机链路是通过 `adb reverse/forward` 打通的：

```bash
adb reverse tcp:8900 tcp:8900   # 手机 → 电脑
adb forward tcp:8910 tcp:8910   # 电脑 → 手机
```

家庭路由器默认不隔离客户端，同一 Wi-Fi 下两边直接互通，不需要上面这两条命令。程序里也预留了 `-bridge 127.0.0.1:8910` / `--es bridge 127.0.0.1:8900` 这类联调开关。

### 防回声

一台设备在"跟随"另一台设备时，会把对方的音频从自己的扬声器放出来；如果它同时开着采集，就会把自己的回放再抓一遍，两台设备会互相抢源。所以自动申领在"正在跟随"时被禁用——只有当前没有源时才会自动接管。要主动接管，点手机上的"用本机声音当同步源"或让原来的源停止出声。

## Android 构建环境

工具链全部在 `D:\AndroidDev`（JDK 17 / Android SDK / Gradle 8.9 / Gradle 缓存）：

```bash
source /d/AndroidDev/env.sh
cd /d/AndroidDev/coresound-android   # 指向中文路径工程的 ASCII 目录联接

./gradlew.bat assembleDebug          # 调试版
./gradlew.bat assembleRelease        # 正式版（已配置自签名）
```

| 版本 | 产物 → 分发路径 | 说明 |
|---|---|---|
| debug | `app/build/outputs/apk/debug/app-debug.apk` → `dist/coresound-source-debug.apk` | 可调试，debug 签名 |
| release | `app/build/outputs/apk/release/app-release.apk` → `dist/coresound-release.apk` | 不可调试，正式自签名，适合日常安装 |

release 签名使用 `android/app/release.keystore`（别名 `coresound`，RSA 2048，有效期 10000 天），配置见 `app/build.gradle.kts` 的 `signingConfigs.release`。由于它和 debug 签名不同，从 debug 版切换到 release 版需要先 `adb uninstall com.coresound.source` 再安装；本应用没有持久化数据，卸载不会丢配置。

安装到手机：

```bash
adb install -r android/app/build/outputs/apk/release/app-release.apk
```

## 下一步

1. 在家用路由器上做一次无隔离的真机验证
2. 声学校准（SoundMesh 首次到达算法），把多设备相位对齐到 1ms 内
3. 5% 丢包下的 NACK 重传
4. 把 Python 采集/播放 helper 换成原生实现，去掉 Python 依赖
5. 房间内多源混音（目前是"同一时刻只有一个源"）
