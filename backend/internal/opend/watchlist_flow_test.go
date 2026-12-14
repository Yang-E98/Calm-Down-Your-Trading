package opend

import (
	"context"
	"errors"
	"math"
	"testing"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetcapitaldistribution"
	"github.com/futuopen/ftapi4go/pb/qotgetcapitalflow"
	"github.com/futuopen/ftapi4go/pb/qotgetusersecurity"
	"github.com/futuopen/ftapi4go/pb/qotgetusersecuritygroup"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

func TestMarketCapabilityAndSGShortCircuit(t *testing.T) {
	if got := provider.MarketQuoteCapability("US"); got != provider.MarketCapabilitySupported {
		t.Fatalf("US capability = %q, want supported", got)
	}
	if got := provider.MarketQuoteCapability("SG"); got != provider.MarketCapabilityUnsupportedByOpenD {
		t.Fatalf("SG capability = %q, want unsupported_by_opend", got)
	}
	if tz, ok := provider.MarketTimezone("SG"); !ok || tz != "Asia/Singapore" {
		t.Fatalf("SG timezone = (%q, %v), want Asia/Singapore", tz, ok)
	}

	// 未连接任何服务端（conn=nil）时，SG 代码必须在客户端本地被短路，绝不触发网络调用或空指针。
	c := &Client{}
	snaps, err := c.SecuritySnapshots(context.Background(), []string{"SG.D05", "SG.C6L"})
	if err != nil || len(snaps) != 0 {
		t.Fatalf("SecuritySnapshots(SG.*) = (%v, %v), want empty nil without network call", snaps, err)
	}
	if _, err := c.RequestForwardDailyKL(context.Background(), "SG.D05", "2026-01-01", "2026-12-01", 30); !errors.Is(err, ErrUnsupportedMarket) {
		t.Fatalf("RequestForwardDailyKL(SG.D05) err = %v, want ErrUnsupportedMarket", err)
	}
	if _, err := c.RequestRawDailyKL(context.Background(), "SG.C6L", "2026-01-01", "2026-12-01", 30); !errors.Is(err, ErrUnsupportedMarket) {
		t.Fatalf("RequestRawDailyKL(SG.C6L) err = %v, want ErrUnsupportedMarket", err)
	}
	if _, err := c.CapitalDistribution(context.Background(), "SG.D05"); !errors.Is(err, ErrUnsupportedMarket) {
		t.Fatalf("CapitalDistribution(SG.D05) err = %v, want ErrUnsupportedMarket", err)
	}
	if _, err := c.CapitalFlowDaily(context.Background(), "SG.C6L", "2026-12-01", "2026-12-08"); !errors.Is(err, ErrUnsupportedMarket) {
		t.Fatalf("CapitalFlowDaily(SG.C6L) err = %v, want ErrUnsupportedMarket", err)
	}
}

func TestParseUserSecuritiesDecodesUSSGAndLeveragedETF(t *testing.T) {
	retOK := int32(0)
	resp := &qotgetusersecurity.Response{
		RetType: &retOK,
		S2C: &qotgetusersecurity.S2C{
			StaticInfoList: []*qotcommon.SecurityStaticInfo{
				{
					Basic: &qotcommon.SecurityStaticBasic{
						Security: &qotcommon.Security{
							Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
							Code:   proto.String("NVDA"),
						},
						Id:      proto.Int64(1),
						LotSize: proto.Int32(1),
						SecType: proto.Int32(int32(qotcommon.SecurityType_SecurityType_Eqty)),
						Name:    proto.String("NVIDIA"),
					},
				},
				{
					Basic: &qotcommon.SecurityStaticBasic{
						Security: &qotcommon.Security{
							Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
							Code:   proto.String("SKHX"),
						},
						Id:      proto.Int64(2),
						LotSize: proto.Int32(1),
						SecType: proto.Int32(int32(qotcommon.SecurityType_SecurityType_Trust)),
						Name:    proto.String("2X Long SK Hynix Daily ETF"),
					},
				},
				{
					Basic: &qotcommon.SecurityStaticBasic{
						Security: &qotcommon.Security{
							Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_SG_Security)),
							Code:   proto.String("D05"),
						},
						Id:      proto.Int64(3),
						LotSize: proto.Int32(100),
						SecType: proto.Int32(int32(qotcommon.SecurityType_SecurityType_Eqty)),
						Name:    proto.String("DBS Group Holdings"),
					},
				},
			},
		},
	}

	items, err := parseUserSecurities(resp)
	if err != nil {
		t.Fatalf("parseUserSecurities error: %v", err)
	}
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3", len(items))
	}
	if items[0].Code != "US.NVDA" || items[0].MarketSupportStatus != "supported" || items[0].InstrumentSubtype != "common_equity" {
		t.Fatalf("unexpected US.NVDA item: %+v", items[0])
	}
	if items[1].Code != "US.SKHX" || items[1].SecType != "trust_fund" || items[1].InstrumentSubtype != "leveraged_etf" {
		t.Fatalf("unexpected US.SKHX item: %+v", items[1])
	}
	if items[2].Code != "SG.D05" || items[2].Market != "SG" || items[2].MarketSupportStatus != "unsupported_by_opend" {
		t.Fatalf("unexpected SG.D05 item: %+v", items[2])
	}
}

