package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
)

func TestTurnConfigToolFieldsSyncSpecAndPendingBoundary(t *testing.T) {
	host := newWP3FakeHost()
	tc, store, bus, stub := wp3NewController(t, "sess_tool_wp3", func(d *TurnDeps) {
		d.Host = host
	})
	allowed := []string{" WebSearch ", "WebFetch", "WebSearch"}
	cfg := SessionConfig{
		Model:        "m1",
		Cwd:          "/tmp",
		PermMode:     "default",
		ToolProfile:  "research",
		AllowedTools: &allowed,
		AgentName:    "research-scout",
	}
	if err := tc.Ensure(context.Background(), cfg); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	sp, err := host.Get("sess_tool_wp3")
	if err != nil {
		t.Fatalf("host.Get: %v", err)
	}
	if sp.ToolProfile != "research" || sp.AgentName != "research-scout" {
		t.Fatalf("spec tool fields = %+v", sp)
	}
	if sp.AllowedTools == nil || len(*sp.AllowedTools) != 2 || (*sp.AllowedTools)[0] != "WebSearch" || (*sp.AllowedTools)[1] != "WebFetch" {
		t.Fatalf("spec.AllowedTools = %#v", sp.AllowedTools)
	}

	// 空闲热更新工具字段：同步镜像到持久化 Spec。
	nextAllowed := []string{"Read", "Glob"}
	res, err := tc.UpdateConfig(context.Background(), ConfigPatch{
		ToolProfile:  wp3StrPtr("analysis"),
		AllowedTools: &nextAllowed,
		AgentName:    wp3StrPtr("analyst"),
	})
	if err != nil || !res.Applied || res.Pending {
		t.Fatalf("UpdateConfig tool fields: %+v err=%v", res, err)
	}
	sp, _ = host.Get("sess_tool_wp3")
	if sp.ToolProfile != "analysis" || sp.AgentName != "analyst" || sp.AllowedTools == nil || len(*sp.AllowedTools) != 2 || (*sp.AllowedTools)[0] != "Read" {
		t.Fatalf("spec after idle tool update = %+v", sp)
	}

	// 非法 toolProfile 拒绝。
	if _, err := tc.UpdateConfig(context.Background(), ConfigPatch{ToolProfile: wp3StrPtr("bogus")}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("invalid toolProfile err = %v, want ErrInvalidInput", err)
	}

	// 忙时写入 PendingConfig，回合边界应用后再同步 Spec。
	gate := make(chan struct{})
	stub.setRunFn(func(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
		res, _ := wp3RunViaReserveHook(ctx, "run-tool-cfg", TurnRunResult{})
		<-gate
		return res, nil
	})
	if _, err := tc.PostMessage(context.Background(), "busy turn", "", nil, nil); err != nil {
		t.Fatal(err)
	}
	wp3WaitFor(t, 3*time.Second, "busy turn running", func() bool { return bus.countType(MsgTurnStart) >= 1 })
	pendingAllowed := []string{"WebFetch"}
	pres, err := tc.UpdateConfig(context.Background(), ConfigPatch{
		ToolProfile:  wp3StrPtr("research"),
		AllowedTools: &pendingAllowed,
		AgentName:    wp3StrPtr("research-scout"),
	})
	if err != nil || pres.Applied || !pres.Pending {
		t.Fatalf("busy tool UpdateConfig: %+v err=%v", pres, err)
	}
	st, _ := store.Load()
	if st.PendingConfig == nil || st.PendingConfig.ToolProfile != "research" {
		t.Fatalf("PendingConfig tool fields not persisted: %+v", st.PendingConfig)
	}
	close(gate)
	wp3WaitFor(t, 5*time.Second, "pending tool fields applied to spec", func() bool {
		s, err := host.Get("sess_tool_wp3")
		if err != nil || s.ToolProfile != "research" || s.AgentName != "research-scout" {
			return false
		}
		return s.AllowedTools != nil && len(*s.AllowedTools) == 1 && (*s.AllowedTools)[0] == "WebFetch"
	})
}

func TestConfigPatchToolFieldsJSONAndHTTPPatchEmpty(t *testing.T) {
	var p ConfigPatch
	if err := json.Unmarshal([]byte(`{"toolProfile":"research","allowedTools":["WebSearch","WebFetch"],"agentName":"research-scout"}`), &p); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if httpPatchEmpty(p) {
		t.Fatal("tool fields must not be considered an empty patch")
	}
	if p.ToolProfile == nil || *p.ToolProfile != "research" || p.AgentName == nil || *p.AgentName != "research-scout" {
		t.Fatalf("decoded patch = %+v", p)
	}
	if p.AllowedTools == nil || len(*p.AllowedTools) != 2 {
		t.Fatalf("decoded allowedTools = %#v", p.AllowedTools)
	}
	if !httpPatchEmpty(ConfigPatch{}) {
		t.Fatal("zero patch should be empty")
	}
	// 显式空数组 = 清空白名单（回落 profile 全量工具 -> Spec.AllowedTools=nil），
	// 不能落成 sessionapi 的 &[]（禁用全部工具）。
	sp := sessionapi.Spec{ToolProfile: "coding"}
	initial := []string{"WebSearch"}
	applyRCToolConfigToSpec(&sp, SessionConfig{AllowedTools: &initial})
	if sp.AllowedTools == nil || len(*sp.AllowedTools) != 1 {
		t.Fatalf("initial allowlist not applied: %#v", sp.AllowedTools)
	}
	empty := []string{}
	applyRCToolConfigToSpec(&sp, SessionConfig{AllowedTools: &empty})
	if sp.AllowedTools != nil {
		t.Fatalf("explicit empty allowlist should clear to nil, got %#v", sp.AllowedTools)
	}
	// nil 指针 = 不覆盖：已有白名单保持不变。
	applyRCToolConfigToSpec(&sp, SessionConfig{AllowedTools: &initial})
	if changed := applyRCToolConfigToSpec(&sp, SessionConfig{}); changed || sp.AllowedTools == nil || len(*sp.AllowedTools) != 1 {
		t.Fatalf("nil allowedTools must preserve existing spec allowlist: changed=%v %#v", changed, sp.AllowedTools)
	}
}

func TestDetachedProxySetToolConfig(t *testing.T) {
	p := detachedNewProxy(RunnerDeps{}, SessionConfig{Model: "m"}, "native-detached")
	allowed := []string{"WebSearch"}
	p.SetToolConfig("research", &allowed, " research-scout ")
	allowed[0] = "mutated"
	cfg := p.currentConfig()
	if cfg.ToolProfile != "research" || cfg.AgentName != "research-scout" {
		t.Fatalf("tool config not applied: %+v", cfg)
	}
	if cfg.AllowedTools == nil || len(*cfg.AllowedTools) != 1 || (*cfg.AllowedTools)[0] != "WebSearch" {
		t.Fatalf("allowedTools not deep-copied: %#v", cfg.AllowedTools)
	}
}
