package botruntime

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// TestBunnyColleagueTrackDispatchAndConcurrency 验证：使用真实 WebappExecutor 时，
// 同事会话默认声明 executionTrack=bunny + permMode=bypass，并且同一 bunny 会话的
// 并发回合不再被本地 session gate / L1 / L2 串行化（并发槽由远端 bunny 池控制）。
func TestBunnyColleagueTrackDispatchAndConcurrency(t *testing.T) {
	var mu sync.Mutex
	ensureBodies := []map[string]any{}
	runningSim := 0
	maxRunningSim := 0

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		if r.URL.Path == "/internal/claude-agent-sessions/ensure" {
			mu.Lock()
			var b map[string]any
			_ = json.Unmarshal(raw, &b)
			ensureBodies = append(ensureBodies, b)
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"binding_key":"` + b["bindingKey"].(string) + `","session_id":"` + b["bindingKey"].(string) + `","template":"desk.bot-rc","template_hash":"h1","remote_backend":"claude-go","executionTrack":"bunny","model":"kimi:k3.2-flash"}`))
			return
		}
		if r.Method == http.MethodPost {
			mu.Lock()
			runningSim++
			if runningSim > maxRunningSim {
				maxRunningSim = runningSim
			}
			mu.Unlock()
			time.Sleep(250 * time.Millisecond)
			mu.Lock()
			runningSim--
			mu.Unlock()
			_, _ = w.Write([]byte(`{"ok":true,"id":"turn-` + time.Now().Format("150405.000") + `","status":"succeeded","reply":"done"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"status":"succeeded","reply":"done"}`))
	}))
	defer srv.Close()
	_ = srv

	t.Setenv("CLAUDE_AGENT_WEBAPP_URL", srv.URL)
	t.Setenv("CLAUDE_AGENT_WEBAPP_TOKEN", "tok-bunny-test")
	wx := sessionapi.NewWebappExecutor()

	st := openTestStore(t)
	r, err := New(st, newFakeExecutor(), Config{
		WorkerExecutor:    wx,
		Cwd:               t.TempDir(),
		MaxConcurrentRuns: 2,
		MaxTurnSlots:      2,
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.colleagueTrack != "bunny" {
		t.Fatalf("default colleagueTrack want bunny, got %q", r.colleagueTrack)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var runIDs []string
	for i := 0; i < 3; i++ {
		run, _, err := r.Dispatch(ctx, "u1", botcontract.DispatchRequest{
			Prompt:      "并发任务",
			SubjectKey:  "subj-bunny-parallel",
			SubjectKind: botcontract.KindBot,
		})
		if err != nil {
			t.Fatalf("Dispatch %d failed: %v", i, err)
		}
		runIDs = append(runIDs, run.ID)
	}

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		done := 0
		for _, id := range runIDs {
			run, gerr := r.st.GetRun(ctx, "u1", id)
			if gerr == nil && run != nil && run.State == botcontract.RunStateCompleted {
				done++
			}
		}
		if done == len(runIDs) {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}

	mu.Lock()
	defer mu.Unlock()
	if maxRunningSim < 2 {
		t.Fatalf("expected >=2 concurrent turns on same bunny session, got max=%d", maxRunningSim)
	}
	if len(ensureBodies) == 0 {
		t.Fatal("no ensure calls recorded")
	}
	b := ensureBodies[0]
	if b["executionTrack"] != "bunny" {
		t.Fatalf("ensure body executionTrack=%v, want bunny", b["executionTrack"])
	}
	if b["permMode"] != "bypass" {
		t.Fatalf("ensure body permMode=%v, want bypass", b["permMode"])
	}
}

func TestBunnyColleagueTrackOptOut(t *testing.T) {
	wx := sessionapi.NewWebappExecutor()
	r, err := New(openTestStore(t), newFakeExecutor(), Config{
		WorkerExecutor:          wx,
		ColleagueExecutionTrack: "rc",
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.colleagueTrack != "rc" || r.bunnyWorkerCapable() {
		t.Fatalf("expected rc track opt-out to disable bunnyWorkerCapable")
	}
	spec := r.withColleagueTrack(sessionapi.Spec{Template: BotRcTemplate, Backend: "webapp-claude-go-rc"})
	if spec.ExecutionTrack != "rc" {
		t.Fatalf("spec.ExecutionTrack=%q want rc", spec.ExecutionTrack)
	}
}

func TestSpecExecutionTrackDoesNotAffectSpecHash(t *testing.T) {
	a := sessionapi.Spec{ID: "s1", Name: "n", ToolProfile: "coding"}
	b := a
	b.ExecutionTrack = "bunny"
	if sessionapi.SpecHash(a) != sessionapi.SpecHash(b) {
		t.Fatal("SpecHash must not change with ExecutionTrack")
	}
}
