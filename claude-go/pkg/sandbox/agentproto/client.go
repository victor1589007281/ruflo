package agentproto

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"
)

// Dial 连接 host:port 地址并用 token 完成 hello 握手后返回并发安全的 Client。
// 只做一次 TCP 连接尝试与一次握手（绝不内部循环重试），尊重 ctx 截止时间与取消；
// 若 ctx 无截止时间，握手总超时上限为 10s。握手被服务端拒绝时返回 *Error（保留 Code）。
func Dial(ctx context.Context, addr, token string) (Client, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	d := net.Dialer{Timeout: handshakeTimeout}
	conn, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (Client, error) {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, err
	}
	deadline := time.Now().Add(handshakeTimeout)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)

	fw := &frameWriter{w: conn}
	hello := &Frame{Type: TypeHello, Version: ProtocolVersion, Role: "client", Token: token}
	if err := fw.write(hello, defaultMaxFrameBytes); err != nil {
		return fail(err)
	}
	br := bufio.NewReaderSize(conn, 64*1024)
	f, err := readFrame(br, defaultMaxFrameBytes)
	if err != nil {
		return fail(err)
	}
	if f.Type == TypeError {
		return fail(&Error{Code: f.Code, Message: redactSecret(f.Message, token)})
	}
	if f.Type != TypeHelloAck || (f.Version != 0 && f.Version != ProtocolVersion) {
		return fail(&Error{Code: ErrCodeBadVersion, Message: "unexpected handshake response"})
	}
	// 清除握手临时 deadline，长连生命周期内不再设全局 ReadDeadline。
	_ = conn.SetDeadline(time.Time{})

	c := &client{
		conn:          conn,
		br:            br,
		fw:            frameWriter{w: conn},
		maxFrameBytes: defaultMaxFrameBytes,
		streams:       make(map[string]*clientStream),
		pings:         make(map[string]chan struct{}),
		ctrlCh:        make(chan Frame, 16),
		done:          make(chan struct{}),
	}
	go c.readLoop()
	return c, nil
}

var _ Client = (*client)(nil)

type client struct {
	conn          net.Conn
	br            *bufio.Reader
	fw            frameWriter
	maxFrameBytes int

	mu         sync.Mutex
	closed     bool
	streams    map[string]*clientStream
	pings      map[string]chan struct{}
	leaseSet   bool
	container  string
	leaseID    string
	leaseEpoch uint64

	ctrlMu sync.Mutex // 串行化 SetLease RPC
	ctrlCh chan Frame

	done      chan struct{}
	closeOnce sync.Once
}

type clientStream struct {
	id  string
	ctx context.Context
	out chan ExecEvent // 仅 pumpStream 写入并关闭

	mu       sync.Mutex
	queue    []ExecEvent
	finished bool          // 终止事件已入队（或流已终止），不再接受新事件
	wake     chan struct{} // cap 1 信号量
}

func (s *clientStream) enqueue(ev ExecEvent) {
	s.mu.Lock()
	if s.finished {
		s.mu.Unlock()
		return
	}
	if ev.Type == ExecEventExit || ev.Type == ExecEventError {
		s.finished = true
	}
	s.queue = append(s.queue, ev)
	s.mu.Unlock()
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *clientStream) markStopped() {
	s.mu.Lock()
	s.finished = true
	s.queue = nil
	s.mu.Unlock()
}

func (s *clientStream) next() (ev ExecEvent, hasItem bool, stopped bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) > 0 {
		ev := s.queue[0]
		s.queue[0] = ExecEvent{}
		s.queue = s.queue[1:]
		return ev, true, false
	}
	if s.finished {
		return ExecEvent{}, false, true
	}
	return ExecEvent{}, false, false
}

func (c *client) readLoop() {
	for {
		f, err := readFrame(c.br, c.maxFrameBytes)
		if err != nil {
			c.shutdown()
			return
		}
		switch f.Type {
		case TypeStdout, TypeStderr:
			c.mu.Lock()
			s := c.streams[f.RequestID]
			c.mu.Unlock()
			if s != nil {
				typ := ExecEventStdout
				if f.Type == TypeStderr {
					typ = ExecEventStderr
				}
				s.enqueue(ExecEvent{Type: typ, Data: f.Data})
			}
		case TypeExit:
			c.mu.Lock()
			s := c.streams[f.RequestID]
			c.mu.Unlock()
			if s != nil {
				ev := ExecEvent{Type: ExecEventExit, ExitCode: -1}
				if f.Exit != nil {
					ev.ExitCode = f.Exit.ExitCode
					ev.FailureKind = f.Exit.FailureKind
					ev.DurationMs = f.Exit.DurationMs
				}
				s.enqueue(ev)
			}
		case TypeError:
			if f.RequestID != "" {
				// 带 RequestID 的 TypeError 一律属于该 exec 流，不进控制队列。
				c.mu.Lock()
				s := c.streams[f.RequestID]
				c.mu.Unlock()
				if s != nil {
					s.enqueue(ExecEvent{Type: ExecEventError, Code: f.Code, Message: f.Message})
				}
			} else {
				select {
				case c.ctrlCh <- *f:
				default:
				}
			}
		case TypeAck:
			select {
			case c.ctrlCh <- *f:
			default:
			}
		case TypePong:
			c.mu.Lock()
			ch := c.pings[f.PingID]
			delete(c.pings, f.PingID)
			c.mu.Unlock()
			if ch != nil {
				close(ch)
			}
		case TypePing:
			_ = c.fw.write(&Frame{Type: TypePong, PingID: f.PingID}, c.maxFrameBytes)
		default:
			// TypeCancel 等服务端辅助通知无需提前关流：exec 以唯一终止帧 TypeExit/TypeError 收尾。
		}
	}
}

