package remotecontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

const wp9Token = "wp9-fake-token-7d31"

type wp9RecordedReq struct {
	Method   string
	Path     string
	RawQuery string
	Header   http.Header
	Body     string
}

type wp9FakeBackend struct {
	mu          sync.Mutex
	states      map[string]map[string]any
	reqs        []wp9RecordedReq
	sseFn       func(w http.ResponseWriter, r *http.Request, sid string)
	permStatus  int
	msgStatus   int
	intStatus   int
	permEchoErr string
	srv         *httptest.Server
}

func wp9NewFakeBackend(t *testing.T) *wp9FakeBackend {
	t.Helper()
	fb := &wp9FakeBackend{
		states:     map[string]map[string]any{},
		permStatus: http.StatusOK,
		msgStatus:  http.StatusAccepted,
		intStatus:  http.StatusOK,
	}
	fb.srv = httptest.NewServer(http.HandlerFunc(fb.handle))
	t.Cleanup(fb.srv.Close)
	return fb
}

func (fb *wp9FakeBackend) setState(sid string, st map[string]any) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	fb.states[sid] = wp9DeepCopyMap(st)
}

func (fb *wp9FakeBackend) updateState(sid string, fn func(m map[string]any)) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	cp := wp9DeepCopyMap(fb.states[sid])
	if cp == nil {
		cp = map[string]any{}
	}
	fn(cp)
	fb.states[sid] = cp
}

func (fb *wp9FakeBackend) setSSE(fn func(w http.ResponseWriter, r *http.Request, sid string)) {
	fb.mu.Lock()
	fb.sseFn = fn
	fb.mu.Unlock()
}

func (fb *wp9FakeBackend) setStatus(perm, msg, interrupt int) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	if perm > 0 {
		fb.permStatus = perm
	}
	if msg > 0 {
		fb.msgStatus = msg
	}
	if interrupt > 0 {
		fb.intStatus = interrupt
	}
}

func (fb *wp9FakeBackend) snapshot() ([]wp9RecordedReq, int, int, int, int) {
	fb.mu.Lock()
	defer fb.mu.Unlock()
	out := make([]wp9RecordedReq, len(fb.reqs))
	copy(out, fb.reqs)
	return out, fb.permStatus, fb.msgStatus, fb.intStatus, len(fb.states)
}

func (fb *wp9FakeBackend) reqsSnapshot() []wp9RecordedReq {
	r, _, _, _, _ := fb.snapshot()
	return r
}

func (fb *wp9FakeBackend) countMethodPath(method, path string) int {
	n := 0
	for _, r := range fb.reqsSnapshot() {
		if r.Method == method && r.Path == path {
			n++
		}
	}
	return n
}

func (fb *wp9FakeBackend) resetReqs() {
	fb.mu.Lock()
	fb.reqs = nil
	fb.mu.Unlock()
}

func (fb *wp9FakeBackend) handle(w http.ResponseWriter, r *http.Request) {
	bodyBytes, _ := io.ReadAll(r.Body)
	hdr := r.Header.Clone()
	fb.mu.Lock()
	fb.reqs = append(fb.reqs, wp9RecordedReq{
		Method:   r.Method,
		Path:     r.URL.Path,
		RawQuery: r.URL.RawQuery,
		Header:   hdr,
		Body:     string(bodyBytes),
	})
	permStatus, msgStatus, intStatus := fb.permStatus, fb.msgStatus, fb.intStatus
	sseFn := fb.sseFn
	fb.mu.Unlock()

	p := r.URL.Path
	if p == "/api/sessions" && r.Method == http.MethodGet {
		fb.mu.Lock()
		arr := make([]map[string]any, 0, len(fb.states))
		for id := range fb.states {
			arr = append(arr, map[string]any{"id": id, "busy": false})
		}
		fb.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"sessions": arr})
		return
	}

	if !strings.HasPrefix(p, "/api/sessions/") {
		http.NotFound(w, r)
		return
	}
	rest := strings.TrimPrefix(p, "/api/sessions/")
	idx := strings.Index(rest, "/rc/")
	if idx < 0 {
		http.NotFound(w, r)
		return
	}
	sid := rest[:idx]
	sub := rest[idx+4:]

	if sub == "events" && r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		if sseFn != nil {
			sseFn(w, r, sid)
			return
		}
		if fl, ok := w.(http.Flusher); ok {
			fl.Flush()
		}
		<-r.Context().Done()
		return
	}

	fb.mu.Lock()
	st, exists := fb.states[sid]
	stBytes, _ := json.Marshal(st)
	fb.mu.Unlock()
	if !exists {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"not_found","code":"not_found"}`))
		return
	}
	w.Header().Set("Content-Type", "application/json")

	switch {
	case sub == "state" && r.Method == http.MethodGet:
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(stBytes)
	case sub == "messages" && r.Method == http.MethodPost:
		if msgStatus != http.StatusAccepted && (msgStatus < 200 || msgStatus >= 300) {
			w.WriteHeader(msgStatus)
			_, _ = w.Write([]byte(fmt.Sprintf(`{"error":"workers_active with token %s","code":"workers_active"}`, hdr.Get("Authorization"))))
			return
		}
		w.WriteHeader(msgStatus)
		_, _ = w.Write([]byte(`{"itemId":"itm-1","turnId":"turn-xyz-1","queued":true,"position":1,"idempotent":false}`))
	case sub == "permission" && r.Method == http.MethodPost:
		if permStatus != http.StatusOK {
			w.WriteHeader(permStatus)
			_, _ = w.Write([]byte(`{"error":"pending permission already resolved or expired","code":"not_pending"}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ok":true}`))
	case sub == "interrupt" && r.Method == http.MethodPost:
		w.WriteHeader(intStatus)
		_, _ = w.Write([]byte(`{"ok":true}`))
	default:
		http.NotFound(w, r)
	}
}

func wp9DeepCopyMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	b, _ := json.Marshal(m)
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}

func wp9BaseState(sid, ownerKey string, agentInterop bool, rules []map[string]any) map[string]any {
	rulesAny := make([]any, 0, len(rules))
	for _, r := range rules {
		rulesAny = append(rulesAny, r)
	}
	return map[string]any{
		"version":   1,
		"sessionId": sid,
		"seq":       0,
		"phase":     "idle",
		"busy":      false,
		"ownerKey":  ownerKey,
		"ownerApp":  strings.TrimPrefix(ownerKey, "app:"),
		"config": map[string]any{
			"model":        "test-model",
			"permMode":     "default",
			"executor":     "native",
			"runnerMode":   "inprocess",
			"agentInterop": agentInterop,
		},
		"allowRules": rulesAny,
		"acl":        []any{},
		"pending":    []any{},
	}
}

func wp9DefaultOpts(baseURL string) RCToolsOptions {
	return RCToolsOptions{
		BaseURL:               baseURL,
		TokenFunc:             func() string { return wp9Token },
		DefaultTimeoutSeconds: 5,
	}
}

