// Package portfolio 提供真实持仓服务（BRIEF-20260827 v5，Phase 1）。
//
// 数据流：provider（OpenD adapter）→ 定点盈亏计算 → SQLite 快照 → API 信封。
// 核心语义：
//   - 账户解析状态机：配置账户直接采用；未配置时按「资格筛选 →
//     0/1/多候选」进入 identity_unavailable / 自动选定 / selection_required；
//     离线时以 SQLite 账户目录为唯一身份证据（generation=0 = 从未观察）
//   - 实时批次要么整批成功发布（并落快照），要么完全不发布——失败时回退
//     上一份完整快照（source=snapshot, stale=true），无快照则 503
//   - 盈亏在 int64 微单位定点域用 checked 运算完成，溢出即批次失败；
//     成本为零时盈亏比例诚实置 null（不是错误数据，是不可计算）
//   - TTL 缓存（默认 5s）避免高频拉取占用 OpenD
package portfolio

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
)

// 信封 source 取值。
const (
	SourceLive     = "live"
	SourceSnapshot = "snapshot"
)

// 503 降级状态错误码（Brief §2 账户与环境选择）。
const (
	CodeSelectionRequired   = "account_selection_required"
	CodeIdentityUnavailable = "account_identity_unavailable"
	CodeNoPositionData      = "no_position_data"
)

// Item 是持仓信封中的一条记录。金额/数量为十进制字符串（canonical JSON）。
// Qty 为负表示空头（side 字段冗余给出方向便于展示）；成本未知时
// cost_price / pl_value / pl_ratio 均为 null——绝不用 0 冒充。
type Item struct {
	Market          string        `json:"market"`
	Code            string        `json:"code"`
	Name            string        `json:"name"`
	Side            string        `json:"side"`       // LONG / SHORT（由数量符号导出）
	Qty             money.Micros  `json:"qty"`        // 负数 = 空头
	CostPrice       *money.Micros `json:"cost_price"` // nil = 券商未提供有效成本
	CurrentPrice    money.Micros  `json:"current_price"`
	PLValue         *money.Micros `json:"pl_value"` // nil = 成本未知，无法计算
	PLRatio         *money.Micros `json:"pl_ratio"` // 收益率=盈亏/|成本×数量|；成本未知或成本基数为零时 null
	Currency        string        `json:"currency"`
	QuoteAsOf       *time.Time    `json:"quote_as_of"`       // UTC RFC3339；未知时 null
	QuoteTimeSource string        `json:"quote_time_source"` // broker / unknown
}

// Envelope 是 /api/v1/positions 的响应契约（Brief §2 响应契约）。
type Envelope struct {
	Items       []Item    `json:"items"`
	RetrievedAt time.Time `json:"retrieved_at"` // live=本次取数时间；snapshot=快照原始取数时间
	Source      string    `json:"source"`       // live / snapshot
	Stale       bool      `json:"stale"`        // true 当且仅当 source=snapshot
	AccountID   string    `json:"account_id"`
	TrdEnv      string    `json:"trd_env"`
}

// Candidate 是降级响应中的候选账户。
type Candidate struct {
	AccountID  string `json:"account_id"`
	TrdEnv     string `json:"trd_env"`
	AccType    string `json:"acc_type"`
	SimAccType string `json:"sim_acc_type"`
	AccStatus  string `json:"acc_status"`
}

// StateError 是 portfolio 子系统的降级状态（HTTP 层映射为 503）。
// 只有 portfolio 降级；规则与其他 API 不受影响。
type StateError struct {
	Code       string      `json:"error_code"`
	Message    string      `json:"message"`    // 英文
	MessageZH  string      `json:"message_zh"` // 中文
	Candidates []Candidate `json:"candidates"` // 可为空（identity_unavailable / no_position_data）
}

func (e *StateError) Error() string { return e.Code + ": " + e.Message }

// Service 是持仓服务。broker 由 OpenD 守护循环随连接建立/断开注入。
type Service struct {
	log               *slog.Logger
	st                *store.Store
	configuredAccount string        // config trd.account_id；空 = 未配置
	ttl               time.Duration // 实时信封缓存时长
	now               func() time.Time

	mu       sync.Mutex
	broker   provider.Broker
	gen      uint64      // broker 代际：每次 SetBroker 递增（finding 1）
	selected *accountRef // 已解析的账户（自动选定或配置采用）
	cache    *Envelope   // 仅缓存 live 信封
	cacheAt  time.Time
}

type accountRef struct {
	ID     string
	TrdEnv string
}

