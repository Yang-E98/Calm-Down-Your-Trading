package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"time"
)

// ServeGraceful 在 ln 上运行 httpSrv，收到 stop 信号后优雅关停。
//
// 修复自 Codex 里程碑 1 复审：http.Server.Shutdown 一关闭监听器，
// Serve 就立刻返回 ErrServerClosed——若不等待 Shutdown 本身返回，
// 进程会在在途请求收尾前退出（Go 官方文档明确要求等待）。
// 因此这里在 Serve 返回 ErrServerClosed 后阻塞等待关停 goroutine 完成，
// 保证承诺的收尾窗口真实生效。
//
// ErrShutdownTimeout 表示关停等待超时：进程按期退出，但部分在途请求可能被中断。
// 调用方据此区分「全部收尾完成」（返回 nil）与「超时强退」两种结局。
var ErrShutdownTimeout = errors.New("graceful shutdown 超时：部分在途请求可能未完成即被中断")

// 返回 nil 表示全部在途请求收尾完成后正常关停；
// ErrShutdownTimeout 表示超时强退；其他错误表示 Serve 异常退出（此时不等待 stop）。
func ServeGraceful(httpSrv *http.Server, ln net.Listener, stop <-chan os.Signal, shutdownTimeout time.Duration, log *slog.Logger) error {
	shutdownDone := make(chan struct{})
	var shutdownErr error
	go func() {
		defer close(shutdownDone)
		sig, ok := <-stop
		if !ok {
			return
		}
		log.Info("收到退出信号，开始 graceful shutdown", "signal", sig.String())
		ctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		defer cancel()
		shutdownErr = httpSrv.Shutdown(ctx)
	}()

	err := httpSrv.Serve(ln)
	if errors.Is(err, http.ErrServerClosed) {
		// Shutdown 已被触发：等它把在途请求收尾完（或超时）再返回
		<-shutdownDone
		if shutdownErr != nil {
			return fmt.Errorf("%w（%v）", ErrShutdownTimeout, shutdownErr)
		}
		return nil
	}
	return err
}
