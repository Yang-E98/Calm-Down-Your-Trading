package opend

import (
	"context"
	"fmt"
	"math"
	"strconv"
	"time"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetsecuritysnapshot"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// ExtendedSessionQuote 是盘前或盘后只读快照摘要（来自 Qot_Common.PreAfterMarketData）。
type ExtendedSessionQuote struct {
	Price     string  `json:"price"`
	ChangePct *string `json:"change_pct,omitempty"`
	Volume    *string `json:"volume,omitempty"`
	Turnover  *string `json:"turnover,omitempty"`
}

// BenchmarkQuote 是通过 Qot_GetSecuritySnapshot(3203) 读取的公开证券快照
// （0 订阅额度、0 历史 K 线额度；同时服务于基准 ETF 与 M4A 核心持仓估值/结构提取，
// 严禁读取 SnapshotBasicData 已废弃融资融券字段 22–28）。
type BenchmarkQuote struct {
	Code            string     `json:"code"`
	CurPrice        string     `json:"cur_price"`
	PrevClose       string     `json:"prev_close,omitempty"`
	ChangePct       *string    `json:"change_pct"`
	Volume          string     `json:"volume"`
	QuoteAsOf       *time.Time `json:"quote_as_of"`
	QuoteTimeSource string     `json:"quote_time_source"` // broker / unknown

	// M4A 价格结构与活跃度扩展（来自 SnapshotBasicData，异常/缺失单字段置 nil）
	High52W         *string               `json:"high_52w,omitempty"`
	Low52W          *string               `json:"low_52w,omitempty"`
	TurnoverRatePct *string               `json:"turnover_rate_pct,omitempty"`
	VolumeRatio     *string               `json:"volume_ratio,omitempty"`
	AmplitudePct    *string               `json:"amplitude_pct,omitempty"`
	PreMarket       *ExtendedSessionQuote `json:"pre_market,omitempty"`
	AfterMarket     *ExtendedSessionQuote `json:"after_market,omitempty"`

	// M4A 正股估值与股本扩展（来自 EquitySnapshotExData；ETF 无此节点则为 nil）
	PETTM               *string `json:"pe_ttm,omitempty"`
	PB                  *string `json:"pb,omitempty"`
	MarketCap           *string `json:"market_cap,omitempty"`
	OutstandingShares   *string `json:"outstanding_shares,omitempty"`
	EPS                 *string `json:"eps,omitempty"`
	DividendYieldTTMPct *string `json:"dividend_yield_ttm_pct,omitempty"`
}

// SecuritySnapshots 只读查询一批公开证券快照（ProtoID 3203，不触发任何订阅）。
// M5 护栏：自动过滤掉 OpenD 官方不支持行情的市场（如 SG.*），绝不向 OpenD 发送无效 SG 行情请求。
func (c *Client) SecuritySnapshots(ctx context.Context, codes []string) ([]BenchmarkQuote, error) {
	supported := make([]string, 0, len(codes))
	for _, full := range codes {
		mkt, _, err := splitCode(full)
		if err != nil {
			return nil, err
		}
		if provider.MarketQuoteCapability(mkt) == provider.MarketCapabilityUnsupportedByOpenD {
			continue
		}
		supported = append(supported, full)
	}
	secs, err := securityList(supported)
	if err != nil {
		return nil, err
	}
	if len(secs) == 0 {
		return nil, nil
	}
	resp := &qotgetsecuritysnapshot.Response{}
	if err := c.call(ctx, ProtoIDQotGetSecuritySnapshot, &qotgetsecuritysnapshot.Request{
		C2S: &qotgetsecuritysnapshot.C2S{SecurityList: secs},
	}, resp); err != nil {
		return nil, err
	}
	return parseSecuritySnapshots(resp)
}

// parseSecuritySnapshots 将 OpenD Qot_GetSecuritySnapshot(3203) protobuf 响应映射为 BenchmarkQuote。
func parseSecuritySnapshots(resp *qotgetsecuritysnapshot.Response) ([]BenchmarkQuote, error) {
	if resp.GetRetType() != 0 {
		return nil, fmt.Errorf("opend: Qot_GetSecuritySnapshot failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	out := make([]BenchmarkQuote, 0, len(resp.GetS2C().GetSnapshotList()))
	for _, snap := range resp.GetS2C().GetSnapshotList() {
		b := snap.GetBasic()
		if b == nil || b.GetSecurity() == nil {
			continue
		}
		sec := b.GetSecurity()
		mkt, err := qotMarketString(sec.GetMarket())
		if err != nil {
			continue
		}
		code := joinCode(mkt, sec.GetCode())
		cur, err := money.FromFloat64(b.GetCurPrice())
		if err != nil || cur <= 0 {
			continue
		}
		prev, prevErr := money.FromFloat64(b.GetLastClosePrice())
		var prevStr string
		var chgPct *string
		if prevErr == nil && prev > 0 {
			prevStr = prev.String()
			// 以定点整数算日涨跌幅百分比（保留两位小数，如 "1.23" / "-0.45"）
			pctVal := (float64(cur-prev) / float64(prev)) * 100.0
			if !math.IsNaN(pctVal) && !math.IsInf(pctVal, 0) && math.Abs(pctVal) < 100000 {
				s := fmt.Sprintf("%.2f", pctVal)
				chgPct = &s
			}
		}
		if b.GetVolume() < 0 {
			continue
		}
		asOf, src := provider.ParseQuoteTime(b.GetUpdateTimestamp(), b.GetUpdateTime(), mkt)
		q := BenchmarkQuote{
			Code:            code,
			CurPrice:        cur.String(),
			PrevClose:       prevStr,
			ChangePct:       chgPct,
			Volume:          strconv.FormatInt(b.GetVolume(), 10),
			QuoteAsOf:       asOf,
			QuoteTimeSource: src,
			High52W:         positivePricePtr(b.Highest52WeeksPrice),
			Low52W:          positivePricePtr(b.Lowest52WeeksPrice),
			TurnoverRatePct: boundedNonNegDecPtr(b.TurnoverRate, 10000, 2),
			VolumeRatio:     boundedNonNegDecPtr(b.VolumeRatio, 10000, 2),
			AmplitudePct:    boundedNonNegDecPtr(b.Amplitude, 10000, 2),
			PreMarket:       parseExtendedSession(b.GetPreMarket()),
			AfterMarket:     parseExtendedSession(b.GetAfterMarket()),
		}
		// 若 52 周高点低于 52 周低点（上游脏数据），同时置空，绝不透传自相矛盾的区间
		if b.Highest52WeeksPrice != nil && b.Lowest52WeeksPrice != nil &&
			*b.Highest52WeeksPrice > 0 && *b.Lowest52WeeksPrice > 0 &&
			*b.Highest52WeeksPrice < *b.Lowest52WeeksPrice {
			q.High52W = nil
			q.Low52W = nil
		}
		if ex := snap.GetEquityExData(); ex != nil {
			populateEquityValuation(&q, ex)
		}
		out = append(out, q)
	}
	return out, nil
}

func populateEquityValuation(q *BenchmarkQuote, ex *qotgetsecuritysnapshot.EquitySnapshotExData) {
	// 总市值与流通股本须严格为正有限数，确认 OpenD 已填充正股基本面数据而非全零占位
	hasValidCap := false
	if ex.IssuedMarketVal != nil {
		mv := *ex.IssuedMarketVal
		if !math.IsNaN(mv) && !math.IsInf(mv, 0) && mv > 0 && mv < 1e16 {
			s := fmt.Sprintf("%.0f", mv)
			if len(s) <= 24 {
				q.MarketCap = &s
				hasValidCap = true
			}
		}
	}
	if ex.OutstandingShares != nil && *ex.OutstandingShares > 0 {
		s := strconv.FormatInt(*ex.OutstandingShares, 10)
		if len(s) <= 24 {
			q.OutstandingShares = &s
		}
	}
	if !hasValidCap {
		return
	}
	// OpenD 在缺失 P/E 或 P/B 时于 required double 字段填 0：0 倍数对正股价不成立，按未知置 nil
	if ex.PeTTMRate != nil && *ex.PeTTMRate != 0 {
		q.PETTM = boundedSignedDecPtr(*ex.PeTTMRate, 100000, 2)
	}
	if ex.PbRate != nil && *ex.PbRate != 0 {
		q.PB = boundedSignedDecPtr(*ex.PbRate, 100000, 2)
	}
	if ex.EarningsPershare != nil {
		q.EPS = boundedSignedDecPtr(*ex.EarningsPershare, 100000, 4)
	}
	if ex.DividendRatioTTM != nil {
		q.DividendYieldTTMPct = boundedNonNegDecPtr(ex.DividendRatioTTM, 1000, 2)
	}
}

func parseExtendedSession(pm *qotcommon.PreAfterMarketData) *ExtendedSessionQuote {
	if pm == nil || pm.Price == nil {
		return nil
	}
	p := positivePricePtr(pm.Price)
	if p == nil {
		return nil
	}
	out := &ExtendedSessionQuote{Price: *p}
	if pm.ChangeRate != nil {
		out.ChangePct = boundedSignedDecPtr(*pm.ChangeRate, 10000, 2)
	}
	if pm.Volume != nil && *pm.Volume >= 0 {
		v := strconv.FormatInt(*pm.Volume, 10)
		if len(v) <= 24 {
			out.Volume = &v
		}
	}
	if pm.Turnover != nil {
		out.Turnover = boundedNonNegDecPtr(pm.Turnover, 1e16, 2)
	}
	return out
}

func positivePricePtr(p *float64) *string {
	if p == nil || math.IsNaN(*p) || math.IsInf(*p, 0) || *p <= 0 {
		return nil
	}
	m, err := money.FromFloat64(*p)
	if err != nil || m <= 0 {
		return nil
	}
	s := m.String()
	if len(s) > 24 {
		return nil
	}
	return &s
}

func boundedNonNegDecPtr(p *float64, upperExcl float64, prec int) *string {
	if p == nil {
		return nil
	}
	v := *p
	if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v >= upperExcl {
		return nil
	}
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if len(s) > 24 {
		return nil
	}
	return &s
}

func boundedSignedDecPtr(v float64, absUpperExcl float64, prec int) *string {
	if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) >= absUpperExcl {
		return nil
	}
	s := strconv.FormatFloat(v, 'f', prec, 64)
	if len(s) > 24 {
		return nil
	}
	return &s
}
