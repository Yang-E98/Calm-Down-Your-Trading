package opend

import (
	"context"
	"fmt"
	"net"
	"sync"
	"sync/atomic"
	"time"
)

// conn 管理与 OpenD 的单条 TCP 连接：
//   - 请求/响应按 SerialNo 配对；
//   - 服务端主动推送按 ProtoID 分发给注册的 pushHandler；
//   - 读循环出错即整条连接失效，由上层 Client 负责重连。
type conn struct {
	tcp    net.Conn
	serial atomic.Uint32

	mu        sync.Mutex
	pending   map[uint32]chan frame // key: SerialNo
	handlers  map[uint32]func([]byte)
	closed    bool
	closeErr  error
	done      chan struct{}
	writeOnce sync.Once
	writeGate chan struct{}
}

func dialConn(addr string, timeout time.Duration) (*conn, error) {
	tcp, err := net.DialTimeout("tcp", addr, timeout)
	if err != nil {
		return nil, fmt.Errorf("opend: dial %s: %w", addr, err)
	}
	c := &conn{
		tcp:      tcp,
		pending:  make(map[uint32]chan frame),
		handlers: make(map[uint32]func([]byte)),
		done:     make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

// onPush 注册某个协议号的推送处理函数（如 3005 报价推送、2208 订单状态推送）。
func (c *conn) onPush(protoID uint32, fn func(body []byte)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.handlers[protoID] = fn
}

// request 发送请求并等待对应 SerialNo 的响应帧。
func (c *conn) request(ctx context.Context, protoID uint32, body []byte) ([]byte, error) {
	serial := c.serial.Add(1)
	ch := make(chan frame, 1)

	c.mu.Lock()
	if c.closed {
		err := c.closeErr
		c.mu.Unlock()
		return nil, fmt.Errorf("opend: connection closed: %w", err)
	}
	c.pending[serial] = ch
	c.mu.Unlock()

	defer func() {
		c.mu.Lock()
		delete(c.pending, serial)
		c.mu.Unlock()
	}()

	raw := encodeFrame(frame{ProtoID: protoID, SerialNo: serial, Body: body})
	if err := c.writeContext(ctx, raw); err != nil {
		return nil, fmt.Errorf("opend: write proto %d: %w", protoID, err)
	}

	select {
	case f := <-ch:
		return f.Body, nil
	case <-c.done:
		return nil, fmt.Errorf("opend: connection lost while waiting proto %d", protoID)
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Serializing writes isolates each request's deadline from concurrent users of
// the shared socket. A failed/partial write invalidates the framed stream.
func (c *conn) writeContext(ctx context.Context, raw []byte) error {
	c.writeOnce.Do(func() { c.writeGate = make(chan struct{}, 1) })
	select {
	case c.writeGate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return net.ErrClosed
	}
	defer func() { <-c.writeGate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	deadline, _ := ctx.Deadline()
	if err := c.tcp.SetWriteDeadline(deadline); err != nil {
		c.shutdown(err)
		return err
	}
	stopped := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { _ = c.tcp.SetWriteDeadline(time.Now()); close(stopped) })
	n, err := c.tcp.Write(raw)
	if !stop() {
		<-stopped
	}
	if err == nil && n != len(raw) {
		err = fmt.Errorf("short OpenD frame write")
	}
	if err != nil {
		c.shutdown(err)
		return err
	}
	if err = c.tcp.SetWriteDeadline(time.Time{}); err != nil {
		c.shutdown(err)
		return err
	}
	return ctx.Err()
}

func (c *conn) readLoop() {
	for {
		f, err := readFrame(c.tcp)
		if err != nil {
			c.shutdown(err)
			return
		}
		c.mu.Lock()
		if ch, ok := c.pending[f.SerialNo]; ok {
			delete(c.pending, f.SerialNo)
			c.mu.Unlock()
			ch <- f
			continue
		}
		handler := c.handlers[f.ProtoID]
		c.mu.Unlock()
		if handler != nil {
			// Brief v3：禁止每帧 go handler。回调必须非阻塞（1003 就地更新权限，
			// 3005 只入队）；在此同步调用以保持 1003 先于同连接后续 3005 的帧序。
			handler(f.Body)
		}
	}
}

func (c *conn) shutdown(err error) {
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	c.closeErr = err
	c.mu.Unlock()
	close(c.done)
	_ = c.tcp.Close()
}

func (c *conn) close() {
	c.shutdown(fmt.Errorf("closed by caller"))
}
