package opend

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"math"
	"sort"
	"strings"
	"time"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotrequesthistorykl"
	"github.com/futuopen/ftapi4go/pb/qotrequesthistoryklquota"
	"github.com/futuopen/ftapi4go/pb/qotrequestrehab"
	"google.golang.org/protobuf/proto"
)

const maxHistoryKLPages = 6 // 单标的最多分页次数上限，防异常上游无限分页

// HistoryKLQuota 表示 OpenD Qot_RequestHistoryKLQuota(3104) 的当前周期额度快照。
// PulledCodes 记录当前滚动周期内已拉取过的证券集合（同一周期内重复拉取消耗 0 新额度）。
type HistoryKLQuota struct {
	UsedQuota   int32
	RemainQuota int32
	PulledCodes map[string]bool
}

// RehabRow 是 Qot_RequestRehab(3105) 返回的单条公司行动复权因子记录。
type RehabRow struct {
	Date           string
	CompanyActFlag int64
	FwdFactorA     float64
	FwdFactorB     float64
	BwdFactorA     float64
	BwdFactorB     float64
	SplitBase      int32
	SplitErt       int32
	JoinBase       int32
	JoinErt        int32
	Dividend       float64
	SpDividend     float64
}

// DailyBar 是经有限数值与日期校验后的单根前复权日 K 线（RehabType_Forward）。
type DailyBar struct {
	Date   string
	Open   float64
	High   float64
	Low    float64
	Close  float64
	Volume int64
}

// HistoryKLQuota 只读查询当前周期历史 K 线剩余额度与已拉取证券列表（ProtoID 3104，0 额度消耗）。
func (c *Client) HistoryKLQuota(ctx context.Context) (HistoryKLQuota, error) {
	resp := &qotrequesthistoryklquota.Response{}
	if err := c.call(ctx, ProtoIDQotRequestHistoryKLQuota, &qotrequesthistoryklquota.Request{
		C2S: &qotrequesthistoryklquota.C2S{BGetDetail: proto.Bool(true)},
	}, resp); err != nil {
		return HistoryKLQuota{}, err
	}
	return parseHistoryKLQuota(resp)
}

