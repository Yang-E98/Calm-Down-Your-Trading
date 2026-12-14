package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

// Phase 3A 分析任务权威状态（BRIEF-20260910 v2 §5；Codex 评审 78b645c R1–R4 后修订）。
//
// 语义要点：
//   - SQLite 是任务状态的唯一权威；文件与 REST 只是传输。读文件 ≠ 领取，
//     删文件 ≠ 完成。
//   - 领取是原子 CAS：铸造新的 lease_token，attempt+1，version+1，并把执行器
//     身份 **与凭据指纹** 一起绑定到行上（R2：轮换凭据即失效旧租约）。
//     并发 1：任一有效租约存在时不再领取。
//   - 完成只接受「当前租约 + 当前版本 + 同一执行器身份与凭据 + 期限内」的提交；
//     **时间在取得写锁之后才读取**（R4），不用请求开始时的旧时间判期限。
//   - 同一租约重复提交同一摘要 → 幂等返回；摘要不同 → ErrAnalysisConflict。
//   - 所有写事务走独立连接 adb（BEGIN IMMEDIATE、busy_timeout 50 ms），每条
//     语句都带 100 ms 上下文（R3）；遇忙/超时返回 ErrAnalysisBusy 让调用方退避，
//     绝不拖住 Phase 2 CAS。清扫分批（每次 ≤ sweepBatch 行）。

const (
	AnalysisQueued    = "queued"
	AnalysisLeased    = "leased"
	AnalysisCompleted = "completed"
	AnalysisFailed    = "failed"
	AnalysisExpired   = "expired"
)

// DefaultAnalysisTxTimeout 是分析事务的上下文上限（Brief v2 §5：100 ms）。
const DefaultAnalysisTxTimeout = 100 * time.Millisecond

// sweepBatch 是一次清扫最多改动的行数（R3：有界清理）。
const sweepBatch = 200

var (
	// ErrAnalysisBusy：独立连接在 50 ms 内拿不到写锁，或语句超出 100 ms 预算。调用方退避重试。
	ErrAnalysisBusy = errors.New("store: analysis 写锁忙或超出事务预算（退避）")
	// ErrAnalysisStale：租约/版本/执行器身份或凭据不匹配，或任务不在可完成状态。
	ErrAnalysisStale = errors.New("store: analysis 租约或版本已失效")
	// ErrAnalysisDeadline：完成时刻已过期限，拒绝把结果标成盘前报告。
	ErrAnalysisDeadline = errors.New("store: analysis 已过期限，拒绝完成")
	// ErrAnalysisConflict：同一租约提交了与已完成结果不同的摘要。
	ErrAnalysisConflict = errors.New("store: analysis 同一租约提交了不同内容")
	// ErrAnalysisNotFound：任务不存在。
	ErrAnalysisNotFound = errors.New("store: analysis 任务不存在")
	// ErrAnalysisDuplicate：唯一键 (market, trading_date, kind, code) 冲突。
	ErrAnalysisDuplicate = errors.New("store: analysis 当日同标的任务已存在")
)

// Executor 是执行器身份：ID 为配置名，Cred 为凭据指纹（sha256(token) 前缀）。
// 两者一起写入任务行；凭据轮换后指纹变化，旧租约在新身份下不可完成/失败/读载荷。
type Executor struct {
	ID   string
	Cred string
}

func (e Executor) valid() bool { return e.ID != "" && e.Cred != "" }

// AnalysisJob 是任务元数据行；不含载荷正文。
type AnalysisJob struct {
	ID            string     `json:"id"`
	Kind          string     `json:"kind"`
	Market        string     `json:"market"`
	Code          string     `json:"code"`
	TradingDate   string     `json:"trading_date,omitempty"`
	SchemaVersion int        `json:"schema_version"`
	PromptVersion string     `json:"prompt_version"`
	Status        string     `json:"status"`
	Version       int        `json:"version"`
	Attempt       int        `json:"attempt"`
	MaxAttempts   int        `json:"max_attempts"`
	CreatedAt     time.Time  `json:"created_at"`
	AsOf          time.Time  `json:"as_of"`
	Deadline      time.Time  `json:"deadline"`
	InputKey      string     `json:"-"`
	InputDigest   string     `json:"input_digest"`
	InputBytes    int64      `json:"input_bytes"`
	LeaseToken    string     `json:"-"`
	LeaseUntil    *time.Time `json:"lease_until,omitempty"`
	ExecutorID    string     `json:"executor_id,omitempty"`
	ExecutorCred  string     `json:"-"`
	LastError     string     `json:"last_error,omitempty"`
	ReportKey     string     `json:"-"`
	ReportDigest  string     `json:"report_digest,omitempty"`
	ReportBytes   int64      `json:"report_bytes,omitempty"`
	CompletedAt   *time.Time `json:"completed_at,omitempty"`
	OriginJobID   string     `json:"origin_job_id,omitempty"`
}

// SetClock 注入时钟（测试用假时钟；生产为 time.Now）。分析路径的期限/租约
// 判定一律在事务内、取得写锁之后调用它（R4）。
func (s *Store) SetClock(now func() time.Time) {
	if now != nil {
		s.nowFn = now
	}
}

func (s *Store) clock() time.Time {
	if s.nowFn == nil {
		return time.Now()
	}
	return s.nowFn()
}

// ---- 事务辅助与统计 ----

type analysisTxStats struct {
	mu       sync.Mutex
	holds    []time.Duration
	busyWait int
	timeouts int
	count    int
}

