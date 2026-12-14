// stock-manager 后端入口。
//
// 启动流程：加载配置 -> 启动 REST API -> 后台守护循环维持 OpenD 连接。
// OpenD 不可用时服务照常运行（App 仍能查看规则/历史数据），连上后自动恢复。
package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/analysis"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/config"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/notify"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/opend"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/portfolio"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/rules"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/server"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/store"
	"github.com/Yang-E98/Calm-Down-Your-Trading/backend/internal/trigger"
)

func main() {
	configPath := flag.String("config", "", "配置文件路径（默认 ./config.yaml，不存在则用内置默认值）")
	flag.Parse()

	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load(*configPath)
	if err != nil {
		log.Error("load config failed", "err", err)
		os.Exit(1)
	}

	// Phase 3A 分析私有文件目录（载荷/报告正文只在这里；SQLite 只存元数据）
	files, err := analysis.NewFiles(cfg.Analysis.Dir)
	if err != nil {
		log.Error("init analysis files failed", "err", err)
		os.Exit(1)
	}

	var notifier notify.Notifier = notify.Noop{}
	if cfg.Notify.NtfyURL != "" && cfg.Notify.NtfyTopic != "" {
		notifier = notify.NewNtfy(cfg.Notify.NtfyURL, cfg.Notify.NtfyTopic)
		log.Info("ntfy notifier enabled", "url", cfg.Notify.NtfyURL)
	} else {
		log.Warn("notify 未配置，到价事件将进入 BLOCKED 而非 DELIVERED（见 config.example.yaml）")
	}

	// fail-closed：监听地址不在白名单（loopback/Tailscale）内时拒绝启动，
	// 宁可不服务也不带病运行（BRIEF-20260827，用户已批准的安全边界）
	if err := server.ValidateListenAddr(cfg.HTTP.Listen, cfg.HTTP.AuthToken); err != nil {
		log.Error("监听地址校验失败，拒绝启动", "listen", cfg.HTTP.Listen, "err", err)
		os.Exit(1)
	}
	if cfg.HTTP.AuthToken == "" {
		log.Warn("http.auth_token 未配置，/api/* 无鉴权（仅限本机 loopback 开发）")
	}

	// SQLite 权威源：打开（含迁移+备份）→ 全量加载规则到内存引擎
	st, err := store.Open(cfg.Store.Path, log)
	if err != nil {
		log.Error("打开数据库失败，拒绝启动", "path", cfg.Store.Path, "err", err)
		os.Exit(1)
	}
	defer st.Close()
	eng := rules.NewEngine()
	persisted, err := st.ListRules()
	if err != nil {
		log.Error("加载规则失败，拒绝启动", "err", err)
		os.Exit(1)
	}
	eng.Hydrate(persisted)
	log.Info("规则已从数据库加载", "count", len(persisted))
	if ids, err := st.ListBlockedIDs(); err != nil {
		log.Error("枚举 BLOCKED trigger_events 失败", "err", err)
	} else if len(ids) > 0 {
		log.Warn("启动时仍有 BLOCKED 到价事件，需人工 requeue 或修复 ntfy 后自动收回 config 类",
			"n", len(ids), "ids", ids)
	}

	tcfg := trigger.DefaultConfig()
	if cfg.Quote.MaxBasicSubs > 0 {
		tcfg.MaxBasicSubs = cfg.Quote.MaxBasicSubs
	}
	if cfg.Quote.StaleAfter > 0 {
		tcfg.StaleAfter = cfg.Quote.StaleAfter
	}
	if cfg.Quote.MaxFutureSkew > 0 {
		tcfg.MaxFutureSkew = cfg.Quote.MaxFutureSkew
	}
	if cfg.Quote.QueueSlots > 0 {
		tcfg.QueueSlots = cfg.Quote.QueueSlots
	}
	tcfg.Evaluate = cfg.Trigger.Evaluate
	if cfg.Trigger.Lease > 0 {
		tcfg.Lease = cfg.Trigger.Lease
	}
	loop, err := trigger.NewLoop(log, st, eng, notifier, tcfg)
	if err != nil {
		log.Error("初始化 trigger loop 失败", "err", err)
		os.Exit(1)
	}
	loopCtx, loopCancel := context.WithCancel(context.Background())
	defer loopCancel()
	loop.Start(loopCtx)

	pf := portfolio.NewService(log, st, cfg.Trd.AccountID)
	an := analysis.NewService(log, st, files)
	if cfg.Analysis.BaselineSchemaVersion != 0 {
		if err := an.SetDefaultBaselineSchemaVersion(cfg.Analysis.BaselineSchemaVersion); err != nil {
			log.Error("非法 analysis.baseline_schema_version，拒绝启动", "err", err)
			os.Exit(1)
		}
	}
	an.SetNotifier(notifier)
	if err := st.EnsureDefaultWatchlistSeed(context.Background()); err != nil {
		log.Warn("初始化 M5 默认自选池失败", "err", err)
	}
	srv := server.New(log, eng, pf, an, st, cfg.HTTP.AuthToken,
		server.ExecutorAuth{ID: cfg.Analysis.ExecutorID, Token: cfg.Analysis.ExecutorToken})
	srv.SetLoop(loop)
	srv.ConfigureResearch(cfg.Research.AccountID)
	srv.ConfigureMarket()
	srv.StartBackgroundRefresher(loopCtx)
	// 凭据轮换围栏（Codex 评审 R2）：在新执行器身份对外服务前，撤销不属于它的
	// 租约（attempt 保留，有剩余次数回 queued）。执行器未启用时撤销全部租约。
	if n, err := an.RevokeForeignLeases(context.Background(), srv.Executor()); err != nil {
		log.Warn("analysis: 启动撤销外来租约失败（将由清扫按期限处理）", "err", err)
	} else if n > 0 {
		log.Warn("analysis: 启动时撤销了外来执行器租约", "n", n)
	}
	// 分析维护（期限清扫 + 文件 inbox 导入）在独立 goroutine，不进 3005/CAS 热路径。
	// 文件 inbox 只在执行器接口启用时导入：文件模式与 REST 共用同一执行器身份。
	go an.RunMaintenance(loopCtx, cfg.Analysis.MaintenanceEvery, srv.Executor())
	log.Info("analysis 3A service ready", "dir", files.Root(), "executor_enabled", srv.ExecutorEnabled())

	// OpenD 连接守护循环：断线自动重连
	go maintainOpenD(cfg.OpenD, srv, pf, loop, log)

	httpSrv := &http.Server{
		Handler:      srv.Handler(),
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 30 * time.Second,
		IdleTimeout:  120 * time.Second,
	}

	// 先显式建监听器：绑定失败在启动期即暴露，也便于 ServeGraceful 复用
	ln, err := net.Listen("tcp", cfg.HTTP.Listen)
	if err != nil {
		log.Error("监听失败", "addr", cfg.HTTP.Listen, "err", err)
		os.Exit(1)
	}

	// 优雅退出：SIGINT/SIGTERM 后给在途请求 5 秒收尾，
	// 并等待 Shutdown 真正完成后才退出（见 server.ServeGraceful 注释）
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGINT, syscall.SIGTERM)

	log.Info("http server listening", "addr", cfg.HTTP.Listen)
	switch err := server.ServeGraceful(httpSrv, ln, stop, 5*time.Second, log); {
	case err == nil:
		log.Info("graceful shutdown 完成：全部在途请求已收尾")
	case errors.Is(err, server.ErrShutdownTimeout):
		log.Warn("按期限退出，但部分在途请求可能被中断", "err", err)
	default:
		log.Error("http server exited", "err", err)
		os.Exit(1)
	}
}

// maintainOpenD 持续维持与 OpenD 网关的连接，并把 adapter 注入
// server（状态查询）、portfolio（券商数据面）与 trigger（3005/1003）。
func maintainOpenD(cfg config.OpenD, srv *server.Server, pf *portfolio.Service, loop *trigger.Loop, log *slog.Logger) {
	for {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		cli, err := opend.Dial(ctx, cfg.Addr, log)
		cancel()
		if err != nil {
			log.Warn("OpenD 连接失败，稍后重试",
				"addr", cfg.Addr, "retry_in", cfg.ReconnectInterval, "err", err)
			time.Sleep(cfg.ReconnectInterval)
			continue
		}
		srv.SetOpenD(cli)
		pf.SetBroker(cli)
		loop.Attach(cli)

		<-cli.Done() // 阻塞直到连接断开
		loop.Detach()
		srv.SetOpenD(nil)
		pf.SetBroker(nil)
		log.Warn("OpenD 连接断开，准备重连", "retry_in", cfg.ReconnectInterval)
		time.Sleep(cfg.ReconnectInterval)
	}
}
