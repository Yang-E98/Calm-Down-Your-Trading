package opend

import (
	"math"
	"testing"
	"time"

	"github.com/futuopen/ftapi4go/pb/qotcommon"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

func TestSplitJoinCode(t *testing.T) {
	m, c, err := splitCode("US.AAPL")
	if err != nil || m != "US" || c != "AAPL" {
		t.Fatalf("splitCode: %s %s %v", m, c, err)
	}
	if joinCode("US", "AAPL") != "US.AAPL" {
		t.Error("joinCode 往返失败")
	}
	for _, bad := range []string{"", "AAPL", ".AAPL", "US."} {
		if _, _, err := splitCode(bad); err == nil {
			t.Errorf("splitCode(%q) 应报错", bad)
		}
	}
	// 券商代码本身可含点（如 BRK.B）：只按第一个点切分
	m, c, err = splitCode("US.BRK.B")
	if err != nil || m != "US" || c != "BRK.B" {
		t.Errorf("含点代码切分错误: %s %s %v", m, c, err)
	}
}

// 验收条款（真实 OpenD 验收阻塞修复）：线路值 4 = 官方 v10.10 的
// StockAndOption，锁定的 pb 生成代码缺少该常量，必须显式映射；其他
// 未知值仍映射为空（由资格判定 fail-closed 拒绝）。
func TestSimAccTypeStockAndOption(t *testing.T) {
	if got := simAccTypeString(simAccTypeStockAndOption); got != "STOCK_AND_OPTION" {
		t.Errorf("线路值 4 应映射为 STOCK_AND_OPTION, got %q", got)
	}
	if got := simAccTypeString(9); got != "" {
		t.Errorf("未知线路值应映射为空（fail-closed）, got %q", got)
	}
	a := accountFromPB(&trdcommon.TrdAcc{
		AccID:             proto.Uint64(281756),
		TrdEnv:            proto.Int32(int32(trdcommon.TrdEnv_TrdEnv_Simulate)),
		AccType:           proto.Int32(int32(trdcommon.TrdAccType_TrdAccType_Margin)),
		SimAccType:        proto.Int32(simAccTypeStockAndOption),
		TrdMarketAuthList: []int32{int32(trdcommon.TrdMarket_TrdMarket_US)},
		AccStatus:         proto.Int32(int32(trdcommon.TrdAccStatus_TrdAccStatus_Active)),
	})
	if a.SimAccType != "STOCK_AND_OPTION" {
		t.Errorf("账户映射应保留 STOCK_AND_OPTION: %+v", a)
	}
}

func TestAccountFromPB(t *testing.T) {
	a := accountFromPB(&trdcommon.TrdAcc{
		AccID:             proto.Uint64(281756),
		TrdEnv:            proto.Int32(int32(trdcommon.TrdEnv_TrdEnv_Simulate)),
		AccType:           proto.Int32(int32(trdcommon.TrdAccType_TrdAccType_Margin)),
		SimAccType:        proto.Int32(int32(trdcommon.SimAccType_SimAccType_Stock)),
		TrdMarketAuthList: []int32{int32(trdcommon.TrdMarket_TrdMarket_US), int32(trdcommon.TrdMarket_TrdMarket_HK)},
		AccStatus:         proto.Int32(int32(trdcommon.TrdAccStatus_TrdAccStatus_Active)),
	})
	if a.AccountID != "281756" || a.TrdEnv != "SIMULATE" || a.AccType != "MARGIN" ||
		a.SimAccType != "STOCK" || a.AccStatus != "ACTIVE" {
		t.Errorf("账户映射错误: %+v", a)
	}
	if len(a.TrdMarketAuth) != 2 || a.TrdMarketAuth[0] != "US" || a.TrdMarketAuth[1] != "HK" {
		t.Errorf("市场权限映射错误: %v", a.TrdMarketAuth)
	}
}

func TestPositionFromPB(t *testing.T) {
	p, err := positionFromPB(&trdcommon.Position{
		Code:         proto.String("AAPL"),
		Name:         proto.String("Apple"),
		SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
		PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long)),
		Qty:          proto.Float64(5),
		CostPrice:    proto.Float64(180.25),
		Price:        proto.Float64(191.4523),
		Currency:     proto.Int32(int32(trdcommon.Currency_Currency_USD)),
	})
	if err != nil {
		t.Fatal(err)
	}
	if p.Code != "US.AAPL" || p.Market != "US" || p.Currency != "USD" {
		t.Errorf("持仓标识映射错误: %+v", p)
	}
	if p.Qty != 5*money.Scale || p.CostPrice == nil || *p.CostPrice != 180_250_000 || p.CurrentPrice != 191_452_300 {
		t.Errorf("定点转换错误: qty=%d cost=%v cur=%d", p.Qty, p.CostPrice, p.CurrentPrice)
	}
}

