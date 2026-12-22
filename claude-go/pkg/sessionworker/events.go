package sessionworker

import (
	"sync"
	"time"
)

// maxEventsPerSession 会话事件缓冲上限。与 sessionapi 的 run 事件缓冲同一纪律:
// 常驻进程的事件表只增不减迟早吃光内存, 超了丢最旧 (监控面, 丢最旧的合理;
// 客户端若断线超过这个窗口, 走 stream.reset + 快照重同步)。
const maxEventsPerSession = 2000

// EventMux 一个会话的事件多路复用器: 单调 seq + 缓冲 + 广播。
// 多 worker 的事件都经这里编号, 客户端一条 SSE 流看到全序。
type EventMux struct {
	mu     sync.Mutex
	events []SessionEvent
	seq    int
	notify chan struct{}
}

func newEventMux() *EventMux {
	return &EventMux{notify: make(chan struct{})}
}

// Append 编号入缓冲并广播。
func (m *EventMux) Append(ev SessionEvent) int {
	m.mu.Lock()
	m.seq++
	ev.Seq = m.seq
	m.events = append(m.events, ev)
	if len(m.events) > maxEventsPerSession {
		m.events = m.events[len(m.events)-maxEventsPerSession:]
	}
	m.mu.Unlock()
	// 关旧开新换手广播 (与 sessionapi.eventLog 同一手法)
	m.mu.Lock()
	close(m.notify)
	m.notify = make(chan struct{})
	m.mu.Unlock()
	return ev.Seq
}

// Snapshot 取 after 之后的全部事件与等待句柄。after > 最新 seq 是客户端落后,
// 返回 gap=true, 调用方发 stream.reset + 全量快照。
func (m *EventMux) Snapshot(after int) ([]SessionEvent, int, chan struct{}, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if after < 0 {
		after = 0
	}
	if after > m.seq {
		return nil, m.seq, m.notify, true
	}
	// 缓冲可能被裁过: 请求的 after 早于缓冲起点 → 也按 gap 处理
	if len(m.events) > 0 && after < m.events[0].Seq-1 {
		return nil, m.seq, m.notify, true
	}
	start := 0
	if len(m.events) > 0 {
		// 二分找 after 的位置 (seq 连续单调)
		lo, hi := 0, len(m.events)
		for lo < hi {
			mid := (lo + hi) / 2
			if m.events[mid].Seq <= after {
				lo = mid + 1
			} else {
				hi = mid
			}
		}
		start = lo
	}
	out := make([]SessionEvent, len(m.events)-start)
	copy(out, m.events[start:])
	return out, m.seq, m.notify, false
}

// LatestSeq 当前最新 seq (HTTP 响应里给客户端当锚点)。
func (m *EventMux) LatestSeq() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.seq
}

// MessageLedger 会话消息账本: messageID → 记录 + 每 worker FIFO。
// 账本是"消息有没有被处理、处理到哪一步"的唯一事实源, SSE 只是它的投影。
type MessageLedger struct {
	mu      sync.Mutex
	entries map[string]*LedgerEntry
	order   []string // messageID FIFO, 方便列最近
}

func newMessageLedger() *MessageLedger {
	return &MessageLedger{entries: map[string]*LedgerEntry{}}
}

// Put 登记一条 (同 id 覆盖并保序)。
func (l *MessageLedger) Put(e *LedgerEntry) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if _, ok := l.entries[e.MessageID]; !ok {
		l.order = append(l.order, e.MessageID)
		if len(l.order) > 500 {
			delete(l.entries, l.order[0])
			l.order = l.order[1:]
		}
	}
	e.UpdatedAt = time.Now()
	l.entries[e.MessageID] = e
}

// Get 查一条。
func (l *MessageLedger) Get(id string) (*LedgerEntry, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	e, ok := l.entries[id]
	if ok {
		cp := *e
		return &cp, true
	}
	return nil, false
}

// UpdateState 状态迁移 (entry 必须已登记)。
func (l *MessageLedger) UpdateState(id, state, workerID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if e, ok := l.entries[id]; ok {
		e.State = state
		if workerID != "" {
			e.WorkerID = workerID
		}
		e.UpdatedAt = time.Now()
	}
}

// Recent 最近 n 条 (新→旧)。
func (l *MessageLedger) Recent(n int) []LedgerEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > len(l.order) {
		n = len(l.order)
	}
	out := make([]LedgerEntry, 0, n)
	for i := len(l.order) - 1; i >= 0 && len(out) < n; i-- {
		if e, ok := l.entries[l.order[i]]; ok {
			out = append(out, *e)
		}
	}
	return out
}
