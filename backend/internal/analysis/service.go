package analysis

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/market"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

const (
	outboxBatchPerTick = 5
	outboxSendTimeout  = 10 * time.Second
)

// Service 是 3A/M2/M4B 的唯一领取/完成权威：REST 与文件 inbox 都经过它。
type Service struct {
	log   *slog.Logger
	st    *store.Store
	files *Files
	now   func() time.Time

	notifyMu sync.RWMutex
	notifier notify.Notifier

	schemaMu              sync.RWMutex
	baselineSchemaVersion int

	// v3FenceMu 串行化 PrepareM5Rollback 与 CreateDailyBaselineV3 入队提交（回应 F1）：
	// 确保回滚期间既不会让更早进入采集阶段的在途 v3 请求迟到入队，也不会在显式恢复前放行新 v3 请求。
	v3FenceMu    sync.Mutex
	v3Epoch      uint64
	v3RolledBack bool
	v3NextCancel uint64
	v3Inflight   map[uint64]context.CancelFunc

	// completeLocks 按任务 ID 条带化串行「发布文件 → 短事务 → 清理」三步
	//（Codex 复审 R1）：同一任务的并发提交在进程内排队，清理时不可能有另一个
	// 同任务提交正处于"文件已写、库未提交"的窗口。这是应用层互斥，SQLite 写锁
	// 仍只在短事务内持有，不跨文件 I/O。REST 与 inbox 都走 Complete，共用它。
	completeLocks [64]sync.Mutex
}

func (s *Service) taskLock(taskID string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(taskID))
	return &s.completeLocks[h.Sum32()%uint32(len(s.completeLocks))]
}

func NewService(log *slog.Logger, st *store.Store, files *Files) *Service {
	if log == nil {
		log = slog.Default()
	}
	return &Service{
		log:                   log,
		st:                    st,
		files:                 files,
		now:                   time.Now,
		baselineSchemaVersion: SchemaVersion,
		v3Epoch:               1,
		v3Inflight:            make(map[uint64]context.CancelFunc),
	}
}

// ErrM5RolledBack 表示已执行 M5->M4B 回滚且尚未显式重新启用 v3（拦截在途与新发起的 v3 建单）。
var ErrM5RolledBack = errors.New("analysis: M5 schema_version=3 已回退，拒绝入队 v3 任务")

// SetDefaultBaselineSchemaVersion 设置未显式指定 schema_version 时 daily_baseline 的默认契约版本（1、2 或 3）。
// 当显式设置为 3 时同步解除 M5 回退围栏并推进 v3Epoch。
func (s *Service) SetDefaultBaselineSchemaVersion(ver int) error {
	if ver != SchemaVersion && ver != SchemaVersionV2 && ver != SchemaVersionV3 {
		return fmt.Errorf("不支持的 baseline schema_version=%d", ver)
	}
	if ver == SchemaVersionV3 {
		s.v3FenceMu.Lock()
		s.v3RolledBack = false
		s.v3Epoch++
		s.v3FenceMu.Unlock()
	}
	s.schemaMu.Lock()
	s.baselineSchemaVersion = ver
	s.schemaMu.Unlock()
	return nil
}

// BeginBaselineV3Request 在进入耗时的 research/market 采集前获取当前 v3 提交世代并注册可取消句柄：
// 若当前处于 M5 回退态则立即返回 ErrM5RolledBack；若采集期间发生 PrepareM5Rollback，将立即触发 cancel 并在入队前再次拦截。
func (s *Service) BeginBaselineV3Request(cancel context.CancelFunc) (uint64, func(), error) {
	s.v3FenceMu.Lock()
	defer s.v3FenceMu.Unlock()
	if s.v3RolledBack {
		return 0, func() {}, ErrM5RolledBack
	}
	epoch := s.v3Epoch
	var cid uint64
	if cancel != nil {
		s.v3NextCancel++
		cid = s.v3NextCancel
		s.v3Inflight[cid] = cancel
	}
	unreg := func() {
		if cid == 0 {
			return
		}
		s.v3FenceMu.Lock()
		delete(s.v3Inflight, cid)
		s.v3FenceMu.Unlock()
	}
	return epoch, unreg, nil
}

func (s *Service) DefaultBaselineSchemaVersion() int {
	s.schemaMu.RLock()
	defer s.schemaMu.RUnlock()
	if s.baselineSchemaVersion == SchemaVersionV3 {
		return SchemaVersionV3
	}
	if s.baselineSchemaVersion == SchemaVersionV2 {
		return SchemaVersionV2
	}
	return SchemaVersion
}

