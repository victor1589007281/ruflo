package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/basedir"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/goal"
	"github.com/anthropic/claude-go/pkg/remotecontrol"
	"github.com/anthropic/claude-go/pkg/sdag"
	"github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/statestore"
)

// sdagLazyService defers to the initialized sdag Manager at request time.
// APIExtensions run inside NewBot before botRef/sdagManager exist, while handlers
// only receive traffic after startup; nil returns a clean 503 instead of panic.
type sdagLazyService struct {
	get func() *sdag.Manager
}

func (s sdagLazyService) svc() (sdag.Service, error) {
	if s.get == nil {
		return nil, sdag.NewError(503, "sdag_unavailable", "sdag manager not initialized yet")
	}
	m := s.get()
	if m == nil {
		return nil, sdag.NewError(503, "sdag_unavailable", "sdag manager not initialized yet")
	}
	return m, nil
}

func (s sdagLazyService) ValidateSpec(ctx context.Context, req sdag.ValidateRequest) (*sdag.ValidateResponse, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ValidateSpec(ctx, req)
}

func (s sdagLazyService) StartRun(ctx context.Context, req sdag.StartRunRequest) (*sdag.StartRunResponse, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.StartRun(ctx, req)
}

func (s sdagLazyService) ListRuns(ctx context.Context, status string) ([]sdag.RunSummary, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ListRuns(ctx, status)
}

func (s sdagLazyService) GetRun(ctx context.Context, runID string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.GetRun(ctx, runID)
}

func (s sdagLazyService) PauseRun(ctx context.Context, runID string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.PauseRun(ctx, runID)
}

func (s sdagLazyService) ResumeRun(ctx context.Context, runID string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ResumeRun(ctx, runID)
}

func (s sdagLazyService) CancelRun(ctx context.Context, runID string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.CancelRun(ctx, runID)
}

func (s sdagLazyService) AnswerDecision(ctx context.Context, runID, decisionID, option, note, answeredBy string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.AnswerDecision(ctx, runID, decisionID, option, note, answeredBy)
}

func (s sdagLazyService) RetryNode(ctx context.Context, runID, nodeID, instruction string) (*sdag.DagRunState, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.RetryNode(ctx, runID, nodeID, instruction)
}

func (s sdagLazyService) ListRunEvents(ctx context.Context, runID string, limit int, beforeID int64) ([]sdag.EventLogRecord, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ListRunEvents(ctx, runID, limit, beforeID)
}

func (s sdagLazyService) ListRunAttempts(ctx context.Context, runID, nodeID string, limit int) ([]sdag.AttemptRecord, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ListRunAttempts(ctx, runID, nodeID, limit)
}

func (s sdagLazyService) ListRunDecisions(ctx context.Context, runID string) ([]sdag.DecisionRecord, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.ListRunDecisions(ctx, runID)
}

func (s sdagLazyService) InvokeTool(ctx context.Context, toolName string, args map[string]any) (any, error) {
	svc, err := s.svc()
	if err != nil {
		return nil, err
	}
	return svc.InvokeTool(ctx, toolName, args)
}

// registerSDAGExtensions mounts /api/sdag/mcp, /api/sdag/ (outer httpauth-protected)
// and /sdag-tools/ (loopback + runToken protected) on the wiki API mux.
func registerSDAGExtensions(apiExtensions *[]func(*http.ServeMux), mgrGetter func() *sdag.Manager) {
	if apiExtensions == nil {
		return
	}
	*apiExtensions = append(*apiExtensions, func(mux *http.ServeMux) {
		lazy := sdagLazyService{get: mgrGetter}
		mux.Handle("/api/sdag/mcp", sdag.NewMCPHandler(lazy))
		mux.Handle("/api/sdag/", sdag.NewHTTPHandler(lazy))
		mux.Handle("/sdag-tools/", sdag.NewHTTPHandler(lazy))
		log.Printf("[SDAG] 已注册 /api/sdag/* (httpauth) 与 /sdag-tools/* (loopback+runToken) 路由")
	})
}

