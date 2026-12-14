package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
)

type fakeRunner struct {
	raw    []byte
	stderr string
	err    error
	calls  int
	got    RunInput
}

func (f *fakeRunner) Run(_ context.Context, in RunInput) ([]byte, string, error) {
	f.calls++
	f.got = in
	return f.raw, f.stderr, f.err
}

func writeTempFiles(t *testing.T) (promptFile, schemaFile, fakeBin, binHash string) {
	t.Helper()
	dir := t.TempDir()
	promptFile = filepath.Join(dir, "prompt.md")
	schemaFile = filepath.Join(dir, "schema.json")
	fakeBin = filepath.Join(dir, "codex")
	_ = os.WriteFile(promptFile, []byte("# Daily Report"), 0o600)
	_ = os.WriteFile(schemaFile, []byte(`{"type":"object"}`), 0o600)
	binBytes := []byte("fake-codex-binary")
	_ = os.WriteFile(fakeBin, binBytes, 0o700)
	sum := sha256.Sum256(binBytes)
	binHash = hex.EncodeToString(sum[:])
	return
}

func TestRunOnceSuccess(t *testing.T) {
	promptFile, schemaFile, fakeBin, binHash := writeTempFiles(t)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var gotComplete analysis.CompleteRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer exec-tok" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task":        map[string]any{"id": "t1", "kind": "daily_report", "code": "US.AAPL"},
				"lease_token": "lease-secret",
				"lease_until": now.Add(2 * time.Minute),
				"version":     2,
				"payload":     map[string]any{"code": "US.AAPL"},
			})
		case "/api/v1/analysis/executor/complete":
			_ = json.NewDecoder(r.Body).Decode(&gotComplete)
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	runner := &fakeRunner{raw: []byte(`{"summary":"ok","detail":"md","stance":"neutral","sources":[{"name":"nasdaq"}],"invalidation":"price<100","insufficient_data":false}`)}
	cfg := Config{
		BackendURL:    srv.URL,
		ExecutorToken: "exec-tok",
		PromptFile:    promptFile,
		SchemaFile:    schemaFile,
		CodexBin:      fakeBin,
		CodexSHA256:   binHash,
		Now:           func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	if err := runOnce(context.Background(), log, cfg, runner); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if runner.calls != 1 {
		t.Fatalf("runner calls = %d", runner.calls)
	}
	// prompt 中绝不能泄露 lease_token 或 executor_token
	if strings.Contains(runner.got.Prompt, "lease-secret") || strings.Contains(runner.got.Prompt, "exec-tok") {
		t.Fatal("模型 prompt 不得包含 lease_token 或 executor_token")
	}
	if gotComplete.TaskID != "t1" || gotComplete.LeaseToken != "lease-secret" || gotComplete.Report.Stance != "neutral" {
		t.Fatalf("complete body mismatch: %+v", gotComplete)
	}
}

func TestRunOnceInsufficientLeaseSkipsRunner(t *testing.T) {
	promptFile, schemaFile, fakeBin, binHash := writeTempFiles(t)
	now := time.Date(2026, 12, 7, 10, 0, 0, 0, time.UTC)
	var gotFail analysis.FailRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task":        map[string]any{"id": "t2", "kind": "daily_report", "code": "US.AAPL"},
				"lease_token": "l2",
				"lease_until": now.Add(25 * time.Second), // 扣掉 20s 缓冲仅剩 5s < 15s
				"version":     2,
				"payload":     map[string]any{"code": "US.AAPL"},
			})
		case "/api/v1/analysis/executor/fail":
			_ = json.NewDecoder(r.Body).Decode(&gotFail)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	runner := &fakeRunner{}
	cfg := Config{
		BackendURL: srv.URL, ExecutorToken: "tok",
		PromptFile: promptFile, SchemaFile: schemaFile, CodexBin: fakeBin, CodexSHA256: binHash,
		Now: func() time.Time { return now },
	}
	if err := runOnce(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), cfg, runner); err != nil {
		t.Fatalf("runOnce: %v", err)
	}
	if runner.calls != 0 {
		t.Fatalf("剩余预算不足时不得启动模型, calls=%d", runner.calls)
	}
	if gotFail.ErrorKind != analysis.ErrorKindTimeout {
		t.Fatalf("应上报 timeout, got %+v", gotFail)
	}
}

