// Package rules 是确定性规则引擎：目标价、止损价等触发判断。
//
// 设计原则（见 docs/01-architecture.md）：
//   - 触发交易信号的必须是确定性规则，LLM 只负责解读，绝不产生交易指令；
//   - 规则来自用户录入的「交易计划」（买入时强制填写目标价/止损价/理由）。
//
// Phase 1（BRIEF-20260827 v5）：价格改用 money.Micros 定点比较，杜绝浮点
// 误差导致的误触发/漏触发；SQLite 为权威源——写入顺序「落库→Publish」，
// 启动时 Hydrate 全量加载（见 internal/store 与 server.handleAddRule）。
package rules

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

// Direction 表示价格触发方向。
type Direction string

const (
	// Above 价格上穿目标（止盈提醒）
	Above Direction = "above"
	// Below 价格下穿目标（止损提醒）
	Below Direction = "below"
)

// 规则状态（Brief §2 领域模型）。
const (
	StatusActive    = "active"
	StatusTriggered = "triggered"
	StatusExpired   = "expired"
	StatusDisabled  = "disabled"
)

// Rule 是一条目标价规则，对应交易计划中的一个触发点。
// Price 在 JSON 中是十进制字符串（canonical JSON 契约，见 internal/money）。
type Rule struct {
	ID         string       `json:"id"`
	Code       string       `json:"code"`      // 标的代码，如 US.AAPL
	Direction  Direction    `json:"direction"` // above=向上触发 below=向下触发
	Price      money.Micros `json:"price"`     // 触发价（定点微单位）
	Note       string       `json:"note"`      // 建立规则时写下的理由，触发时原样推送给用户
	Market     string       `json:"market"`    // 市场，默认 US
	Currency   string       `json:"currency"`  // 币种，默认 USD
	Status     string       `json:"status"`    // active / triggered / expired / disabled
	ValidUntil *time.Time   `json:"valid_until,omitempty"`
	Version    int          `json:"version"`
	CreatedAt  time.Time    `json:"created_at"`
	// Triggered 与 Status 同步维护（=Status==triggered），供旧客户端过渡使用
	Triggered bool `json:"triggered"`
}

// Trigger 表示一次已提交的规则命中（先落库成功，后进入通知链路）。
type Trigger struct {
	Rule    Rule         `json:"rule"`
	Price   money.Micros `json:"price"` // 触发时的市场价
	At      time.Time    `json:"at"`
	EventID string       `json:"event_id,omitempty"` // 同事务插入的 trigger_events.id；仅日志，不直接 Send
}

// Transition 是 Evaluate / ExpireDue 提出的一次状态转移提案。提案本身不改变任何状态；
// 权威顺序是「SQLite CAS 提交成功 → ApplyCommitted 应用到内存」，保证
// DB 写失败时内存与权威库不会分叉。
type Transition struct {
	Rule  Rule         // 提案所基于的规则快照（含当时的 status/version）
	To    string       // 目标状态：triggered / expired
	Price money.Micros // 评估时的市场价
	At    time.Time    // 评估时刻
}

// ErrStaleTransition 表示 CAS 未命中：权威库中该规则的状态/版本已被其他
// 提交抢先推进（或规则已不存在）。提案作废即可，下一轮评估自然收敛，
// 绝不会因此重复通知。由持久层（internal/store）返回。
var ErrStaleTransition = errors.New("rules: 状态转移提案已过期（权威库版本/状态不匹配）")

// TransitionCommitter 由持久层实现：仅当权威库中 (id, version, status) 与
// 提案完全一致时提交转移并返回新版本，否则返回 ErrStaleTransition。
type TransitionCommitter interface {
	ApplyRuleTransition(id string, fromVersion int, fromStatus, toStatus string) (int, error)
}

// Engine 是内存态规则引擎（并发安全）。权威数据在 SQLite，Engine 只是
// 行情评估用的热缓存：启动 Hydrate 加载，新增走 Prepare→落库→Publish。
type Engine struct {
	mu    sync.RWMutex
	rules map[string]*Rule
	seq   int
}

