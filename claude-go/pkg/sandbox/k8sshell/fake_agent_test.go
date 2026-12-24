package k8sshell

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
)

var _ agentproto.Client = (*fakeAgentClient)(nil)

// ── fake agentproto.Client 与可注入 Dial ─────────────────────────────────────

type setLeaseCall struct {
	containerName string
	leaseID       string
	epoch         uint64
}

type fakeAgentClient struct {
	mu            sync.Mutex
	leaseID       string
	epoch         uint64
	hasLease      bool
	closed        bool
	execCalls     atomic.Int32
	pingCalls     atomic.Int32
	setLeaseCalls []setLeaseCall
	pingDelay     time.Duration
	execFn        func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error)
}

func (c *fakeAgentClient) SetLease(ctx context.Context, containerName, leaseID string, epoch uint64) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return errors.New("fake agent client closed")
	}
	c.setLeaseCalls = append(c.setLeaseCalls, setLeaseCall{containerName: containerName, leaseID: leaseID, epoch: epoch})
	c.leaseID = leaseID
	c.epoch = epoch
	c.hasLease = true
	return nil
}

func (c *fakeAgentClient) Exec(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
	c.execCalls.Add(1)
	c.mu.Lock()
	closed := c.closed
	fenced := c.hasLease && (req.Epoch != c.epoch || req.LeaseID != c.leaseID)
	c.mu.Unlock()
	if closed {
		return nil, errors.New("fake client closed")
	}
	if fenced {
		ch := make(chan agentproto.ExecEvent, 1)
		ch <- agentproto.ExecEvent{Type: agentproto.ExecEventError, Code: "lease_fenced", Message: "lease epoch mismatch"}
		close(ch)
		return ch, nil
	}
	if c.execFn != nil {
		return c.execFn(ctx, req)
	}
	ch := make(chan agentproto.ExecEvent, 2)
	ch <- agentproto.ExecEvent{Type: agentproto.ExecEventStdout, Data: []byte("ok-output\n")}
	ch <- agentproto.ExecEvent{Type: agentproto.ExecEventExit, ExitCode: 0, DurationMs: 1}
	close(ch)
	return ch, nil
}

func (c *fakeAgentClient) Ping(ctx context.Context) (time.Duration, error) {
	c.pingCalls.Add(1)
	if c.pingDelay > 0 {
		select {
		case <-time.After(c.pingDelay):
		case <-ctx.Done():
			return 0, ctx.Err()
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed {
		return 0, errors.New("closed")
	}
	return 1200 * time.Microsecond, nil // 1.2ms -> 1.2ms float metric
}

func (c *fakeAgentClient) Close() error {
	c.mu.Lock()
	c.closed = true
	c.mu.Unlock()
	return nil
}

type fakeDialer struct {
	mu         sync.Mutex
	calls      []string // addr 记录（不打印 token）
	failFirstN int
	execFn     func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error)
	clients    []*fakeAgentClient
	attempts   int
	dialTokens []string
	byAddr     map[string][]*fakeAgentClient
}

func newFakeDialer() *fakeDialer {
	return &fakeDialer{byAddr: make(map[string][]*fakeAgentClient)}
}

func (fd *fakeDialer) dial(ctx context.Context, addr, token string) (agentproto.Client, error) {
	fd.mu.Lock()
	defer fd.mu.Unlock()
	fd.attempts++
	if len(fd.dialTokens) < 4096 {
		fd.dialTokens = append(fd.dialTokens, token)
	}
	if token == "" {
		return nil, errors.New("empty token rejected by fake supervisor")
	}
	if fd.failFirstN > 0 {
		fd.failFirstN--
		return nil, errors.New("dial tcp " + addr + ": connect: connection refused")
	}
	c := &fakeAgentClient{execFn: fd.execFn}
	fd.clients = append(fd.clients, c)
	fd.calls = append(fd.calls, addr)
	fd.byAddr[addr] = append(fd.byAddr[addr], c)
	return c, nil
}
