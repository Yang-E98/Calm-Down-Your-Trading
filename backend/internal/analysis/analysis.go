// Package analysis 是 Phase 3A 的分析任务服务（BRIEF-20260910 v2，
// design-approved 2026-09-11；用户 High-risk 批准 3A 范围同日）。
//
// 边界（不可越过）：
//   - SQLite（store.AnalysisJob）是任务状态权威；本包的文件只是正文传输：
//     输入载荷与报告正文进私有不可变文件，数据库只存有界元数据/摘要/文件键。
//   - 发送给模型的数据由**代码白名单** Payload 决定：只有用户显式选定的
//     美股代码 + 公开行情字段。不含账户标识、数量、成本、计划原文、备注。
//   - 领取/完成走同一 Service；读文件 ≠ 领取，写文件 ≠ 完成。
//   - 本包只产出「解读与摘要」；到价触发一律走 rules 包的确定性规则，
//     报告不得包含供下单接口消费的指令（结果 schema 严格、未知字段拒绝）。
package analysis

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// 任务类型。3A 只批准 daily_report；其余 kind 在 3A 不接受（需要持仓/计划
// 上下文，不在用户批准的数据范围内）。常量保留供 3B/后续 Brief 使用。
const (
	KindPortfolioReview = "portfolio_review"
	KindMarketScan      = "market_scan"
	KindStrategyReview  = "strategy_review"
	KindDailyReport     = "daily_report"
)

// 大小与时间上限（Brief v2 §5）。
const (
	MaxInputBytes  = 1 << 20   // 输入载荷 1 MiB
	MaxResultBytes = 256 << 10 // 结果 256 KiB
	MaxMetaBytes   = 4 << 10   // 单条 SQLite 元数据 4 KiB（自检）
	SchemaVersion  = 1
	PromptVersion  = "daily_report/v1"

	// LeaseDuration 是领取成功到 Complete 被接受的墙钟上限（含模型、文件 I/O、
	// 短事务；grok 复审绑定解释）。不续租。
	LeaseDuration = 2 * time.Minute
	MaxAttempts   = 2

	// 手动 3A 任务的相对期限边界：默认 30 分钟，最长 24 小时。
	DefaultDeadline = 30 * time.Minute
	MaxDeadline     = 24 * time.Hour

	// M1 结构化失败分类与限流冷却期（BRIEF-20261207 v2 §2.1-E）。
	ErrorKindTransient      = "transient"
	ErrorKindQuotaExhausted = "quota_exhausted"
	ErrorKindAuthExpired    = "auth_expired"
	ErrorKindInvalidOutput  = "invalid_output"
	ErrorKindTimeout        = "timeout"

	QuotaCooldown = 6 * time.Hour
)

// PublicQuote 是允许发送给模型的公开行情字段（代码白名单，非提示词约束）。
// 金额是十进制字符串（与全系统 canonical JSON 一致）。
type PublicQuote struct {
	CurPrice        string     `json:"cur_price"`
	QuoteAsOf       *time.Time `json:"quote_as_of"`
	QuoteTimeSource string     `json:"quote_time_source"` // broker / unknown
	Suspended       bool       `json:"suspended"`
}

// Payload 是写入输入文件并返回给执行器的**全部**内容。新增字段必须重新过
// 用户数据范围批准；绝不在这里加 positions / rules / note / account。
type Payload struct {
	SchemaVersion int          `json:"schema_version"`
	TaskID        string       `json:"task_id"`
	Kind          string       `json:"kind"`
	Market        string       `json:"market"`
	Code          string       `json:"code"`
	AsOf          time.Time    `json:"as_of"`
	Deadline      time.Time    `json:"deadline"`
	PromptVersion string       `json:"prompt_version"`
	Quote         *PublicQuote `json:"quote"`
	// QuoteMissingReason 在 Quote 为 nil 时说明原因（opend_offline /
	// not_subscribed / quote_error），让模型如实写「资料不足」而不是编造。
	QuoteMissingReason string `json:"quote_missing_reason,omitempty"`
}

// Source 是报告中一条可验证的数据来源。
type Source struct {
	Name string `json:"name"`
	AsOf string `json:"as_of,omitempty"`
	URL  string `json:"url,omitempty"`
}

