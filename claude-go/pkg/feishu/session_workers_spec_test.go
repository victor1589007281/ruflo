package feishu

import (
	"context"
	"testing"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/sessionworker"
)

func TestSessionWorkerNewRuntimeInheritsParentSpec(t *testing.T) {
	sm := &SessionManager{}
	parent := sessionapi.Spec{
		ID:             "parent-sess",
		Cwd:            "/tmp/parent-ws",
		ModelAlias:     "kimi:k3.2-flash",
		ToolProfile:    "coding",
		PermissionMode: "bypass",
		SystemPrompt:   "persona",
		AllowedTools:   sessionapi.ToolsAllow("Bash", "Read"),
	}
	// specFor 先查 workerSpecs 再查 specs, 用 workerSpecs 注入父身份即可测继承逻辑。
	sm.workerSpecs.Store("parent-sess", parent)

	f := NewSessionWorkerRuntimeFactory(sm)
	if _, err := f.NewRuntime(context.Background(), sessionworker.WorkerMeta{
		SessionID: "parent-sess", WorkerID: "w1",
	}); err != nil {
		t.Fatal(err)
	}
	got, ok := sm.specFor(WorkerChatID("parent-sess", "w1"))
	if !ok {
		t.Fatal("workerSpec 未登记")
	}
	if got.ID != WorkerChatID("parent-sess", "w1") || got.Cwd != parent.Cwd ||
		got.ModelAlias != parent.ModelAlias || got.ToolProfile != parent.ToolProfile ||
		got.PermissionMode != parent.PermissionMode || got.SystemPrompt != parent.SystemPrompt {
		t.Fatalf("worker 未完整继承父 Spec: %+v", got)
	}
	if got.AllowedTools == nil || len(*got.AllowedTools) != 2 {
		t.Fatalf("AllowedTools 未继承: %+v", got.AllowedTools)
	}

	// worktree 与 per-message modelAlias 覆盖父值
	if _, err := f.NewRuntime(context.Background(), sessionworker.WorkerMeta{
		SessionID: "parent-sess", WorkerID: "w2",
		WorktreePath: "/tmp/wt-w2", ModelAlias: "other:model",
	}); err != nil {
		t.Fatal(err)
	}
	got2, _ := sm.specFor(WorkerChatID("parent-sess", "w2"))
	if got2.Cwd != "/tmp/wt-w2" || got2.ModelAlias != "other:model" || got2.PermissionMode != "bypass" {
		t.Fatalf("worktree/modelAlias 覆盖异常: %+v", got2)
	}
}