// SetClock 仅测试用（假时钟验证期限与租约边界）。同时注入到 store，使事务内
// 取锁后的期限判定与服务层用同一时钟。
func (s *Service) SetClock(now func() time.Time) {
	s.now = now
	s.st.SetClock(now)
}

// SetNotifier 注入报告就绪与熔断告警通道（Noop 或 nil 时静默保持未配置态）。
func (s *Service) SetNotifier(n notify.Notifier) {
	s.notifyMu.Lock()
	s.notifier = n
	s.notifyMu.Unlock()
}

func (s *Service) getNotifier() notify.Notifier {
	s.notifyMu.RLock()
	defer s.notifyMu.RUnlock()
	return s.notifier
}

// Executor 是执行器身份（配置 ID + 凭据指纹）。见 NewExecutor。
type Executor = store.Executor

// NewExecutor 由配置 ID 与 token 派生身份：Cred = sha256(token) 前 16 hex。
// token 不落库、不进日志；只有指纹绑定到任务行，轮换即失效旧租约（R2）。
func NewExecutor(id, token string) Executor {
	if id == "" || token == "" {
		return Executor{}
	}
	return Executor{ID: id, Cred: Digest([]byte(token))[:16]}
}

// Files 暴露文件层（importer / 验收工具用）。
func (s *Service) Files() *Files { return s.files }

// Store 暴露 store（server 读取统计用）。
func (s *Service) Store() *store.Store { return s.st }

// ---- 创建 ----

// CreateDailyReport 创建一条手动 daily_report 任务。deadlineIn 为相对期限
// （3A 不依赖交易日历）。quote 为 nil 时 missingReason 必填，让模型如实降级。
//
// 顺序：校验 → 写输入文件（事务外）→ 短事务插入元数据。事务失败则删除刚写
// 的文件，不留孤儿。
func (s *Service) CreateDailyReport(ctx context.Context, code string, deadlineIn time.Duration,
	quote *PublicQuote, missingReason string) (*store.AnalysisJob, error) {
	code, err := ValidateCode(code)
	if err != nil {
		return nil, err
	}
	if deadlineIn <= 0 {
		deadlineIn = DefaultDeadline
	}
	if deadlineIn > MaxDeadline {
		return nil, fmt.Errorf("相对期限不得超过 %s", MaxDeadline)
	}
	if deadlineIn < LeaseDuration {
		return nil, fmt.Errorf("相对期限至少 %s（一次完整执行）", LeaseDuration)
	}
	if quote == nil && missingReason == "" {
		return nil, errors.New("无行情时必须给出 quote_missing_reason")
	}
	id, err := NewUUID()
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	p := Payload{
		SchemaVersion:      SchemaVersion,
		TaskID:             id,
		Kind:               KindDailyReport,
		Market:             "US",
		Code:               code,
		AsOf:               now,
		Deadline:           now.Add(deadlineIn),
		PromptVersion:      PromptVersion,
		Quote:              quote,
		QuoteMissingReason: missingReason,
	}
	if quote != nil {
		p.QuoteMissingReason = ""
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	key, err := InputKey(id)
	if err != nil {
		return nil, err
	}
	digest, size, err := s.files.Write(key, raw, MaxInputBytes)
	if err != nil {
		return nil, err
	}
	job := store.AnalysisJob{
		ID: id, Kind: KindDailyReport, Market: "US", Code: code,
		SchemaVersion: SchemaVersion, PromptVersion: PromptVersion,
		MaxAttempts: MaxAttempts, CreatedAt: now, AsOf: now, Deadline: p.Deadline,
		InputKey: key, InputDigest: digest, InputBytes: size,
	}
	if err := s.checkMetaSize(job); err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}
	if err := s.st.CreateAnalysisJob(ctx, job); err != nil {
		_ = s.files.Remove(key) // 事务失败：不留孤儿输入文件
		return nil, err
	}
	s.log.Info("analysis: task created", "id", id, "code", code, "deadline", p.Deadline)
	return s.st.GetAnalysisJob(ctx, id)
}

// HasDailyBaseline 前置查重：在调用有 30s 节流的 research.Build 之前检查同日组合任务（R2）。
func (s *Service) HasDailyBaseline(ctx context.Context, tradingDate string) (bool, error) {
	td, err := ValidateTradingDate(tradingDate)
	if err != nil {
		return false, err
	}
	if td == "" {
		return false, nil
	}
	return s.st.HasDailyAnalysisJob(ctx, "US", td, KindDailyBaseline, BaselineCode)
}