func wp9Tools(t *testing.T, fb *wp9FakeBackend, opts RCToolsOptions) map[string]tool.Tool {
	t.Helper()
	reg := tool.NewRegistry()
	if err := RegisterRCTools(reg, opts); err != nil {
		t.Fatalf("RegisterRCTools failed: %v", err)
	}
	m := map[string]tool.Tool{}
	for _, n := range []string{
		RCToolSessionsListName,
		RCToolSessionSendName,
		RCToolSessionWaitName,
		RCToolSessionApproveName,
		RCToolSessionInterruptName,
	} {
		tl, ok := reg.Get(n)
		if !ok || tl == nil {
			t.Fatalf("tool %s not registered", n)
		}
		m[n] = tl
	}
	return m
}

func wp9AppCtx(app string) context.Context {
	return types.WithApp(context.Background(), app)
}

func wp9Call(t *testing.T, tl tool.Tool, ctx context.Context, input any, tctx *tool.ToolContext) *tool.ToolResult {
	t.Helper()
	var raw json.RawMessage
	switch v := input.(type) {
	case string:
		raw = json.RawMessage(v)
	case nil:
		raw = nil
	default:
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatalf("marshal input: %v", err)
		}
		raw = b
	}
	res, err := tl.Call(ctx, raw, tctx)
	if err != nil {
		t.Fatalf("tool %s returned non-nil Go error: %v (must always be nil)", tl.Name(), err)
	}
	if res == nil {
		t.Fatalf("tool %s returned nil ToolResult", tl.Name())
	}
	return res
}

func wp9MustJSONMap(t *testing.T, s string) map[string]any {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		t.Fatalf("expected compact JSON content, got %q: %v", s, err)
	}
	return m
}

func wp9AssertCleanAuthHeaders(t *testing.T, fb *wp9FakeBackend) {
	t.Helper()
	for _, r := range fb.reqsSnapshot() {
		if strings.Contains(r.RawQuery, "token=") {
			t.Fatalf("request URL query contains token= : %s?%s", r.Path, r.RawQuery)
		}
		if r.Header.Get("X-RC-User") != "" {
			t.Fatalf("request carried forbidden X-RC-User header: %s", r.Path)
		}
		if r.Header.Get("X-App-Id") != "" {
			t.Fatalf("request carried forbidden X-App-Id header: %s", r.Path)
		}
		wantAuth := "Bearer " + wp9Token
		if r.Header.Get("Authorization") != wantAuth {
			t.Fatalf("request Authorization header = %q, want %q", r.Header.Get("Authorization"), wantAuth)
		}
	}
}

type wp9FakeConfirmer struct {
	allow    bool
	gotTool  string
	gotInput string
	calledN  int
}

func (c *wp9FakeConfirmer) IsConfirmed(toolName string, input json.RawMessage) bool {
	c.calledN++
	c.gotTool = toolName
	c.gotInput = string(input)
	return c.allow
}

// ---------------------------------------------------------------------------
// 1. 注册与接口契约
// ---------------------------------------------------------------------------

func TestWP9RegisterFiveToolsAndInterface(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	opts := wp9DefaultOpts(fb.srv.URL)
	reg := tool.NewRegistry()
	if err := RegisterRCTools(nil, opts); err == nil {
		t.Fatal("RegisterRCTools(nil, ...) should return non-nil error")
	}
	if err := RegisterRCTools(reg, opts); err != nil {
		t.Fatalf("RegisterRCTools returned error: %v", err)
	}
	if reg.Count() != 5 {
		t.Fatalf("expected 5 registered tools, got %d", reg.Count())
	}

	names := []string{
		RCToolSessionsListName,
		RCToolSessionSendName,
		RCToolSessionWaitName,
		RCToolSessionApproveName,
		RCToolSessionInterruptName,
	}
	wantReadOnly := map[string]bool{
		RCToolSessionsListName:     true,
		RCToolSessionWaitName:      true,
		RCToolSessionSendName:      false,
		RCToolSessionApproveName:   false,
		RCToolSessionInterruptName: false,
	}
	for _, n := range names {
		tl, ok := reg.Get(n)
		if !ok || tl == nil {
			t.Fatalf("reg.Get(%q) missed", n)
		}
		var _ tool.Tool = tl
		if tl.Name() != n {
			t.Fatalf("Name() = %q, want %q", tl.Name(), n)
		}
		if strings.TrimSpace(tl.Description()) == "" {
			t.Fatalf("%s has empty Description", n)
		}
		var schema map[string]any
		if err := json.Unmarshal(tl.InputSchema(), &schema); err != nil {
			t.Fatalf("%s InputSchema invalid JSON: %v", n, err)
		}
		if schema["type"] != "object" {
			t.Fatalf("%s schema type != object", n)
		}
		if _, ok := schema["properties"].(map[string]any); !ok {
			t.Fatalf("%s schema properties missing/not object", n)
		}
		for _, badKey := range []string{"sessionId", "targetSessionId", "text", "id", "permissionId", "callerAppId"} {
			if reqList, ok := schema["required"].([]any); ok {
				for _, r := range reqList {
					if r == badKey {
						t.Fatalf("%s required must not hard-block alias field %s", n, badKey)
					}
				}
			}
		}
		if got := tl.IsReadOnly(nil); got != wantReadOnly[n] {
			t.Fatalf("%s IsReadOnly(nil) = %v, want %v", n, got, wantReadOnly[n])
		}
		if got := tl.IsReadOnly(json.RawMessage(`{"sessionId":"x"}`)); got != wantReadOnly[n] {
			t.Fatalf("%s IsReadOnly(obj) = %v, want %v", n, got, wantReadOnly[n])
		}
		wantConc := n == RCToolSessionsListName || n == RCToolSessionWaitName
		if got := tl.IsConcurrencySafe(nil); got != wantConc {
			t.Fatalf("%s IsConcurrencySafe = %v, want %v", n, got, wantConc)
		}
		if tool.NeedsConfirmationOf(tl) {
			t.Fatalf("%s must not implement NeedsConfirmation()==true", n)
		}
		if perm := tl.CheckPermissions(json.RawMessage(`{}`), nil); n != RCToolSessionInterruptName && perm != nil {
			t.Fatalf("%s CheckPermissions should be nil, got %+v", n, perm)
		}
	}

	interruptTool, _ := reg.Get(RCToolSessionInterruptName)
	input := json.RawMessage(`{"sessionId":"SB","mode":"stop"}`)
	if p := interruptTool.CheckPermissions(input, &tool.ToolContext{}); p == nil || p.Behavior != types.PermissionAsk {
		t.Fatalf("interrupt CheckPermissions without Confirmed: got %+v, want PermissionAsk", p)
	}
	conf := &wp9FakeConfirmer{allow: false}
	if p := interruptTool.CheckPermissions(input, &tool.ToolContext{Confirmed: conf}); p == nil || p.Behavior != types.PermissionAsk {
		t.Fatalf("interrupt CheckPermissions Confirmed=false: got %+v", p)
	}
	conf.allow = true
	if p := interruptTool.CheckPermissions(input, &tool.ToolContext{Confirmed: conf}); p != nil {
		t.Fatalf("interrupt CheckPermissions Confirmed=true: want nil, got %+v", p)
	}
	if conf.gotTool != RCToolSessionInterruptName || conf.gotInput != string(input) {
		t.Fatalf("Confirmed.IsConfirmed called with (%q, %s)", conf.gotTool, conf.gotInput)
	}
}

