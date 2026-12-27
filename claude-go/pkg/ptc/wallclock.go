package ptc

import (
	"context"
	"encoding/json"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// wallClock measures active program time, excluding paused intervals (tool
// approval/ask waits and before-tool hooks in admission). Multiple overlapping
// pauses are reference-counted.
type wallClock struct {
	mu          sync.Mutex
	accumulated time.Duration
	lastStart   time.Time
	running     bool
	pauseCount  int
}

func newWallClock() *wallClock {
	return &wallClock{lastStart: time.Now(), running: true}
}

func (c *wallClock) Pause() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.pauseCount++
	if c.pauseCount == 1 && c.running {
		c.accumulated += time.Since(c.lastStart)
		c.running = false
	}
}

func (c *wallClock) Resume() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pauseCount > 0 {
		c.pauseCount--
	}
	if c.pauseCount == 0 && !c.running {
		c.lastStart = time.Now()
		c.running = true
	}
}

func (c *wallClock) Elapsed() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	d := c.accumulated
	if c.running {
		d += time.Since(c.lastStart)
	}
	return d
}

func (c *wallClock) Paused() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.pauseCount > 0 || !c.running
}

func (c *wallClock) Remaining(limit time.Duration) time.Duration {
	rem := limit - c.Elapsed()
	if rem < 0 {
		return 0
	}
	return rem
}

func (c *wallClock) DeadlineAtMs(limit time.Duration) int64 {
	return time.Now().Add(c.Remaining(limit)).UnixMilli()
}

// timedInteractor pauses the active wall clock while a remote approval or ask
// is pending.
type timedInteractor struct {
	inner tool.Interactor
	inv   *invocation
}

func (w *timedInteractor) Approve(ctx context.Context, req tool.ApprovalRequest) (tool.ApprovalDecision, error) {
	w.inv.clock.Pause()
	start := time.Now()
	w.inv.mu.Lock()
	w.inv.stats.ApprovalWaitCount++
	w.inv.mu.Unlock()
	defer func() {
		dur := time.Since(start)
		w.inv.clock.Resume()
		w.inv.mu.Lock()
		w.inv.stats.ApprovalWaitMs += dur.Milliseconds()
		w.inv.mu.Unlock()
	}()
	return w.inner.Approve(ctx, req)
}

func (w *timedInteractor) Ask(ctx context.Context, req tool.AskRequest) (tool.AskDecision, error) {
	w.inv.clock.Pause()
	start := time.Now()
	w.inv.mu.Lock()
	w.inv.stats.ApprovalWaitCount++
	w.inv.mu.Unlock()
	defer func() {
		dur := time.Since(start)
		w.inv.clock.Resume()
		w.inv.mu.Lock()
		w.inv.stats.ApprovalWaitMs += dur.Milliseconds()
		w.inv.mu.Unlock()
	}()
	return w.inner.Ask(ctx, req)
}

// timedHookRunner pauses the active wall clock for pre-tool hooks (admission
// phase), matching the PTC wall-clock semantics.
type timedHookRunner struct {
	inner tool.HookRunner
	clock *wallClock
}

func (h *timedHookRunner) RunPreToolUseHooks(toolName string, input json.RawMessage) (*types.HookOutput, error) {
	h.clock.Pause()
	defer h.clock.Resume()
	return h.inner.RunPreToolUseHooks(toolName, input)
}

func (h *timedHookRunner) RunPostToolUseHooks(toolName string, input json.RawMessage, result string, isError bool) error {
	return h.inner.RunPostToolUseHooks(toolName, input, result, isError)
}

func (h *timedHookRunner) RunPostToolUseFailureHooks(toolName string, input json.RawMessage, errMsg string) error {
	return h.inner.RunPostToolUseFailureHooks(toolName, input, errMsg)
}
