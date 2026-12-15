package graph

import (
	"context"
	"strings"
	"testing"
	"time"
)

// 决策挂起桥接: PendingWait → human.requested + node.suspended(human/prompt/pending_*)
// → PendingHuman 可见 → RespondHuman → resume 时 NodeInput.Revive 带 Response 与
// Round/DeadlineAt/RequestID (跨 Replay 持久化)。
func TestPendingWaitBridgeRespondAndReplay(t *testing.T) {
	j := NewMemoryJournal()
	spec := GraphSpec{Name: "decision", Nodes: []NodeSpec{{
		ID: "s", Kind: NodeKindAgent,
		Agent: AgentSpec{
			Role: "worker", Prompt: "fallback prompt",
			Session: &SessionBinding{ID: "verify", Decision: "suspend"},
		},
		Suspend: &SuspendSpec{MaxRevives: 5},
	}}}

	st := newStub()
	st.fn["s"] = func(call int, in NodeInput) NodeResult {
		if call == 0 {
			return NodeResult{
				Status: NodeStatusSuspended, Err: "等待决策",
				Pending: &PendingWait{
					Kind: "decision", Prompt: "是否继续?", Round: 2,
					DeadlineAt: 1700000000123, RequestID: "req-1",
				},
			}
		}
		resp := ""
		if in.Revive != nil {
			resp = in.Revive.Response
		}
		return NodeResult{Status: NodeStatusCompleted, Output: "done:" + resp}
	}

	const runID = "run-pending"
	e := fastEngine(st, j)
	res1, err := e.Run(context.Background(), spec, RunOpts{RunID: runID, Objective: "目标"})
	if err != nil {
		t.Fatalf("首跑出错: %v", err)
	}
	if res1.Status != RunStatusSuspended {
		t.Fatalf("首跑 Status = %q, 期望 suspended", res1.Status)
	}
	if res1.Suspended["s"].Pending == nil || res1.Suspended["s"].Pending.Round != 2 {
		t.Fatalf("首跑 Suspended[s] 应带 Pending(Round=2), 实得 %+v", res1.Suspended["s"])
	}

	// journal: human.requested + node.suspended 都带 prompt 与 pending_*。
	evs, err := j.ReadAll()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	var gotReq, gotSus bool
	for _, ev := range evs {
		switch ev.Type {
		case EvHumanRequested:
			if ev.NodeID != "s" {
				continue
			}
			gotReq = true
			if ev.Data["prompt"] != "是否继续?" {
				t.Errorf("human.requested prompt = %v", ev.Data["prompt"])
			}
			if ev.Data["pending_kind"] != "decision" || ev.Data["pending_request_id"] != "req-1" {
				t.Errorf("human.requested pending 字段缺失: %v", ev.Data)
			}
			if n, ok := jsonInt64(ev.Data["pending_round"]); !ok || n != 2 {
				t.Errorf("human.requested pending_round = %v, 期望 2", ev.Data["pending_round"])
			}
			if n, ok := jsonInt64(ev.Data["pending_deadline_at"]); !ok || n != 1700000000123 {
				t.Errorf("human.requested pending_deadline_at = %v", ev.Data["pending_deadline_at"])
			}
			if ev.Data["role"] != "worker" || ev.Data["objective"] != "目标" {
				t.Errorf("human.requested 形状字段缺失: %v", ev.Data)
			}
		case EvNodeSuspended:
			if ev.NodeID != "s" {
				continue
			}
			gotSus = true
			if ev.Data["human"] != true || ev.Data["prompt"] != "是否继续?" {
				t.Errorf("node.suspended 缺 human/prompt: %v", ev.Data)
			}
			if ev.Data["pending_kind"] != "decision" || ev.Data["pending_request_id"] != "req-1" {
				t.Errorf("node.suspended pending 字段缺失: %v", ev.Data)
			}
		}
	}
	if !gotReq || !gotSus {
		t.Fatalf("事件缺失: human.requested=%v node.suspended=%v", gotReq, gotSus)
	}

	// PendingHuman 列出尚未答复的 human 挂起 (ss.Human=true)，并带完整 Pending 元数据。
	pending, gotRunID, err := PendingHuman(j)
	if err != nil {
		t.Fatalf("PendingHuman: %v", err)
	}
	if gotRunID != runID {
		t.Fatalf("PendingHuman runID = %q, 期望 %q", gotRunID, runID)
	}
	ss, ok := pending["s"]
	if !ok {
		t.Fatalf("PendingHuman 未列出 s: %+v", pending)
	}
	if !ss.Human || ss.Prompt != "是否继续?" {
		t.Fatalf("PendingHuman 挂起态不完整: %+v", ss)
	}
	if ss.Pending == nil || ss.Pending.Kind != "decision" || ss.Pending.Round != 2 ||
		ss.Pending.DeadlineAt != 1700000000123 || ss.Pending.RequestID != "req-1" ||
		ss.Pending.Prompt != "是否继续?" {
		t.Fatalf("PendingHuman Pending = %+v", ss.Pending)
	}

	// 直接 Replay 也保留 Pending。
	replayed := Replay(evs)
	if rss := replayed.Suspended["s"]; rss.Pending == nil || rss.Pending.Round != 2 || rss.Pending.DeadlineAt != 1700000000123 {
		t.Fatalf("Replay 后 Pending 丢失: %+v", rss.Pending)
	}

	// 答复到达 (唯一写入口: 带对 RunID 与限定 NodeID) 后，不再列为待答；
	// Suspended/Pending 则必须保留到 resume，供 reviveInput 恢复决策上下文。
	if err := RespondHuman(j, runID, "s", "继续", "alice"); err != nil {
		t.Fatalf("RespondHuman: %v", err)
	}
	pending, gotRunID, err = PendingHuman(j)
	if err != nil {
		t.Fatalf("PendingHuman after respond: %v", err)
	}
	if gotRunID != runID {
		t.Fatalf("答复后 PendingHuman runID = %q, 期望 %q", gotRunID, runID)
	}
	if _, ok := pending["s"]; ok {
		t.Fatalf("已答复节点不应继续待答: %+v", pending)
	}

	// 重复答复保持幂等的"不再待答"状态，最后一次答复作为 resume 输入。
	if err := RespondHuman(j, runID, "s", "继续（最终）", "bob"); err != nil {
		t.Fatalf("重复 RespondHuman: %v", err)
	}
	pending, _, err = PendingHuman(j)
	if err != nil {
		t.Fatalf("重复答复后 PendingHuman: %v", err)
	}
	if _, ok := pending["s"]; ok {
		t.Fatalf("重复答复后节点不应继续待答: %+v", pending)
	}

	// 直接 Replay 模拟崩溃后的状态重建: 最新答复与 Pending 都要保留。
	evsAfter, _ := j.ReadAll()
	replayed = Replay(evsAfter)
	if rss := replayed.Suspended["s"]; rss.Pending == nil || rss.Pending.Round != 2 {
		t.Fatalf("答复后 Replay 仍应保留 Pending: %+v", rss.Pending)
	}
	if hr := replayed.HumanResponses["s"]; hr.Response != "继续（最终）" {
		t.Fatalf("Replay HumanResponses = %+v", hr)
	}

	// 新 Engine 模拟进程重启后的 resume: NodeInput.Revive 带最新 Response
	// 与 Pending 元数据 (Round/DeadlineAt/RequestID)。
	e2 := fastEngine(st, j)
	res2, err := e2.Run(context.Background(), spec, RunOpts{RunID: runID, Resume: true})
	if err != nil {
		t.Fatalf("resume 出错: %v", err)
	}
	if res2.Status != RunStatusCompleted {
		t.Fatalf("resume Status = %q, 期望 completed", res2.Status)
	}
	if res2.Nodes["s"].Output != "done:继续（最终）" {
		t.Fatalf("resume 产出 = %q, 期望 done:继续（最终）", res2.Nodes["s"].Output)
	}
	if st.callCount("s") != 2 {
		t.Fatalf("s 调用次数 = %d, 期望 2", st.callCount("s"))
	}
	in2 := st.input("s", 1)
	if in2.RunID != runID {
		t.Fatalf("NodeInput.RunID = %q, 期望 %q", in2.RunID, runID)
	}
	rv := in2.Revive
	if rv == nil {
		t.Fatal("resume 时 NodeInput.Revive 为 nil")
	}
	if rv.Response != "继续（最终）" || !rv.FromJournal {
		t.Fatalf("Revive = %+v, 期望 Response=继续（最终） FromJournal=true", rv)
	}
	if rv.Pending == nil || rv.Pending.Round != 2 || rv.Pending.DeadlineAt != 1700000000123 ||
		rv.Pending.RequestID != "req-1" || rv.Pending.Kind != "decision" || rv.Pending.Prompt != "是否继续?" {
		t.Fatalf("Revive.Pending = %+v", rv.Pending)
	}
}

