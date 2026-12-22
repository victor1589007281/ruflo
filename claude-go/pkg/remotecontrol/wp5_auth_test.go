package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/anthropic/claude-go/pkg/httpauth"
)

const (
	wp5Secret       = "wp5-test-secret-a"
	wp5WebappToken  = "wp5-test-webapp-token"
	wp5AgentAToken  = "wp5-test-agenta-token"
	wp5AgentBToken  = "wp5-test-agentb-token"
	wp5AdminEnvName = "WP5_TEST_RC_ADMIN_TOKEN"
)

func wp5Apps() []httpauth.AppEntry {
	return []httpauth.AppEntry{
		{App: "webapp", Token: wp5WebappToken},
		{App: "rc-agent-a", Token: wp5AgentAToken},
		{App: "rc-agent-b", Token: wp5AgentBToken},
	}
}

func wp5NewTestManager(t *testing.T, dir string, secret string, mutateDeps ...func(*ManagerDeps)) *Manager {
	t.Helper()
	var fn func(*ManagerDeps)
	if len(mutateDeps) > 0 {
		fn = mutateDeps[0]
	}
	return wp5NewCustomManager(t, dir, secret, fn, nil, nil)
}

func wp5DoReq(m *Manager, method, sid string, sub []string, token string, hdr map[string]string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		switch b := body.(type) {
		case []byte:
			buf.Write(b)
		default:
			_ = json.NewEncoder(&buf).Encode(b)
		}
	}
	req := httptest.NewRequest(method, "/api/sessions/"+sid+"/rc", &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.RemoteAddr = "127.0.0.1:12345"
	rec := httptest.NewRecorder()
	m.HandleRC(rec, req, sid, sub)
	return rec
}

func wp5JSONBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	m := map[string]any{}
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("response not JSON (status=%d body=%q): %v", rec.Code, rec.Body.String(), err)
	}
	return m
}

