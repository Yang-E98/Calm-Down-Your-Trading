# Calm Down Your Trading

[English](README.md) | **简体中文**

[![Release APK](https://img.shields.io/github/v/release/Yang-E98/Calm-Down-Your-Trading?label=Android%20APK)](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

面向个人投资者的**投资研究与反情绪化交易决策支持系统**。
在头脑冷静时把交易计划锁进系统，到达价格触发点时由确定性规则把你当初写下的理由原样推回给你，并由带证据、带失效条件、懂诚实弃权（`ABSTAIN`）的定量与 AI 研究辅助复盘——**全程只读，绝不自动下单**。

> **移动端支持说明：目前仅支持 Android，暂未开发 iOS**
> 原生移动端目前**只有 Android 版本**（要求 Android 14+ / `minSdk 34`，可直接到 [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) 下载预编译 APK）。
> **尚未开发 iOS App。** 如果你使用 iPhone、iPad 或电脑，可以通过 Tailscale 直接在浏览器打开后端**内嵌的中英双语 Web 控制台**（`http://<Tailscale-IP>:8080/`），并配合 iOS 版 `ntfy` App 接收实时到价推送。

---

## 核心原则

1. **确定性触发，隔离盘中情绪** — 目标价与止损提醒只按提前设定的规则触发，不受盘中恐慌或他人观点左右。
2. **只研判、不下单** — 后端与大模型永远不生成或提交任何交易指令；所有实盘/模拟下单由你在券商客户端手动确认。
3. **触发通知原样带回你的理由** — 到价提醒会附带你当初冷静写下的备注，让冷静时的自己说服恐慌时的自己。
4. **有证据、有失效条件、懂诚实弃权** — 缺少核心现金流财报、遇到不支持行情的市场，或盘后突发冲击尚未走完完整常规交易日（RTH）时，系统强制输出 `ABSTAIN` 或触发安全门拦截，不拍脑袋给看多信号。

---

## 运行前需要准备什么

### 必需准备（跑通核心功能）

| 准备项 | 具体要求 | 说明 |
| :--- | :--- | :--- |
| **券商账号与网关** | **moomoo（富途）账号** + 官方 **moomoo OpenD** 本地网关 | OpenD 运行在本机回环地址 `127.0.0.1:11111`（全程只读，默认支持先接模拟账户）。美股实时快照与 RTH 分档资金流需要对应行情权限；OpenD 不支持的市场（如新加坡正股）会自动降级为 `ABSTAIN`。 |
| **后端运行主机** | 任意 Linux / macOS / Windows 机器（推荐 **Ubuntu 24.04 x86_64 VPS**） | 用于 7×24 运行 OpenD 与 Go 后端，确保持续监控行情触发与定时研报。**注意**：同一时刻只允许一个后端实例连接你的 moomoo 账号。 |
| **私有内网组网** | 免费 **[Tailscale](https://tailscale.com/)** 账号 | 在后端主机和手机上安装 Tailscale 即可走 WireGuard 私有内网互联（`100.x.y.z:8080`），**无需买域名，也绝不暴露公网端口**。 |
| **Go 工具链** | **Go 1.25+**（推荐 **Go 1.27.3**） | 用于从源码编译或运行后端。内置纯 Go SQLite（`modernc.org/sqlite`），无需安装 Postgres 或配置 CGO。 |
| **客户端设备** | **Android 14+ 手机**（`minSdk 34`）或任意现代浏览器 | Android 直接下载 [Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) 中的 APK；iOS / 电脑请使用浏览器访问内嵌 Web 控制台。 |

### 可选准备（按需开启进阶能力）

- **手机实时推送（`ntfy`）**：在手机安装免费 [ntfy](https://ntfy.sh/) 客户端（Android / iOS 均有），并在 `backend/config.yaml` 中填写一串长随机 `notify.ntfy_topic`，即可接收规则触发与研报就绪推送。
- **定时 AI 研究执行器（`sm-executor`）**：一台可运行只读 LLM CLI / API（例如受限沙箱模式下的 Codex CLI）的 Linux 主机，配合独立 `analysis.executor_token`。SEC EDGAR 时点 XBRL 财报与公开行情开箱即用；如需宏观利率曲线可额外配置免费 **FRED API Key**。
- **自行二次开发/编译 Android**：仅在你需要修改 App 代码时才需要，准备 **JDK 17** 与 **Android SDK（API 35）**（见 [`android/README.md`](android/README.md)）。

---

## 架构简介

整体采用极简的 **「单二进制 Go 后端 + 单文件 SQLite」** 架构，券商接入严格限制在本地回环，AI 分析则被隔离在独立的只读沙箱执行器中：

```text
┌──────────────────── 自托管主机（推荐 Ubuntu 24.04 VPS） ────────────────────┐
│                                                                             │
│  [1] moomoo OpenD（官方本地网关，仅监听 127.0.0.1:11111，只读）              │
│         ▲  TCP 自定义帧 + Protobuf（自研纯 Go 协议层，无第三方社区 SDK）      │
│         ▼                                                                   │
│  [2] Go 后端（backend/cmd/server，单二进制 + SQLite 权威库）                 │
│       • 持仓与离线快照回退          • 确定性到价/止损规则引擎（CAS 防重）     │
│       • 美股定量 / XBRL / 资金流    • 概率预测自动结算与 Brier 审计计分板     │
│       • REST API + 内嵌中英双语 Web 控制台（go:embed）                       │
│         ▲                                           │                       │
│         │ 租约围栏 API（独立 executor_token）        │ 到价与研报通知         │
│         ▼                                           ▼                       │
│  [3] 受限 AI 执行器（可选，sm-executor）      ntfy 推送服务                  │
│       （只读沙箱 + nftables 出站白名单）                                     │
└────────────────────────── Tailscale WireGuard 私网 ─────────────────────────┘
                                      ▲
                                      ▼
       [4] 客户端：Android 原生 App（Kotlin/Compose） |  浏览器 Web 控制台
```

1. **券商网关层（`moomoo OpenD`）**：只绑定本机 `127.0.0.1:11111`，后端直接实现 44 字节帧头 + Protobuf 通信，方便审计且不依赖未审查的社区封装库。
2. **核心后端与存储（`backend/cmd/server` + SQLite）**：单个静态可执行文件统筹规则引擎、行情推送监听、持仓快照、SEC EDGAR 时点 XBRL（含扣 SBC 经济自由现金流）、OpenD 完成盘分档资金流、盘后冲击安全护栏以及 `5D/21D/63D` 预测 Brier 结算，同时通过 `go:embed` 内嵌双语 Web 控制台。
3. **可选受限 AI 执行器（`backend/cmd/smexecutor`）**：使用与管理端完全隔离的 `executor_token` 按租约领取分析任务，按 `llm/prompts/` 提示词生成符合 JSON Schema 的结构化报告并回传校验；执行器无权读取持仓、规则，也无法下单。
4. **客户端接入（Tailscale 私网）**：
   - **Android 客户端（`android/`）**：Kotlin + Jetpack Compose 原生实现，包含 **信号（Signals）/ 依据（Rationale）/ 持仓（Positions）/ 计划（Plans）/ 枢纽（Hub）** 五大页面，支持中英双语与 Material You 深色模式。
   - **Web 控制台**：访问 `http://<Tailscale-IP>:8080/` 即可在桌面端或 iOS Safari 使用。

---

## 快速开始

### 1. 启动 Go 后端

```bash
cd backend
cp config.example.yaml config.yaml
# 生成强随机 Token 并填入 config.yaml 的 http.auth_token：
openssl rand -hex 24

# 编译、运行测试并启动（OpenD 未启动时后端也能运行，OpenD 上线后自动重连）
go build ./... && go vet ./...
go test -race ./...
go run ./cmd/server
```

启动后在浏览器打开 `http://127.0.0.1:8080/` 即可看到内嵌 Web 控制台。

### 2. 安装并连接 Android App

1. 前往 [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) 下载 `calm-down-your-trading-v0.5.0-debug.apk` 安装到 Android 14+ 手机。
2. 将后端主机与手机加入同一个 Tailscale 网络，把 `config.yaml` 中的 `http.listen` 改为 `<后端 Tailscale IP>:8080` 并重启后端。
3. 打开 App → **枢纽 / 设置页** → 填入 `http://<后端 Tailscale IP>:8080` 与相同的 `http.auth_token` 即可使用。

### 3. 可选：在 VPS 部署定时 AI 研究执行器

完整 `systemd` 定时任务、只读 Codex CLI 安全配置、JSON Schema 与 `nftables` 出站防火墙模板见 [`deploy/vps-executor/README.md`](deploy/vps-executor/README.md) 与 [`llm/README.md`](llm/README.md)。

---

## 仓库目录

```text
backend/                 Go 后端、OpenD 协议层、定量/XBRL/资金流引擎与内嵌 Web 控制台
android/                 Android 原生客户端源码（Kotlin + Jetpack Compose，中英双语）
llm/                     大模型研究提示词模板（v1/v2/v3）与策略经验库骨架
deploy/vps-executor/     Ubuntu 24.04 VPS 部署模板（systemd、nftables、一致 SQLite 备份）
.github/workflows/       CI：Go 竞态测试 + Web/Android 跨端契约测试
```

---

## 安全红线

- **绝不暴露公网**：后端监听地址采用 fail-closed 白名单，仅允许回环（`127.0.0.1` / `::1`）或 Tailscale 网段（`100.64.0.0/10`）；非回环监听强制要求配置非空 Bearer Token。
- **凭据严格隔离**：管理接口拒绝 `executor_token`，执行器接口拒绝管理 `auth_token`。
- **券商只读接入**：绝不调用 `unlock_trade` 或 `place_order`。
- **敏感配置不入库**：`backend/config.yaml`、`backend/data/` 与 `android/local.properties` 均已加入 `.gitignore`。

---

## 开源协议与免责声明

本项目采用 [MIT License](LICENSE) 开源。
本项目仅供个人投资研究、数据整理与交易纪律辅助使用，**不构成任何投资建议或收益承诺**。市场有风险，实盘交易请自行独立判断并承担全部风险。
