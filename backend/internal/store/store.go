// Package store 是 SQLite 持久化层（modernc.org/sqlite，纯 Go 无 cgo，
// macOS → Windows/Linux 交叉编译零障碍）。
//
// 权威性语义（BRIEF-20260827 v5，design-approved）：
//   - SQLite 是规则的权威源：写入顺序「事务落库成功 → 发布到内存引擎」，
//     DB 写失败时 API 报错且内存态不变（不产生幽灵规则）；启动全量 Hydrate
//   - 规则状态转移走 CAS：ApplyRuleTransition 先落库成功，调用方再
//     ApplyCommitted 改内存（见 internal/rules.ExpireDue / EvaluateAndCommitQualified）
//   - 迁移在单事务内执行；有待执行迁移时先备份数据库文件（保留最近 3 份），
//     拿不到一致备份（checkpoint 失败/被阻塞）则中止迁移
//   - 账户目录：完整成功的 Trd_GetAccList 才整表替换（generation 存于
//     catalog_meta，跨空目录单调递增）；失败/不完整响应不得调用替换——
//     目录是离线期账户身份的唯一证据源；空列表是合法的完整结果
//   - 持仓快照以 (account_id, trd_env, market, code) 为键，整批替换
//   - 持久化数据损坏必须可观测：必填时间/JSON 字段损坏即报错，可选的
//     quote_as_of 损坏显式降级为 null/unknown 并告警
package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite" // 纯 Go SQLite 驱动

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

type Store struct {
	db   *sql.DB
	path string
	log  *slog.Logger

	// adb 是 Phase 3 分析路径的独立连接（Brief v2 §5）：busy_timeout 50 ms、
	// 单写者、事务上下文上限 analysisTxTimeout。遇忙立即返回 ErrAnalysisBusy
	// 由调用方退避，绝不改动 db（Phase 2 CAS 热路径）的 5000 ms 设置。
	adb               *sql.DB
	analysisTxTimeout time.Duration
	txStats           analysisTxStats
	nowFn             func() time.Time // 分析路径时钟（测试可注入）；nil = time.Now
	dailyClaimLimit   int              // 每日领取预留硬上限（<=0 使用 DefaultDailyClaimLimit）

	// M5 D5 单调冲击水位写后缓冲（Join-Semilattice Write-Behind Buffer）：
	// 观测到的价格/申报冲击先以 O(1) 锁入内存水位并对所有读取即时可见，
	// 再通过独立 _txlock=immediate 懒加载连接（零常驻空闲句柄）单飞批量落盘。
	shockDB             *sql.DB
	shockMu             sync.Mutex
	shockSeq            uint64
	// latest* 持久保留本进程已观测到的各标的单调最高水位，供提交前已取得旧 SQLite 快照的并发读请求合并；
	// pending* 仅保存尚未提交至 SQLite 的脏项，落库提交成功后按 seq CAS 清除。
	latestPriceShocks   map[string]pendingWatchlistShock
	latestFilingShocks  map[string]pendingWatchlistShock
	pendingPriceShocks  map[string]pendingWatchlistShock
	pendingFilingShocks map[string]pendingWatchlistShock
	shockWake           chan struct{}
	shockFlushSem       chan struct{}
	shockCancel         context.CancelFunc
	shockWG             sync.WaitGroup
}

type migration struct {
	version int
	sql     string
}