func NewEngine() *Engine {
	return &Engine{rules: make(map[string]*Rule)}
}

// Prepare 补全一条新规则（分配 ID、时间、默认值），但不加入引擎。
// 调用方应先把返回值持久化成功后再 Publish——保证 DB 写失败不产生幽灵规则。
func (e *Engine) Prepare(r Rule) Rule {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.seq++
	r.ID = fmt.Sprintf("r%d", e.seq)
	r.CreatedAt = time.Now()
	r.Status = StatusActive
	r.Triggered = false
	if r.Market == "" {
		r.Market = "US"
	}
	if r.Currency == "" {
		r.Currency = "USD"
	}
	if r.Version == 0 {
		r.Version = 1
	}
	return r
}

// Publish 把已持久化的规则加入引擎。
func (e *Engine) Publish(r Rule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules[r.ID] = &r
}

// Add = Prepare + Publish，仅供无持久化场景（测试）使用。
func (e *Engine) Add(r Rule) Rule {
	r = e.Prepare(r)
	e.Publish(r)
	return r
}

// Hydrate 用持久化数据整体重建引擎（启动时调用），并恢复 ID 序号。
func (e *Engine) Hydrate(list []Rule) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.rules = make(map[string]*Rule, len(list))
	maxSeq := 0
	for i := range list {
		r := list[i]
		e.rules[r.ID] = &r
		if n, err := strconv.Atoi(strings.TrimPrefix(r.ID, "r")); err == nil && n > maxSeq {
			maxSeq = n
		}
	}
	e.seq = maxSeq
}

// List 返回全部规则。
func (e *Engine) List() []Rule {
	e.mu.RLock()
	defer e.mu.RUnlock()
	out := make([]Rule, 0, len(e.rules))
	for _, r := range e.rules {
		out = append(out, *r)
	}
	return out
}

// expiredAt 是过期的唯一判定：严格晚于 valid_until 才算过期（恰等于不过期）。
// 行情评估与时间扫描共用，保证两条路径边界一致。
func expiredAt(r *Rule, now time.Time) bool {
	return r.ValidUntil != nil && now.After(*r.ValidUntil)
}

// Evaluate 用最新价评估某标的的所有活跃规则，返回状态转移提案（触发与
// 过期）。只读、不改内存——提案必须先落库成功再由 ApplyCommitted 应用，
// 见 EvaluateAndCommitQualified。定点整数比较，无浮点误差。
func (e *Engine) Evaluate(code string, price money.Micros) []Transition {
	now := time.Now()
	e.mu.RLock()
	defer e.mu.RUnlock()
	var out []Transition
	for _, r := range e.rules {
		if r.Code != code || r.Status != StatusActive {
			continue
		}
		if expiredAt(r, now) {
			out = append(out, Transition{Rule: *r, To: StatusExpired, Price: price, At: now})
			continue
		}
		hit := (r.Direction == Above && price >= r.Price) ||
			(r.Direction == Below && price <= r.Price)
		if hit {
			out = append(out, Transition{Rule: *r, To: StatusTriggered, Price: price, At: now})
		}
	}
	return out
}

// ApplyCommitted 把已在权威库提交成功的状态/版本应用到内存。只接受比
// 当前内存版本更新的提交，防止乱序回放旧状态。
func (e *Engine) ApplyCommitted(id, status string, version int) {
	e.mu.Lock()
	defer e.mu.Unlock()
	r, ok := e.rules[id]
	if !ok || version <= r.Version {
		return
	}
	r.Status = status
	r.Triggered = status == StatusTriggered
	r.Version = version
}

