package server

// 跨客户端线协议契约测试（Brief v5 验收：跨端针对同一后端响应的契约测试）。
//
// testdata/ 下的夹具是**唯一契约源**：本测试把 Go 端实际序列化结果与夹具
// 逐字节对齐；Android 的 ContractTest.kt 读取同一份文件解码断言。任何一端
// 想改线协议，都必须先让这两个测试同时通过——契约漂移在 CI 即被拦截。
//
// 重新生成夹具：go test ./internal/server -run WireContract -update

import (
	"bytes"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"

	"encoding/json"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/portfolio"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

var update = flag.Bool("update", false, "重写 testdata 契约夹具")

func mustDec(t *testing.T, s string) money.Micros {
	t.Helper()
	v, err := money.ParseDecimal(s)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func checkGolden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join("testdata", name)
	if *update {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(got, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("契约夹具缺失（用 -update 生成）: %v", err)
	}
	if !bytes.Equal(bytes.TrimSpace(want), bytes.TrimSpace(got)) {
		t.Errorf("线协议与契约夹具不一致（改契约必须同步 Android ContractTest）\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
}

// 持仓信封：覆盖多头（全字段）、空头（负数量 + 未知成本 → null 盈亏 +
// 未知报价时间）、离线快照信封三种契约要点。
func TestPositionsEnvelopeWireContract(t *testing.T) {
	cost := mustDec(t, "100")
	plv := mustDec(t, "10")
	ratio := mustDec(t, "0.05")
	qt := time.Date(2026, 9, 1, 14, 30, 0, 0, time.UTC)
	env := portfolio.Envelope{
		Items: []portfolio.Item{
			{
				Market: "US", Code: "US.AAPL", Name: "Apple", Side: "LONG",
				Qty: mustDec(t, "2"), CostPrice: &cost, CurrentPrice: mustDec(t, "105"),
				PLValue: &plv, PLRatio: &ratio, Currency: "USD",
				QuoteAsOf: &qt, QuoteTimeSource: "broker",
			},
			{
				Market: "US", Code: "US.TSLA", Name: "", Side: "SHORT",
				Qty: mustDec(t, "-5"), CostPrice: nil, CurrentPrice: mustDec(t, "90"),
				PLValue: nil, PLRatio: nil, Currency: "USD",
				QuoteAsOf: nil, QuoteTimeSource: "unknown",
			},
		},
		RetrievedAt: time.Date(2026, 9, 1, 14, 42, 46, 0, time.UTC),
		Source:      "snapshot",
		Stale:       true,
		AccountID:   "26000000",
		TrdEnv:      "SIMULATE",
	}
	got, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "positions_envelope.json", got)

	// 关键字符串性质显式断言（防止未来有人把字段改回 number）
	for _, want := range []string{`"qty": "2"`, `"cost_price": "100"`, `"pl_ratio": "0.05"`,
		`"qty": "-5"`, `"cost_price": null`, `"pl_value": null`} {
		if !bytes.Contains(got, []byte(want)) {
			t.Errorf("信封 JSON 缺少契约片段 %s", want)
		}
	}
}

// 规则：price 十进制字符串（输入输出一致）。
func TestRuleWireContract(t *testing.T) {
	r := rules.Rule{
		ID: "r1", Code: "US.AAPL", Direction: rules.Below,
		Price: mustDec(t, "180.25"), Note: "跌破180.25止损",
		Market: "US", Currency: "USD", Status: rules.StatusActive,
		Version: 1, CreatedAt: time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC),
	}
	got, err := json.MarshalIndent(r, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "rule.json", got)
	if !bytes.Contains(got, []byte(`"price": "180.25"`)) {
		t.Error("rule price 必须是十进制字符串")
	}
}
