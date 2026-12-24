# ZTEPlus 局域网测速（LAN Speed）

> 本仓库为 [ZTEPlus v2.0.0](https://github.com/MiohalationM/zteplus) 官方独立插件仓库（已标记 `zteplus-plugin` Topic，支持在 ZTEPlus 面板「插件市场」直接搜索、验签与一键安装更新）。

- **一键安装**：打开 ZTEPlus Web 控制台 → **插件中心 → 社区插件市场** → 搜索 `lan-speed` → 下载并安装
- **手动安装**：前往本仓库 [GitHub Releases](https://github.com/MiohalationM/zteplus-plugin-lan-speed/releases/latest) 下载 `.rpkg` 安装包（附带官方 Ed25519 公钥 `zteplus-official-plugins.pub`）
- **官方发布者公钥**：`rpkg-v1-public 1347a70547897558af0068c33de919750521cd34cce23a25b635b5e8a6d3a925`

---

# 内网测速与链路监控（`lan-speed`）

免命令行在手机或电脑浏览器一键测量路由器与终端之间的 **Wi-Fi / 有线上下行速率、往返延迟与网络抖动**，并持续在内存中监测路由器到上游 DNS 与本机控制面的 **2 小时 TCP 链路质量趋势**。

## 核心特性

- **零闪存磨损测速引擎**：启动时仅预分配一块 256 KiB 不可压缩伪随机内存缓冲，测速数据与近 20 条对比记录全部驻留内存（RAM），日常零闪存写入。
- **并发与内存受控**：`GET /api/download` 与 `POST /api/upload` 共享 4 路并发信号量上限，单次流限制在 `64 KiB – 16 MiB`；上传读取复用 `sync.Pool` 缓冲，内存上限 `32 MiB`，绑定 `non_cpu0` 避开 CPU0 软中断竞争。
- **房间位置对比**：内置「客厅 5G / 主卧 / 次卧 / 书房 / 有线直连」快捷标签，方便对比不同位置或无线调优前后的速率与延迟差异。
- **轻量 SmokePing 链路监控**：默认每 60 秒并发探测阿里 DNS (`223.5.5.5:443`)、腾讯 DNSPod (`1.12.12.12:443`) 与本机控制面 (`127.0.0.1:9099`)，内存中保留最近 120 个样本并计算均值、P95 与丢包率。
- **原生 ZTEPlus 控制台风格**：直接接入 `/api/v1/rpkg-sdk/theme.css` 与 `bridge.js`，零外链、零内联脚本，自动跟随亮暗主题与 iframe 高度，适配手机 `390px` 屏幕。

## 打包与离线校验

提供两种变体包（共享同一 `id` 与 `version`/`revision`）：

- **独立版 `lan-speed-1.1.0-arm64.rpkg`**：内含 `bin/lan-speed.xz`，兼容 ZTEPlus `v2.0.x` 与 `v2.1+`；若宿主已安装 `zteplus-box` 运行时（或使用精简内置宿主），启动脚本会自动优先复用共享代码页降低内存占用。
- **精简壳版 `lan-speed-1.1.0-arm64-shared.rpkg`**：仅数 KiB、不含二进制载荷，要求 ZTEPlus `v2.1.0+` 并依赖 `zteplus-box`（`MiohalationM/zteplus-plugin-box >= 2.1.0`）。

```bash
# 运行离线 Go 单测、薄壳保护测试、双构建逐字节一致以及 Go/Python 双端签名校验
ZTEPLUS_ROOT=/path/to/zteplus bash verify.sh

# 仅打包独立版（可选 RPKG_KEY / RPKG_PUB 启用 Ed25519 签名）
ZTEPLUS_ROOT=/path/to/zteplus bash pack.sh /tmp/lan-speed-1.1.0-arm64.rpkg

# 仅打包精简壳版，或同时构建双变体
ZTEPLUS_ROOT=/path/to/zteplus bash pack.sh --shared /tmp/lan-speed-1.1.0-arm64-shared.rpkg
ZTEPLUS_ROOT=/path/to/zteplus bash pack.sh --all /tmp/out
```

## 接口说明

| 路径 | 方法 | 说明 |
|---|---|---|
| `/api/ping` | `GET` | 返回 `204 No Content`，用于测量 RTT 与抖动 |
| `/api/download?bytes=<n>` | `GET` | 流式下载不可压缩测试数据（默认 4 MiB，范围 64 KiB–16 MiB） |
| `/api/upload` | `POST` | 丢弃式测速上传（上限 16 MiB），返回 `bytes`、`duration_ms`、`mbps` |
| `/api/results` | `GET / POST / DELETE` | 读取、保存或清空内存中最近 20 条测速对比记录 |
| `/api/monitor` | `GET` | 返回监控目标延迟统计与最近 120 个采样点 |
| `/api/monitor/probe` | `POST` | 立即触发一次探测（同时仅允许 1 次并发执行） |
| `/api/monitor/targets` | `PUT` | 校验并原子保存 1–6 个 TCP 监控目标至 `${RPKG_DATA_DIR}/targets.json`（校验 `/Plugin ≥ 2.5 MiB` 安全底线） |
| `/api/status` | `GET` | 返回运行时间、并发流数、最新测速结果与监控摘要 |

## 目录与持久化

- `applet/`：导出 `func Main()` 的纯标准库多合一（`zteplus-box` / `zteplus-compact`）applet 包；`cmd/lan-speed/main.go` 为薄入口。
- `bin/run.sh`：按 `RPKG_DEP_BIN` → `RPKG_BUILTIN_BOX` → `RPKG_SHARED_BOX` → `bin/lan-speed.xz` 顺序启动，监听 `127.0.0.1:${RPKG_ADMIN_PORT:-9110}`；检测到 `RPKG_HOST_API` / `RPKG_HOST_TOKEN` 时自动通过 `POST /v1/summary` 非阻塞上报摘要（旧版宿主自动跳过）。
- `scripts/probe.sh`：插件快捷操作「立即测延迟」脚本（支持共享运行时与动态 `RPKG_ADMIN_PORT`）。
- `${RPKG_DATA_DIR}/targets.json`：仅在用户保存自定义监控目标时以 `0600` 原子写入，默认使用内置目标且零写入。
