package worker

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	cgtrace "github.com/anthropic/claude-go/pkg/trace"
)

// 会话身份必须能完整穿过控制面 → worker 的进程边界。
//
// 这条链断在哪都**不报错**: 任务照跑、产出照出, 只是对端出站请求少一个
// X-Claude-Code-Session-Id, 上游 opencode 于是按兜底分片, 提示缓存恒不命中。
// 唯一的观测口径是 llm.jsonl 的 cache_read —— 等到账上看见已经晚了。
// 所以在这里钉住每一跳。
func TestSessionPassthrough_会话身份穿过任务边界(t *testing.T) {
	const sid = "if-jd-analysis-abc123def456"

	// 出发: 控制面按业务键把会话身份挂上 ctx。
	ctx := cgtrace.With(context.Background(), cgtrace.IDs{
		RunID: "run-team-1", NodeID: "jd-profile-analyst", SessionID: sid,
	})
	if got := cgtrace.From(ctx).SessionID; got != sid {
		t.Fatalf("ctx 里会话身份就没挂上: %q", got)
	}

	// 第一跳: 编解码往返。会话身份是**新增字段**, 最容易在 JSON tag 上丢。
	payload, err := EncodeStageTask(StageTask{
		RunID: "run-team-1", NodeID: "jd-profile-analyst", SessionID: sid,
		Role: "coder", UserPrompt: "x",
	})
	if err != nil {
		t.Fatalf("编码失败: %v", err)
	}
	st, err := DecodeStageTask(payload)
	if err != nil {
		t.Fatalf("解码失败: %v", err)
	}
	if st.SessionID != sid {
		t.Fatalf("会话身份在载荷往返中丢了: 期望 %q 实际 %q", sid, st.SessionID)
	}

	// 第二跳: 载荷 → 执行体任务。
	if got := st.ToRuntimeTask().SessionID; got != sid {
		t.Fatalf("会话身份在 ToRuntimeTask 中丢了: %q", got)
	}

	// 第三跳: worker 侧用它重建 ctx —— 这是远程进程里唯一的复原点,
	// 复原不出来后面整条链都是白发。
	wctx := cgtrace.With(context.Background(), cgtrace.IDs{
		RunID: st.RunID, NodeID: st.NodeID, SessionID: st.SessionID,
	})
	ids := cgtrace.From(wctx)
	if ids.SessionID != sid {
		t.Fatalf("worker 侧 ctx 复原丢了会话身份: %q", ids.SessionID)
	}
	// RunID 必须同时还在: 会话身份是**额外**带的, 不是把 RunID 顶掉。
	// 顶掉了奖励归因就错账, 而账错得静悄悄。
	if ids.RunID != "run-team-1" {
		t.Fatalf("RunID 被会话身份挤掉了: %q", ids.RunID)
	}
}