func NewService(log *slog.Logger, st *store.Store, configuredAccount string) *Service {
	return &Service{
		log:               log,
		st:                st,
		configuredAccount: configuredAccount,
		ttl:               5 * time.Second,
		now:               time.Now,
	}
}

// StoreAndConfiguredAccount 暴露底层持久化句柄与配置账号，供研究口径（REAL）持仓快照只读复用。
func (s *Service) StoreAndConfiguredAccount() (*store.Store, string) {
	if s == nil {
		return nil, ""
	}
	return s.st, s.configuredAccount
}

// SetBroker 由 OpenD 守护循环调用：连接建立传入 adapter，断开传 nil。
//
// 连接代际语义（review 5073864346 finding 1 + 复审 5075117679 finding 1）：
// 每次连接状态变化递增代际计数并使 live 缓存与已选账户失效。所有会产生
// 持久副作用的提交（固化账户、刷新目录、落快照、发布缓存）都在锁内校验
// 代际后才执行——拿着旧 broker 引用的在途请求，在新代际安装后不可能再
// 污染任何状态。
func (s *Service) SetBroker(b provider.Broker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gen++
	s.broker = b
	s.cache, s.cacheAt = nil, time.Time{}
	s.selected = nil
}

// currentState 返回当前代际与 broker（请求开始时一次性捕获）。
func (s *Service) currentState() (uint64, provider.Broker) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.gen, s.broker
}

// Positions 返回持仓信封或降级状态错误（*StateError → HTTP 503）。
func (s *Service) Positions(ctx context.Context) (*Envelope, error) {
	// TTL 缓存命中（仅 live 信封）；代际捕获与缓存检查同锁完成
	s.mu.Lock()
	if s.cache != nil && s.now().Sub(s.cacheAt) < s.ttl {
		env := *s.cache
		s.mu.Unlock()
		return &env, nil
	}
	gen, broker := s.gen, s.broker
	s.mu.Unlock()

	acct, stateErr := s.resolveAccount(ctx, gen, broker)
	if stateErr != nil {
		return nil, stateErr
	}

	if broker != nil {
		env, snaps, err := s.buildLive(ctx, broker, acct)
		switch {
		case err != nil:
			// 实时批次失败（调用失败/转换失败/checked 运算失败）：不发布
			// 部分数据，回退上一份完整快照
			s.log.Warn("portfolio: 实时批次失败，回退快照", "account", acct.ID, "err", err)
		case s.commitLive(gen, acct, env, snaps):
			return env, nil
		default:
			// 代际已变（断线/重连发生在本请求进行中）：旧代际结果整体
			// 作废——不落快照、不发布缓存，按当前证据回退快照
			s.log.Warn("portfolio: broker 代际已变，作废在途实时批次", "account", acct.ID)
		}
	}
	return s.fromSnapshot(acct)
}

// commitLive 在锁内校验代际后原子提交实时批次：快照落库 + 缓存发布。
// SQLite 写在锁内完成（毫秒级），与 SetBroker 严格串行——代际检查通过后
// 不可能有新代际在提交中途安插进来。返回 false 表示代际已变、结果作废。
func (s *Service) commitLive(gen uint64, acct accountRef, env *Envelope, snaps []store.PositionSnapshot) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		return false
	}
	// 快照是离线回退的证据缓存：落库失败告警但不影响本次实时响应。
	// 空批次（清仓）同样落库——snapshot_meta 记录完整批次时间
	if err := s.st.ReplaceSnapshots(acct.ID, acct.TrdEnv, env.RetrievedAt, snaps); err != nil {
		s.log.Error("portfolio: 快照落库失败（本次实时数据不受影响）", "err", err)
	}
	s.cache, s.cacheAt = env, s.now()
	return true
}

// ---- 账户解析 ----

// eligible 资格筛选（Brief v5）委托给共享判定 provider.EligibleUSSimStock
// （与 opendcheck 同源，杜绝两处漂移）。资格不符的账户不得制造假歧义。
func eligible(env, status, simAccType string, marketAuth []string) bool {
	return provider.EligibleUSSimStock(env, status, simAccType, marketAuth)
}

func candidateFromProvider(a provider.Account) Candidate {
	return Candidate{AccountID: a.AccountID, TrdEnv: a.TrdEnv, AccType: a.AccType,
		SimAccType: a.SimAccType, AccStatus: a.AccStatus}
}

func candidateFromStore(a store.Account) Candidate {
	return Candidate{AccountID: a.AccountID, TrdEnv: a.TrdEnv, AccType: a.AccType,
		SimAccType: a.SimAccType, AccStatus: a.AccStatus}
}