// AnalysisTxStats 是混合负载门（Brief v2 §5/§7）读取的写事务统计（R3 修订）：
//   - Count：尝试次数；BusyWait：BEGIN IMMEDIATE 在 50 ms 内没拿到锁（未持锁）；
//   - Hold P99/Max：**所有取得写锁之后**的事务（含提交、回滚、超时回滚）从
//     BeginTx 成功到结束的时长——超时也算持锁，不再被排除；
//   - Timeouts：取得锁后因 100 ms 预算超时而回滚的次数。
type AnalysisTxStats struct {
	Count    int           `json:"count"`
	BusyWait int           `json:"busy_wait"`
	Timeouts int           `json:"timeouts"`
	P99      time.Duration `json:"p99"`
	Max      time.Duration `json:"max"`
}

// AnalysisTxStats 返回自进程启动以来分析写事务的持锁时间统计。
func (s *Store) AnalysisTxStats() AnalysisTxStats {
	s.txStats.mu.Lock()
	defer s.txStats.mu.Unlock()
	out := AnalysisTxStats{Count: s.txStats.count, BusyWait: s.txStats.busyWait, Timeouts: s.txStats.timeouts}
	if len(s.txStats.holds) == 0 {
		return out
	}
	d := append([]time.Duration(nil), s.txStats.holds...)
	sort.Slice(d, func(i, j int) bool { return d[i] < d[j] })
	out.Max = d[len(d)-1]
	idx := (len(d) * 99) / 100
	if idx >= len(d) {
		idx = len(d) - 1
	}
	out.P99 = d[idx]
	return out
}

func (s *Store) recordBusyWait() {
	s.txStats.mu.Lock()
	defer s.txStats.mu.Unlock()
	s.txStats.count++
	s.txStats.busyWait++
}

func (s *Store) recordHold(d time.Duration, timedOut bool) {
	s.txStats.mu.Lock()
	defer s.txStats.mu.Unlock()
	s.txStats.count++
	if timedOut {
		s.txStats.timeouts++
	}
	if len(s.txStats.holds) >= 20000 { // 有界样本
		s.txStats.holds = s.txStats.holds[len(s.txStats.holds)/2:]
	}
	s.txStats.holds = append(s.txStats.holds, d)
}

// isBusy 识别 SQLite 锁忙（modernc 以文本暴露 SQLITE_BUSY / database is locked）。
func isBusy(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "SQLITE_BUSY") || strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "(5)")
}

// analysisTx 在独立连接上执行一个短写事务：BEGIN IMMEDIATE 取锁；fn 收到的
// ctx 带 analysisTxTimeout 上限，**每条语句必须用它**（ExecContext / QueryRowContext），
// 超时由驱动中断语句并回滚。fn 内不得做文件 I/O、网络或 OpenD 请求。
//
// 忙/超时判定：上下文到期后 database/sql 会自动回滚，后续 Commit/Exec 返回
// sql.ErrTxDone 或驱动的 interrupted 错误——凡是 ctx.Err()!=nil 的失败一律
// 归为 ErrAnalysisBusy 让调用方退避。
func (s *Store) analysisTx(ctx context.Context, fn func(ctx context.Context, tx *sql.Tx) error) error {
	if s.adb == nil {
		return errors.New("store: analysis 连接未初始化")
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	classify := func(err error) bool {
		return isBusy(err) || errors.Is(err, context.DeadlineExceeded) || errors.Is(err, sql.ErrTxDone) || ctx.Err() != nil
	}
	tx, err := s.adb.BeginTx(ctx, nil)
	if err != nil {
		if classify(err) {
			s.recordBusyWait()
			return ErrAnalysisBusy
		}
		s.recordBusyWait()
		return fmt.Errorf("store: begin analysis tx: %w", err)
	}
	start := time.Now() // 已持有写锁：此后到结束都是持锁时间，无论结局
	if err := fn(ctx, tx); err != nil {
		_ = tx.Rollback()
		timedOut := classify(err)
		s.recordHold(time.Since(start), timedOut)
		if timedOut {
			return ErrAnalysisBusy
		}
		return err
	}
	if err := tx.Commit(); err != nil {
		timedOut := classify(err)
		s.recordHold(time.Since(start), timedOut)
		if timedOut {
			return ErrAnalysisBusy
		}
		return fmt.Errorf("store: commit analysis tx: %w", err)
	}
	s.recordHold(time.Since(start), false)
	return nil
}

// ---- 创建 ----

// CreateAnalysisJob 插入一条 queued 任务（输入文件已在事务外落盘）。
func (s *Store) CreateAnalysisJob(ctx context.Context, j AnalysisJob) error {
	if j.ID == "" || j.Kind == "" || j.Code == "" || j.InputKey == "" || j.InputDigest == "" {
		return errors.New("store: analysis job 缺少必填字段")
	}
	if j.MaxAttempts <= 0 {
		return errors.New("store: analysis job max_attempts 必须 > 0")
	}
	var tradingDate any
	if j.TradingDate != "" {
		tradingDate = j.TradingDate
	}
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		_, err := tx.ExecContext(ctx, `INSERT INTO analysis_jobs
			(id, kind, market, code, trading_date, schema_version, prompt_version, status, version,
			 attempt, max_attempts, created_at, as_of, deadline, input_key, input_digest, input_bytes, origin_job_id)
			VALUES (?,?,?,?,?,?,?,?,1,0,?,?,?,?,?,?,?,?)`,
			j.ID, j.Kind, j.Market, j.Code, tradingDate, j.SchemaVersion, j.PromptVersion, AnalysisQueued,
			j.MaxAttempts, fmtTime(j.CreatedAt), fmtTime(j.AsOf), fmtTime(j.Deadline),
			j.InputKey, j.InputDigest, j.InputBytes, j.OriginJobID)
		if err != nil {
			if strings.Contains(err.Error(), "UNIQUE") {
				return ErrAnalysisDuplicate
			}
			return fmt.Errorf("store: insert analysis job: %w", err)
		}
		return nil
	})
}