// Report 是执行器回传的结构化结论（daily_report/v1）。三条铁律的可机检部分：
// 非「资料不足」的报告必须有来源与失效条件；schema 严格，未知字段拒绝。
type Report struct {
	Summary          string   `json:"summary"`
	Detail           string   `json:"detail"`
	Stance           string   `json:"stance"` // bullish / bearish / neutral
	Reasons          []string `json:"reasons,omitempty"`
	Sources          []Source `json:"sources"`
	DataAsOf         string   `json:"data_as_of,omitempty"`
	Unknowns         []string `json:"unknowns,omitempty"`
	Invalidation     string   `json:"invalidation"`
	InsufficientData bool     `json:"insufficient_data"`
}

// CompleteRequest 是 REST complete 与文件 inbox 共用的回传体（同一校验器，支持 v1 与 v2 双版本严格解码 D4）。
type CompleteRequest struct {
	TaskID        string    `json:"task_id"`
	LeaseToken    string    `json:"lease_token"`
	Version       int       `json:"version"`
	SchemaVersion int       `json:"schema_version"`
	Report        Report    `json:"report"`
	ReportV2      *ReportV2 `json:"-"`
	ReportV3      *ReportV3 `json:"-"`
}

// MarshalJSON 按 SchemaVersion 输出对应的 v1、v2 或 v3 report 负载。
func (c CompleteRequest) MarshalJSON() ([]byte, error) {
	if c.SchemaVersion == SchemaVersionV3 && c.ReportV3 != nil {
		return json.Marshal(struct {
			TaskID        string   `json:"task_id"`
			LeaseToken    string   `json:"lease_token"`
			Version       int      `json:"version"`
			SchemaVersion int      `json:"schema_version"`
			Report        ReportV3 `json:"report"`
		}{
			TaskID:        c.TaskID,
			LeaseToken:    c.LeaseToken,
			Version:       c.Version,
			SchemaVersion: c.SchemaVersion,
			Report:        *c.ReportV3,
		})
	}
	if c.SchemaVersion == SchemaVersionV2 && c.ReportV2 != nil {
		return json.Marshal(struct {
			TaskID        string   `json:"task_id"`
			LeaseToken    string   `json:"lease_token"`
			Version       int      `json:"version"`
			SchemaVersion int      `json:"schema_version"`
			Report        ReportV2 `json:"report"`
		}{
			TaskID:        c.TaskID,
			LeaseToken:    c.LeaseToken,
			Version:       c.Version,
			SchemaVersion: c.SchemaVersion,
			Report:        *c.ReportV2,
		})
	}
	return json.Marshal(struct {
		TaskID        string `json:"task_id"`
		LeaseToken    string `json:"lease_token"`
		Version       int    `json:"version"`
		SchemaVersion int    `json:"schema_version"`
		Report        Report `json:"report"`
	}{
		TaskID:        c.TaskID,
		LeaseToken:    c.LeaseToken,
		Version:       c.Version,
		SchemaVersion: c.SchemaVersion,
		Report:        c.Report,
	})
}

// UnmarshalJSON 先对外层执行 DisallowUnknownFields，再按显式 schema_version 对内层 report 执行对应版本的 DisallowUnknownFields：
//   - schema_version == 1：任何未知字段（含 v2 的 holding_views / eval_summary）一律在 JSON 解码层直接拒绝；
//   - schema_version == 2：按 ReportV2 严格解码，未知/下单字段同样直接拒绝；
//   - 其他版本号：若内层为合法 JSON 对象，交由服务层统一返回 schema_version 不支持错误。
func (c *CompleteRequest) UnmarshalJSON(data []byte) error {
	var wire struct {
		TaskID        string          `json:"task_id"`
		LeaseToken    string          `json:"lease_token"`
		Version       int             `json:"version"`
		SchemaVersion int             `json:"schema_version"`
		Report        json.RawMessage `json:"report"`
	}
	if err := strictDecode(data, &wire); err != nil {
		return err
	}
	out := CompleteRequest{
		TaskID:        wire.TaskID,
		LeaseToken:    wire.LeaseToken,
		Version:       wire.Version,
		SchemaVersion: wire.SchemaVersion,
	}
	switch wire.SchemaVersion {
	case SchemaVersion:
		if len(wire.Report) > 0 {
			if err := strictDecode(wire.Report, &out.Report); err != nil {
				return err
			}
		}
	case SchemaVersionV2:
		if len(wire.Report) > 0 {
			var r2 ReportV2
			if err := strictDecode(wire.Report, &r2); err != nil {
				return err
			}
			out.ReportV2 = &r2
			out.Report = r2.ToV1()
		}
	case SchemaVersionV3:
		if len(wire.Report) > 0 {
			var r3 ReportV3
			if err := strictDecode(wire.Report, &r3); err != nil {
				return err
			}
			out.ReportV3 = &r3
			out.Report = r3.ToV1()
		}
	default:
		if len(wire.Report) > 0 {
			var dummy map[string]any
			if err := json.Unmarshal(wire.Report, &dummy); err != nil {
				return err
			}
		}
	}
	*c = out
	return nil
}