// CreateDailyBaseline 创建一条无外部市场上下文的 daily_baseline（保留向后兼容）。
func (s *Service) CreateDailyBaseline(ctx context.Context, tradingDate string, deadlineIn time.Duration,
	snap BaselineSnapshot) (*store.AnalysisJob, error) {
	return s.CreateDailyBaselineWithMarket(ctx, tradingDate, deadlineIn, snap, nil)
}

// CreateDailyBaselineWithMarket 创建一条盘前组合研判任务（按 DefaultBaselineSchemaVersion 选择 v1 或 v2）。
func (s *Service) CreateDailyBaselineWithMarket(ctx context.Context, tradingDate string, deadlineIn time.Duration,
	snap BaselineSnapshot, mkt *market.Snapshot) (*store.AnalysisJob, error) {
	return s.CreateDailyBaselineWithSchema(ctx, tradingDate, deadlineIn, snap, mkt, s.DefaultBaselineSchemaVersion())
}

// CreateDailyBaselineWithSchema 创建一条指定 schemaVersion（1=M3/M4A，2=M4B，3=M5 自选信号看板）的盘前组合研判任务。
func (s *Service) CreateDailyBaselineWithSchema(ctx context.Context, tradingDate string, deadlineIn time.Duration,
	snap BaselineSnapshot, mkt *market.Snapshot, schemaVer int) (*store.AnalysisJob, error) {
	return s.CreateDailyBaselineWithSchemaAndEpoch(ctx, tradingDate, deadlineIn, snap, mkt, schemaVer, 0)
}

// CreateDailyBaselineWithSchemaAndEpoch 在指定 v3 围栏世代下创建 daily_baseline 任务（F1 防跨越回滚边界迟到入队）。
func (s *Service) CreateDailyBaselineWithSchemaAndEpoch(ctx context.Context, tradingDate string, deadlineIn time.Duration,
	snap BaselineSnapshot, mkt *market.Snapshot, schemaVer int, expectedV3Epoch uint64) (*store.AnalysisJob, error) {
	if schemaVer == 0 {
		schemaVer = s.DefaultBaselineSchemaVersion()
	}
	if schemaVer == SchemaVersionV3 {
		return s.CreateDailyBaselineV3WithEpoch(ctx, tradingDate, deadlineIn, snap, mkt, expectedV3Epoch)
	}
	if schemaVer != SchemaVersion && schemaVer != SchemaVersionV2 {
		return nil, fmt.Errorf("schema_version 必须为 1、2 或 3")
	}
	td, err := ValidateTradingDate(tradingDate)
	if err != nil {
		return nil, err
	}
	if deadlineIn <= 0 {
		deadlineIn = DefaultDeadline
	}
	if deadlineIn > MaxDeadline {
		return nil, fmt.Errorf("相对期限不得超过 %s", MaxDeadline)
	}
	if deadlineIn < BaselineLeaseDuration {
		return nil, fmt.Errorf("daily_baseline 相对期限至少 %s（一次完整执行）", BaselineLeaseDuration)
	}
	id, err := NewUUID()
	if err != nil {
		return nil, err
	}
	now := s.now().UTC()
	promptVer := BaselinePromptVersion
	var histMem *HistoricalMemoryContext
	if schemaVer == SchemaVersionV2 {
		promptVer = BaselinePromptVersionV4
		hm, herr := s.BuildHistoricalMemoryContext(ctx)
		if herr != nil {
			return nil, fmt.Errorf("构建历史记忆上下文失败: %w", herr)
		}
		histMem = hm
	}
	p := BaselinePayload{
		SchemaVersion:    schemaVer,
		TaskID:           id,
		Kind:             KindDailyBaseline,
		Market:           "US",
		Code:             BaselineCode,
		TradingDate:      td,
		AsOf:             now,
		Deadline:         now.Add(deadlineIn),
		PromptVersion:    promptVer,
		Portfolio:        snap,
		MarketContext:    mkt,
		HistoricalMemory: histMem,
	}
	raw, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return nil, err
	}
	key, err := InputKey(id)
	if err != nil {
		return nil, err
	}
	digest, size, err := s.files.Write(key, raw, MaxInputBytes)
	if err != nil {
		return nil, err
	}
	job := store.AnalysisJob{
		ID: id, Kind: KindDailyBaseline, Market: "US", Code: BaselineCode,
		TradingDate: td, SchemaVersion: schemaVer, PromptVersion: promptVer,
		MaxAttempts: MaxAttempts, CreatedAt: now, AsOf: now, Deadline: p.Deadline,
		InputKey: key, InputDigest: digest, InputBytes: size,
	}
	if err := s.checkMetaSize(job); err != nil {
		_ = s.files.Remove(key)
		return nil, err
	}
	if err := s.st.CreateAnalysisJob(ctx, job); err != nil {
		_ = s.files.Remove(key) // 并发唯一键冲突或写入失败：不留孤儿输入文件
		return nil, err
	}
	s.log.Info("analysis: baseline task created", "id", id, "schema_version", schemaVer, "trading_date", td, "items", len(snap.Items), "has_market", mkt != nil, "deadline", p.Deadline)
	return s.st.GetAnalysisJob(ctx, id)
}

