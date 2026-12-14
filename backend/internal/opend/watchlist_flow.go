package opend

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetcapitaldistribution"
	"github.com/futuopen/ftapi4go/pb/qotgetcapitalflow"
	"github.com/futuopen/ftapi4go/pb/qotgetusersecurity"
	"github.com/futuopen/ftapi4go/pb/qotgetusersecuritygroup"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// ErrUnsupportedMarket 表示 OpenD 官方当前不支持该市场的行情/K线/资金流接口（如 SG）。
var ErrUnsupportedMarket = errors.New("opend: market quote capability unsupported by OpenD")

// ErrQuotePermissionUnavailable 表示账户缺少对应行情/资金流权限（如缺少 LV1/资金流权限）。
var ErrQuotePermissionUnavailable = errors.New("opend: quote or capital flow permission unavailable")

func ensureSupportedQuoteMarket(full string) error {
	mkt, _, err := splitCode(full)
	if err != nil {
		return err
	}
	if provider.MarketQuoteCapability(mkt) != provider.MarketCapabilitySupported {
		return fmt.Errorf("%w: %s", ErrUnsupportedMarket, mkt)
	}
	return nil
}

func checkOpenDRet(retType int32, retMsg, op string) error {
	if retType != retTypeOK {
		return fmt.Errorf("opend: %s failed: %s (retType=%d)", op, retMsg, retType)
	}
	return nil
}

func classifyOpenDPermissionErr(err error) error {
	if err == nil {
		return nil
	}
	lower := strings.ToLower(err.Error())
	if strings.Contains(lower, "authority") ||
		strings.Contains(lower, "permission") ||
		strings.Contains(lower, "no right") ||
		strings.Contains(err.Error(), "无权限") ||
		strings.Contains(err.Error(), "权限不足") ||
		strings.Contains(err.Error(), "行情权限") {
		return fmt.Errorf("%w: %v", ErrQuotePermissionUnavailable, err)
	}
	return err
}

// UserSecurityGroup 是 OpenD 返回的自选股分组摘要（ProtoID 3222）。
type UserSecurityGroup struct {
	Name      string `json:"name"`
	GroupType int32  `json:"group_type"`
}

// WatchlistStaticItem 是从 Moomoo 自选股分组（ProtoID 3213）同步到的静态证券条目。
// 允许解码 US.* 与 SG.*（SG 的 MarketSupportStatus 自动标为 unsupported_by_opend）。
type WatchlistStaticItem struct {
	Code                string `json:"code"`
	Market              string `json:"market"`
	Name                string `json:"name"`
	SecType             string `json:"sec_type"`              // equity | trust_fund | other
	InstrumentSubtype   string `json:"instrument_subtype"`    // common_equity | leveraged_etf | etf_or_fund | other
	MarketSupportStatus string `json:"market_support_status"` // supported | unsupported_by_opend | unsupported
}

// CapitalDistributionSnapshot 是单只美股常规时段（RTH）特大/大/中/小单分档资金分布（ProtoID 3212）。
// 单位为股票计价货币（美股 USD），严禁把夜盘/盘前/盘后成交混入该分布。
type CapitalDistributionSnapshot struct {
	Code          string     `json:"code"`
	InSuper       float64    `json:"in_super"`
	InBig         float64    `json:"in_big"`
	InMid         float64    `json:"in_mid"`
	InSmall       float64    `json:"in_small"`
	OutSuper      float64    `json:"out_super"`
	OutBig        float64    `json:"out_big"`
	OutMid        float64    `json:"out_mid"`
	OutSmall      float64    `json:"out_small"`
	UpdateAsOf    *time.Time `json:"update_as_of,omitempty"`
	UpdateTimeRaw string     `json:"update_time_raw,omitempty"`
}

// MainNetInflow 返回特大单+大单净流入：`(InSuper + InBig) - (OutSuper + OutBig)`。
func (s CapitalDistributionSnapshot) MainNetInflow() float64 {
	return (s.InSuper + s.InBig) - (s.OutSuper + s.OutBig)
}

// SmallNetInflow 返回小单净流入：`InSmall - OutSmall`。
func (s CapitalDistributionSnapshot) SmallNetInflow() float64 {
	return s.InSmall - s.OutSmall
}

// TotalGrossActivity 返回全档位买卖总额，用于判断休市全零状态。
func (s CapitalDistributionSnapshot) TotalGrossActivity() float64 {
	return s.InSuper + s.InBig + s.InMid + s.InSmall + s.OutSuper + s.OutBig + s.OutMid + s.OutSmall
}