// ---------------------------------------------------------------------------
// 2. 身份与防伪拒绝
// ---------------------------------------------------------------------------

func TestWP9IdentityAndSpoofRejections(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "*"}}))
	fb.setState("SB", func() map[string]any {
		m := wp9BaseState("SB", "app:rc-agent-a", true, nil)
		m["pending"] = []any{map[string]any{"id": "p-read", "toolName": "Read", "input": map[string]any{}}}
		return m
	}())
	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	tctx := &tool.ToolContext{SessionID: "SA"}

	validInput := map[string]any{
		RCToolSessionsListName:     map[string]any{},
		RCToolSessionSendName:      map[string]any{"sessionId": "SB", "text": "hi"},
		RCToolSessionWaitName:      map[string]any{"sessionId": "SB", "timeoutSeconds": 1},
		RCToolSessionApproveName:   map[string]any{"sessionId": "SB", "id": "p-read", "allow": true},
		RCToolSessionInterruptName: map[string]any{"sessionId": "SB"},
	}

	badCtxs := map[string]context.Context{
		"no_app":     context.Background(),
		"unknown":    wp9AppCtx("unknown"),
		"empty":      wp9AppCtx("   "),
		"claimed":    wp9AppCtx("claimed:rc-agent-a"),
		"internal":   wp9AppCtx("internal:sys"),
		"user_owner": wp9AppCtx("user:u123"),
		"nil_ctx":    nil,
	}
	for label, ctx := range badCtxs {
		for name, tl := range tools {
			in := map[string]any{}
			for k, v := range validInput[name].(map[string]any) {
				in[k] = v
			}
			res := wp9Call(t, tl, ctx, in, tctx)
			if !res.IsError {
				t.Fatalf("ctx %s on %s: expected IsError:true, got %s", label, name, res.Content)
			}
		}
	}
	if n := len(fb.reqsSnapshot()); n != 0 {
		t.Fatalf("identity-rejected calls must make 0 HTTP requests, got %d: %+v", n, fb.reqsSnapshot())
	}

	ctx := wp9AppCtx("rc-agent-a")
	for _, spoof := range []map[string]any{
		{"callerAppId": "rc-agent-b"},
		{"callerAppId": "rc-agent-a"}, // 即便与 ctx 相同也不接受该参数
		{"callerAppId": "anything"},
		{"caller_app_id": "rc-agent-b"},
	} {
		for name, tl := range tools {
			in := map[string]any{}
			for k, v := range validInput[name].(map[string]any) {
				in[k] = v
			}
			for k, v := range spoof {
				in[k] = v
			}
			res := wp9Call(t, tl, ctx, in, tctx)
			if !res.IsError {
				t.Fatalf("spoof %v on %s: expected IsError:true", spoof, name)
			}
			if m := wp9MustJSONMap(t, res.Content); m["code"] != "caller_spoof" {
				t.Fatalf("spoof %v on %s: code = %v, want caller_spoof", spoof, name, m["code"])
			}
		}
	}
	if n := len(fb.reqsSnapshot()); n != 0 {
		t.Fatalf("spoof-rejected calls must make 0 HTTP requests, got %d", n)
	}

	// TokenFunc 为 nil 或返回空白 → 全部拒绝且不发请求。
	for _, emptyTokFn := range []func() string{nil, func() string { return "" }, func() string { return "   " }} {
		opts := wp9DefaultOpts(fb.srv.URL)
		opts.TokenFunc = emptyTokFn
		tkTools := wp9Tools(t, fb, opts)
		for name, tl := range tkTools {
			res := wp9Call(t, tl, ctx, validInput[name], tctx)
			if !res.IsError {
				t.Fatalf("empty token on %s: expected IsError:true", name)
			}
			if m := wp9MustJSONMap(t, res.Content); m["code"] != "token_not_configured" {
				t.Fatalf("empty token code = %v, want token_not_configured", m["code"])
			}
		}
	}
	if n := len(fb.reqsSnapshot()); n != 0 {
		t.Fatalf("token-not-configured calls must make 0 HTTP requests, got %d", n)
	}

	// 源会话 ID 缺失时写操作 fail-closed（source_session_unknown），但不发 POST。
	for _, name := range []string{RCToolSessionSendName, RCToolSessionApproveName, RCToolSessionInterruptName} {
		res := wp9Call(t, tools[name], ctx, validInput[name], &tool.ToolContext{})
		if !res.IsError {
			t.Fatalf("unknown source session on %s: expected IsError:true", name)
		}
		if m := wp9MustJSONMap(t, res.Content); m["code"] != "source_session_unknown" {
			t.Fatalf("unknown source session code = %v", m["code"])
		}
	}
	// 源会话 ID 可通过 trace.From(ctx).SessionID 回退获取 → send 成功。
	traceCtx := trace.With(ctx, trace.IDs{SessionID: "SA"})
	res := wp9Call(t, tools[RCToolSessionSendName], traceCtx, validInput[RCToolSessionSendName], nil)
	if res.IsError {
		t.Fatalf("trace SessionID fallback send failed: %s", res.Content)
	}
	wp9AssertCleanAuthHeaders(t, fb)
}

// ---------------------------------------------------------------------------
// 3. 源策略门禁
// ---------------------------------------------------------------------------