func (c *client) shutdown() {
	c.closeOnce.Do(func() {
		c.mu.Lock()
		c.closed = true
		// 关闭所有 ping 等待 channel，唤醒阻塞中的 Ping。
		for id, ch := range c.pings {
			close(ch)
			delete(c.pings, id)
		}
		c.mu.Unlock()
		close(c.done)
		_ = c.conn.Close()
	})
}

func (c *client) checkClosed() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return net.ErrClosed
	}
	return nil
}

func (c *client) pumpStream(s *clientStream) {
	defer close(s.out)
	defer c.removeStream(s.id, s)
	for {
		ev, ok, stopped := s.next()
		if ok {
			select {
			case s.out <- ev:
			case <-s.ctx.Done():
				c.sendCancel(s.id)
				s.markStopped()
				return
			case <-c.done:
				return
			}
			if ev.Type == ExecEventExit || ev.Type == ExecEventError {
				return
			}
			continue
		}
		if stopped {
			return
		}
		select {
		case <-s.wake:
		case <-s.ctx.Done():
			c.sendCancel(s.id)
			s.markStopped()
			return
		case <-c.done:
			return
		}
	}
}

func (c *client) removeStream(id string, s *clientStream) {
	c.mu.Lock()
	if cur, ok := c.streams[id]; ok && cur == s {
		delete(c.streams, id)
	}
	c.mu.Unlock()
	s.markStopped()
}

func (c *client) sendCancel(requestID string) {
	// best-effort：即使写失败连接也会断开，服务端读循环退出同样会清理子进程。
	_ = c.fw.write(&Frame{Type: TypeCancel, RequestID: requestID}, c.maxFrameBytes)
}

// SetLease 同步发送租约绑定并等待服务端 TypeAck；租约过旧返回 *Error{Code:"lease_fenced"}。
func (c *client) SetLease(ctx context.Context, containerName, leaseID string, epoch uint64) error {
	if ctx == nil {
		ctx = context.Background()
	}
	c.ctrlMu.Lock()
	defer c.ctrlMu.Unlock()
	if err := c.checkClosed(); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	f := &Frame{Type: TypeSetLease, ContainerName: containerName, LeaseID: leaseID, Epoch: epoch}
	if err := c.fw.write(f, c.maxFrameBytes); err != nil {
		return err
	}
	for {
		select {
		case resp := <-c.ctrlCh:
			if resp.Type == TypeError {
				return &Error{Code: resp.Code, Message: resp.Message}
			}
			if resp.Type == TypeAck {
				if resp.LeaseID != leaseID || resp.Epoch != epoch {
					continue // 忽略已超时取消的上一次 SetLease 迟到 Ack
				}
				c.mu.Lock()
				if !c.closed {
					c.leaseSet = true
					c.container = containerName
					c.leaseID = leaseID
					c.leaseEpoch = epoch
				}
				c.mu.Unlock()
				return nil
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-c.done:
			return net.ErrClosed
		}
	}
}

// Ping 发送 PingID 并等待匹配的 Pong，返回往返耗时。
func (c *client) Ping(ctx context.Context) (time.Duration, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := c.checkClosed(); err != nil {
		return 0, err
	}
	id := newID()
	ch := make(chan struct{})
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return 0, net.ErrClosed
	}
	c.pings[id] = ch
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		delete(c.pings, id)
		c.mu.Unlock()
	}()

	start := time.Now()
	if err := c.fw.write(&Frame{Type: TypePing, PingID: id}, c.maxFrameBytes); err != nil {
		return 0, err
	}
	select {
	case <-ch:
		return time.Since(start), nil
	case <-ctx.Done():
		return 0, ctx.Err()
	case <-c.done:
		return 0, net.ErrClosed
	}
}

// Exec 启动远程子进程并返回事件流通道。通道内先按序收到 stdout/stderr 事件，
// 随后恰好一个终止事件（ExecEventExit 或 ExecEventError），之后通道被关闭。
func (c *client) Exec(ctx context.Context, req ExecRequest) (<-chan ExecEvent, error) {
	if len(req.Command) == 0 || req.Command[0] == "" {
		return nil, &Error{Code: ErrCodeEmptyCommand, Message: "empty command"}
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := c.checkClosed(); err != nil {
		return nil, err
	}
	if req.RequestID == "" {
		req.RequestID = newID()
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil, net.ErrClosed
	}
	if req.Epoch == 0 {
		req.Epoch = c.leaseEpoch
	}
	if req.LeaseID == "" {
		req.LeaseID = c.leaseID
	}
	if req.ContainerName == "" {
		req.ContainerName = c.container
	}
	if _, exists := c.streams[req.RequestID]; exists {
		c.mu.Unlock()
		return nil, &Error{Code: ErrCodeDuplicateRequest, Message: "request_id already active on this client"}
	}
	s := &clientStream{
		id:   req.RequestID,
		ctx:  ctx,
		out:  make(chan ExecEvent, execStreamBufSize),
		wake: make(chan struct{}, 1),
	}
	c.streams[req.RequestID] = s
	c.mu.Unlock()

	f := &Frame{
		Type:          TypeExecStart,
		RequestID:     req.RequestID,
		ContainerName: req.ContainerName,
		LeaseID:       req.LeaseID,
		Epoch:         req.Epoch,
		Exec:          &req,
	}
	if err := c.fw.write(f, c.maxFrameBytes); err != nil {
		c.removeStream(req.RequestID, s)
		if errors.Is(err, net.ErrClosed) {
			return nil, err
		}
		return nil, fmt.Errorf("agentproto: write exec_start: %w", err)
	}
	go c.pumpStream(s)
	return s.out, nil
}

// Close 幂等关闭连接并关闭所有在飞流通道。
func (c *client) Close() error {
	c.shutdown()
	return nil
}
