package remotecontrol

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"
)

const (
	wp2BusSeqPersistInterval = 500 * time.Millisecond
	wp2BusSeqPersistFrames   = 64
	wp2BusRotateCheckBytes   = int64(1 << 20)
)

var wp2ErrBusClosed = errors.New("remotecontrol: session bus closed")

var _ Bus = (*SessionBus)(nil)

// SessionBus 是单会话事件总线：Publish 串行分配 seq，先写 NDJSON 再进 ring 再广播。
type SessionBus struct {
	store Store
	opts  BusOptions

	mu             sync.Mutex
	seq            uint64
	ring           []Frame
	ringSize       int
	listeners      map[int]chan Frame
	nextListenerID int
	closed         bool

	lastPersistAt    time.Time
	seqAtLastPersist uint64
	bytesSinceCheck  int64
}

// NewSessionBus 恢复高水位 seq、预加载 ring 并返回可用的 Bus。
func NewSessionBus(store Store, opts BusOptions) (*SessionBus, error) {
	if store == nil {
		return nil, errors.New("remotecontrol: NewSessionBus requires non-nil store")
	}
	if ss, ok := store.(*StateStore); ok && ss == nil {
		return nil, errors.New("remotecontrol: NewSessionBus requires non-nil store")
	}
	if opts.RingSize <= 0 {
		opts.RingSize = DefaultRingSize
	}
	if opts.MaxDiskTailBytes <= 0 {
		opts.MaxDiskTailBytes = DefaultMaxDiskTailBytes
	}
	if opts.MaxAge <= 0 {
		opts.MaxAge = DefaultStaleAfter
	}
	if opts.RotateBytes <= 0 {
		opts.RotateBytes = DefaultNDJSONRotateBytes
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	if opts.Logf == nil {
		opts.Logf = func(string, ...any) {}
	}

	if ss, ok := store.(*StateStore); ok {
		if err := ss.repairNDJSONTail(); err != nil {
			return nil, fmt.Errorf("remotecontrol: repair ndjson tail: %w", err)
		}
	}

	st, lerr := store.Load()
	if lerr != nil {
		opts.Logf("remotecontrol: load state during bus recovery failed: %v", lerr)
	}
	tail, _, terr := store.ReadNDJSONTail(opts.MaxDiskTailBytes)
	if terr != nil {
		opts.Logf("remotecontrol: read ndjson tail during bus recovery failed: %v", terr)
	}

	var seq uint64
	if st != nil {
		seq = st.Seq
	}
	for _, f := range tail {
		if f.Seq > seq && !f.IsSynthetic() {
			seq = f.Seq
		}
	}
	ring := wp2BusPreloadRing(tail, opts.RingSize, seq)

	b := &SessionBus{
		store:            store,
		opts:             opts,
		seq:              seq,
		ring:             ring,
		ringSize:         opts.RingSize,
		listeners:        make(map[int]chan Frame),
		nextListenerID:   1,
		lastPersistAt:    opts.Now(),
		seqAtLastPersist: seq,
	}

	// 只增不减对齐 state.Seq 高水位，避免 state.json 滞后导致重启后 seq 重用。
	if _, err := store.Update(func(s *PersistedState) {
		if s.Seq < b.seq {
			s.Seq = b.seq
		}
	}); err != nil {
		return nil, fmt.Errorf("remotecontrol: align state seq high-water: %w", err)
	}
	return b, nil
}

func wp2BusPreloadRing(tail []Frame, ringSize int, currentSeq uint64) []Frame {
	if ringSize <= 0 || len(tail) == 0 {
		return []Frame{}
	}
	bySeq := make(map[uint64]Frame, len(tail))
	for _, f := range tail {
		if f.IsSynthetic() || f.Seq == 0 || f.Seq > currentSeq {
			continue
		}
		bySeq[f.Seq] = f
	}
	ordered := make([]Frame, 0, len(bySeq))
	for _, f := range bySeq {
		ordered = append(ordered, f)
	}
	sort.Slice(ordered, func(i, j int) bool { return ordered[i].Seq < ordered[j].Seq })
	if len(ordered) > ringSize {
		ordered = ordered[len(ordered)-ringSize:]
	}
	out := make([]Frame, len(ordered))
	copy(out, ordered)
	return out
}

// Publish 先 AppendNDJSON，成功后才推进 seq、写 ring 并广播；失败时内存状态完全不变。
func (b *SessionBus) Publish(msgType string, fields map[string]any) (Frame, error) {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return Frame{}, wp2ErrBusClosed
	}
	nextSeq := b.seq + 1
	now := b.opts.Now()
	f := NewMsgFrame(nextSeq, msgType, fields, now)
	line, err := f.NDJSONLine()
	if err != nil {
		b.mu.Unlock()
		return Frame{}, err
	}
	// 锁顺序统一为 b.mu -> store.mu；store 不回调 bus，不会形成环。
	if err := b.store.AppendNDJSON(f); err != nil {
		b.mu.Unlock()
		return Frame{}, err
	}

	b.ring = append(b.ring, f)
	if len(b.ring) > b.ringSize {
		n := copy(b.ring, b.ring[len(b.ring)-b.ringSize:])
		b.ring = b.ring[:n]
	}
	b.seq = nextSeq

	for id, ch := range b.listeners {
		select {
		case ch <- f:
		default:
			close(ch)
			delete(b.listeners, id)
		}
	}

	var persistHi uint64
	doPersist := false
	if b.seq > b.seqAtLastPersist &&
		(now.Sub(b.lastPersistAt) >= wp2BusSeqPersistInterval || b.seq-b.seqAtLastPersist >= uint64(wp2BusSeqPersistFrames)) {
		doPersist = true
		persistHi = b.seq
		b.lastPersistAt = now
		b.seqAtLastPersist = b.seq
	}

	rotateCheck := false
	keepSeq := uint64(1)
	b.bytesSinceCheck += int64(len(line))
	threshold := wp2BusRotateCheckBytes
	if b.opts.RotateBytes > 0 && b.opts.RotateBytes < threshold {
		threshold = b.opts.RotateBytes
	}
	if b.bytesSinceCheck >= threshold {
		b.bytesSinceCheck = 0
		rotateCheck = true
		if b.seq > uint64(b.ringSize) {
			keepSeq = b.seq - uint64(b.ringSize) + 1
		}
	}
	b.mu.Unlock()

	// 高水位节流落盘与文件轮转在 b.mu 外执行；state.Seq 更新取 max，天然不怕并发乱序。
	if doPersist {
		if _, err := b.store.Update(func(s *PersistedState) {
			if s.Seq < persistHi {
				s.Seq = persistHi
			}
		}); err != nil {
			b.opts.Logf("remotecontrol: persist seq high-water failed: %v", err)
		}
	}
	if rotateCheck {
		if _, err := b.store.TruncateNDJSONIfNeeded(b.opts.RotateBytes, keepSeq); err != nil {
			b.opts.Logf("remotecontrol: rotate ndjson failed: %v", err)
		}
	}
	return f, nil
}