func loadOrCreateSDAGSecret(dir string) ([]byte, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "secret.key")
	if b, err := os.ReadFile(p); err == nil && len(strings.TrimSpace(string(b))) >= 32 {
		return []byte(strings.TrimSpace(string(b))), nil
	}
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return nil, err
	}
	txt := hex.EncodeToString(buf)
	if err := os.WriteFile(p, []byte(txt+"\n"), 0o600); err != nil {
		return nil, err
	}
	return []byte(txt), nil
}

func sdagTranscriptLoader(ss statestore.StateStore) func(ctx context.Context, chatID string, limit int) ([]sdag.TranscriptMessage, error) {
	return func(ctx context.Context, chatID string, limit int) ([]sdag.TranscriptMessage, error) {
		if ss == nil || strings.TrimSpace(chatID) == "" {
			return nil, nil
		}
		if limit <= 0 {
			limit = 10
		}
		msgs, err := session.NewStateStoreTranscript(ss, chatID).Load()
		if err != nil {
			return nil, err
		}
		out := make([]sdag.TranscriptMessage, 0, len(msgs))
		for _, m := range msgs {
			role := string(m.Type)
			if role != "user" && role != "assistant" {
				continue
			}
			var sb strings.Builder
			for _, b := range m.Content {
				if b.Type == "text" {
					sb.WriteString(b.Text)
				}
			}
			text := strings.TrimSpace(sb.String())
			if text == "" {
				continue
			}
			out = append(out, sdag.TranscriptMessage{Role: role, Content: text})
		}
		if len(out) > limit {
			out = out[len(out)-limit:]
		}
		return out, nil
	}
}

func webappInternalBaseURL() string {
	if v := strings.TrimSpace(os.Getenv("WEBAPP_INTERNAL_BASE_URL")); v != "" {
		return strings.TrimRight(v, "/")
	}
	return "http://127.0.0.1:4000"
}

// resolveWebappServiceToken finds CLAUDE_AGENT_SERVICE_TOKEN without logging its value.
// claude-go-rc.service may not export it directly; fall back to webapp unit/drop-in files.
func resolveWebappServiceToken() string {
	for _, envKey := range []string{"CLAUDE_AGENT_SERVICE_TOKEN", "CLAUDE_AGENT_WEBAPP_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(envKey)); v != "" {
			return v
		}
	}
	unitDir := filepath.Join(os.Getenv("HOME"), ".config", "systemd", "user")
	files := []string{filepath.Join(unitDir, "webapp-service.service")}
	if dropIns, err := filepath.Glob(filepath.Join(unitDir, "webapp-service.service.d", "*.conf")); err == nil {
		files = append(files, dropIns...)
	}
	for _, f := range files {
		raw, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if !strings.HasPrefix(line, "Environment=") {
				continue
			}
			val := strings.TrimPrefix(line, "Environment=")
			for _, part := range strings.Fields(val) {
				part = strings.Trim(part, `"`)
				for _, k := range []string{"CLAUDE_AGENT_SERVICE_TOKEN", "CLAUDE_AGENT_WEBAPP_TOKEN"} {
					if strings.HasPrefix(part, k+"=") {
						if v := strings.TrimSpace(strings.TrimPrefix(part, k+"=")); v != "" {
							return v
						}
					}
				}
			}
		}
	}
	return ""
}

