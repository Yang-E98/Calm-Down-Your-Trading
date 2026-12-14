package server

import (
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

// 慢请求收尾顺序测试（Codex 里程碑 1 复审要求）：
// 在途请求必须在 ServeGraceful 返回之前完整收到响应。
func TestServeGracefulWaitsForInflightRequest(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}

	const body = "slow-but-complete"
	handlerDone := atomic.Bool{}
	handlerStarted := make(chan struct{}) // 确定性同步，替代 sleep 推断（codex 复审跟进项）
	mux := http.NewServeMux()
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		close(handlerStarted)
		time.Sleep(300 * time.Millisecond) // 模拟慢请求
		_, _ = io.WriteString(w, body)
		handlerDone.Store(true)
	})
	httpSrv := &http.Server{Handler: mux}
	stop := make(chan os.Signal, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	serveReturned := make(chan error, 1)
	go func() { serveReturned <- ServeGraceful(httpSrv, ln, stop, 5*time.Second, log) }()

	// 发起在途请求
	respCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		resp, err := http.Get("http://" + ln.Addr().String() + "/slow")
		if err != nil {
			errCh <- err
			return
		}
		defer resp.Body.Close()
		b, err := io.ReadAll(resp.Body)
		if err != nil {
			errCh <- err
			return
		}
		respCh <- string(b)
	}()

	select {
	case <-handlerStarted: // 确定性等待请求进入 handler
	case <-time.After(2 * time.Second):
		t.Fatal("请求未进入 handler")
	}
	stop <- syscall.SIGTERM // 请求在途时触发关停

	select {
	case err := <-serveReturned:
		if err != nil {
			t.Fatalf("ServeGraceful 应正常返回 nil，got %v", err)
		}
		// ServeGraceful 返回时，在途请求必须已完成
		if !handlerDone.Load() {
			t.Fatal("ServeGraceful 在 handler 完成前就返回了——在途请求被丢弃")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeGraceful 未在期限内返回")
	}

	select {
	case got := <-respCh:
		if got != body {
			t.Fatalf("在途请求响应不完整: %q", got)
		}
	case err := <-errCh:
		t.Fatalf("在途请求失败: %v", err)
	case <-time.After(time.Second):
		t.Fatal("在途请求未收到响应")
	}
}

// 超时路径（codex 复审跟进项）：handler 超过关停期限时，
// ServeGraceful 必须返回 ErrShutdownTimeout 以区分"全部收尾"与"超时强退"。
func TestServeGracefulShutdownTimeout(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	handlerStarted := make(chan struct{})
	release := make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/stuck", func(w http.ResponseWriter, _ *http.Request) {
		close(handlerStarted)
		<-release // 卡住直到测试放行，必然超过关停期限
	})
	httpSrv := &http.Server{Handler: mux}
	t.Cleanup(func() { close(release); _ = httpSrv.Close() })
	stop := make(chan os.Signal, 1)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	serveReturned := make(chan error, 1)
	go func() { serveReturned <- ServeGraceful(httpSrv, ln, stop, 100*time.Millisecond, log) }()
	go func() { _, _ = http.Get("http://" + ln.Addr().String() + "/stuck") }()

	select {
	case <-handlerStarted:
	case <-time.After(2 * time.Second):
		t.Fatal("请求未进入 handler")
	}
	stop <- syscall.SIGTERM

	select {
	case err := <-serveReturned:
		if !errors.Is(err, ErrShutdownTimeout) {
			t.Fatalf("超时路径应返回 ErrShutdownTimeout，got %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ServeGraceful 未在超时后返回")
	}
}

// Serve 因监听器关闭以外的原因退出时，不应等待 stop 信号。
func TestServeGracefulReturnsServeError(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = ln.Close() // 直接关掉，Serve 会立即报错
	httpSrv := &http.Server{Handler: http.NewServeMux()}
	stop := make(chan os.Signal) // 永不发信号
	log := slog.New(slog.NewTextHandler(io.Discard, nil))

	done := make(chan error, 1)
	go func() { done <- ServeGraceful(httpSrv, ln, stop, time.Second, log) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Serve 异常退出应返回错误")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ServeGraceful 不应阻塞等待 stop")
	}
}