// PublishSynthetic 广播不占 seq、不落盘的合成帧。
func (b *SessionBus) PublishSynthetic(msgType string, fields map[string]any) Frame {
	f := NewSyntheticFrame(msgType, fields)
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		return f
	}
	for id, ch := range b.listeners {
		select {
		case ch <- f:
		default:
			close(ch)
			delete(b.listeners, id)
		}
	}
	return f
}

func (b *SessionBus) Seq() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.seq
}

// Subscribe 在同一把 b.mu 内完成回放计算、回放入队与 live 注册（单 channel 直挂监听表，
// 无中间 pump goroutine 与二级缓冲，避免消费端正常排空时因调度抖动把中转队列塞满而误驱逐）。
// 锁内回放帧已全部写入 out，解锁后 Publish 在同一临界区追加 live 帧，严格排在回放之后。
// 缓冲下限 1024：既不阻塞 Publish（超限仍立即关闭慢订阅者），又避免高负载机器上正常 SSE
// 消费者因数十毫秒调度抖动在 128/256 槽缓冲上被误关闭（重连虽可 Last-Event-ID 补帧但体验抖动）。
func (b *SessionBus) Subscribe(after *uint64, bufSize int) (<-chan Frame, func()) {
	if bufSize <= 0 {
		bufSize = ListenerQueueCap
	}
	if bufSize < 1024 {
		bufSize = 1024
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	if b.closed {
		out := make(chan Frame)
		close(out)
		return out, func() {}
	}
	lastSeq := b.seq
	var replayFrames []Frame
	if after != nil {
		afterVal := *after
		ringSnap := make([]Frame, len(b.ring))
		copy(ringSnap, b.ring)
		tail, _, err := b.store.ReadNDJSONTail(b.opts.MaxDiskTailBytes)
		if err != nil {
			b.opts.Logf("remotecontrol: read disk tail for replay failed: %v", err)
		}
		plan := planReplay(ringSnap, tail, &afterVal, b.opts.Now(), b.opts.MaxAge, lastSeq)
		replayFrames = plan.frames
	}

	out := make(chan Frame, len(replayFrames)+bufSize)
	for _, f := range replayFrames {
		out <- f
	}

	id := b.nextListenerID
	b.nextListenerID++
	b.listeners[id] = out

	cancel := func() {
		b.mu.Lock()
		if ch, ok := b.listeners[id]; ok {
			delete(b.listeners, id)
			close(ch)
		}
		b.mu.Unlock()
	}
	return out, cancel
}

// Close 关闭所有订阅 channel，并最后对齐一次 state.Seq。
func (b *SessionBus) Close() error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	b.closed = true
	for id, ch := range b.listeners {
		close(ch)
		delete(b.listeners, id)
	}
	hi := b.seq
	b.mu.Unlock()

	if _, err := b.store.Update(func(s *PersistedState) {
		if s.Seq < hi {
			s.Seq = hi
		}
	}); err != nil {
		return err
	}
	return nil
}