func TestRunOnceRejectsUnknownFieldAndClassifiesQuota(t *testing.T) {
	promptFile, schemaFile, fakeBin, binHash := writeTempFiles(t)
	now := time.Now()
	var fails []analysis.FailRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{"id": "t3", "kind": "daily_report"}, "lease_token": "l3",
				"lease_until": now.Add(2 * time.Minute), "version": 2, "payload": map[string]any{},
			})
		case "/api/v1/analysis/executor/fail":
			var f analysis.FailRequest
			_ = json.NewDecoder(r.Body).Decode(&f)
			fails = append(fails, f)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BackendURL: srv.URL, ExecutorToken: "tok",
		PromptFile: promptFile, SchemaFile: schemaFile, CodexBin: fakeBin, CodexSHA256: binHash,
		Now: func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. 夹带非法 order 字段 → invalid_output
	r1 := &fakeRunner{raw: []byte(`{"summary":"s","detail":"d","stance":"neutral","sources":[{"name":"n"}],"invalidation":"i","order":"BUY"}`)}
	_ = runOnce(context.Background(), log, cfg, r1)
	// 2. CLI 限流错误 → quota_exhausted
	r2 := &fakeRunner{err: errors.New("exit status 1"), stderr: "Error: HTTP 429 rate limit exceeded"}
	_ = runOnce(context.Background(), log, cfg, r2)
	// 3. CLI 认证过期 → auth_expired
	r3 := &fakeRunner{err: errors.New("exit status 1"), stderr: "Error: not logged in, please log in again"}
	_ = runOnce(context.Background(), log, cfg, r3)

	want := []string{analysis.ErrorKindInvalidOutput, analysis.ErrorKindQuotaExhausted, analysis.ErrorKindAuthExpired}
	if len(fails) != len(want) {
		t.Fatalf("got %d fails, want %d", len(fails), len(want))
	}
	for i, w := range want {
		if fails[i].ErrorKind != w {
			t.Errorf("fail[%d].ErrorKind = %q, want %q", i, fails[i].ErrorKind, w)
		}
	}
}

func TestSanitizeEnvAndSHA256FailClosed(t *testing.T) {
	env := sanitizeEnv([]string{
		"PATH=/usr/bin",
		"HOME=/home/sm-executor",
		"SM_EXECUTOR_TOKEN=secret-exec",
		"OPENAI_API_KEY=sk-secret",
		"HTTPS_PROXY=http://evil:8080",
		"HTTP_PROXY=http://evil:8080",
	}, "/home/sm-executor/.codex")
	joined := strings.Join(env, "\n")
	for _, forbidden := range []string{"SM_EXECUTOR_TOKEN", "OPENAI_API_KEY", "HTTPS_PROXY", "HTTP_PROXY"} {
		if strings.Contains(joined, forbidden) {
			t.Fatalf("环境变量未剥离 %s: %v", forbidden, env)
		}
	}
	if !strings.Contains(joined, "CODEX_HOME=/home/sm-executor/.codex") {
		t.Fatalf("缺少 CODEX_HOME: %v", env)
	}

	_, _, fakeBin, binHash := writeTempFiles(t)
	// 正例：真实摘要通过
	if err := verifyBinarySHA256(fakeBin, binHash); err != nil {
		t.Fatalf("合法 SHA256 应通过: %v", err)
	}
	// 回归 F2：空摘要、长度不对、非十六进制、不存在路径、错误摘要均须 fail-closed
	for name, tc := range map[string]struct{ path, sha string }{
		"empty_hash":     {fakeBin, ""},
		"short_hash":     {fakeBin, "abcd"},
		"non_hex":        {fakeBin, strings.Repeat("z", 64)},
		"missing_binary": {"/nonexistent/sm-codex", binHash},
		"mismatch_hash":  {fakeBin, strings.Repeat("0", 64)},
	} {
		if err := verifyBinarySHA256(tc.path, tc.sha); err == nil {
			t.Errorf("%s 应 fail-closed 报错", name)
		}
	}
	// Config.validate 也必须在 claim 之前拒绝空或非法摘要
	cfg := Config{BackendURL: "http://127.0.0.1:8080", ExecutorToken: "tok", PromptFile: "p", SchemaFile: "s", CodexSHA256: ""}
	if err := cfg.validate(); err == nil {
		t.Fatal("缺少 SM_CODEX_SHA256 时 validate 应失败")
	}
}