// checkMetaSize 自检单条元数据序列化 ≤ 4 KiB（Brief v2 §5）。
func (s *Service) checkMetaSize(j store.AnalysisJob) error {
	raw, err := json.Marshal(j)
	if err != nil {
		return err
	}
	if len(raw) > MaxMetaBytes {
		return fmt.Errorf("元数据 %d 字节超过 %d 上限", len(raw), MaxMetaBytes)
	}
	return nil
}

// ---- 领取 ----

// ClaimResponse 是领取成功的响应：元数据 + 租约 + 内联载荷（≤ 1 MiB）。
type ClaimResponse struct {
	Task       store.AnalysisJob `json:"task"`
	LeaseToken string            `json:"lease_token"`
	LeaseUntil time.Time         `json:"lease_until"`
	Version    int               `json:"version"`
	Payload    json.RawMessage   `json:"payload"`
}

// Claim 原子领取一条兼容 v1 的已知 kind 任务（未声明能力的旧执行器默认仅领取 schema_version <= 1 且不含 closing_eval，见 D4）。
func (s *Service) Claim(ctx context.Context, exec Executor) (*ClaimResponse, error) {
	return s.ClaimWithCaps(ctx, exec, nil)
}

// ClaimWithCaps 按执行器能力声明（max_schema_version + supported_kinds）原子领取兼容任务。
func (s *Service) ClaimWithCaps(ctx context.Context, exec Executor, req *ClaimRequest) (*ClaimResponse, error) {
	maxSchema, leases, err := NormalizeClaimCaps(req)
	if err != nil {
		return nil, err
	}
	job, err := s.st.ClaimAnalysisJobWithCaps(ctx, exec, maxSchema, leases)
	if err != nil || job == nil {
		return nil, err
	}
	raw, err := s.files.Read(job.InputKey, job.InputDigest, MaxInputBytes)
	if err != nil {
		s.log.Error("analysis: 输入文件不可用，标记本次尝试失败", "id", job.ID, "err", err)
		_ = s.st.FailAnalysisJob(ctx, job.ID, exec, job.LeaseToken, job.Version, "input file unavailable: "+err.Error())
		return nil, fmt.Errorf("输入文件不可用: %w", err)
	}
	return &ClaimResponse{
		Task:       *job,
		LeaseToken: job.LeaseToken,
		LeaseUntil: *job.LeaseUntil,
		Version:    job.Version,
		Payload:    raw,
	}, nil
}

// PayloadFor 供文件/分步适配器在当前租约内重新读取载荷。身份与凭据指纹都必须匹配。
func (s *Service) PayloadFor(ctx context.Context, taskID string, exec Executor, leaseToken string) ([]byte, error) {
	job, err := s.st.GetAnalysisJob(ctx, taskID)
	if err != nil {
		return nil, err
	}
	if job.Status != store.AnalysisLeased || job.LeaseToken != leaseToken ||
		job.ExecutorID != exec.ID || job.ExecutorCred != exec.Cred ||
		job.LeaseUntil == nil || s.now().After(*job.LeaseUntil) {
		return nil, store.ErrAnalysisStale
	}
	return s.files.Read(job.InputKey, job.InputDigest, MaxInputBytes)
}

// ---- 完成 / 失败 ----