// 验收条款（milestone 3 review finding 3）：持仓方向必须保留——空头负数量
// 编码；未知方向拒绝；可选成本缺失 → nil（绝不当 0）。
func TestPositionFromPBSideAndOptionalCost(t *testing.T) {
	// 空头：券商给正数量 + Short 方向 → 负数量
	short, err := positionFromPB(&trdcommon.Position{
		Code:         proto.String("TSLA"),
		SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
		PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Short)),
		Qty:          proto.Float64(5),
		CostPrice:    proto.Float64(100),
		Price:        proto.Float64(90),
	})
	if err != nil {
		t.Fatal(err)
	}
	if short.Qty != -5*money.Scale {
		t.Errorf("空头应为负数量: %d", short.Qty)
	}

	// 未知方向：拒绝（整批失败由调用方保证）
	if _, err := positionFromPB(&trdcommon.Position{
		Code:         proto.String("X"),
		SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
		PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Unknown)),
		Qty:          proto.Float64(1),
		Price:        proto.Float64(1),
	}); err == nil {
		t.Error("未知持仓方向应被拒绝")
	}

	// 可选成本缺失：官方语义"没传代表此值无效" → nil
	noCost, err := positionFromPB(&trdcommon.Position{
		Code:         proto.String("AAPL"),
		SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
		PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long)),
		Qty:          proto.Float64(1),
		Price:        proto.Float64(190),
	})
	if err != nil {
		t.Fatal(err)
	}
	if noCost.CostPrice != nil {
		t.Errorf("缺失成本应为 nil，绝不当 0: %v", *noCost.CostPrice)
	}
}

// 验收条款（Brief v5 broker 边界）：NaN/±Inf/超范围在舍入前被拒绝，
// 未知市场枚举同样拒绝——任一失败导致整批拒绝由调用方保证。
func TestPositionFromPBRejectsBadValues(t *testing.T) {
	base := func() *trdcommon.Position {
		return &trdcommon.Position{
			Code:         proto.String("X"),
			SecMarket:    proto.Int32(int32(trdcommon.TrdSecMarket_TrdSecMarket_US)),
			PositionSide: proto.Int32(int32(trdcommon.PositionSide_PositionSide_Long)),
			Qty:          proto.Float64(1),
			CostPrice:    proto.Float64(1),
			Price:        proto.Float64(1),
		}
	}
	nan := base()
	nan.Qty = proto.Float64(math.NaN())
	if _, err := positionFromPB(nan); err == nil {
		t.Error("NaN qty 应被拒绝")
	}
	inf := base()
	inf.Price = proto.Float64(math.Inf(1))
	if _, err := positionFromPB(inf); err == nil {
		t.Error("Inf price 应被拒绝")
	}
	huge := base()
	huge.CostPrice = proto.Float64(1e19)
	if _, err := positionFromPB(huge); err == nil {
		t.Error("超范围 cost 应被拒绝")
	}
	badMarket := base()
	badMarket.SecMarket = proto.Int32(99)
	if _, err := positionFromPB(badMarket); err == nil {
		t.Error("未知证券市场应被拒绝")
	}
}

func TestQuoteFromPB(t *testing.T) {
	ts := time.Date(2026, 8, 31, 20, 0, 0, 0, time.UTC)
	q, err := quoteFromPB(&qotcommon.BasicQot{
		Security: &qotcommon.Security{
			Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
			Code:   proto.String("AAPL"),
		},
		CurPrice:        proto.Float64(191.4523),
		UpdateTimestamp: proto.Float64(float64(ts.Unix())),
	})
	if err != nil {
		t.Fatal(err)
	}
	if q.Code != "US.AAPL" || q.CurPrice != 191_452_300 {
		t.Errorf("报价映射错误: %+v", q)
	}
	if q.QuoteTimeSource != "broker" || q.QuoteAsOf == nil || !q.QuoteAsOf.Equal(ts) {
		t.Errorf("报价时间错误: %v %s", q.QuoteAsOf, q.QuoteTimeSource)
	}

	// 时间缺失：诚实降级 null/unknown，但不算错误
	q2, err := quoteFromPB(&qotcommon.BasicQot{
		Security: &qotcommon.Security{
			Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
			Code:   proto.String("NVDA"),
		},
		CurPrice: proto.Float64(900),
	})
	if err != nil {
		t.Fatal(err)
	}
	if q2.QuoteAsOf != nil || q2.QuoteTimeSource != "unknown" {
		t.Errorf("缺失时间应为 null/unknown: %+v", q2)
	}

	// 价格 NaN：拒绝
	if _, err := quoteFromPB(&qotcommon.BasicQot{
		Security: &qotcommon.Security{
			Market: proto.Int32(int32(qotcommon.QotMarket_QotMarket_US_Security)),
			Code:   proto.String("BAD"),
		},
		CurPrice: proto.Float64(math.NaN()),
	}); err == nil {
		t.Error("NaN 价格应被拒绝")
	}
}