var migrations = []migration{
	{1, `
CREATE TABLE rules (
	id            TEXT PRIMARY KEY,
	code          TEXT NOT NULL,
	direction     TEXT NOT NULL CHECK (direction IN ('above','below')),
	price_micros  INTEGER NOT NULL,
	note          TEXT NOT NULL,
	market        TEXT NOT NULL DEFAULT 'US',
	currency      TEXT NOT NULL DEFAULT 'USD',
	status        TEXT NOT NULL DEFAULT 'active'
	              CHECK (status IN ('active','triggered','expired','disabled')),
	valid_until   TEXT,
	version       INTEGER NOT NULL DEFAULT 1,
	created_at    TEXT NOT NULL,
	updated_at    TEXT NOT NULL
);
CREATE TABLE accounts (
	account_id         TEXT NOT NULL,
	trd_env            TEXT NOT NULL,
	acc_type           TEXT NOT NULL DEFAULT '',
	sim_acc_type       TEXT NOT NULL DEFAULT '',
	trdmarket_auth     TEXT NOT NULL DEFAULT '[]',
	acc_status         TEXT NOT NULL DEFAULT '',
	catalog_generation INTEGER NOT NULL,
	first_seen         TEXT NOT NULL,
	validated_at       TEXT NOT NULL,
	PRIMARY KEY (account_id, trd_env)
);
CREATE TABLE position_snapshots (
	account_id           TEXT NOT NULL,
	trd_env              TEXT NOT NULL,
	market               TEXT NOT NULL,
	code                 TEXT NOT NULL,
	name                 TEXT NOT NULL DEFAULT '',
	qty_micros           INTEGER NOT NULL,
	cost_price_micros    INTEGER NOT NULL,
	current_price_micros INTEGER NOT NULL,
	currency             TEXT NOT NULL DEFAULT 'USD',
	quote_as_of          TEXT,
	quote_time_source    TEXT NOT NULL DEFAULT 'unknown',
	retrieved_at         TEXT NOT NULL,
	PRIMARY KEY (account_id, trd_env, market, code)
);
`},
	// catalog_meta 让目录 generation 独立于 accounts 表内容存在：
	// 空目录（完整成功但确实没有账户）也能保持 generation 单调递增，
	// 并可区分「从未成功刷新」(generation=0) 与「真实为空」(generation>0)。
	{2, `
CREATE TABLE catalog_meta (
	id          INTEGER PRIMARY KEY CHECK (id = 1),
	generation  INTEGER NOT NULL,
	replaced_at TEXT
);
INSERT INTO catalog_meta (id, generation, replaced_at)
SELECT 1, COALESCE(MAX(catalog_generation), 0),
       CASE WHEN COUNT(*) > 0 THEN MAX(validated_at) END
FROM accounts;
`},
	// 里程碑 3 复审修复（review 5073864346）：
	// (a) snapshot_meta 记录每个账户最近一次完整快照批次的时间——空仓
	//     （完整成功但零持仓）与「从未拉取」自此可区分，重启/离线时空仓
	//     返回空信封而不是假 503；
	// (b) 重建 position_snapshots 使 cost_price_micros 可空——官方 pb
	//     注释明确 costPrice 可选且"没传代表此值无效"，成本未知必须存
	//     NULL 而不是伪装成 0。历史行的 cost 均来自曾成功的转换，原值照搬。
	{3, `
CREATE TABLE snapshot_meta (
	account_id   TEXT NOT NULL,
	trd_env      TEXT NOT NULL,
	retrieved_at TEXT NOT NULL,
	PRIMARY KEY (account_id, trd_env)
);
INSERT INTO snapshot_meta (account_id, trd_env, retrieved_at)
SELECT account_id, trd_env, MAX(retrieved_at)
FROM position_snapshots GROUP BY account_id, trd_env;
CREATE TABLE position_snapshots_v3 (
	account_id           TEXT NOT NULL,
	trd_env              TEXT NOT NULL,
	market               TEXT NOT NULL,
	code                 TEXT NOT NULL,
	name                 TEXT NOT NULL DEFAULT '',
	qty_micros           INTEGER NOT NULL,
	cost_price_micros    INTEGER,
	current_price_micros INTEGER NOT NULL,
	currency             TEXT NOT NULL DEFAULT 'USD',
	quote_as_of          TEXT,
	quote_time_source    TEXT NOT NULL DEFAULT 'unknown',
	retrieved_at         TEXT NOT NULL,
	PRIMARY KEY (account_id, trd_env, market, code)
);
INSERT INTO position_snapshots_v3
SELECT account_id, trd_env, market, code, name, qty_micros, cost_price_micros,
       current_price_micros, currency, quote_as_of, quote_time_source, retrieved_at
FROM position_snapshots;
DROP TABLE position_snapshots;
ALTER TABLE position_snapshots_v3 RENAME TO position_snapshots;
`},
	// Phase 2：到价出站 + 本进程订阅年龄。新表只增加；Phase 1 二进制会忽略它们，
	// 因此回滚前必须先在 Phase 2 二进制上排空 PENDING/SENDING（Brief §7）。
	{4, `
CREATE TABLE trigger_events (
	id              TEXT PRIMARY KEY,
	rule_id         TEXT NOT NULL,
	rule_version    INTEGER NOT NULL,
	code            TEXT NOT NULL,
	direction       TEXT NOT NULL,
	price_micros    INTEGER NOT NULL,
	note            TEXT NOT NULL,
	created_at      TEXT NOT NULL,
	status          TEXT NOT NULL
	                CHECK (status IN ('PENDING','SENDING','DELIVERED','BLOCKED')),
	attempt         INTEGER NOT NULL DEFAULT 0,
	last_error      TEXT NOT NULL DEFAULT '',
	next_attempt_at TEXT,
	lease_token     TEXT NOT NULL DEFAULT '',
	lease_until     TEXT,
	delivered_at    TEXT,
	block_reason    TEXT NOT NULL DEFAULT '',
	UNIQUE (rule_id, rule_version)
);
CREATE TABLE quote_subscriptions (
	code          TEXT NOT NULL,
	conn_id       INTEGER NOT NULL,
	subscribed_at TEXT,
	observed_at   TEXT NOT NULL,
	PRIMARY KEY (code, conn_id)
);
`},
	// Phase 3A（BRIEF-20260910 v2）：分析任务权威状态 + 报告就绪出站。
	// 正文（输入载荷/报告）只进私有文件，这里只存有界元数据、摘要与文件键
	// ——绝不把 1 MiB 输入或 256 KiB 报告写进交易数据库（§5 写锁约束）。
	// 新表只增加；Phase 2 二进制会忽略它们。
	// 注：v5 尚未合并/部署（仅 phase3 分支）；Codex 评审 R2 后在此原地加入
	// executor_cred（凭据指纹），不另开 v6。合并后再改必须走新迁移。
	{5, `
CREATE TABLE analysis_jobs (
	id             TEXT PRIMARY KEY,
	kind           TEXT NOT NULL,
	market         TEXT NOT NULL,
	code           TEXT NOT NULL,
	trading_date   TEXT,
	schema_version INTEGER NOT NULL,
	prompt_version TEXT NOT NULL,
	status         TEXT NOT NULL
	               CHECK (status IN ('queued','leased','completed','failed','expired')),
	version        INTEGER NOT NULL DEFAULT 1,
	attempt        INTEGER NOT NULL DEFAULT 0,
	max_attempts   INTEGER NOT NULL,
	created_at     TEXT NOT NULL,
	as_of          TEXT NOT NULL,
	deadline       TEXT NOT NULL,
	input_key      TEXT NOT NULL,
	input_digest   TEXT NOT NULL,
	input_bytes    INTEGER NOT NULL,
	lease_token    TEXT NOT NULL DEFAULT '',
	lease_until    TEXT,
	executor_id    TEXT NOT NULL DEFAULT '',
	executor_cred  TEXT NOT NULL DEFAULT '',
	last_error     TEXT NOT NULL DEFAULT '',
	report_key     TEXT NOT NULL DEFAULT '',
	report_digest  TEXT NOT NULL DEFAULT '',
	report_bytes   INTEGER NOT NULL DEFAULT 0,
	completed_at   TEXT,
	origin_job_id  TEXT NOT NULL DEFAULT ''
);
CREATE UNIQUE INDEX analysis_jobs_daily
	ON analysis_jobs (market, trading_date, kind, code)
	WHERE trading_date IS NOT NULL;
CREATE INDEX analysis_jobs_status ON analysis_jobs (status, created_at);
CREATE TABLE analysis_outbox (
	id            TEXT PRIMARY KEY,
	job_id        TEXT NOT NULL UNIQUE,
	report_digest TEXT NOT NULL,
	created_at    TEXT NOT NULL,
	status        TEXT NOT NULL
	              CHECK (status IN ('PENDING','SENDING','DELIVERED','BLOCKED')),
	attempt       INTEGER NOT NULL DEFAULT 0,
	last_error    TEXT NOT NULL DEFAULT '',
	lease_token   TEXT NOT NULL DEFAULT '',
	lease_until   TEXT,
	delivered_at  TEXT
);
`},
	// M1 执行器护栏（BRIEF-20261207 v2）：持久熔断状态与按自然日（UTC+8）的
	// 领取预留计数。仅新增两张小表，不改动既有表结构。
	{6, `
CREATE TABLE analysis_executor_state (
	id                     INTEGER PRIMARY KEY CHECK (id = 1),
	paused                 INTEGER NOT NULL DEFAULT 0 CHECK (paused IN (0,1)),
	pause_reason           TEXT NOT NULL DEFAULT '',
	paused_at              TEXT,
	resume_after           TEXT,
	requires_manual_resume INTEGER NOT NULL DEFAULT 0 CHECK (requires_manual_resume IN (0,1)),
	last_error             TEXT NOT NULL DEFAULT '',
	updated_at             TEXT NOT NULL
);
CREATE TABLE analysis_daily_usage (
	day        TEXT PRIMARY KEY,
	claims     INTEGER NOT NULL DEFAULT 0,
	updated_at TEXT NOT NULL
);
`},
	// M4A 定量价格结构与 SEC XBRL 时点一致缓存（BRIEF-20261208-M4 v3 §2.1）：
	// 仅新增四张纯缓存表，不改动任何 M1–M3 既有表结构；回滚切回 M3 二进制时
	// store.migrate 自动跳过更高版本号并正常启动。
	{7, `
CREATE TABLE market_rehab_state (
	market       TEXT NOT NULL,
	code         TEXT NOT NULL,
	rehab_digest TEXT NOT NULL,
	bar_count    INTEGER NOT NULL,
	first_date   TEXT NOT NULL DEFAULT '',
	last_date    TEXT NOT NULL DEFAULT '',
	updated_at   TEXT NOT NULL,
	PRIMARY KEY (market, code)
);
CREATE TABLE market_daily_bars (
	market     TEXT NOT NULL,
	code       TEXT NOT NULL,
	bar_date   TEXT NOT NULL,
	open       REAL NOT NULL,
	high       REAL NOT NULL,
	low        REAL NOT NULL,
	close      REAL NOT NULL,
	volume     INTEGER NOT NULL,
	PRIMARY KEY (market, code, bar_date)
);
CREATE TABLE sec_xbrl_sync_state (
	cik            TEXT PRIMARY KEY,
	synced_accn    TEXT NOT NULL DEFAULT '',
	pending_accn   TEXT NOT NULL DEFAULT '',
	pending_form   TEXT NOT NULL DEFAULT '',
	pending_filed  TEXT NOT NULL DEFAULT '',
	sync_state     TEXT NOT NULL DEFAULT 'never'
	               CHECK (sync_state IN ('never','synced','pending_xbrl_lag','xbrl_tags_absent')),
	first_seen_at  TEXT,
	next_retry_at  TEXT,
	updated_at     TEXT NOT NULL
);
CREATE TABLE sec_xbrl_facts (
	cik         TEXT NOT NULL,
	taxonomy    TEXT NOT NULL,
	concept     TEXT NOT NULL,
	unit        TEXT NOT NULL,
	start_date  TEXT NOT NULL DEFAULT '',
	end_date    TEXT NOT NULL,
	form        TEXT NOT NULL,
	accn        TEXT NOT NULL,
	filed_date  TEXT NOT NULL,
	accepted_at TEXT NOT NULL DEFAULT '',
	val_text    TEXT NOT NULL,
	PRIMARY KEY (cik, taxonomy, concept, unit, start_date, end_date, accn)
);
CREATE INDEX sec_xbrl_facts_cik_concept ON sec_xbrl_facts (cik, concept, end_date);
`},
	// M4B 不可变研究记忆闭环：Thesis / Forecast / Evaluation / Lesson（BRIEF-20261208-M4 v3 §2.2）。
	// 仅新增四张研究记忆表与 closing_eval 幂等索引，不改动任何 M1–M4A 既有表列，确保旧版二进制向后兼容启动。
	{8, `
CREATE TABLE research_theses (
	id                     TEXT PRIMARY KEY,
	job_id                 TEXT NOT NULL,
	market                 TEXT NOT NULL,
	code                   TEXT NOT NULL,
	thesis_summary         TEXT NOT NULL,
	bull_case              TEXT NOT NULL DEFAULT '',
	bear_premortem         TEXT NOT NULL DEFAULT '',
	invalidation_condition TEXT NOT NULL,
	status                 TEXT NOT NULL DEFAULT 'active'
	                       CHECK (status IN ('active','invalidated','superseded')),
	invalidated_at         TEXT,
	invalidation_reason    TEXT NOT NULL DEFAULT '',
	created_at             TEXT NOT NULL,
	updated_at             TEXT NOT NULL,
	UNIQUE (job_id, market, code)
);
CREATE INDEX research_theses_lookup ON research_theses (market, code, status, created_at);

CREATE TABLE research_forecasts (
	id                      TEXT PRIMARY KEY,
	job_id                  TEXT NOT NULL,
	thesis_id               TEXT NOT NULL DEFAULT '',
	settlement_spec_version TEXT NOT NULL DEFAULT 'us_rth_close_v1',
	market                  TEXT NOT NULL,
	code                    TEXT NOT NULL,
	horizon_trading_days    INTEGER NOT NULL CHECK (horizon_trading_days IN (5, 21, 63)),
	start_trading_date      TEXT NOT NULL,
	due_trading_date        TEXT NOT NULL,
	entry_raw_close         TEXT NOT NULL DEFAULT '',
	spy_entry_raw_close     TEXT NOT NULL DEFAULT '',
	forecast_status         TEXT NOT NULL
	                        CHECK (forecast_status IN ('open','settled','abstained_insufficient_data','voided')),
	prob_outperform_spy     TEXT NOT NULL DEFAULT '',
	prob_basis              TEXT NOT NULL DEFAULT '',
	p10_excess_pct          TEXT NOT NULL DEFAULT '',
	p50_excess_pct          TEXT NOT NULL DEFAULT '',
	p90_excess_pct          TEXT NOT NULL DEFAULT '',
	interval_anchor         TEXT NOT NULL DEFAULT '',
	abstain_reason          TEXT NOT NULL DEFAULT '',
	pending_reason          TEXT NOT NULL DEFAULT '',
	void_reason             TEXT NOT NULL DEFAULT ''
	                        CHECK (void_reason IN ('','delisted_without_terminal_close','halted_beyond_10_trading_days_past_due','unresolved_upstream_corporate_action')),
	voided_at               TEXT,
	created_at              TEXT NOT NULL,
	updated_at              TEXT NOT NULL,
	UNIQUE (job_id, market, code, horizon_trading_days)
);
CREATE INDEX research_forecasts_due ON research_forecasts (forecast_status, due_trading_date);
CREATE INDEX research_forecasts_cohort ON research_forecasts (settlement_spec_version, horizon_trading_days, forecast_status);

CREATE TABLE research_evaluations (
	forecast_id                 TEXT PRIMARY KEY,
	settlement_spec_version     TEXT NOT NULL,
	market                      TEXT NOT NULL,
	code                        TEXT NOT NULL,
	horizon_trading_days        INTEGER NOT NULL,
	start_trading_date          TEXT NOT NULL,
	due_trading_date            TEXT NOT NULL,
	raw_start_close             TEXT NOT NULL,
	raw_end_close               TEXT NOT NULL,
	derived_adj_start_close     TEXT NOT NULL,
	derived_adj_end_close       TEXT NOT NULL,
	spy_raw_start_close         TEXT NOT NULL,
	spy_raw_end_close           TEXT NOT NULL,
	spy_derived_adj_start_close TEXT NOT NULL,
	spy_derived_adj_end_close   TEXT NOT NULL,
	rehab_cutoff_date           TEXT NOT NULL,
	settlement_rehab_digest     TEXT NOT NULL,
	stock_return_pct            TEXT NOT NULL,
	spy_return_pct              TEXT NOT NULL,
	excess_return_vs_spy        TEXT NOT NULL,
	outcome                     INTEGER NOT NULL CHECK (outcome IN (0, 1)),
	prob_outperform_spy         TEXT NOT NULL,
	brier_score                 TEXT NOT NULL,
	settled_at                  TEXT NOT NULL
);
CREATE INDEX research_evaluations_cohort ON research_evaluations (settlement_spec_version, horizon_trading_days, due_trading_date);

CREATE TABLE research_lessons (
	id                      TEXT PRIMARY KEY,
	source_job_id           TEXT NOT NULL DEFAULT '',
	settlement_spec_version TEXT NOT NULL DEFAULT 'us_rth_close_v1',
	horizon_trading_days    INTEGER NOT NULL CHECK (horizon_trading_days IN (5, 21, 63)),
	category                TEXT NOT NULL CHECK (category IN ('episodic_case','candidate_heuristic')),
	governance_status       TEXT NOT NULL
	                        CHECK (governance_status IN ('episodic_case','candidate_unvalidated','approved_heuristic','rejected')),
	summary                 TEXT NOT NULL,
	window_start_date       TEXT NOT NULL DEFAULT '',
	window_end_date         TEXT NOT NULL DEFAULT '',
	n_raw                   INTEGER NOT NULL DEFAULT 0,
	n_eff                   INTEGER NOT NULL DEFAULT 0,
	in_sample_bss_fixed     TEXT NOT NULL DEFAULT '',
	holdout_window_start    TEXT NOT NULL DEFAULT '',
	holdout_window_end      TEXT NOT NULL DEFAULT '',
	holdout_n_eff           INTEGER NOT NULL DEFAULT 0,
	holdout_bss_fixed       TEXT NOT NULL DEFAULT '',
	approved_by_admin       INTEGER NOT NULL DEFAULT 0 CHECK (approved_by_admin IN (0, 1)),
	approval_note           TEXT NOT NULL DEFAULT '',
	approved_at             TEXT,
	created_at              TEXT NOT NULL,
	updated_at              TEXT NOT NULL,
	UNIQUE (source_job_id, horizon_trading_days, summary)
);
CREATE INDEX research_lessons_status ON research_lessons (governance_status, updated_at);
`},
	// M5 自选池信号看板、安全阀与资金流缓存（BRIEF-20261209-M5 v4 §5）：
	// 纯增量新增三张表（watchlist_items / market_capital_flow_cache / watchlist_signal_snapshots），
	// 不改动任何 v1..v8 既有表列或索引，确保 M4B 生产二进制（4dd9281）回滚直连 v9 库时无损启动。
	{9, `
CREATE TABLE watchlist_items (
	code                   TEXT PRIMARY KEY,
	market                 TEXT NOT NULL,
	name                   TEXT NOT NULL DEFAULT '',
	sec_type               TEXT NOT NULL DEFAULT 'equity',
	instrument_subtype     TEXT NOT NULL DEFAULT 'common_equity',
	market_support_status  TEXT NOT NULL DEFAULT 'supported'
	                       CHECK (market_support_status IN ('supported','unsupported_by_opend','unsupported')),
	source                 TEXT NOT NULL DEFAULT 'seed'
	                       CHECK (source IN ('moomoo_sync','manual','seed')),
	pinned                 INTEGER NOT NULL DEFAULT 0 CHECK (pinned IN (0, 1)),
	removed_by_user        INTEGER NOT NULL DEFAULT 0 CHECK (removed_by_user IN (0, 1)),
	last_price_shock_at    TEXT,
	last_price_shock_pct   TEXT NOT NULL DEFAULT '',
	last_filing_shock_at   TEXT,
	last_filing_shock_code TEXT NOT NULL DEFAULT '',
	created_at             TEXT NOT NULL,
	updated_at             TEXT NOT NULL
);
CREATE INDEX watchlist_items_active ON watchlist_items (removed_by_user, pinned DESC, market, code);

CREATE TABLE market_capital_flow_cache (
	market          TEXT NOT NULL,
	code            TEXT NOT NULL,
	trading_date    TEXT NOT NULL DEFAULT '',
	session_type    TEXT NOT NULL DEFAULT 'RTH_COMPLETED'
	                CHECK (session_type IN ('RTH_COMPLETED','RTH_LIVE','UNAVAILABLE')),
	flow_status     TEXT NOT NULL DEFAULT 'unavailable_network'
	                CHECK (flow_status IN ('live','cached','unavailable_permission','unavailable_holiday','unavailable_network')),
	in_super        REAL NOT NULL DEFAULT 0,
	in_big          REAL NOT NULL DEFAULT 0,
	in_mid          REAL NOT NULL DEFAULT 0,
	in_small        REAL NOT NULL DEFAULT 0,
	out_super       REAL NOT NULL DEFAULT 0,
	out_big         REAL NOT NULL DEFAULT 0,
	out_mid         REAL NOT NULL DEFAULT 0,
	out_small       REAL NOT NULL DEFAULT 0,
	main_net_1d     REAL NOT NULL DEFAULT 0,
	small_net_1d    REAL NOT NULL DEFAULT 0,
	main_net_5d     REAL NOT NULL DEFAULT 0,
	rth_turnover_1d REAL NOT NULL DEFAULT 0,
	rth_turnover_5d REAL NOT NULL DEFAULT 0,
	daily_json      TEXT NOT NULL DEFAULT '[]',
	sampled_at      TEXT NOT NULL,
	updated_at      TEXT NOT NULL,
	PRIMARY KEY (market, code)
);

CREATE TABLE watchlist_signal_snapshots (
	code                     TEXT PRIMARY KEY,
	job_id                   TEXT NOT NULL,
	as_of                    TEXT NOT NULL,
	trading_date             TEXT NOT NULL DEFAULT '',
	market                   TEXT NOT NULL,
	name                     TEXT NOT NULL DEFAULT '',
	instrument_subtype       TEXT NOT NULL DEFAULT 'common_equity',
	market_support_status    TEXT NOT NULL DEFAULT 'supported',
	rating                   TEXT NOT NULL
	                         CHECK (rating IN ('STRONG_BUY','BUY','NEUTRAL','SELL','STRONG_SELL','ABSTAIN')),
	clamped_from             TEXT NOT NULL DEFAULT '',
	clamp_reason             TEXT NOT NULL DEFAULT '',
	prob_outperform_21d      TEXT NOT NULL DEFAULT '',
	prob_outperform_5d       TEXT NOT NULL DEFAULT '',
	prob_outperform_63d      TEXT NOT NULL DEFAULT '',
	prob_basis               TEXT NOT NULL DEFAULT 'llm_subjective_uncalibrated',
	benchmark_code           TEXT NOT NULL DEFAULT 'US.SPY',
	safety_status            TEXT NOT NULL
	                         CHECK (safety_status IN ('verified_clear','flag_present','coverage_unknown')),
	safety_flags_json        TEXT NOT NULL DEFAULT '[]',
	flow_state               TEXT NOT NULL,
	flow_source_kind         TEXT NOT NULL
	                         CHECK (flow_source_kind IN ('opend_rth_size_tiers','daily_ohlcv_proxy','none')),
	flow_sampled_at          TEXT,
	flow_is_stale            INTEGER NOT NULL DEFAULT 0 CHECK (flow_is_stale IN (0, 1)),
	panic_rebound_status     TEXT NOT NULL,
	fundamental_rationale    TEXT NOT NULL DEFAULT '',
	flow_volume_evidence     TEXT NOT NULL DEFAULT '',
	safety_and_crowding_note TEXT NOT NULL DEFAULT '',
	counter_case             TEXT NOT NULL DEFAULT '',
	invalidation_condition   TEXT NOT NULL DEFAULT '',
	updated_at               TEXT NOT NULL
);
CREATE INDEX watchlist_signal_snapshots_job ON watchlist_signal_snapshots (job_id);

CREATE TABLE market_rehab_rows_cache (
	market       TEXT NOT NULL,
	code         TEXT NOT NULL,
	rehab_digest TEXT NOT NULL,
	rows_json    TEXT NOT NULL DEFAULT '[]',
	updated_at   TEXT NOT NULL,
	PRIMARY KEY (market, code)
);
`},
}