// Complete 是 REST 与文件 inbox 共用的唯一校验器（R1 两轮修订后）：
//  1. schema/report 结构校验，正文 ≤ 256 KiB（锁外）；
//  2. **按任务串行**以下三步（进程内条带锁，不持 SQLite 写锁跨文件 I/O）：
//     a. 预检（非权威）：租约/身份/凭据/版本明显不符即拒，不写文件；
//     b. 把报告写成 (task, lease, digest) 文件：不同内容不同文件；同内容同文件，
//     且因串行化不会出现并发同键改名；
//     c. 短事务（取锁后读时钟）核对并提交指针 + 报告就绪出站；
//     d. 事务拒绝 → 只删**本次新写**且库确认未引用的文件；库读失败或忙/超时
//     一律保留（不确定就不删）。
//
// 串行化保证：清理发生时，同一任务不可能有另一个提交处于"文件已写、库未提交"
// 的窗口，所以"库未引用"是可信的。
func (s *Service) Complete(ctx context.Context, exec Executor, req CompleteRequest) (*store.AnalysisJob, error) {
	if req.TaskID == "" || req.LeaseToken == "" {
		return nil, errors.New("task_id / lease_token 为必填")
	}
	if req.SchemaVersion != SchemaVersion && req.SchemaVersion != SchemaVersionV2 && req.SchemaVersion != SchemaVersionV3 {
		return nil, fmt.Errorf("schema_version 必须为 1、2 或 3")
	}

	var raw []byte
	var err error
	switch req.SchemaVersion {
	case SchemaVersion:
		if err := ValidateReport(req.Report); err != nil {
			return nil, fmt.Errorf("report 非法: %w", err)
		}
		raw, err = json.MarshalIndent(req.Report, "", "  ")
	case SchemaVersionV2:
		if req.ReportV2 == nil {
			return nil, errors.New("schema_version=2 必须提供 v2 report 负载")
		}
		if err := ValidateReportV2(*req.ReportV2); err != nil {
			return nil, fmt.Errorf("report 非法: %w", err)
		}
		raw, err = json.MarshalIndent(*req.ReportV2, "", "  ")
	case SchemaVersionV3:
		if req.ReportV3 == nil {
			return nil, errors.New("schema_version=3 必须提供 v3 report 负载")
		}
		if err := ValidateReportV3(*req.ReportV3); err != nil {
			return nil, fmt.Errorf("report 非法: %w", err)
		}
		raw, err = json.MarshalIndent(*req.ReportV3, "", "  ")
	}
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxResultBytes {
		return nil, ErrTooLarge
	}
	digest := Digest(raw)
	key, err := ReportKey(req.TaskID, req.LeaseToken, digest)
	if err != nil {
		return nil, err
	}

	mu := s.taskLock(req.TaskID)
	mu.Lock()
	defer mu.Unlock()

	// a. 预检（非权威；权威判定在事务内）
	job, err := s.st.GetAnalysisJob(ctx, req.TaskID)
	if err != nil {
		return nil, err
	}
	if job.LeaseToken != req.LeaseToken || job.ExecutorID != exec.ID || job.ExecutorCred != exec.Cred {
		return nil, store.ErrAnalysisStale
	}
	if job.SchemaVersion != req.SchemaVersion {
		return nil, fmt.Errorf("schema_version=%d 与任务期望版本 %d 不匹配", req.SchemaVersion, job.SchemaVersion)
	}
	if job.Status == store.AnalysisCompleted {
		// 已完成：同摘要（或 v3 经确定性 Clamping 后的落盘摘要）幂等成功，不同摘要冲突——都不需要再写文件
		if job.ReportDigest == digest {
			return job, nil
		}
		if req.SchemaVersion == SchemaVersionV3 && req.ReportV3 != nil {
			if _, _, _, _, clampedReplay, rerr := s.extractM5FromV3Completion(ctx, job, *req.ReportV3); rerr == nil {
				if bReplay, merr := json.MarshalIndent(clampedReplay, "", "  "); merr == nil && job.ReportDigest == Digest(bReplay) {
					return job, nil
				}
			}
		}
		return nil, store.ErrAnalysisConflict
	}
	if job.Status != store.AnalysisLeased || job.Version != req.Version {
		return nil, store.ErrAnalysisStale
	}

	// a2. 若为 v2 或 v3 契约，在写报告文件与开启事务前读取输入载荷并完成弃权门禁 / 服务端六态 Clamping + 论点/预测/快照抽取
	var (
		theses      []store.ResearchThesis
		forecasts   []store.ResearchForecast
		invalidated map[string]string
		lessons     []store.ResearchLesson
		snapshots   []store.WatchlistSignalSnapshot
	)
	if req.SchemaVersion == SchemaVersionV2 {
		var merr error
		theses, forecasts, invalidated, lessons, merr = s.extractMemoryFromV2Completion(ctx, job, *req.ReportV2)
		if merr != nil {
			return nil, fmt.Errorf("v2 记忆抽取校验失败: %w", merr)
		}
	} else if req.SchemaVersion == SchemaVersionV3 {
		var merr error
		var clamped ReportV3
		theses, forecasts, invalidated, snapshots, clamped, merr = s.extractM5FromV3Completion(ctx, job, *req.ReportV3)
		if merr != nil {
			return nil, fmt.Errorf("v3 信号校验与抽取失败: %w", merr)
		}
		raw, err = json.MarshalIndent(clamped, "", "  ")
		if err != nil {
			return nil, err
		}
		if len(raw) > MaxResultBytes {
			return nil, ErrTooLarge
		}
		digest = Digest(raw)
		key, err = ReportKey(req.TaskID, req.LeaseToken, digest)
		if err != nil {
			return nil, err
		}
	}

	// b. 发布文件（锁内，同任务无并发写）
	existed := s.files.Exists(key)
	if _, _, err := s.files.Write(key, raw, MaxResultBytes); err != nil {
		return nil, err
	}
	// c. 权威事务（v1 仅提交报告指针；v2 同事务落库 Thesis/Forecast/Lesson；v3 同事务落库 Thesis + 全池 US Forecast + 全池 US/SG Snapshot）
	commitComplete := func() error {
		switch req.SchemaVersion {
		case SchemaVersionV2:
			return s.st.CompleteAnalysisJobWithMemory(ctx, req.TaskID, exec, req.LeaseToken, req.Version, key, digest, int64(len(raw)), theses, forecasts, invalidated, lessons)
		case SchemaVersionV3:
			return s.st.CompleteAnalysisJobV3(ctx, req.TaskID, exec, req.LeaseToken, req.Version, key, digest, int64(len(raw)), theses, forecasts, invalidated, snapshots)
		default:
			return s.st.CompleteAnalysisJob(ctx, req.TaskID, exec, req.LeaseToken, req.Version, key, digest, int64(len(raw)))
		}
	}
	err = commitComplete()
	if errors.Is(err, store.ErrAnalysisBusy) && req.SchemaVersion == SchemaVersionV3 && ctx.Err() == nil {
		// 全池 v3 提交在高并发磁盘抖动遇到瞬态 100ms 写预算超时时做最多 2 次短退避幂等重试（保持 100ms 单次事务上限不放宽）
		for retry := 0; retry < 2 && errors.Is(err, store.ErrAnalysisBusy) && ctx.Err() == nil; retry++ {
			timer := time.NewTimer(25 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
			case <-timer.C:
				err = commitComplete()
			}
		}
	}
	if err != nil {
		// d. 只有本次新写、且非忙/超时（可能重试）、且库明确未引用时才删
		if !existed && !errors.Is(err, store.ErrAnalysisBusy) {
			s.cleanupUnreferenced(ctx, req.TaskID, key)
		}
		return nil, err
	}
	s.log.Info("analysis: task completed", "id", req.TaskID, "schema_version", req.SchemaVersion, "executor", exec.ID, "bytes", len(raw))
	return s.st.GetAnalysisJob(ctx, req.TaskID)
}