// ---- 领取 ----

// HasDailyAnalysisJob 前置查重：检查 (market, trading_date, kind, code) 是否已存在，
// 供 daily_baseline 在调用有 30s 节流的 research.Build 之前快速返回 409 duplicate（R2）。
func (s *Store) HasDailyAnalysisJob(ctx context.Context, market, tradingDate, kind, code string) (bool, error) {
	if tradingDate == "" {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var n int
	err := s.adb.QueryRowContext(ctx, `SELECT 1 FROM analysis_jobs
		WHERE market=? AND trading_date=? AND kind=? AND code=? LIMIT 1`,
		market, tradingDate, kind, code).Scan(&n)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		if isBusy(err) || errors.Is(err, context.DeadlineExceeded) {
			return false, ErrAnalysisBusy
		}
		return false, fmt.Errorf("store: check daily analysis job: %w", err)
	}
	return true, nil
}

// TerminateOpenBaselineJobs 是 M2→M1 协调回滚的受控维护事务（BRIEF-20261208 v2 §7 R1）：
// 将尚未终态化的 daily_baseline（queued / leased）置为 expired、version+1、清空租约，
// 保留全部 completed 历史报告与元数据，避免旧版 M1 无 kind 过滤地领取遗留任务。
func (s *Store) TerminateOpenBaselineJobs(ctx context.Context, reason string) (int64, error) {
	reason = truncateErr(reason)
	if reason == "" {
		reason = "rollback_m2"
	}
	var affected int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, lease_token='', lease_until=NULL, last_error=?
			WHERE kind='daily_baseline' AND status IN (?, ?)`,
			AnalysisExpired, reason, AnalysisQueued, AnalysisLeased)
		if err != nil {
			return fmt.Errorf("store: terminate open baseline jobs: %w", err)
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// TerminateOpenM4BJobs 是 M4B→M4A/M3 协调回滚的受控维护事务（BRIEF-20261208-M4 v3 §2.2-3 D4）：
// 将所有尚未终态化的 closing_eval 及 schema_version>=2 任务（queued / leased）原子置为 expired、
// version+1 并清空 lease_token，使任何迟到的新执行器 v2 回传立即触发租约失效拒绝且保留已完成报告。
func (s *Store) TerminateOpenM4BJobs(ctx context.Context, reason string) (int64, error) {
	reason = truncateErr(reason)
	if reason == "" {
		reason = "rollback_m4b"
	}
	var affected int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, lease_token='', lease_until=NULL, last_error=?
			WHERE (kind='closing_eval' OR schema_version>=2) AND status IN (?, ?)`,
			AnalysisExpired, reason, AnalysisQueued, AnalysisLeased)
		if err != nil {
			return fmt.Errorf("store: terminate open m4b jobs: %w", err)
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	return affected, err
}

// ClaimAnalysisJobByKind 按任务 kind 决定租约时长（兼容默认 schema_version<=1 旧行为或上层能力传参）。
func (s *Store) ClaimAnalysisJobByKind(ctx context.Context, exec Executor, leases map[string]time.Duration) (*AnalysisJob, error) {
	return s.ClaimAnalysisJobWithCaps(ctx, exec, 1, leases)
}