func initSDAGManager(
	bot *feishu.Bot,
	rcManager *remotecontrol.Manager,
	goalMgr *goal.Manager,
	configStateDir, configCwd string,
	apiPort int,
	modelExists func(alias string) bool,
) (*sdag.Manager, error) {
	stateDir := basedir.ResolveDefault(configStateDir, configCwd)
	sm := bot.Sessions()
	var ss statestore.StateStore
	if sm != nil {
		ss = sm.StateStore()
	}
	var store sdag.Store
	if ss != nil {
		store = sdag.NewKVStore(ss)
	} else {
		log.Printf("[SDAG] WARN statestore unavailable, falling back to in-memory store")
		store = sdag.NewMemStore()
	}
	audit, err := sdag.NewSQLiteAuditStore(filepath.Join(stateDir, "sdag_audit.db"))
	if err != nil {
		log.Printf("[SDAG] WARN audit sqlite open failed (%v), using NopAudit", err)
		audit = sdag.NopAudit()
	}
	secret, err := loadOrCreateSDAGSecret(filepath.Join(stateDir, "sdag"))
	if err != nil {
		return nil, fmt.Errorf("sdag secret init failed: %w", err)
	}

	rawTranscript := sdagTranscriptLoader(ss)
	driverDeps := sdag.DriverDeps{
		RC:      rcManager,
		Workers: sm,
		Goal:    goalMgr,
		Transcript: func(ctx context.Context, sessionID string, limit int) ([]sdag.TranscriptMessage, error) {
			msgs, err := rawTranscript(ctx, sessionID, limit)
			if err == nil && len(msgs) > 0 {
				return msgs, nil
			}
			// Also try goal's transcript helper (shared transcript path) on plain sessionID.
			if !strings.Contains(sessionID, ":w:") {
				gm, gerr := goalTranscriptMessages(ss, sessionID, goal.TranscriptOpts{MaxChars: 256 * 1024})
				if gerr == nil && len(gm) > 0 {
					out := make([]sdag.TranscriptMessage, 0, len(gm))
					for _, m := range gm {
						out = append(out, sdag.TranscriptMessage{Role: m.Role, Content: m.Content})
					}
					if len(out) > limit {
						out = out[len(out)-limit:]
					}
					return out, nil
				}
			}
			return msgs, err
		},
		SessionInfo: func(sessionID string) (string, string, string) {
			if sm == nil || sm.SessionHost() == nil {
				return "", "", ""
			}
			sp, err := sm.SessionHost().Get(sessionID)
			if err != nil {
				return "", "", ""
			}
			return sp.PermissionMode, sp.ModelAlias, sp.Cwd
		},
		PlaneForSession: func(sessionID string) string {
			if sm != nil && sm.SessionHost() != nil {
				if sp, err := sm.SessionHost().Get(sessionID); err == nil && strings.EqualFold(strings.TrimSpace(sp.ExecutionTrack), "bunny") {
					return "bunny"
				}
			}
			return "rc"
		},
		Logf: log.Printf,
	}

	toolsBaseURL := fmt.Sprintf("http://127.0.0.1:%d/sdag-tools", apiPort)
	mgr, err := sdag.NewManager(sdag.ManagerDeps{
		Store:          store,
		Audit:          audit,
		Driver:         sdag.NewNodeDriver(driverDeps),
		GateRunner:     sdag.NewGateRunner(),
		StepFn:         sdag.Step,
		ValidateSpecFn: sdag.ValidateSpec,
		RenderWakeFn:   sdag.RenderWake,
		ModelExists:    modelExists,
		ToolsBaseURL:   toolsBaseURL,
		SecretKey:      secret,
		ProvisionSession: func(ctx context.Context, req sdag.ProvisionRequest) (sdag.ResolvedSession, error) {
			var out sdag.ResolvedSession
			body, err := json.Marshal(req)
			if err != nil {
				return out, err
			}
			url := webappInternalBaseURL() + "/internal/sdag/provision-session"
			httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
			if err != nil {
				return out, err
			}
			httpReq.Header.Set("Content-Type", "application/json")
			if tok := resolveWebappServiceToken(); tok != "" {
				httpReq.Header.Set("X-Webapp-Service-Token", tok)
			}
			client := &http.Client{Timeout: 30 * time.Second}
			resp, err := client.Do(httpReq)
			if err != nil {
				return out, sdag.NewError(502, "session_provision_failed", err.Error())
			}
			defer resp.Body.Close()
			data, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
			if resp.StatusCode < 200 || resp.StatusCode >= 300 {
				return out, sdag.NewError(resp.StatusCode, "session_provision_failed", strings.TrimSpace(string(data)))
			}
			if err := json.Unmarshal(data, &out); err != nil {
				return out, err
			}
			return out, nil
		},
		Logf: log.Printf,
	})
	if err != nil {
		_ = audit.Close()
		return nil, err
	}
	if err := mgr.Start(context.Background()); err != nil {
		log.Printf("[SDAG] WARN manager Start returned: %v", err)
	}
	log.Printf("[SDAG] sdag Manager 已启动 (toolsBase=%s, stateDir=%s)", toolsBaseURL, stateDir)
	return mgr, nil
}

var _ = errors.Is