func parseHistoryKLQuota(resp *qotrequesthistoryklquota.Response) (HistoryKLQuota, error) {
	if resp.GetRetType() != 0 {
		return HistoryKLQuota{}, fmt.Errorf("opend: Qot_RequestHistoryKLQuota failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	s2c := resp.GetS2C()
	if s2c == nil {
		return HistoryKLQuota{}, fmt.Errorf("opend: Qot_RequestHistoryKLQuota missing s2c")
	}
	pulled := make(map[string]bool, len(s2c.GetDetailList()))
	for _, it := range s2c.GetDetailList() {
		sec := it.GetSecurity()
		if sec == nil {
			continue
		}
		mkt, err := qotMarketString(sec.GetMarket())
		if err != nil {
			continue
		}
		pulled[joinCode(mkt, sec.GetCode())] = true
	}
	return HistoryKLQuota{
		UsedQuota:   s2c.GetUsedQuota(),
		RemainQuota: s2c.GetRemainQuota(),
		PulledCodes: pulled,
	}, nil
}

// RequestRehab 只读查询单只证券的全部历史公司行动与复权因子（ProtoID 3105，0 订阅额度、0 历史额度）。
func (c *Client) RequestRehab(ctx context.Context, code string) ([]RehabRow, error) {
	if err := ensureSupportedQuoteMarket(code); err != nil {
		return nil, err
	}
	secs, err := securityList([]string{code})
	if err != nil || len(secs) != 1 {
		return nil, fmt.Errorf("opend: invalid code %q: %w", code, err)
	}
	resp := &qotrequestrehab.Response{}
	if err := c.call(ctx, ProtoIDQotRequestRehab, &qotrequestrehab.Request{
		C2S: &qotrequestrehab.C2S{Security: secs[0]},
	}, resp); err != nil {
		return nil, err
	}
	return parseRehabResponse(resp)
}

func parseRehabResponse(resp *qotrequestrehab.Response) ([]RehabRow, error) {
	if resp.GetRetType() != 0 {
		return nil, fmt.Errorf("opend: Qot_RequestRehab failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	list := resp.GetS2C().GetRehabList()
	out := make([]RehabRow, 0, len(list))
	for _, r := range list {
		dt, ok := normalizeKLDatePrefix(r.GetTime())
		if !ok {
			return nil, fmt.Errorf("opend: Qot_RequestRehab invalid date %q", r.GetTime())
		}
		fa, fb := r.GetFwdFactorA(), r.GetFwdFactorB()
		ba, bb := r.GetBwdFactorA(), r.GetBwdFactorB()
		div, spDiv := r.GetDividend(), r.GetSpDividend()
		if !allFinite(fa, fb, ba, bb, div, spDiv) || fa <= 0 {
			return nil, fmt.Errorf("opend: Qot_RequestRehab non-finite or non-positive factor on %s", dt)
		}
		out = append(out, RehabRow{
			Date:           dt,
			CompanyActFlag: r.GetCompanyActFlag(),
			FwdFactorA:     fa,
			FwdFactorB:     fb,
			BwdFactorA:     ba,
			BwdFactorB:     bb,
			SplitBase:      r.GetSplitBase(),
			SplitErt:       r.GetSplitErt(),
			JoinBase:       r.GetJoinBase(),
			JoinErt:        r.GetJoinErt(),
			Dividend:       div,
			SpDividend:     spDiv,
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Date != out[j].Date {
			return out[i].Date < out[j].Date
		}
		return out[i].CompanyActFlag < out[j].CompanyActFlag
	})
	return out, nil
}

// CanonicalRehabDigest 计算公司行动表的确定性 SHA-256 摘要（D1 公司行动检测锚点）。
// 空表（从未拆股/分红的证券）同样生成固定非空 64 位十六进制摘要。
func CanonicalRehabDigest(rows []RehabRow) string {
	sorted := append([]RehabRow(nil), rows...)
	sort.Slice(sorted, func(i, j int) bool {
		if sorted[i].Date != sorted[j].Date {
			return sorted[i].Date < sorted[j].Date
		}
		return sorted[i].CompanyActFlag < sorted[j].CompanyActFlag
	})
	var b strings.Builder
	b.WriteString("rehab_v1\n")
	for _, r := range sorted {
		fmt.Fprintf(&b, "%s|%d|%.10f|%.10f|%.10f|%.10f|%d:%d|%d:%d|%.8f|%.8f\n",
			r.Date, r.CompanyActFlag,
			r.FwdFactorA, r.FwdFactorB, r.BwdFactorA, r.BwdFactorB,
			r.SplitBase, r.SplitErt, r.JoinBase, r.JoinErt,
			r.Dividend, r.SpDividend,
		)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// RequestForwardDailyKL 只读拉取单只证券指定日期闭区间 [beginDate, endDate] 的
// 券商前复权（RehabType_Forward=1）常规时段日 K 线（ProtoID 3103）。
// 若结果超过 maxBars（>0），保留最新的 maxBars 根升序日线。
func (c *Client) RequestForwardDailyKL(ctx context.Context, code, beginDate, endDate string, maxBars int) ([]DailyBar, error) {
	return c.requestDailyKLWithRehab(ctx, code, beginDate, endDate, maxBars, int32(qotcommon.RehabType_RehabType_Forward))
}

// RequestRawDailyKL 只读拉取单只证券指定日期闭区间 [beginDate, endDate] 的
// 原始不复权（RehabType_None=0）常规交易时段日 K 线（ProtoID 3103），供 M4B 预测创建与到期结算读取
// 不可变常规盘收盘价 P_raw(T_0) 与 P_raw(T_H)（严禁使用盘后价替代）。
func (c *Client) RequestRawDailyKL(ctx context.Context, code, beginDate, endDate string, maxBars int) ([]DailyBar, error) {
	return c.requestDailyKLWithRehab(ctx, code, beginDate, endDate, maxBars, int32(qotcommon.RehabType_RehabType_None))
}

func (c *Client) requestDailyKLWithRehab(ctx context.Context, code, beginDate, endDate string, maxBars int, rehabType int32) ([]DailyBar, error) {
	if err := ensureSupportedQuoteMarket(code); err != nil {
		return nil, err
	}
	secs, err := securityList([]string{code})
	if err != nil || len(secs) != 1 {
		return nil, fmt.Errorf("opend: invalid code %q: %w", code, err)
	}
	if _, ok := normalizeKLDatePrefix(beginDate); !ok {
		return nil, fmt.Errorf("opend: invalid beginDate %q", beginDate)
	}
	if _, ok := normalizeKLDatePrefix(endDate); !ok {
		return nil, fmt.Errorf("opend: invalid endDate %q", endDate)
	}

	klDay := int32(qotcommon.KLType_KLType_Day)
	pageCap := int32(500)
	var nextKey []byte
	byDate := make(map[string]DailyBar, 260)

	for page := 0; page < maxHistoryKLPages; page++ {
		req := &qotrequesthistorykl.Request{
			C2S: &qotrequesthistorykl.C2S{
				RehabType:   &rehabType,
				KlType:      &klDay,
				Security:    secs[0],
				BeginTime:   proto.String(beginDate),
				EndTime:     proto.String(endDate),
				MaxAckKLNum: &pageCap,
				NextReqKey:  nextKey,
			},
		}
		resp := &qotrequesthistorykl.Response{}
		if err := c.call(ctx, ProtoIDQotRequestHistoryKL, req, resp); err != nil {
			return nil, err
		}
		bars, nk, err := parseForwardDailyKLPage(resp)
		if err != nil {
			return nil, err
		}
		for _, bar := range bars {
			byDate[bar.Date] = bar
		}
		if len(nk) == 0 {
			break
		}
		if page == maxHistoryKLPages-1 {
			return nil, fmt.Errorf("opend: Qot_RequestHistoryKL exceeded %d pages for %s", maxHistoryKLPages, code)
		}
		nextKey = nk
	}

	out := make([]DailyBar, 0, len(byDate))
	for _, bar := range byDate {
		out = append(out, bar)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Date < out[j].Date })
	if maxBars > 0 && len(out) > maxBars {
		out = out[len(out)-maxBars:]
	}
	return out, nil
}

func parseForwardDailyKLPage(resp *qotrequesthistorykl.Response) ([]DailyBar, []byte, error) {
	if resp.GetRetType() != 0 {
		return nil, nil, fmt.Errorf("opend: Qot_RequestHistoryKL failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	s2c := resp.GetS2C()
	if s2c == nil {
		return nil, nil, fmt.Errorf("opend: Qot_RequestHistoryKL missing s2c")
	}
	list := s2c.GetKlList()
	out := make([]DailyBar, 0, len(list))
	for _, kl := range list {
		if kl == nil || kl.GetIsBlank() {
			continue
		}
		dt, ok := normalizeKLDatePrefix(kl.GetTime())
		if !ok {
			return nil, nil, fmt.Errorf("opend: invalid KLine date %q", kl.GetTime())
		}
		if kl.OpenPrice == nil || kl.HighPrice == nil || kl.LowPrice == nil || kl.ClosePrice == nil {
			return nil, nil, fmt.Errorf("opend: KLine missing OHLC on %s", dt)
		}
		o, h, l, cl := *kl.OpenPrice, *kl.HighPrice, *kl.LowPrice, *kl.ClosePrice
		// 注意：券商线性前复权公式 P_raw*A+B 在极端历史高分红股上久远年份可能出现 <=0，
		// 一旦窗口内出现 <=0、非有限数或高低倒挂，整窗判定为不可直接计算比率收益并报错降级。
		if !allFinite(o, h, l, cl) || o <= 0 || h <= 0 || l <= 0 || cl <= 0 || o >= 1e9 || h >= 1e9 || l >= 1e9 || cl >= 1e9 || h+1e-9 < l {
			return nil, nil, fmt.Errorf("opend: invalid forward-adjusted OHLC on %s (o=%v h=%v l=%v c=%v)", dt, o, h, l, cl)
		}
		vol := kl.GetVolume()
		if vol < 0 {
			vol = 0
		}
		out = append(out, DailyBar{
			Date:   dt,
			Open:   o,
			High:   h,
			Low:    l,
			Close:  cl,
			Volume: vol,
		})
	}
	return out, s2c.GetNextReqKey(), nil
}

// normalizeKLDatePrefix 从 OpenD KLine/Rehab 时间字符串（"YYYY-MM-DD" 或 "YYYY-MM-DD HH:MM:SS"）提取严格日历日期。
func normalizeKLDatePrefix(raw string) (string, bool) {
	raw = strings.TrimSpace(raw)
	if len(raw) < 10 {
		return "", false
	}
	d := raw[:10]
	t, err := time.Parse("2006-01-02", d)
	if err != nil || t.Format("2006-01-02") != d {
		return "", false
	}
	return d, true
}

func allFinite(vals ...float64) bool {
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) {
			return false
		}
	}
	return true
}
