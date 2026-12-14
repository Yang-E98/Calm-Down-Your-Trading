package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
)

// TestM4BExecutorCapabilityNegotiationAndV2ClosingEval 验证 smexecutor：
//  1. /claim 显式携带 max_schema_version=2 与 supported_kinds（含 closing_eval）；
//  2. 领取 schema_version=2 的 closing_eval 任务且 attempt=2 时自动降档 reasoningEffort="medium"，并切换至 report-v2.schema.json；
//  3. 严格校验 v2 输出（含 S1 弃权违例拦截）并按 schema_version=2 回传。
func TestM4BExecutorCapabilityNegotiationAndV2ClosingEval(t *testing.T) {
	dir := t.TempDir()
	promptDir := filepath.Join(dir, "prompts")
	_ = os.MkdirAll(promptDir, 0o700)
	_ = os.WriteFile(filepath.Join(promptDir, "daily-report.md"), []byte("# Daily Report v1"), 0o600)
	_ = os.WriteFile(filepath.Join(promptDir, "daily-baseline.md"), []byte("# Daily Baseline v1"), 0o600)
	_ = os.WriteFile(filepath.Join(promptDir, "daily-baseline-v4.md"), []byte("# Daily Baseline v4"), 0o600)
	_ = os.WriteFile(filepath.Join(promptDir, "closing-eval.md"), []byte("# Closing Eval v1"), 0o600)
	schemaV1 := filepath.Join(dir, "daily-report.schema.json")
	schemaV2 := filepath.Join(dir, "report-v2.schema.json")
	_ = os.WriteFile(schemaV1, []byte(`{"type":"object"}`), 0o600)
	_ = os.WriteFile(schemaV2, []byte(`{"type":"object","title":"v2"}`), 0o600)
	fakeBin := filepath.Join(dir, "codex")
	binBytes := []byte("fake-codex-m4b")
	_ = os.WriteFile(fakeBin, binBytes, 0o700)
	sum := sha256.Sum256(binBytes)
	binHash := hex.EncodeToString(sum[:])

	now := time.Date(2026, 12, 9, 22, 0, 0, 0, time.UTC)
	var gotCaps analysis.ClaimRequest
	var gotComplete analysis.CompleteRequest
	var gotFail analysis.FailRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewDecoder(r.Body).Decode(&gotCaps)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{
					"id":             "ce-1",
					"kind":           "closing_eval",
					"code":           "US.PORTFOLIO",
					"schema_version": 2,
					"attempt":        2,
				},
				"lease_token": "lease-v2",
				"lease_until": now.Add(5 * time.Minute),
				"version":     3,
				"payload":     map[string]any{"kind": "closing_eval"},
			})
		case "/api/v1/analysis/executor/complete":
			_ = json.NewDecoder(r.Body).Decode(&gotComplete)
			w.WriteHeader(http.StatusOK)
		case "/api/v1/analysis/executor/fail":
			_ = json.NewDecoder(r.Body).Decode(&gotFail)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BackendURL:    srv.URL,
		ExecutorToken: "exec-tok",
		PromptDir:     promptDir,
		SchemaFile:    schemaV1,
		CodexBin:      fakeBin,
		CodexSHA256:   binHash,
		Now:           func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// Case A: 弃权却伪填 "0.50" 概率 → 本地 ValidateReportV2 直接拦截并上报 invalid_output
	badV2 := `{"summary":"s","detail":"d","stance":"neutral","reasons":[],"sources":[{"name":"settlement","as_of":"2026-12-09","url":""}],"data_as_of":"2026-12-09","unknowns":[],"invalidation":"none","insufficient_data":false,"holding_views":[{"code":"US.AAPL","thesis_summary":"t","bull_case":"b","bear_premortem":"p","invalidation_condition":"inv","thesis_action":"maintain","invalidation_reason":"","forecasts":[{"horizon_trading_days":21,"forecast_status":"abstained_insufficient_data","prob_outperform_spy":"0.50","prob_basis":"insufficient_to_quantify","p10_excess_pct":null,"p50_excess_pct":null,"p90_excess_pct":null,"interval_anchor":"","abstain_reason":"no rv20"}]}],"eval_summary":null}`
	rBad := &fakeRunner{raw: []byte(badV2)}
	if err := runOnce(context.Background(), log, cfg, rBad); err != nil {
		t.Fatalf("runOnce badV2: %v", err)
	}
	if gotFail.ErrorKind != analysis.ErrorKindInvalidOutput {
		t.Fatalf("expected invalid_output on fake 0.50 abstention, got %+v", gotFail)
	}

	// Case B: 合法 closing_eval v2 报告 → 使用 report-v2.schema.json + medium 推理强度并成功回传 schema_version=2
	goodV2 := `{"summary":"盘后校准复盘","detail":"一、结论","stance":"neutral","reasons":["样本积累期"],"sources":[{"name":"settlement_engine","as_of":"2026-12-09","url":""}],"data_as_of":"2026-12-09","unknowns":[],"invalidation":"新结算样本满20簇后重检","insufficient_data":false,"holding_views":[],"eval_summary":{"reviewed_forecasts_count":3,"key_error_attribution":"财报前波动率低估","candidate_lessons":[{"horizon_trading_days":21,"summary":"财报前高隐含波动窗口避免单向高置信外推"}]}}`
	rGood := &fakeRunner{raw: []byte(goodV2)}
	if err := runOnce(context.Background(), log, cfg, rGood); err != nil {
		t.Fatalf("runOnce goodV2: %v", err)
	}
	if gotCaps.MaxSchemaVersion != 2 || len(gotCaps.SupportedKinds) != 3 {
		t.Fatalf("unexpected claim caps: %+v", gotCaps)
	}
	if rGood.got.SchemaFile != schemaV2 {
		t.Fatalf("SchemaFile = %s, want %s", rGood.got.SchemaFile, schemaV2)
	}
	if rGood.got.ReasoningEffort != "medium" {
		t.Fatalf("ReasoningEffort = %q, want medium on attempt=2 closing_eval", rGood.got.ReasoningEffort)
	}
	if gotComplete.SchemaVersion != 2 || gotComplete.ReportV2 == nil || gotComplete.ReportV2.EvalSummary == nil {
		t.Fatalf("expected v2 complete payload with eval_summary, got %+v", gotComplete)
	}
}

