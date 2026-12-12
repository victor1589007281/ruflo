package engine

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/edg"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
	"github.com/anthropic/claude-go/pkg/types"
)

func edgTestEngine(t *testing.T, cwd string) *QueryEngine {
	t.Helper()
	// 审计默认落到 t.TempDir(): 任何走 edgPlanResult/edgRunChain 的测试都不该
	// 污染宿主机 ~/.claude-go/edg/audit.jsonl。调用方若显式设置了自己的路径,
	// 保留它的设置 (测试要读那份文件)。
	if os.Getenv("CLAUDE_GO_EDG_AUDIT") == "" {
		t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	}
	reg := tool.NewRegistry()
	reg.Register(builtin.NewBashTool())
	reg.Register(builtin.NewFileWriteTool())
	reg.Register(builtin.NewFileReadTool())
	reg.Register(builtin.NewPlanNextTool())
	return &QueryEngine{
		Config: &Config{Cwd: cwd, EDG: edg.Config{Enabled: true}},
		Tools:  reg,
	}
}

func edgPlan(t *testing.T, e *QueryEngine, cwd, nodes string) *edg.RunState {
	t.Helper()
	blk := types.ContentBlock{
		Type:  types.ContentBlockToolUse,
		ID:    "plan-1",
		Name:  builtin.PlanNextToolName,
		Input: json.RawMessage(nodes),
	}
	st, msg := e.edgPlanResult(context.Background(), blk, cwd, nil)
	if st == nil {
		t.Fatalf("图被拒: %+v", msg.Content)
	}
	return st
}

func TestEDGFastChainExecutesWithoutModel(t *testing.T) {
	cwd := t.TempDir()
	audit := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CLAUDE_GO_EDG_AUDIT", audit)

	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"echo hi"},
		 "guards":[{"type":"stdout_equals","value":"hi"}]},
		{"id":"b","action":"Bash","literal_args":{"command":"pwd"},"predecessors":["a"],
		 "guards":[{"type":"return_code","node":"a","equals":0}]}
	]}`)
	st.Armed = true

	var messages []types.Message
	ch := make(chan types.Message, 16)
	e.edgRunChain(context.Background(), st, &messages, ch, nil)

	if !st.Done["a"] || !st.Done["b"] {
		t.Fatalf("两个节点都应执行: done=%v", st.Done)
	}
	// 每个链节点产生一对 (assistant tool_use, user tool_result)。assistant 半边
	// 不能省: 少了它, tool_result 在出站前会被 sanitizeToolPairing 当孤儿丢掉,
	// 模型下一轮看不见链已经执行过什么。
	var results, toolUses int
	for _, m := range messages {
		for _, b := range m.Content {
			switch b.Type {
			case types.ContentBlockToolResult:
				results++
			case types.ContentBlockToolUse:
				toolUses++
				if !strings.HasPrefix(b.ID, "edg-") {
					t.Fatalf("链的 tool_use 应使用合成 id, got %q", b.ID)
				}
			}
		}
	}
	if results != 2 || toolUses != 2 {
		t.Fatalf("应产生 2 对 tool_use/tool_result, got uses=%d results=%d", toolUses, results)
	}
	// 出站前的配对清理不能把链的结果当孤儿丢掉。
	if kept := sanitizeToolPairing(messages); len(kept) != 4 {
		t.Fatalf("配对清理后应保留 4 条消息, got %d", len(kept))
	}
	if st.Receipts["a"] == nil || st.Receipts["a"].ExitCode == nil || *st.Receipts["a"].ExitCode != 0 {
		t.Fatalf("a 的回执不对: %+v", st.Receipts["a"])
	}
	if st.Graph != nil {
		t.Fatal("链走完后应清图")
	}
	if st.Substitutions != 2 {
		t.Fatalf("应计 2 次替代, got %d", st.Substitutions)
	}

	b, err := os.ReadFile(audit)
	if err != nil {
		t.Fatalf("审计文件未写入: %v", err)
	}
	var nodeEvents, completedEvents int
	for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var cert edg.Certificate
		if err := json.Unmarshal([]byte(line), &cert); err != nil {
			t.Fatal(err)
		}
		switch cert.Event {
		case "node_executed":
			nodeEvents++
			if cert.RunID == "" || cert.ExitCode == nil || cert.IsError {
				t.Fatalf("节点凭据缺少 run/exit_code 或误报失败: %+v", cert)
			}
		case "completed":
			completedEvents++
		}
	}
	if nodeEvents != 2 || completedEvents != 1 {
		t.Fatalf("应写 2 条节点凭据和 1 条完成事件, got nodes=%d completed=%d\n%s", nodeEvents, completedEvents, b)
	}
}

func TestEDGTerminalWriteCapturesPreImage(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	target := filepath.Join(cwd, "out.txt")
	if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}

	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"pwd"}},
		{"id":"w","action":"Write","literal_args":{"path":"`+target+`","content":"new"},
		 "predecessors":["a"]}
	]}`)
	st.Armed = true

	var messages []types.Message
	e.edgRunChain(context.Background(), st, &messages, make(chan types.Message, 16), nil)

	got, err := os.ReadFile(target)
	if err != nil || string(got) != "new" {
		t.Fatalf("终止写未生效: %q err=%v", got, err)
	}
	if st.Graph != nil {
		t.Fatal("终止写后必须清图")
	}

	b, err := os.ReadFile(edg.AuditPath())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"terminal":true`) || !strings.Contains(string(b), `"sha256"`) {
		t.Fatalf("凭据缺少终止写/pre-image 事实: %s", b)
	}
}

func TestEDGMismatchedBatchAbstains(t *testing.T) {
	cwd := t.TempDir()
	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"echo hi"}}
	]}`)

	blocks := []types.ContentBlock{{
		Type: types.ContentBlockToolUse, ID: "x", Name: "Bash",
		Input: json.RawMessage(`{"command":"echo other"}`),
	}}
	if _, ok := edgMatchBatch(st, blocks, cwd); ok {
		t.Fatal("参数不一致时不应匹配")
	}
	okBlocks := []types.ContentBlock{{
		Type: types.ContentBlockToolUse, ID: "x", Name: "Bash",
		Input: json.RawMessage(`{ "command" : "echo hi" }`),
	}}
	if _, ok := edgMatchBatch(st, okBlocks, cwd); !ok {
		t.Fatal("参数相同 (仅空白/键序不同) 应匹配")
	}
}

