// smexecutor 是 M1 Linux 隔离执行器适配器（BRIEF-20261207 v2）：
// 以无特权用户 sm-executor 运行于 systemd Type=oneshot + KillMode=control-group，
// 每次启动最多领取并执行 1 条分析任务，绝不把 executor_token 或 lease_token
// 暴露给模型子进程。
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
)

const (
	leaseReserveBuffer      = 20 * time.Second  // 留给校验与 /complete 回传的硬缓冲
	minRunBudget            = 15 * time.Second  // 剩余不足 15s 不启动 CLI
	maxDailyReportRunBudget = 95 * time.Second  // daily_report (2m 租约) 保持原 M1 95s 上限
	maxBaselineRunBudget    = 280 * time.Second // daily_baseline (5m 租约) 单次 CLI 上限
	httpClientTimeout       = 15 * time.Second
)

type Config struct {
	BackendURL    string
	ExecutorToken string
	PromptDir     string
	PromptFile    string // 可选覆盖（仅向后兼容单测/单模板场景）
	SchemaFile    string // v1 JSON Schema（daily-report.schema.json）
	SchemaV2File  string // v2 JSON Schema（report-v2.schema.json；为空时按 SchemaFile 同目录回退）
	SchemaV3File  string // v3 JSON Schema（report-v3.schema.json；为空时按 SchemaFile 同目录回退）
	CodexBin      string
	CodexSHA256   string
	CodexHome     string
	CodexModel    string
	Now           func() time.Time
	HTTPClient    *http.Client
}

type claimResp struct {
	Task struct {
		ID            string `json:"id"`
		Kind          string `json:"kind"`
		Code          string `json:"code"`
		SchemaVersion int    `json:"schema_version"`
		Attempt       int    `json:"attempt"`
	} `json:"task"`
	LeaseToken string          `json:"lease_token"`
	LeaseUntil time.Time       `json:"lease_until"`
	Version    int             `json:"version"`
	Payload    json.RawMessage `json:"payload"`
}

func loadConfigFromEnv() Config {
	return Config{
		BackendURL:    strings.TrimRight(os.Getenv("SM_BACKEND_URL"), "/"),
		ExecutorToken: os.Getenv("SM_EXECUTOR_TOKEN"),
		PromptDir:     envOr("SM_PROMPT_DIR", "/usr/local/share/stock-manager-prompts"),
		PromptFile:    strings.TrimSpace(os.Getenv("SM_PROMPT_FILE")),
		SchemaFile:    envOr("SM_SCHEMA_FILE", "/etc/stock-manager-executor/daily-report.schema.json"),
		SchemaV2File:  strings.TrimSpace(os.Getenv("SM_SCHEMA_V2_FILE")),
		SchemaV3File:  strings.TrimSpace(os.Getenv("SM_SCHEMA_V3_FILE")),
		CodexBin:      envOr("SM_CODEX_BIN", "/usr/local/bin/codex"),
		CodexSHA256:   strings.TrimSpace(os.Getenv("SM_CODEX_SHA256")),
		CodexHome:     envOr("SM_CODEX_HOME", "/home/sm-executor/.codex"),
		CodexModel:    strings.TrimSpace(os.Getenv("SM_CODEX_MODEL")),
	}
}

func envOr(k, def string) string {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		return v
	}
	return def
}

func (c Config) validate() error {
	if c.BackendURL == "" {
		return errors.New("SM_BACKEND_URL 为必填")
	}
	if c.ExecutorToken == "" {
		return errors.New("SM_EXECUTOR_TOKEN 为必填")
	}
	if c.PromptDir == "" && c.PromptFile == "" {
		return errors.New("SM_PROMPT_DIR 或 SM_PROMPT_FILE 至少配置其一")
	}
	if c.SchemaFile == "" {
		return errors.New("SM_SCHEMA_FILE 为必填")
	}
	if err := validateSHA256Hex(c.CodexSHA256); err != nil {
		return fmt.Errorf("SM_CODEX_SHA256 非法（必须固定 64 位十六进制摘要，fail-closed）: %w", err)
	}
	return nil
}

func validateSHA256Hex(wantHex string) error {
	wantHex = strings.TrimSpace(wantHex)
	if len(wantHex) != 64 {
		return fmt.Errorf("expected 64 hex chars, got %d", len(wantHex))
	}
	if _, err := hex.DecodeString(wantHex); err != nil {
		return err
	}
	return nil
}