// 回归 F4（Codex 复审 bd24318）：真实子进程被 CommandContext 超时杀死后，
// 即使底层返回 signal: killed，也必须优先识别为 context.DeadlineExceeded 并归类 timeout。
func TestRealSubprocessTimeoutClassifiedAsTimeout(t *testing.T) {
	d := t.TempDir()
	bin := filepath.Join(d, "fake-codex")
	if err := os.WriteFile(bin, []byte("#!/bin/sh\nexec /bin/sleep 5\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	r := CodexRunner{Bin: bin, CodexHome: d}
	_, stderr, err := r.Run(ctx, RunInput{Prompt: "synthetic", WorkDir: d, SchemaFile: "unused", MaxBytes: 1024})
	if err == nil {
		t.Fatal("超时子进程应返回错误")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("应包装 context.DeadlineExceeded, got %v", err)
	}
	if kind := classifyCLIError(err, stderr); kind != analysis.ErrorKindTimeout {
		t.Fatalf("真实子进程超时应归类 timeout, got %q (err=%v)", kind, err)
	}
}

// 验收（BRIEF-20261208 v2 §8）：按 kind 分派 prompt、280s/95s 预算上限、未知 kind 报 invalid_output。
func TestRunOnceKindPromptDispatchAndCaps(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "daily-report.md"), []byte("# REPORT_PROMPT"), 0o600)
	_ = os.WriteFile(filepath.Join(dir, "daily-baseline.md"), []byte("# BASELINE_PROMPT"), 0o600)
	schemaFile := filepath.Join(dir, "schema.json")
	_ = os.WriteFile(schemaFile, []byte(`{"type":"object"}`), 0o600)
	fakeBin := filepath.Join(dir, "codex")
	binBytes := []byte("fake-bin")
	_ = os.WriteFile(fakeBin, binBytes, 0o700)
	sum := sha256.Sum256(binBytes)
	binHash := hex.EncodeToString(sum[:])

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	// 验证预算上限：daily_report 仍锁定 95s，daily_baseline 280s
	if b := computeBudget(now.Add(2*time.Minute), now, maxDailyReportRunBudget); b != 95*time.Second {
		t.Fatalf("daily_report 预算应为 95s, got %s", b)
	}
	if b := computeBudget(now.Add(5*time.Minute), now, maxBaselineRunBudget); b != 280*time.Second {
		t.Fatalf("daily_baseline 预算应为 280s, got %s", b)
	}

	var curKind string
	var gotFail analysis.FailRequest
	var gotComplete analysis.CompleteRequest
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task":        map[string]any{"id": "tk-" + curKind, "kind": curKind, "code": "US.PORTFOLIO"},
				"lease_token": "lt",
				"lease_until": now.Add(5 * time.Minute),
				"version":     2,
				"payload":     map[string]any{"kind": curKind},
			})
		case "/api/v1/analysis/executor/complete":
			_ = json.NewDecoder(r.Body).Decode(&gotComplete)
			w.WriteHeader(http.StatusOK)
		case "/api/v1/analysis/executor/fail":
			_ = json.NewDecoder(r.Body).Decode(&gotFail)
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BackendURL: srv.URL, ExecutorToken: "tok",
		PromptDir: dir, SchemaFile: schemaFile, CodexBin: fakeBin, CodexSHA256: binHash,
		Now: func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. daily_baseline 加载 daily-baseline.md
	curKind = analysis.KindDailyBaseline
	runner := &fakeRunner{raw: []byte(`{"summary":"ok","detail":"md","stance":"neutral","sources":[{"name":"snapshot"}],"invalidation":"i","insufficient_data":false}`)}
	if err := runOnce(context.Background(), log, cfg, runner); err != nil {
		t.Fatalf("baseline runOnce: %v", err)
	}
	if !strings.Contains(runner.got.Prompt, "# BASELINE_PROMPT") {
		t.Fatalf("应加载 daily-baseline.md, got %s", runner.got.Prompt)
	}
	if gotComplete.TaskID != "tk-daily_baseline" {
		t.Fatalf("complete mismatch: %+v", gotComplete)
	}

	// 2. 未知 kind 上报 invalid_output 且不启动 runner
	curKind = "market_scan"
	runner2 := &fakeRunner{}
	if err := runOnce(context.Background(), log, cfg, runner2); err != nil {
		t.Fatalf("unknown kind runOnce: %v", err)
	}
	if runner2.calls != 0 || gotFail.ErrorKind != analysis.ErrorKindInvalidOutput {
		t.Fatalf("未知 kind 应报 invalid_output 且不调 runner: calls=%d fail=%+v", runner2.calls, gotFail)
	}
}