// Open 打开（或创建）数据库并执行待办迁移。目录/文件权限 0700/0600。
func Open(path string, log *slog.Logger) (*Store, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("store: mkdir: %w", err)
	}
	// WAL 是 SQLite 文件头级持久属性：仅在启动初始化阶段设置一次，绝不放进连接池 DSN——
	// 否则 modernc.org/sqlite 每次新建物理连接都会在 context.Background() 下重跑
	// PRAGMA journal_mode(WAL) 并受 busy_timeout(5000) 阻塞，破坏请求级超时边界。
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=busy_timeout(5000)&_pragma=foreign_keys(1)")
	if err != nil {
		return nil, fmt.Errorf("store: open: %w", err)
	}
	if _, err := db.Exec(`PRAGMA journal_mode = WAL`); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: enable wal: %w", err)
	}
	s := &Store{db: db, path: path, log: log, analysisTxTimeout: DefaultAnalysisTxTimeout}
	if err := s.migrate(migrations, log); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil && !os.IsNotExist(err) {
		log.Warn("store: chmod 0600 失败", "err", err)
	}
	// 分析路径独立连接：迁移已由主连接完成，这里只需短 busy_timeout。
	// _txlock=immediate：BEGIN 即取写锁——拿不到在 50 ms 内以 busy 失败并退避；
	// 拿到后 Begin→Commit 的时间就是真实持锁时间（混合负载门统计口径）。
	adb, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=busy_timeout(50)&_pragma=foreign_keys(1)")
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("store: open analysis conn: %w", err)
	}
	adb.SetMaxOpenConns(1) // 写并发 1（Brief v2 §5）
	s.adb = adb
	// M5 冲击刷盘专用懒加载连接：_txlock=immediate 由 database/sql 原生托管事务取消与回滚，
	// SetMaxIdleConns(0) 确保无刷盘任务时保持零物理空闲句柄。
	shockDB, err := sql.Open("sqlite", "file:"+path+"?_txlock=immediate&_pragma=foreign_keys(1)")
	if err != nil {
		_ = adb.Close()
		_ = db.Close()
		return nil, fmt.Errorf("store: open shock conn: %w", err)
	}
	shockDB.SetMaxOpenConns(1)
	shockDB.SetMaxIdleConns(0)
	s.shockDB = shockDB
	s.initShockFlusher()
	return s, nil
}

