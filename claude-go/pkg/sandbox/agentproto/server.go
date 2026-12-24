package agentproto

import (
	"bufio"
	"container/list"
	"context"
	"crypto/subtle"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// ServerConfig supervisor 服务端配置。
type ServerConfig struct {
	Token         string // 空则不校验 token（仅测试/内网受信场景用）
	Role          string // hello_ack 返回的 Role，默认 "exec-agent"
	ReadyFile     string // 非空：listener 开始监听后立即原子写入 "ready" 创建该文件（供壳容器就绪探测）
	MaxFrameBytes int    // 可选，默认 8MiB，防止超大单行撑爆内存
}

// Serve 在给定 listener 上运行 supervisor 协议服务，每个连接独立 goroutine 处理。
//
// 返回值约定：
//   - ctx 取消导致退出（内部主动关闭 ln 与全部活动连接、kill 并等待在飞子进程组回收后）：返回 nil；
//   - ln 被外部关闭（Accept 返回 net.ErrClosed）：完成清理后返回 nil；
//   - ReadyFile 写入失败或其它非预期 Accept 错误：完成清理后返回该 error。
//
// ReadyFile 采用同目录临时文件 + chmod 0644 + rename 原子落盘，内容恰为 "ready"。
// 同一进程内维护容量 4096 的 RequestID 去重 LRU；连接断开时自动取消并 SIGKILL 该连接启动的所有子进程组。
func Serve(ctx context.Context, ln net.Listener, cfg ServerConfig) error {
	if ctx == nil {
		ctx = context.Background()
	}
	if cfg.Role == "" {
		cfg.Role = "exec-agent"
	}
	maxFrame := cfg.MaxFrameBytes
	if maxFrame <= 0 {
		maxFrame = defaultMaxFrameBytes
	}
	st := &serverState{
		cfg:           cfg,
		maxFrameBytes: maxFrame,
		dedup:         newLRUSet(lruCapacity),
		conns:         make(map[*serverConn]struct{}),
	}
	if cfg.ReadyFile != "" {
		if err := WriteReadyFile(cfg.ReadyFile); err != nil {
			_ = ln.Close()
			return err
		}
	}

	serveDone := make(chan struct{})
	defer close(serveDone)
	go func() {
		select {
		case <-ctx.Done():
			_ = ln.Close()
			st.closeAllConns()
		case <-serveDone:
		}
	}()

	var wg sync.WaitGroup
	for {
		conn, err := ln.Accept()
		if err != nil {
			st.closeAllConns()
			wg.Wait()
			if ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return nil
			}
			return err
		}
		sc := newServerConn(st, conn)
		st.mu.Lock()
		if st.closed {
			st.mu.Unlock()
			_ = conn.Close()
			continue
		}
		st.conns[sc] = struct{}{}
		st.mu.Unlock()

		wg.Add(1)
		go func(sc *serverConn) {
			defer wg.Done()
			sc.serve()
			st.mu.Lock()
			delete(st.conns, sc)
			st.mu.Unlock()
		}(sc)
	}
}

// WriteReadyFile 原子写入内容为 "ready"（权限 0644）的就绪标记文件。
// 同目录临时文件 + rename 保证其它进程不会读到半写内容；Serve 在入口也会调用它。
func WriteReadyFile(path string) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".sbx-ready-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	_, werr := tmp.Write([]byte("ready"))
	cerr := tmp.Chmod(0o644)
	cclose := tmp.Close()
	if werr != nil || cerr != nil || cclose != nil {
		_ = os.Remove(tmpName)
		if werr != nil {
			return werr
		}
		if cerr != nil {
			return cerr
		}
		return cclose
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return err
	}
	return nil
}

type serverState struct {
	cfg           ServerConfig
	maxFrameBytes int
	dedup         *lruSet

	mu     sync.Mutex
	conns  map[*serverConn]struct{}
	closed bool
}

func (st *serverState) closeAllConns() {
	st.mu.Lock()
	st.closed = true
	list := make([]*serverConn, 0, len(st.conns))
	for sc := range st.conns {
		list = append(list, sc)
	}
	st.mu.Unlock()
	for _, sc := range list {
		sc.closeConn()
	}
}

type serverConn struct {
	st   *serverState
	conn net.Conn
	br   *bufio.Reader
	fw   frameWriter

	leaseMu       sync.Mutex
	leaseBound    bool
	containerName string
	leaseID       string
	epoch         uint64
	leaseVer      uint64

	execMu  sync.Mutex
	running map[string]*runningExec
	execWG  sync.WaitGroup

	connCtx    context.Context
	connCancel context.CancelFunc
	closeOnce  sync.Once
}

func newServerConn(st *serverState, conn net.Conn) *serverConn {
	ctx, cancel := context.WithCancel(context.Background())
	return &serverConn{
		st:         st,
		conn:       conn,
		br:         bufio.NewReaderSize(conn, 64*1024),
		fw:         frameWriter{w: conn},
		running:    make(map[string]*runningExec),
		connCtx:    ctx,
		connCancel: cancel,
	}
}

func (sc *serverConn) writeFrame(f *Frame) error {
	return sc.fw.write(f, sc.st.maxFrameBytes)
}

