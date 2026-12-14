package provider

import "strings"

// 市场行情能力枚举（BRIEF-20261209-M5 v4 §2.1）：
// 依据 Futu/Moomoo 官方行情权限矩阵，OpenD 当前不支持新加坡（SG）证券行情，
// 协议枚举存在不代表服务端提供行情；对 unsupported_by_opend 市场必须短路跳过
// 3203/3103/3105/3211/3212 请求并诚实标记弃权。
const (
	MarketCapabilitySupported          = "supported"
	MarketCapabilityUnsupportedByOpenD = "unsupported_by_opend"
	MarketCapabilityUnsupported        = "unsupported"
)

var marketTimezones = map[string]string{
	"US": "America/New_York",
	"SG": "Asia/Singapore",
	"HK": "Asia/Hong_Kong",
}

// MarketQuoteCapability 返回系统对指定市场代码的 OpenD 行情/定量分析支持状态。
func MarketQuoteCapability(market string) string {
	switch strings.ToUpper(strings.TrimSpace(market)) {
	case "US":
		return MarketCapabilitySupported
	case "SG":
		return MarketCapabilityUnsupportedByOpenD
	default:
		return MarketCapabilityUnsupported
	}
}

// MarketTimezone 返回指定市场的标准交易所 IANA 时区名称。
// 注意：无时区报价字符串回退（ParseQuoteTime）仍仅对受支持的美股行情开启，
// 不对 unsupported_by_opend 市场猜测报价时间。
func MarketTimezone(market string) (string, bool) {
	tz, ok := marketTimezones[strings.ToUpper(strings.TrimSpace(market))]
	return tz, ok
}