// 普通 human 挂起没有 pending_* 数据: Replay 后 Pending 必须保持 nil (不凭空造出).
func TestReplayPendingNilForPlainHuman(t *testing.T) {
	evs := []Event{
		{Seq: 1, Type: EvRunCreated, RunID: "r1"},
		{Seq: 2, Type: EvHumanRequested, RunID: "r1", NodeID: "h",
			Data: map[string]any{"prompt": "请审批"}},
		{Seq: 3, Type: EvNodeSuspended, RunID: "r1", NodeID: "h",
			Data: map[string]any{"human": true, "prompt": "请审批", "reason": "等待人工答复", "final": true}},
	}
	st := Replay(evs)
	ss, ok := st.Suspended["h"]
	if !ok {
		t.Fatalf("Suspended 缺少 h: %+v", st.Suspended)
	}
	if ss.Pending != nil {
		t.Fatalf("普通 human 挂起 Pending 应为 nil, 实得 %+v", ss.Pending)
	}
	if !ss.Human || ss.Prompt != "请审批" {
		t.Fatalf("普通 human 挂起态 = %+v", ss)
	}
}

// Replay 对 pending_* 数字的宽容解码 (JSON float64 / 内存 int/int64).
func TestReplayPendingNumericTolerance(t *testing.T) {
	evs := []Event{
		{Seq: 1, Type: EvRunCreated, RunID: "r1"},
		{Seq: 2, Type: EvNodeSuspended, RunID: "r1", NodeID: "s",
			Data: map[string]any{
				"human": true, "prompt": "q1", "pending_kind": "decision",
				"pending_round": float64(3), "pending_deadline_at": int64(999),
				"pending_request_id": "req-a",
			}},
		{Seq: 3, Type: EvHumanRequested, RunID: "r1", NodeID: "s",
			Data: map[string]any{
				"prompt": "q2", "pending_kind": "decision",
				"pending_round": int(4), "pending_deadline_at": float64(1234),
				"pending_request_id": "req-b",
			}},
	}
	st := Replay(evs)
	p := st.Suspended["s"].Pending
	if p == nil {
		t.Fatal("Pending 为 nil")
	}
	if p.Kind != "decision" || p.Round != 4 || p.DeadlineAt != 1234 ||
		p.RequestID != "req-b" || p.Prompt != "q2" {
		t.Fatalf("Pending 合并/解码错误: %+v", p)
	}
}

