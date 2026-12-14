# LLM 研究与分析工作流

外接大语言模型（受限 Codex CLI 执行器 / 兼容 JSON Schema 的 LLM API / 本地模型）为本系统提供可审计、带失效条件的研究分析。本目录保存只读提示词模板与经验库骨架。

## 目录结构

```text
llm/
├── README.md                        工作流说明
├── prompts/                         提示词模板
│   ├── daily-baseline-v5.md         M5 每日盘前全池信号与五维依据模板（v3 契约）
│   ├── daily-baseline-v4.md         M4B 概率预测与历史记忆模板（v2 契约）
│   ├── daily-baseline.md            基础每日盘前基线模板（v1 契约）
│   ├── closing-eval.md              收盘后预测校准与误差归因模板（v2 契约）
│   ├── daily-report.md              单只美股个股日报模板（v1 契约）
│   ├── portfolio-review.md          持仓复盘模板（需显式开启数据范围）
│   ├── market-scan.md               市场扫描模板（预留）
│   └── strategy-review.md           策略复盘模板（预留，带过拟合保护）
└── knowledge/
    └── lessons.md                   验证过的策略教训沉淀骨架
```

## 受限执行器工作流

1. **任务生成**：管理员或定时脚本调用 `POST /api/v1/analysis/request`，后端在 SQLite 中写入 `queued` 任务行，并把最小白名单载荷落盘到私有目录。
2. **租约领取**：独立执行器使用 `analysis.executor_token` 调用 `POST /api/v1/analysis/executor/claim`，获得带期限与版本号的租约和任务载荷。
3. **严格回传**：执行器按对应提示词与 JSON Schema（见 `deploy/vps-executor/*.schema.json`）生成结构化 JSON，通过 `POST /api/v1/analysis/executor/complete`（或受检 inbox 文件）回传；后端在事务内校验租约、未知字段、证据来源、失效条件与 256 KiB 大小上限，并对核心安全门执行确定性护栏检查。
4. **消费与审计**：通过 Web 控制台、Android App 与可选 `ntfy` 通知查阅报告，到期后由后端确定性结算真实收益并更新 Brier 计分板。

## 三条铁律（内嵌于所有提示词）

1. **只分析，不下单**——所有交易永远由用户在券商客户端手动确认。
2. **每条结论必须附带可验证的证据**（数据来源 + 数值），缺少核心数据时诚实输出 `ABSTAIN` / `insufficient_data`。
3. **必须写明期限与失效条件**——明确指出什么价格、时间或事件会让当前判断作废。