func (s *Store) Close() error {
	s.closeShockFlusher()
	if s.shockDB != nil {
		_ = s.shockDB.Close()
	}
	if s.adb != nil {
		_ = s.adb.Close()
	}
	return s.db.Close()
}

// migrate 执行所有版本号大于当前 schema 版本的迁移，每个迁移一个事务。
// 存在待办迁移且数据库文件非空时，先做文件级备份（保留最近 3 份）。
func (s *Store) migrate(migs []migration, log *slog.Logger) error {
	if _, err := s.db.Exec(`CREATE TABLE IF NOT EXISTS schema_migrations (
		version INTEGER PRIMARY KEY, applied_at TEXT NOT NULL)`); err != nil {
		return fmt.Errorf("store: init schema_migrations: %w", err)
	}
	var current int
	if err := s.db.QueryRow(`SELECT COALESCE(MAX(version),0) FROM schema_migrations`).Scan(&current); err != nil {
		return fmt.Errorf("store: read schema version: %w", err)
	}
	var pending []migration
	for _, m := range migs {
		if m.version > current {
			pending = append(pending, m)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if err := s.backupBeforeMigration(log); err != nil {
		return err
	}
	for _, m := range pending {
		tx, err := s.db.Begin()
		if err != nil {
			return fmt.Errorf("store: begin migration %d: %w", m.version, err)
		}
		if _, err := tx.Exec(m.sql); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: migration %d failed (rolled back): %w", m.version, err)
		}
		if _, err := tx.Exec(`INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`,
			m.version, now()); err != nil {
			_ = tx.Rollback()
			return fmt.Errorf("store: record migration %d: %w", m.version, err)
		}
		if err := tx.Commit(); err != nil {
			return fmt.Errorf("store: commit migration %d: %w", m.version, err)
		}
		log.Info("store: migration applied", "version", m.version)
	}
	return nil
}

// backupBeforeMigration 迁移前把数据库文件复制到 <dir>/backup/，保留最近 3 份。
func (s *Store) backupBeforeMigration(log *slog.Logger) error {
	info, err := os.Stat(s.path)
	if err != nil || info.Size() == 0 {
		return nil // 新库无需备份
	}
	// 把 WAL 内容并入主文件。checkpoint 失败或未完成意味着无法得到一致
	// 备份，此时必须中止迁移（迁移尚未开始，schema/数据保持不变），
	// 而不是带着一份已知可能不完整的备份继续。
	var busy, walFrames, checkpointed int
	if err := s.db.QueryRow(`PRAGMA wal_checkpoint(TRUNCATE)`).Scan(&busy, &walFrames, &checkpointed); err != nil {
		return fmt.Errorf("store: wal_checkpoint 失败，无法获得一致备份，中止迁移: %w", err)
	}
	if busy != 0 {
		return fmt.Errorf("store: wal_checkpoint 被并发连接阻塞（busy=%d），无法获得一致备份，中止迁移", busy)
	}
	backupDir := filepath.Join(filepath.Dir(s.path), "backup")
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return fmt.Errorf("store: mkdir backup: %w", err)
	}
	dst := filepath.Join(backupDir,
		fmt.Sprintf("%s.%s.bak", filepath.Base(s.path), time.Now().Format("20060102-150405")))
	raw, err := os.ReadFile(s.path)
	if err != nil {
		return fmt.Errorf("store: read for backup: %w", err)
	}
	if err := os.WriteFile(dst, raw, 0o600); err != nil {
		return fmt.Errorf("store: write backup: %w", err)
	}
	log.Info("store: 迁移前已备份数据库", "backup", dst)
	// 只保留最近 3 份
	matches, _ := filepath.Glob(filepath.Join(backupDir, filepath.Base(s.path)+".*.bak"))
	sort.Strings(matches)
	for len(matches) > 3 {
		_ = os.Remove(matches[0])
		matches = matches[1:]
	}
	return nil
}