// cleanupUnreferenced 在任务锁内删除本次新写的报告文件。前提：库**明确**回答
// 当前引用的不是它。读库失败 → 不确定 → 保留文件（孤儿可由后续人工/备份核对
// 清理，丢报告不可逆）。
func (s *Service) cleanupUnreferenced(ctx context.Context, taskID, key string) {
	j, err := s.st.GetAnalysisJob(ctx, taskID)
	if err != nil {
		s.log.Warn("analysis: 清理前读库失败，保留文件", "id", taskID, "key", key, "err", err)
		return
	}
	if j.ReportKey == key {
		return
	}
	_ = s.files.Remove(key)
}

// Fail 上报本次尝试失败；未知 error_kind 直接拒绝，租约/身份/凭据不匹配返回
// ErrAnalysisStale（绝不改变全局熔断）。quota_exhausted/auth_expired 触发持久熔断，
// 且仅在已提交的有效熔断转变后尽力发送纯状态告警。
func (s *Service) Fail(ctx context.Context, exec Executor, req FailRequest) error {
	if req.TaskID == "" || req.LeaseToken == "" {
		return errors.New("task_id / lease_token 为必填")
	}
	if err := ValidateErrorKind(req.ErrorKind); err != nil {
		return err
	}
	var cooldown time.Duration
	if req.ErrorKind == ErrorKindQuotaExhausted {
		cooldown = QuotaCooldown
	}
	tripped, resumeAt, err := s.st.FailAnalysisJobWithKindReport(ctx, req.TaskID, exec, req.LeaseToken, req.Version, req.Error, req.ErrorKind, cooldown)
	if err != nil {
		return err
	}
	if tripped {
		s.sendBreakerAlertBestEffort(req.ErrorKind, resumeAt)
	}
	return nil
}