// ClaimAnalysisJobWithCaps 按执行器声明的 maxSchemaVersion 与受支持 kind 集合原子领取任务（D4）：
//   - 旧执行器（maxSchemaVersion=1）绝不会被分配 schema_version>=2 或未声明 kind（如 closing_eval）的任务；
//   - 队列前面的高版本任务不会阻塞后面低版本任务的正常领取；
//   - 保留跨全部 kind 全局并发 1、持久熔断检查与每日 10 次领取硬上限（失败不退还）。
func (s *Store) ClaimAnalysisJobWithCaps(ctx context.Context, exec Executor, maxSchemaVersion int, leases map[string]time.Duration) (*AnalysisJob, error) {
	if !exec.valid() {
		return nil, errors.New("store: executor 身份或凭据指纹为空")
	}
	if maxSchemaVersion < 1 {
		return nil, fmt.Errorf("store: 非法 max_schema_version=%d", maxSchemaVersion)
	}
	if len(leases) == 0 {
		return nil, errors.New("store: leases 映射为空")
	}
	// 固定排序，确保 SQL 参数顺序确定
	kinds := make([]string, 0, len(leases))
	for k, d := range leases {
		if k == "" || d <= 0 {
			return nil, fmt.Errorf("store: 非法 kind 租约配置 %q=%s", k, d)
		}
		kinds = append(kinds, k)
	}
	for i := 1; i < len(kinds); i++ {
		for j := i; j > 0 && kinds[j-1] > kinds[j]; j-- {
			kinds[j-1], kinds[j] = kinds[j], kinds[j-1]
		}
	}

	token, err := rules.NewID()
	if err != nil {
		return nil, fmt.Errorf("store: lease token: %w", err)
	}
	var picked string
	err = s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		if _, err := expireBatch(ctx, tx, nowStr); err != nil {
			return err
		}
		paused, err := checkExecutorPausedTx(ctx, tx, now, nowStr)
		if err != nil {
			return err
		}
		if paused {
			return nil
		}
		day := dailyDaySGT(now)
		used, err := dailyClaimsTx(ctx, tx, day)
		if err != nil {
			return err
		}
		if used >= s.dailyLimit() {
			return nil
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM analysis_jobs
			WHERE status=? AND lease_until IS NOT NULL AND lease_until>=?`,
			AnalysisLeased, nowStr).Scan(&active); err != nil {
			return fmt.Errorf("store: count active leases: %w", err)
		}
		if active > 0 {
			return nil // 跨 kind 全局并发 1
		}

		// 构造参数化 schema_version<=? 与 (kind=? AND deadline>=?) OR ...，拒绝一切未知 kind 或超版本任务
		var condParts []string
		args := []any{AnalysisQueued, AnalysisLeased, nowStr, maxSchemaVersion}
		for _, k := range kinds {
			condParts = append(condParts, "(kind=? AND deadline>=?)")
			args = append(args, k, fmtTime(now.Add(leases[k])))
		}
		query := `SELECT id, kind FROM analysis_jobs
			WHERE (status=? OR (status=? AND lease_until IS NOT NULL AND lease_until<?))
			  AND attempt<max_attempts
			  AND schema_version<=?
			  AND (` + strings.Join(condParts, " OR ") + `)
			ORDER BY attempt, created_at
			LIMIT 1`
		var pickedKind string
		err = tx.QueryRowContext(ctx, query, args...).Scan(&picked, &pickedKind)
		if errors.Is(err, sql.ErrNoRows) {
			picked = ""
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: pick analysis job by kind: %w", err)
		}
		pickedLease, ok := leases[pickedKind]
		if !ok {
			picked = ""
			return nil
		}
		untilStr := fmtTime(now.Add(pickedLease))
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, lease_token=?, lease_until=?, executor_id=?, executor_cred=?, attempt=attempt+1, version=version+1
			WHERE id=? AND kind=? AND schema_version<=?
			  AND (status=? OR (status=? AND lease_until IS NOT NULL AND lease_until<?))
			  AND attempt<max_attempts AND deadline>=?`,
			AnalysisLeased, token, untilStr, exec.ID, exec.Cred, picked, pickedKind, maxSchemaVersion,
			AnalysisQueued, AnalysisLeased, nowStr, untilStr)
		if err != nil {
			return fmt.Errorf("store: claim analysis job by kind: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			picked = ""
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_daily_usage (day, claims, updated_at)
			VALUES (?, 1, ?)
			ON CONFLICT(day) DO UPDATE SET claims = claims + 1, updated_at = excluded.updated_at`,
			day, nowStr); err != nil {
			return fmt.Errorf("store: increment daily claims: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if picked == "" {
		return nil, nil
	}
	return s.GetAnalysisJob(ctx, picked)
}

// ClaimAnalysisJob 原子领取一条任务：
//   - 时间在取得写锁后读取（R4）；先把已过期限的开放任务标 expired（有界）；
//   - 熔断检查（BRIEF-20261207 v2）：处于暂停且未到期（或须人工恢复）时返回 nil；
//     自动冷却到期则解除暂停继续；
//   - 每日预留预算：按 UTC+8 自然日检查当日已领取次数，达上限时返回 nil；
//   - 候选：queued，或 leased 且租约已过期；attempt < max_attempts；
//     now + lease <= deadline（Brief v2：领取只能在期限内容纳一次完整执行）。
//   - 并发 1：存在任何 lease_until >= now 的 leased 任务时不领取。
//   - 铸造新 lease_token，attempt+1，version+1，绑定 executor_id 与 executor_cred，
//     并在同一事务内原子递增当日领取预留计数（失败不退还，重启不清空）。
//
// 返回 nil, nil 表示当前没有可领取任务（或被并发 1 / 熔断 / 每日上限挡住）。
func (s *Store) ClaimAnalysisJob(ctx context.Context, exec Executor, lease time.Duration) (*AnalysisJob, error) {
	if !exec.valid() {
		return nil, errors.New("store: executor 身份或凭据指纹为空")
	}
	token, err := rules.NewID()
	if err != nil {
		return nil, fmt.Errorf("store: lease token: %w", err)
	}
	var picked string
	err = s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		untilStr := fmtTime(now.Add(lease))
		minDeadline := untilStr
		if _, err := expireBatch(ctx, tx, nowStr); err != nil {
			return err
		}
		paused, err := checkExecutorPausedTx(ctx, tx, now, nowStr)
		if err != nil {
			return err
		}
		if paused {
			return nil
		}
		day := dailyDaySGT(now)
		used, err := dailyClaimsTx(ctx, tx, day)
		if err != nil {
			return err
		}
		if used >= s.dailyLimit() {
			return nil
		}
		var active int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM analysis_jobs
			WHERE status=? AND lease_until IS NOT NULL AND lease_until>=?`,
			AnalysisLeased, nowStr).Scan(&active); err != nil {
			return fmt.Errorf("store: count active leases: %w", err)
		}
		if active > 0 {
			return nil // 并发 1
		}
		err = tx.QueryRowContext(ctx, `SELECT id FROM analysis_jobs
			WHERE (status=? OR (status=? AND lease_until IS NOT NULL AND lease_until<?))
			  AND attempt<max_attempts AND deadline>=?
			ORDER BY attempt, created_at
			LIMIT 1`,
			AnalysisQueued, AnalysisLeased, nowStr, minDeadline).Scan(&picked)
		if errors.Is(err, sql.ErrNoRows) {
			picked = ""
			return nil
		}
		if err != nil {
			return fmt.Errorf("store: pick analysis job: %w", err)
		}
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, lease_token=?, lease_until=?, executor_id=?, executor_cred=?, attempt=attempt+1, version=version+1
			WHERE id=? AND (status=? OR (status=? AND lease_until IS NOT NULL AND lease_until<?))
			  AND attempt<max_attempts AND deadline>=?`,
			AnalysisLeased, token, untilStr, exec.ID, exec.Cred, picked,
			AnalysisQueued, AnalysisLeased, nowStr, minDeadline)
		if err != nil {
			return fmt.Errorf("store: claim analysis job: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			picked = ""
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_daily_usage (day, claims, updated_at)
			VALUES (?, 1, ?)
			ON CONFLICT(day) DO UPDATE SET claims = claims + 1, updated_at = excluded.updated_at`,
			day, nowStr); err != nil {
			return fmt.Errorf("store: increment daily claims: %w", err)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if picked == "" {
		return nil, nil
	}
	return s.GetAnalysisJob(ctx, picked)
}

// expireBatch 把已过期限的开放任务标 expired，一次最多 sweepBatch 行（R3 有界）。
func expireBatch(ctx context.Context, tx *sql.Tx, nowStr string) (int64, error) {
	res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs SET status=?, version=version+1,
		last_error=CASE WHEN last_error='' THEN 'deadline passed' ELSE last_error END,
		lease_token='', lease_until=NULL
		WHERE id IN (SELECT id FROM analysis_jobs WHERE status IN (?,?) AND deadline<=? LIMIT ?)`,
		AnalysisExpired, AnalysisQueued, AnalysisLeased, nowStr, sweepBatch)
	if err != nil {
		return 0, fmt.Errorf("store: expire analysis jobs: %w", err)
	}
	n, _ := res.RowsAffected()
	return n, nil
}

// ---- 完成 / 失败 ----

// CompleteAnalysisJob 在短事务内：取锁后读时钟（R4），核对租约、执行器身份与
// 凭据指纹、版本、租约未过期、期限 → completed，并同事务插入 analysis_outbox
// PENDING（报告就绪；3B 才接投递 worker）。报告文件必须已在事务外落盘并计算摘要。
// 幂等：同租约同摘要 → nil，且不新增出站。
func (s *Store) CompleteAnalysisJob(ctx context.Context, id string, exec Executor, token string, version int,
	reportKey, reportDigest string, reportBytes int64) error {
	if reportKey == "" || reportDigest == "" {
		return errors.New("store: report key/digest 为空")
	}
	if !exec.valid() {
		return ErrAnalysisStale
	}
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		var status, curToken, curExec, curCred, curDigest, deadline string
		var curVer int
		var leaseUntil sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT status, lease_token, executor_id, executor_cred, version, deadline, lease_until, report_digest
			FROM analysis_jobs WHERE id=?`, id).
			Scan(&status, &curToken, &curExec, &curCred, &curVer, &deadline, &leaseUntil, &curDigest)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrAnalysisNotFound
		}
		if err != nil {
			return fmt.Errorf("store: read analysis job: %w", err)
		}
		if curToken != token || curExec != exec.ID || curCred != exec.Cred {
			return ErrAnalysisStale
		}
		if status == AnalysisCompleted {
			if curDigest == reportDigest {
				return nil // 幂等重放
			}
			return ErrAnalysisConflict
		}
		if status != AnalysisLeased || curVer != version {
			return ErrAnalysisStale
		}
		if !leaseUntil.Valid || leaseUntil.String < nowStr {
			return ErrAnalysisStale // 租约已过期：不得用过期租约完成
		}
		if deadline <= nowStr {
			return ErrAnalysisDeadline
		}
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=?, version=version+1, report_key=?, report_digest=?, report_bytes=?, completed_at=?, last_error=''
			WHERE id=? AND status=? AND lease_token=? AND version=?`,
			AnalysisCompleted, reportKey, reportDigest, reportBytes, nowStr,
			id, AnalysisLeased, token, version)
		if err != nil {
			return fmt.Errorf("store: complete analysis job: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}
		obID, err := rules.NewID()
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO analysis_outbox (id, job_id, report_digest, created_at, status)
			VALUES (?,?,?,?,?)`, obID, id, reportDigest, nowStr, rules.EventPending); err != nil {
			return fmt.Errorf("store: insert analysis outbox: %w", err)
		}
		return nil
	})
}

