package provider

import (
	"math"
	"time"
)

// 报价观察时间契约（BRIEF-20260827 v5 §2，design-approved）：
//   - 优先使用 BasicQot 的 updateTimestamp（绝对 Unix 时间戳，秒）；
//   - 仅当 timestamp 缺失（0）时，才解析无时区的 updateTime 字符串，且必须
//     按标的市场的 IANA 时区解析——官方明确美股字符串为美东时间
//     （America/New_York），绝不按主机时区或 UTC 直接解析；
//   - DST 切换导致本地时间不存在或有歧义、或任何解析失败时，返回
//     nil + "unknown"——绝不用拉取时间冒充观察时间，也绝不猜测；
//   - 输出统一为 UTC。

// 市场 → IANA 时区。Phase 1 只处理美股；未知市场诚实返回 unknown。
var marketTZ = map[string]string{
	"US": "America/New_York",
}

const brokerTimeLayout = "2006-01-02 15:04:05"

// maxSaneUnixSeconds 是 9999-12-31T23:59:59Z 的 Unix 秒数——RFC3339/JSON
// 可编码的时间上限。有限但越界的 timestamp（如 1e300）若直接做
// float→int64 转换，结果是实现相关的未定义值，还可能产出无法 JSON 编码
// 的时间；此处显式限幅。越界属于「非零非法」：时间证据已损坏，直接返回
// null/unknown，**不回退** updateTime（见 ParseQuoteTime 语义注释）。
const maxSaneUnixSeconds = 253402300799

// ParseQuoteTime 按上述契约解析券商报价时间。
// updateTimestamp 单位为秒（浮点，可含亚秒）。三种情形（复审 5075117679
// finding 2 澄清的语义）：
//   - 0 = pb 可选字段缺失：允许回退 updateTime 字符串路径（Brief"仅当
//     缺失时才解析 updateTime"）；
//   - 有效范围内的正值：直接采用；
//   - 非零但非法（负值/NaN/±Inf/超出 RFC3339 可编码范围）：券商时间数据
//     本身不可信，直接 null/unknown——**不回退**，同源的字符串字段不能
//     作为可信替代证据。
func ParseQuoteTime(updateTimestamp float64, updateTime, market string) (*time.Time, string) {
	switch {
	case updateTimestamp == 0:
		// 缺失：进入 updateTime 回退路径
	case updateTimestamp > 0 && updateTimestamp <= maxSaneUnixSeconds &&
		!math.IsNaN(updateTimestamp):
		sec, frac := math.Modf(updateTimestamp)
		t := time.Unix(int64(sec), int64(frac*1e9)).UTC()
		return &t, QuoteTimeSourceBroker
	default:
		// 非零非法：时间证据已损坏，诚实 unknown
		return nil, QuoteTimeSourceUnknown
	}
	if updateTime == "" {
		return nil, QuoteTimeSourceUnknown
	}
	tzName, ok := marketTZ[market]
	if !ok {
		return nil, QuoteTimeSourceUnknown
	}
	loc, err := time.LoadLocation(tzName)
	if err != nil {
		return nil, QuoteTimeSourceUnknown
	}
	t, err := time.ParseInLocation(brokerTimeLayout, updateTime, loc)
	if err != nil {
		return nil, QuoteTimeSourceUnknown
	}
	// DST 诚实性检查：time.ParseInLocation 对不存在的本地时间（春季跳变，
	// 如 NY 3 月第二个周日 02:30）会静默规范化到别的时刻，对歧义时间
	// （秋季回拨，如 01:30 出现两次）会静默选择其一。两种情况下把解析
	// 结果格式化回本地字符串都与输入不一致或存在双解，此处显式拒绝：
	//   - 往返不一致 → 本地时间不存在，被规范化过 → unknown
	//   - ±1 小时存在第二个映射到同一本地字符串的时刻 → 歧义 → unknown
	if t.Format(brokerTimeLayout) != updateTime {
		return nil, QuoteTimeSourceUnknown
	}
	for _, d := range []time.Duration{-time.Hour, time.Hour} {
		alt := t.Add(d)
		if alt.In(loc).Format(brokerTimeLayout) == updateTime {
			return nil, QuoteTimeSourceUnknown
		}
	}
	u := t.UTC()
	return &u, QuoteTimeSourceBroker
}
