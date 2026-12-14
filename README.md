# Calm Down Your Trading

**English** | [简体中文](README.zh-CN.md)

[![Release APK](https://img.shields.io/github/v/release/Yang-E98/Calm-Down-Your-Trading?label=Android%20APK)](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

A personal **investment research & anti-emotional trading decision-support system**.
Lock your trading plan in while you are calm, let deterministic price rules remind you with the exact reason you originally wrote, and let evidence-backed AI research cross-check your holdings and watchlist — **strictly read-only, never places orders**.

> **Platform Support — Android Only (No iOS Yet)**
> The native mobile app currently supports **Android only** (Android 14+ / `minSdk 34`, prebuilt APK available in [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest)).
> **There is no iOS app yet.** If you use an iPhone, iPad, or desktop browser, you can open the **built-in bilingual Web Console** (`http://<tailscale-ip>:8080/`) over Tailscale and receive price-trigger push alerts via the iOS `ntfy` app.

---

## Core Principles

1. **Deterministic triggers, zero intraday mood** — Target-price and stop-loss alerts fire strictly from rules you set in advance.
2. **Research only, never auto-trade** — Neither the backend nor the LLM ever generates or submits broker orders; you always trade manually in your broker app.
3. **Every alert carries your original reason** — When a rule fires, the notification replays the note your calm past self wrote.
4. **Evidence, horizon, invalidation, and honest `ABSTAIN`** — Missing core cash-flow filings, unsupported markets, or unconfirmed post-close shocks force an explicit `ABSTAIN` or safety clamp instead of guesswork.

---

## What You Need to Prepare

### Required (Core Setup)

| Item | Requirement | Notes |
| :--- | :--- | :--- |
| **Broker Account & Gateway** | **moomoo (Futu)** account + official **moomoo OpenD** local gateway | Runs locally on `127.0.0.1:11111` (read-only; paper/simulated account supported first). US equity quotes & RTH capital flow require OpenD US quote permissions; unsupported markets (e.g., SG equities) automatically degrade to `ABSTAIN`. |
| **Host Machine** | Linux / macOS / Windows (recommended: **Ubuntu 24.04 x86_64 VPS**) | Keeps OpenD + Go backend running 24/7 for real-time quote triggers and scheduled runs. **Only one backend instance** should connect to your moomoo account at any time. |
| **Private Network** | Free **[Tailscale](https://tailscale.com/)** account | Installed on the host and your phone/browser. Gives you private WireGuard access (`100.x.y.z:8080`) with **no public domain or exposed internet port**. |
| **Go Toolchain** | **Go 1.25+** (recommended **Go 1.27.3**) | Required to build/run the Go backend from source. Uses pure-Go SQLite (`modernc.org/sqlite`) — no CGO or external database needed. |
| **Client Device** | **Android 14+ phone** (`minSdk 34`) or any modern browser | Download the ready-to-install APK from [Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest), or use the built-in Web Console on iOS/desktop. |

### Optional (Recommended Add-ons)

- **Push Notifications (`ntfy`)**: Install the free [ntfy](https://ntfy.sh/) app (Android / iOS) and set a long random `notify.ntfy_topic` in `backend/config.yaml` to receive real-time trigger and report alerts.
- **Automated AI Research (`sm-executor`)**: An LLM CLI/API (e.g., read-only Codex CLI on a Linux VPS) configured with a separate `analysis.executor_token`. SEC EDGAR XBRL & public market feeds work out of the box; a free **FRED API key** can be added for macro yield data.
- **Building Android from Source**: Only needed if you want to modify the Android app — requires **JDK 17** and **Android SDK (API 35)** (see [`android/README.md`](android/README.md)).

---

## Architecture Overview

The system is intentionally simple: **one single-binary Go server + one SQLite file**, keeping broker access local and isolating optional AI execution behind strict read-only boundaries.

```text
┌─────────────────── Self-Hosted Machine (e.g., Ubuntu VPS) ───────────────────┐
│                                                                              │
│  [1] moomoo OpenD (local gateway on 127.0.0.1:11111, read-only)              │
│         ▲  TCP protobuf (self-built Go protocol layer)                       │
│         ▼                                                                    │
│  [2] Go Backend (backend/cmd/server, single binary + SQLite)                 │
│       • Portfolio & Snapshot Fallback   • Deterministic Price Rule Engine    │
│       • Watchlist Quant / XBRL / Flow   • Forecast Settlement & Brier Audit  │
│       • REST API + Embedded Bilingual Web Console (EN / 中文）                │
│         ▲                                          │                         │
│         │ Lease-fenced API (separate token)        │ Push alerts             │
│         ▼                                          ▼                         │
│  [3] Restricted AI Executor (optional)      ntfy Push Service                │
│       (read-only sandbox + nftables)                                         │
└─────────────────────────── Tailscale WireGuard Mesh ─────────────────────────┘
                                      ▲
                                      ▼
          [4] Clients: Android App (Kotlin/Compose)  |  Web Console (Browser)
```

1. **Broker Gateway (`moomoo OpenD`)**: Official local gateway bound strictly to loopback (`127.0.0.1:11111`). The backend speaks OpenD's 44-byte frame + protobuf protocol directly with zero third-party broker SDKs.
2. **Go Backend + SQLite (`backend/cmd/server`)**: Single static binary acting as the sole authority for price-alert rules, position snapshots, SEC EDGAR XBRL & RTH capital-flow signals, post-close shock safety gates, and probabilistic forecast Brier scoring. Also embeds the bilingual Web Console via `go:embed`.
3. **Optional Sandboxed AI Executor (`backend/cmd/smexecutor`)**: Claims queued research jobs with an isolated `executor_token`, runs prompt templates (`llm/prompts/`) inside a read-only sandbox with `nftables` egress rules, and returns schema-validated JSON reports. It cannot read positions, rules, or place orders.
4. **Clients over Tailscale**:
   - **Android App (`android/`)**: Native Kotlin + Jetpack Compose client with 5 tabs (**Signals / Rationale / Positions / Plans / Hub**), EN/ZH switching, and Material You dark mode.
   - **Web Console**: Served directly at `http://<tailscale-ip>:8080/` — works on desktop and iOS browsers.

---

## Quick Start

### 1. Start the Backend

```bash
cd backend
cp config.example.yaml config.yaml
# Generate a strong token and paste it into http.auth_token in config.yaml:
openssl rand -hex 24

# Build, test, and run (starts even before OpenD is online and reconnects automatically)
go build ./... && go vet ./...
go test -race ./...
go run ./cmd/server
```

Open `http://127.0.0.1:8080/` in your browser to verify the embedded Web Console.

### 2. Connect the Android App

1. Download `calm-down-your-trading-v0.5.0-debug.apk` from [GitHub Releases](https://github.com/Yang-E98/Calm-Down-Your-Trading/releases/latest) and install it on your Android 14+ phone.
2. Join both your backend host and phone to the same Tailscale network, and set `http.listen` in `config.yaml` to `<your-tailscale-ip>:8080`.
3. Open the app → **Hub / Settings** → enter your Tailscale backend URL and `http.auth_token`.

### 3. Optional: VPS Scheduled AI Executor

See [`deploy/vps-executor/README.md`](deploy/vps-executor/README.md) and [`llm/README.md`](llm/README.md) for systemd timers, read-only Codex CLI profile, JSON schemas, and `nftables` egress templates.

---

## Repository Layout

```text
backend/                 Go backend, OpenD protocol, quant/XBRL/flow engine, embedded Web UI
android/                 Native Android app (Kotlin + Jetpack Compose, bilingual EN/ZH)
llm/                     LLM research prompt templates (v1/v2/v3) & lessons skeleton
deploy/vps-executor/     Ubuntu 24.04 VPS deployment templates (systemd, nftables, SQLite backup)
.github/workflows/       CI: Go race tests + Web & Android cross-client contract tests
```

---

## Security Red Lines

- **Never exposed to the public internet**: The backend refuses to bind to any address outside loopback (`127.0.0.1` / `::1`) or Tailscale CGNAT (`100.64.0.0/10`), and requires a non-empty Bearer token for non-loopback binds.
- **Strict token separation**: Admin routes reject the executor token; executor routes accept only `analysis.executor_token`.
- **Read-only broker integration**: Never calls `unlock_trade` or `place_order`.
- **Secrets stay local**: `backend/config.yaml`, `backend/data/`, and `android/local.properties` are gitignored.

---

## License & Disclaimer

Released under the [MIT License](LICENSE).
This project is for personal research, data organization, and emotional discipline only. **It does not constitute financial advice or guarantee profits.** Trade at your own risk.
