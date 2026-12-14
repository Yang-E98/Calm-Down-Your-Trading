package trigger

import (
	"fmt"
	"strings"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/money"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
)

const emptyNotePlaceholder = "（建立计划时未写理由 / no note at plan time）"

func FormatHit(code string, dir rules.Direction, price money.Micros, note, eventID string) (title, body string) {
	kindZH, kindEN := "止盈", "target"
	if dir == rules.Below {
		kindZH, kindEN = "止损", "stop"
	}
	title = fmt.Sprintf("%s 触及%s / %s %s hit", code, kindZH, code, kindEN)
	n := note
	if strings.TrimSpace(n) == "" {
		n = emptyNotePlaceholder
	}
	body = fmt.Sprintf("price=%s direction=%s\n%s\nevent_id=%s", price.String(), dir, n, eventID)
	return title, body
}