// CapitalFlowDayRow 是单只美股按日汇总的常规时段历史资金流条目（ProtoID 3211, PeriodType_DAY）。
type CapitalFlowDayRow struct {
	Date        string  `json:"date"` // YYYY-MM-DD
	InFlow      float64 `json:"in_flow"`
	MainInFlow  float64 `json:"main_in_flow"`
	SuperInFlow float64 `json:"super_in_flow"`
	BigInFlow   float64 `json:"big_in_flow"`
	MidInFlow   float64 `json:"mid_in_flow"`
	SmlInFlow   float64 `json:"sml_in_flow"`
}

// UserSecurityGroups 只读获取用户自选股分组列表（ProtoID 3222，10 次/30s）。
func (c *Client) UserSecurityGroups(ctx context.Context) ([]UserSecurityGroup, error) {
	gt := int32(qotgetusersecuritygroup.GroupType_GroupType_All)
	resp := &qotgetusersecuritygroup.Response{}
	if err := c.call(ctx, ProtoIDQotGetUserSecurityGroup, &qotgetusersecuritygroup.Request{
		C2S: &qotgetusersecuritygroup.C2S{GroupType: &gt},
	}, resp); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	return parseUserSecurityGroups(resp)
}

func parseUserSecurityGroups(resp *qotgetusersecuritygroup.Response) ([]UserSecurityGroup, error) {
	if err := checkOpenDRet(resp.GetRetType(), resp.GetRetMsg(), "GetUserSecurityGroup"); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	list := resp.GetS2C().GetGroupList()
	out := make([]UserSecurityGroup, 0, len(list))
	for _, g := range list {
		name := strings.TrimSpace(g.GetGroupName())
		if name == "" {
			continue
		}
		out = append(out, UserSecurityGroup{
			Name:      name,
			GroupType: g.GetGroupType(),
		})
	}
	return out, nil
}

// UserSecurities 只读获取指定分组内的自选股静态列表（ProtoID 3213，10 次/30s）。
func (c *Client) UserSecurities(ctx context.Context, groupName string) ([]WatchlistStaticItem, error) {
	name := strings.TrimSpace(groupName)
	if name == "" {
		return nil, fmt.Errorf("opend: empty group name")
	}
	resp := &qotgetusersecurity.Response{}
	if err := c.call(ctx, ProtoIDQotGetUserSecurity, &qotgetusersecurity.Request{
		C2S: &qotgetusersecurity.C2S{GroupName: proto.String(name)},
	}, resp); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	return parseUserSecurities(resp)
}

func parseUserSecurities(resp *qotgetusersecurity.Response) ([]WatchlistStaticItem, error) {
	if err := checkOpenDRet(resp.GetRetType(), resp.GetRetMsg(), "GetUserSecurity"); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	list := resp.GetS2C().GetStaticInfoList()
	out := make([]WatchlistStaticItem, 0, len(list))
	seen := make(map[string]struct{}, len(list))
	for _, item := range list {
		b := item.GetBasic()
		if b == nil || b.Security == nil || b.GetDelisting() {
			continue
		}
		mkt, err := qotMarketString(b.Security.GetMarket())
		if err != nil {
			continue
		}
		rawCode := strings.ToUpper(strings.TrimSpace(b.Security.GetCode()))
		if rawCode == "" {
			continue
		}
		full := mkt + "." + rawCode
		if _, dup := seen[full]; dup {
			continue
		}
		secType, subtype := classifyWatchlistSecurityType(full, b.GetName(), qotcommon.SecurityType(b.GetSecType()))
		if secType == "unsupported" {
			continue
		}
		seen[full] = struct{}{}
		out = append(out, WatchlistStaticItem{
			Code:                full,
			Market:              mkt,
			Name:                strings.TrimSpace(b.GetName()),
			SecType:             secType,
			InstrumentSubtype:   subtype,
			MarketSupportStatus: provider.MarketQuoteCapability(mkt),
		})
	}
	return out, nil
}