func verifyBinarySHA256(path, wantHex string) error {
	if err := validateSHA256Hex(wantHex); err != nil {
		return fmt.Errorf("invalid expected SHA256 (fail-closed): %w", err)
	}
	if strings.TrimSpace(path) == "" {
		return errors.New("binary path is empty")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open binary %s: %w", path, err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("hash binary %s: %w", path, err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if !strings.EqualFold(got, strings.TrimSpace(wantHex)) {
		return fmt.Errorf("binary SHA256 mismatch for %s: got %s want %s", path, got, wantHex)
	}
	return nil
}

// runOnce 执行一轮：领取 → 校验租约预算 → 调 Runner → 校验报告 → /complete 或 /fail。
func runOnce(ctx context.Context, log *slog.Logger, cfg Config, runner Runner) error {
	if err := cfg.validate(); err != nil {
		return err
	}
	if err := verifyBinarySHA256(cfg.CodexBin, cfg.CodexSHA256); err != nil {
		return err
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	client := cfg.HTTPClient
	if client == nil {
		client = &http.Client{Timeout: httpClientTimeout}
	}

	claimed, err := doClaim(ctx, client, cfg)
	if err != nil {
		return fmt.Errorf("claim failed: %w", err)
	}
	if claimed == nil {
		log.Info("smexecutor: no claimable task (204)")
		return nil
	}
	schemaVer := claimed.Task.SchemaVersion
	if schemaVer == 0 {
		schemaVer = analysis.SchemaVersion
	}
	log.Info("smexecutor: task claimed", "task_id", claimed.Task.ID, "kind", claimed.Task.Kind, "schema_version", schemaVer, "code", claimed.Task.Code)

	reportFail := func(kind, msg string) error {
		log.Warn("smexecutor: reporting task failure", "task_id", claimed.Task.ID, "error_kind", kind, "msg", msg)
		fctx, cancel := context.WithTimeout(context.Background(), httpClientTimeout)
		defer cancel()
		return doFail(fctx, client, cfg, analysis.FailRequest{
			TaskID:     claimed.Task.ID,
			LeaseToken: claimed.LeaseToken,
			Version:    claimed.Version,
			Error:      msg,
			ErrorKind:  kind,
		})
	}

	promptPath, schemaPath, maxRun, err := resolveTaskExecutionAssets(cfg, claimed.Task.Kind, schemaVer)
	if err != nil {
		return reportFail(analysis.ErrorKindInvalidOutput, err.Error())
	}
	promptTmpl, err := os.ReadFile(promptPath)
	if err != nil {
		return reportFail(analysis.ErrorKindTransient, "read prompt file: "+err.Error())
	}

	budget := computeBudget(claimed.LeaseUntil, nowFn(), maxRun)
	if budget < minRunBudget {
		return reportFail(analysis.ErrorKindTimeout, fmt.Sprintf("insufficient lease budget: %s", budget.Round(time.Second)))
	}

	workDir, err := os.MkdirTemp("", "sm-task-*")
	if err != nil {
		return reportFail(analysis.ErrorKindTransient, "create temp workdir: "+err.Error())
	}
	defer os.RemoveAll(workDir)

	prompt := buildPrompt(string(promptTmpl), claimed.Payload)
	runCtx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	// M4A/M4B 重试自动降档（BRIEF-20261208-research-intelligence-m4 v3 §2-C）：
	// daily_baseline 与 closing_eval 首次领取（attempt == 1）沿用 config.toml 默认 high；
	// 重试领取（attempt >= 2）显式降档为 medium，防止在 280s 单次 CLI 上限内二次超时耗尽重试次数。
	var reasoningEffort string
	if (claimed.Task.Kind == analysis.KindDailyBaseline || claimed.Task.Kind == analysis.KindClosingEval) && claimed.Task.Attempt >= 2 {
		reasoningEffort = "medium"
	}

	rawReport, stderrText, runErr := runner.Run(runCtx, RunInput{
		Prompt:          prompt,
		SchemaFile:      schemaPath,
		WorkDir:         workDir,
		MaxBytes:        analysis.MaxResultBytes,
		ReasoningEffort: reasoningEffort,
	})
	if runErr != nil {
		kind := classifyCLIError(runErr, stderrText)
		msg := strings.TrimSpace(runErr.Error())
		if s := firstLine(stderrText); s != "" {
			msg = msg + ": " + s
		}
		return reportFail(kind, msg)
	}

	completeReq := analysis.CompleteRequest{
		TaskID:        claimed.Task.ID,
		LeaseToken:    claimed.LeaseToken,
		Version:       claimed.Version,
		SchemaVersion: schemaVer,
	}
	switch schemaVer {
	case analysis.SchemaVersionV3:
		repV3, err := parseStrictReportV3(rawReport)
		if err != nil {
			return reportFail(analysis.ErrorKindInvalidOutput, "invalid v3 model report: "+err.Error())
		}
		completeReq.ReportV3 = &repV3
		completeReq.Report = repV3.ToV1()
	case analysis.SchemaVersionV2:
		repV2, err := parseStrictReportV2(rawReport)
		if err != nil {
			return reportFail(analysis.ErrorKindInvalidOutput, "invalid v2 model report: "+err.Error())
		}
		completeReq.ReportV2 = &repV2
		completeReq.Report = repV2.ToV1()
	default:
		rep, err := parseStrictReport(rawReport)
		if err != nil {
			return reportFail(analysis.ErrorKindInvalidOutput, "invalid model report: "+err.Error())
		}
		completeReq.Report = rep
	}

	cctx, ccancel := context.WithTimeout(context.Background(), httpClientTimeout)
	defer ccancel()
	if err := doComplete(cctx, client, cfg, completeReq); err != nil {
		return fmt.Errorf("complete failed for task %s: %w", claimed.Task.ID, err)
	}
	log.Info("smexecutor: task completed", "task_id", claimed.Task.ID, "schema_version", schemaVer, "stance", completeReq.Report.Stance, "insufficient_data", completeReq.Report.InsufficientData)
	return nil
}

// verifyReadableRegularAsset 真正打开文件并验证其为非空普通文件且当前进程用户具备实际读权限（修复 F5）：
// 仅调 os.Stat 无法发现 chmod 0000 或属主不可读问题，也会放过空文件或非常规文件。
func verifyReadableRegularAsset(path string) error {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return errors.New("asset path is empty")
	}
	f, err := os.Open(trimmed)
	if err != nil {
		return fmt.Errorf("open asset %q: %w", trimmed, err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return fmt.Errorf("stat asset %q: %w", trimmed, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("asset %q is not a regular file", trimmed)
	}
	var oneByte [1]byte
	n, rerr := f.Read(oneByte[:])
	if n == 0 {
		if rerr != nil && !errors.Is(rerr, io.EOF) {
			return fmt.Errorf("read asset %q: %w", trimmed, rerr)
		}
		return fmt.Errorf("asset %q is empty", trimmed)
	}
	return nil
}

// resolveTaskExecutionAssets 统一能力发现（/claim 前）与任务实际执行阶段的模板及 Schema 路径解析与可读性校验（F5）：
// 确保声明支持某 (kind, schemaVer) 时所核验的文件与实际领取后读取的文件 100% 同一路径、同一优先级。
func resolveTaskExecutionAssets(cfg Config, kind string, schemaVer int) (promptPath string, schemaPath string, maxRun time.Duration, err error) {
	promptPath, maxRun, err = resolveKindPromptAndCap(cfg, kind, schemaVer)
	if err != nil {
		return "", "", 0, err
	}
	schemaPath, err = resolveSchemaFile(cfg, schemaVer)
	if err != nil {
		return "", "", 0, err
	}
	return promptPath, schemaPath, maxRun, nil
}

// discoverExecutorCapabilities 在发起 /claim 之前，完全复用执行阶段共享解析器核验本机可读资产（修复 F5）：
//   - 若显式配置的覆盖路径（PromptFile / SchemaV2File）失效，直接报错拒绝，绝不用默认文件顶替；
//   - 鉴于后端 ClaimAnalysisJobWithCaps 的 max_schema_version 为版本上界（schema_version <= max），
//     声明支持 v2 daily_baseline 前必须同时具备可用的 v1 与 v2 两套 baseline 模板与 Schema，避免误领旧版 v1 任务后因缺旧模板失败；
//   - 若无任何完整可执行的任务能力，在 /claim 前返回错误退出，不消耗每日领取配额。
func discoverExecutorCapabilities(cfg Config) (analysis.ClaimRequest, error) {
	if strings.TrimSpace(cfg.PromptFile) != "" {
		if err := verifyReadableRegularAsset(cfg.PromptFile); err != nil {
			return analysis.ClaimRequest{}, fmt.Errorf("explicit prompt_file override unusable: %w", err)
		}
	}
	if strings.TrimSpace(cfg.SchemaV2File) != "" {
		if err := verifyReadableRegularAsset(cfg.SchemaV2File); err != nil {
			return analysis.ClaimRequest{}, fmt.Errorf("explicit schema_v2_file override unusable: %w", err)
		}
	}
	if strings.TrimSpace(cfg.SchemaV3File) != "" {
		if err := verifyReadableRegularAsset(cfg.SchemaV3File); err != nil {
			return analysis.ClaimRequest{}, fmt.Errorf("explicit schema_v3_file override unusable: %w", err)
		}
	}

	canRun := func(kind string, schemaVer int) bool {
		_, _, _, err := resolveTaskExecutionAssets(cfg, kind, schemaVer)
		return err == nil
	}

	okReportV1 := canRun(analysis.KindDailyReport, analysis.SchemaVersion)
	okBaselineV1 := canRun(analysis.KindDailyBaseline, analysis.SchemaVersion)
	okBaselineV2 := canRun(analysis.KindDailyBaseline, analysis.SchemaVersionV2)
	okBaselineV3 := canRun(analysis.KindDailyBaseline, analysis.SchemaVersionV3)
	okClosingEvalV2 := canRun(analysis.KindClosingEval, analysis.SchemaVersionV2)

	// 在版本上界协议下，宣称 v3 必须同时具备可读非空的 v1/v2/v3 baseline 模板与 Schema，避免误领旧版本任务后缺资产失败；
	// 若未放置 v3 资产则自动降级宣称 v2 或 v1，完全向后兼容 M4B/M1 部署目录。
	canBaselineAtV2 := okBaselineV1 && okBaselineV2
	canBaselineAtV3 := canBaselineAtV2 && okBaselineV3
	if canBaselineAtV3 {
		kinds := []string{}
		if okReportV1 {
			kinds = append(kinds, analysis.KindDailyReport)
		}
		kinds = append(kinds, analysis.KindDailyBaseline)
		if okClosingEvalV2 {
			kinds = append(kinds, analysis.KindClosingEval)
		}
		return analysis.ClaimRequest{
			MaxSchemaVersion: analysis.SchemaVersionV3,
			SupportedKinds:   kinds,
		}, nil
	}
	if canBaselineAtV2 || okClosingEvalV2 {
		var kinds []string
		if okReportV1 {
			kinds = append(kinds, analysis.KindDailyReport)
		}
		if canBaselineAtV2 {
			kinds = append(kinds, analysis.KindDailyBaseline)
		}
		if okClosingEvalV2 {
			kinds = append(kinds, analysis.KindClosingEval)
		}
		return analysis.ClaimRequest{
			MaxSchemaVersion: analysis.SchemaVersionV2,
			SupportedKinds:   kinds,
		}, nil
	}

	var v1Kinds []string
	if okReportV1 {
		v1Kinds = append(v1Kinds, analysis.KindDailyReport)
	}
	if okBaselineV1 {
		v1Kinds = append(v1Kinds, analysis.KindDailyBaseline)
	}
	if len(v1Kinds) == 0 {
		return analysis.ClaimRequest{}, errors.New("no usable v1 or v2 prompt/schema assets found for executor")
	}
	return analysis.ClaimRequest{
		MaxSchemaVersion: analysis.SchemaVersion,
		SupportedKinds:   v1Kinds,
	}, nil
}

func resolveSchemaFile(cfg Config, schemaVer int) (string, error) {
	switch schemaVer {
	case analysis.SchemaVersion:
		if err := verifyReadableRegularAsset(cfg.SchemaFile); err != nil {
			return "", fmt.Errorf("unusable v1 schema file: %w", err)
		}
		return cfg.SchemaFile, nil
	case analysis.SchemaVersionV2:
		var candidate string
		if strings.TrimSpace(cfg.SchemaV2File) != "" {
			candidate = cfg.SchemaV2File
		} else if strings.TrimSpace(cfg.SchemaFile) != "" {
			candidate = filepath.Join(filepath.Dir(cfg.SchemaFile), "report-v2.schema.json")
		}
		// F5：严禁在缺少或不可读 v2 Schema 时静默回退到 v1 Schema！
		if err := verifyReadableRegularAsset(candidate); err != nil {
			return "", fmt.Errorf("unusable v2 schema file %q (refusing to fall back to v1 schema): %w", candidate, err)
		}
		return candidate, nil
	case analysis.SchemaVersionV3:
		var candidate string
		if strings.TrimSpace(cfg.SchemaV3File) != "" {
			candidate = cfg.SchemaV3File
		} else if strings.TrimSpace(cfg.SchemaFile) != "" {
			candidate = filepath.Join(filepath.Dir(cfg.SchemaFile), "report-v3.schema.json")
		}
		if err := verifyReadableRegularAsset(candidate); err != nil {
			return "", fmt.Errorf("unusable v3 schema file %q (refusing to fall back to older schema): %w", candidate, err)
		}
		return candidate, nil
	default:
		return "", fmt.Errorf("unsupported schema_version=%d", schemaVer)
	}
}

func resolveKindPromptAndCap(cfg Config, kind string, schemaVer int) (string, time.Duration, error) {
	baseDir := strings.TrimSpace(cfg.PromptDir)
	if baseDir == "" && strings.TrimSpace(cfg.PromptFile) != "" {
		baseDir = filepath.Dir(cfg.PromptFile)
	}
	switch kind {
	case analysis.KindDailyReport:
		if schemaVer != analysis.SchemaVersion {
			return "", 0, fmt.Errorf("daily_report unsupported with schema_version=%d", schemaVer)
		}
		candidate := strings.TrimSpace(cfg.PromptFile)
		if candidate == "" {
			if baseDir == "" {
				return "", 0, errors.New("missing prompt directory for daily_report")
			}
			candidate = filepath.Join(baseDir, "daily-report.md")
		}
		if err := verifyReadableRegularAsset(candidate); err != nil {
			return "", 0, fmt.Errorf("unusable daily_report prompt %q: %w", candidate, err)
		}
		return candidate, maxDailyReportRunBudget, nil
	case analysis.KindDailyBaseline:
		if baseDir == "" {
			return "", 0, errors.New("missing prompt directory for daily_baseline")
		}
		switch schemaVer {
		case analysis.SchemaVersion:
			v1Path := filepath.Join(baseDir, "daily-baseline.md")
			if err := verifyReadableRegularAsset(v1Path); err != nil {
				return "", 0, fmt.Errorf("unusable v1 baseline prompt %q: %w", v1Path, err)
			}
			return v1Path, maxBaselineRunBudget, nil
		case analysis.SchemaVersionV2:
			v4Path := filepath.Join(baseDir, "daily-baseline-v4.md")
			// F5：v2 daily_baseline 必须使用可读非空的 daily-baseline-v4.md，严禁回退旧版提示词！
			if err := verifyReadableRegularAsset(v4Path); err != nil {
				return "", 0, fmt.Errorf("unusable v2 baseline prompt %q: %w", v4Path, err)
			}
			return v4Path, maxBaselineRunBudget, nil
		case analysis.SchemaVersionV3:
			v5Path := filepath.Join(baseDir, "daily-baseline-v5.md")
			if err := verifyReadableRegularAsset(v5Path); err != nil {
				return "", 0, fmt.Errorf("unusable v3 baseline prompt %q: %w", v5Path, err)
			}
			return v5Path, maxBaselineRunBudget, nil
		default:
			return "", 0, fmt.Errorf("daily_baseline unsupported with schema_version=%d", schemaVer)
		}
	case analysis.KindClosingEval:
		if schemaVer != analysis.SchemaVersionV2 {
			return "", 0, fmt.Errorf("closing_eval requires schema_version=2, got %d", schemaVer)
		}
		if baseDir == "" {
			return "", 0, errors.New("missing prompt directory for closing_eval")
		}
		p := filepath.Join(baseDir, "closing-eval.md")
		if err := verifyReadableRegularAsset(p); err != nil {
			return "", 0, fmt.Errorf("unusable closing_eval prompt %q: %w", p, err)
		}
		return p, maxBaselineRunBudget, nil
	default:
		return "", 0, fmt.Errorf("unsupported task kind: %q", kind)
	}
}

func computeBudget(leaseUntil, now time.Time, maxRun time.Duration) time.Duration {
	rem := leaseUntil.Sub(now) - leaseReserveBuffer
	if rem > maxRun {
		return maxRun
	}
	return rem
}

func buildPrompt(template string, payload json.RawMessage) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(template))
	b.WriteString("\n\n## 输出格式覆盖（重要）\n")
	b.WriteString("你只负责产出纯 JSON 格式的 `report` 对象本身（严格匹配所提供的 JSON Schema）。\n")
	b.WriteString("不要输出 `task_id`、`lease_token`、`version` 外层包装，也不要加 Markdown 代码围栏或多余解释文字。\n\n")
	b.WriteString("## 本次任务白名单输入（payload JSON）\n")
	b.Write(bytes.TrimSpace(payload))
	b.WriteString("\n")
	return b.String()
}