func TestWP9SourcePolicyGates(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", false, []map[string]any{{"toolName": "*"}}))
	sb := wp9BaseState("SB", "app:rc-agent-a", true, nil)
	sb["pending"] = []any{map[string]any{"id": "p-read", "toolName": "Read", "input": map[string]any{"file_path": "/tmp/a"}}}
	fb.setState("SB", sb)

	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "id: 1\nevent: turn_done\ndata: {\"seq\":1,\"msg\":{\"type\":\"turn_done\",\"turnId\":\"t1\",\"status\":\"completed\",\"text\":\"done\"}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})

	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	// agentInterop=false → send/approve/interrupt 全拒。
	for _, tc := range []struct {
		name string
		in   map[string]any
	}{
		{RCToolSessionSendName, map[string]any{"sessionId": "SB", "text": "hello"}},
		{RCToolSessionInterruptName, map[string]any{"sessionId": "SB"}},
		{RCToolSessionApproveName, map[string]any{"sessionId": "SB", "id": "p-read", "allow": true}},
	} {
		res := wp9Call(t, tools[tc.name], ctx, tc.in, tctx)
		if !res.IsError {
			t.Fatalf("agentInterop=false: %s should fail, got %s", tc.name, res.Content)
		}
	}
	for _, p := range []string{"/api/sessions/SB/rc/messages", "/api/sessions/SB/rc/interrupt", "/api/sessions/SB/rc/permission"} {
		if n := fb.countMethodPath(http.MethodPost, p); n != 0 {
			t.Fatalf("expected 0 POST to %s when agentInterop=false, got %d", p, n)
		}
	}

	// list 与 wait 不要求 agentInterop。
	listRes := wp9Call(t, tools[RCToolSessionsListName], ctx, map[string]any{}, tctx)
	if listRes.IsError {
		t.Fatalf("list should not require agentInterop: %s", listRes.Content)
	}
	waitRes := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB"}, tctx)
	if waitRes.IsError || !strings.Contains(waitRes.Content, "done") {
		t.Fatalf("wait should not require agentInterop: %s", waitRes.Content)
	}

	// agentInterop=true 但 allowRules 只放 rc_session_send（带 pattern）→ send 命中 pattern 才过，interrupt 拒。
	fb.updateState("SA", func(m map[string]any) {
		m["config"].(map[string]any)["agentInterop"] = true
		m["allowRules"] = []any{map[string]any{"toolName": "rc_session_send", "pattern": "deploy-ok", "prefix": false}}
	})
	resMatch := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{"sessionId": "SB", "text": "please run deploy-ok now"}, tctx)
	if resMatch.IsError {
		t.Fatalf("send with matching pattern should pass: %s", resMatch.Content)
	}
	resNoMatch := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{"sessionId": "SB", "text": "unrelated message"}, tctx)
	if !resNoMatch.IsError {
		t.Fatalf("send with non-matching pattern should fail: %s", resNoMatch.Content)
	}
	resInt := wp9Call(t, tools[RCToolSessionInterruptName], ctx, map[string]any{"sessionId": "SB"}, tctx)
	if !resInt.IsError {
		t.Fatalf("interrupt should fail when allowRules only has rc_session_send")
	}

	// pattern 为空 → 整工具放行。
	fb.updateState("SA", func(m map[string]any) {
		m["allowRules"] = []any{map[string]any{"toolName": "rc_session_send", "pattern": "", "prefix": false}}
	})
	resAll := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{"sessionId": "SB", "text": "anything at all"}, tctx)
	if resAll.IsError {
		t.Fatalf("empty-pattern allowRule should allow whole tool: %s", resAll.Content)
	}
	wp9AssertCleanAuthHeaders(t, fb)
}

// ---------------------------------------------------------------------------
// 4. 跨 owner 目标拒绝与 ACL 授权
// ---------------------------------------------------------------------------

func TestWP9CrossOwnerTargetRejected(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "*"}}))
	sb := wp9BaseState("SB", "app:rc-agent-b", true, nil)
	sb["acl"] = []any{}
	sb["pending"] = []any{map[string]any{"id": "p-read", "toolName": "Read", "input": map[string]any{}}}
	fb.setState("SB", sb)

	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "id: 1\nevent: turn_done\ndata: {\"seq\":1,\"msg\":{\"type\":\"turn_done\",\"turnId\":\"t1\",\"status\":\"completed\",\"text\":\"acl_ok\"}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})

	// 即便 TokenFunc 返回 admin token 也必须显式做 ACL 检查。
	opts := wp9DefaultOpts(fb.srv.URL)
	opts.TokenFunc = func() string { return "admin-super-token" }
	tools := wp9Tools(t, fb, opts)
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	calls := []struct {
		name string
		in   map[string]any
	}{
		{RCToolSessionSendName, map[string]any{"sessionId": "SB", "text": "cross"}},
		{RCToolSessionWaitName, map[string]any{"sessionId": "SB", "timeoutSeconds": 1}},
		{RCToolSessionApproveName, map[string]any{"sessionId": "SB", "id": "p-read", "allow": true}},
		{RCToolSessionInterruptName, map[string]any{"sessionId": "SB"}},
	}
	for _, c := range calls {
		res := wp9Call(t, tools[c.name], ctx, c.in, tctx)
		if !res.IsError {
			t.Fatalf("cross-owner %s must be rejected, got %s", c.name, res.Content)
		}
		m := wp9MustJSONMap(t, res.Content)
		if m["code"] != "cross_owner_forbidden" {
			t.Fatalf("cross-owner %s code = %v, want cross_owner_forbidden", c.name, m["code"])
		}
		if strings.Contains(res.Content, "app:rc-agent-b") {
			t.Fatalf("cross-owner error must not echo target ownerKey: %s", res.Content)
		}
	}
	for _, r := range fb.reqsSnapshot() {
		if r.Method == http.MethodPost || strings.Contains(r.Path, "/rc/events") {
			t.Fatalf("cross-owner rejected call must not POST or open SSE on target: %s %s", r.Method, r.Path)
		}
	}

	// 给 SB 的 acl 加上 "app:rc-agent-a" 后放行。
	fb.updateState("SB", func(m map[string]any) {
		m["acl"] = []any{"app:rc-agent-a"}
	})
	for _, c := range calls {
		res := wp9Call(t, tools[c.name], ctx, c.in, tctx)
		if res.IsError {
			t.Fatalf("after ACL grant, %s should pass, got %s", c.name, res.Content)
		}
	}
	if fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/messages") == 0 ||
		fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/permission") == 0 ||
		fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/interrupt") == 0 {
		t.Fatal("expected write requests to reach fake backend after ACL grant")
	}
	// admin token 只出现在 Authorization Header，Content 与 URL 均无泄漏。
	for _, r := range fb.reqsSnapshot() {
		if strings.Contains(r.RawQuery, "token") || strings.Contains(r.Path, "admin-super-token") {
			t.Fatalf("token leaked into URL: %s?%s", r.Path, r.RawQuery)
		}
		if r.Header.Get("Authorization") != "Bearer admin-super-token" || r.Header.Get("X-RC-User") != "" {
			t.Fatalf("unexpected auth headers on cross-owner test: %+v", r.Header)
		}
	}
}

// ---------------------------------------------------------------------------
// 5. send 的 turnKey 生成与结果透传
// ---------------------------------------------------------------------------