// classifyWatchlistSecurityType 识别证券大类与工具子类（正股 / 杠杆或普通 ETF）。
func classifyWatchlistSecurityType(code, name string, st qotcommon.SecurityType) (secType string, subtype string) {
	upperCode := strings.ToUpper(strings.TrimSpace(code))
	upperName := strings.ToUpper(strings.TrimSpace(name))
	isLeveragedHint := upperCode == "US.SKHX" ||
		strings.Contains(upperName, "2X") ||
		strings.Contains(upperName, "3X") ||
		strings.Contains(upperName, "ULTRA") ||
		strings.Contains(upperName, "DAILY BULL") ||
		strings.Contains(upperName, "DAILY BEAR") ||
		strings.Contains(upperName, "LEVERAGED")

	switch st {
	case qotcommon.SecurityType_SecurityType_Eqty:
		if isLeveragedHint && strings.Contains(upperName, "ETF") {
			return "trust_fund", "leveraged_etf"
		}
		return "equity", "common_equity"
	case qotcommon.SecurityType_SecurityType_Trust:
		if isLeveragedHint {
			return "trust_fund", "leveraged_etf"
		}
		return "trust_fund", "etf_or_fund"
	default:
		// 期权/窝轮/指数/板块不在 M5 个股自选信号范围内，安全跳过。
		return "unsupported", "other"
	}
}

// SyncUserWatchlist 只读同步用户的 Moomoo 自选股（3222 + 3213），内置节流保护（<= 8 次/30s）。
// 优先拉取系统“全部 / All”分组（单次 3213 即可覆盖全部自选）；若无，则合并最多 5 个自定义分组并每步节流。
func (c *Client) SyncUserWatchlist(ctx context.Context) ([]WatchlistStaticItem, error) {
	groups, err := c.UserSecurityGroups(ctx)
	if err != nil {
		return nil, err
	}
	if len(groups) == 0 {
		return nil, nil
	}

	var allGroup string
	customGroups := make([]string, 0, len(groups))
	for _, g := range groups {
		lower := strings.ToLower(strings.TrimSpace(g.Name))
		if g.GroupType == int32(qotgetusersecuritygroup.GroupType_GroupType_System) &&
			(lower == "all" || g.Name == "全部" || lower == "all securities") {
			allGroup = g.Name
			break
		}
		if g.GroupType == int32(qotgetusersecuritygroup.GroupType_GroupType_Custom) {
			customGroups = append(customGroups, g.Name)
		}
	}

	targets := make([]string, 0, 5)
	if allGroup != "" {
		targets = append(targets, allGroup)
	} else if len(customGroups) > 0 {
		if len(customGroups) > 5 {
			customGroups = customGroups[:5]
		}
		targets = append(targets, customGroups...)
	} else {
		targets = append(targets, groups[0].Name)
	}

	merged := make([]WatchlistStaticItem, 0, 24)
	seen := make(map[string]struct{}, 24)
	for i, grp := range targets {
		if i > 0 {
			timer := time.NewTimer(3200 * time.Millisecond)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, ctx.Err()
			case <-timer.C:
			}
		}
		items, err := c.UserSecurities(ctx, grp)
		if err != nil {
			return nil, err
		}
		for _, it := range items {
			if _, ok := seen[it.Code]; ok {
				continue
			}
			seen[it.Code] = struct{}{}
			merged = append(merged, it)
		}
	}
	return merged, nil
}

// CapitalDistribution 只读查询单只美股常规时段资金分布（ProtoID 3212，30 次/30s，0 订阅额度）。
func (c *Client) CapitalDistribution(ctx context.Context, code string) (CapitalDistributionSnapshot, error) {
	if err := ensureSupportedQuoteMarket(code); err != nil {
		return CapitalDistributionSnapshot{}, err
	}
	secs, err := securityList([]string{code})
	if err != nil || len(secs) != 1 {
		return CapitalDistributionSnapshot{}, fmt.Errorf("opend: invalid code %q: %w", code, err)
	}
	resp := &qotgetcapitaldistribution.Response{}
	if err := c.call(ctx, ProtoIDQotGetCapitalDistribution, &qotgetcapitaldistribution.Request{
		C2S: &qotgetcapitaldistribution.C2S{Security: secs[0]},
	}, resp); err != nil {
		return CapitalDistributionSnapshot{}, classifyOpenDPermissionErr(err)
	}
	return parseCapitalDistribution(code, resp)
}