// ExpireDue 把 valid_until 已过的 active 规则转为 expired，不依赖行情、
// 不需要资格令牌（过期不是到价命中），不写出站、不通知（BRIEF-20261020）。
// 读锁下收集提案，释放锁后逐条 CAS，成功再 ApplyCommitted。
//
// 失败语义：落库失败的规则内存不前进，下一轮扫描重试；部分成功照常应用；
// ErrStaleTransition（行情路径已抢先触发/过期）静默跳过。返回成功提交数。
func (e *Engine) ExpireDue(st TransitionCommitter, now time.Time) (int, error) {
	e.mu.RLock()
	var props []Transition
	for _, r := range e.rules {
		if r.Status == StatusActive && expiredAt(r, now) {
			props = append(props, Transition{Rule: *r, To: StatusExpired, At: now})
		}
	}
	e.mu.RUnlock()

	n := 0
	var errs []error
	for _, tr := range props {
		ok, err := e.commitExpiry(st, tr)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if ok {
			n++
		}
	}
	return n, errors.Join(errs...)
}

// commitExpiry 提交一条过期提案；stale 视为未提交且无错误。
func (e *Engine) commitExpiry(st TransitionCommitter, tr Transition) (bool, error) {
	newVer, err := st.ApplyRuleTransition(tr.Rule.ID, tr.Rule.Version, tr.Rule.Status, StatusExpired)
	if errors.Is(err, ErrStaleTransition) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("rules: 提交 %s 的转移 %s→%s 失败: %w",
			tr.Rule.ID, tr.Rule.Status, StatusExpired, err)
	}
	e.ApplyCommitted(tr.Rule.ID, StatusExpired, newVer)
	return true, nil
}

// EvaluateAndCommitQualified 是运行时到价的唯一提交入口。调用方必须在
// rights 读锁仍持有时进入；stillValid 在方法内再次比对 QualifyToken，
// 不得在内部再拿同一把 RWMutex（Go 的 RWMutex 不可重入）。
//
// stillValid 第一次为假 → 整轮零 CAS。命中走 CommitTriggered（CAS+PENDING
// 同事务）；过期仍走 ApplyRuleTransition，不插出站。返回的 Trigger 已对应
// 插入成功的事件，调用方只打日志，禁止直接 notifier.Send。
func (e *Engine) EvaluateAndCommitQualified(st TriggeredCommitter, stillValid func() bool, code string, price money.Micros) ([]Trigger, error) {
	if stillValid == nil || !stillValid() {
		return nil, nil
	}
	var hits []Trigger
	var errs []error
	for _, tr := range e.Evaluate(code, price) {
		if !stillValid() {
			break // 资格已变：剩余提案一律不提交
		}
		if tr.To == StatusExpired {
			if _, err := e.commitExpiry(st, tr); err != nil {
				errs = append(errs, err)
			}
			continue
		}
		if tr.To != StatusTriggered {
			continue
		}
		eid, err := NewID()
		if err != nil {
			errs = append(errs, fmt.Errorf("rules: 生成事件 id 失败: %w", err))
			continue
		}
		ev := TriggerEvent{
			ID:          eid,
			RuleID:      tr.Rule.ID,
			RuleVersion: tr.Rule.Version + 1,
			Code:        tr.Rule.Code,
			Direction:   tr.Rule.Direction,
			Price:       tr.Price,
			Note:        tr.Rule.Note,
			CreatedAt:   tr.At,
			Status:      EventPending,
		}
		newVer, err := st.CommitTriggered(tr.Rule.ID, tr.Rule.Version, tr.Rule.Status, ev)
		if errors.Is(err, ErrStaleTransition) {
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("rules: 提交 %s 的命中出站失败: %w", tr.Rule.ID, err))
			continue
		}
		e.ApplyCommitted(tr.Rule.ID, StatusTriggered, newVer)
		r := tr.Rule
		r.Status = StatusTriggered
		r.Triggered = true
		r.Version = newVer
		hits = append(hits, Trigger{Rule: r, Price: tr.Price, At: tr.At, EventID: eid})
	}
	return hits, errors.Join(errs...)
}