// FailRequest 是执行器上报本次尝试失败的请求体。
type FailRequest struct {
	TaskID     string `json:"task_id"`
	LeaseToken string `json:"lease_token"`
	Version    int    `json:"version"`
	Error      string `json:"error"`
	ErrorKind  string `json:"error_kind,omitempty"`
}

var validErrorKind = map[string]bool{
	"":                      true, // 缺省视为 transient，兼容既有调用方
	ErrorKindTransient:      true,
	ErrorKindQuotaExhausted: true,
	ErrorKindAuthExpired:    true,
	ErrorKindInvalidOutput:  true,
	ErrorKindTimeout:        true,
}

// ValidateErrorKind 校验结构化失败类别；未知值必须拒绝（400）。
func ValidateErrorKind(kind string) error {
	if !validErrorKind[kind] {
		return fmt.Errorf("未知 error_kind: %q", kind)
	}
	return nil
}

var validStance = map[string]bool{"bullish": true, "bearish": true, "neutral": true}

// ValidateReport 做结构校验。语义（是否真有证据）由人工/复盘判断，但机器
// 能挡的都挡：空摘要、非法 stance、非资料不足却没有来源/失效条件。
func ValidateReport(r Report) error {
	if strings.TrimSpace(r.Summary) == "" {
		return errors.New("summary 为必填")
	}
	if strings.TrimSpace(r.Detail) == "" {
		return errors.New("detail 为必填")
	}
	if !validStance[r.Stance] {
		return errors.New("stance 必须是 bullish / bearish / neutral")
	}
	if !r.InsufficientData {
		if len(r.Sources) == 0 {
			return errors.New("非资料不足的报告必须至少有一条 sources")
		}
		for i, s := range r.Sources {
			if strings.TrimSpace(s.Name) == "" {
				return fmt.Errorf("sources[%d].name 为空", i)
			}
		}
		if strings.TrimSpace(r.Invalidation) == "" {
			return errors.New("非资料不足的报告必须写明 invalidation（失效条件）")
		}
	}
	return nil
}

// ValidateCode 只接受 US.<TICKER> 形态（3A 仅美股、显式标的）。
func ValidateCode(code string) (string, error) {
	code = strings.ToUpper(strings.TrimSpace(code))
	if !strings.HasPrefix(code, "US.") {
		return "", errors.New("3A 只接受 US.<代码> 形态的美股标的")
	}
	tk := code[3:]
	if len(tk) == 0 || len(tk) > 12 {
		return "", errors.New("代码长度非法")
	}
	for _, c := range tk {
		if !(c >= 'A' && c <= 'Z') && !(c >= '0' && c <= '9') && c != '.' && c != '-' {
			return "", errors.New("代码只允许字母、数字、'.'、'-'")
		}
	}
	return code, nil
}

// NewUUID 生成 RFC 4122 v4 形态的随机 ID（文件名与任务 ID 的唯一来源；
// 路径绝不由请求字段拼接）。
func NewUUID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// isUUID 校验文件键成分：只允许 [0-9a-f-]，长度 36。
func isUUID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		switch i {
		case 8, 13, 18, 23:
			if c != '-' {
				return false
			}
		default:
			if !(c >= '0' && c <= '9') && !(c >= 'a' && c <= 'f') {
				return false
			}
		}
	}
	return true
}

// strictDecode 严格解码 JSON：未知字段拒绝（防止执行器夹带下单类字段）。
func strictDecode(raw []byte, v any) error {
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return errors.New("JSON 之后存在多余内容")
	}
	return nil
}
