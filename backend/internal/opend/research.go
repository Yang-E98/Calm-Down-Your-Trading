package opend

import (
	"context"
	"strconv"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetstaticinfo"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

var _ provider.ResearchBroker = (*Client)(nil)

// Presence is validated by the research contract. Legacy proto2 required
// fields must not discard independently valid amounts or instrument rows.
func (c *Client) callResearch(ctx context.Context, id uint32, req, resp proto.Message) error {
	body, err := proto.Marshal(req)
	if err != nil {
		return provider.ErrResearchData
	}
	raw, err := c.conn.request(ctx, id, body)
	if err != nil {
		return provider.ErrResearchUnavailable
	}
	if err := (proto.UnmarshalOptions{AllowPartial: true}).Unmarshal(raw, resp); err != nil {
		return provider.ErrResearchData
	}
	return nil
}

// Validate all supplied funds numbers, including non-exported nested values.
func validResearchNumbers(msg protoreflect.Message) bool {
	valid := true
	msg.Range(func(fd protoreflect.FieldDescriptor, v protoreflect.Value) bool {
		check := func(v protoreflect.Value) bool {
			if fd.Kind() == protoreflect.MessageKind {
				return validResearchNumbers(v.Message())
			}
			if fd.Kind() == protoreflect.DoubleKind || fd.Kind() == protoreflect.FloatKind {
				_, err := money.FromFloat64(v.Float())
				return err == nil
			}
			return true
		}
		if fd.IsList() {
			for i := 0; i < v.List().Len(); i++ {
				if !check(v.List().Get(i)) {
					valid = false
					return false
				}
			}
		} else {
			valid = check(v)
		}
		return valid
	})
	return valid
}

// 研究始终REAL+US+显式USD，错误不带账户号或券商原始文本。
func (c *Client) ResearchFunds(ctx context.Context, account string) (provider.ResearchFunds, error) {
	h, err := tradeHeader(account, "REAL")
	if err != nil {
		return provider.ResearchFunds{}, provider.ErrResearchIdentity
	}
	r := &trdgetfunds.Response{}
	if err := c.callResearch(ctx, ProtoIDTrdGetFunds, &trdgetfunds.Request{C2S: &trdgetfunds.C2S{Header: h, Currency: proto.Int32(int32(trdcommon.Currency_Currency_USD))}}, r); err != nil {
		return provider.ResearchFunds{}, provider.ErrResearchUnavailable
	}
	return researchFundsFromPB(r, account)
}

func researchHeaderMatches(h *trdcommon.TrdHeader, account string) bool {
	id, err := strconv.ParseUint(account, 10, 64)
	return err == nil && id != 0 && h != nil && h.AccID != nil && h.TrdEnv != nil && h.TrdMarket != nil &&
		h.GetAccID() == id && h.GetTrdEnv() == int32(trdcommon.TrdEnv_TrdEnv_Real) && h.GetTrdMarket() == int32(trdcommon.TrdMarket_TrdMarket_US)
}

func optionalResearchMoney(raw *float64) (*money.Micros, error) {
	if raw == nil {
		return nil, nil
	}
	v, err := money.FromFloat64(*raw)
	if err != nil {
		return nil, provider.ErrResearchData
	}
	return &v, nil
}

func researchFundsFromPB(r *trdgetfunds.Response, account string) (provider.ResearchFunds, error) {
	out := provider.ResearchFunds{}
	if r == nil || r.RetType == nil || r.GetRetType() != retTypeOK || r.S2C == nil {
		return out, provider.ErrResearchUnavailable
	}
	if !researchHeaderMatches(r.S2C.Header, account) {
		return out, provider.ErrResearchIdentity
	}
	f := r.S2C.Funds
	if f == nil {
		return out, provider.ErrResearchUnavailable
	}
	if !validResearchNumbers(f.ProtoReflect()) {
		return out, provider.ErrResearchData
	}
	out.Currency = currencyString(f.GetCurrency())
	var err error
	if out.TotalAssets, err = optionalResearchMoney(f.TotalAssets); err != nil {
		return provider.ResearchFunds{}, err
	}
	if out.MarketVal, err = optionalResearchMoney(f.MarketVal); err != nil {
		return provider.ResearchFunds{}, err
	}
	// 顶层cash不作研究现金，但无效数值不能被当成有效资金批次。
	if _, err = optionalResearchMoney(f.Cash); err != nil {
		return provider.ResearchFunds{}, err
	}
	for _, row := range f.CashInfoList {
		if row == nil {
			out.CashRows = append(out.CashRows, provider.ResearchCash{Currency: "UNKNOWN"})
			continue
		}
		cash, err := optionalResearchMoney(row.Cash)
		if err != nil {
			return provider.ResearchFunds{}, err
		}
		out.CashRows = append(out.CashRows, provider.ResearchCash{Currency: currencyString(row.GetCurrency()), Cash: cash})
	}
	return out, nil
}

func (c *Client) ResearchPositions(ctx context.Context, account string) ([]provider.ResearchPosition, error) {
	h, err := tradeHeader(account, "REAL")
	if err != nil {
		return nil, provider.ErrResearchIdentity
	}
	r := &trdgetpositionlist.Response{}
	if err := c.callResearch(ctx, ProtoIDTrdGetPositions, &trdgetpositionlist.Request{C2S: &trdgetpositionlist.C2S{Header: h}}, r); err != nil {
		return nil, provider.ErrResearchUnavailable
	}
	return researchPositionsFromPB(r, account)
}

func researchPositionsFromPB(r *trdgetpositionlist.Response, account string) ([]provider.ResearchPosition, error) {
	if r == nil || r.RetType == nil || r.GetRetType() != retTypeOK || r.S2C == nil {
		return nil, provider.ErrResearchUnavailable
	}
	if !researchHeaderMatches(r.S2C.Header, account) {
		return nil, provider.ErrResearchIdentity
	}
	rows := make([]provider.ResearchPosition, 0, len(r.S2C.PositionList))
	ids, codes := map[uint64]bool{}, map[string]bool{}
	for _, p := range r.S2C.PositionList {
		if p == nil || p.PositionID == nil || p.GetPositionID() == 0 || p.Code == nil || p.GetCode() == "" || p.Qty == nil || p.Price == nil || p.Val == nil || p.PositionSide == nil || p.GetQty() < 0 {
			return nil, provider.ErrResearchData
		}
		market := "UNKNOWN"
		if p.SecMarket != nil {
			if m, err := trdSecMarketString(p.GetSecMarket()); err == nil {
				market = m
			}
		}
		code := joinCode(market, p.GetCode())
		if ids[p.GetPositionID()] || codes[code] {
			return nil, provider.ErrResearchData
		}
		ids[p.GetPositionID()], codes[code] = true, true
		qty, err := money.FromFloat64(p.GetQty())
		if err != nil {
			return nil, provider.ErrResearchData
		}
		side := "LONG"
		switch trdcommon.PositionSide(p.GetPositionSide()) {
		case trdcommon.PositionSide_PositionSide_Long:
		case trdcommon.PositionSide_PositionSide_Short:
			qty = -qty
			side = "SHORT"
		default:
			return nil, provider.ErrResearchData
		}
		price, err := money.FromFloat64(p.GetPrice())
		if err != nil {
			return nil, provider.ErrResearchData
		}
		val, err := money.FromFloat64(p.GetVal())
		if err != nil {
			return nil, provider.ErrResearchData
		}
		cost, err := optionalResearchMoney(p.CostPrice)
		if err != nil {
			return nil, err
		}
		rows = append(rows, provider.ResearchPosition{Position: provider.Position{Market: market, Code: code, Name: p.GetName(), Qty: qty, CostPrice: cost, CurrentPrice: price, Currency: currencyString(p.GetCurrency())}, ID: p.GetPositionID(), Side: side, Value: val})
	}
	return rows, nil
}

func (c *Client) ResearchInstruments(ctx context.Context, codes []string) ([]provider.ResearchInstrument, error) {
	if len(codes) == 0 || len(codes) > 10 {
		return nil, provider.ErrResearchData
	}
	secs, err := securityList(codes)
	if err != nil {
		return nil, provider.ErrResearchData
	}
	for _, sec := range secs {
		if sec.GetMarket() != int32(qotcommon.QotMarket_QotMarket_US_Security) {
			return nil, provider.ErrResearchData
		}
	}
	r := &qotgetstaticinfo.Response{}
	if err := c.callResearch(ctx, ProtoIDQotGetStaticInfo, &qotgetstaticinfo.Request{C2S: &qotgetstaticinfo.C2S{SecurityList: secs}}, r); err != nil {
		return nil, provider.ErrResearchUnavailable
	}
	return researchInstrumentsFromPB(r, codes)
}

func researchInstrumentsFromPB(r *qotgetstaticinfo.Response, codes []string) ([]provider.ResearchInstrument, error) {
	if r == nil || r.RetType == nil || r.GetRetType() != retTypeOK || r.S2C == nil {
		return nil, provider.ErrResearchUnavailable
	}
	want, seen := map[string]bool{}, map[string]bool{}
	for _, code := range codes {
		if want[code] {
			return nil, provider.ErrResearchData
		}
		want[code] = true
	}
	out := make([]provider.ResearchInstrument, 0, len(codes))
	for _, row := range r.S2C.StaticInfoList {
		if row == nil || row.Basic == nil || row.Basic.Security == nil || row.Basic.Security.Market == nil || row.Basic.Security.Code == nil {
			return nil, provider.ErrResearchData
		}
		b := row.Basic
		market, err := qotMarketString(b.Security.GetMarket())
		if err != nil {
			return nil, provider.ErrResearchData
		}
		code := joinCode(market, b.Security.GetCode())
		if !want[code] || seen[code] {
			return nil, provider.ErrResearchData
		}
		seen[code] = true
		kind := "unknown"
		if b.SecType != nil {
			switch qotcommon.SecurityType(b.GetSecType()) {
			case qotcommon.SecurityType_SecurityType_Eqty:
				kind = "equity"
			case qotcommon.SecurityType_SecurityType_Trust:
				kind = "trust_fund"
			case qotcommon.SecurityType_SecurityType_Unknown:
			default:
				if _, ok := qotcommon.SecurityType_name[b.GetSecType()]; ok {
					kind = "unsupported"
				}
			}
		}
		if (kind == "equity" || kind == "trust_fund") && (row.OptionExData != nil || row.FutureExData != nil || row.WarrantExData != nil) {
			return nil, provider.ErrResearchData
		}
		out = append(out, provider.ResearchInstrument{Code: code, Type: kind})
	}
	return out, nil
}
