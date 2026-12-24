package botruntime

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

func TestResolveRolePermModeDefaultIsBypass(t *testing.T) {
	if got := resolveRolePermMode("", false, ""); got != "bypass" {
		t.Fatalf("空 permMode 默认应为 bypass（避免 dontAsk 拒 Bash 并自锁），got %q", got)
	}
	if got := resolveRolePermMode("dontAsk", false, "bypass"); got != "dontAsk" {
		t.Fatalf("显式 dontAsk 应保留，got %q", got)
	}
	if got := resolveRolePermMode("", false, "default"); got != "default" {
		t.Fatalf("显式 cfgPerm 应优先，got %q", got)
	}
}

func TestUpdateRoleConfigPatchesPermModeAndReturnsDTO(t *testing.T) {
	rt, st := newTestRuntimeWithCfg(t, Config{})
	ctx := context.Background()
	uid := "u_role_patch"
	seedRoleSubject(t, st, uid, "bot_spec_x", "根因诊断官", botcontract.KindBot, "sess-1")
	if err := rt.upsertRoleMeta(ctx, roleMetaRow{UserID: uid, SubjectKey: "bot_spec_x", PermMode: "dontAsk", ExecutorType: "claude_native"}); err != nil {
		t.Fatal(err)
	}

	pm := "bypass"
	ts := 900
	dto, err := rt.UpdateRoleConfig(ctx, uid, "bot_spec_x", botcontract.RoleConfigPatch{PermMode: &pm, TimeoutSec: &ts})
	if err != nil || dto == nil {
		t.Fatalf("UpdateRoleConfig failed: dto=%v err=%v", dto, err)
	}
	if dto.PermMode != "bypass" || dto.TimeoutSec != 900 || dto.Name != "根因诊断官" {
		t.Fatalf("返回的 RoleDTO 字段不符预期: %+v", dto)
	}
	m, err := rt.loadRoleMeta(ctx, uid, "bot_spec_x")
	if err != nil || m == nil || m.PermMode != "bypass" || m.TimeoutSec != 900 {
		t.Fatalf("持久化 bot_role_meta 未更新: %+v err=%v", m, err)
	}

	bad := "nonsense"
	if _, err := rt.UpdateRoleConfig(ctx, uid, "bot_spec_x", botcontract.RoleConfigPatch{PermMode: &bad}); err == nil {
		t.Fatalf("非法 permMode 应报错")
	}
}
