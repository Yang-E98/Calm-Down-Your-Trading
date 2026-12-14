package trigger

import (
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// 质量门取值（Brief v3 §6-C）。日志可用 REALTIME 表示 QUALIFIED，判定依据是 QotRight。
const (
	QualityReject          = "REJECT"
	QualityUnknownTime     = "UNKNOWN_TIME"
	QualityStale           = "STALE"
	QualityFuture          = "FUTURE"
	QualityWrongGeneration = "WRONG_GENERATION"
	QualityDegraded        = "DEGRADED"
	QualityQualified       = "QUALIFIED"
)

// pinned QotRight。QUALIFIED 仅 raw 恰好属于白名单；未知/新枚举 fail-closed。
// Level3=6 来源：官方 moomoo-api 10.10.7008 Qot_Common.proto QotRight_Level3，
// 见 BRIEF-20260907-phase2-us-lv3.md。禁止 raw>=2 这类范围比较。
const (
	QotRightUnknow int32 = 0
	QotRightBmp    int32 = 1
	QotRightLevel1 int32 = 2
	QotRightLevel2 int32 = 3
	QotRightSF     int32 = 4
	QotRightNo     int32 = 5
	QotRightLevel3 int32 = 6
)

// QuoteEvent 是入队的行情事件。
type QuoteEvent struct {
	Quote          provider.Quote
	ReceivedAt     time.Time
	ConnGeneration uint64
	UsQotRight     int32
	UsKnown        bool
	Session        string
	Suspended      bool
}

func AllowsUSRealtime(raw int32, known bool) bool {
	if !known {
		return false
	}
	switch raw {
	case QotRightLevel1, QotRightLevel2, QotRightLevel3:
		return true
	default:
		return false
	}
}

// Classify 按 Brief 表顺序拒绝。stale/future 用 received_at 与 quote_as_of 比较（恰好等于阈值放行）。
func Classify(ev QuoteEvent, currentGen uint64, tok QualifyToken, staleAfter, maxFutureSkew time.Duration) string {
	if ev.Suspended || ev.Quote.Code == "" {
		return QualityReject
	}
	if ev.ConnGeneration != currentGen {
		return QualityWrongGeneration
	}
	if ev.Quote.QuoteAsOf == nil || ev.Quote.QuoteTimeSource != provider.QuoteTimeSourceBroker {
		return QualityUnknownTime
	}
	if ev.ReceivedAt.Sub(*ev.Quote.QuoteAsOf) > staleAfter {
		return QualityStale
	}
	if ev.Quote.QuoteAsOf.Sub(ev.ReceivedAt) > maxFutureSkew {
		return QualityFuture
	}
	if !tok.AllowsTrigger() || !AllowsUSRealtime(ev.UsQotRight, ev.UsKnown) {
		return QualityDegraded
	}
	return QualityQualified
}
