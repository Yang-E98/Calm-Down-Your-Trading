package opend

import (
	"context"
	"errors"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetstaticinfo"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"github.com/futuopen/ftapi4go/pb/trdgetacclist"
	"github.com/futuopen/ftapi4go/pb/trdgetfunds"
	"github.com/futuopen/ftapi4go/pb/trdgetpositionlist"
	"google.golang.org/protobuf/proto"
	"math"
	"net"
	"testing"
	"time"
)

func rh() *trdcommon.TrdHeader { h, _ := tradeHeader("101", "REAL"); return h }
func rf() *trdgetfunds.Response {
	return &trdgetfunds.Response{RetType: proto.Int32(0), S2C: &trdgetfunds.S2C{Header: rh(), Funds: &trdcommon.Funds{Currency: proto.Int32(2), TotalAssets: proto.Float64(2000), MarketVal: proto.Float64(1700), Cash: proto.Float64(999), CashInfoList: []*trdcommon.AccCashInfo{{Currency: proto.Int32(2), Cash: proto.Float64(300)}}}}}
}
func rp() *trdgetpositionlist.Response {
	return &trdgetpositionlist.Response{RetType: proto.Int32(0), S2C: &trdgetpositionlist.S2C{Header: rh(), PositionList: []*trdcommon.Position{{PositionID: proto.Uint64(1), SecMarket: proto.Int32(2), Code: proto.String("SYN.A"), Name: proto.String("Synthetic"), Qty: proto.Float64(4), Price: proto.Float64(100), Val: proto.Float64(400), Currency: proto.Int32(2), PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long))}}}}
}
func ri() *qotgetstaticinfo.Response {
	return &qotgetstaticinfo.Response{RetType: proto.Int32(0), S2C: &qotgetstaticinfo.S2C{StaticInfoList: []*qotcommon.SecurityStaticInfo{{Basic: &qotcommon.SecurityStaticBasic{Security: &qotcommon.Security{Market: proto.Int32(11), Code: proto.String("SYN.A")}, SecType: proto.Int32(3), LotSize: proto.Int32(100)}}}}}
}
func TestResearchFundsDecoder(t *testing.T) {
	f, err := researchFundsFromPB(rf(), "101")
	if err != nil || f.Currency != "USD" || f.CashRows[0].Cash.String() != "300" {
		t.Fatal(f, err)
	}
	for _, name := range []string{"nil", "s2c", "funds", "header", "account", "environment", "market", "nan", "inf", "overflow", "missing-nav", "missing-currency"} {
		t.Run(name, func(t *testing.T) {
			r := rf()
			wantErr := true
			switch name {
			case "nil":
				r = nil
			case "s2c":
				r.S2C = nil
			case "funds":
				r.S2C.Funds = nil
			case "header":
				r.S2C.Header = nil
			case "account":
				r.S2C.Header.AccID = proto.Uint64(999)
			case "environment":
				r.S2C.Header.TrdEnv = proto.Int32(0)
			case "market":
				r.S2C.Header.TrdMarket = proto.Int32(1)
			case "nan":
				r.S2C.Funds.Cash = proto.Float64(math.NaN())
			case "inf":
				r.S2C.Funds.MarketVal = proto.Float64(math.Inf(1))
			case "overflow":
				r.S2C.Funds.TotalAssets = proto.Float64(math.MaxFloat64)
			case "missing-nav":
				r.S2C.Funds.TotalAssets = nil
				wantErr = false
			case "missing-currency":
				r.S2C.Funds.Currency = nil
				wantErr = false
			}
			f, err := researchFundsFromPB(r, "101")
			if (err != nil) != wantErr {
				t.Fatal(f, err)
			}
			if name == "missing-nav" && f.TotalAssets != nil {
				t.Fatal("missing defaulted")
			}
			if name == "missing-currency" && f.Currency != "UNKNOWN" {
				t.Fatal(f.Currency)
			}
		})
	}
}
func TestResearchPositionDecoder(t *testing.T) {
	for _, name := range []string{"long", "short", "negative", "side", "nil-qty", "nan", "inf", "overflow", "duplicate", "header"} {
		t.Run(name, func(t *testing.T) {
			r := rp()
			p := r.S2C.PositionList[0]
			switch name {
			case "short":
				p.PositionSide = proto.Int32(int32(trdcommon.PositionSide_PositionSide_Short))
				p.Val = proto.Float64(-400)
			case "negative":
				p.Qty = proto.Float64(-4)
			case "side":
				p.PositionSide = proto.Int32(999)
			case "nil-qty":
				p.Qty = nil
			case "nan":
				p.Qty = proto.Float64(math.NaN())
			case "inf":
				p.Price = proto.Float64(math.Inf(1))
			case "overflow":
				p.Val = proto.Float64(math.MaxFloat64)
			case "duplicate":
				r.S2C.PositionList = append(r.S2C.PositionList, p)
			case "header":
				r.S2C.Header.TrdEnv = proto.Int32(0)
			}
			rows, err := researchPositionsFromPB(r, "101")
			if name == "long" || name == "short" {
				if err != nil || rows[0].Code != "US.SYN.A" || rows[0].Market != "US" {
					t.Fatal(rows, err)
				}
				if name == "short" && (rows[0].Qty >= 0 || rows[0].Value >= 0) {
					t.Fatal(rows)
				}
			} else if err == nil || rows != nil {
				t.Fatal("invalid accepted")
			}
		})
	}
}
func TestResearchStaticDecoder(t *testing.T) {
	for _, name := range []string{"equity", "trust", "derivative", "missing", "unknown", "no-type", "no-row", "wrong-market", "duplicate", "extra", "option", "future", "malformed"} {
		t.Run(name, func(t *testing.T) {
			r := ri()
			row := r.S2C.StaticInfoList[0]
			want := "equity"
			bad := false
			switch name {
			case "trust":
				row.Basic.SecType = proto.Int32(4)
				want = "trust_fund"
			case "derivative":
				row.Basic.SecType = proto.Int32(int32(qotcommon.SecurityType_SecurityType_Drvt))
				want = "unsupported"
			case "missing":
				row.Basic.SecType = proto.Int32(0)
				want = "unknown"
			case "unknown":
				row.Basic.SecType = proto.Int32(999)
				want = "unknown"
			case "no-type":
				row.Basic.SecType = nil
				want = "unknown"
			case "no-row":
				r.S2C.StaticInfoList = nil
			case "wrong-market":
				row.Basic.Security.Market = proto.Int32(1)
				bad = true
			case "duplicate":
				r.S2C.StaticInfoList = append(r.S2C.StaticInfoList, row)
				bad = true
			case "extra":
				other := proto.Clone(row).(*qotcommon.SecurityStaticInfo)
				other.Basic.Security.Code = proto.String("EXTRA")
				r.S2C.StaticInfoList = append(r.S2C.StaticInfoList, other)
				bad = true
			case "option":
				row.OptionExData = &qotcommon.OptionStaticExData{}
				bad = true
			case "future":
				row.FutureExData = &qotcommon.FutureStaticExData{}
				bad = true
			case "malformed":
				row.Basic = nil
				bad = true
			}
			out, err := researchInstrumentsFromPB(r, []string{"US.SYN.A"})
			if bad {
				if !errors.Is(err, provider.ErrResearchData) {
					t.Fatal(err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if name == "no-row" {
				if len(out) != 0 {
					t.Fatal(out)
				}
				return
			}
			if out[0].Type != want || out[0].Code != "US.SYN.A" {
				t.Fatal(out)
			}
		})
	}
}

// Net-pipe protocol spy: no real OpenD, subscriptions, or external requests.
func TestResearchWireReadOnly(t *testing.T) {
	local, peer := net.Pipe()
	c := &conn{tcp: local, pending: make(map[uint32]chan frame), handlers: make(map[uint32]func([]byte)), done: make(chan struct{})}
	go c.readLoop()
	defer c.close()
	defer peer.Close()
	client := &Client{conn: c, ConnID: 17}
	finished := make(chan error, 1)
	go func() {
		for _, id := range []uint32{ProtoIDTrdGetAccList, ProtoIDTrdGetFunds, ProtoIDTrdGetPositions, ProtoIDQotGetStaticInfo} {
			f, err := readFrame(peer)
			if err != nil {
				finished <- err
				return
			}
			if f.ProtoID != id {
				finished <- errors.New("unexpected protocol")
				return
			}
			var response proto.Message
			switch id {
			case ProtoIDTrdGetAccList:
				r := &trdgetacclist.Request{}
				_ = proto.Unmarshal(f.Body, r)
				if r.C2S == nil || r.C2S.GetTrdCategory() != int32(trdcommon.TrdCategory_TrdCategory_Security) || !r.C2S.GetNeedGeneralSecAccount() {
					finished <- errors.New("unfiltered accounts")
					return
				}
				response = &trdgetacclist.Response{RetType: proto.Int32(0), S2C: &trdgetacclist.S2C{}}
			case ProtoIDTrdGetFunds:
				r := &trdgetfunds.Request{}
				_ = proto.Unmarshal(f.Body, r)
				if r.C2S == nil || r.C2S.Currency == nil || r.C2S.GetCurrency() != 2 || !researchHeaderMatches(r.C2S.Header, "101") {
					finished <- errors.New("funds request")
					return
				}
				response = rf()
			case ProtoIDTrdGetPositions:
				r := &trdgetpositionlist.Request{}
				_ = proto.Unmarshal(f.Body, r)
				want := &trdgetpositionlist.C2S{Header: rh()}
				if !proto.Equal(r.C2S, want) {
					finished <- errors.New("position filters or refresh")
					return
				}
				response = rp()
			case ProtoIDQotGetStaticInfo:
				r := &qotgetstaticinfo.Request{}
				_ = proto.Unmarshal(f.Body, r)
				secs, _ := securityList([]string{"US.SYN.A"})
				if !proto.Equal(r.C2S, &qotgetstaticinfo.C2S{SecurityList: secs}) {
					finished <- errors.New("static scan or wrong market")
					return
				}
				response = ri()
			}
			body, err := (proto.MarshalOptions{AllowPartial: true}).Marshal(response)
			if err == nil {
				_, err = peer.Write(encodeFrame(frame{ProtoID: id, SerialNo: f.SerialNo, Body: body}))
			}
			if err != nil {
				finished <- err
				return
			}
		}
		finished <- nil
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	// Research decodes partial proto2 responses, then explicitly validates every
	// identity/valuation prerequisite. Unrelated required fields do not erase data.
	if _, err := client.Accounts(ctx); err != nil {
		t.Fatal(err)
	}
	if f, err := client.ResearchFunds(ctx, "101"); err != nil || f.TotalAssets == nil {
		t.Fatal(f, err)
	}
	if p, err := client.ResearchPositions(ctx, "101"); err != nil || len(p) != 1 {
		t.Fatal(p, err)
	}
	if i, err := client.ResearchInstruments(ctx, []string{"US.SYN.A"}); err != nil || len(i) != 1 {
		t.Fatal(i, err)
	}
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	for _, codes := range [][]string{nil, {"HK.SYN"}, make([]string, 11)} {
		if _, err := client.ResearchInstruments(ctx, codes); !errors.Is(err, provider.ErrResearchData) {
			t.Fatal("unbounded static request", err)
		}
	}
}