func TestWP9SendTurnKeyAndResult(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "rc_session_send"}}))
	fb.setState("SB", wp9BaseState("SB", "app:rc-agent-a", true, nil))
	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	// 不传 turnKey → 自动生成 it- 前缀 16 hex 字符。
	res := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{"sessionId": "SB", "text": "hello target"}, tctx)
	if res.IsError {
		t.Fatalf("send failed: %s", res.Content)
	}
	out := wp9MustJSONMap(t, res.Content)
	if out["itemId"] != "itm-1" || out["turnId"] != "turn-xyz-1" || out["sessionId"] != "SB" {
		t.Fatalf("unexpected send result fields: %+v", out)
	}
	tk, _ := out["turnKey"].(string)
	if !strings.HasPrefix(tk, "it-") || len(tk) != 3+16 {
		t.Fatalf("generated turnKey = %q, want it- + 16 hex", tk)
	}
	var sentBody map[string]any
	for _, r := range fb.reqsSnapshot() {
		if r.Path == "/api/sessions/SB/rc/messages" {
			if err := json.Unmarshal([]byte(r.Body), &sentBody); err != nil {
				t.Fatalf("bad upstream body: %v", err)
			}
		}
	}
	if sentBody["turnKey"] != tk || sentBody["text"] != "hello target" {
		t.Fatalf("upstream body = %+v, turnKey mismatch", sentBody)
	}
	if _, exists := sentBody["permMode"]; exists {
		t.Fatalf("send must not modify target permMode: %+v", sentBody)
	}

	// 显式 turnKey 透传 + 别名 targetSessionId / message。
	res2 := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{
		"targetSessionId": "SB",
		"message":         "via alias",
		"turnKey":         "tk-explicit-001",
	}, tctx)
	if res2.IsError {
		t.Fatalf("send alias failed: %s", res2.Content)
	}
	out2 := wp9MustJSONMap(t, res2.Content)
	if out2["turnKey"] != "tk-explicit-001" {
		t.Fatalf("explicit turnKey not returned: %+v", out2)
	}
	foundExplicit := false
	for _, r := range fb.reqsSnapshot() {
		if r.Path == "/api/sessions/SB/rc/messages" && strings.Contains(r.Body, "via alias") {
			if strings.Contains(r.Body, `"turnKey":"tk-explicit-001"`) {
				foundExplicit = true
			}
		}
	}
	if !foundExplicit {
		t.Fatal("explicit turnKey/alias text not sent to upstream")
	}

	// 参数错误与上游非 2xx（含状态码与 token 脱敏）。
	fb.resetReqs()
	for _, bad := range []map[string]any{
		{"sessionId": "SB", "text": "   "},
		{"sessionId": "SB"},
		{"sessionId": "SB", "text": strings.Repeat("x", 256*1024+1)},
		{"text": "missing target"},
	} {
		r := wp9Call(t, tools[RCToolSessionSendName], ctx, bad, tctx)
		if !r.IsError {
			t.Fatalf("bad send input %+v should fail", bad)
		}
	}
	if fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/messages") != 0 {
		t.Fatal("invalid send params must not POST messages")
	}

	fb.setStatus(0, http.StatusConflict, 0)
	r409 := wp9Call(t, tools[RCToolSessionSendName], ctx, map[string]any{"sessionId": "SB", "text": "conflict please"}, tctx)
	if !r409.IsError {
		t.Fatal("upstream 409 must be IsError:true")
	}
	if !strings.Contains(r409.Content, "409") || !strings.Contains(r409.Content, "workers_active") {
		t.Fatalf("409 error should include status and upstream error: %s", r409.Content)
	}
	// 上游把 Authorization 塞进了 error，检查工具脱敏（fake 的 error 是 "workers_active with token Bearer wp9-fake-token-7d31"）
	if strings.Contains(r409.Content, "wp9-fake-token-7d31") {
		t.Fatalf("token leaked into error content: %s", r409.Content)
	}
}

// ---------------------------------------------------------------------------
// 6. approve 高风险策略零旁路
// ---------------------------------------------------------------------------

func TestWP9ApproveRiskPolicyNoBypass(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "*"}}))
	sb := wp9BaseState("SB", "app:rc-agent-a", true, nil)
	sb["acl"] = []any{"app:rc-agent-a"}
	sb["pending"] = []any{
		map[string]any{"id": "p-bash", "toolName": "Bash", "input": map[string]any{"command": "rm -rf /tmp/x"}},
		map[string]any{"id": "p-mcp", "toolName": "mcp__rc__ask_user_question", "input": map[string]any{}},
		map[string]any{"id": "p-self", "toolName": "rc_session_approve", "input": map[string]any{}},
		map[string]any{"id": "p-mcp-self", "toolName": "mcp__rc__rc_session_send", "input": map[string]any{}},
		map[string]any{"id": "p-edit", "toolName": "Edit", "input": map[string]any{"file_path": "/tmp/a"}},
		map[string]any{"id": "p-unknown", "toolName": "CustomDeployTool", "input": map[string]any{"command": "deploy-prod"}},
		map[string]any{"id": "p-read", "toolName": "Read", "input": map[string]any{"file_path": "/etc/hostname"}},
		map[string]any{"id": "p-todo", "toolName": "TodoRead", "input": map[string]any{}},
	}
	fb.setState("SB", sb)
	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	permPosts := func() int { return fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/permission") }

	// allow:true 对高风险 / mcp__* / 自审批 / 未知工具全部拒绝，且 0 次 POST /rc/permission（即使源 allowRules 有 "*"）。
	for _, pid := range []string{"p-bash", "p-mcp", "p-self", "p-mcp-self", "p-edit", "p-unknown"} {
		res := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
			"sessionId": "SB",
			"id":        pid,
			"allow":     true,
		}, tctx)
		if !res.IsError {
			t.Fatalf("allow:true on %s must fail, got %s", pid, res.Content)
		}
		if permPosts() != 0 {
			t.Fatalf("allow:true on %s must not POST /rc/permission", pid)
		}
	}
	for _, pid := range []string{"p-self", "p-mcp-self"} {
		res := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": pid, "allow": true}, tctx)
		if m := wp9MustJSONMap(t, res.Content); m["code"] != "self_approval_forbidden" {
			t.Fatalf("%s expected self_approval_forbidden, got %s", pid, res.Content)
		}
	}

	// 模型谎报 toolName:"Read" 也救不了真实 pending 里的 Bash。
	resLie := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
		"sessionId": "SB",
		"id":        "p-bash",
		"toolName":  "Read",
		"allow":     true,
	}, tctx)
	if !resLie.IsError || permPosts() != 0 {
		t.Fatalf("lying toolName must not bypass Bash gate: %s", resLie.Content)
	}

	// 目标 pending 里找不到 id（即便模型给了 toolName:"Read"）→ permission_not_pending，不发 /rc/permission。
	resMissing := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
		"sessionId": "SB",
		"id":        "missing",
		"toolName":  "Read",
		"allow":     true,
	}, tctx)
	if !resMissing.IsError || permPosts() != 0 {
		t.Fatalf("missing pending id must fail without POST: %s", resMissing.Content)
	}
	if m := wp9MustJSONMap(t, resMissing.Content); m["code"] != "permission_not_pending" {
		t.Fatalf("missing pending code = %v", m["code"])
	}

	// allow 字段省略 → 参数错误，0 次任何 HTTP 请求。
	fb.resetReqs()
	resNoAllow := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-read"}, tctx)
	if !resNoAllow.IsError {
		t.Fatal("missing allow must fail")
	}
	if len(fb.reqsSnapshot()) != 0 {
		t.Fatalf("missing allow must make 0 HTTP requests, got %d", len(fb.reqsSnapshot()))
	}

	// 低风险 Read / TodoRead 正常批准，body 不含 updated_input / updatedInput。
	for _, pid := range []string{"p-read", "p-todo"} {
		res := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
			"sessionId":    "SB",
			"permissionId": pid, // 测 permissionId 别名
			"allow":        true,
		}, tctx)
		if res.IsError {
			t.Fatalf("low-risk approve %s failed: %s", pid, res.Content)
		}
	}
	// message 与 always 透传。
	resMsg := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
		"targetSessionId": "SB",
		"id":              "p-read",
		"allow":           true,
		"message":         "looks fine",
		"always":          true,
	}, tctx)
	if resMsg.IsError {
		t.Fatalf("approve with message/always failed: %s", resMsg.Content)
	}

	permReqs := 0
	for _, r := range fb.reqsSnapshot() {
		if r.Path == "/api/sessions/SB/rc/permission" && r.Method == http.MethodPost {
			permReqs++
			var body map[string]any
			if err := json.Unmarshal([]byte(r.Body), &body); err != nil {
				t.Fatalf("bad permission body: %v", err)
			}
			if _, bad := body["updated_input"]; bad {
				t.Fatalf("body contains updated_input: %s", r.Body)
			}
			if _, bad := body["updatedInput"]; bad {
				t.Fatalf("body contains updatedInput: %s", r.Body)
			}
			if body["allow"] != true || body["id"] == nil {
				t.Fatalf("unexpected allow body: %s", r.Body)
			}
		}
	}
	if permReqs != 3 {
		t.Fatalf("expected 3 permission POSTs, got %d", permReqs)
	}

	// allow:false 对 Bash 或自审批卡都允许正常转发拒绝。
	fb.resetReqs()
	resDeny := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
		"sessionId": "SB",
		"id":        "p-bash",
		"allow":     false,
		"message":   "too dangerous",
	}, tctx)
	if resDeny.IsError {
		t.Fatalf("allow:false should forward deny: %s", resDeny.Content)
	}
	resDenySelf := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{
		"sessionId": "SB",
		"id":        "p-self",
		"allow":     false,
	}, tctx)
	if resDenySelf.IsError {
		t.Fatalf("allow:false on rc_session_* card should be allowed: %s", resDenySelf.Content)
	}
	lastBody := ""
	for _, r := range fb.reqsSnapshot() {
		if r.Path == "/api/sessions/SB/rc/permission" {
			lastBody = r.Body
		}
	}
	if !strings.Contains(lastBody, `"allow":false`) || strings.Contains(lastBody, "updated_input") {
		t.Fatalf("unexpected deny body: %s", lastBody)
	}

	// 非高风险未知工具：显式精确 AllowRule 且 pattern 匹配 pending input 才放行。
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{
		{"toolName": "rc_session_approve"},
		{"toolName": "CustomDeployTool", "pattern": "deploy-staging"},
	}))
	rUnmatch := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-unknown", "allow": true}, tctx)
	if !rUnmatch.IsError {
		t.Fatal("explicit rule with non-matching pattern should still deny")
	}
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{
		{"toolName": "rc_session_approve"},
		{"toolName": "CustomDeployTool", "pattern": "deploy-prod"},
	}))
	rMatch := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-unknown", "allow": true}, tctx)
	if rMatch.IsError {
		t.Fatalf("explicit exact rule matching pending input should allow: %s", rMatch.Content)
	}

	// 上游 409（卡已决议/冲突）→ IsError:true 带 409。
	fb.setStatus(http.StatusConflict, 0, 0)
	rConflict := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-read", "allow": true}, tctx)
	if !rConflict.IsError || !strings.Contains(rConflict.Content, "409") {
		t.Fatalf("upstream 409 on permission should return IsError:true with 409: %s", rConflict.Content)
	}
	wp9AssertCleanAuthHeaders(t, fb)
}

