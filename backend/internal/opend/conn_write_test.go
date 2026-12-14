package opend

import (
	"context"
	"github.com/futuopen/ftapi4go/pb/trdcommon"
	"google.golang.org/protobuf/proto"
	"net"
	"sync"
	"testing"
	"time"
)

func TestConcurrentRequestFrames(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &conn{tcp: a, done: make(chan struct{}), pending: make(map[uint32]chan frame), handlers: make(map[uint32]func([]byte))}
	go c.readLoop()
	defer c.close()
	const count = 20
	errCh := make(chan error, count+1)
	go func() {
		for i := 0; i < count; i++ {
			f, err := readFrame(b)
			if err != nil {
				errCh <- err
				return
			}
			_, err = b.Write(encodeFrame(f))
			if err != nil {
				errCh <- err
				return
			}
		}
		errCh <- nil
	}()
	var wg sync.WaitGroup
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			payload := []byte{byte(i)}
			out, err := c.request(ctx, 3202, payload)
			if err == nil && (len(out) != 1 || out[0] != byte(i)) {
				err = net.ErrClosed
			}
			errCh <- err
		}(i)
	}
	wg.Wait()
	for i := 0; i < count+1; i++ {
		if err := <-errCh; err != nil {
			t.Fatal(err)
		}
	}
}

func TestWriteContextBoundAndSharedDeadline(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &conn{tcp: a, done: make(chan struct{})}
	defer c.close()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	start := time.Now()
	if err := c.writeContext(ctx, []byte("blocked")); err == nil {
		t.Fatal("blocked write accepted")
	}
	if time.Since(start) > time.Second {
		t.Fatal("deadline ignored")
	}
	select {
	case <-c.done:
	default:
		t.Fatal("failed frame must invalidate connection")
	}
	a2, b2 := net.Pipe()
	defer b2.Close()
	c2 := &conn{tcp: a2, done: make(chan struct{})}
	defer c2.close()
	read := make(chan error, 1)
	go func() {
		buf := make([]byte, 2)
		_, err := b2.Read(buf)
		read <- err
		_, err = b2.Read(buf)
		read <- err
	}()
	ctx2, cancel2 := context.WithCancel(context.Background())
	if err := c2.writeContext(ctx2, []byte("ok")); err != nil {
		t.Fatal(err)
	}
	cancel2()
	if err := <-read; err != nil {
		t.Fatal(err)
	}
	if err := c2.writeContext(context.Background(), []byte("ok")); err != nil {
		t.Fatal("deadline leaked", err)
	}
	if err := <-read; err != nil {
		t.Fatal(err)
	}
}
func TestWriteGateCancellation(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &conn{tcp: a, done: make(chan struct{})}
	defer c.close()
	c.writeOnce.Do(func() { c.writeGate = make(chan struct{}, 1) })
	c.writeGate <- struct{}{}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Millisecond)
	defer cancel()
	if err := c.writeContext(ctx, []byte("never")); err == nil {
		t.Fatal("gate ignored context")
	}
	<-c.writeGate
}
func TestAccountStatusPresence(t *testing.T) {
	a := &trdcommon.TrdAcc{}
	if accountFromPB(a).AccStatusPresent {
		t.Fatal("missing active status trusted")
	}
	a.AccStatus = proto.Int32(0)
	if !accountFromPB(a).AccStatusPresent {
		t.Fatal("explicit active lost")
	}
}
