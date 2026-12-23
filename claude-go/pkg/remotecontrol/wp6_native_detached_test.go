package remotecontrol

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/tool"
)

// wp6_native_detached_test.go — native_detached 内嵌宿主离线测试、动态 bridge Interactor 与 AllowChecker。

func TestWP6NativeDetachedHostOffline(t *testing.T) {
	sid := wp6TestSID("wp6nd")
	stateDir := t.TempDir()
	cwd := t.TempDir()

	var sseHits int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		atomic.AddInt32(&sseHits, 1)
		wp6WriteSSEText(w, []string{"native detached ", "reply ok"}, "end_turn")
	}))
	defer srv.Close()

	st := DefaultPersistedState(sid)
	st.Config = SessionConfig{Model: "wp6-sse-model", Cwd: cwd, PermMode: "default"}
	wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".state.json"), st)

	cfgPath := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{
  "ai": {"modelAlias": "wp6-cfg-alias"},
  "mcpServers": {"should-be-disabled": {"command": "/nonexistent-mcp-binary"}}
}`), 0600); err != nil {
		t.Fatal(err)
	}

	client := wp6NewSSEClient(srv.URL)
	h := detachedNewNativeHost(detachedNativeHostOpts{
		sessionID:  sid,
		stateDir:   stateDir,
		configPath: cfgPath,
		client:     client,
	})

	emits := &wp6EmitRec{}
	emitMap := func(msgType string, fields map[string]any) {
		emits.emit()(msgType, fields)
	}
	res := h.RunTurn(context.Background(), OutboxItem{
		TurnID: "t-nd-1",
		ItemID: "it-nd-1",
		Text:   "hello native detached",
	}, SessionConfig{Model: "wp6-sse-model", Cwd: cwd, PermMode: "default"}, "app-wp6", "owner-wp6", nil, nil, nil, emitMap)

	if res.Status != "completed" || res.NumTurns != 1 || res.Reply != "native detached reply ok" {
		t.Fatalf("native RunTurn result = %+v", res)
	}
	if atomic.LoadInt32(&sseHits) != 1 {
		t.Fatalf("expected exactly 1 SSE call, got %d", sseHits)
	}

	emitted := emits.snapshot()
	var joined strings.Builder
	for _, e := range emitted {
		if e.Type != MsgTextDelta {
			t.Fatalf("unexpected emit type %s (only process frames expected)", e.Type)
		}
		if e.Fields["turnId"] != "t-nd-1" {
			t.Fatalf("text_delta missing turnId: %+v", e.Fields)
		}
		s, _ := e.Fields["text"].(string)
		joined.WriteString(s)
	}
	if joined.String() != "native detached reply ok" {
		t.Fatalf("joined text_delta = %q", joined.String())
	}

	if h.botCfg == nil {
		t.Fatal("botCfg nil after init")
	}
	if h.botCfg.ModelAlias != "wp6-cfg-alias" {
		t.Fatalf("--config modelAlias not applied: got %q", h.botCfg.ModelAlias)
	}
	if h.botCfg.MCPServers != nil {
		t.Fatalf("botCfg.MCPServers must be nil in detached supervisor, got %v", h.botCfg.MCPServers)
	}
	wantStateDir := filepath.Join(stateDir, "detached-sm", sid)
	if h.botCfg.StateDir != wantStateDir {
		t.Fatalf("botCfg.StateDir = %q want %q", h.botCfg.StateDir, wantStateDir)
	}
	if fi, err := os.Stat(wantStateDir); err != nil || fi.Mode().Perm() != 0700 {
		t.Fatalf("detached StateDir mode != 0700: %v %v", fi, err)
	}
	if h.botCfg.EnableFrontierOptimizations || h.botCfg.MaxSessions != 4 {
		t.Fatalf("unexpected botCfg flags: EnableFrontierOptimizations=%v MaxSessions=%d", h.botCfg.EnableFrontierOptimizations, h.botCfg.MaxSessions)
	}

	host := h.sm.SessionHost()
	if host == nil {
		t.Fatal("SessionHost nil")
	}
	sp, err := host.Get(sid)
	if err != nil {
		t.Fatalf("SessionHost.Get(%s): %v", sid, err)
	}
	if sp.ToolProfile != "coding" {
		t.Fatalf("Spec.ToolProfile = %q, want coding", sp.ToolProfile)
	}

	// state.json 只读校验：native detached 宿主绝不能改写共享 state.json 内容（如 Busy/Runner）。
	afterB, _ := os.ReadFile(filepath.Join(stateDir, sid+".state.json"))
	var afterSt PersistedState
	_ = json.Unmarshal(afterB, &afterSt)
	if afterSt.RunnerOffset != 0 || afterSt.Busy {
		t.Fatalf("shared state.json unexpectedly mutated by native host: %+v", afterSt)
	}

	// Inject 无 steer 目标/Interrupt/Dispose 安全幂等。
	h.Inject("msg-inj", "extra context")
	h.Interrupt()
	h.Dispose(context.Background())
	h.Dispose(context.Background())

	// clientFactory 分支：CLAUDE_GO_LLM_GATEWAY 拼 /v1，返回 client 强制 Anthropic 协议与 Tag。
	t.Run("clientFactory gateway wiring", func(t *testing.T) {
		t.Setenv("CLAUDE_GO_LLM_GATEWAY", srv.URL)
		sid2 := wp6TestSID("wp6nd2")
		st2 := DefaultPersistedState(sid2)
		st2.Config = SessionConfig{Model: "wp6-sse-model", Cwd: t.TempDir(), PermMode: "default"}
		wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid2+".state.json"), st2)

		var gotBaseURL, gotAPIKey, gotModel string
		h2 := detachedNewNativeHost(detachedNativeHostOpts{
			sessionID:  sid2,
			stateDir:   stateDir,
			configPath: "",
			client:     nil,
			clientFactory: func(baseURL, apiKey, model string) *api.Client {
				gotBaseURL, gotAPIKey, gotModel = baseURL, apiKey, model
				return api.NewClient(strings.TrimSuffix(baseURL, "/v1"), apiKey, model)
			},
		})
		res2 := h2.RunTurn(context.Background(), OutboxItem{TurnID: "t-nd-fact", ItemID: "it-nd-fact", Text: "factory check"},
			SessionConfig{Model: "wp6-sse-model", Cwd: st2.Config.Cwd, PermMode: "default"}, "", "", nil, nil, nil, nil)
		if res2.Status != "completed" {
			t.Fatalf("factory RunTurn failed: %+v", res2)
		}
		if gotBaseURL != srv.URL+"/v1" {
			t.Fatalf("factory baseURL = %q, want %s/v1", gotBaseURL, srv.URL)
		}
		if gotAPIKey == "" || gotModel != "wp6-sse-model" {
			t.Fatalf("factory apiKey/model unexpected: keyEmpty=%v model=%q", gotAPIKey == "", gotModel)
		}
		if h2.client == nil || h2.client.Protocol != api.ProtocolAnthropic || h2.client.Tag != "rc-native-detached" {
			t.Fatalf("client protocol/tag not set on factory client")
		}
	})
}

func TestWP6DetachedBridgeInteractorDynamicURL(t *testing.T) {
	sid := "wp6-interactor-sess"
	const tok = "wp6-test-token-interactor-99"

	// bridge A：卡住直到请求 ctx 取消（模拟 bridge 迁移后旧地址挂起）。
	srvA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer srvA.Close()

	var mu sync.Mutex
	var ridsSeen []string
	var tokensSeen []string
	srvB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		ridsSeen = append(ridsSeen, wp6BodyString(body["requestId"]))
		tokensSeen = append(tokensSeen, r.Header.Get("x-rc-token"))
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/rc/permission":
			if wp6BodyString(body["tool_name"]) == "DenyTool" {
				_ = json.NewEncoder(w).Encode(BridgeVerdict{Behavior: "deny", Message: "rejected by test"})
				return
			}
			_ = json.NewEncoder(w).Encode(BridgeVerdict{Behavior: "allow", Always: true})
		case "/internal/rc/ask":
			_ = json.NewEncoder(w).Encode(BridgeVerdict{Behavior: "allow", Answers: json.RawMessage(`[{"question":"q1","answer":"A"}]`)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srvB.Close()

	var curMu sync.Mutex
	curURL := srvA.URL
	getURL := func() string {
		curMu.Lock()
		defer curMu.Unlock()
		return curURL
	}

	inter := &detachedBridgeInteractor{
		sessionID:    sid,
		getBridgeURL: getURL,
		getToken:     func() string { return tok },
		maxBudget:    8 * time.Second,
	}

	// 启动 Approve（指向 srvA 会卡住），300ms 后切换 getBridgeURL 到 srvB，watcher 应取消旧调用并立即在 srvB 完成。
	type approveOut struct {
		dec tool.ApprovalDecision
		err error
	}
	outCh := make(chan approveOut, 1)
	go func() {
		dec, err := inter.Approve(context.Background(), tool.ApprovalRequest{
			ToolName:  "Bash",
			ToolUseID: "tu_wp6_int_1",
			Input:     json.RawMessage(`{"command":"echo hi"}`),
		})
		outCh <- approveOut{dec: dec, err: err}
	}()

	time.Sleep(300 * time.Millisecond)
	switchAt := time.Now()
	curMu.Lock()
	curURL = srvB.URL
	curMu.Unlock()

	select {
	case out := <-outCh:
		if time.Since(switchAt) > 2*time.Second {
			t.Fatalf("Approve took too long after URL switch (watcher cancel failed?): %v", time.Since(switchAt))
		}
		if out.err != nil || !out.dec.Allow || !out.dec.Always {
			t.Fatalf("Approve after URL switch failed: %+v err=%v", out.dec, out.err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("Approve did not complete after switching bridge URL")
	}

	mu.Lock()
	if len(ridsSeen) == 0 {
		t.Fatal("bridge B received no requests")
	}
	ridFirst := ridsSeen[0]
	for i, r := range ridsSeen {
		if r != ridFirst || r == "" {
			t.Fatalf("RequestID not stable across retries/URL switch at %d: %q vs %q", i, r, ridFirst)
		}
		if tokensSeen[i] != tok {
			t.Fatalf("x-rc-token header wrong (got empty or mismatch): %v", tokensSeen[i] != tok)
		}
	}
	mu.Unlock()

	// Deny 路径。
	decDeny, err := inter.Approve(context.Background(), tool.ApprovalRequest{ToolName: "DenyTool", Input: json.RawMessage(`{}`)})
	if err != nil || decDeny.Allow {
		t.Fatalf("expected clean deny without error, got %+v err=%v", decDeny, err)
	}

	// Ask 路径。
	askDec, err := inter.Ask(context.Background(), tool.AskRequest{
		ToolUseID: "tu_wp6_ask_1",
		Questions: json.RawMessage(`[{"question":"q1","options":[{"label":"A"}]}]`),
	})
	if err != nil || askDec.Cancelled || len(askDec.Answers) == 0 {
		t.Fatalf("Ask failed: %+v err=%v", askDec, err)
	}

	// 外层 ctx 取消立即返回。
	ctxCancel, cancel := context.WithCancel(context.Background())
	cancel()
	_, err = inter.Approve(ctxCancel, tool.ApprovalRequest{ToolName: "Bash"})
	if err == nil {
		t.Fatal("Approve with cancelled ctx should return error")
	}
}

func wp6BodyString(v any) string {
	s, _ := v.(string)
	return s
}

func TestWP6DetachedAllowChecker(t *testing.T) {
	staticRules := []AllowRule{
		{ToolName: "Bash", Pattern: "git status", Prefix: true},
		{ToolName: "Read"},
	}
	c := detachedAllowChecker{rules: staticRules}
	if !c.IsConfirmed("Bash", json.RawMessage(`{"command":"git status -sb"}`)) {
		t.Fatal("prefix allow rule failed")
	}
	if c.IsConfirmed("Bash", json.RawMessage(`{"command":"git push"}`)) {
		t.Fatal("non-matching command allowed")
	}
	if !c.IsConfirmed("Read", json.RawMessage(`{"file_path":"/tmp/x"}`)) {
		t.Fatal("tool-wide allow rule failed")
	}
	if c.IsConfirmed("Edit", json.RawMessage(`{}`)) {
		t.Fatal("unlisted tool allowed")
	}

	dynRules := []AllowRule{{ToolName: "Bash", Pattern: "ls", Prefix: false}}
	c2 := detachedAllowChecker{
		rules:    staticRules,
		getRules: func() []AllowRule { return dynRules },
	}
	if c2.IsConfirmed("Read", json.RawMessage(`{}`)) {
		t.Fatal("getRules should override static rules")
	}
	if !c2.IsConfirmed("Bash", json.RawMessage(`{"command":"ls"}`)) {
		t.Fatal("dynamic exact rule failed")
	}
	if c2.IsConfirmed("Bash", json.RawMessage(`{"command":"ls -la"}`)) {
		t.Fatal("Prefix=false should not prefix-match")
	}
}