// FailAnalysisJob 由执行器上报本次尝试失败（等价于 transient，保留兼容）。
func (s *Store) FailAnalysisJob(ctx context.Context, id string, exec Executor, token string, version int, reason string) error {
	return s.FailAnalysisJobWithKind(ctx, id, exec, token, version, reason, "", 0)
}

// DefaultDailyClaimLimit 是 M1 每日领取预留硬上限（BRIEF-20261207 v2 §2.1-E）。
const DefaultDailyClaimLimit = 10

var sgtZone = time.FixedZone("SGT", 8*3600)

func dailyDaySGT(now time.Time) string {
	return now.In(sgtZone).Format("2006-01-02")
}

// SetDailyClaimLimit 覆盖每日领取预留上限（仅用于压测/单元测试）。
func (s *Store) SetDailyClaimLimit(limit int) { s.dailyClaimLimit = limit }

func (s *Store) dailyLimit() int {
	if s.dailyClaimLimit > 0 {
		return s.dailyClaimLimit
	}
	return DefaultDailyClaimLimit
}

// AnalysisExecutorState 是管理端可见的执行器熔断与每日预算快照。
type AnalysisExecutorState struct {
	Paused               bool       `json:"paused"`
	PauseReason          string     `json:"pause_reason,omitempty"`
	PausedAt             *time.Time `json:"paused_at,omitempty"`
	ResumeAfter          *time.Time `json:"resume_after,omitempty"`
	RequiresManualResume bool       `json:"requires_manual_resume"`
	LastError            string     `json:"last_error,omitempty"`
	DailyDay             string     `json:"daily_day"`
	DailyClaimsUsed      int        `json:"daily_claims_used"`
	DailyClaimsLimit     int        `json:"daily_claims_limit"`
}

