package opend

import (
	"math"
	"testing"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/qotgetsecuritysnapshot"
	"github.com/futuopen/ftapi4go/pb/qotrequesthistorykl"
	"github.com/futuopen/ftapi4go/pb/qotrequesthistoryklquota"
	"github.com/futuopen/ftapi4go/pb/qotrequestrehab"
)

func i32(v int32) *int32    { return &v }
func i64(v int64) *int64    { return &v }
func f64(v float64) *float64 { return &v }
func str(v string) *string  { return &v }
func bl(v bool) *bool       { return &v }

// 覆盖 OpenD Qot_GetSecuritySnapshot(3203) protobuf 响应到 BenchmarkQuote 的确定性映射。
func TestParseSecuritySnapshotsProtobufMapping(t *testing.T) {
	// 1. RetType != 0 返回错误
	if _, err := parseSecuritySnapshots(&qotgetsecuritysnapshot.Response{
		RetType: i32(-1),
		RetMsg:  str("permission denied"),
		ErrCode: i32(100),
	}); err == nil {
		t.Fatal("RetType != 0 必须返回错误")
	}

	// 2. 正常条目、无昨收条目、未知市场条目与空 Basic 条目混合
	usMkt := int32(qotcommon.QotMarket_QotMarket_US_Security)
	resp := &qotgetsecuritysnapshot.Response{
		RetType: i32(0),
		S2C: &qotgetsecuritysnapshot.S2C{
			SnapshotList: []*qotgetsecuritysnapshot.Snapshot{
				{
					Basic: &qotgetsecuritysnapshot.SnapshotBasicData{
						Security:        &qotcommon.Security{Market: i32(usMkt), Code: str("SPY")},
						CurPrice:        f64(606.00),
						LastClosePrice:  f64(600.00),
						Volume:          i64(12345678),
						UpdateTimestamp: f64(1767360000),
					},
				},
				{
					Basic: &qotgetsecuritysnapshot.SnapshotBasicData{
						Security:       &qotcommon.Security{Market: i32(usMkt), Code: str("TLT")},
						CurPrice:       f64(90.50),
						LastClosePrice: f64(0), // 昨收缺失时不得算出除零/异常涨跌幅
						Volume:         i64(500),
					},
				},
				{
					// 未知市场应安全跳过
					Basic: &qotgetsecuritysnapshot.SnapshotBasicData{
						Security: &qotcommon.Security{Market: i32(999), Code: str("BAD")},
						CurPrice: f64(10),
					},
				},
				{
					// 空 Basic 应安全跳过
					Basic: nil,
				},
			},
		},
	}

	got, err := parseSecuritySnapshots(resp)
	if err != nil {
		t.Fatalf("parseSecuritySnapshots 失败: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("应仅映射 2 条合法快照, got %d: %+v", len(got), got)
	}
	if got[0].Code != "US.SPY" || got[0].CurPrice != "606" || got[0].PrevClose != "600" ||
		got[0].ChangePct == nil || *got[0].ChangePct != "1.00" ||
		got[0].Volume != "12345678" || got[0].QuoteTimeSource != "broker" || got[0].QuoteAsOf == nil {
		t.Fatalf("SPY protobuf 映射异常: %+v", got[0])
	}
	if got[1].Code != "US.TLT" || got[1].CurPrice != "90.5" || got[1].PrevClose != "" ||
		got[1].ChangePct != nil || got[1].QuoteTimeSource != "unknown" {
		t.Fatalf("TLT 无昨收映射异常: %+v", got[1])
	}
}

// 覆盖 M4A 3203 估值、52 周高低点、盘前盘后以及非有限数值/零占位边界保护。
func TestParseSecuritySnapshotsEquityValuationAndBounds(t *testing.T) {
	usMkt := int32(qotcommon.QotMarket_QotMarket_US_Security)
	resp := &qotgetsecuritysnapshot.Response{
		RetType: i32(0),
		S2C: &qotgetsecuritysnapshot.S2C{
			SnapshotList: []*qotgetsecuritysnapshot.Snapshot{
				{
					Basic: &qotgetsecuritysnapshot.SnapshotBasicData{
						Security:            &qotcommon.Security{Market: i32(usMkt), Code: str("AAPL")},
						CurPrice:            f64(240.00),
						LastClosePrice:      f64(235.00),
						Volume:              i64(45000000),
						TurnoverRate:        f64(0.31),
						VolumeRatio:         f64(1.18),
						Amplitude:           f64(2.15),
						Highest52WeeksPrice: f64(260.10),
						Lowest52WeeksPrice:  f64(164.08),
						PreMarket: &qotcommon.PreAfterMarketData{
							Price:      f64(241.25),
							ChangeRate: f64(0.52),
							Volume:     i64(120000),
						},
					},
					EquityExData: &qotgetsecuritysnapshot.EquitySnapshotExData{
						IssuedShares:      i64(15115823000),
						IssuedMarketVal:   f64(3627797520000),
						OutstandingShares: i64(15115823000),
						EarningsPershare:  f64(6.75),
						PeTTMRate:         f64(35.56),
						PbRate:            f64(54.12),
						DividendRatioTTM:  f64(0.42),
					},
				},
				{
					// 非有限数值、倒挂 52W 区间与 0 P/E 占位：单字段安全置 nil，保留基础报价
					Basic: &qotgetsecuritysnapshot.SnapshotBasicData{
						Security:            &qotcommon.Security{Market: i32(usMkt), Code: str("ODD")},
						CurPrice:            f64(50.00),
						LastClosePrice:      f64(49.00),
						Volume:              i64(1000),
						VolumeRatio:         f64(math.NaN()),
						TurnoverRate:        f64(math.Inf(1)),
						Highest52WeeksPrice: f64(40.00), // < Lowest52WeeksPrice
						Lowest52WeeksPrice:  f64(45.00),
						PreMarket:           &qotcommon.PreAfterMarketData{Price: f64(0)},
					},
					EquityExData: &qotgetsecuritysnapshot.EquitySnapshotExData{
						IssuedMarketVal:   f64(500000000),
						OutstandingShares: i64(10000000),
						PeTTMRate:         f64(0), // OpenD N/A 零值占位
						PbRate:            f64(math.Inf(-1)),
						EarningsPershare:  f64(-1.25),
						DividendRatioTTM:  f64(-5.0),
					},
				},
			},
		},
	}

	got, err := parseSecuritySnapshots(resp)
	if err != nil || len(got) != 2 {
		t.Fatalf("parseSecuritySnapshots err=%v len=%d", err, len(got))
	}
	aapl := got[0]
	if aapl.High52W == nil || *aapl.High52W != "260.1" || aapl.Low52W == nil || *aapl.Low52W != "164.08" {
		t.Fatalf("AAPL 52W 区间异常: %+v", aapl)
	}
	if aapl.PETTM == nil || *aapl.PETTM != "35.56" || aapl.PB == nil || *aapl.PB != "54.12" ||
		aapl.MarketCap == nil || *aapl.MarketCap != "3627797520000" ||
		aapl.EPS == nil || *aapl.EPS != "6.7500" ||
		aapl.DividendYieldTTMPct == nil || *aapl.DividendYieldTTMPct != "0.42" ||
		aapl.PreMarket == nil || aapl.PreMarket.Price != "241.25" {
		t.Fatalf("AAPL 估值或盘前映射异常: %+v", aapl)
	}

	odd := got[1]
	if odd.VolumeRatio != nil || odd.TurnoverRatePct != nil || odd.High52W != nil || odd.Low52W != nil || odd.PreMarket != nil {
		t.Fatalf("ODD 脏结构字段必须置 nil: %+v", odd)
	}
	if odd.PETTM != nil || odd.PB != nil || odd.DividendYieldTTMPct != nil {
		t.Fatalf("ODD 0/Inf/负数股息率必须置 nil: %+v", odd)
	}
	if odd.EPS == nil || *odd.EPS != "-1.2500" || odd.MarketCap == nil || *odd.MarketCap != "500000000" {
		t.Fatalf("ODD 合法亏损 EPS 与市值应保留: %+v", odd)
	}
}

// 覆盖 M4A 3103/3104/3105 解析与 CanonicalRehabDigest 确定性及非正前复权价格拒绝。
func TestParseHistoryKLRehabAndQuota(t *testing.T) {
	usMkt := int32(qotcommon.QotMarket_QotMarket_US_Security)
	q, err := parseHistoryKLQuota(&qotrequesthistoryklquota.Response{
		RetType: i32(0),
		S2C: &qotrequesthistoryklquota.S2C{
			UsedQuota:   i32(14),
			RemainQuota: i32(986),
			DetailList: []*qotrequesthistoryklquota.DetailItem{
				{Security: &qotcommon.Security{Market: i32(usMkt), Code: str("AAPL")}, RequestTime: str("2026-12-08")},
			},
		},
	})
	if err != nil || q.RemainQuota != 986 || !q.PulledCodes["US.AAPL"] {
		t.Fatalf("parseHistoryKLQuota 异常: %+v err=%v", q, err)
	}

	rehabRows, err := parseRehabResponse(&qotrequestrehab.Response{
		RetType: i32(0),
		S2C: &qotrequestrehab.S2C{
			RehabList: []*qotcommon.Rehab{
				{
					Time:           str("2026-11-08 00:00:00"),
					CompanyActFlag: i64(64),
					FwdFactorA:     f64(1.0),
					FwdFactorB:     f64(-0.25),
					BwdFactorA:     f64(1.0),
					BwdFactorB:     f64(0.25),
					Dividend:       f64(0.25),
				},
				{
					Time:           str("2024-06-10"),
					CompanyActFlag: i64(1),
					FwdFactorA:     f64(0.1),
					FwdFactorB:     f64(0.0),
					BwdFactorA:     f64(10.0),
					BwdFactorB:     f64(0.0),
					SplitBase:      i32(1),
					SplitErt:       i32(10),
				},
			},
		},
	})
	if err != nil || len(rehabRows) != 2 || rehabRows[0].Date != "2024-06-10" {
		t.Fatalf("parseRehabResponse 排序/解析异常: %+v err=%v", rehabRows, err)
	}
	d1 := CanonicalRehabDigest(rehabRows)
	d2 := CanonicalRehabDigest([]RehabRow{rehabRows[1], rehabRows[0]})
	if len(d1) != 64 || d1 != d2 {
		t.Fatalf("CanonicalRehabDigest 必须与输入顺序无关且为 64 位 hex: %s vs %s", d1, d2)
	}
	if CanonicalRehabDigest(nil) == d1 {
		t.Fatal("空复权表摘要不得与有事件表相同")
	}

	// 正常 K 线解析 + 空点过滤
	bars, nk, err := parseForwardDailyKLPage(&qotrequesthistorykl.Response{
		RetType: i32(0),
		S2C: &qotrequesthistorykl.S2C{
			Security: &qotcommon.Security{Market: i32(usMkt), Code: str("AAPL")},
			KlList: []*qotcommon.KLine{
				{Time: str("2026-12-05 00:00:00"), IsBlank: bl(true)},
				{
					Time:       str("2026-12-07 00:00:00"),
					IsBlank:    bl(false),
					OpenPrice:  f64(238.5),
					HighPrice:  f64(241.0),
					LowPrice:   f64(237.2),
					ClosePrice: f64(240.0),
					Volume:     i64(38000000),
				},
			},
		},
	})
	if err != nil || len(nk) != 0 || len(bars) != 1 || bars[0].Date != "2026-12-07" || bars[0].Close != 240.0 {
		t.Fatalf("parseForwardDailyKLPage 异常: bars=%+v err=%v", bars, err)
	}

	// 极端线性前复权导致 <=0 价格时必须拒绝，防比率除零或负号翻转
	if _, _, err := parseForwardDailyKLPage(&qotrequesthistorykl.Response{
		RetType: i32(0),
		S2C: &qotrequesthistorykl.S2C{
			Security: &qotcommon.Security{Market: i32(usMkt), Code: str("DIV")},
			KlList: []*qotcommon.KLine{
				{
					Time:       str("2020-01-02"),
					IsBlank:    bl(false),
					OpenPrice:  f64(1.0),
					HighPrice:  f64(1.2),
					LowPrice:   f64(-0.05),
					ClosePrice: f64(0.1),
				},
			},
		},
	}); err == nil {
		t.Fatal("包含 <=0 的前复权价格必须报错降级")
	}
}