func TestEDGFailureAbortsBeforeSuccessor(t *testing.T) {
	cwd := t.TempDir()
	audit := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CLAUDE_GO_EDG_AUDIT", audit)
	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[
		{"id":"a","action":"Bash","literal_args":{"command":"ls /definitely-not-present-edg"}},
		{"id":"b","action":"Bash","literal_args":{"command":"echo must-not-run"},"predecessors":["a"]}
	]}`)
	st.Armed = true
	var messages []types.Message
	e.edgRunChain(context.Background(), st, &messages, make(chan types.Message, 16), nil)
	var sawFailure, sawAbort, sawSuccessor bool
	for _, m := range messages {
		for _, b := range m.Content {
			if b.Type == types.ContentBlockToolUse && strings.Contains(b.ID, "edg-b-") {
				sawSuccessor = true
			}
			if b.Type == types.ContentBlockToolResult && b.IsError {
				sawFailure = true
			}
			if b.Type == types.ContentBlockText && strings.Contains(b.Text, "[EDG 已中止]") && strings.Contains(b.Text, "b") {
				sawAbort = true
			}
		}
	}
	if !sawFailure || !sawAbort || sawSuccessor {
		t.Fatalf("失败必须可见且后继不得执行: failure=%v abort=%v successor=%v", sawFailure, sawAbort, sawSuccessor)
	}
	raw, err := os.ReadFile(audit)
	if err != nil || !strings.Contains(string(raw), `"event":"aborted"`) || !strings.Contains(string(raw), `"reason":"tool_error"`) {
		t.Fatalf("缺少结构化中止审计: %v %s", err, raw)
	}
}

func TestEDGPlanAndFirstNodeSameBatch(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"echo hi"}}]}`)
	// 同一 assistant 回合里 plan_next 被拦截后，剩余首节点继续走 edgMatchBatch；
	// 不需要再向模型请求一次"请调用首节点"。
	first := []types.ContentBlock{{Type: types.ContentBlockToolUse, ID: "first-1", Name: "Bash", Input: json.RawMessage(`{"command":"echo hi"}`)}}
	n, ok := edgMatchBatch(st, first, cwd)
	if !ok || n.ID != "a" {
		t.Fatalf("同批首节点应匹配: n=%+v ok=%v", n, ok)
	}
	st.Armed = true
	if !st.Active() || st.Substitutions != 0 {
		t.Fatalf("同批首节点应由原生回合执行一次，不应先被快速链替代: active=%v substitutions=%d", st.Active(), st.Substitutions)
	}
}

