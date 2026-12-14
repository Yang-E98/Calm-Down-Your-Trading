package research

import (
	"errors"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

func mapFunds(f provider.ResearchFunds, err error, at time.Time) Funds {
	out := Funds{Status: "unavailable", CurrencyBasis: "unproven", ValuationBasis: "unproven", CashBasis: "unproven"}
	if err != nil {
		out.Reason = "funds_unavailable"
		if errors.Is(err, provider.ErrResearchData) {
			out.Reason = "funds_invalid_data"
		}
		return out
	}
	if f.Currency == "" || f.Currency == "UNKNOWN" {
		out.Reason = "currency_unproven"
		return out
	}
	if f.Currency != "USD" {
		out.Reason = "currency_mismatch"
		return out
	}
	ccy := "USD"
	out.Currency = &ccy
	out.RetrievedAt = timePtr(at)
	out.CurrencyBasis = "response_usd"
	out.ValuationBasis = "response_denomination_only"
	out.TotalAssets, out.MarketVal = f.TotalAssets, f.MarketVal
	validShape := len(f.CashRows) > 0
	count := 0
	seen := map[string]bool{}
	for _, row := range f.CashRows {
		if !knownCurrency(row.Currency) || seen[row.Currency] || row.Cash == nil {
			validShape = false
		}
		seen[row.Currency] = true
		if row.Currency == "USD" {
			count++
			out.Cash = row.Cash
		}
	}
	if validShape {
		out.ValuationBasis = "broker_converted"
	}
	switch {
	case count == 0:
		out.CashReason = "usd_cash_missing"
	case count > 1:
		out.Cash = nil
		out.CashReason = "usd_cash_ambiguous"
	case out.Cash == nil:
		out.CashReason = "usd_cash_missing"
	default:
		out.CashBasis = "native_usd_cash_info"
	}
	out.Status = "complete"
	if out.TotalAssets == nil || out.MarketVal == nil || out.Cash == nil {
		out.Status = "partial"
		out.Reason = "funds_fields_missing"
	}
	return out
}

func knownCurrency(s string) bool {
	switch s {
	case "USD", "HKD", "CNH", "JPY", "SGD", "AUD", "CAD", "MYR":
		return true
	default:
		return false
	}
}

type instrumentEvidence struct {
	kind, reason string
	at           *time.Time
}

func matchInstruments(codes []string, rows []provider.ResearchInstrument, err error, at time.Time) map[string]instrumentEvidence {
	out := make(map[string]instrumentEvidence, len(codes))
	for _, code := range codes {
		out[code] = instrumentEvidence{reason: "instrument_evidence_missing"}
	}
	invalid := false
	if err == nil {
		seen := map[string]bool{}
		for _, row := range rows {
			if _, ok := out[row.Code]; !ok || seen[row.Code] {
				invalid = true
				break
			}
			seen[row.Code] = true
			switch row.Type {
			case "equity", "trust_fund", "unsupported":
				out[row.Code] = instrumentEvidence{kind: row.Type, at: timePtr(at)}
			case "unknown", "":
			default:
				invalid = true
			}
		}
	}
	if err != nil || invalid {
		reason := "instrument_evidence_unavailable"
		if invalid || errors.Is(err, provider.ErrResearchData) {
			reason = "instrument_evidence_invalid"
		}
		for _, code := range codes {
			out[code] = instrumentEvidence{reason: reason}
		}
	}
	return out
}

func abs(v money.Micros) (money.Micros, error) {
	if v < 0 {
		return money.Sub(0, v)
	}
	return v, nil
}

func valuePosition(p provider.ResearchPosition, e instrumentEvidence) (Item, error) {
	i := Item{Market: p.Market, Code: p.Code, Name: p.Name, Side: p.Side, Qty: p.Qty, CostPrice: p.CostPrice, CurrentPrice: p.CurrentPrice, Currency: p.Currency, QuoteTimeSource: "unknown", InstrumentType: "unknown", InstrumentEvidence: "none", Reason: e.reason}
	if e.kind != "" {
		i.InstrumentType = e.kind
		i.InstrumentEvidence = "opend_static_info"
		i.InstrumentRetrievedAt = e.at
	}
	switch {
	case p.Market != "US":
		i.Reason = "position_market_mismatch"
		return i, nil
	case p.Currency == "UNKNOWN" || p.Currency == "":
		i.Reason = "currency_unproven"
		return i, nil
	case p.Currency != "USD":
		i.Reason = "currency_mismatch"
		return i, nil
	case e.kind == "unsupported":
		i.Reason = "unsupported_instrument"
		return i, nil
	case e.kind != "equity" && e.kind != "trust_fund":
		if i.Reason == "" {
			i.Reason = "instrument_evidence_missing"
		}
		return i, nil
	}
	value, err := money.Mul(p.Qty, p.CurrentPrice)
	if err != nil {
		return i, err
	}
	diff, err := money.Sub(value, p.Value)
	if err != nil {
		return i, err
	}
	diff, err = abs(diff)
	if err != nil {
		return i, err
	}
	absVal, err := abs(p.Value)
	if err != nil {
		return i, err
	}
	tolerance, err := money.Mul(absVal, money.Micros(100))
	if err != nil {
		return i, err
	} // 0.0001
	if tolerance < 10000 {
		tolerance = 10000
	} // 0.01 USD
	if diff > tolerance {
		i.Reason = "valuation_mismatch"
		return i, nil
	}
	i.MarketValue = &value
	i.Reason = ""
	if p.CostPrice != nil {
		delta, err := money.Sub(p.CurrentPrice, *p.CostPrice)
		if err != nil {
			return i, err
		}
		pl, err := money.Mul(delta, p.Qty)
		if err != nil {
			return i, err
		}
		i.PLValue = &pl
		cost, err := money.Mul(*p.CostPrice, p.Qty)
		if err != nil {
			return i, err
		}
		cost, err = abs(cost)
		if err != nil {
			return i, err
		}
		if cost != 0 {
			ratio, err := money.Div(pl, cost)
			if err != nil {
				return i, err
			}
			i.PLRatio = &ratio
		}
	}
	return i, nil
}
