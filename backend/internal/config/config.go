// Package config 加载后端配置。
//
// 查找顺序：显式传入路径 -> ./config.yaml -> 内置默认值。
// 敏感信息（如 ntfy topic）不要提交到 git，config.yaml 已在 .gitignore 中。
package config

import (
	"fmt"
	"os"
	"time"

	"gopkg.in/yaml.v3"
)

type Config struct {
	OpenD    OpenD    `yaml:"opend"`
	HTTP     HTTP     `yaml:"http"`
	Notify   Notify   `yaml:"notify"`
	Analysis Analysis `yaml:"analysis"`
	Store    Store    `yaml:"store"`
	Trd      Trd      `yaml:"trd"`
	Research Research `yaml:"research"`
	Quote    Quote    `yaml:"quote"`
	Trigger  Trigger  `yaml:"trigger"`
}

// Research selects a REAL account independently of the simulated trading account.
type Research struct {
	AccountID string `yaml:"account_id"`
}

type Quote struct {
	MaxBasicSubs  int           `yaml:"max_basic_subs"`
	StaleAfter    time.Duration `yaml:"stale_after"`
	MaxFutureSkew time.Duration `yaml:"max_future_skew"`
	QueueSlots    int           `yaml:"queue_slots"`
}

type Trigger struct {
	// Evaluate 为 false 时停止新的到价 CAS（回滚第 1 步）。出站 worker 继续跑。
	Evaluate bool          `yaml:"evaluate"`
	Lease    time.Duration `yaml:"lease"`
}

type Trd struct {
	// AccountID 可选：指定要服务的模拟账户号（十进制字符串）。
	// 未配置时：恰好一个合格 SIMULATE 账户则自动选定；多个则 API 返回
	// account_selection_required 并列出候选。交易环境固定 SIMULATE
	//（实盘属 Phase 4/5，需独立评审 + 用户批准）。
	AccountID string `yaml:"account_id"`
}

type Store struct {
	// Path SQLite 数据库文件路径（规则/账户目录/持仓快照的权威源）。
	// 迁移前自动备份到同目录 backup/，保留最近 3 份
	Path string `yaml:"path"`
}

type OpenD struct {
	Addr string `yaml:"addr"` // OpenD 网关地址，默认 127.0.0.1:11111
	// ReconnectInterval 连接断开后的重连间隔
	ReconnectInterval time.Duration `yaml:"reconnect_interval"`
}

type HTTP struct {
	Listen string `yaml:"listen"` // REST API 监听地址。走 Tailscale 时监听 tailscale IP 或 0.0.0.0
	// AuthToken /api/* 接口的 Bearer Token。为空则关闭鉴权（仅限本机开发）。
	// 生成建议：openssl rand -hex 24
	AuthToken string `yaml:"auth_token"`
}

type Notify struct {
	// NtfyURL 自托管或公共 ntfy 服务地址，如 https://ntfy.sh
	NtfyURL string `yaml:"ntfy_url"`
	// NtfyTopic 推送主题。视作密码，建议使用长随机串
	NtfyTopic string `yaml:"ntfy_topic"`
}

type Analysis struct {
	// Dir 是 Phase 3A 分析私有文件根目录（inputs/ reports/ inbox/）。
	// 载荷与报告正文只在这里，SQLite 只存元数据（BRIEF-20260910 v2 §5）。
	// Windows 上须用 ACL 限制为运行账户可读写；POSIX 0600 不是替代。
	Dir string `yaml:"dir"`
	// ExecutorID / ExecutorToken 是执行器（本机受限 Codex 适配器）的独立身份
	// 与凭据。只允许 claim / payload / complete / fail 四条路由；不能调用
	// 规则、持仓或管理接口。为空、或与 http.auth_token 相同 → 执行器接口
	// 整体禁用（返回 503），不会退化为共用管理 token。
	ExecutorID    string `yaml:"executor_id"`
	ExecutorToken string `yaml:"executor_token"`
	// MaintenanceEvery 是期限清扫 + 文件 inbox 导入的周期（默认 15s）。
	MaintenanceEvery time.Duration `yaml:"maintenance_every"`
	// BaselineSchemaVersion 是未显式指定 schema_version 时 daily_baseline 的默认契约版本（默认 0→1；M4B 可配置为 2）。
	BaselineSchemaVersion int `yaml:"baseline_schema_version"`
}

func Default() Config {
	return Config{
		OpenD: OpenD{
			Addr:              "127.0.0.1:11111",
			ReconnectInterval: 10 * time.Second,
		},
		HTTP:     HTTP{Listen: "127.0.0.1:8080"},
		Analysis: Analysis{Dir: "data/analysis", ExecutorID: "codex-local", MaintenanceEvery: 15 * time.Second},
		Store:    Store{Path: "data/stock-manager.db"},
		Quote: Quote{
			MaxBasicSubs:  80,
			StaleAfter:    120 * time.Second,
			MaxFutureSkew: 30 * time.Second,
			QueueSlots:    1024,
		},
		Trigger: Trigger{Evaluate: true, Lease: 30 * time.Second},
	}
}

// Load 从 path 读取配置；path 为空时尝试 ./config.yaml，不存在则返回默认值。
func Load(path string) (Config, error) {
	cfg := Default()
	explicit := path != ""
	if path == "" {
		path = "config.yaml"
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) && !explicit {
			return cfg, nil
		}
		return cfg, fmt.Errorf("config: read %s: %w", path, err)
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		return cfg, fmt.Errorf("config: parse %s: %w", path, err)
	}
	return cfg, nil
}