func TestParseCapitalDistributionAndFlow(t *testing.T) {
	retOK := int32(0)
	distResp := &qotgetcapitaldistribution.Response{
		RetType: &retOK,
		S2C: &qotgetcapitaldistribution.S2C{
			CapitalInSuper:  proto.Float64(12000000),
			CapitalInBig:    proto.Float64(8000000),
			CapitalInMid:    proto.Float64(3000000),
			CapitalInSmall:  proto.Float64(2000000),
			CapitalOutSuper: proto.Float64(4000000),
			CapitalOutBig:   proto.Float64(5000000),
			CapitalOutMid:   proto.Float64(3000000),
			CapitalOutSmall: proto.Float64(6000000),
			UpdateTime:      proto.String("2026-12-08 16:00:00"),
			UpdateTimestamp: proto.Float64(1796763600),
		},
	}
	snap, err := parseCapitalDistribution("US.NVDA", distResp)
	if err != nil {
		t.Fatalf("parseCapitalDistribution error: %v", err)
	}
	if snap.MainNetInflow() != 11000000 {
		t.Fatalf("MainNetInflow = %v, want 11000000", snap.MainNetInflow())
	}
	if snap.SmallNetInflow() != -4000000 {
		t.Fatalf("SmallNetInflow = %v, want -4000000", snap.SmallNetInflow())
	}

	nanResp := &qotgetcapitaldistribution.Response{
		RetType: &retOK,
		S2C: &qotgetcapitaldistribution.S2C{
			CapitalInBig:    proto.Float64(math.NaN()),
			CapitalInMid:    proto.Float64(0),
			CapitalInSmall:  proto.Float64(0),
			CapitalOutBig:   proto.Float64(0),
			CapitalOutMid:   proto.Float64(0),
			CapitalOutSmall: proto.Float64(0),
		},
	}
	if _, err := parseCapitalDistribution("US.NVDA", nanResp); err == nil {
		t.Fatalf("expected NaN capital distribution to fail")
	}

	flowResp := &qotgetcapitalflow.Response{
		RetType: &retOK,
		S2C: &qotgetcapitalflow.S2C{
			FlowItemList: []*qotgetcapitalflow.CapitalFlowItem{
				{
					InFlow:      proto.Float64(5000000),
					Time:        proto.String("2026-12-08 00:00:00"),
					MainInFlow:  proto.Float64(7000000),
					SuperInFlow: proto.Float64(4000000),
					BigInFlow:   proto.Float64(3000000),
					MidInFlow:   proto.Float64(-500000),
					SmlInFlow:   proto.Float64(-1500000),
				},
			},
		},
	}
	rows, err := parseCapitalFlowDaily("US.NVDA", flowResp)
	if err != nil || len(rows) != 1 || rows[0].Date != "2026-12-08" || rows[0].MainInFlow != 7000000 {
		t.Fatalf("unexpected CapitalFlowDaily rows: %+v, err=%v", rows, err)
	}

	retPermErr := int32(-1)
	permResp := &qotgetusersecuritygroup.Response{
		RetType: &retPermErr,
		RetMsg:  proto.String("No right / 行情权限不足"),
	}
	if _, err := parseUserSecurityGroups(permResp); !errors.Is(err, ErrQuotePermissionUnavailable) {
		t.Fatalf("expected ErrQuotePermissionUnavailable, got %v", err)
	}
}