func TestModelAliasPassthrough_队列与执行上下文都不丢(t *testing.T) {
	t.Setenv("CLAUDE_GO_LLM_GATEWAY", "")
	const alias = "opencode:hungerg-free"
	payload, err := EncodeStageTask(StageTask{
		RunID: "r", NodeID: "n", Role: "coder", UserPrompt: "x", ModelAlias: alias,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(payload) || !strings.Contains(string(payload), `"model_alias":"opencode:hungerg-free"`) {
		t.Fatalf("队列载荷缺少 model_alias: %s", payload)
	}
	st, err := DecodeStageTask(payload)
	if err != nil {
		t.Fatal(err)
	}
	if st.ToRuntimeTask().ModelAlias != alias {
		t.Fatalf("ToRuntimeTask 丢了模型别名: %+v", st.ToRuntimeTask())
	}

	registry := modelconfig.NewProviderRegistry()
	registry.RegisterProvider(modelconfig.ProviderConfig{
		Name: "opencode", BaseURL: "https://models.example.test/v1", APIKey: "worker-key",
		Models: map[string]modelconfig.ModelConfig{alias: {}},
	})
	w := &Worker{opt: Options{ModelResolver: modelconfig.NewConfigResolver(registry, modelconfig.GlobalConfig{}, nil)}}
	ctx := context.WithValue(context.Background(), agent.ModelConfigKey{}, w.opt.ModelResolver.ResolveRegisteredAlias(alias))
	got := ctx.Value(agent.ModelConfigKey{}).(modelconfig.ResolvedConfig)
	if got.Alias != alias || got.APIKey != "worker-key" {
		t.Fatalf("worker 未用本地目录还原模型配置: alias=%q", got.Alias)
	}
}

// 工具名单与 model_alias 同属阶段执行声明: 丢了不报错, 只会让远程节点拿到
// 更宽的工具面。这里钉住 JSON 形态、nil/空集区别和到 RuntimeNodeTask 的搬运。
func TestStageToolsPassthrough_精确名单穿过队列边界(t *testing.T) {
	allow := []string{"Read", "Write", "code_intel_query"}
	deny := []string{"Bash"}
	payload, err := EncodeStageTask(StageTask{
		RunID: "r", NodeID: "n", Role: "poster-intake", UserPrompt: "x",
		ToolProfile: agent.ProfileCoding, ToolAllow: &allow, ToolDeny: deny,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !json.Valid(payload) || !strings.Contains(string(payload), `"tool_allow":["Read","Write","code_intel_query"]`) ||
		!strings.Contains(string(payload), `"tool_deny":["Bash"]`) {
		t.Fatalf("队列载荷缺少精确工具名单: %s", payload)
	}
	st, err := DecodeStageTask(payload)
	if err != nil {
		t.Fatal(err)
	}
	rt := st.ToRuntimeTask()
	if rt.ToolAllow == nil || len(*rt.ToolAllow) != 3 || (*rt.ToolAllow)[2] != "code_intel_query" ||
		len(rt.ToolDeny) != 1 || rt.ToolDeny[0] != "Bash" {
		t.Fatalf("ToRuntimeTask 丢了工具名单: %+v", rt)
	}
	(*rt.ToolAllow)[0] = "Bash"
	if (*st.ToolAllow)[0] != "Read" {
		t.Fatal("ToRuntimeTask 与载荷共享了白名单底层数组")
	}

	emptyPayload, err := EncodeStageTask(StageTask{
		RunID: "r", NodeID: "n", Role: "poster", UserPrompt: "x", ToolAllow: &[]string{},
	})
	if err != nil {
		t.Fatal(err)
	}
	empty, err := DecodeStageTask(emptyPayload)
	if err != nil {
		t.Fatal(err)
	}
	if empty.ToolAllow == nil || len(*empty.ToolAllow) != 0 {
		t.Fatalf("显式空白名单必须保留为非 nil 空集: %+v", empty.ToolAllow)
	}

	old, err := DecodeStageTask(json.RawMessage(`{"run_id":"r","node_id":"n","role":"coder","user_prompt":"x"}`))
	if err != nil {
		t.Fatal(err)
	}
	if old.ToolAllow != nil || len(old.ToolDeny) != 0 {
		t.Fatal("老载荷不该凭空生成工具名单")
	}
}

// 缺省必须省略: 老控制面不带 session_id 时, 新 worker 解出来是空串,
// 于是退回"按 RunID 分片"的老行为 —— 升级顺序不该有硬依赖。
func TestSessionPassthrough_缺省省略且退回老行为(t *testing.T) {
	raw := json.RawMessage(`{"run_id":"r","node_id":"n","role":"coder","user_prompt":"x"}`)
	st, err := DecodeStageTask(raw)
	if err != nil {
		t.Fatalf("解老载荷失败 (老控制面 + 新 worker 的组合会整个跑不起来): %v", err)
	}
	if st.SessionID != "" {
		t.Fatalf("老载荷里没有 session_id, 解出来却是 %q", st.SessionID)
	}
	if st.ToRuntimeTask().SessionID != "" {
		t.Fatal("空会话身份不该被凭空造出来")
	}
}

// TestRecallDonePassthrough_检索标记穿过任务边界: 控制面在 executeStage 检索完
// 经验后打标记; 若这个标记丢在队列里, 远程 worker 的 sessionAgentRunner 会拿
// 组装后的整段 prompt 再检索一次 —— 那份 prompt 常有 5–11 万字符, 必然超预算
// 跳过, 只会在决策面板上记成失败（2026-12-13 实测 24h 50/113 条）。
func TestRecallDonePassthrough_检索标记穿过任务边界(t *testing.T) {
	ctx := agent.WithStageRecallDone(context.Background())
	if !agent.StageRecallDone(ctx) {
		t.Fatal("ctx 标记没挂上")
	}

	payload, err := EncodeStageTask(StageTask{
		RunID: "r", NodeID: "n", Role: "planning-architect", UserPrompt: "x",
		RecallDone: agent.StageRecallDone(ctx),
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := DecodeStageTask(payload)
	if err != nil {
		t.Fatal(err)
	}
	if !st.RecallDone {
		t.Fatal("检索标记在载荷往返中丢了")
	}
	if !st.ToRuntimeTask().RecallDone {
		t.Fatal("检索标记在 ToRuntimeTask 中丢了")
	}
}