// ---------------------------------------------------------------------------
// 7. wait SSE / 超时 / 取消 / 重连
// ---------------------------------------------------------------------------

func TestWP9WaitSSEAndTimeoutAndCancel(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", false, nil))
	sb := wp9BaseState("SB", "app:rc-agent-a", false, nil)
	sb["seq"] = 10
	fb.setState("SB", sb)

	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")

	// a) 标准 turn_done 帧（外层 envelope seq/msg），立即返回。
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "retry: 2000\n\n: hb\n\nid: 11\nevent: turn_done\ndata: {\"seq\":11,\"msg\":{\"type\":\"turn_done\",\"turnId\":\"t1\",\"status\":\"completed\",\"text\":\"RC_DONE_OK\",\"numTurns\":1}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	start := time.Now()
	res := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 5}, nil)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("turn_done wait took too long: %v", elapsed)
	}
	if res.IsError || !strings.Contains(res.Content, "RC_DONE_OK") || !strings.Contains(res.Content, "completed") {
		t.Fatalf("turn_done content mismatch: isErr=%v content=%s", res.IsError, res.Content)
	}
	out := wp9MustJSONMap(t, res.Content)
	if out["timedOut"] != false || out["finished"] != true {
		t.Fatalf("turn_done flags wrong: %+v", out)
	}
	// 检查 SSE 请求头与游标 query（默认取 state.seq=10，或 Last-Event-ID: 10）。
	var sseReq *wp9RecordedReq
	for _, r := range fb.reqsSnapshot() {
		if strings.Contains(r.Path, "/rc/events") {
			rCopy := r
			sseReq = &rCopy
		}
	}
	if sseReq == nil {
		t.Fatal("SSE request was not recorded")
	}
	if sseReq.Header.Get("Accept") != "text/event-stream" || sseReq.Header.Get("Last-Event-ID") != "10" || !strings.Contains(sseReq.RawQuery, "after=10") {
		t.Fatalf("SSE headers/query mismatch: accept=%s lastEventId=%s query=%s", sseReq.Header.Get("Accept"), sseReq.Header.Get("Last-Event-ID"), sseReq.RawQuery)
	}

	// a2) turnId 过滤 + 多行 data 拼接。
	fb.resetReqs()
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "id: 11\nevent: turn_done\ndata: {\"seq\":11,\"msg\":{\"type\":\"turn_done\",\"turnId\":\"other\",\"status\":\"completed\",\"text\":\"NO\"}}\n\n")
		fl.Flush()
		time.Sleep(20 * time.Millisecond)
		_, _ = io.WriteString(w, "id: 12\nevent: turn_done\ndata: {\"seq\":12,\ndata: \"msg\":{\"type\":\"turn_done\",\"turnId\":\"t-want\",\"status\":\"completed\",\"text\":\"YES_MATCH\"}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	resFilter := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "turnId": "t-want", "afterSeq": 11, "timeoutSeconds": 5}, nil)
	if resFilter.IsError || !strings.Contains(resFilter.Content, "YES_MATCH") || strings.Contains(resFilter.Content, `"turnId":"other"`) {
		t.Fatalf("turnId filter failed: %s", resFilter.Content)
	}

	// b) permission_request 帧后挂住 → 立即返回 waiting_permission:true，不发 /rc/permission POST。
	fb.resetReqs()
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "id: 15\nevent: permission_request\ndata: {\"seq\":15,\"msg\":{\"type\":\"permission_request\",\"id\":\"perm-9\",\"toolName\":\"Bash\",\"input\":{\"command\":\"ls\"}}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	start = time.Now()
	resPerm := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 30}, nil)
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("permission_request wait should return immediately, took %v", elapsed)
	}
	if resPerm.IsError || !strings.Contains(resPerm.Content, `"waiting_permission":true`) || !strings.Contains(resPerm.Content, "perm-9") {
		t.Fatalf("permission_request content mismatch: %s", resPerm.Content)
	}
	if fb.countMethodPath(http.MethodPost, "/api/sessions/SB/rc/permission") != 0 {
		t.Fatal("wait must NEVER auto-POST /rc/permission")
	}

	// b2) question_request / interrupted。
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: question_request\ndata: {\"seq\":16,\"msg\":{\"type\":\"question_request\",\"id\":\"q-1\",\"questions\":[{\"question\":\"ok?\"}]}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	resQ := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 5}, nil)
	if resQ.IsError || !strings.Contains(resQ.Content, `"waiting_question":true`) {
		t.Fatalf("question_request content mismatch: %s", resQ.Content)
	}
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		_, _ = io.WriteString(w, "event: interrupted\ndata: {\"seq\":17,\"msg\":{\"type\":\"interrupted\",\"turnId\":\"t9\",\"reason\":\"user_stop\",\"lastUserText\":\"hi\"}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	resInt := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 5}, nil)
	if resInt.IsError || !strings.Contains(resInt.Content, `"interrupted":true`) {
		t.Fatalf("interrupted content mismatch: %s", resInt.Content)
	}

	// c) 挂住不发帧，timeoutSeconds:1 → ~1s 返回 timedOut:true, IsError:false。
	fb.setSSE(nil)
	start = time.Now()
	resTimeout := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 1}, nil)
	elapsed := time.Since(start)
	if elapsed < 900*time.Millisecond || elapsed > 3*time.Second {
		t.Fatalf("timeoutSeconds:1 elapsed = %v, want ~1s", elapsed)
	}
	if resTimeout.IsError {
		t.Fatalf("timeout should be IsError:false: %s", resTimeout.Content)
	}
	outTimeout := wp9MustJSONMap(t, resTimeout.Content)
	if outTimeout["timedOut"] != true || outTimeout["finished"] != false || outTimeout["sessionId"] != "SB" {
		t.Fatalf("timeout JSON wrong: %+v", outTimeout)
	}

	// d) 父 ctx 取消 → 立即返回（取消后 <200ms / 总耗时余量 <500ms），IsError:true cancelled:true。
	cctx, cancel := context.WithCancel(ctx)
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	start = time.Now()
	resCancel := wp9Call(t, tools[RCToolSessionWaitName], cctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 30}, nil)
	elapsed = time.Since(start)
	t.Logf("cancelled wait returned after %v", elapsed)
	if elapsed >= 500*time.Millisecond {
		t.Fatalf("cancelled wait took %v, want <500ms", elapsed)
	}
	if !resCancel.IsError || !strings.Contains(resCancel.Content, `"cancelled":true`) || !strings.Contains(resCancel.Content, `"timedOut":false`) {
		t.Fatalf("cancel result mismatch: %v %s", resCancel.IsError, resCancel.Content)
	}

	// e) SSE 非 200 → IsError:true code:sse_http_error。
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":"gone"}`))
	})
	resSSEErr := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 5}, nil)
	if !resSSEErr.IsError || !strings.Contains(resSSEErr.Content, "sse_http_error") || !strings.Contains(resSSEErr.Content, "404") {
		t.Fatalf("SSE 404 mismatch: %s", resSSEErr.Content)
	}

	// f) 流提前 EOF 后带最新游标重连。
	var mu sync.Mutex
	connN := 0
	fb.setSSE(func(w http.ResponseWriter, r *http.Request, sid string) {
		fl := w.(http.Flusher)
		mu.Lock()
		connN++
		n := connN
		mu.Unlock()
		if n == 1 {
			_, _ = io.WriteString(w, "id: 20\n: heartbeat-only-event\nevent: other\ndata: {\"seq\":20,\"msg\":{\"type\":\"custom_progress\"}}\n\n")
			fl.Flush()
			return // 立即 EOF 关闭，触发重连
		}
		// 第二次连接应带游标 20。
		if r.Header.Get("Last-Event-ID") != "20" || !strings.Contains(r.URL.RawQuery, "after=20") {
			_, _ = io.WriteString(w, "event: x\ndata: {\"msg\":{\"type\":\"turn_done\",\"turnId\":\"WRONG_CURSOR\",\"status\":\"completed\"}}\n\n")
			fl.Flush()
			<-r.Context().Done()
			return
		}
		_, _ = io.WriteString(w, "id: 21\nevent: turn_done\ndata: {\"seq\":21,\"msg\":{\"type\":\"turn_done\",\"turnId\":\"t-reconn\",\"status\":\"completed\",\"text\":\"RECONN_OK\"}}\n\n")
		fl.Flush()
		<-r.Context().Done()
	})
	resRe := wp9Call(t, tools[RCToolSessionWaitName], ctx, map[string]any{"sessionId": "SB", "timeoutSeconds": 5}, nil)
	if resRe.IsError || !strings.Contains(resRe.Content, "RECONN_OK") {
		t.Fatalf("reconnect after EOF failed: %s", resRe.Content)
	}
}

