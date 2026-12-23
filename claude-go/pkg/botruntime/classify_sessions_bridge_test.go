package botruntime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/tool/builtin"
)

func TestClassifySessionsBridgeAndToolRegistration(t *testing.T) {
	var calls atomic.Int32
	var lastBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/webapp-sessions/classify" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("X-Webapp-Service-Token") != "tok-r1" {
			t.Errorf("bad service token header")
		}
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &lastBody)
		calls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"ownerId":"u1","dryRun":true,"scope":"unfiled","totalCandidates":3,"proposedCount":1,"unassignedCount":2,"appliedCount":0,"proposed":[{"sessionId":"s-bot","title":"bot 调度修复","fromFolderId":null,"toFolderId":"f1","toFolderName":"bot","isNewFolder":false,"score":0.71,"confidence":"high","matchedTerms":["bot"],"reason":"命中关键词：bot"}],"unassigned":[],"createdFolders":[],"folderSummary":[{"id":"f1","name":"bot","existingCount":2,"addingCount":1}]}`))
	}))
	defer srv.Close()

	st := openTestStore(t)
	localFake := newFakeExecutor()
	r, err := New(st, localFake, Config{
		ModelAlias:          "kimi:k3.2-flash",
		Cwd:                 t.TempDir(),
		WebappSessionClient: sessionapi.NewWebappSessionClientWith(srv.URL, "tok-r1", nil),
	})
	if err != nil {
		t.Fatal(err)
	}
	r.rememberSession("sess-classify-1", "u1", "", "subj_1")

	// 1) superBotAllowedTools 与 buildSuperBotSpec 都包含新工具
	foundAllowed := false
	for _, name := range superBotAllowedTools {
		if name == builtin.BotToolClassifySessions {
			foundAllowed = true
		}
	}
	if !foundAllowed {
		t.Fatalf("superBotAllowedTools missing %s", builtin.BotToolClassifySessions)
	}
	spec := r.buildSuperBotSpec("")
	allowedPtr := spec.AllowedTools
	if allowedPtr == nil {
		t.Fatal("spec.AllowedTools nil")
	}
	foundSpec := false
	for _, name := range *allowedPtr {
		if name == "bot_classify_sessions" {
			foundSpec = true
		}
	}
	if !foundSpec || !strings.Contains(spec.SystemPrompt, "bot_classify_sessions") {
		t.Fatalf("super bot spec missing bot_classify_sessions tool or prompt")
	}

	// 2) 注册进 registry 后经 Tool.Call 路由回 HandleBotTool
	reg := tool.NewRegistry()
	builtin.RegisterBaseTools(reg, nil)
	tl, ok := reg.Get(builtin.BotToolClassifySessions)
	if !ok {
		t.Fatalf("builtin registry missing %s", builtin.BotToolClassifySessions)
	}
	builtin.SetBotBridgeHandler(r)
	defer builtin.SetBotBridgeHandler(nil)

	// 默认 dryRun 不传 → 服务端收到 dryRun=true（预览优先，防误写）
	res, err := tl.Call(context.Background(), json.RawMessage(`{"scope":"unfiled"}`), &tool.ToolContext{SessionID: "sess-classify-1"})
	if err != nil || res.IsError {
		t.Fatalf("tool call failed: err=%v res=%+v", err, res)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 HTTP call, got %d", calls.Load())
	}
	if lastBody["ownerId"] != "u1" || lastBody["dryRun"] != true || lastBody["scope"] != "unfiled" {
		t.Fatalf("unexpected request body: %+v", lastBody)
	}
	var parsed map[string]any
	if err := json.Unmarshal([]byte(res.Content), &parsed); err != nil {
		t.Fatalf("bad tool output JSON: %v", err)
	}
	if parsed["proposedCount"] != float64(1) || parsed["dryRun"] != true {
		t.Fatalf("unexpected parsed output: %+v", parsed)
	}
	if note, _ := parsed["note"].(string); !strings.Contains(note, "预览") {
		t.Fatalf("dryRun note missing preview hint: %+v", parsed)
	}

	// dryRun=false + allowCreateFolders + sessionIds 透传
	_, err = r.HandleBotTool(context.Background(), "sess-classify-1", "bot_classify_sessions",
		json.RawMessage(`{"scope":"all","dryRun":false,"allowCreateFolders":true,"maxAssign":600,"sessionIds":["s1","s2"]}`))
	if err != nil {
		t.Fatalf("write call failed: %v", err)
	}
	if lastBody["dryRun"] != false || lastBody["allowCreateFolders"] != true || lastBody["maxAssign"] != float64(500) {
		t.Fatalf("write args not passed through: %+v", lastBody)
	}
	ids, _ := lastBody["sessionIds"].([]any)
	if len(ids) != 2 || ids[0] != "s1" {
		t.Fatalf("sessionIds not passed through: %+v", lastBody)
	}
}