func (s *Service) sendBreakerAlertBestEffort(reason string, resumeAt *time.Time) {
	n := s.getNotifier()
	if !notify.IsConfigured(n) {
		return
	}
	resumeDesc := "需重新登录后手动恢复"
	if resumeAt != nil {
		resumeDesc = "预计 " + resumeAt.In(time.FixedZone("SGT", 8*3600)).Format("15:04 SGT") + " 自动恢复（或手动恢复）"
	}
	title := "Stock Manager: AI 执行器已暂停"
	body := fmt.Sprintf("原因: %s | 恢复: %s", reason, resumeDesc)
	go func() {
		c, cancel := context.WithTimeout(context.Background(), outboxSendTimeout)
		defer cancel()
		if err := n.Send(c, title, body, 4); err != nil {
			s.log.Warn("analysis: 熔断告警推送失败", "reason", reason, "err", err)
		}
	}()
}

// ResumeExecutor 由管理端显式解除熔断；不重置当日已用领取计数。
func (s *Service) ResumeExecutor(ctx context.Context, reason string) error {
	return s.st.ResumeAnalysisExecutor(ctx, reason)
}

// ExecutorState 返回当前执行器熔断状态与当日领取预留预算使用情况。
func (s *Service) ExecutorState(ctx context.Context) (store.AnalysisExecutorState, error) {
	return s.st.GetAnalysisExecutorState(ctx)
}

// RevokeForeignLeases 在执行器身份/凭据启用前撤销不属于它的租约（R2）。
func (s *Service) RevokeForeignLeases(ctx context.Context, current Executor) (int64, error) {
	return s.st.RevokeForeignLeases(ctx, current)
}

// ---- 读取 ----

// List 返回最近任务元数据（json 标签已剥离 lease_token 与文件键）。
func (s *Service) List(ctx context.Context, limit int) ([]store.AnalysisJob, error) {
	return s.st.ListAnalysisJobs(ctx, limit)
}

// Get 返回单条任务元数据。
func (s *Service) Get(ctx context.Context, id string) (*store.AnalysisJob, error) {
	return s.st.GetAnalysisJob(ctx, id)
}

// ReportView 是管理端报告详情：元数据 + 校验过摘要的报告正文（v1 字段向后兼容；v2 返回 report_v2；v3 返回 report_v3）。
type ReportView struct {
	Task     store.AnalysisJob `json:"task"`
	Report   Report            `json:"report"`
	ReportV2 *ReportV2         `json:"report_v2,omitempty"`
	ReportV3 *ReportV3         `json:"report_v3,omitempty"`
}

// ErrReportNotReady：任务尚未完成。
var ErrReportNotReady = errors.New("analysis: 报告尚未完成")

// Report 读取已完成任务的报告；引用文件缺失或摘要不符 → 存储错误（不伪装）。
func (s *Service) Report(ctx context.Context, id string) (*ReportView, error) {
	job, err := s.st.GetAnalysisJob(ctx, id)
	if err != nil {
		return nil, err
	}
	if job.Status != store.AnalysisCompleted {
		return nil, ErrReportNotReady
	}
	raw, err := s.files.Read(job.ReportKey, job.ReportDigest, MaxResultBytes)
	if err != nil {
		return nil, fmt.Errorf("storage_error: %w", err)
	}
	var r Report
	if err := json.Unmarshal(raw, &r); err != nil {
		return nil, fmt.Errorf("storage_error: 报告 JSON 损坏: %w", err)
	}
	view := &ReportView{Task: *job, Report: r}
	switch job.SchemaVersion {
	case SchemaVersionV2:
		var r2 ReportV2
		if err := json.Unmarshal(raw, &r2); err != nil {
			return nil, fmt.Errorf("storage_error: v2 报告 JSON 损坏: %w", err)
		}
		view.ReportV2 = &r2
	case SchemaVersionV3:
		var r3 ReportV3
		if err := json.Unmarshal(raw, &r3); err != nil {
			return nil, fmt.Errorf("storage_error: v3 报告 JSON 损坏: %w", err)
		}
		view.ReportV3 = &r3
	}
	return view, nil
}