// 验收 M4A（BRIEF-20261208-research-intelligence-m4 v2 §2-C）：
// daily_baseline 首次领取沿用 config.toml high（ReasoningEffort=""）；
// attempt >= 2 重试领取自动降档为 medium，并向 codex exec 注入 -c model_reasoning_effort="medium"。
func TestM4ABaselineRetryReasoningFallback(t *testing.T) {
	dir := t.TempDir()
	_ = os.WriteFile(filepath.Join(dir, "daily-baseline.md"), []byte("# BASELINE_V3"), 0o600)
	schemaFile := filepath.Join(dir, "schema.json")
	_ = os.WriteFile(schemaFile, []byte(`{"type":"object"}`), 0o600)

	// 构造真实 shell 脚本捕获 CLI 参数并写出合法 report.json
	argsLog := filepath.Join(dir, "args.log")
	fakeBin := filepath.Join(dir, "codex")
	script := `#!/bin/sh
printf '%s\n' "$@" > "` + argsLog + `"
prev=""
out=""
for arg in "$@"; do
  if [ "$prev" = "--output-last-message" ]; then
    out="$arg"
  fi
  prev="$arg"
done
printf '%s' '{"summary":"ok","detail":"md","stance":"neutral","sources":[{"name":"snapshot"}],"invalidation":"i","insufficient_data":false}' > "$out"
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	binBytes, _ := os.ReadFile(fakeBin)
	sum := sha256.Sum256(binBytes)
	binHash := hex.EncodeToString(sum[:])

	now := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
	curAttempt := 1
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{
					"id":      "tk-m4a",
					"kind":    analysis.KindDailyBaseline,
					"code":    "US.PORTFOLIO",
					"attempt": curAttempt,
				},
				"lease_token": "lt",
				"lease_until": now.Add(5 * time.Minute),
				"version":     curAttempt + 1,
				"payload":     map[string]any{"kind": analysis.KindDailyBaseline},
			})
		case "/api/v1/analysis/executor/complete":
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BackendURL: srv.URL, ExecutorToken: "tok",
		PromptDir: dir, SchemaFile: schemaFile, CodexBin: fakeBin, CodexSHA256: binHash,
		CodexHome: dir,
		Now:       func() time.Time { return now },
	}
	realRunner := &CodexRunner{Bin: fakeBin, CodexHome: dir}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	// 1. attempt == 1：不传 -c model_reasoning_effort（沿用 config.toml high）
	if err := runOnce(context.Background(), log, cfg, realRunner); err != nil {
		t.Fatalf("attempt 1 runOnce: %v", err)
	}
	gotArgs1, _ := os.ReadFile(argsLog)
	if strings.Contains(string(gotArgs1), "model_reasoning_effort=") {
		t.Fatalf("attempt 1 不应覆盖 config.toml high: %s", string(gotArgs1))
	}

	// 2. attempt == 2：自动降档传入 -c model_reasoning_effort="medium"
	curAttempt = 2
	if err := runOnce(context.Background(), log, cfg, realRunner); err != nil {
		t.Fatalf("attempt 2 runOnce: %v", err)
	}
	gotArgs2, _ := os.ReadFile(argsLog)
	if !strings.Contains(string(gotArgs2), "model_reasoning_effort=\"medium\"") {
		t.Fatalf("attempt 2 应自动降档传入 model_reasoning_effort=\"medium\", got:\n%s", string(gotArgs2))
	}
}

func TestDiscoverExecutorCapabilitiesV3AndRunOnceV3(t *testing.T) {
	dir := t.TempDir()
	schemaV1 := filepath.Join(dir, "report.schema.json")
	schemaV2 := filepath.Join(dir, "report-v2.schema.json")
	schemaV3 := filepath.Join(dir, "report-v3.schema.json")
	for _, f := range []string{
		schemaV1, schemaV2, schemaV3,
		filepath.Join(dir, "daily-baseline.md"),
		filepath.Join(dir, "daily-baseline-v4.md"),
		filepath.Join(dir, "daily-baseline-v5.md"),
		filepath.Join(dir, "closing-eval.md"),
	} {
		if err := os.WriteFile(f, []byte("ok"), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	fakeBin := filepath.Join(dir, "fake-codex-v3")
	v3Report := `{
		"summary":"M5 v3 ok","detail":"markdown","stance":"neutral",
		"reasons":["RTH flow confirmed"],"sources":[{"name":"market_context","as_of":"2026-12-09","url":""}],
		"data_as_of":"2026-12-09","unknowns":[],"invalidation":"跌破支撑失效","insufficient_data":false,
		"holding_views":[],
		"watchlist_signals":[{
			"code":"US.AAPL","rating":"BUY",
			"forecasts":[
				{"horizon_trading_days":5,"forecast_status":"quantified","prob_outperform_spy":"0.55","prob_basis":"llm_subjective_uncalibrated","p10_excess_pct":null,"p50_excess_pct":null,"p90_excess_pct":null,"interval_anchor":"","abstain_reason":""},
				{"horizon_trading_days":21,"forecast_status":"quantified","prob_outperform_spy":"0.60","prob_basis":"llm_subjective_uncalibrated","p10_excess_pct":null,"p50_excess_pct":null,"p90_excess_pct":null,"interval_anchor":"","abstain_reason":""},
				{"horizon_trading_days":63,"forecast_status":"quantified","prob_outperform_spy":"0.60","prob_basis":"llm_subjective_uncalibrated","p10_excess_pct":null,"p50_excess_pct":null,"p90_excess_pct":null,"interval_anchor":"","abstain_reason":""}
			],
			"fundamental_rationale":"经营现金流稳健 (21D)","flow_volume_evidence":"已完成RTH缩量企稳",
			"safety_and_crowding_note":"SEC 无 12b-25 或 4.02","counter_case":"终端需求低于预期",
			"invalidation_condition":"跌破 210 美元"
		}]
	}`
	script := "#!/bin/sh\nprev=\"\"\nout=\"\"\nfor arg in \"$@\"; do\n  if [ \"$prev\" = \"--output-last-message\" ]; then out=\"$arg\"; fi\n  prev=\"$arg\"\ndone\ncat << 'EOF' > \"$out\"\n" + v3Report + "\nEOF\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	binBytes, _ := os.ReadFile(fakeBin)
	sum := sha256.Sum256(binBytes)
	binHash := hex.EncodeToString(sum[:])

	var claimedCap analysis.ClaimRequest
	var completedV3 *analysis.ReportV3
	now := time.Date(2026, 12, 9, 13, 0, 0, 0, time.UTC)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/analysis/executor/claim":
			_ = json.NewDecoder(r.Body).Decode(&claimedCap)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"task": map[string]any{
					"id":             "tk-m5-v3",
					"kind":           analysis.KindDailyBaseline,
					"schema_version": analysis.SchemaVersionV3,
					"code":           "US.WATCHLIST",
					"attempt":        1,
				},
				"lease_token": "lt-v3",
				"lease_until": now.Add(5 * time.Minute),
				"version":     2,
				"payload":     map[string]any{"kind": analysis.KindDailyBaseline, "schema_version": 3},
			})
		case "/api/v1/analysis/executor/complete":
			var cr analysis.CompleteRequest
			if derr := json.NewDecoder(r.Body).Decode(&cr); derr != nil {
				t.Errorf("decode CompleteRequest: %v", derr)
			}
			completedV3 = cr.ReportV3
			w.WriteHeader(http.StatusOK)
		case "/api/v1/analysis/executor/fail":
			b, _ := io.ReadAll(r.Body)
			t.Errorf("unexpected /fail call: %s", string(b))
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := Config{
		BackendURL: srv.URL, ExecutorToken: "tok",
		PromptDir: dir, SchemaFile: schemaV1, SchemaV2File: schemaV2, SchemaV3File: schemaV3,
		CodexBin: fakeBin, CodexSHA256: binHash, CodexHome: dir,
		Now: func() time.Time { return now },
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	capBody, err := discoverExecutorCapabilities(cfg)
	if err != nil {
		t.Fatalf("discoverExecutorCapabilities: %v", err)
	}
	if capBody.MaxSchemaVersion != analysis.SchemaVersionV3 {
		t.Fatalf("MaxSchemaVersion = %d, want 3", capBody.MaxSchemaVersion)
	}
	if err := runOnce(context.Background(), log, cfg, &CodexRunner{Bin: fakeBin, CodexHome: dir}); err != nil {
		t.Fatalf("runOnce v3: %v", err)
	}
	if claimedCap.MaxSchemaVersion != analysis.SchemaVersionV3 {
		t.Fatalf("claimed MaxSchemaVersion = %d, want 3", claimedCap.MaxSchemaVersion)
	}
	if completedV3 == nil || len(completedV3.WatchlistSignals) != 1 || completedV3.WatchlistSignals[0].Rating != "BUY" {
		t.Fatalf("completedV3 = %+v", completedV3)
	}
}