func now() string { return time.Now().UTC().Format(time.RFC3339Nano) }

// parseTime 解析持久化的 RFC3339 时间。损坏的值必须让调用方可观测——
// 绝不静默返回零值时间冒充合法数据。
func parseTime(s string) (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, fmt.Errorf("时间字段损坏 %q: %w", s, err)
	}
	return t, nil
}

// ---- 规则 ----

// InsertRule 持久化一条规则（调用方随后才 Publish 到内存引擎）。
func (s *Store) InsertRule(r rules.Rule) error {
	var validUntil any
	if r.ValidUntil != nil {
		validUntil = r.ValidUntil.UTC().Format(time.RFC3339Nano)
	}
	_, err := s.db.Exec(`INSERT INTO rules
		(id, code, direction, price_micros, note, market, currency, status, valid_until, version, created_at, updated_at)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
		r.ID, r.Code, string(r.Direction), int64(r.Price), r.Note, r.Market, r.Currency,
		r.Status, validUntil, r.Version, r.CreatedAt.UTC().Format(time.RFC3339Nano), now())
	if err != nil {
		return fmt.Errorf("store: insert rule: %w", err)
	}
	return nil
}

// ListRules 加载全部规则（启动 Hydrate 用）。
func (s *Store) ListRules() ([]rules.Rule, error) {
	rows, err := s.db.Query(`SELECT id, code, direction, price_micros, note, market,
		currency, status, valid_until, version, created_at FROM rules ORDER BY id`)
	if err != nil {
		return nil, fmt.Errorf("store: list rules: %w", err)
	}
	defer rows.Close()
	var out []rules.Rule
	for rows.Next() {
		var r rules.Rule
		var price int64
		var dir, createdAt string
		var validUntil sql.NullString
		if err := rows.Scan(&r.ID, &r.Code, &dir, &price, &r.Note, &r.Market,
			&r.Currency, &r.Status, &validUntil, &r.Version, &createdAt); err != nil {
			return nil, fmt.Errorf("store: scan rule: %w", err)
		}
		r.Direction = rules.Direction(dir)
		r.Price = money.Micros(price)
		if r.CreatedAt, err = parseTime(createdAt); err != nil {
			return nil, fmt.Errorf("store: rule %s created_at %w", r.ID, err)
		}
		if validUntil.Valid {
			t, err := parseTime(validUntil.String)
			if err != nil {
				return nil, fmt.Errorf("store: rule %s valid_until %w", r.ID, err)
			}
			r.ValidUntil = &t
		}
		r.Triggered = r.Status == rules.StatusTriggered
		out = append(out, r)
	}
	return out, rows.Err()
}

// ApplyRuleTransition CAS 提交一次规则状态转移：仅当权威库中 (id, version,
// status) 与提案完全一致时更新并 version+1，返回提交后的新版本；不一致
// （已被其他提交抢先，或规则不存在）返回 rules.ErrStaleTransition。
// 这是规则状态变更的唯一写路径，调用方拿到新版本后才能改内存
// （rules.Engine.ApplyCommitted），保证「先落库、后改内存」的权威顺序。
func (s *Store) ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error) {
	res, err := s.db.Exec(`UPDATE rules SET status=?, version=version+1, updated_at=?
		WHERE id=? AND version=? AND status=?`,
		toStatus, now(), id, fromVersion, fromStatus)
	if err != nil {
		return 0, fmt.Errorf("store: apply rule transition: %w", err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return 0, fmt.Errorf("store: rule %s (v%d,%s)→%s: %w",
			id, fromVersion, fromStatus, toStatus, rules.ErrStaleTransition)
	}
	return fromVersion + 1, nil
}

// ---- 账户目录 ----

// Account 是账户目录条目（BRIEF v5：含资格字段与 generation 替换语义）。
type Account struct {
	AccountID     string    `json:"account_id"`
	TrdEnv        string    `json:"trd_env"`
	AccType       string    `json:"acc_type"`
	SimAccType    string    `json:"sim_acc_type"`
	TrdMarketAuth []string  `json:"trdmarket_auth"`
	AccStatus     string    `json:"acc_status"`
	Generation    int64     `json:"catalog_generation"`
	FirstSeen     time.Time `json:"first_seen"`
	ValidatedAt   time.Time `json:"validated_at"`
}

// CatalogMeta 是目录元数据。Generation=0 且 ReplacedAt 为 nil 表示从未有过
// 完整成功的账户刷新（身份未知），区别于「完整成功且真实为空」的目录
// （Generation>0）。
type CatalogMeta struct {
	Generation int64      `json:"generation"`
	ReplacedAt *time.Time `json:"replaced_at"`
}

// CatalogMeta 返回目录元数据（generation 单调递增，跨空目录不回退）。
func (s *Store) CatalogMeta() (CatalogMeta, error) {
	var m CatalogMeta
	var replacedAt sql.NullString
	if err := s.db.QueryRow(`SELECT generation, replaced_at FROM catalog_meta WHERE id=1`).
		Scan(&m.Generation, &replacedAt); err != nil {
		return CatalogMeta{}, fmt.Errorf("store: read catalog meta: %w", err)
	}
	if replacedAt.Valid {
		t, err := parseTime(replacedAt.String)
		if err != nil {
			return CatalogMeta{}, fmt.Errorf("store: catalog_meta replaced_at %w", err)
		}
		m.ReplacedAt = &t
	}
	return m, nil
}

// ReplaceAccounts 用一次「完整成功」的 Trd_GetAccList 结果整表替换目录
// （单事务，generation 递增）。已存在账户保留 first_seen；消失的账户随
// 替换退出目录。
//
// 完整性与内容是两个独立维度：完整性由调用方保证——只有确认完整成功的
// 响应才允许调用本方法，失败/不完整的响应绝不能走到这里（直接丢弃，
// 旧目录原样保留）。空列表是合法的完整结果（券商侧确实没有账户）：
// 事务性清空目录并推进 generation，使「最后一个被移除的账户」不会永远
// 滞留，身份不可用状态可以被如实表达。
func (s *Store) ReplaceAccounts(list []Account) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin replace accounts: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	firstSeen := map[string]string{}
	rows, err := tx.Query(`SELECT account_id, trd_env, first_seen FROM accounts`)
	if err != nil {
		return fmt.Errorf("store: read first_seen: %w", err)
	}
	for rows.Next() {
		var id, env, fs string
		if err := rows.Scan(&id, &env, &fs); err != nil {
			rows.Close()
			return fmt.Errorf("store: scan first_seen: %w", err)
		}
		firstSeen[id+"|"+env] = fs
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}

	// generation 存放在 catalog_meta（迁移 v2 保证单行存在），与 accounts
	// 表内容解耦：空目录替换后 generation 依旧单调递增。
	ts := now()
	res, err := tx.Exec(`UPDATE catalog_meta SET generation = generation + 1, replaced_at = ? WHERE id = 1`, ts)
	if err != nil {
		return fmt.Errorf("store: bump catalog generation: %w", err)
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return errors.New("store: catalog_meta 元数据行缺失（schema 损坏）")
	}
	var gen int64
	if err := tx.QueryRow(`SELECT generation FROM catalog_meta WHERE id = 1`).Scan(&gen); err != nil {
		return fmt.Errorf("store: read new generation: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM accounts`); err != nil {
		return fmt.Errorf("store: clear accounts: %w", err)
	}
	for _, a := range list {
		fs, ok := firstSeen[a.AccountID+"|"+a.TrdEnv]
		if !ok {
			fs = ts
		}
		auth, err := json.Marshal(a.TrdMarketAuth)
		if err != nil {
			return fmt.Errorf("store: marshal market auth: %w", err)
		}
		if _, err := tx.Exec(`INSERT INTO accounts
			(account_id, trd_env, acc_type, sim_acc_type, trdmarket_auth, acc_status, catalog_generation, first_seen, validated_at)
			VALUES (?,?,?,?,?,?,?,?,?)`,
			a.AccountID, a.TrdEnv, a.AccType, a.SimAccType, string(auth), a.AccStatus, gen, fs, ts); err != nil {
			return fmt.Errorf("store: insert account: %w", err)
		}
	}
	return tx.Commit()
}