func TestWP5AuthMatrix(t *testing.T) {
	m := wp5NewTestManager(t, "", wp5Secret, nil)
	sidUser := "wp5_sess_user42"
	sidApp := "wp5_sess_appa"

	// 无 Header token → 401（带 WWW-Authenticate）
	rec := wp5DoReq(m, "GET", sidUser, []string{"state"}, "", nil, nil)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("no token: want 401, got %d", rec.Code)
	}
	if rec.Header().Get("WWW-Authenticate") == "" {
		t.Fatalf("401 missing WWW-Authenticate")
	}

	// 仅 URL query ?token= → 401（query 凭证绝不接受）
	req := httptest.NewRequest(http.MethodGet, "/api/sessions/"+sidUser+"/rc/state?token="+wp5Secret, nil)
	req.RemoteAddr = "127.0.0.1:1234"
	recQ := httptest.NewRecorder()
	m.HandleRC(recQ, req, sidUser, []string{"state"})
	if recQ.Code != http.StatusUnauthorized {
		t.Fatalf("query token: want 401, got %d", recQ.Code)
	}

	// 错误 token / X-App-Id 伪造 → 401
	for _, tc := range []struct {
		name  string
		token string
		hdr   map[string]string
	}{
		{"wrong token", "wp5-wrong-token", nil},
		{"X-App-Id spoof", "wp5-wrong-token", map[string]string{"X-App-Id": "webapp", "X-RC-User": "42"}},
		{"query token plus wrong header", "wp5-wrong-token-2", nil},
	} {
		rec := wp5DoReq(m, "GET", sidUser, []string{"state"}, tc.token, tc.hdr, nil)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: want 401, got %d", tc.name, rec.Code)
		}
	}

	// global Secret → admin，可访问任意会话且不绑定 owner
	rec = wp5DoReq(m, "GET", sidUser, nil, wp5Secret, nil, nil) // sub 为空 GET 视为 state
	if rec.Code != http.StatusOK {
		t.Fatalf("admin GET state (empty sub): want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
		t.Fatalf("Content-Type = %q, want application/json", ct)
	}
	stBody := wp5JSONBody(t, rec)
	if _, wrapped := stBody["state"]; wrapped {
		t.Fatalf("state response must not be wrapped in 'state'")
	}
	if stBody["ownerKey"] != nil && stBody["ownerKey"] != "" {
		t.Fatalf("admin must not bind owner: %v", stBody["ownerKey"])
	}

	// webapp 代理 token 缺 X-RC-User → 400
	if rec := wp5DoReq(m, "GET", sidUser, []string{"state"}, wp5WebappToken, nil, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("webapp missing X-RC-User: want 400, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "GET", sidUser, []string{"state"}, wp5WebappToken, map[string]string{"X-RC-User": "   "}, nil); rec.Code != http.StatusBadRequest {
		t.Fatalf("webapp blank X-RC-User: want 400, got %d", rec.Code)
	}

	// X-RC-User: 42 → 绑定 user:42（X-App-Id 伪造不影响身份）
	rec = wp5DoReq(m, "GET", sidUser, []string{"state"}, wp5WebappToken, map[string]string{
		"X-RC-User": "42",
		"X-App-Id":  "some-other-app",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("webapp user 42: want 200, got %d", rec.Code)
	}
	if ownerKey := wp5JSONBody(t, rec)["ownerKey"]; ownerKey != "user:42" {
		t.Fatalf("ownerKey = %v, want user:42", ownerKey)
	}

	// 剥一层 user: 前缀防御（只剥一层）
	sidPrefix := "wp5_sess_prefix"
	rec = wp5DoReq(m, "GET", sidPrefix, []string{"state"}, wp5WebappToken, map[string]string{"X-RC-User": "user:43"}, nil)
	if rec.Code != http.StatusOK || wp5JSONBody(t, rec)["ownerKey"] != "user:43" {
		t.Fatalf("user: prefix strip failed: %d %s", rec.Code, rec.Body.String())
	}
	sidPrefix2 := "wp5_sess_prefix2"
	rec = wp5DoReq(m, "GET", sidPrefix2, []string{"state"}, wp5WebappToken, map[string]string{"X-RC-User": "user:user:44"}, nil)
	if rec.Code != http.StatusOK || wp5JSONBody(t, rec)["ownerKey"] != "user:user:44" {
		t.Fatalf("double user: prefix must strip once: %d %s", rec.Code, rec.Body.String())
	}

	// 另一个用户 43 访问所有接口 → 404
	subtests404 := []struct {
		method string
		sub    []string
		body   any
	}{
		{"GET", []string{"state"}, nil},
		{"GET", []string{"events"}, nil},
		{"POST", []string{"messages"}, map[string]any{"text": "hi"}},
		{"POST", []string{"permission"}, map[string]any{"id": "p1", "allow": true}},
		{"POST", []string{"answer"}, map[string]any{"id": "q1", "answers": []any{"a"}}},
		{"POST", []string{"config"}, map[string]any{"model": "m"}},
		{"POST", []string{"interrupt"}, map[string]any{"mode": "stop"}},
		{"POST", []string{"inject"}, map[string]any{"text": "x"}},
		{"GET", []string{"interrupted"}, nil},
		{"POST", []string{"resume"}, map[string]any{}},
		{"POST", []string{"dismiss-interrupt"}, map[string]any{}},
		{"POST", []string{"handoff"}, map[string]any{"to": "local"}},
		{"GET", []string{"acl"}, nil},
	}
	for _, st := range subtests404 {
		rec := wp5DoReq(m, st.method, sidUser, st.sub, wp5WebappToken, map[string]string{"X-RC-User": "43"}, st.body)
		if rec.Code != http.StatusNotFound {
			t.Fatalf("user43 %s %v: want 404, got %d body=%s", st.method, st.sub, rec.Code, rec.Body.String())
		}
	}

	// app token → ownerKey = app:<name>，忽略 X-RC-User 与 X-App-Id
	rec = wp5DoReq(m, "GET", sidApp, []string{"state"}, wp5AgentAToken, map[string]string{
		"X-RC-User": "999",
		"X-App-Id":  "webapp",
	}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("app token: want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	if ownerKey := wp5JSONBody(t, rec)["ownerKey"]; ownerKey != "app:rc-agent-a" {
		t.Fatalf("app ownerKey = %v, want app:rc-agent-a", ownerKey)
	}

	// 跨 app 访问非本人会话 → 404
	sidOtherApp := "wp5_sess_appb"
	if rec := wp5DoReq(m, "GET", sidOtherApp, []string{"state"}, wp5AgentBToken, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("agentB bind own session: want 200, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "GET", sidOtherApp, []string{"state"}, wp5AgentAToken, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("agentA cross-app: want 404, got %d", rec.Code)
	}

	// ACL 授权（admin 或 owner）后可读 state / 发 messages，且 OwnerKey 不变
	rec = wp5DoReq(m, "POST", sidApp, []string{"acl"}, wp5Secret, nil, map[string]any{
		"add": []string{"app:rc-agent-b", "app:rc-agent-b"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("POST acl admin: want 200, got %d body=%s", rec.Code, rec.Body.String())
	}
	aclList, ok := wp5JSONBody(t, rec)["acl"].([]any)
	if !ok || len(aclList) != 1 || aclList[0] != "app:rc-agent-b" {
		t.Fatalf("acl dedup result = %v", aclList)
	}
	if rec := wp5DoReq(m, "GET", sidApp, []string{"acl"}, wp5AgentBToken, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("ACL member GET acl: want 200, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "GET", sidApp, []string{"state"}, wp5AgentBToken, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("ACL member GET state: want 200, got %d", rec.Code)
	}
	recMsg := wp5DoReq(m, "POST", sidApp, []string{"messages"}, wp5AgentBToken, nil, map[string]any{"text": "from acl member", "turnKey": "wp5-acl-tk-1"})
	if recMsg.Code != http.StatusAccepted {
		t.Fatalf("ACL member POST messages: want 202, got %d body=%s", recMsg.Code, recMsg.Body.String())
	}
	// ACL 成员不能改 ACL
	if rec := wp5DoReq(m, "POST", sidApp, []string{"acl"}, wp5AgentBToken, nil, map[string]any{"add": []string{"app:rc-agent-a"}}); rec.Code != http.StatusNotFound {
		t.Fatalf("ACL member POST acl: want 404, got %d", rec.Code)
	}
	// OwnerKey 仍是 app:rc-agent-a
	stAfter := wp5JSONBody(t, wp5DoReq(m, "GET", sidApp, []string{"state"}, wp5Secret, nil, nil))
	if stAfter["ownerKey"] != "app:rc-agent-a" {
		t.Fatalf("OwnerKey overwritten by ACL access: %v", stAfter["ownerKey"])
	}
	// remove 移除 ACL 后立即恢复 404
	if rec := wp5DoReq(m, "POST", sidApp, []string{"acl"}, wp5Secret, nil, map[string]any{"remove": []string{"app:rc-agent-b"}}); rec.Code != http.StatusOK {
		t.Fatalf("acl remove: want 200, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "GET", sidApp, []string{"state"}, wp5AgentBToken, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("after acl remove: want 404, got %d", rec.Code)
	}

	// owner 本人也能管理 ACL（Store.Update 路径验证）
	if rec := wp5DoReq(m, "POST", sidUser, []string{"acl"}, wp5WebappToken, map[string]string{"X-RC-User": "42"}, map[string]any{"add": []string{"app:rc-agent-a"}}); rec.Code != http.StatusOK {
		t.Fatalf("owner POST acl: want 200, got %d", rec.Code)
	}

	// sub[0] 以 internal 开头 → 404
	if rec := wp5DoReq(m, "POST", sidUser, []string{"internal", "permission"}, wp5Secret, nil, map[string]any{}); rec.Code != http.StatusNotFound {
		t.Fatalf("internal via HandleRC: want 404, got %d", rec.Code)
	}
	// official 开关关闭 → 404
	if rec := wp5DoReq(m, "GET", sidUser, []string{"official", "events"}, wp5Secret, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("official disabled: want 404, got %d", rec.Code)
	}
	// 未知 sub → 404，方法不符 → 405
	if rec := wp5DoReq(m, "GET", sidUser, []string{"bogus"}, wp5Secret, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("unknown sub: want 404, got %d", rec.Code)
	}
	if rec := wp5DoReq(m, "POST", sidUser, []string{"state"}, wp5Secret, nil, map[string]any{}); rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("wrong method: want 405, got %d", rec.Code)
	}
	// 非法 sid → 404
	if rec := wp5DoReq(m, "GET", "../escape", []string{"state"}, wp5Secret, nil, nil); rec.Code != http.StatusNotFound {
		t.Fatalf("traversal sid: want 404, got %d", rec.Code)
	}
}

func TestWP5FailOpenAuth(t *testing.T) {
	t.Setenv(wp5AdminEnvName, "")

	m := wp5NewTestManager(t, "", "", func(d *ManagerDeps) {
		d.Config.AdminTokenEnv = wp5AdminEnvName
	})

	// 非回环无 env → 503
	r := wp5RemoteDo(m, "", "203.0.113.7:4567", "GET", "wp5_failopen_a", []string{"state"}, "any-nonempty-token", nil, nil)
	if r.Code != http.StatusServiceUnavailable {
		t.Fatalf("non-loopback no env: want 503, got %d", r.Code)
	}

	// 非回环 env 设置后错误 token → 401，正确 token → 200
	t.Setenv(wp5AdminEnvName, "wp5-test-env-admin-tok")
	if rec := wp5RemoteDo(m, "", "203.0.113.7:4567", "GET", "wp5_failopen_a", []string{"state"}, "wp5-wrong-tok", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-loopback wrong env token: want 401, got %d", rec.Code)
	}
	if rec := wp5RemoteDo(m, "", "203.0.113.7:4567", "GET", "wp5_failopen_a", []string{"state"}, "wp5-test-env-admin-tok", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("non-loopback right env token: want 200, got %d", rec.Code)
	}
	// 非回环空 token → 401
	if rec := wp5RemoteDo(m, "", "203.0.113.7:4567", "GET", "wp5_failopen_a", []string{"state"}, "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("non-loopback empty token: want 401, got %d", rec.Code)
	}

	// 回环 env 已配：错误 token → 401，匹配 → 200
	if rec := wp5RemoteDo(m, "", "127.0.0.1:5555", "GET", "wp5_failopen_a", []string{"state"}, "wp5-wrong-tok", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("loopback wrong token with env set: want 401, got %d", rec.Code)
	}
	if rec := wp5RemoteDo(m, "", "127.0.0.1:5555", "GET", "wp5_failopen_a", []string{"state"}, "wp5-test-env-admin-tok", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("loopback matching env token: want 200, got %d", rec.Code)
	}

	// 回环 env 为空：任意非空 token → 200，空 token → 401；IPv6 回环同样支持
	t.Setenv(wp5AdminEnvName, "")
	if rec := wp5RemoteDo(m, "", "127.0.0.1:5555", "GET", "wp5_failopen_a", []string{"state"}, "any-local-bearer", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("loopback any non-empty token with empty env: want 200, got %d", rec.Code)
	}
	if rec := wp5RemoteDo(m, "", "127.0.0.1:5555", "GET", "wp5_failopen_a", []string{"state"}, "", nil, nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("loopback empty token: want 401, got %d", rec.Code)
	}
	if rec := wp5RemoteDo(m, "", "[::1]:5555", "GET", "wp5_failopen_a", []string{"state"}, "any-local-bearer", nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("IPv6 loopback: want 200, got %d", rec.Code)
	}
	// X-Claude-Go-Token 头也支持
	rec := wp5RemoteDo(m, "", "127.0.0.1:5555", "GET", "wp5_failopen_a", []string{"state"}, "", map[string]string{"X-Claude-Go-Token": "local-x-tok"}, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("X-Claude-Go-Token header: want 200, got %d", rec.Code)
	}
}

func wp5RemoteDo(m *Manager, _ string, remoteAddr, method, sid string, sub []string, token string, hdr map[string]string, body any) *httptest.ResponseRecorder {
	var buf bytes.Buffer
	if body != nil {
		_ = json.NewEncoder(&buf).Encode(body)
	}
	req := httptest.NewRequest(method, "/api/sessions/"+sid+"/rc", &buf)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	if remoteAddr != "" {
		req.RemoteAddr = remoteAddr
	} else {
		req.RemoteAddr = "127.0.0.1:12345"
	}
	rec := httptest.NewRecorder()
	m.HandleRC(rec, req, sid, sub)
	return rec
}

func TestWP5BridgeURLAndFileModes(t *testing.T) {
	dir := t.TempDir()
	m := wp5NewTestManager(t, dir, wp5Secret, nil)

	b, err := os.ReadFile(filepath.Join(dir, "bridge.url"))
	if err != nil {
		t.Fatalf("read bridge.url: %v", err)
	}
	if string(b) != m.BridgeURL() || strings.HasSuffix(string(b), "/") || strings.Contains(string(b), "token") {
		t.Fatalf("bridge.url content = %q, BridgeURL = %q", string(b), m.BridgeURL())
	}
	if !strings.HasPrefix(m.BridgeURL(), "http://127.0.0.1:") || m.BridgePort() == 0 {
		t.Fatalf("unexpected bridge url/port: %q %d", m.BridgeURL(), m.BridgePort())
	}
	fi, err := os.Stat(filepath.Join(dir, "bridge.url"))
	if err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("bridge.url mode: %v %v", fi, err)
	}
	dfi, err := os.Stat(dir)
	if err != nil || dfi.Mode().Perm() != 0o700 {
		t.Fatalf("state dir mode: %v %v", dfi, err)
	}

	// 触发会话加载 → 检查 .lock 与 .state.json 权限 0600
	if rec := wp5DoReq(m, "GET", "wp5_perm_sess", []string{"state"}, wp5Secret, nil, nil); rec.Code != http.StatusOK {
		t.Fatalf("load session: %d", rec.Code)
	}
	lkFi, err := os.Stat(filepath.Join(dir, "wp5_perm_sess.lock"))
	if err != nil || lkFi.Mode().Perm() != 0o600 {
		t.Fatalf("lock file mode: %v %v", lkFi, err)
	}
	stFi, err := os.Stat(filepath.Join(dir, "wp5_perm_sess.state.json"))
	if err != nil || stFi.Mode().Perm() != 0o600 {
		t.Fatalf("state file mode: %v %v", stFi, err)
	}

	m.Shutdown(context.Background())
	m.Shutdown(context.Background()) // 幂等
	if _, err := os.Stat(filepath.Join(dir, "bridge.url")); !os.IsNotExist(err) {
		t.Fatalf("bridge.url should be removed after Shutdown, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "wp5_perm_sess.lock")); err != nil {
		t.Fatalf(".lock file must NEVER be unlinked: %v", err)
	}

	// 若 bridge.url 已被新实例覆盖，旧实例 Shutdown 不应删除
	m2 := wp5NewTestManager(t, dir, wp5Secret, nil)
	if err := os.WriteFile(filepath.Join(dir, "bridge.url"), []byte("http://127.0.0.1:1"), 0o600); err != nil {
		t.Fatal(err)
	}
	m2.Shutdown(context.Background())
	if b, err := os.ReadFile(filepath.Join(dir, "bridge.url")); err != nil || string(b) != "http://127.0.0.1:1" {
		t.Fatalf("foreign bridge.url must not be deleted: %q err=%v", string(b), err)
	}
}