func selectionRequired(cands []Candidate) *StateError {
	return &StateError{
		Code:       CodeSelectionRequired,
		Message:    "multiple eligible accounts; set trd.account_id in config",
		MessageZH:  "存在多个合格账户，请在配置 trd.account_id 中指定",
		Candidates: cands,
	}
}

func identityUnavailable() *StateError {
	return &StateError{
		Code:       CodeIdentityUnavailable,
		Message:    "no account identity evidence available",
		MessageZH:  "无任何可用的账户身份证据（OpenD 离线且无历史目录，或无合格账户）",
		Candidates: []Candidate{},
	}
}

// resolveAccount 解析当前应服务的账户。
func (s *Service) resolveAccount(ctx context.Context, gen uint64, broker provider.Broker) (accountRef, *StateError) {
	s.mu.Lock()
	if s.selected != nil {
		ref := *s.selected
		s.mu.Unlock()
		return ref, nil
	}
	s.mu.Unlock()

	// 在线：完整成功的账户列表是最高优先级证据，并顺带刷新目录
	if broker != nil {
		if accts, err := broker.Accounts(ctx); err == nil {
			s.commitCatalog(gen, accts)
			return s.resolveFromLive(gen, accts)
		} else {
			// 列表获取失败 ≠ 没有账户：按离线证据继续（目录原样保留）
			s.log.Warn("portfolio: 账户列表获取失败，改用缓存目录", "err", err)
		}
	}
	return s.resolveFromCatalog()
}

// resolveFromLive 用一次完整成功的实时账户列表解析。
func (s *Service) resolveFromLive(gen uint64, accts []provider.Account) (accountRef, *StateError) {
	var cands []Candidate
	var elig []provider.Account
	for _, a := range accts {
		if eligible(a.TrdEnv, a.AccStatus, a.SimAccType, a.TrdMarketAuth) {
			elig = append(elig, a)
			cands = append(cands, candidateFromProvider(a))
		}
	}
	if s.configuredAccount != "" {
		for _, a := range elig {
			if a.AccountID == s.configuredAccount {
				return s.adopt(gen, a.AccountID, a.TrdEnv, "配置账户已在线校验"), nil
			}
		}
		// 配置账户在完整列表中不存在/不合格：降级并告警（Brief v3 修订）
		s.log.Error("portfolio: 配置的 trd.account_id 不在合格账户列表中",
			"configured", s.configuredAccount, "eligible", len(elig))
		return accountRef{}, selectionRequired(cands)
	}
	switch len(elig) {
	case 0:
		return accountRef{}, identityUnavailable()
	case 1:
		return s.adopt(gen, elig[0].AccountID, elig[0].TrdEnv, "唯一合格账户自动选定"), nil
	default:
		return accountRef{}, selectionRequired(cands)
	}
}

// resolveFromCatalog 离线（或实时列表失败）时以 SQLite 目录为身份证据。
func (s *Service) resolveFromCatalog() (accountRef, *StateError) {
	// 配置账户：离线时直接采用（快照模式），重连后由 resolveFromLive 校验
	if s.configuredAccount != "" {
		return accountRef{ID: s.configuredAccount, TrdEnv: "SIMULATE"}, nil
	}
	meta, err := s.st.CatalogMeta()
	if err != nil {
		s.log.Error("portfolio: 读取目录元数据失败", "err", err)
		return accountRef{}, identityUnavailable()
	}
	if meta.Generation == 0 {
		// 从未有过完整成功的账户刷新：系统不假装知道它从未观察过的东西
		return accountRef{}, identityUnavailable()
	}
	accts, err := s.st.Accounts()
	if err != nil {
		s.log.Error("portfolio: 读取账户目录失败", "err", err)
		return accountRef{}, identityUnavailable()
	}
	var cands []Candidate
	var elig []store.Account
	for _, a := range accts {
		if eligible(a.TrdEnv, a.AccStatus, a.SimAccType, a.TrdMarketAuth) {
			elig = append(elig, a)
			cands = append(cands, candidateFromStore(a))
		}
	}
	switch len(elig) {
	case 0:
		return accountRef{}, identityUnavailable()
	case 1:
		// 历史唯一合格账户：快照模式服务（不固化 selected——重连后仍需实时校验）
		return accountRef{ID: elig[0].AccountID, TrdEnv: elig[0].TrdEnv}, nil
	default:
		return accountRef{}, selectionRequired(cands)
	}
}