func parseCapitalDistribution(code string, resp *qotgetcapitaldistribution.Response) (CapitalDistributionSnapshot, error) {
	if err := checkOpenDRet(resp.GetRetType(), resp.GetRetMsg(), "GetCapitalDistribution"); err != nil {
		return CapitalDistributionSnapshot{}, classifyOpenDPermissionErr(err)
	}
	s2c := resp.GetS2C()
	if s2c == nil {
		return CapitalDistributionSnapshot{}, fmt.Errorf("opend: GetCapitalDistribution empty S2C for %s", code)
	}
	vals := []float64{
		s2c.GetCapitalInSuper(),
		s2c.GetCapitalInBig(),
		s2c.GetCapitalInMid(),
		s2c.GetCapitalInSmall(),
		s2c.GetCapitalOutSuper(),
		s2c.GetCapitalOutBig(),
		s2c.GetCapitalOutMid(),
		s2c.GetCapitalOutSmall(),
	}
	for _, v := range vals {
		if math.IsNaN(v) || math.IsInf(v, 0) || v < 0 || v > 1e16 {
			return CapitalDistributionSnapshot{}, fmt.Errorf("opend: invalid capital distribution value %v for %s", v, code)
		}
	}
	mkt, _, _ := splitCode(code)
	var updateAsOf *time.Time
	ts := s2c.GetUpdateTimestamp()
	if math.IsNaN(ts) || math.IsInf(ts, 0) || ts < 0 {
		ts = 0
	}
	if qt, src := provider.ParseQuoteTime(ts, s2c.GetUpdateTime(), mkt); qt != nil && src != provider.QuoteTimeSourceUnknown {
		t := qt.UTC()
		updateAsOf = &t
	}
	return CapitalDistributionSnapshot{
		Code:          code,
		InSuper:       s2c.GetCapitalInSuper(),
		InBig:         s2c.GetCapitalInBig(),
		InMid:         s2c.GetCapitalInMid(),
		InSmall:       s2c.GetCapitalInSmall(),
		OutSuper:      s2c.GetCapitalOutSuper(),
		OutBig:        s2c.GetCapitalOutBig(),
		OutMid:        s2c.GetCapitalOutMid(),
		OutSmall:      s2c.GetCapitalOutSmall(),
		UpdateAsOf:    updateAsOf,
		UpdateTimeRaw: strings.TrimSpace(s2c.GetUpdateTime()),
	}, nil
}

// CapitalFlowDaily 只读查询单只美股历史日频资金流向（ProtoID 3211, PeriodType_DAY，30 次/30s，0 订阅额度）。
func (c *Client) CapitalFlowDaily(ctx context.Context, code, beginDate, endDate string) ([]CapitalFlowDayRow, error) {
	if err := ensureSupportedQuoteMarket(code); err != nil {
		return nil, err
	}
	secs, err := securityList([]string{code})
	if err != nil || len(secs) != 1 {
		return nil, fmt.Errorf("opend: invalid code %q: %w", code, err)
	}
	pt := int32(qotcommon.PeriodType_PeriodType_DAY)
	c2s := &qotgetcapitalflow.C2S{
		Security:   secs[0],
		PeriodType: &pt,
	}
	if strings.TrimSpace(beginDate) != "" {
		c2s.BeginTime = proto.String(strings.TrimSpace(beginDate))
	}
	if strings.TrimSpace(endDate) != "" {
		c2s.EndTime = proto.String(strings.TrimSpace(endDate))
	}
	resp := &qotgetcapitalflow.Response{}
	if err := c.call(ctx, ProtoIDQotGetCapitalFlow, &qotgetcapitalflow.Request{C2S: c2s}, resp); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	return parseCapitalFlowDaily(code, resp)
}

func parseCapitalFlowDaily(code string, resp *qotgetcapitalflow.Response) ([]CapitalFlowDayRow, error) {
	if err := checkOpenDRet(resp.GetRetType(), resp.GetRetMsg(), "GetCapitalFlow"); err != nil {
		return nil, classifyOpenDPermissionErr(err)
	}
	items := resp.GetS2C().GetFlowItemList()
	out := make([]CapitalFlowDayRow, 0, len(items))
	for _, it := range items {
		if it == nil {
			continue
		}
		rawDate := strings.TrimSpace(it.GetTime())
		if len(rawDate) >= 10 {
			rawDate = rawDate[:10]
		}
		if len(rawDate) != 10 {
			continue
		}
		fields := []float64{
			it.GetInFlow(),
			it.GetMainInFlow(),
			it.GetSuperInFlow(),
			it.GetBigInFlow(),
			it.GetMidInFlow(),
			it.GetSmlInFlow(),
		}
		valid := true
		for _, v := range fields {
			if math.IsNaN(v) || math.IsInf(v, 0) || math.Abs(v) > 1e16 {
				valid = false
				break
			}
		}
		if !valid {
			continue
		}
		out = append(out, CapitalFlowDayRow{
			Date:        rawDate,
			InFlow:      it.GetInFlow(),
			MainInFlow:  it.GetMainInFlow(),
			SuperInFlow: it.GetSuperInFlow(),
			BigInFlow:   it.GetBigInFlow(),
			MidInFlow:   it.GetMidInFlow(),
			SmlInFlow:   it.GetSmlInFlow(),
		})
	}
	return out, nil
}