// Accounts 返回当前目录（最新 generation 的全部条目）。
func (s *Store) Accounts() ([]Account, error) {
	rows, err := s.db.Query(`SELECT account_id, trd_env, acc_type, sim_acc_type,
		trdmarket_auth, acc_status, catalog_generation, first_seen, validated_at
		FROM accounts ORDER BY account_id`)
	if err != nil {
		return nil, fmt.Errorf("store: list accounts: %w", err)
	}
	defer rows.Close()
	var out []Account
	for rows.Next() {
		var a Account
		var auth, fs, va string
		if err := rows.Scan(&a.AccountID, &a.TrdEnv, &a.AccType, &a.SimAccType,
			&auth, &a.AccStatus, &a.Generation, &fs, &va); err != nil {
			return nil, fmt.Errorf("store: scan account: %w", err)
		}
		if err := json.Unmarshal([]byte(auth), &a.TrdMarketAuth); err != nil {
			return nil, fmt.Errorf("store: account %s/%s trdmarket_auth 损坏 %q: %w",
				a.AccountID, a.TrdEnv, auth, err)
		}
		if a.FirstSeen, err = parseTime(fs); err != nil {
			return nil, fmt.Errorf("store: account %s/%s first_seen %w", a.AccountID, a.TrdEnv, err)
		}
		if a.ValidatedAt, err = parseTime(va); err != nil {
			return nil, fmt.Errorf("store: account %s/%s validated_at %w", a.AccountID, a.TrdEnv, err)
		}
		out = append(out, a)
	}
	return out, rows.Err()
}

