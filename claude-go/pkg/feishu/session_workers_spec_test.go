package feishu

import (
	"context"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/sessionworker"
	"github.com/anthropic/claude-go/pkg/types"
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

func TestParentSpecConfigChangedAndWorkerSync(t *testing.T) {
	sm := &SessionManager{}
	subFalse := false
	subTrue := true
	prev := sessionapi.Spec{
		ID: "p-sync", Cwd: "/repo", ModelAlias: "kimi", ToolProfile: "coding",
		PermissionMode: "default", SubagentApproval: &subFalse,
		AllowedTools: sessionapi.ToolsAllow("Bash"),
	}
	next := prev
	next.Name = "renamed-only"
	if parentSpecConfigChanged(prev, next) {
		t.Fatal("仅 Name 变化不应视为执行配置变更")
	}
	next.PermissionMode = "bypass"
	next.ToolProfile = "minimal"
	next.AllowedTools = sessionapi.ToolsAllow("Bash", "Read")
	next.SubagentApproval = &subTrue
	next.MaxTokens = 4096
	if !parentSpecConfigChanged(prev, next) {
		t.Fatal("权限/工具档/白名单/子代理审批变化应触发配置同步")
	}

	w1ID := WorkerChatID("p-sync", "w1")
	w2ID := WorkerChatID("p-sync", "w2")
	sm.workerSpecs.Store(w1ID, sessionapi.Spec{
		ID: w1ID, Cwd: "/repo/.worktrees/w1", ModelAlias: "kimi", PermissionMode: "default",
	})
	sm.workerSpecs.Store(w2ID, sessionapi.Spec{
		ID: w2ID, Cwd: "/repo", ModelAlias: "custom:model", PermissionMode: "default",
	})
	sm.syncWorkerSpecsForParent(next, prev, true)
	got1, _ := sm.specFor(w1ID)
	got2, _ := sm.specFor(w2ID)
	if got1.Cwd != "/repo/.worktrees/w1" {
		t.Fatalf("w1 worktree cwd 应保留: %+v", got1)
	}
	if got2.Cwd != "/repo" || got2.ModelAlias != "custom:model" || got1.ModelAlias != "kimi" {
		t.Fatalf("同模型变更下逐 worker 模型覆盖应保留: w1=%+v w2=%+v", got1, got2)
	}
	for name, got := range map[string]sessionapi.Spec{"w1": got1, "w2": got2} {
		if got.PermissionMode != "bypass" || got.ToolProfile != "minimal" ||
			got.SubagentApproval == nil || !*got.SubagentApproval ||
			got.AllowedTools == nil || len(*got.AllowedTools) != 2 || got.MaxTokens != 4096 {
			t.Fatalf("%s 未同步父配置: %+v", name, got)
		}
		if got.ID != WorkerChatID("p-sync", name) {
			t.Fatalf("%s worker id 被破坏: %q", name, got.ID)
		}
	}

	// 父模型变化时全体跟随新模型；worktree cwd 仍保留。
	next2 := next
	next2.ModelAlias = "newmodel"
	sm.syncWorkerSpecsForParent(next2, next, true)
	got1b, _ := sm.specFor(w1ID)
	got2b, _ := sm.specFor(w2ID)
	if got1b.ModelAlias != "newmodel" || got2b.ModelAlias != "newmodel" || got1b.Cwd != "/repo/.worktrees/w1" {
		t.Fatalf("父模型变更后同步异常: w1=%+v w2=%+v", got1b, got2b)
	}
}

func TestWorkerAttachmentBlocks(t *testing.T) {
	text, blocks := workerAttachmentBlocks("hello", []sessionapi.Attachment{
		{Type: "image", Name: "a.png", MimeType: "image/png", URL: "data:image/png;base64,AAA"},
		{Type: "image", Name: "b.png", MimeType: "image/png", Path: "/tmp/b.png"},
		{Type: "text", Name: "n.txt", MimeType: "text/plain", Text: "line1"},
		{Type: "file", Name: "c.pdf", MimeType: "application/pdf", Path: "/tmp/c.pdf"},
	})
	if !strings.HasPrefix(text, "hello") {
		t.Fatalf("原正文被破坏: %q", text)
	}
	for _, want := range []string{
		"[图片附件: b.png (/tmp/b.png)]",
		"[附件 n.txt]\nline1",
		"[附件引用: c.pdf (/tmp/c.pdf)]",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("附件正文缺 %q: %q", want, text)
		}
	}
	if strings.Contains(text, "a.png") {
		t.Fatalf("带 URL 的图片应走 image 块而不是文本标注: %q", text)
	}
	if len(blocks) != 1 || blocks[0].Type != types.ContentBlockImage || blocks[0].Source == nil ||
		blocks[0].Source.Type != "url" || blocks[0].Source.MediaType != "image/png" ||
		blocks[0].Source.URL != "data:image/png;base64,AAA" {
		t.Fatalf("图片多模态块不符: %+v", blocks)
	}

	// 仅路径的图片：正文附带路径标注；URL 无 mime 时默认 image/png。
	text2, blocks2 := workerAttachmentBlocks("", []sessionapi.Attachment{
		{Type: "image", Path: "/tmp/only.png"},
		{Type: "image", URL: "https://example.invalid/x.png"},
	})
	if !strings.Contains(text2, "[图片附件: /tmp/only.png]") {
		t.Fatalf("仅路径图片标注不符: %q", text2)
	}
	if len(blocks2) != 1 || blocks2[0].Source == nil || blocks2[0].Source.MediaType != "image/png" {
		t.Fatalf("无 mime 图片默认类型不符: %+v", blocks2)
	}
}