// Sweep 执行一次期限/租约清扫（有界批次）。
func (s *Service) Sweep(ctx context.Context) (int64, error) {
	return s.st.ExpireAnalysisJobs(ctx)
}

// DeliverOutbox 执行一轮有界报告就绪投递（BRIEF-20261208 v2 §2-D + §13）：
//   - 先执行终态清扫（即使 notifier 未配置也完成 >24h 与第 5 次过期 SENDING 收尾）；
//   - 若 notifier 未配置（Noop/空 topic），绝不领取、绝不标 DELIVERED、不消耗 attempt；
//   - 每轮最多处理 5 条，网络发送在事务外（单次 10s 超时），文案为纯后端可信模板，
//     绝不含模型自由文本或持仓/资金数字。
func (s *Service) DeliverOutbox(ctx context.Context) int {
	if _, err := s.st.SweepAnalysisOutbox(ctx); err != nil && !errors.Is(err, store.ErrAnalysisBusy) {
		s.log.Warn("analysis: outbox sweep 失败", "err", err)
	}
	n := s.getNotifier()
	if !notify.IsConfigured(n) {
		return 0
	}
	delivered := 0
	for i := 0; i < outboxBatchPerTick; i++ {
		if ctx.Err() != nil {
			break
		}
		item, err := s.st.ClaimDueAnalysisOutbox(ctx)
		if err != nil {
			if !errors.Is(err, store.ErrAnalysisBusy) {
				s.log.Warn("analysis: outbox claim 失败", "err", err)
			}
			break
		}
		if item == nil {
			break
		}
		shortID := item.JobID
		if len(shortID) > 8 {
			shortID = shortID[:8]
		}
		title := "Stock Manager: 报告已就绪"
		body := fmt.Sprintf("类型: %s | 对象: %s | 任务: %s（请通过 Tailscale 控制台查看详情）", item.Kind, item.Code, shortID)
		sctx, cancel := context.WithTimeout(ctx, outboxSendTimeout)
		sendErr := n.Send(sctx, title, body, 3)
		cancel()
		if sendErr != nil {
			// 父 ctx 已取消时用短超时完成失败回写，避免丢弃租约状态
			fctx, fcancel := context.WithTimeout(context.Background(), 2*time.Second)
			if ferr := s.st.FailAnalysisOutbox(fctx, item.ID, item.LeaseToken, item.Attempt, sendErr.Error()); ferr != nil && !errors.Is(ferr, store.ErrAnalysisStale) {
				s.log.Warn("analysis: outbox fail ack 失败", "id", item.ID, "err", ferr)
			}
			fcancel()
			continue
		}
		if cerr := s.st.CompleteAnalysisOutbox(ctx, item.ID, item.LeaseToken); cerr != nil {
			if !errors.Is(cerr, store.ErrAnalysisStale) {
				s.log.Warn("analysis: outbox complete ack 失败", "id", item.ID, "err", cerr)
			}
			continue
		}
		delivered++
	}
	return delivered
}

// RunMaintenance 在独立 goroutine 周期执行清扫、文件 inbox 导入与报告就绪投递
// （Brief v2：不在 3005 回调、规则锁或 CAS 热路径内）。
// DeliverOutbox 在独立串行子 worker 中运行，与 Sweep/ImportInbox 解耦（修复 F2），
// 确保慢 ntfy 发送不会阻塞文件 inbox 导入并导致租约过期；两者均随父 ctx 退出。
func (s *Service) RunMaintenance(ctx context.Context, every time.Duration, exec Executor) {
	if every <= 0 {
		every = 15 * time.Second
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		s.runOutboxWorker(ctx, every)
	}()
	defer wg.Wait()

	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			if s.st != nil && s.st.HasPendingWatchlistShocks() {
				flushCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
				if ferr := s.st.FlushPendingWatchlistShocks(flushCtx); ferr != nil && !errors.Is(ferr, context.Canceled) {
					s.log.Warn("analysis: 补刷待写自选冲击水位失败（将下轮重试）", "err", ferr)
				}
				cancel()
			}
			if n, err := s.Sweep(ctx); err != nil && !errors.Is(err, store.ErrAnalysisBusy) {
				s.log.Warn("analysis: sweep 失败", "err", err)
			} else if n > 0 {
				s.log.Info("analysis: sweep", "changed", n)
			}
			if exec.ID != "" && exec.Cred != "" {
				s.ImportInbox(ctx, exec)
			}
		}
	}
}

func (s *Service) runOutboxWorker(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			s.DeliverOutbox(ctx)
		}
	}
}