// ---------------------------------------------------------------------------
// 8. interrupt 非递归与参数校验
// ---------------------------------------------------------------------------

func TestWP9InterruptNonRecursive(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "rc_session_interrupt"}}))
	fb.setState("SB", wp9BaseState("SB", "app:rc-agent-a", true, nil))
	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	// mode 省略 → stop，只收到 1 次 POST（无链式 /rc/permission 等）。
	res := wp9Call(t, tools[RCToolSessionInterruptName], ctx, map[string]any{"sessionId": "SB"}, tctx)
	if res.IsError {
		t.Fatalf("interrupt failed: %s", res.Content)
	}
	out := wp9MustJSONMap(t, res.Content)
	if out["ok"] != true || out["mode"] != "stop" {
		t.Fatalf("interrupt result = %+v", out)
	}
	posts := 0
	for _, r := range fb.reqsSnapshot() {
		if r.Method == http.MethodPost {
			posts++
			if r.Path != "/api/sessions/SB/rc/interrupt" {
				t.Fatalf("unexpected extra POST during interrupt: %s", r.Path)
			}
			if strings.TrimSpace(r.Body) != `{"mode":"stop"}` {
				t.Fatalf("default interrupt body = %s, want {\"mode\":\"stop\"}", r.Body)
			}
		}
	}
	if posts != 1 {
		t.Fatalf("expected exactly 1 POST for interrupt, got %d", posts)
	}

	// interrupt-and-send 携带 text/turnKey。
	res2 := wp9Call(t, tools[RCToolSessionInterruptName], ctx, map[string]any{
		"targetSessionId": "SB",
		"mode":            "interrupt-and-send",
		"text":            "改用 B 方案",
		"turnKey":         "it-fixed1",
	}, tctx)
	if res2.IsError {
		t.Fatalf("interrupt-and-send failed: %s", res2.Content)
	}
	foundIS := false
	for _, r := range fb.reqsSnapshot() {
		if r.Path == "/api/sessions/SB/rc/interrupt" && strings.Contains(r.Body, "interrupt-and-send") {
			if strings.Contains(r.Body, "改用 B 方案") && strings.Contains(r.Body, "it-fixed1") {
				foundIS = true
			}
		}
	}
	if !foundIS {
		t.Fatal("interrupt-and-send text/turnKey not forwarded")
	}

	// stop 模式下 text/turnKey 不透传；非法 mode 不发请求。
	fb.resetReqs()
	resStopWithText := wp9Call(t, tools[RCToolSessionInterruptName], ctx, map[string]any{"sessionId": "SB", "mode": "stop", "text": "ignored"}, tctx)
	if resStopWithText.IsError {
		t.Fatalf("mode=stop with text failed: %s", resStopWithText.Content)
	}
	for _, r := range fb.reqsSnapshot() {
		if strings.Contains(r.Body, "ignored") {
			t.Fatalf("mode=stop must not forward text: %s", r.Body)
		}
	}
	fb.resetReqs()
	for _, bad := range []map[string]any{
		{"sessionId": "SB", "mode": "kill-everything"},
		{"sessionId": "", "mode": "stop"},
	} {
		r := wp9Call(t, tools[RCToolSessionInterruptName], ctx, bad, tctx)
		if !r.IsError {
			t.Fatalf("bad interrupt input should fail: %+v", bad)
		}
	}
	if len(fb.reqsSnapshot()) != 0 {
		t.Fatalf("bad interrupt params must make 0 HTTP requests, got %d", len(fb.reqsSnapshot()))
	}
	wp9AssertCleanAuthHeaders(t, fb)
}