func (sc *serverConn) closeConn() {
	sc.closeOnce.Do(func() {
		sc.connCancel()
		_ = sc.conn.Close()
		// 主动 kill 在飞子进程组，保证子进程立即退出（不依赖对端读响应）。
		sc.execMu.Lock()
		list := make([]*runningExec, 0, len(sc.running))
		for _, re := range sc.running {
			list = append(list, re)
		}
		sc.execMu.Unlock()
		for _, re := range list {
			re.trigger(reasonCancel)
		}
	})
}

func (sc *serverConn) serve() {
	defer sc.waitExecs()
	defer sc.closeConn()

	// 握手阶段设一次性超时；握手完成后清除，绝不设全局 ReadDeadline 打断在飞流。
	_ = sc.conn.SetReadDeadline(time.Now().Add(15 * time.Second))
	f, err := readFrame(sc.br, sc.st.maxFrameBytes)
	if err != nil {
		return
	}
	if f.Type != TypeHello {
		_ = sc.writeFrame(&Frame{Type: TypeError, Code: ErrCodeBadRequest, Message: "expected hello"})
		return
	}
	if f.Version != ProtocolVersion {
		_ = sc.writeFrame(&Frame{Type: TypeError, Code: ErrCodeBadVersion, Message: "unsupported protocol version"})
		return
	}
	if sc.st.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(f.Token), []byte(sc.st.cfg.Token)) != 1 {
		_ = sc.writeFrame(&Frame{Type: TypeError, Code: ErrCodeUnauthorized, Message: "unauthorized"})
		return
	}
	if err := sc.writeFrame(&Frame{Type: TypeHelloAck, Version: ProtocolVersion, Role: sc.st.cfg.Role}); err != nil {
		return
	}
	_ = sc.conn.SetDeadline(time.Time{})

	for {
		f, err := readFrame(sc.br, sc.st.maxFrameBytes)
		if err != nil {
			return
		}
		switch f.Type {
		case TypePing:
			if err := sc.writeFrame(&Frame{Type: TypePong, PingID: f.PingID}); err != nil {
				return
			}
		case TypeSetLease:
			sc.handleSetLease(f)
		case TypeExecStart:
			// 同步完成校验/去重/登记，再异步跑子进程，确保紧随其后的 Cancel/重复帧可立即命中状态。
			sc.startExec(f)
		case TypeCancel:
			sc.cancelExec(f.RequestID)
		default:
			// 兼容未来扩展帧（含 stdin 预留、对端 pong 等），忽略未知类型不崩连接。
		}
	}
}

func (sc *serverConn) waitExecs() {
	done := make(chan struct{})
	go func() {
		sc.execWG.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
	}
}

func (sc *serverConn) handleSetLease(f *Frame) {
	sc.leaseMu.Lock()
	hasLease := sc.leaseBound || sc.epoch > 0 || sc.leaseID != ""
	if hasLease && (f.Epoch < sc.epoch || (f.Epoch == sc.epoch && f.LeaseID != sc.leaseID)) {
		sc.leaseMu.Unlock()
		_ = sc.writeFrame(&Frame{Type: TypeError, Code: ErrCodeLeaseFenced, Message: "stale lease epoch"})
		return
	}
	prevEpoch := sc.epoch
	prevBound := sc.leaseBound
	leaseSwitched := sc.leaseBound && f.LeaseID != sc.leaseID

	sc.containerName = f.ContainerName
	sc.leaseID = f.LeaseID
	sc.epoch = f.Epoch
	sc.leaseBound = true
	sc.leaseVer++
	sc.leaseMu.Unlock()

	// 切换 leaseID 或递增 epoch 时，清理旧 lease / 旧 epoch 的残留子进程，防跨租约污染。
	if leaseSwitched || (prevBound && f.Epoch > prevEpoch) {
		sc.killStaleLeaseExecs(f.LeaseID, f.Epoch)
	}
	_ = sc.writeFrame(&Frame{Type: TypeAck, ContainerName: f.ContainerName, LeaseID: f.LeaseID, Epoch: f.Epoch})
}

func (sc *serverConn) killStaleLeaseExecs(newLeaseID string, newEpoch uint64) {
	sc.execMu.Lock()
	list := make([]*runningExec, 0, len(sc.running))
	for _, re := range sc.running {
		if re.leaseID != newLeaseID || re.epoch < newEpoch {
			list = append(list, re)
		}
	}
	sc.execMu.Unlock()
	for _, re := range list {
		re.trigger(reasonCancel)
	}
}

func (sc *serverConn) cancelExec(requestID string) {
	if requestID == "" {
		return
	}
	sc.execMu.Lock()
	re := sc.running[requestID]
	sc.execMu.Unlock()
	if re != nil {
		re.trigger(reasonCancel)
	}
}

// lruSet 并发安全的容量有界 LRU 集合：addIfAbsent 返回 true 表示新插入，false 表示已存在。
type lruSet struct {
	mu    sync.Mutex
	cap   int
	ll    *list.List
	items map[string]*list.Element
}

func newLRUSet(capacity int) *lruSet {
	if capacity <= 0 {
		capacity = 4096
	}
	return &lruSet{cap: capacity, ll: list.New(), items: make(map[string]*list.Element, capacity)}
}

func (l *lruSet) addIfAbsent(key string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.items[key]; ok {
		return false
	}
	l.items[key] = l.ll.PushFront(key)
	if l.ll.Len() > l.cap {
		back := l.ll.Back()
		if back != nil {
			delete(l.items, back.Value.(string))
			l.ll.Remove(back)
		}
	}
	return true
}
