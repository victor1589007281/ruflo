package sessionapi

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestWebappSessionClientCreateAndHeaders(t *testing.T) {
	var gotPath, gotMethod, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotMethod = r.Method
		gotToken = r.Header.Get("X-Webapp-Service-Token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"sessionId":"sess-abc-1","openUrl":"/session/sess-abc-1","title":"新会话","model":"claude:sonnet"}`))
	}))
	defer srv.Close()

	c := NewWebappSessionClientWith(srv.URL, "tok-secret", nil)
	res, err := c.CreateSession(context.Background(), CreateWebappSessionInput{
		Title:         "新会话",
		Prompt:        "帮我看一下这个目录",
		Cwd:           t.TempDir(),
		RemoteBackend: "local",
	})
	if err != nil {
		t.Fatalf("CreateSession err: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/internal/webapp-sessions" {
		t.Fatalf("unexpected request %s %s", gotMethod, gotPath)
	}
	if gotToken != "tok-secret" {
		t.Fatalf("missing/wrong X-Webapp-Service-Token header: %q", gotToken)
	}
	if gotBody["title"] != "新会话" || gotBody["prompt"] != "帮我看一下这个目录" || gotBody["remoteBackend"] != "local" {
		t.Fatalf("unexpected body fields: %+v", gotBody)
	}
	if _, hasModel := gotBody["model"]; hasModel {
		t.Fatalf("model must be omitted when empty (webapp default), got %+v", gotBody["model"])
	}
	if res.SessionID != "sess-abc-1" || res.OpenURL != "/session/sess-abc-1" {
		t.Fatalf("unexpected result: %+v", res)
	}
}

func TestWebappSessionClientDefaultEnvResolution(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Webapp-Service-Token") != "env-tok" {
			t.Errorf("env token header mismatch: %q", r.Header.Get("X-Webapp-Service-Token"))
		}
		_, _ = w.Write([]byte(`{"ok":true,"sessionId":"s-env","openUrl":"/session/s-env"}`))
	}))
	defer srv.Close()
	t.Setenv("CLAUDE_AGENT_WEBAPP_URL", srv.URL+"/")
	t.Setenv("CLAUDE_AGENT_WEBAPP_TOKEN", "env-tok")
	t.Setenv("CLAUDE_AGENT_SERVICE_TOKEN", "")

	c := NewWebappSessionClient()
	res, err := c.CreateSession(context.Background(), CreateWebappSessionInput{Title: "t", Prompt: "p"})
	if err != nil || res.SessionID != "s-env" {
		t.Fatalf("env client failed: res=%+v err=%v", res, err)
	}
}

func TestWebappSessionClientErrorIncludesStatusAndMessage(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"cwd 不存在","message":"工作目录不存在: /nonexistent"}`))
	}))
	defer srv.Close()

	c := NewWebappSessionClientWith(srv.URL, "tok", nil)
	_, err := c.CreateSession(context.Background(), CreateWebappSessionInput{Title: "t", Prompt: "p"})
	if err == nil || !strings.Contains(err.Error(), "400") || !strings.Contains(err.Error(), "工作目录不存在") {
		t.Fatalf("expected status 400 and message in error, got %v", err)
	}
	var he *webappHTTPError
	if !errors.As(err, &he) || he.status != http.StatusBadRequest {
		t.Fatalf("expected webappHTTPError 400, got %v", err)
	}
}

func TestWebappSessionClientPostSessionMessage(t *testing.T) {
	var gotPath, gotToken string
	var gotBody map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotToken = r.Header.Get("X-Webapp-Service-Token")
		raw, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(raw, &gotBody)
		if gotBody["content"] == "fail" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"会话不存在"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := NewWebappSessionClientWith(srv.URL, "tok-msg", nil)
	if err := c.PostSessionMessage(context.Background(), "s 1/中文", "继续推进"); err != nil {
		t.Fatalf("PostSessionMessage err: %v", err)
	}
	if !strings.HasPrefix(gotPath, "/internal/webapp-sessions/") || !strings.HasSuffix(gotPath, "/messages") {
		t.Fatalf("unexpected path %s", gotPath)
	}
	if gotToken != "tok-msg" || gotBody["content"] != "继续推进" {
		t.Fatalf("unexpected headers/body: token=%q body=%+v", gotToken, gotBody)
	}
	if err := c.PostSessionMessage(context.Background(), "s1", "fail"); err == nil || !strings.Contains(err.Error(), "400") {
		t.Fatalf("expected 400 error on failed message, got %v", err)
	}

	// 缺失 token 时明确拒绝，不裸发请求
	cNoTok := NewWebappSessionClientWith(srv.URL, "", nil)
	// 环境变量里可能有 token，显式清空确认纯空 token 行为
	t.Setenv("CLAUDE_AGENT_WEBAPP_TOKEN", "")
	t.Setenv("CLAUDE_AGENT_SERVICE_TOKEN", "")
	cNoTok = NewWebappSessionClientWith(srv.URL, "", nil)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := cNoTok.PostSessionMessage(ctx, "s1", "hi"); err == nil || !strings.Contains(err.Error(), "token_missing") {
		t.Fatalf("expected token_missing error, got %v", err)
	}
}