func TestEDGRejectUnknownToolHintPointsAtProfile(t *testing.T) {
	cwd := t.TempDir()
	audit := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CLAUDE_GO_EDG_AUDIT", audit)
	e := edgTestEngine(t, cwd)

	blk := types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "plan-web", Name: builtin.PlanNextToolName,
		Input: json.RawMessage(`{"nodes":[{"id":"web","action":"WebSearch","literal_args":{"query":"x"}}]}`),
	}
	st, msg := e.edgPlanResult(context.Background(), blk, cwd, nil)
	if st != nil {
		t.Fatal("未注册的 WebSearch 不应通过校验")
	}
	text := ""
	for _, b := range msg.Content {
		text += b.Content
	}
	if !strings.Contains(text, "tool-profile") || !strings.Contains(text, "WebSearch") {
		t.Fatalf("拒绝提示应指向 tool-profile 而不是让模型换工具重试: %q", text)
	}

	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"reason":"validation_failed"`) || !strings.Contains(string(raw), "tool-profile") {
		t.Fatalf("审计 detail 也应带档位提示: %s", raw)
	}
}

func TestEDGRejectToolNotAllowedHint(t *testing.T) {
	cwd := t.TempDir()
	t.Setenv("CLAUDE_GO_EDG_AUDIT", filepath.Join(t.TempDir(), "audit.jsonl"))
	e := edgTestEngine(t, cwd)

	blk := types.ContentBlock{
		Type: types.ContentBlockToolUse, ID: "plan-bash", Name: builtin.PlanNextToolName,
		Input: json.RawMessage(`{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}}]}`),
	}
	runAllow := map[string]bool{"Read": true}
	st, msg := e.edgPlanResult(context.Background(), blk, cwd, runAllow)
	if st != nil {
		t.Fatal("白名单外的 Bash 不应通过校验")
	}
	text := ""
	for _, b := range msg.Content {
		text += b.Content
	}
	if !strings.Contains(text, "白名单") {
		t.Fatalf("白名单拒绝应明确指向白名单: %q", text)
	}
}

func TestEDGAuditOpenGraphOnEnd(t *testing.T) {
	cwd := t.TempDir()
	audit := filepath.Join(t.TempDir(), "audit.jsonl")
	t.Setenv("CLAUDE_GO_EDG_AUDIT", audit)
	e := edgTestEngine(t, cwd)
	st := edgPlan(t, e, cwd, `{"nodes":[{"id":"a","action":"Bash","literal_args":{"command":"ls"}}]}`)

	e.edgAuditOpenGraphOnEnd(context.Background(), st)
	raw, err := os.ReadFile(audit)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), `"event":"abstained"`) ||
		!strings.Contains(string(raw), `"reason":"run_ended_without_match"`) {
		t.Fatalf("接受但未 armed 的图在 run 结束时应写 abstained: %s", raw)
	}

	// 已 armed 的图不属于 accepted→armed 缺口, 不得重复记 abstained。
	before := strings.Count(string(raw), `"event":"abstained"`)
	st.Armed = true
	e.edgAuditOpenGraphOnEnd(context.Background(), st)
	raw2, _ := os.ReadFile(audit)
	if strings.Count(string(raw2), `"event":"abstained"`) != before {
		t.Fatal("已 armed 的图不应写 abstained")
	}
}

func TestEDGLifecycleCarriesFixtureTag(t *testing.T) {
	t.Setenv("CLAUDE_GO_EDG_FIXTURE", "selftest")
	e := edgTestEngine(t, t.TempDir())
	cert := e.edgLifecycle(context.Background(), nil, "submitted", "", "")
	if cert.Fixture != "selftest" {
		t.Fatalf("fixture 标签应来自 CLAUDE_GO_EDG_FIXTURE, got %q", cert.Fixture)
	}
}