func checkExecutorPausedTx(ctx context.Context, tx *sql.Tx, now time.Time, nowStr string) (bool, error) {
	var paused, manual int
	var resumeAfter sql.NullString
	err := tx.QueryRowContext(ctx, `SELECT paused, requires_manual_resume, resume_after
		FROM analysis_executor_state WHERE id=1`).Scan(&paused, &manual, &resumeAfter)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("store: read executor state: %w", err)
	}
	if paused == 0 {
		return false, nil
	}
	if manual == 0 && resumeAfter.Valid {
		t, err := parseTime(resumeAfter.String)
		if err == nil && !now.Before(t) {
			if _, err := tx.ExecContext(ctx, `UPDATE analysis_executor_state
				SET paused=0, pause_reason='', resume_after=NULL, requires_manual_resume=0, updated_at=?
				WHERE id=1`, nowStr); err != nil {
				return false, fmt.Errorf("store: auto-resume executor state: %w", err)
			}
			return false, nil
		}
	}
	return true, nil
}

func dailyClaimsTx(ctx context.Context, tx *sql.Tx, day string) (int, error) {
	var claims int
	err := tx.QueryRowContext(ctx, `SELECT claims FROM analysis_daily_usage WHERE day=?`, day).Scan(&claims)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("store: read daily claims: %w", err)
	}
	return claims, nil
}

// FailAnalysisJobWithKind 支持 M1 结构化错误分类与同事务持久熔断（兼容原签名）。
func (s *Store) FailAnalysisJobWithKind(ctx context.Context, id string, exec Executor, token string, version int, reason, errorKind string, cooldown time.Duration) error {
	_, _, err := s.FailAnalysisJobWithKindReport(ctx, id, exec, token, version, reason, errorKind, cooldown)
	return err
}

// FailAnalysisJobWithKindReport 在同事务完成失败回写与持久熔断，并报告本次是否
// 实际触发了新的熔断状态转变（用于上层去重发送 best-effort 运维告警，R3）。
func (s *Store) FailAnalysisJobWithKindReport(ctx context.Context, id string, exec Executor, token string, version int, reason, errorKind string, cooldown time.Duration) (tripped bool, resumeAt *time.Time, err error) {
	reason = truncateErr(reason)
	if reason == "" {
		reason = "executor reported failure"
	}
	if !exec.valid() {
		return false, nil, ErrAnalysisStale
	}
	tripBreaker := errorKind == "quota_exhausted" || errorKind == "auth_expired"
	err = s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		now := s.clock()
		nowStr := fmtTime(now)
		var res sql.Result
		var err error
		if tripBreaker {
			res, err = tx.ExecContext(ctx, `UPDATE analysis_jobs
				SET status=?, version=version+1, last_error=?, lease_token='', lease_until=NULL
				WHERE id=? AND status=? AND lease_token=? AND executor_id=? AND executor_cred=? AND version=?
				  AND lease_until IS NOT NULL AND lease_until>=? AND deadline>?`,
				AnalysisFailed, reason, id, AnalysisLeased, token, exec.ID, exec.Cred, version, nowStr, nowStr)
		} else {
			res, err = tx.ExecContext(ctx, `UPDATE analysis_jobs
				SET status=CASE WHEN attempt<max_attempts THEN ? ELSE ? END,
				    version=version+1, last_error=?, lease_token='', lease_until=NULL
				WHERE id=? AND status=? AND lease_token=? AND executor_id=? AND executor_cred=? AND version=?
				  AND lease_until IS NOT NULL AND lease_until>=? AND deadline>?`,
				AnalysisQueued, AnalysisFailed, reason, id, AnalysisLeased, token, exec.ID, exec.Cred, version, nowStr, nowStr)
		}
		if err != nil {
			return fmt.Errorf("store: fail analysis job: %w", err)
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return ErrAnalysisStale
		}
		if !tripBreaker {
			return nil
		}
		// 读取先前熔断状态，仅在非暂停 → 暂停 或原因变更时标记 tripped=true（防刷屏）
		var prevPaused int
		var prevReason string
		qErr := tx.QueryRowContext(ctx, `SELECT paused, pause_reason FROM analysis_executor_state WHERE id=1`).Scan(&prevPaused, &prevReason)
		if errors.Is(qErr, sql.ErrNoRows) || prevPaused == 0 || prevReason != errorKind {
			tripped = true
		}
		manual := 1
		var resumeAfter any = nil
		if errorKind == "quota_exhausted" && cooldown > 0 {
			manual = 0
			t := now.Add(cooldown)
			resumeAt = &t
			resumeAfter = fmtTime(t)
		}
		_, err = tx.ExecContext(ctx, `INSERT INTO analysis_executor_state
			(id, paused, pause_reason, paused_at, resume_after, requires_manual_resume, last_error, updated_at)
			VALUES (1, 1, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				paused=1, pause_reason=excluded.pause_reason, paused_at=excluded.paused_at,
				resume_after=excluded.resume_after, requires_manual_resume=excluded.requires_manual_resume,
				last_error=excluded.last_error, updated_at=excluded.updated_at`,
			errorKind, nowStr, resumeAfter, manual, reason, nowStr)
		if err != nil {
			return fmt.Errorf("store: persist executor circuit breaker: %w", err)
		}
		return nil
	})
	return tripped, resumeAt, err
}

