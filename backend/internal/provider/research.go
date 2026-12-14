package provider

import (
	"context"
	"errors"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
)

// 研究读取保留可选字段及原始val，绝不改变Phase 2接口或直接序列化这些内部类型。
var (
	ErrResearchIdentity    = errors.New("research_identity_mismatch")
	ErrResearchData        = errors.New("research_invalid_data")
	ErrResearchUnavailable = errors.New("research_unavailable")
)

type ResearchCash struct {
	Currency string
	Cash     *money.Micros
}

type ResearchFunds struct {
	Currency               string
	TotalAssets, MarketVal *money.Micros
	CashRows               []ResearchCash
}

type ResearchPosition struct {
	Position
	ID    uint64 // 仅后端去重，不进入研究DTO。
	Side  string
	Value money.Micros
}

type ResearchInstrument struct {
	Code string // 已由adapter映射市场的规范键，不比较trade/qot枚举数字。
	Type string // equity / trust_fund / unsupported / unknown
}

// ResearchBroker不含订阅/交易能力。Accounts必须是证券类别的完整账户查询。
type ResearchBroker interface {
	Accounts(context.Context) ([]Account, error)
	ResearchFunds(context.Context, string) (ResearchFunds, error)
	ResearchPositions(context.Context, string) ([]ResearchPosition, error)
	ResearchInstruments(context.Context, []string) ([]ResearchInstrument, error)
	ConnectionID() uint64
	Done() <-chan struct{}
}
