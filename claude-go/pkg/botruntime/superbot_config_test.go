package botruntime

import (
	"context"
	"errors"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestSuperBotConfigResolutionAndPersistence(t *testing.T) {
	ctx := context.Background()
	st := openTestStore(t)
	rt, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir(), ModelAlias: "env:model"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { rt.Stop() })

	cfg, err := rt.GetSuperBotConfig(ctx)
	if err != nil {
		t.Fatalf("GetSuperBotConfig initial: %v", err)
	}
	if cfg.ModelAlias != "" || cfg.EffectiveModelAlias != "env:model" || cfg.DefaultModelAlias != "env:model" || cfg.Source != "default" {
		t.Fatalf("初始配置应继承 BOT_DEFAULT_MODEL: %+v", cfg)
	}

	cfg, err = rt.SetSuperBotConfig(ctx, " opencode:deepseek-v4.1-flash ")
	if err != nil {
		t.Fatalf("SetSuperBotConfig override: %v", err)
	}
	if cfg.ModelAlias != "opencode:deepseek-v4.1-flash" || cfg.EffectiveModelAlias != "opencode:deepseek-v4.1-flash" || cfg.Source != "override" || cfg.UpdatedAt == "" {
		t.Fatalf("覆盖配置快照不符: %+v", cfg)
	}

	// 新 Runtime 实例（模拟进程重启）应读取到同一持久化覆盖。
	rt2, err := New(st, newFakeExecutor(), Config{Cwd: t.TempDir(), ModelAlias: "env:other"})
	if err != nil {
		t.Fatalf("New second: %v", err)
	}
	t.Cleanup(func() { rt2.Stop() })
	reloaded, err := rt2.GetSuperBotConfig(ctx)
	if err != nil {
		t.Fatalf("GetSuperBotConfig reload: %v", err)
	}
	if reloaded.ModelAlias != "opencode:deepseek-v4.1-flash" || reloaded.EffectiveModelAlias != "opencode:deepseek-v4.1-flash" || reloaded.DefaultModelAlias != "env:other" || reloaded.Source != "override" {
		t.Fatalf("重启后覆盖值应优先于环境默认: %+v", reloaded)
	}

	// 传空串清空覆盖，恢复继承当前默认。
	cleared, err := rt2.SetSuperBotConfig(ctx, "   ")
	if err != nil {
		t.Fatalf("SetSuperBotConfig clear: %v", err)
	}
	if cleared.ModelAlias != "" || cleared.EffectiveModelAlias != "env:other" || cleared.Source != "default" {
		t.Fatalf("清空覆盖后应继承默认模型: %+v", cleared)
	}

	for _, bad := range []string{"bad model", "line\nbreak", string(make([]byte, 200))} {
		if _, err := rt.SetSuperBotConfig(ctx, bad); !errors.Is(err, botcontract.ErrInvalidInput) {
			t.Fatalf("非法 modelAlias %q 应返回 ErrInvalidInput，实际 %v", bad, err)
		}
	}
}

func TestSuperBotConfigDefaultFallbackAndSpec(t *testing.T) {
	ctx := context.Background()
	rt := &Runtime{}
	if got := rt.defaultSuperBotModelAlias(); got != botcontract.DefaultModelAlias {
		t.Fatalf("空 Runtime 默认模型应为代码默认值: %q", got)
	}
	if spec := rt.buildSuperBotSpec(""); spec.ModelAlias != botcontract.DefaultModelAlias {
		t.Fatalf("buildSuperBotSpec 默认应为代码默认模型: %q", spec.ModelAlias)
	}

	st := openTestStore(t)
	fx := newFakeExecutor()
	live, err := New(st, fx, Config{Cwd: t.TempDir(), ModelAlias: "base:model"})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { live.Stop() })
	if _, err := live.SetSuperBotConfig(ctx, "override:model"); err != nil {
		t.Fatalf("Set override: %v", err)
	}
	if _, _, _, err := live.RunSuperBotTurn(ctx, "u_cfg", "你好", nil); err != nil {
		t.Fatalf("RunSuperBotTurn: %v", err)
	}
	spec, err := fx.Get(ctx, botcontract.SuperBotSessionID)
	if err != nil {
		t.Fatalf("Get spec: %v", err)
	}
	if spec.ModelAlias != "override:model" {
		t.Fatalf("Super Bot 会话 Spec 应使用持久化覆盖模型，实际 %q", spec.ModelAlias)
	}
	sbRuns, err := st.ListRuns(ctx, "u_cfg", botcontract.SuperBotSubjectKey, nil, 5)
	if err != nil || len(sbRuns) == 0 {
		t.Fatalf("ListRuns: %v %+v", err, sbRuns)
	}
	if sbRuns[0].ModelAlias != "override:model" {
		t.Fatalf("Super Bot run 应记录实际使用模型，实际 %q", sbRuns[0].ModelAlias)
	}

	// 清空覆盖后，下一轮应将既有会话 Spec 模板漂移更新回继承默认模型。
	if _, err := live.SetSuperBotConfig(ctx, ""); err != nil {
		t.Fatalf("clear override: %v", err)
	}
	if _, _, _, err := live.RunSuperBotTurn(ctx, "u_cfg", "再来一轮", nil); err != nil {
		t.Fatalf("RunSuperBotTurn after clear: %v", err)
	}
	spec, err = fx.Get(ctx, botcontract.SuperBotSessionID)
	if err != nil {
		t.Fatalf("Get spec after clear: %v", err)
	}
	if spec.ModelAlias != "base:model" {
		t.Fatalf("清空覆盖后下一轮应恢复默认模型，实际 %q", spec.ModelAlias)
	}
	sbRuns, err = st.ListRuns(ctx, "u_cfg", botcontract.SuperBotSubjectKey, nil, 5)
	if err != nil || len(sbRuns) == 0 {
		t.Fatalf("ListRuns after clear: %v %+v", err, sbRuns)
	}
	if sbRuns[0].ModelAlias != "base:model" {
		t.Fatalf("清空后新一轮 run 应记录默认模型，实际 %q", sbRuns[0].ModelAlias)
	}
}