// ResumeAnalysisExecutor 由管理端显式解除熔断；绝不重置当日已用领取计数。
func (s *Store) ResumeAnalysisExecutor(ctx context.Context, reason string) error {
	reason = truncateErr(reason)
	return s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		_, err := tx.ExecContext(ctx, `INSERT INTO analysis_executor_state
			(id, paused, pause_reason, paused_at, resume_after, requires_manual_resume, last_error, updated_at)
			VALUES (1, 0, '', NULL, NULL, 0, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				paused=0, pause_reason='', resume_after=NULL, requires_manual_resume=0,
				last_error=excluded.last_error, updated_at=excluded.updated_at`,
			reason, nowStr)
		if err != nil {
			return fmt.Errorf("store: resume executor: %w", err)
		}
		return nil
	})
}

// GetAnalysisExecutorState 返回当前执行器熔断状态与当日领取预留使用情况。
func (s *Store) GetAnalysisExecutorState(ctx context.Context) (AnalysisExecutorState, error) {
	now := s.clock()
	day := dailyDaySGT(now)
	out := AnalysisExecutorState{
		DailyDay:         day,
		DailyClaimsLimit: s.dailyLimit(),
	}
	ctx, cancel := context.WithTimeout(ctx, s.analysisTxTimeout)
	defer cancel()
	var paused, manual int
	var reason, lastErr string
	var pausedAt, resumeAfter sql.NullString
	err := s.adb.QueryRowContext(ctx, `SELECT paused, pause_reason, paused_at, resume_after, requires_manual_resume, last_error
		FROM analysis_executor_state WHERE id=1`).Scan(&paused, &reason, &pausedAt, &resumeAfter, &manual, &lastErr)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if isBusy(err) || errors.Is(err, context.DeadlineExceeded) {
			return out, ErrAnalysisBusy
		}
		return out, fmt.Errorf("store: read executor state: %w", err)
	}
	if err == nil {
		out.Paused = paused == 1
		out.PauseReason = reason
		out.RequiresManualResume = manual == 1
		out.LastError = lastErr
		if pausedAt.Valid {
			if t, perr := parseTime(pausedAt.String); perr == nil {
				out.PausedAt = &t
			}
		}
		if resumeAfter.Valid {
			if t, perr := parseTime(resumeAfter.String); perr == nil {
				out.ResumeAfter = &t
				// 自动冷却已到期 → 对外如实报告不再暂停
				if out.Paused && !out.RequiresManualResume && !now.Before(t) {
					out.Paused = false
					out.PauseReason = ""
					out.ResumeAfter = nil
				}
			}
		}
	}
	var claims int
	err = s.adb.QueryRowContext(ctx, `SELECT claims FROM analysis_daily_usage WHERE day=?`, day).Scan(&claims)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		if isBusy(err) || errors.Is(err, context.DeadlineExceeded) {
			return out, ErrAnalysisBusy
		}
		return out, fmt.Errorf("store: read daily claims: %w", err)
	}
	out.DailyClaimsUsed = claims
	return out, nil
}