// ---- 持仓快照 ----

// PositionSnapshot 是一条持仓快照（键：account_id + trd_env + market + code）。
// Qty 为负表示空头；CostPrice 为 nil 表示券商未提供有效成本（绝不冒充 0）。
type PositionSnapshot struct {
	AccountID       string        `json:"account_id"`
	TrdEnv          string        `json:"trd_env"`
	Market          string        `json:"market"`
	Code            string        `json:"code"`
	Name            string        `json:"name"`
	Qty             money.Micros  `json:"qty"`
	CostPrice       *money.Micros `json:"cost_price"` // nil = 成本未知
	CurrentPrice    money.Micros  `json:"current_price"`
	Currency        string        `json:"currency"`
	QuoteAsOf       *time.Time    `json:"quote_as_of"`       // UTC；券商时间缺失时为 null
	QuoteTimeSource string        `json:"quote_time_source"` // broker / unknown
	RetrievedAt     time.Time     `json:"retrieved_at"`
}

// SnapshotBatch 是一个账户的完整快照批次。Exists=false 表示从未有过完整
// 批次（与「完整成功且真实空仓」区分——后者 Exists=true 且 Items 为空）。
type SnapshotBatch struct {
	AccountID   string
	Items       []PositionSnapshot
	RetrievedAt time.Time
	Exists      bool
}