// adopt 在代际未变时固化选定账户（此后同代际内不再重复解析）。
// 代际已变时不固化——但本请求仍可用该账户继续（证据来自本请求的完整
// 列表），后续提交会再次做代际校验。
func (s *Service) adopt(gen uint64, id, trdEnv, reason string) accountRef {
	s.mu.Lock()
	if s.gen == gen {
		s.selected = &accountRef{ID: id, TrdEnv: trdEnv}
	}
	s.mu.Unlock()
	s.log.Info("portfolio: 账户已选定", "account", id, "trd_env", trdEnv, "reason", reason)
	return accountRef{ID: id, TrdEnv: trdEnv}
}

// commitCatalog 在锁内校验代际后用完整成功的账户列表整表替换 SQLite
// 目录——旧代际的在途账户列表不得覆盖新代际刷新的目录。
// 刷新失败只告警：目录是离线期的证据缓存，刷新失败不阻断在线路径。
func (s *Service) commitCatalog(gen uint64, accts []provider.Account) {
	list := make([]store.Account, 0, len(accts))
	for _, a := range accts {
		list = append(list, store.Account{
			AccountID: a.AccountID, TrdEnv: a.TrdEnv, AccType: a.AccType,
			SimAccType: a.SimAccType, TrdMarketAuth: a.TrdMarketAuth, AccStatus: a.AccStatus,
		})
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.gen != gen {
		s.log.Warn("portfolio: broker 代际已变，作废在途账户目录刷新")
		return
	}
	if err := s.st.ReplaceAccounts(list); err != nil {
		s.log.Error("portfolio: 账户目录刷新失败（旧目录保留）", "err", err)
	}
}

// ---- 实时批次 ----

// buildLive 拉取实时持仓并构建信封与快照批次。纯获取+计算，**无任何
// 持久副作用**——落库与缓存发布由 commitLive 在代际校验后完成。
// 任何一步失败都返回错误、不留部分状态。
func (s *Service) buildLive(ctx context.Context, broker provider.Broker, acct accountRef) (*Envelope, []store.PositionSnapshot, error) {
	positions, err := broker.Positions(ctx, acct.ID, acct.TrdEnv)
	if err != nil {
		return nil, nil, fmt.Errorf("持仓拉取失败: %w", err)
	}

	// 报价合并：报价失败不算批次失败——持仓自带市价同样来自本次实时调用，
	// 只是缺少券商观察时间，诚实标注 unknown（Brief 时间契约）
	quoteByCode := map[string]provider.Quote{}
	if len(positions) > 0 {
		codes := make([]string, 0, len(positions))
		for _, p := range positions {
			codes = append(codes, p.Code)
		}
		if err := broker.Subscribe(ctx, codes); err != nil {
			s.log.Warn("portfolio: 行情订阅失败，报价可能不可用", "err", err)
		}
		if quotes, err := broker.BasicQuotes(ctx, codes); err != nil {
			s.log.Warn("portfolio: 报价获取失败，使用持仓自带市价（时间未知）", "err", err)
		} else {
			for _, q := range quotes {
				quoteByCode[q.Code] = q
			}
		}
	}

	retrievedAt := s.now().UTC()
	items := make([]Item, 0, len(positions))
	snaps := make([]store.PositionSnapshot, 0, len(positions))
	for _, p := range positions {
		cur := p.CurrentPrice
		var quoteAsOf *time.Time
		quoteSrc := provider.QuoteTimeSourceUnknown
		if q, ok := quoteByCode[p.Code]; ok {
			cur = q.CurPrice
			quoteAsOf, quoteSrc = q.QuoteAsOf, q.QuoteTimeSource
		}
		item, err := buildItem(p, cur, quoteAsOf, quoteSrc)
		if err != nil {
			// checked 运算失败（溢出）：整批拒绝，不污染快照
			return nil, nil, fmt.Errorf("标的 %s 定点计算失败（整批拒绝）: %w", p.Code, err)
		}
		items = append(items, item)
		snaps = append(snaps, store.PositionSnapshot{
			AccountID: acct.ID, TrdEnv: acct.TrdEnv, Market: p.Market, Code: p.Code,
			Name: p.Name, Qty: p.Qty, CostPrice: p.CostPrice, CurrentPrice: cur,
			Currency: p.Currency, QuoteAsOf: quoteAsOf, QuoteTimeSource: quoteSrc,
			RetrievedAt: retrievedAt,
		})
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Code < items[j].Code })

	return &Envelope{
		Items: items, RetrievedAt: retrievedAt,
		Source: SourceLive, Stale: false,
		AccountID: acct.ID, TrdEnv: acct.TrdEnv,
	}, snaps, nil
}

