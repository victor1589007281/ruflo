package worker

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/agent"
	"github.com/anthropic/claude-go/pkg/agent/modelconfig"
	"github.com/anthropic/claude-go/pkg/trace"
)

// recordRuntime 记录收到的任务与 ctx, 用于断言"节点声明有没有跨层传下去"。
type recordRuntime struct {
	name  string
	caps  agent.RuntimeCaps
	out   string
	err   error
	tasks []agent.RuntimeNodeTask
	hints []agent.NodeExecHints
	tools []*agent.StageTools
	ids   []trace.IDs
	cfgs  []modelconfig.ResolvedConfig
}

func (r *recordRuntime) Name() string                    { return r.name }
func (r *recordRuntime) Capabilities() agent.RuntimeCaps { return r.caps }
func (r *recordRuntime) Cancel(string, string) error     { return nil }
func (r *recordRuntime) Execute(ctx context.Context, task agent.RuntimeNodeTask) (<-chan agent.NodeEvent, error) {
	r.tasks = append(r.tasks, task)
	r.hints = append(r.hints, agent.NodeExecHintsFromContext(ctx))
	r.tools = append(r.tools, agent.StageToolsFromContext(ctx))
	r.ids = append(r.ids, trace.From(ctx))
	r.cfgs = append(r.cfgs, recordModelConfig(ctx))
	ch := make(chan agent.NodeEvent, 2)
	if r.err != nil {
		ch <- agent.NodeEvent{Kind: agent.NodeEventFailed, Err: r.err.Error()}
	} else {
		ch <- agent.NodeEvent{Kind: agent.NodeEventDone, Output: r.out}
	}
	close(ch)
	return ch, nil
}

// recordModelConfig 只取断言需要的非敏感字段, 不在失败输出里打印完整配置。
func recordModelConfig(ctx context.Context) modelconfig.ResolvedConfig {
	mc, _ := ctx.Value(agent.ModelConfigKey{}).(modelconfig.ResolvedConfig)
	mc.APIKey = ""
	mc.FallbackAPIKey = ""
	return mc
}

func TestRuntimeFactory_模型别名创建时捕获并下传(t *testing.T) {
	rec := &recordRuntime{name: "remote-w1", caps: agent.RuntimeCaps{}, out: "ok"}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)
	createCtx := context.WithValue(context.Background(), agent.ModelConfigKey{}, modelconfig.ResolvedConfig{
		Alias: "opencode:hungerg-free", ProviderName: "hungerg-free",
	})
	runner, err := RuntimeFactory(reg, nil, nil)(createCtx, "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	// 执行 ctx 是干净的: 模型选择必须像 hints 一样在创建时捕获。
	if _, err := runner.Execute(context.Background(), "干活"); err != nil {
		t.Fatal(err)
	}
	if got := rec.tasks[0].ModelAlias; got != "opencode:hungerg-free" {
		t.Fatalf("模型别名未下传: %q", got)
	}
	if len(rec.cfgs) != 1 || rec.cfgs[0].Alias != "" {
		t.Fatalf("RuntimeNodeTask.ModelAlias 不能冒充 ResolvedConfig: %+v", rec.cfgs)
	}
}

