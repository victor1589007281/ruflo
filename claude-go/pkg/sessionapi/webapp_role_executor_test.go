package sessionapi

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

func TestWebappExecutorRolePassThroughAndReuse(t *testing.T) {
	var mu sync.Mutex
	var ensureBodies []map[string]any
	var turnPaths []string
	ensuredCount := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/internal/claude-agent-sessions/ensure":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			ensureBodies = append(ensureBodies, body)
			ensuredCount++
			sid := "sess-native-1"
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":           true,
				"sessionId":    sid,
				"templateHash": "th-1",
			})
		case r.Method == http.MethodGet && len(r.URL.Path) > len("/internal/claude-agent-sessions/bindings/") && r.URL.Path[:len("/internal/claude-agent-sessions/bindings/")] == "/internal/claude-agent-sessions/bindings/":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "session_id": "sess-native-1", "template": "desk.bot-rc", "template_hash": "th-1",
			})
		case r.Method == http.MethodPost:
			turnPaths = append(turnPaths, r.URL.Path)
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "turn_id": "t-1", "status": "running"})
		case r.Method == http.MethodGet:
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok": true, "id": "t-1", "status": "succeeded", "reply": "done reply", "inputTokens": 120, "outputTokens": 34,
			})
		}
	}))
	defer srv.Close()

	t.Setenv("CLAUDE_GO_WEBAPP_TURN_POLL_MS", "100")
	tools := []string{"WebSearch", "WebFetch"}
	w := NewWebappExecutorWith(srv.URL, "tok-123", srv.Client())

	// 1) claude_native -> executor:"native", 保留显式 executionTrack:"bunny", remoteBackend:"claude-go", maxTurns/maxTokens
	spec := Spec{
		ID:             "11111111-2222-3333-4444-555555555555",
		Name:           "AI 运行质量官",
		Backend:        "webapp-claude-go-rc",
		Template:       "desk.bot-rc",
		ExecutionTrack: "bunny", // native executor 允许显式 bunny 轨道
		OwnerID:        "u1",
		ModelAlias:     "kimi:k3.2-flash",
		PermissionMode: "dontAsk",
		Executor:       "native",
		MaxTurns:       6,
		MaxTokens:      120000,
		RoleKey:        "bot_role_aiq",
		AgentName:      "quality-officer",
		SessionPolicy:  "reuse_role_session",
		AllowedTools:   &tools,
	}
	if err := w.Ensure(context.Background(), spec); err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	mu.Lock()
	b0 := ensureBodies[0]
	mu.Unlock()
	for k, want := range map[string]any{
		"executor":       "native",
		"executionTrack": "bunny",
		"remoteBackend":  "claude-go",
		"permMode":       "dontAsk",
		"roleKey":        "bot_role_aiq",
		"agentName":      "quality-officer",
	} {
		if b0[k] != want {
			t.Fatalf("ensure body[%s]=%v want %v (body=%v)", k, b0[k], want, b0)
		}
	}
	if b0["maxTurns"].(float64) != 6 || b0["maxTokens"].(float64) != 120000 {
		t.Fatalf("budget fields not passed: %v", b0)
	}
	if _, ok := b0["allowedTools"]; !ok {
		t.Fatalf("allowedTools missing: %v", b0)
	}
	if sid := w.SessionIDFor(spec.ID); sid != "sess-native-1" {
		t.Fatalf("SessionIDFor=%q want sess-native-1", sid)
	}

	// 2) roleKey 复用：不同 spec.ID 但同 roleKey + reuse_role_session -> bindingKey 复用已缓存 sessionId
	spec2 := spec
	spec2.ID = "22222222-2222-3333-4444-555555555555"
	if err := w.Ensure(context.Background(), spec2); err != nil {
		t.Fatalf("Ensure 2: %v", err)
	}
	mu.Lock()
	b1 := ensureBodies[1]
	mu.Unlock()
	if b1["bindingKey"] != "sess-native-1" {
		t.Fatalf("expected role session reuse bindingKey=sess-native-1, got %v", b1["bindingKey"])
	}

	// 3) fresh_session 不复用缓存 roleKey
	spec3 := spec
	spec3.ID = "33333333-2222-3333-4444-555555555555"
	spec3.SessionPolicy = "fresh_session"
	spec3.Executor = "claude-cli"
	if err := w.Ensure(context.Background(), spec3); err != nil {
		t.Fatalf("Ensure 3: %v", err)
	}
	mu.Lock()
	b2 := ensureBodies[2]
	mu.Unlock()
	if b2["bindingKey"] == "sess-native-1" || b2["executor"] != "claude-cli" || b2["executionTrack"] != "rc" {
		t.Fatalf("fresh_session / claude-cli body wrong: %v", b2)
	}

	// 4) 预算 0 时不发送 maxTurns / maxTokens
	spec4 := spec
	spec4.ID = "44444444-2222-3333-4444-555555555555"
	spec4.MaxTurns, spec4.MaxTokens = 0, 0
	spec4.SessionPolicy = "fresh_session"
	if err := w.Ensure(context.Background(), spec4); err != nil {
		t.Fatalf("Ensure 4: %v", err)
	}
	mu.Lock()
	b3 := ensureBodies[3]
	mu.Unlock()
	if _, ok := b3["maxTurns"]; ok {
		t.Fatalf("maxTurns should be omitted when 0: %v", b3)
	}
	if _, ok := b3["maxTokens"]; ok {
		t.Fatalf("maxTokens should be omitted when 0: %v", b3)
	}

	// 5) Run 走映射后的 session_id 并能取到 token 用量
	runID, err := w.Reserve(context.Background(), spec.ID)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	reply, err := w.Run(ctx, runID, spec.ID, "hi", nil)
	if err != nil || reply != "done reply" {
		t.Fatalf("Run reply=%q err=%v", reply, err)
	}
	mu.Lock()
	lastTurnPath := turnPaths[0]
	mu.Unlock()
	if lastTurnPath != "/internal/claude-agent-sessions/bindings/sess-native-1/turns" {
		t.Fatalf("Run posted to %s, want resolved session binding", lastTurnPath)
	}
	u, _ := w.Tokens(ctx, runID)
	if u == nil || u.In != 120 || u.Out != 34 {
		t.Fatalf("Tokens=%+v want In=120 Out=34", u)
	}
	_ = ensuredCount
}
