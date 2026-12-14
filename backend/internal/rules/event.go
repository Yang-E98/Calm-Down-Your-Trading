package rules

import (
	"crypto/rand"
	"encoding/hex"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

// 出站事件状态（Brief v3 §6-E）。领域类型放在 rules，避免 store 依赖 trigger。
const (
	EventPending   = "PENDING"
	EventSending   = "SENDING"
	EventDelivered = "DELIVERED"
	EventBlocked   = "BLOCKED"
)

// 配置类 vs 永久类 BLOCKED，供 ntfy 从「未配置」变为「已配置」时自动收回。
const (
	BlockReasonConfig    = "config"
	BlockReasonPermanent = "permanent"
)

// TriggerEvent 是一次已 CAS 命中的到价事件出站行。
// UNIQUE(rule_id, rule_version) 保证同一规则版本至多一行；通知侧仍是 at-least-once。
type TriggerEvent struct {
	ID            string       `json:"id"`
	RuleID        string       `json:"rule_id"`
	RuleVersion   int          `json:"rule_version"`
	Code          string       `json:"code"`
	Direction     Direction    `json:"direction"`
	Price         money.Micros `json:"price"`
	Note          string       `json:"note"` // 触发时刻的原文快照
	CreatedAt     time.Time    `json:"created_at"`
	Status        string       `json:"status"`
	Attempt       int          `json:"attempt"`
	LastError     string       `json:"last_error,omitempty"`
	NextAttemptAt *time.Time   `json:"next_attempt_at,omitempty"`
	LeaseToken    string       `json:"lease_token,omitempty"`
	LeaseUntil    *time.Time   `json:"lease_until,omitempty"`
	DeliveredAt   *time.Time   `json:"delivered_at,omitempty"`
	BlockReason   string       `json:"block_reason,omitempty"`
}

// TriggeredCommitter 在同一 SQLite 事务里完成 active→triggered CAS 与 PENDING 插入。
type TriggeredCommitter interface {
	TransitionCommitter
	CommitTriggered(id string, fromVersion int, fromStatus string, ev TriggerEvent) (int, error)
}

// NewID 生成 128-bit 随机 hex（事件 id / 租约 token），避免为出站引入新依赖。
func NewID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(b[:]), nil
}