// RevokeForeignLeases 把不属于当前执行器凭据的 leased 行立即撤销（R2：凭据
// 轮换/身份切换后，旧执行器持有的租约在新身份启用前作废）。attempt 保留；
// 有剩余次数 → queued，否则 → failed。返回撤销行数。
func (s *Store) RevokeForeignLeases(ctx context.Context, current Executor) (int64, error) {
	var n int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs
			SET status=CASE WHEN attempt<max_attempts THEN ? ELSE ? END,
			    version=version+1, last_error='lease revoked: executor credential rotated',
			    lease_token='', lease_until=NULL
			WHERE id IN (SELECT id FROM analysis_jobs
			             WHERE status=? AND NOT (executor_id=? AND executor_cred=?) LIMIT ?)`,
			AnalysisQueued, AnalysisFailed, AnalysisLeased, current.ID, current.Cred, sweepBatch)
		if err != nil {
			return fmt.Errorf("store: revoke foreign leases: %w", err)
		}
		n, _ = res.RowsAffected()
		return nil
	})
	return n, err
}

// ExpireAnalysisJobs 周期清扫（有界）：期限已过的开放任务 → expired；租约过期
// 且次数耗尽的 leased → failed。返回本次改动行数。
func (s *Store) ExpireAnalysisJobs(ctx context.Context) (int64, error) {
	var n int64
	err := s.analysisTx(ctx, func(ctx context.Context, tx *sql.Tx) error {
		nowStr := fmtTime(s.clock())
		a, err := expireBatch(ctx, tx, nowStr)
		if err != nil {
			return err
		}
		res, err := tx.ExecContext(ctx, `UPDATE analysis_jobs SET status=?, version=version+1,
			last_error='lease expired; attempts exhausted', lease_token='', lease_until=NULL
			WHERE id IN (SELECT id FROM analysis_jobs
			             WHERE status=? AND lease_until IS NOT NULL AND lease_until<? AND attempt>=max_attempts LIMIT ?)`,
			AnalysisFailed, AnalysisLeased, nowStr, sweepBatch)
		if err != nil {
			return fmt.Errorf("store: fail exhausted: %w", err)
		}
		b, _ := res.RowsAffected()
		n = a + b
		return nil
	})
	return n, err
}

// ---- 读取 ----

const analysisJobCols = `id, kind, market, code, trading_date, schema_version, prompt_version, status,
	version, attempt, max_attempts, created_at, as_of, deadline, input_key, input_digest, input_bytes,
	lease_token, lease_until, executor_id, executor_cred, last_error, report_key, report_digest, report_bytes,
	completed_at, origin_job_id`

// GetAnalysisJob 读取单条任务（含 lease_token/凭据指纹，仅服务层内部使用；对外视图已剥离）。
func (s *Store) GetAnalysisJob(ctx context.Context, id string) (*AnalysisJob, error) {
	row := s.adb.QueryRowContext(ctx, `SELECT `+analysisJobCols+` FROM analysis_jobs WHERE id=?`, id)
	j, err := scanAnalysisJob(row)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrAnalysisNotFound
	}
	return j, err
}

// ListAnalysisJobs 按创建时间倒序列出最近 limit 条。
func (s *Store) ListAnalysisJobs(ctx context.Context, limit int) ([]AnalysisJob, error) {
	if limit <= 0 || limit > 500 {
		limit = 100
	}
	rows, err := s.adb.QueryContext(ctx, `SELECT `+analysisJobCols+` FROM analysis_jobs
		ORDER BY created_at DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("store: list analysis jobs: %w", err)
	}
	defer rows.Close()
	out := []AnalysisJob{}
	for rows.Next() {
		j, err := scanAnalysisJob(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, *j)
	}
	return out, rows.Err()
}

// AnalysisOutboxOpenCount 返回报告就绪出站的非终态计数（回滚排空检查）。
func (s *Store) AnalysisOutboxOpenCount(ctx context.Context) (pending, sending, blocked int, err error) {
	err = s.adb.QueryRowContext(ctx, `SELECT
		COALESCE(SUM(CASE WHEN status='PENDING' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='SENDING' THEN 1 ELSE 0 END),0),
		COALESCE(SUM(CASE WHEN status='BLOCKED' THEN 1 ELSE 0 END),0)
		FROM analysis_outbox`).Scan(&pending, &sending, &blocked)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("store: analysis outbox counts: %w", err)
	}
	return pending, sending, blocked, nil
}

func scanAnalysisJob(row rowScanner) (*AnalysisJob, error) {
	var j AnalysisJob
	var tradingDate, leaseUntil, completedAt sql.NullString
	var createdAt, asOf, deadline string
	if err := row.Scan(&j.ID, &j.Kind, &j.Market, &j.Code, &tradingDate, &j.SchemaVersion, &j.PromptVersion,
		&j.Status, &j.Version, &j.Attempt, &j.MaxAttempts, &createdAt, &asOf, &deadline, &j.InputKey,
		&j.InputDigest, &j.InputBytes, &j.LeaseToken, &leaseUntil, &j.ExecutorID, &j.ExecutorCred, &j.LastError,
		&j.ReportKey, &j.ReportDigest, &j.ReportBytes, &completedAt, &j.OriginJobID); err != nil {
		return nil, err
	}
	var err error
	if j.CreatedAt, err = parseTime(createdAt); err != nil {
		return nil, fmt.Errorf("store: analysis %s created_at %w", j.ID, err)
	}
	if j.AsOf, err = parseTime(asOf); err != nil {
		return nil, fmt.Errorf("store: analysis %s as_of %w", j.ID, err)
	}
	if j.Deadline, err = parseTime(deadline); err != nil {
		return nil, fmt.Errorf("store: analysis %s deadline %w", j.ID, err)
	}
	if tradingDate.Valid {
		j.TradingDate = tradingDate.String
	}
	if leaseUntil.Valid {
		t, err := parseTime(leaseUntil.String)
		if err != nil {
			return nil, fmt.Errorf("store: analysis %s lease_until %w", j.ID, err)
		}
		j.LeaseUntil = &t
	}
	if completedAt.Valid {
		t, err := parseTime(completedAt.String)
		if err != nil {
			return nil, fmt.Errorf("store: analysis %s completed_at %w", j.ID, err)
		}
		j.CompletedAt = &t
	}
	return &j, nil
}

// fmtTime 用**定宽** UTC 布局（固定 9 位小数 + 'Z'）：SQL 里对 deadline /
// lease_until 做的是字符串比较，RFC3339Nano 会裁掉尾零导致 "05Z" > "05.1Z"
// 的字典序错误；定宽布局保证字典序 == 时间序。parseTime 仍可解析。
func fmtTime(t time.Time) string { return t.UTC().Format("2006-01-02T15:04:05.000000000Z") }