func parseStrictReport(raw []byte) (analysis.Report, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return analysis.Report{}, errors.New("empty report output")
	}
	if len(raw) > analysis.MaxResultBytes {
		return analysis.Report{}, analysis.ErrTooLarge
	}
	var rep analysis.Report
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		return analysis.Report{}, err
	}
	// 确保 JSON 后没有尾随垃圾
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return analysis.Report{}, errors.New("trailing data after JSON object")
	}
	if err := analysis.ValidateReport(rep); err != nil {
		return analysis.Report{}, err
	}
	return rep, nil
}

func parseStrictReportV2(raw []byte) (analysis.ReportV2, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return analysis.ReportV2{}, errors.New("empty v2 report output")
	}
	if len(raw) > analysis.MaxResultBytes {
		return analysis.ReportV2{}, analysis.ErrTooLarge
	}
	var rep analysis.ReportV2
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		return analysis.ReportV2{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return analysis.ReportV2{}, errors.New("trailing data after JSON object")
	}
	if err := analysis.ValidateReportV2(rep); err != nil {
		return analysis.ReportV2{}, err
	}
	return rep, nil
}

func parseStrictReportV3(raw []byte) (analysis.ReportV3, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return analysis.ReportV3{}, errors.New("empty v3 report output")
	}
	if len(raw) > analysis.MaxResultBytes {
		return analysis.ReportV3{}, analysis.ErrTooLarge
	}
	var rep analysis.ReportV3
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&rep); err != nil {
		return analysis.ReportV3{}, err
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		return analysis.ReportV3{}, errors.New("trailing data after JSON object")
	}
	if err := analysis.ValidateReportV3(rep); err != nil {
		return analysis.ReportV3{}, err
	}
	return rep, nil
}