// 精确工具名单必须跨 runtime 边界保留, 且显式空白名单不能被 JSON/传输吞掉。
// 否则只声明 profile 的远程阶段会拿到整个 coding 工具面, 连带拿到 Bash 和索引写工具。
func TestRuntimeFactory_工具名单创建时捕获并回填ctx(t *testing.T) {
	rec := &recordRuntime{name: "remote-w1", caps: agent.RuntimeCaps{Bash: true}, out: "ok"}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)
	allow := []string{"Read", "Write", "code_intel_query"}
	deny := []string{"Bash"}
	ctx := agent.WithStageTools(context.Background(), &agent.StageTools{
		Profile: agent.ProfileCoding, Allow: &allow, Deny: deny,
	})
	runner, err := RuntimeFactory(reg, &agent.Placement{}, nil)(ctx, "poster-intake", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(context.Background(), "干活"); err != nil {
		t.Fatal(err)
	}
	if got := rec.tools[0]; got == nil || got.Allow == nil || len(*got.Allow) != 3 ||
		(*got.Allow)[0] != "Read" || len(got.Deny) != 1 || got.Deny[0] != "Bash" {
		t.Fatalf("工具名单未回填 ctx: %+v", got)
	}
	// 画像必须与名单一起过边界。漏掉它的后果不是"少一个字段": 宿主会退回角色名
	// 推断 (planning-architect→coding), WebSearch/WebFetch 从工具表消失。
	if got := rec.tasks[0].ToolProfile; got != agent.ProfileCoding {
		t.Fatalf("阶段画像未下传: %q", got)
	}
	if got := rec.tools[0]; got.Profile != agent.ProfileCoding {
		t.Fatalf("阶段画像未回填 ctx: %+v", got)
	}

	// 修改创建时的切片不应串改 runner 已捕获的声明。
	allow[0] = "Bash"
	deny[0] = "Read"
	if (*rec.tools[0].Allow)[0] != "Read" || rec.tools[0].Deny[0] != "Bash" {
		t.Fatal("runner 与调用方共享了工具名单底层数组")
	}

	empty := []string{}
	runner2, err := RuntimeFactory(reg, nil, nil)(
		agent.WithStageTools(context.Background(), &agent.StageTools{Allow: &empty}), "poster", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner2.Execute(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
	if got := rec.tools[1]; got == nil || got.Allow == nil || len(*got.Allow) != 0 {
		t.Fatalf("显式空白名单被吞掉: %+v", got)
	}

	// 只声明画像、不声明名单的阶段也必须跨边界 (planning-forge 的 analysis 阶段
	// 就是这种形状)。修复前这里被空 hints.ToolProfile 覆盖成 "", 名单为 nil,
	// 宿主于是按角色名推断成 coding。
	runner3, err := RuntimeFactory(reg, nil, nil)(
		agent.WithStageTools(context.Background(), &agent.StageTools{Profile: agent.ProfileAnalysis}),
		"planning-architect", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner3.Execute(context.Background(), "调研"); err != nil {
		t.Fatal(err)
	}
	if got := rec.tasks[2].ToolProfile; got != agent.ProfileAnalysis {
		t.Fatalf("只声明画像时未下传: %q", got)
	}
	if got := rec.tools[2]; got == nil || got.Profile != agent.ProfileAnalysis {
		t.Fatalf("只声明画像时未回填 ctx: %+v", got)
	}
}

// 节点级 tool_profile 压过阶段声明 (与宿主 stageConstraints 同序): 任务字段与
// 回填 ctx 都只能是覆盖后的值, 否则本地/远程两条路会跑出不同的工具面。
func TestRuntimeFactory_节点画像覆盖阶段画像(t *testing.T) {
	rec := &recordRuntime{name: "w1", caps: agent.RuntimeCaps{Bash: true}, out: "ok"}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)

	ctx := agent.WithStageTools(context.Background(), &agent.StageTools{Profile: agent.ProfileAnalysis})
	ctx = agent.WithNodeExecHints(ctx, agent.NodeExecHints{Node: "impl", ToolProfile: agent.ProfileCoding})
	runner, err := RuntimeFactory(reg, nil, nil)(ctx, "planning-architect", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(context.Background(), "实现"); err != nil {
		t.Fatal(err)
	}
	if got := rec.tasks[0].ToolProfile; got != agent.ProfileCoding {
		t.Fatalf("节点画像应压过阶段画像, got %q", got)
	}
	if got := rec.tools[0]; got == nil || got.Profile != agent.ProfileCoding {
		t.Fatalf("回填 ctx 应是覆盖后的画像: %+v", got)
	}
}

// 放置求解失败必须失败, 不许回落到"随便找个能跑的"——声明了 gpu/browser 的节点
// 落在没有该能力的机器上会产出假货。
func TestRuntimeFactory_放置无解必须失败(t *testing.T) {
	reg := agent.NewRuntimeRegistry()
	reg.Register(&recordRuntime{name: "local-a", caps: agent.RuntimeCaps{}}, 0)
	f := RuntimeFactory(reg, &agent.Placement{Require: []string{"gpu"}}, nil)
	runner, err := f(context.Background(), "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := runner.Execute(context.Background(), "写代码")
	if err == nil || !errors.Is(err, agent.ErrNoRuntime) {
		t.Fatalf("期望 ErrNoRuntime, 实得 out=%q err=%v", out, err)
	}
	if !strings.Contains(err.Error(), "gpu") {
		t.Errorf("错误信息应带上未满足的约束: %v", err)
	}
	// 未注入注册表时也必须报错而不是空跑。
	if _, err := RuntimeFactory(nil, nil, nil)(context.Background(), "coder", ""); err == nil {
		t.Error("未注入 RuntimeRegistry 应报错")
	}
}

// 节点声明 (tool_profile/max_turns) 与 trace 四元组必须一路传到 RuntimeNodeTask:
// 远程 worker 只能靠任务字段知道这些, 丢了就等于工具画像静默失效。
func TestRuntimeFactory_节点声明与trace下传(t *testing.T) {
	rec := &recordRuntime{name: "remote-w1", caps: agent.RuntimeCaps{Bash: true}, out: "ok"}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)

	// 创建时的 ctx 带 hints/trace (生产里由 stageNodeRunner + 引擎注入)。
	ctx := agent.WithNodeExecHints(context.Background(), agent.NodeExecHints{
		Node: "impl", Role: "coder", Kind: "agent", ToolProfile: "coding", MaxTurns: 42,
	})
	ctx = trace.With(ctx, trace.IDs{RunID: "run-x", NodeID: "impl"})

	f := RuntimeFactory(reg, &agent.Placement{Prefer: "remote:remote-w1"}, nil)
	runner, err := f(ctx, "coder", "系统提示词")
	if err != nil {
		t.Fatal(err)
	}
	// 执行时的 ctx 故意是干净的 —— 生产里 runAgent 换过 ctx, 声明只能来自创建时捕获。
	if out, err := runner.Execute(context.Background(), "干活"); err != nil || out != "ok" {
		t.Fatalf("out=%q err=%v", out, err)
	}
	if len(rec.tasks) != 1 {
		t.Fatalf("runtime 被调用 %d 次", len(rec.tasks))
	}
	got := rec.tasks[0]
	if got.Role != "coder" || got.UserPrompt != "干活" || got.SystemPrompt != "系统提示词" {
		t.Errorf("任务基本字段错: %+v", got)
	}
	if got.ToolProfile != "coding" || got.MaxTurns != 42 {
		t.Errorf("工具画像/轮数未下传: %+v", got)
	}
	if got.RunID != "run-x" || got.NodeID != "impl" {
		t.Errorf("trace 未下传: %+v", got)
	}
	// 本地 runtime 是从 **ctx** 读声明的 (宿主 factory 的既有契约), 所以 ctx 也必须回填。
	if rec.hints[0].ToolProfile != "coding" || rec.hints[0].MaxTurns != 42 {
		t.Errorf("hints 未回填 ctx: %+v", rec.hints[0])
	}
	if got := rec.tasks[0]; got.ToolAllow != nil || len(got.ToolDeny) != 0 {
		t.Errorf("未声明工具名单时不该凭空生成: allow=%v deny=%v", got.ToolAllow, got.ToolDeny)
	}
	if rec.ids[0].RunID != "run-x" || rec.ids[0].NodeID != "impl" {
		t.Errorf("trace 未回填 ctx: %+v", rec.ids[0])
	}
}

// 团队亲和: AffinityKey 缺省时用团队名补齐 (产码工作流靠它把同团队节点钉在同一
// 工作区)。默认策略结构体不得被就地修改 —— 它被所有节点共享。
func TestRuntimeFactory_团队亲和补全分组键(t *testing.T) {
	rec := &recordRuntime{name: "w1", caps: agent.RuntimeCaps{Bash: true}, out: "ok"}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)
	def := &agent.Placement{Affinity: "team", Prefer: "any"}

	ctx := agent.WithRunMetadata(context.Background(), agent.RunMetadata{Team: "trading-v2"})
	runner, err := RuntimeFactory(reg, def, nil)(ctx, "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	rr, ok := runner.(*runtimeRunner)
	if !ok {
		t.Fatalf("runner 类型 = %T", runner)
	}
	if p := rr.Placement(); p.AffinityKey != "trading-v2" {
		t.Errorf("AffinityKey = %q, 期望团队名", p.AffinityKey)
	}
	if def.AffinityKey != "" {
		t.Errorf("默认放置策略被就地修改了: %+v", def)
	}
	// 没有任何分组键时必须关掉亲和 —— 否则所有团队共用一条亲和记录, 反而互相钉住。
	runner2, _ := RuntimeFactory(reg, def, nil)(context.Background(), "coder", "")
	if p := runner2.(*runtimeRunner).Placement(); p.Affinity != "" {
		t.Errorf("无分组键时应关掉亲和, 实得 %+v", p)
	}
	if _, err := runner.Execute(context.Background(), "x"); err != nil {
		t.Fatal(err)
	}
}

// 默认 (未注入放置策略) 必须偏好本地: 接上 runtime 层不该改变既有部署的行为。
func TestRuntimeFactory_默认偏好本地(t *testing.T) {
	reg := agent.NewRuntimeRegistry()
	local := &recordRuntime{name: "local-session", caps: agent.RuntimeCaps{Bash: true}, out: "本地"}
	remote := &recordRuntime{name: "w1", caps: agent.RuntimeCaps{Bash: true}, out: "远程"}
	reg.Register(local, 0)
	reg.Register(remote, 0)

	runner, err := RuntimeFactory(reg, nil, nil)(context.Background(), "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	out, err := runner.Execute(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if out != "本地" {
		t.Errorf("默认应落本地 runtime, 实得产出 %q", out)
	}
	// 本地 runtime 全部下线后, 软偏好必须能落到远程 (Prefer 不是硬约束)。
	reg.Unregister("local-session")
	out2, err := runner.Execute(context.Background(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if out2 != "远程" {
		t.Errorf("本地缺席时应回落远程, 实得 %q", out2)
	}
}

// 执行失败必须原样归约成 error (CollectRuntimeOutput 的语义) 而不是空产出+nil。
func TestRuntimeFactory_失败归约为error(t *testing.T) {
	rec := &recordRuntime{name: "w1", caps: agent.RuntimeCaps{}, err: errors.New("worker 掉线")}
	reg := agent.NewRuntimeRegistry()
	reg.Register(rec, 0)
	runner, err := RuntimeFactory(reg, &agent.Placement{}, nil)(context.Background(), "coder", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Execute(context.Background(), "x"); err == nil || !strings.Contains(err.Error(), "worker 掉线") {
		t.Fatalf("期望归约为 error, 实得 %v", err)
	}
}