// ReplaceSnapshots 整批替换某账户的持仓快照（单事务；要么整批一致要么不
// 更新）。空持仓是合法状态（清仓）：允许空列表，snapshot_meta 仍事务性
// 记录本次完整批次的时间，使空仓不会退化成「无数据」。
func (s *Store) ReplaceSnapshots(accountID, trdEnv string, retrievedAt time.Time, items []PositionSnapshot) error {
	tx, err := s.db.Begin()
	if err != nil {
		return fmt.Errorf("store: begin replace snapshots: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	ts := retrievedAt.UTC().Format(time.RFC3339Nano)
	if _, err := tx.Exec(`INSERT INTO snapshot_meta (account_id, trd_env, retrieved_at)
		VALUES (?,?,?)
		ON CONFLICT(account_id, trd_env) DO UPDATE SET retrieved_at=excluded.retrieved_at`,
		accountID, trdEnv, ts); err != nil {
		return fmt.Errorf("store: upsert snapshot meta: %w", err)
	}
	if _, err := tx.Exec(`DELETE FROM position_snapshots WHERE account_id=? AND trd_env=?`,
		accountID, trdEnv); err != nil {
		return fmt.Errorf("store: clear snapshots: %w", err)
	}
	for _, p := range items {
		var quoteAsOf any
		if p.QuoteAsOf != nil {
			quoteAsOf = p.QuoteAsOf.UTC().Format(time.RFC3339Nano)
		}
		var cost any
		if p.CostPrice != nil {
			cost = int64(*p.CostPrice)
		}
		if _, err := tx.Exec(`INSERT INTO position_snapshots
			(account_id, trd_env, market, code, name, qty_micros, cost_price_micros,
			 current_price_micros, currency, quote_as_of, quote_time_source, retrieved_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`,
			accountID, trdEnv, p.Market, p.Code, p.Name, int64(p.Qty), cost,
			int64(p.CurrentPrice), p.Currency, quoteAsOf, p.QuoteTimeSource,
			p.RetrievedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("store: insert snapshot %s: %w", p.Code, err)
		}
	}
	return tx.Commit()
}

// SnapshotBatch 加载某账户的完整快照批次（含空仓与「从未拉取」的区分）。
// 元数据与条目在**同一个读事务**内读取（复审 5075117679 finding 3）：
// 两条隐式事务之间若并发发生 ReplaceSnapshots，读到的 meta 与 rows 会
// 来自不同的已提交代——单事务保证返回的批次是某个一致的提交状态。
func (s *Store) SnapshotBatch(accountID, trdEnv string) (SnapshotBatch, error) {
	tx, err := s.db.Begin()
	if err != nil {
		return SnapshotBatch{}, fmt.Errorf("store: begin snapshot batch read: %w", err)
	}
	defer func() { _ = tx.Rollback() }() // 只读事务，Rollback 即结束

	var batch SnapshotBatch
	var metaAt string
	err = tx.QueryRow(`SELECT retrieved_at FROM snapshot_meta
		WHERE account_id=? AND trd_env=?`, accountID, trdEnv).Scan(&metaAt)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return SnapshotBatch{}, nil // 从未有过完整批次
	case err != nil:
		return SnapshotBatch{}, fmt.Errorf("store: read snapshot meta: %w", err)
	}
	batch.AccountID = accountID
	batch.Exists = true
	if batch.RetrievedAt, err = parseTime(metaAt); err != nil {
		return SnapshotBatch{}, fmt.Errorf("store: snapshot meta %s/%s retrieved_at %w", accountID, trdEnv, err)
	}

	rows, err := tx.Query(`SELECT account_id, trd_env, market, code, name, qty_micros,
		cost_price_micros, current_price_micros, currency, quote_as_of, quote_time_source, retrieved_at
		FROM position_snapshots WHERE account_id=? AND trd_env=? ORDER BY code`, accountID, trdEnv)
	if err != nil {
		return SnapshotBatch{}, fmt.Errorf("store: list snapshots: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var p PositionSnapshot
		var qty, cur int64
		var cost sql.NullInt64
		var quoteAsOf sql.NullString
		var retrievedAt string
		if err := rows.Scan(&p.AccountID, &p.TrdEnv, &p.Market, &p.Code, &p.Name,
			&qty, &cost, &cur, &p.Currency, &quoteAsOf, &p.QuoteTimeSource, &retrievedAt); err != nil {
			return SnapshotBatch{}, fmt.Errorf("store: scan snapshot: %w", err)
		}
		p.Qty, p.CurrentPrice = money.Micros(qty), money.Micros(cur)
		if cost.Valid {
			c := money.Micros(cost.Int64)
			p.CostPrice = &c
		}
		if quoteAsOf.Valid {
			t, err := parseTime(quoteAsOf.String)
			if err != nil {
				// quote_as_of 是可选字段：损坏时显式降级为 null/unknown
				// 并告警，绝不伪造一个看似合法的时间（Brief v5：未知/
				// 有歧义的时间保持 null/unknown）
				s.log.Warn("store: 快照 quote_as_of 损坏，降级为 null/unknown",
					"account", p.AccountID, "code", p.Code, "raw", quoteAsOf.String, "err", err)
				p.QuoteTimeSource = "unknown"
			} else {
				p.QuoteAsOf = &t
			}
		}
		if p.RetrievedAt, err = parseTime(retrievedAt); err != nil {
			return SnapshotBatch{}, fmt.Errorf("store: snapshot %s/%s %s retrieved_at %w",
				p.AccountID, p.TrdEnv, p.Code, err)
		}
		batch.Items = append(batch.Items, p)
	}
	return batch, rows.Err()
}

// withBoundedBusyConn 在携带截止时间的上下文下将单连接的 SQLite busy_timeout 收紧为短切片（<=25ms），
// 并在截止时间前按需短退避重试，归还连接池前恢复默认 5000ms，确保驱动锁等待严格服从 ctx 期限。
func (s *Store) withBoundedBusyConn(ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	return s.withBoundedBusyConnOn(s.db, true, ctx, fn)
}

func (s *Store) withBoundedBusyConnOn(db *sql.DB, restoreDefault bool, ctx context.Context, fn func(context.Context, *sql.Conn) error) error {
	if db == nil {
		db = s.db
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	deadline, hasDeadline := ctx.Deadline()
	if !hasDeadline {
		defer func() { _ = conn.Close() }()
		return fn(ctx, conn)
	}
	defer func() {
		if restoreDefault {
			_, _ = conn.ExecContext(context.Background(), `PRAGMA busy_timeout = 5000`)
		}
		_ = conn.Close()
	}()

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		rem := time.Until(deadline)
		if rem <= 0 {
			return context.DeadlineExceeded
		}
		stepMs := int(rem.Milliseconds())
		if stepMs > 25 {
			stepMs = 25
		}
		if stepMs < 1 {
			stepMs = 1
		}
		if _, err := conn.ExecContext(ctx, fmt.Sprintf("PRAGMA busy_timeout = %d", stepMs)); err != nil {
			return err
		}
		err := fn(ctx, conn)
		if err == nil {
			return nil
		}
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if !isBusy(err) {
			return err
		}
		rem = time.Until(deadline)
		if rem <= 5*time.Millisecond {
			return context.DeadlineExceeded
		}
		sleepDur := 10 * time.Millisecond
		if rem < sleepDur {
			sleepDur = rem
		}
		timer := time.NewTimer(sleepDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// RealSnapshotBatch 在单个只读事务内读取研究口径（trd_env='REAL'）的已验证持仓快照批次（回应 F5）。
func (s *Store) RealSnapshotBatch(researchAccount string) (SnapshotBatch, error) {
	return s.RealSnapshotBatchContext(context.Background(), researchAccount)
}

// RealSnapshotBatchContext 在请求截止时间约束下的单个只读事务内读取研究口径（trd_env='REAL'）的已验证持仓快照批次（回应 F5）：
//   - 严格只读 trd_env='REAL'，绝不混入 SIMULATE 模拟盘快照，也绝不使用模拟账户配置猜测实盘账户；
//   - 若 researchAccount 非空，仅匹配该实盘账户；
//   - 若 researchAccount 为空，仅当库内存在唯一 REAL 快照批次时采用，多账户歧义保持 Exists=false（覆盖未知）。
func (s *Store) RealSnapshotBatchContext(ctx context.Context, researchAccount string) (SnapshotBatch, error) {
	var out SnapshotBatch
	err := s.withBoundedBusyConn(ctx, func(runCtx context.Context, conn *sql.Conn) error {
		out = SnapshotBatch{}
		tx, err := conn.BeginTx(runCtx, &sql.TxOptions{ReadOnly: true})
		if err != nil {
			return fmt.Errorf("store: begin real snapshot batch read: %w", err)
		}
		defer func() { _ = tx.Rollback() }()

		pref := strings.TrimSpace(researchAccount)

		var chosenAcc, metaAt string
		if pref != "" {
			err = tx.QueryRowContext(runCtx, `SELECT account_id, retrieved_at FROM snapshot_meta
				WHERE account_id=? AND trd_env='REAL'`, pref).Scan(&chosenAcc, &metaAt)
			switch {
			case errors.Is(err, sql.ErrNoRows):
				return nil
			case err != nil:
				return fmt.Errorf("store: read real snapshot meta: %w", err)
			}
		} else {
			metaRows, qerr := tx.QueryContext(runCtx, `SELECT account_id, retrieved_at FROM snapshot_meta WHERE trd_env='REAL' ORDER BY account_id`)
			if qerr != nil {
				return fmt.Errorf("store: list real snapshot meta: %w", qerr)
			}
			type metaRec struct{ acc, at string }
			var recs []metaRec
			for metaRows.Next() {
				var r metaRec
				if err := metaRows.Scan(&r.acc, &r.at); err != nil {
					_ = metaRows.Close()
					return fmt.Errorf("store: scan real snapshot meta: %w", err)
				}
				recs = append(recs, r)
			}
			if err := metaRows.Close(); err != nil {
				return fmt.Errorf("store: close real snapshot meta: %w", err)
			}
			if len(recs) != 1 {
				return nil
			}
			chosenAcc, metaAt = recs[0].acc, recs[0].at
		}

		var batch SnapshotBatch
		batch.AccountID = chosenAcc
		batch.Exists = true
		if batch.RetrievedAt, err = parseTime(metaAt); err != nil {
			return fmt.Errorf("store: real snapshot meta %s retrieved_at %w", chosenAcc, err)
		}

		rows, err := tx.QueryContext(runCtx, `SELECT account_id, trd_env, market, code, name, qty_micros,
			cost_price_micros, current_price_micros, currency, quote_as_of, quote_time_source, retrieved_at
			FROM position_snapshots WHERE account_id=? AND trd_env='REAL' ORDER BY code`, chosenAcc)
		if err != nil {
			return fmt.Errorf("store: list real snapshots: %w", err)
		}
		defer rows.Close()
		for rows.Next() {
			var p PositionSnapshot
			var qty, cur int64
			var cost sql.NullInt64
			var quoteAsOf sql.NullString
			var retrievedAt string
			if err := rows.Scan(&p.AccountID, &p.TrdEnv, &p.Market, &p.Code, &p.Name,
				&qty, &cost, &cur, &p.Currency, &quoteAsOf, &p.QuoteTimeSource, &retrievedAt); err != nil {
				return fmt.Errorf("store: scan real snapshot: %w", err)
			}
			p.Qty, p.CurrentPrice = money.Micros(qty), money.Micros(cur)
			if cost.Valid {
				c := money.Micros(cost.Int64)
				p.CostPrice = &c
			}
			if quoteAsOf.Valid {
				if t, err := parseTime(quoteAsOf.String); err == nil {
					p.QuoteAsOf = &t
				} else {
					p.QuoteTimeSource = "unknown"
				}
			}
			if p.RetrievedAt, err = parseTime(retrievedAt); err != nil {
				return fmt.Errorf("store: real snapshot %s %s retrieved_at %w", chosenAcc, p.Code, err)
			}
			batch.Items = append(batch.Items, p)
		}
		if err := rows.Err(); err != nil {
			return err
		}
		out = batch
		return nil
	})
	return out, err
}