func doClaim(ctx context.Context, client *http.Client, cfg Config) (*claimResp, error) {
	caps, err := discoverExecutorCapabilities(cfg)
	if err != nil {
		return nil, err
	}
	capsBody, err := json.Marshal(caps)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BackendURL+"/api/v1/analysis/executor/claim", bytes.NewReader(capsBody))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.ExecutorToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNoContent {
		return nil, nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, analysis.MaxInputBytes+64*1024))
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out claimResp
	if err := json.Unmarshal(body, &out); err != nil {
		return nil, fmt.Errorf("decode claim response: %w", err)
	}
	if out.Task.ID == "" || out.LeaseToken == "" {
		return nil, errors.New("claim response missing task_id or lease_token")
	}
	return &out, nil
}

func doComplete(ctx context.Context, client *http.Client, cfg Config, body analysis.CompleteRequest) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BackendURL+"/api/v1/analysis/executor/complete", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.ExecutorToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func doFail(ctx context.Context, client *http.Client, cfg Config, body analysis.FailRequest) error {
	raw, err := json.Marshal(body)
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, cfg.BackendURL+"/api/v1/analysis/executor/fail", bytes.NewReader(raw))
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+cfg.ExecutorToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return fmt.Errorf("fail endpoint HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	return nil
}

func firstLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(line)
		if line != "" {
			if len(line) > 200 {
				return line[:200]
			}
			return line
		}
	}
	return ""
}

func main() {
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))
	cfg := loadConfigFromEnv()
	runner := &CodexRunner{
		Bin:       cfg.CodexBin,
		CodexHome: cfg.CodexHome,
		Model:     cfg.CodexModel,
	}
	if err := runOnce(context.Background(), log, cfg, runner); err != nil {
		log.Error("smexecutor failed", "err", err, "bin", filepath.Base(cfg.CodexBin))
		os.Exit(1)
	}
}
