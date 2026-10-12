package main

import (
	"context"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// wsConn：把一条 WebSocket 当成 net.Conn 用（主机和节点之间的数据连接，见 node.go），一次 Write 是一条二进制消息。
//
// 库里自带的 websocket.NetConn 不行：它一过读超时就把整条连接关了，而 net/http 的服务端正是靠「把读超时设成过去」
// 来打断自己后台那次读的 —— 每个请求做完、每次 Hijack（升级成 WebSocket）都会来一下。所以这里读超时只让 Read 返回，
// 连接照旧：单独一个 goroutine 一直从 WebSocket 上收，Read 从它手里接，等不到就超时。
type wsConn struct {
	c      *websocket.Conn
	ctx    context.Context
	cancel context.CancelFunc
	msgs   chan []byte // 收到的消息，一条一条交给 Read

	rmu  sync.Mutex
	rest []byte // 上一条消息还没读完的

	mu      sync.Mutex
	readBy  time.Time
	writeBy time.Time
	wake    chan struct{} // 读超时改了：叫醒正等着的 Read 重新算
	err     error         // 收的那头是怎么停的
}

// newWSConn：ctx 取消连接就断
func newWSConn(ctx context.Context, c *websocket.Conn) *wsConn {
	c.SetReadLimit(-1) // 一次 Write 多大消息就多大（整份会话记录是一条）
	w := &wsConn{c: c, msgs: make(chan []byte), wake: make(chan struct{})}
	w.ctx, w.cancel = context.WithCancel(ctx)
	go w.pump()
	return w
}

func (w *wsConn) pump() {
	defer close(w.msgs)
	for {
		typ, data, err := w.c.Read(w.ctx)
		if err != nil {
			w.mu.Lock()
			w.err = err
			w.mu.Unlock()
			return
		}
		if typ != websocket.MessageBinary || len(data) == 0 {
			continue
		}
		select {
		case w.msgs <- data:
		case <-w.ctx.Done():
			return
		}
	}
}

func (w *wsConn) Read(p []byte) (int, error) {
	w.rmu.Lock()
	defer w.rmu.Unlock()
	for len(w.rest) == 0 {
		w.mu.Lock()
		by, wake := w.readBy, w.wake
		w.mu.Unlock()
		var timer *time.Timer
		var timeout <-chan time.Time
		if !by.IsZero() {
			left := time.Until(by)
			if left <= 0 {
				return 0, os.ErrDeadlineExceeded
			}
			timer = time.NewTimer(left)
			timeout = timer.C
		}
		select {
		case m, ok := <-w.msgs:
			if !ok {
				return 0, w.readErr()
			}
			w.rest = m
		case <-timeout:
			return 0, os.ErrDeadlineExceeded
		case <-wake:
		}
		if timer != nil {
			timer.Stop()
		}
	}
	n := copy(p, w.rest)
	w.rest = w.rest[n:]
	return n, nil
}

// readErr：对面正常关的、自己这头关的都算读到头
func (w *wsConn) readErr() error {
	w.mu.Lock()
	err := w.err
	w.mu.Unlock()
	if err == nil || w.ctx.Err() != nil || errors.Is(err, io.EOF) {
		return io.EOF
	}
	if s := websocket.CloseStatus(err); s == websocket.StatusNormalClosure || s == websocket.StatusGoingAway {
		return io.EOF
	}
	return err
}

func (w *wsConn) Write(p []byte) (int, error) {
	w.mu.Lock()
	by := w.writeBy
	w.mu.Unlock()
	ctx := w.ctx
	if !by.IsZero() { // 写超时到了库会把连接关掉：写不出去的连接本来也没法再用
		var cancel context.CancelFunc
		ctx, cancel = context.WithDeadline(ctx, by)
		defer cancel()
	}
	if err := w.c.Write(ctx, websocket.MessageBinary, p); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *wsConn) Close() error {
	w.cancel()
	return w.c.CloseNow()
}

func (w *wsConn) SetReadDeadline(t time.Time) error {
	w.mu.Lock()
	w.readBy = t
	close(w.wake)
	w.wake = make(chan struct{})
	w.mu.Unlock()
	return nil
}

func (w *wsConn) SetWriteDeadline(t time.Time) error {
	w.mu.Lock()
	w.writeBy = t
	w.mu.Unlock()
	return nil
}

func (w *wsConn) SetDeadline(t time.Time) error {
	_ = w.SetWriteDeadline(t)
	return w.SetReadDeadline(t)
}

func (w *wsConn) LocalAddr() net.Addr  { return linkAddr{} }
func (w *wsConn) RemoteAddr() net.Addr { return linkAddr{} }

type linkAddr struct{}

func (linkAddr) Network() string { return "rcweb-link" }
func (linkAddr) String() string  { return "rcweb-link" }
