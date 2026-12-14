package opend

// 一次性只读研究采样（Issue #8）。不改生产 Funds()/Positions() 映射，
// 不调用 Qot_Sub / unlock / 下单。

import (
	"context"
	"fmt"
	"math"
	"regexp"
	"time"
	"unicode"

	"github.com/futuopen/ftapi4go/pb/qotgetsecuritysnapshot"
	"github.com/futuopen/ftapi4go/pb/qotgetstaticinfo"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// ProbeStaticInfo 只读指定证券的类型证据，不订阅，不影响生产 Broker。
func (c *Client) ProbeStaticInfo(ctx context.Context, codes []string) (*qotgetstaticinfo.Response, error) {
	secs, err := securityList(codes)
	if err != nil {
		return nil, err
	}
	if len(secs) == 0 || len(secs) > 10 {
		return nil, fmt.Errorf("probe requires 1..10 securities")
	}
	resp := &qotgetstaticinfo.Response{}
	err = c.call(ctx, ProtoIDQotGetStaticInfo, &qotgetstaticinfo.Request{C2S: &qotgetstaticinfo.C2S{SecurityList: secs}}, resp)
	return resp, err
}

// ProbeSecuritySnapshot 保留原始字段存在性；调用方检查券商返回状态并仅本地保存。
func (c *Client) ProbeSecuritySnapshot(ctx context.Context, codes []string) (*qotgetsecuritysnapshot.Response, error) {
	secs, err := securityList(codes)
	if err != nil {
		return nil, err
	}
	if len(secs) == 0 || len(secs) > 10 {
		return nil, fmt.Errorf("probe requires 1..10 securities")
	}
	resp := &qotgetsecuritysnapshot.Response{}
	err = c.call(ctx, ProtoIDQotGetSecuritySnapshot, &qotgetsecuritysnapshot.Request{C2S: &qotgetsecuritysnapshot.C2S{SecurityList: secs}}, resp)
	return resp, err
}

// EligibleResearchREALUS 是研究采样的账户过滤：REAL + ACTIVE + 市场权限含 US。
// 不使用 sim_acc_type（仅模拟账户有意义）。不是 Phase 2 EligibleUSSimStock。
func EligibleResearchREALUS(a provider.Account) bool {
	if a.TrdEnv != "REAL" || a.AccStatus != "ACTIVE" {
		return false
	}
	for _, m := range a.TrdMarketAuth {
		if m == "US" {
			return true
		}
	}
	return false
}

var (
	codeShapeSimple = regexp.MustCompile(`^[A-Z]{1,5}$`)
	codeShapeClass  = regexp.MustCompile(`^[A-Z]{1,5}\.[A-Z]$`)
)

// CodeShape 只描述代码形态，不断言证券类型。
type CodeShape string

const (
	CodeShapeSimple     CodeShape = "simple_letters"
	CodeShapeClassShare CodeShape = "dotted_class"
	CodeShapeOther      CodeShape = "other"
)

// ClassifyCodeShape 看券商 code（不含市场前缀）。不把形态当作类型证明。
func ClassifyCodeShape(code string) CodeShape {
	if codeShapeSimple.MatchString(code) {
		return CodeShapeSimple
	}
	if codeShapeClass.MatchString(code) {
		return CodeShapeClassShare
	}
	return CodeShapeOther
}

func codeHasDigit(s string) bool {
	for _, r := range s {
		if unicode.IsDigit(r) {
			return true
		}
	}
	return false
}

func codeHasSpace(s string) bool {
	for _, r := range s {
		if unicode.IsSpace(r) {
			return true
		}
	}
	return false
}

// FundsProbe 是 GetFunds 的结构快照（可入库字段不含金额）。
type FundsProbe struct {
	RetrievedAt        time.Time `json:"retrieved_at"`
	RequestCurrencySet bool      `json:"request_currency_set"`
	RequestCurrency    string    `json:"request_currency,omitempty"`
	RespHeaderMarket   int32     `json:"resp_header_trd_market"`
	RespHeaderEnv      int32     `json:"resp_header_trd_env"`
	FundsMessageNil    bool      `json:"funds_message_nil"`
	CurrencyPresent    bool      `json:"currency_present"`
	CurrencyEnum       int32     `json:"currency_enum"`
	CurrencyName       string    `json:"currency_name"`
	CashInfoCurrencies []string  `json:"cash_info_currencies"`
	MarketInfoMarkets  []int32   `json:"market_info_markets"`
	HasPower           bool      `json:"has_power"`
	HasTotalAssets     bool      `json:"has_total_assets"`
	HasCash            bool      `json:"has_cash"`
	HasMarketVal       bool      `json:"has_market_val"`
}

// PositionProbeRow 是单行持仓的结构（可入库，不含代码/数量/价格）。
type PositionProbeRow struct {
	CodeShape       CodeShape `json:"code_shape"`
	CodeLen         int       `json:"code_len"`
	CodeHasDigit    bool      `json:"code_has_digit"`
	CodeHasSpace    bool      `json:"code_has_space"`
	SecMarket       int32     `json:"sec_market"`
	TrdMarket       int32     `json:"trd_market"`
	CurrencyPresent bool      `json:"currency_present"`
	CurrencyEnum    int32     `json:"currency_enum"`
	CurrencyName    string    `json:"currency_name"`
	PositionSide    int32     `json:"position_side"`
	CostPresent     bool      `json:"cost_present"`
	ValVsQtyPrice   string    `json:"val_vs_qty_price"`
}

// PrivateFundsNums 仅写入 gitignored 明细。
type PrivateFundsNums struct {
	Power       float64            `json:"power"`
	TotalAssets float64            `json:"total_assets"`
	Cash        float64            `json:"cash"`
	MarketVal   float64            `json:"market_val"`
	CashInfo    []privateCashRow   `json:"cash_info_list"`
	MarketInfo  []privateMarketRow `json:"market_info_list"`
}

type privateCashRow struct {
	Currency int32   `json:"currency"`
	Cash     float64 `json:"cash"`
}

type privateMarketRow struct {
	TrdMarket int32   `json:"trd_market"`
	Assets    float64 `json:"assets"`
}

// PrivatePositionRow 仅写入 gitignored 明细。
type PrivatePositionRow struct {
	Code         string   `json:"code"`
	Name         string   `json:"name"`
	SecMarket    int32    `json:"sec_market"`
	Qty          float64  `json:"qty"`
	Price        float64  `json:"price"`
	Val          float64  `json:"val"`
	CostPrice    *float64 `json:"cost_price"`
	Currency     int32    `json:"currency"`
	PositionSide int32    `json:"position_side"`
	ValProduct   float64  `json:"signed_qty_times_price"`
}

// ProbeGetFunds 显式可选 currency；不经生产 Funds()。
func (c *Client) ProbeGetFunds(ctx context.Context, accountID, trdEnv string, currency *int32) (FundsProbe, *PrivateFundsNums, error) {
	header, err := tradeHeader(accountID, trdEnv)
	if err != nil {
		return FundsProbe{}, nil, err
	}
	req := &trdgetfunds.Request{C2S: &trdgetfunds.C2S{Header: header}}
	if currency != nil {
		req.C2S.Currency = proto.Int32(*currency)
	}
	resp := &trdgetfunds.Response{}
	at := time.Now().UTC()
	if err := c.call(ctx, ProtoIDTrdGetFunds, req, resp); err != nil {
		return FundsProbe{}, nil, err
	}
	if resp.GetRetType() != retTypeOK {
		return FundsProbe{}, nil, fmt.Errorf("opend: Trd_GetFunds failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	probe := FundsProbe{
		RetrievedAt:        at,
		RequestCurrencySet: currency != nil,
		RespHeaderMarket:   resp.GetS2C().GetHeader().GetTrdMarket(),
		RespHeaderEnv:      resp.GetS2C().GetHeader().GetTrdEnv(),
	}
	if currency != nil {
		probe.RequestCurrency = currencyString(*currency)
	}
	f := resp.GetS2C().GetFunds()
	if f == nil {
		probe.FundsMessageNil = true
		return probe, nil, nil
	}
	probe.CurrencyPresent = f.Currency != nil
	if probe.CurrencyPresent {
		probe.CurrencyEnum = f.GetCurrency()
		probe.CurrencyName = currencyString(f.GetCurrency())
	}
	probe.HasPower = f.Power != nil
	probe.HasTotalAssets = f.TotalAssets != nil
	probe.HasCash = f.Cash != nil
	probe.HasMarketVal = f.MarketVal != nil
	for _, ci := range f.GetCashInfoList() {
		probe.CashInfoCurrencies = append(probe.CashInfoCurrencies, currencyString(ci.GetCurrency()))
	}
	for _, mi := range f.GetMarketInfoList() {
		probe.MarketInfoMarkets = append(probe.MarketInfoMarkets, mi.GetTrdMarket())
	}
	priv := &PrivateFundsNums{
		Power: f.GetPower(), TotalAssets: f.GetTotalAssets(),
		Cash: f.GetCash(), MarketVal: f.GetMarketVal(),
	}
	for _, ci := range f.GetCashInfoList() {
		priv.CashInfo = append(priv.CashInfo, privateCashRow{Currency: ci.GetCurrency(), Cash: ci.GetCash()})
	}
	for _, mi := range f.GetMarketInfoList() {
		priv.MarketInfo = append(priv.MarketInfo, privateMarketRow{TrdMarket: mi.GetTrdMarket(), Assets: mi.GetAssets()})
	}
	return probe, priv, nil
}

// ProbeGetPositions 原始持仓结构；不经生产 Positions() 丢 val。
func (c *Client) ProbeGetPositions(ctx context.Context, accountID, trdEnv string) ([]PositionProbeRow, []PrivatePositionRow, time.Time, error) {
	header, err := tradeHeader(accountID, trdEnv)
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	req := &trdgetpositionlist.Request{C2S: &trdgetpositionlist.C2S{Header: header}}
	resp := &trdgetpositionlist.Response{}
	at := time.Now().UTC()
	if err := c.call(ctx, ProtoIDTrdGetPositions, req, resp); err != nil {
		return nil, nil, at, err
	}
	if resp.GetRetType() != retTypeOK {
		return nil, nil, at, fmt.Errorf("opend: Trd_GetPositionList failed: %s (errCode=%d)", resp.GetRetMsg(), resp.GetErrCode())
	}
	var rows []PositionProbeRow
	var priv []PrivatePositionRow
	for _, p := range resp.GetS2C().GetPositionList() {
		code := p.GetCode()
		qty := p.GetQty()
		signed := qty
		if trdcommon.PositionSide(p.GetPositionSide()) == trdcommon.PositionSide_PositionSide_Short {
			signed = -qty
		}
		prod := signed * p.GetPrice()
		val := p.GetVal()
		cmp := compareValProduct(val, prod)
		var cost *float64
		if p.CostPrice != nil {
			v := p.GetCostPrice()
			cost = &v
		}
		rows = append(rows, PositionProbeRow{
			CodeShape:       ClassifyCodeShape(code),
			CodeLen:         len(code),
			CodeHasDigit:    codeHasDigit(code),
			CodeHasSpace:    codeHasSpace(code),
			SecMarket:       p.GetSecMarket(),
			TrdMarket:       p.GetTrdMarket(),
			CurrencyPresent: p.Currency != nil,
			CurrencyEnum:    p.GetCurrency(),
			CurrencyName:    currencyString(p.GetCurrency()),
			PositionSide:    p.GetPositionSide(),
			CostPresent:     p.CostPrice != nil,
			ValVsQtyPrice:   cmp,
		})
		priv = append(priv, PrivatePositionRow{
			Code: code, Name: p.GetName(), SecMarket: p.GetSecMarket(),
			Qty: qty, Price: p.GetPrice(), Val: val, CostPrice: cost,
			Currency: p.GetCurrency(), PositionSide: p.GetPositionSide(),
			ValProduct: prod,
		})
	}
	return rows, priv, at, nil
}

func compareValProduct(val, prod float64) string {
	if math.IsNaN(val) || math.IsInf(val, 0) || math.IsNaN(prod) || math.IsInf(prod, 0) {
		return "uncomputable"
	}
	diff := math.Abs(val - prod)
	tol := math.Max(0.01, math.Abs(val)*0.0001)
	if diff <= tol {
		return "within_tolerance"
	}
	return "mismatch"
}
