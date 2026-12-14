package opend

import (
	"fmt"

	pbnotify "github.com/futuopen/ftapi4go/pb/notify"
	"github.com/futuopen/ftapi4go/pb/qotupdatebasicqot"
	"google.golang.org/protobuf/proto"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/provider"
)

// QuotePush 是一条已解码的 3005 基础报价（含停牌标记）。
type QuotePush struct {
	Quote     provider.Quote
	Suspended bool
}

// DecodeUpdateBasicQot 解码 Qot_UpdateBasicQot(3005)。坏价格整条丢弃，不影响同帧其它标的。
func DecodeUpdateBasicQot(body []byte) []QuotePush {
	resp := &qotupdatebasicqot.Response{}
	if err := proto.Unmarshal(body, resp); err != nil {
		return nil
	}
	list := resp.GetS2C().GetBasicQotList()
	out := make([]QuotePush, 0, len(list))
	for _, q := range list {
		quote, err := quoteFromPB(q)
		if err != nil {
			continue
		}
		out = append(out, QuotePush{Quote: quote, Suspended: quote.Suspended})
	}
	return out
}

// NotifyPush 是 1003 的精简视图。未知子类型 Type 保留原值，不升权限。
type NotifyPush struct {
	Type       int32
	QotLogined *bool
	UsQotRight *int32
	Known      bool // 成功解码
}

// DecodeNotify 解码 Notify(1003)。
func DecodeNotify(body []byte) (NotifyPush, error) {
	resp := &pbnotify.Response{}
	if err := proto.Unmarshal(body, resp); err != nil {
		return NotifyPush{}, fmt.Errorf("opend: unmarshal notify: %w", err)
	}
	s2c := resp.GetS2C()
	if s2c == nil {
		return NotifyPush{}, fmt.Errorf("opend: notify 无 s2c")
	}
	n := NotifyPush{Type: s2c.GetType(), Known: true}
	switch pbnotify.NotifyType(s2c.GetType()) {
	case pbnotify.NotifyType_NotifyType_ConnStatus:
		if cs := s2c.GetConnectStatus(); cs != nil {
			v := cs.GetQotLogined()
			n.QotLogined = &v
		}
	case pbnotify.NotifyType_NotifyType_QotRight:
		if qr := s2c.GetQotRight(); qr != nil {
			v := qr.GetUsQotRight()
			n.UsQotRight = &v
		}
	}
	return n, nil
}