// TestM4BF5ExecutorRefusesV2WithoutV2AssetsAndNeverFallsBackToV1 固化 F5 门禁：
//   - 当主机仅部署 v1 资产（无 report-v2.schema.json / 无 daily-baseline-v4.md）时，discoverExecutorCapabilities 只广告 max_schema_version=1，绝不广告 v2 或 closing_eval；
//   - resolveSchemaFile 与 resolveKindPromptAndCap 对 schema_version=2 缺失资产显式报错，绝不静默回退到 v1 文件。
func TestM4BF5ExecutorRefusesV2WithoutV2AssetsAndNeverFallsBackToV1(t *testing.T) {
	dir := t.TempDir()
	promptDir := filepath.Join(dir, "prompts")
	_ = os.MkdirAll(promptDir, 0o700)
	_ = os.WriteFile(filepath.Join(promptDir, "daily-report.md"), []byte("# v1 report"), 0o600)
	_ = os.WriteFile(filepath.Join(promptDir, "daily-baseline.md"), []byte("# v1 baseline"), 0o600)
	schemaV1 := filepath.Join(dir, "daily-report.schema.json")
	_ = os.WriteFile(schemaV1, []byte(`{"type":"object"}`), 0o600)

	cfg := Config{
		BackendURL:    "http://127.0.0.1:8080",
		ExecutorToken: "exec-tok",
		PromptDir:     promptDir,
		SchemaFile:    schemaV1,
	}

	caps, err := discoverExecutorCapabilities(cfg)
	if err != nil {
		t.Fatalf("discoverExecutorCapabilities v1-only: %v", err)
	}
	if caps.MaxSchemaVersion != analysis.SchemaVersion {
		t.Fatalf("v1-only host must advertise MaxSchemaVersion=1, got %+v", caps)
	}
	for _, k := range caps.SupportedKinds {
		if k == analysis.KindClosingEval {
			t.Fatalf("v1-only host must never advertise closing_eval: %+v", caps)
		}
	}

	if got, err := resolveSchemaFile(cfg, analysis.SchemaVersionV2); err == nil {
		t.Fatalf("resolveSchemaFile(v2) must fail without report-v2.schema.json, got %q", got)
	}
	if got, _, err := resolveKindPromptAndCap(cfg, analysis.KindDailyBaseline, analysis.SchemaVersionV2); err == nil {
		t.Fatalf("resolveKindPromptAndCap(daily_baseline, v2) must fail without daily-baseline-v4.md, got %q", got)
	}
	if got, _, err := resolveKindPromptAndCap(cfg, analysis.KindClosingEval, analysis.SchemaVersionV2); err == nil {
		t.Fatalf("resolveKindPromptAndCap(closing_eval, v2) must fail without closing-eval.md, got %q", got)
	}

	// 复审补充回归（F5 边界）：
	// 1) 仅有 v4 baseline 模板但缺旧版 daily-baseline.md 时，不得声明 v2 daily_baseline（防止按 schema_version<=2 领到旧版 v1 任务后失败）；
	dirV2Only := t.TempDir()
	_ = os.WriteFile(filepath.Join(dirV2Only, "daily-report.md"), []byte("# report"), 0o600)
	_ = os.WriteFile(filepath.Join(dirV2Only, "daily-baseline-v4.md"), []byte("# v4 baseline"), 0o600)
	_ = os.WriteFile(filepath.Join(dirV2Only, "daily-report.schema.json"), []byte(`{"type":"object"}`), 0o600)
	_ = os.WriteFile(filepath.Join(dirV2Only, "report-v2.schema.json"), []byte(`{"type":"object"}`), 0o600)
	capsPartial, err := discoverExecutorCapabilities(Config{
		PromptDir:  dirV2Only,
		SchemaFile: filepath.Join(dirV2Only, "daily-report.schema.json"),
	})
	if err != nil {
		t.Fatalf("discoverExecutorCapabilities partial baseline: %v", err)
	}
	for _, k := range capsPartial.SupportedKinds {
		if k == analysis.KindDailyBaseline {
			t.Fatalf("must NOT advertise daily_baseline when v1 daily-baseline.md is missing under upper-bound protocol: %+v", capsPartial)
		}
	}

	// 2) 显式覆盖 PromptFile 指向不存在文件时（即使默认目录存在 daily-report.md），必须直接报错拒绝，严禁拿默认模板充数；
	if _, err := discoverExecutorCapabilities(Config{
		PromptDir:  dirV2Only,
		PromptFile: filepath.Join(dirV2Only, "nonexistent-override.md"),
		SchemaFile: filepath.Join(dirV2Only, "daily-report.schema.json"),
	}); err == nil {
		t.Fatal("expected error when explicit PromptFile override is missing")
	}

	// 3) report-v2.schema.json 存在但权限 0000 不可读时，实际打开校验必须拦截，不得广告 MaxSchemaVersion=2。
	unreadableV2 := filepath.Join(dirV2Only, "report-v2.schema.json")
	_ = os.WriteFile(filepath.Join(dirV2Only, "daily-baseline.md"), []byte("# v1 baseline"), 0o600)
	if err := os.Chmod(unreadableV2, 0o000); err == nil {
		t.Cleanup(func() { _ = os.Chmod(unreadableV2, 0o600) })
		if _, rerr := os.ReadFile(unreadableV2); rerr != nil {
			capsUnreadable, uerr := discoverExecutorCapabilities(Config{
				PromptDir:  dirV2Only,
				SchemaFile: filepath.Join(dirV2Only, "daily-report.schema.json"),
			})
			if uerr == nil && capsUnreadable.MaxSchemaVersion == analysis.SchemaVersionV2 {
				t.Fatalf("unreadable mode-0000 v2 schema must NOT advertise MaxSchemaVersion=2: %+v", capsUnreadable)
			}
		}
	}
}
