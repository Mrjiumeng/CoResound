# CoResound 代码来源声明

本项目为个人学习研究用途，非商业使用。以下算法与实现参考了开源项目，按各自许可保留声明。

| 本项目文件 | 来源 | 许可 | 说明 |
|---|---|---|---|
| `core/clock.go` | `Sendspin/time-filter`（C++ 原版）+ `Sendspin/SendspinKit`（Swift 调参版） | Apache-2.0 | 二维 Kalman 时钟滤波器；采用 Swift 版参数 |
| `core/audio.go` (`CorrectionPlanner`) | `Sendspin/SendspinKit/Sources/SendspinKit/Audio/SyncCorrection.swift` | Apache-2.0 | 滞回纠偏调度器，移植为纯 Go |
| `core/audio.go` (帧分散思路) | `snapcast/client/stream.cpp` | GPL-3.0 | 仅参考"分散增删帧"思想，未复制代码 |
| `core/spatial.go` | `AudioFlow-LR/app/src/main/java/.../ChannelRouter.java` | PolyForm Noncommercial 1.0 | 仅参考 PCM 域增益与快路径设计 |
| `core/monotonic.go` | `audiosync/core/src/clock.rs` | GPL-3.0 | 仅参考进程起点单调时钟模式 |
| `core/protocol.go` | `Sendspin/spec` 1.0.0-rc2 | Community-Spec-1.0 | 简化消息模型 |
| `core/codec.go` + `third_party/opus-go/` | `kazzmir/opus-go` | BSD-3-Clause | 纯 Go Opus 编解码，无 cgo；源码随仓库内置于 `third_party/opus-go` |

保留 Apache-2.0 原始版权头于 `core/clock.go`。

若未来改变为非个人学习研究用途，需重新评估上述许可证义务。