// NodeInput.Emit 追加事件 (限定到当前节点), 以及 map 分片 scoped Emit 归因到分片.
func TestNodeInputEmitAppendsScopedEvents(t *testing.T) {
	j := NewMemoryJournal()
	st := newStub()
	st.fn["a"] = func(_ int, in NodeInput) NodeResult {
		if in.Emit != nil {
			in.Emit("node.session.attached", map[string]any{"session_id": "sess-1"})
		}
		return NodeResult{Status: NodeStatusCompleted, Output: "a-out"}
	}
	e := fastEngine(st, j)
	if _, err := e.Run(context.Background(), linearSpec("a"), RunOpts{RunID: "run-emit"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	in := st.input("a", 0)
	if in.RunID != "run-emit" {
		t.Fatalf("NodeInput.RunID = %q, 期望 run-emit", in.RunID)
	}
	evs, _ := j.ReadAll()
	found := false
	for _, ev := range evs {
		if ev.Type == "node.session.attached" && ev.NodeID == "a" {
			found = true
			if ev.RunID != "run-emit" || ev.Data["session_id"] != "sess-1" {
				t.Fatalf("Emit 事件字段错误: %+v", ev)
			}
		}
	}
	if !found {
		t.Fatalf("未找到 Emit 追加的事件: %+v", evs)
	}

	// map 分片: Emit 必须归因到 <map>#<i> 而不是 map 节点本身。
	j2 := NewMemoryJournal()
	st2 := newStub()
	st2.fn["m#0"] = func(_ int, in NodeInput) NodeResult {
		if in.Emit != nil {
			in.Emit("node.session.attached", map[string]any{"shard": 0})
		}
		return NodeResult{Status: NodeStatusCompleted, Output: "shard-0"}
	}
	st2.fn["m#1"] = func(_ int, in NodeInput) NodeResult {
		return NodeResult{Status: NodeStatusCompleted, Output: "shard-1"}
	}
	mapSpec := GraphSpec{Name: "map-emit", Nodes: []NodeSpec{{
		ID: "m", Kind: NodeKindMap, Agent: AgentSpec{Role: "worker"},
		Map: &MapPolicy{Source: SourceObjective, Split: SplitLines, MaxShards: 2},
	}}}
	if _, err := fastEngine(st2, j2).Run(context.Background(), mapSpec,
		RunOpts{RunID: "run-map", Objective: "x\ny"}); err != nil {
		t.Fatalf("map Run: %v", err)
	}
	evs2, _ := j2.ReadAll()
	shardEmit := false
	for _, ev := range evs2 {
		if ev.Type == "node.session.attached" && strings.HasPrefix(ev.NodeID, "m#") {
			shardEmit = true
			if ev.NodeID != "m#0" || ev.RunID != "run-map" || ev.Data["shard_of"] != "m" {
				t.Fatalf("分片 Emit 归因错误: %+v", ev)
			}
		}
	}
	if !shardEmit {
		t.Fatalf("未找到分片 Emit 事件: %+v", evs2)
	}
}

func TestBudgetManagerTokensUnknown(t *testing.T) {
	j := NewMemoryJournal()
	bm := NewBudgetManager(Budget{}, time.Time{})
	st := newStub()
	st.fn["known"] = func(_ int, _ NodeInput) NodeResult {
		return NodeResult{Status: NodeStatusCompleted, Output: "k", Tokens: 10}
	}
	st.fn["unknown"] = func(_ int, _ NodeInput) NodeResult {
		return NodeResult{Status: NodeStatusCompleted, Output: "u", TokensUnknown: true}
	}
	g := GraphSpec{Name: "budget", Nodes: []NodeSpec{
		{ID: "known", Kind: NodeKindAgent, Agent: AgentSpec{Role: "w"}},
		{ID: "unknown", Kind: NodeKindAgent, Agent: AgentSpec{Role: "w"}},
	}, Edges: []EdgeSpec{{From: "known", To: "unknown"}}}
	e := fastEngine(st, j)
	e.Interceptors = []NodeInterceptor{bm}
	if _, err := e.Run(context.Background(), g, RunOpts{RunID: "run-budget"}); err != nil {
		t.Fatalf("Run: %v", err)
	}
	_, tokens, _ := bm.Spent()
	if tokens != 10 {
		t.Fatalf("tokens = %d, 期望 10 (unknown 不得记作 0 扣减也不得错加)", tokens)
	}
	if bm.UnknownUsage() != 1 {
		t.Fatalf("UnknownUsage = %d, 期望 1", bm.UnknownUsage())
	}
	evs, _ := j.ReadAll()
	marker := false
	for _, ev := range evs {
		if ev.Type == EvBudgetConsumed && ev.NodeID == "unknown" {
			if ev.Data["tokens_unknown"] != true {
				t.Fatalf("budget.consumed 缺 tokens_unknown: %v", ev.Data)
			}
			marker = true
		}
		if ev.Type == EvBudgetConsumed && ev.NodeID == "known" {
			if _, has := ev.Data["tokens_unknown"]; has {
				t.Fatalf("known 节点不应标 tokens_unknown: %v", ev.Data)
			}
		}
	}
	if !marker {
		t.Fatalf("未找到 unknown 节点的 budget.consumed 事件: %+v", evs)
	}
}
