package notify

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Notifier 是推送通道抽象，未来 FCM/ntfy 双通道并行。
type Notifier interface {
	// Send 推送一条通知。priority: 1(min)~5(urgent)，目标价触发建议用 5。
	Send(ctx context.Context, title, message string, priority int) error
}

// StatusError 表示 ntfy HTTP 非 2xx。供出站 worker 区分 429/5xx 与 4xx。
type StatusError struct {
	Status int
	Body   string
}

func (e StatusError) Error() string {
	return fmt.Sprintf("notify: ntfy status %d: %s", e.Status, e.Body)
}

// Ntfy 通过 ntfy 服务推送（https://docs.ntfy.sh）。
type Ntfy struct {
	BaseURL string // 如 https://ntfy.sh 或自托管地址
	Topic   string // 主题名，视作密码使用长随机串
	client  *http.Client
}

func NewNtfy(baseURL, topic string) *Ntfy {
	return &Ntfy{
		BaseURL: strings.TrimRight(baseURL, "/"),
		Topic:   topic,
		client:  &http.Client{Timeout: 10 * time.Second},
	}
}

func (n *Ntfy) Configured() bool {
	return n != nil && n.BaseURL != "" && n.Topic != ""
}

func (n *Ntfy) Send(ctx context.Context, title, message string, priority int) error {
	if n == nil || n.BaseURL == "" || n.Topic == "" {
		return StatusError{Status: 0, Body: "ntfy 未配置"}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		n.BaseURL+"/"+n.Topic, strings.NewReader(message))
	if err != nil {
		return err
	}
	req.Header.Set("Title", title)
	req.Header.Set("Priority", fmt.Sprintf("%d", priority))
	resp, err := n.client.Do(req)
	if err != nil {
		return fmt.Errorf("notify: ntfy send: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return StatusError{Status: resp.StatusCode, Body: string(b)}
	}
	return nil
}

// Noop 在未配置任何通道时使用。Send 返回 nil，但 Configured()=false——
// 出站 worker 不得把 Noop 当成 DELIVERED。
type Noop struct{}

func (Noop) Send(context.Context, string, string, int) error { return nil }

// IsConfigured 判定当前 Notifier 是否可以当作成功通道。Noop 与空 topic 都不是。
func IsConfigured(n Notifier) bool {
	if n == nil {
		return false
	}
	switch t := n.(type) {
	case Noop:
		return false
	case *Noop:
		return false
	case *Ntfy:
		return t.Configured()
	default:
		return true
	}
}
