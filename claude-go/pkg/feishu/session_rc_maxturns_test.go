package feishu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/types"
)

// session_rc_maxturns_test.go — 回归：RC native 轨道 ReserveAndRunStream 不得把 max_turns 误报成成功空回复。

func TestRCReserveAndRunStreamMaxTurnsReturnsError(t *testing.T) {
	var hits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt32(&hits, 1)
		// 一轮 MaxTurns=2 的运行会在 turnCount>2 时触发 max_turns（最多 3 次 LLM 请求、2 次工具执行）；
		// 之后改回正常文本，验证超限失败后同一 session 仍能继续跑下一轮。
		if n <= 3 {
			writeSSEToolUse(w, t, "Read", `{"file_path":"/nonexistent-rc-maxturns-test"}`)
			return
		}
		rcWriteSSEText(w, []string{"后续正常回复"}, "end_turn")
	}))
	defer srv.Close()

	sm := rcNewTestSM(t, srv.URL)
	id := "rc_maxturns_guard"
	sess := sm.GetOrCreate(id)
	sess.mu.Lock()
	if sess.Engine != nil && sess.Engine.Config != nil {
		sess.Engine.Config.MaxTurns = 2
	}
	maxTurns := 0
	if sess.Engine != nil && sess.Engine.Config != nil {
		maxTurns = sess.Engine.Config.MaxTurns
	}
	sess.mu.Unlock()
	if maxTurns != 2 {
		t.Fatalf("MaxTurns setup failed, got %d", maxTurns)
	}

	var emittedTextDelta, emittedToolStart int
	reply, _, err := sm.ReserveAndRunStream(context.Background(), id, nil, "调研", func(ev types.StreamEvent) {
		if ev.Kind == types.StreamEventDelta && !ev.IsThinking {
			emittedTextDelta++
		}
		if ev.Kind == types.StreamEventToolStart {
			emittedToolStart++
		}
	})

	if err == nil || !strings.Contains(err.Error(), "max_turns_exhausted") {
		t.Fatalf("want max_turns_exhausted error, got err=%v reply=%q", err, reply)
	}
	if reply == "(无回复内容)" {
		t.Fatalf("failed turn must not fabricate placeholder reply: %q", reply)
	}
	term := sess.Engine.LastTerminal()
	if term.Reason != "max_turns" {
		t.Fatalf("LastTerminal().Reason = %q, want max_turns", term.Reason)
	}
	if got := sm.LastRunTurnCount(id); got < 2 {
		t.Fatalf("LastRunTurnCount = %d, want >= 2", got)
	}
	if emittedToolStart == 0 {
		t.Fatal("expected tool_start events to be emitted during loop")
	}
	if sm.EngineRunning(id) {
		t.Fatal("EngineRunning should be false after max_turns failure")
	}
	sess.mu.Lock()
	processing, reserved := sess.processing, sess.reservedRunID
	sess.mu.Unlock()
	if processing || reserved != "" {
		t.Fatalf("reservation leaked after max_turns: processing=%v reserved=%q", processing, reserved)
	}

	// 同一 session 后续回合仍能正常完成并拿到真实轮数。
	reply2, _, err2 := sm.ReserveAndRunStream(context.Background(), id, nil, "继续", nil)
	if err2 != nil || reply2 != "后续正常回复" {
		t.Fatalf("follow-up run failed: reply=%q err=%v", reply2, err2)
	}
	// 纯文本无工具回合 queryLoop turnCount 为 0（native 层 min 1 兜底），这里验证计数器未残留上一轮的轮数。
	if got := sm.LastRunTurnCount(id); got >= 3 {
		t.Fatalf("LastRunTurnCount leaked previous run value = %d, want < 3", got)
	}
}