// ---------------------------------------------------------------------------
// 附加覆盖：rc_sessions_list 目录与 ACL 过滤、approve message 超限
// ---------------------------------------------------------------------------

func TestWP9SessionsListAndDirectory(t *testing.T) {
	// 注册目录后必须还原且不加 t.Parallel()。
	t.Cleanup(func() { RegisterRCDirectory(nil) })

	fb := wp9NewFakeBackend(t)
	s1 := wp9BaseState("S-own", "app:rc-agent-a", true, nil)
	s1["seq"] = 7
	s1["phase"] = "turn"
	s1["busy"] = true
	fb.setState("S-own", s1)
	s2 := wp9BaseState("S-acl", "app:rc-agent-b", false, nil)
	s2["acl"] = []any{"app:rc-agent-a"}
	fb.setState("S-acl", s2)
	s3 := wp9BaseState("S-other", "app:rc-agent-b", true, nil)
	fb.setState("S-other", s3)
	s4 := wp9BaseState("S-user", "user:u100", false, nil)
	fb.setState("S-user", s4)

	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")

	RegisterRCDirectory(nil)
	res := wp9Call(t, tools[RCToolSessionsListName], ctx, map[string]any{}, &tool.ToolContext{SessionID: "S-own"})
	if res.IsError {
		t.Fatalf("sessions list failed: %s", res.Content)
	}
	out := wp9MustJSONMap(t, res.Content)
	if out["count"].(float64) != 2 {
		t.Fatalf("expected count=2 (S-own, S-acl), got %s", res.Content)
	}
	sessArr, ok := out["sessions"].([]any)
	if !ok || sessArr == nil || len(sessArr) != 2 {
		t.Fatalf("sessions array wrong: %s", res.Content)
	}
	for _, item := range sessArr {
		m := item.(map[string]any)
		for _, key := range []string{"sessionId", "ownerKey", "busy", "phase", "model", "permMode", "executor", "runnerMode", "agentInterop", "updatedSeq"} {
			if _, exists := m[key]; !exists {
				t.Fatalf("summary missing key %s: %+v", key, m)
			}
		}
	}
	if fb.countMethodPath(http.MethodGet, "/api/sessions") != 1 {
		t.Fatal("without directory, list should fetch GET /api/sessions once")
	}

	// 注册目录后优先用目录（目录只返回 S-other 与 S-own → S-other 因 ACL 被过滤）。
	fb.resetReqs()
	RegisterRCDirectory(func() []string { return []string{"S-other", "S-own"} })
	resDir := wp9Call(t, tools[RCToolSessionsListName], ctx, map[string]any{}, nil)
	if resDir.IsError {
		t.Fatalf("list with directory failed: %s", resDir.Content)
	}
	outDir := wp9MustJSONMap(t, resDir.Content)
	if outDir["count"].(float64) != 1 || !strings.Contains(resDir.Content, "S-own") {
		t.Fatalf("directory list ACL filter wrong: %s", resDir.Content)
	}
	if fb.countMethodPath(http.MethodGet, "/api/sessions") != 0 {
		t.Fatal("directory non-empty should not call GET /api/sessions")
	}

	// 空 sessions 序列化为 [] 而非 null。
	RegisterRCDirectory(func() []string { return []string{"S-other"} })
	resEmpty := wp9Call(t, tools[RCToolSessionsListName], ctx, nil, nil)
	if strings.Contains(resEmpty.Content, `"sessions":null`) || !strings.Contains(resEmpty.Content, `"sessions":[]`) {
		t.Fatalf("empty sessions must be [] not null: %s", resEmpty.Content)
	}
}

func TestWP9ApproveMessageLengthAndCallerIsolation(t *testing.T) {
	fb := wp9NewFakeBackend(t)
	fb.setState("SA", wp9BaseState("SA", "app:rc-agent-a", true, []map[string]any{{"toolName": "*"}}))
	sb := wp9BaseState("SB", "app:rc-agent-a", true, nil)
	sb["pending"] = []any{map[string]any{"id": "p-read", "toolName": "Read", "input": map[string]any{}}}
	fb.setState("SB", sb)
	tools := wp9Tools(t, fb, wp9DefaultOpts(fb.srv.URL))
	ctx := wp9AppCtx("rc-agent-a")
	tctx := &tool.ToolContext{SessionID: "SA"}

	longMsg := strings.Repeat("字", 2001)
	r := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-read", "allow": true, "message": longMsg}, tctx)
	if !r.IsError {
		t.Fatal("message >2000 runes should fail")
	}
	okMsg := strings.Repeat("字", 2000)
	r2 := wp9Call(t, tools[RCToolSessionApproveName], ctx, map[string]any{"sessionId": "SB", "id": "p-read", "allow": true, "message": okMsg}, tctx)
	if r2.IsError {
		t.Fatalf("message exactly 2000 runes should pass: %s", r2.Content)
	}

	// 解析 errors 未引用避免未使用 import 检查（bytes 包用于非 JSON 输入测试）。
	rBadJSON := wp9Call(t, tools[RCToolSessionSendName], ctx, "{not-json", tctx)
	if !rBadJSON.IsError {
		t.Fatal("invalid JSON input should return IsError")
	}
}