// buildItem 在定点域计算盈亏（多空通用，数量符号编码方向）：
//
//	盈亏金额 = (现价 − 成本) × 数量（空头数量为负，公式自然成立）
//	收益率  = 盈亏金额 ÷ |成本 × 数量|（多头 = (现−成)/成；空头方向自动正确）
//
// 成本未知（nil）时盈亏金额与收益率均为 null；成本基数为零时收益率 null。
// 溢出返回错误（checked 运算失败 → 整批拒绝）。
func buildItem(p provider.Position, cur money.Micros, quoteAsOf *time.Time, quoteSrc string) (Item, error) {
	side := "LONG"
	if p.Qty < 0 {
		side = "SHORT"
	}
	item := Item{
		Market: p.Market, Code: p.Code, Name: p.Name, Side: side,
		Qty: p.Qty, CostPrice: p.CostPrice, CurrentPrice: cur,
		Currency:  p.Currency,
		QuoteAsOf: quoteAsOf, QuoteTimeSource: quoteSrc,
	}
	if p.CostPrice == nil {
		return item, nil // 成本未知：盈亏诚实置 null
	}
	diff, err := money.Sub(cur, *p.CostPrice)
	if err != nil {
		return Item{}, err
	}
	plValue, err := money.Mul(diff, p.Qty)
	if err != nil {
		return Item{}, err
	}
	item.PLValue = &plValue
	costBasis, err := money.Mul(*p.CostPrice, p.Qty)
	if err != nil {
		return Item{}, err
	}
	if costBasis < 0 {
		// checked 绝对值：|MinInt64| 不可表示，朴素取负会回绕成原值并
		// 产出错误符号的收益率——溢出必须整批拒绝（复审 finding 4）
		if costBasis, err = money.Sub(0, costBasis); err != nil {
			return Item{}, err
		}
	}
	if costBasis != 0 {
		r, err := money.Div(plValue, costBasis)
		if err != nil {
			return Item{}, err
		}
		item.PLRatio = &r
	}
	return item, nil
}

// ---- 快照回退 ----

// fromSnapshot 返回上一份完整快照批次。空仓（Exists=true 且零条目）返回
// 空信封——只有「从未有过完整批次」才是 no_position_data（503）。
func (s *Service) fromSnapshot(acct accountRef) (*Envelope, error) {
	batch, err := s.st.SnapshotBatch(acct.ID, acct.TrdEnv)
	if err != nil {
		s.log.Error("portfolio: 快照读取失败", "err", err)
		batch = store.SnapshotBatch{}
	}
	if !batch.Exists {
		return nil, &StateError{
			Code:       CodeNoPositionData,
			Message:    "no live data and no snapshot available",
			MessageZH:  "OpenD 不可用且无历史快照",
			Candidates: []Candidate{},
		}
	}
	items := make([]Item, 0, len(batch.Items))
	for _, sn := range batch.Items {
		p := provider.Position{Market: sn.Market, Code: sn.Code, Name: sn.Name,
			Qty: sn.Qty, CostPrice: sn.CostPrice, CurrentPrice: sn.CurrentPrice,
			Currency: sn.Currency}
		item, err := buildItem(p, sn.CurrentPrice, sn.QuoteAsOf, sn.QuoteTimeSource)
		if err != nil {
			// 历史快照在写入时已通过同样的 checked 运算，此处失败意味着
			// 数据损坏——诚实报 503 而不是返回错误数字
			s.log.Error("portfolio: 快照定点计算失败（疑似数据损坏）", "code", sn.Code, "err", err)
			return nil, &StateError{
				Code:       CodeNoPositionData,
				Message:    "snapshot data unusable",
				MessageZH:  "历史快照数据不可用（定点计算失败）",
				Candidates: []Candidate{},
			}
		}
		items = append(items, item)
	}
	sort.Slice(items, func(i, j int) bool { return items[i].Code < items[j].Code })
	return &Envelope{
		// 信封 retrieved_at = 批次元数据时间（诚实新鲜度，绝不冒充现在）
		Items: items, RetrievedAt: batch.RetrievedAt,
		Source: SourceSnapshot, Stale: true,
		AccountID: acct.ID, TrdEnv: acct.TrdEnv,
	}, nil
}

// AsStateError 把错误解包为 *StateError（HTTP 层 503 映射用）。
func AsStateError(err error) (*StateError, bool) {
	var se *StateError
	ok := errors.As(err, &se)
	return se, ok
}
