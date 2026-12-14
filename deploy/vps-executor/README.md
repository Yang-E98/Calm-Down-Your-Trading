# VPS Linux Executor Deployment Layout

Reference map for rebuilding or auditing the `sm-executor` host layout on Ubuntu 24.04 (`x86_64`). Contains template variable names only — never store real tokens, IPs, or auth caches in this repository.

## File placement and ownership

| Repo asset | VPS target path | Owner & mode | Notes |
|---|---|---|---|
| `cmd/smexecutor` binary | `/usr/local/libexec/stock-manager/sm-executor` | `root:root 0755` | Built with Go 1.27.3 |
| `llm/prompts/daily-report.md` | `/usr/local/share/stock-manager-prompts/daily-report.md` | `root:root 0644` | Read-only prompt template (`daily_report`, v1) |
| `llm/prompts/daily-baseline.md` | `/usr/local/share/stock-manager-prompts/daily-baseline.md` | `root:root 0644` | Read-only prompt template (`daily_baseline`, v1 / M4A) |
| `llm/prompts/daily-baseline-v4.md` | `/usr/local/share/stock-manager-prompts/daily-baseline-v4.md` | `root:root 0644` | Read-only prompt template (`daily_baseline`, v2 / M4B; required before advertising v2) |
| `llm/prompts/daily-baseline-v5.md` | `/usr/local/share/stock-manager-prompts/daily-baseline-v5.md` | `root:root 0644` | Read-only prompt template (`daily_baseline`, v3 / M5; required before advertising `max_schema_version=3`) |
| `llm/prompts/closing-eval.md` | `/usr/local/share/stock-manager-prompts/closing-eval.md` | `root:root 0644` | Read-only prompt template (`closing_eval`, v2 / M4B; required before advertising `closing_eval`) |
| `sm-trigger-baseline.sh` | `/opt/stock-manager/scripts/sm-trigger-baseline.sh` | `ubuntu:ubuntu 0750` | Pre-market `daily_baseline` trigger (reads admin token; never accessible to `sm-executor`) |
| `backup-db.sh` | `/opt/stock-manager/scripts/backup-db.sh` | `ubuntu:ubuntu 0750` | Quiesced single-writer consistent SQLite backup (`VACUUM INTO` + `integrity_check` + schema check) |
| `stock-manager-backup.service` / `.timer` | `/etc/systemd/system/stock-manager-backup.{service,timer}` | `root:root 0644` | `*-*-* 06:15:00` SGT (outside US regular trading hours) |
| `stock-manager-baseline.service` / `.timer` | `/etc/systemd/system/stock-manager-baseline.{service,timer}` | `root:root 0644` | `Mon..Fri 20:30:00 SGT`, `Persistent=false` |
| `daily-report.schema.json` | `/etc/stock-manager-executor/daily-report.schema.json` | `root:sm-executor 0640` | v1 JSON Schema passed via `--output-schema` |
| `report-v2.schema.json` | `/etc/stock-manager-executor/report-v2.schema.json` | `root:sm-executor 0640` | v2 JSON Schema passed via `--output-schema` (required before `sm-executor` advertises `max_schema_version=2`) |
| `report-v3.schema.json` | `/etc/stock-manager-executor/report-v3.schema.json` | `root:sm-executor 0640` | v3 JSON Schema passed via `--output-schema` (required alongside `daily-baseline-v5.md` before `sm-executor` advertises `max_schema_version=3`) |
| `config.toml` | `/etc/stock-manager-executor/config.toml` | `root:sm-executor 0640` | Read-only Codex CLI safety profile |
| *(symlink)* | `/home/sm-executor/.codex/config.toml` → `/etc/stock-manager-executor/config.toml` | `root:root` symlink | Connects `$CODEX_HOME` to the root-owned safety profile |
| *(rendered)* | `/etc/stock-manager-executor/resolv.conf` | `root:root 0644` | Single `nameserver <UPSTREAM_DNS_IP>` line; bind-mounted over `/etc/resolv.conf` |
| `sm-egress.nft.tmpl` | `/etc/stock-manager/sm-egress.nft` | `root:root 0644` | Rendered with `<TAILSCALE_IP>` and `<UPSTREAM_DNS_IP>` |
| `sm-fw-load.sh` | `/usr/local/sbin/sm-fw-load.sh` | `root:root 0750` | Validates (`nft -c -f`) and atomically replaces `table inet sm_egress` only |
| `stock-manager-egress-fw.service` | `/etc/systemd/system/stock-manager-egress-fw.service` | `root:root 0644` | Enabled; `RemainAfterExit=yes` |
| `stock-manager-executor.service` | `/etc/systemd/system/stock-manager-executor.service` | `root:root 0644` | `Type=oneshot`, `RemainAfterExit=no`, `KillMode=control-group`, `BindsTo=stock-manager-egress-fw.service` |
| `stock-manager-executor.timer` | `/etc/systemd/system/stock-manager-executor.timer` | `root:root 0644` | Disabled until implementation review and explicit user enablement |

## `/etc/stock-manager-executor/executor.env` template (`root:sm-executor 0640`)

```dotenv
SM_BACKEND_URL=http://<TAILSCALE_IP>:8080
SM_EXECUTOR_TOKEN=<distinct-48-hex-token>
SM_PROMPT_FILE=/usr/local/share/stock-manager-prompts/daily-report.md
SM_SCHEMA_FILE=/etc/stock-manager-executor/daily-report.schema.json
SM_CODEX_BIN=/usr/local/bin/codex
SM_CODEX_SHA256=<64-hex-sha256-of-pinned-codex-binary>
SM_CODEX_HOME=/home/sm-executor/.codex
```

`SM_CODEX_SHA256` is mandatory (64 hex chars); missing or malformed values fail closed before claiming any task.
