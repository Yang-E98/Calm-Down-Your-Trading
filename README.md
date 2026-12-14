# Calm Down Your Trading

> **Lock your plan in before emotions arrive; let deterministic rules remind you at the trigger point, and let evidence-backed AI research cross-check your thesis — without ever touching trade execution.**
>
> 面向个人投资者的**投资研究与反情绪化交易决策支持系统**：用确定性规则锁住冷静期的交易计划，用带证据、带失效条件、懂诚实弃权（`ABSTAIN`）的定量与大模型研究辅助复盘，**绝不自动下单**。

[![Release APK](https://img.shields.io/github/v/release/Yang-E98/Calm-Down-Your-Trading?label=Android%20APK)](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

---

## 📱 下载 Android APK / Download APK

最新预编译 Android 安装包（Kotlin + Jetpack Compose，Android 14+ / `minSdk 34`）发布在 **[GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest)**：

- 文件名：`calm-down-your-trading-v0.5.0-debug.apk`
- 支持中英双语切换、深色模式（Material You）、五栏导航：**信号（Signals） / 依据（Rationale） / 持仓（Positions） / 计划（Plans） / 枢纽（Hub）**

---

## 核心原则 / Core Principles

1. **确定性触发，拒绝盘中情绪**：到价/止损提醒只由你提前写死的确定性规则触发，与盘中恐慌或他人观点隔离。
2. **只研判、不下单**：系统与大语言模型只负责采集、计算、研判与复盘，**永远不生成或提交任何交易指令**；所有交易由你在券商客户端手动确认。
3. **触发通知原样带回你的理由**：规则触发时把当初冷静写下的备注推送给你，让冷静时的自己说服恐慌时的自己。
4. **每条结论附带证据、期限与失效条件**：缺乏核心现金流/时点财报数据、不支持行情的市场或盘后突发冲击未走完完整常规交易日（RTH）时，系统强制输出 `ABSTAIN` 或拦截乐观评级，严禁拍脑袋预测。

---

## 系统架构 / Architecture

```text
┌─ Self-hosted Linux / macOS / Windows Host (recommended: Ubuntu 24.04 VPS) ──┐
│  moomoo OpenD (official local gateway, loopback 127.0.0.1:11111, read-only) │
│    ↑ 44-byte custom frame + protobuf over TCP (self-built Go protocol)      │
│  Go Backend (backend/cmd/server, single static binary)                      │
│    ├─ internal/opend      Self-built OpenD TCP/protobuf client + reconnect  │
│    ├─ internal/provider   Broker-neutral account / quote / research types   │
│    ├─ internal/portfolio  Live positions + SQLite offline snapshot fallback │
│    ├─ internal/rules      Deterministic price-trigger rule engine (CAS)     │
│    ├─ internal/trigger    Quote push → rule evaluation → outbox delivery    │
│    ├─ internal/market     SEC EDGAR XBRL, quant factors, RTH capital flow   │
│    ├─ internal/research   Holdings valuation, weights & context builder     │
│    ├─ internal/analysis   Lease-fenced AI jobs, settlement & Brier scoring  │
│    ├─ internal/notify     ntfy push notifications                           │
│    ├─ internal/money      Fixed-point money & strict decimal-string JSON    │
│    ├─ internal/server     REST API + embedded bilingual Web console         │
│    └─ internal/store      SQLite authority (pure Go, modernc.org/sqlite)    │
│  Restricted AI Executor (backend/cmd/smexecutor, optional)                  │
│    └─ Separate executor token + read-only sandbox + nftables egress policy  │
└────────────── Private WireGuard Mesh (Tailscale; never public) ─────────────┘
                              ↕
       Android App (Kotlin + Jetpack Compose, bilingual EN/ZH)
```

---

## 主要功能 / Key Features

- **确定性价格计划与提醒**：支持目标价/止损价规则、必填理由、到期自动清理、SQLite CAS 防重触发与 `ntfy` 推送队列。
- **自选股全池信号与五维理由（M5）**：
  - 美股全池定量信号（动量/趋势/波动率、SEC EDGAR 时点 XBRL 与扣 SBC 经济自由现金流、OpenD 完成盘分档资金流 / 量价代理）；
  - 独立安全门（`safety_status`）与盘后重大价格/公告冲击护栏（未走完冲击后首个完整 RTH 收盘前强制拦截看多评级）；
  - OpenD 不支持行情的市场（如新加坡正股）诚实输出 `ABSTAIN`。
- **概率预测审计闭环（Proper Scoring）**：对 `5D / 21D / 63D` 跑赢基准概率做不可变登记、含除权除息与半日市收盘的确定性结算，以及 Murphy 精确分解（`Brier = Reliability - Resolution + Uncertainty`）与有效样本量 `N_eff` 计分板。
- **单二进制后端 + 内嵌双语 Web 控制台**：纯 Go 无 CGO（`modernc.org/sqlite`），开箱即用。
- **原生 Android 客户端**：Kotlin + Jetpack Compose，支持自选信号、五段式研判依据、持仓快照、计划规则一键预填（白名单安全语法）与后端连接状态枢纽。

---

## 仓库结构 / Repository Layout

```text
backend/                 Go 后端与受限 AI 执行器
  cmd/server/            主服务入口（REST API + 内嵌 Web 控制台 + OpenD 守护）
  cmd/smexecutor/        独立只读 AI 分析执行器（租约领取 + Schema 校验）
  cmd/opendcheck/        只读 OpenD 连通性检查工具
  cmd/researchprobe/     研究上下文探测工具
  internal/              协议层、规则引擎、行情/XBRL/资金流、概率结算、SQLite 存储
  config.example.yaml    配置模板（复制为 config.yaml 使用）
android/                 Android App（Kotlin + Jetpack Compose，中英双语）
llm/                     大模型分析提示词模板（v1/v2/v3）与策略经验库骨架
deploy/vps-executor/     Ubuntu 24.04 VPS 部署模板（systemd、nftables 出站白名单、一致备份）
.github/workflows/       Go 竞态测试 + Web/Android 跨端契约测试 CI
```

---

## 快速开始 / Quick Start

### 1. 运行 Go 后端（推荐 Go 1.27.3，最低 1.25.0）

```bash
cd backend
cp config.example.yaml config.yaml
# 建议生成强随机 token 填入 config.yaml 的 http.auth_token：
openssl rand -hex 24

# 构建与测试
go build ./... && go vet ./...
go test -race ./...

# 启动服务（未连接 OpenD 时也可运行，OpenD 启动后自动恢复）
go run ./cmd/server
```

启动后浏览器访问 `http://127.0.0.1:8080/` 即可打开内嵌中英双语 Web 控制台。

### 2. 安装或自行构建 Android App

- **直接安装**：前往 [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) 下载 APK 安装；在 App 设置页填写后端地址（如 Tailscale 内网 `http://<tailscale-ip>:8080`）和 `http.auth_token`。
- **从源码构建**：需要 JDK 17 与 Android SDK（API 35），详细步骤见 [`android/README.md`](android/README.md)：

```bash
cd android
./gradlew assembleDebug
# 输出：android/app/build/outputs/apk/debug/app-debug.apk
```

### 3. 可选：部署定时 AI 研究执行器（VPS）

参考 [`deploy/vps-executor/README.md`](deploy/vps-executor/README.md) 与 [`llm/README.md`](llm/README.md)，通过独立 `analysis.executor_token`、只读沙箱和 `nftables` 出站白名单运行受限分析执行器。

---

## 安全红线 / Security Design

- **绝不暴露公网**：后端监听地址采用 fail-closed 白名单，仅允许 loopback（`127.0.0.1` / `::1`）或 Tailscale 网段（`100.64.0.0/10`），且监听非回环地址时强制要求非空 `http.auth_token`。
- **权限最小化隔离**：管理 Token（`http.auth_token`）与 AI 执行器 Token（`analysis.executor_token`）严格隔离；执行器只能调用 `/api/v1/analysis/executor/*` 租约路由，无法读取持仓、规则或创建任务。
- **只读券商接入**：仅查询行情、资金流与持仓快照，不调用 `unlock_trade` 或 `place_order`。
- **零敏感信息入库**：`backend/config.yaml`、`backend/data/` 与 `android/local.properties` 均已加入 `.gitignore`。

---

## 免责声明 / Disclaimer

本项目仅供个人投资研究、数据整理与情绪纪律辅助使用，**不构成任何投资建议或收益承诺**。市场有风险，实盘交易请自行独立判断并承担全部风险。
