package botapi

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botdesk"
	"github.com/anthropic/claude-go/pkg/botorch"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// readSSEFrames 在后台读取 SSE 帧并推送到 channel，读失败或 ctx 结束时关闭 channel。
func readSSEFrames(t *testing.T, resp *http.Response) <-chan string {
	t.Helper()
	ch := make(chan string, 64)
	go func() {
		defer close(ch)
		reader := bufio.NewReader(resp.Body)
		var cur strings.Builder
		for {
			line, err := reader.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				if cur.Len() > 0 {
					s := cur.String()
					cur.Reset()
					select {
					case ch <- s:
					default:
					}
				}
				continue
			}
			cur.WriteString(line + "\n")
		}
	}()
	return ch
}

func collectSSEType(ch <-chan string, evType string, timeout time.Duration) (botcontract.Event, bool) {
	deadline := time.After(timeout)
	for {
		select {
		case <-deadline:
			return botcontract.Event{}, false
		case frame, ok := <-ch:
			if !ok {
				return botcontract.Event{}, false
			}
			var ev botcontract.Event
			for _, line := range strings.Split(frame, "\n") {
				if strings.HasPrefix(line, "data: ") {
					_ = json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &ev)
				}
			}
			if ev.Type == evType {
				return ev, true
			}
		}
	}
}

func countSubjectUpdated(evs []botcontract.Event, key string) int {
	n := 0
	for _, ev := range evs {
		if ev.Type == botcontract.EventSubjectUpdated && ev.EntityID == key {
			n++
		}
	}
	return n
}

func TestPeriodicProjectEmitsSubjectUpdatedAndStreamsSSE(t *testing.T) {
	st, err := botstore.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	var mu sync.Mutex
	obs := []botcontract.SubjectObservation{{
		Key: "live_sess_x1", Kind: botcontract.KindClaudeSession, Species: botcontract.SpeciesOtter,
		Name: "实时水獭", SessionID: "x1", Busy: true, Steer: true, Supplement: true,
		LastText: "正在执行会话回合",
	}}
	projector := botdesk.NewProjector(st, func(context.Context, string) []botcontract.SubjectObservation {
		mu.Lock()
		defer mu.Unlock()
		out := make([]botcontract.SubjectObservation, len(obs))
		copy(out, obs)
		return out
	})

	srv, err := New(Deps{
		Store:     st,
		Projector: projector,
		Secret:    testSecret,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	ctx := context.Background()
	const uid = "u_sse_live"

	// 1. 周期循环调用 Project（不经过任何事件触发）→ 新发现的 live subject 写入 event_log。
	if _, err := srv.project(ctx, uid); err != nil {
		t.Fatalf("project #1: %v", err)
	}
	evs, err := st.EventsAfter(ctx, uid, 0, 200)
	if err != nil {
		t.Fatal(err)
	}
	if n := countSubjectUpdated(evs, "live_sess_x1"); n != 1 {
		t.Fatalf("expected 1 subject.updated after first project, got %d (%+v)", n, evs)
	}
	// 不同 user 无事件泄漏。
	otherEvs, _ := st.EventsAfter(ctx, "u_someone_else", 0, 200)
	for _, ev := range otherEvs {
		if ev.Type == botcontract.EventSubjectUpdated && ev.EntityID == "live_sess_x1" {
			t.Fatalf("subject.updated leaked to another user: %+v", ev)
		}
	}

	// 2. 内容不变的重复周期 Project → 不重复产生 subject.updated（无事件风暴）。
	if _, err := srv.project(ctx, uid); err != nil {
		t.Fatal(err)
	}
	evs2, _ := st.EventsAfter(ctx, uid, 0, 200)
	if len(evs2) != len(evs) {
		t.Fatalf("unchanged project should not append events: before=%d after=%d", len(evs), len(evs2))
	}

	// 3. 真实 SSE 连接（after=最新游标）→ 后续周期 Project 的变化经 event_log 推到 SSE。
	latest, _ := st.LatestSeq(ctx, uid)
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	uri := "/api/bot/stream?after=" + strconv.FormatInt(latest, 10)
	signed := signRequest(t, srv, testSecret, http.MethodGet, uri, uid, nil, "", "")
	req, err := http.NewRequest(http.MethodGet, ts.URL+uri, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header = signed.Header.Clone()
	resp, err := ts.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("SSE status %d", resp.StatusCode)
	}
	frames := readSSEFrames(t, resp)

	mu.Lock()
	obs[0].LastText = "运行中 · kimi:k3.2-flash"
	mu.Unlock()
	if _, err := srv.project(ctx, uid); err != nil {
		t.Fatal(err)
	}
	ev, ok := collectSSEType(frames, botcontract.EventSubjectUpdated, 3*time.Second)
	if !ok || ev.EntityID != "live_sess_x1" {
		t.Fatalf("SSE did not deliver subject.updated for changed live subject: ok=%v ev=%+v", ok, ev)
	}

	// 4. Bootstrap（不手动 project）立即投影并拿到最新 live subject。
	mu.Lock()
	obs = append(obs, botcontract.SubjectObservation{
		Key: "live_sess_x2", Kind: botcontract.KindClaudeSession, Species: botcontract.SpeciesOtter,
		Name: "刚启动", SessionID: "x2", Busy: true,
	})
	mu.Unlock()
	rec := doSigned(t, srv, http.MethodGet, "/api/desk/bootstrap", uid, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("bootstrap status %d body %s", rec.Code, rec.Body.String())
	}
	boot := decodeResp[struct {
		Data botcontract.BootstrapData `json:"data"`
	}](t, rec)
	foundX2 := false
	for _, s := range boot.Data.Subjects {
		if s.Key == "live_sess_x2" && s.State == botcontract.SubjectRunning {
			foundX2 = true
		}
	}
	if !foundX2 {
		t.Fatalf("Bootstrap did not immediately project live_sess_x2: %+v", boot.Data.Subjects)
	}
}

// botLiveHost 是 botapi 测试用的极简 sessionapi.Host（记录写接口调用）。
type botLiveHost struct {
	mu         sync.Mutex
	specs      map[string]sessionapi.Spec
	busy       map[string]bool
	writeCalls int
}

func (h *botLiveHost) Ensure(sp sessionapi.Spec) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.writeCalls++
	h.specs[sp.ID] = sp
	return nil
}
func (h *botLiveHost) CreateIfAbsent(sp sessionapi.Spec, _ string) error {
	return h.Ensure(sp)
}
func (h *botLiveHost) List() []sessionapi.Spec {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]sessionapi.Spec, 0, len(h.specs))
	for _, sp := range h.specs {
		out = append(out, sp)
	}
	return out
}
func (h *botLiveHost) Get(id string) (sessionapi.Spec, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.specs[id], nil
}
func (h *botLiveHost) Delete(string) error { h.writeCalls++; return nil }
func (h *botLiveHost) Clear(string) error  { h.writeCalls++; return nil }
func (h *botLiveHost) Busy(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.busy[id]
}
func (h *botLiveHost) Reserve(string) (string, error) { h.writeCalls++; return "", nil }
func (h *botLiveHost) Run(context.Context, string, string) (string, error) {
	h.writeCalls++
	return "", nil
}
func (h *botLiveHost) Tokens(string) (*sessionapi.Usage, error) { return nil, nil }

func (h *botLiveHost) setBusy(id string, b bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.busy[id] = b
}

func TestLiveSessionEndToEndAppearsAndDisappears(t *testing.T) {
	st, err := botstore.Open(filepath.Join(t.TempDir(), "bot.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	const uid = "u_e2e_live"

	host := &botLiveHost{
		specs: map[string]sessionapi.Spec{
			"sess_run": {ID: "sess_run", Name: "外部 CLI 会话", App: "cli", ModelAlias: "kimi:k3.2-flash"},
			"sess_occ": {ID: "sess_occ", Name: "已被 bot 占用"},
		},
		busy: map[string]bool{"sess_run": true, "sess_occ": true},
	}
	// 已登记 bot subject 占用 sess_occ。
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
		Key: "bot_occ", Kind: botcontract.KindBot, SessionID: "sess_occ", Name: "已登记bot",
	}); err != nil {
		t.Fatal(err)
	}

	reg := botorch.NewRegistry(botorch.Deps{
		Store: st,
		Host:  host,
		ObserveExtra: func(ctx context.Context, userID string) []botcontract.SubjectObservation {
			return botorch.LiveSessionObservations(ctx, host, st, userID)
		},
	})
	projector := botdesk.NewProjector(st, reg.ObserveAll)
	srv, err := New(Deps{Store: st, Projector: projector, Secret: testSecret})
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	bootstrapSubjects := func() []botcontract.Subject {
		rec := doSigned(t, srv, http.MethodGet, "/api/desk/bootstrap", uid, nil)
		if rec.Code != http.StatusOK {
			t.Fatalf("bootstrap %d: %s", rec.Code, rec.Body.String())
		}
		return decodeResp[struct {
			Data botcontract.BootstrapData `json:"data"`
		}](t, rec).Data.Subjects
	}
	findKey := func(subs []botcontract.Subject, key string) (botcontract.Subject, bool) {
		for _, s := range subs {
			if s.Key == key {
				return s, true
			}
		}
		return botcontract.Subject{}, false
	}

	subs := bootstrapSubjects()
	s1, ok := findKey(subs, "live_sess_sess_run")
	if !ok || s1.State != botcontract.SubjectRunning || s1.Bubble != "运行中 · kimi:k3.2-flash" {
		t.Fatalf("expected live_sess_sess_run running in bootstrap, got %+v", subs)
	}
	if _, ok := findKey(subs, "live_sess_sess_occ"); ok {
		t.Fatalf("session occupied by registered bot must not produce duplicate live_sess_: %+v", subs)
	}

	// 连续多轮投影不得闪现/重建（UpdatedSeq 保持稳定，claudeSessionAdapter 不回放干扰）。
	for i := 0; i < 3; i++ {
		if _, err := srv.project(ctx, uid); err != nil {
			t.Fatalf("project #%d: %v", i, err)
		}
		subs = bootstrapSubjects()
		cur, ok := findKey(subs, "live_sess_sess_run")
		if !ok || cur.UpdatedSeq != s1.UpdatedSeq {
			t.Fatalf("live_sess_ flapped on round %d: first=%+v now=%+v all=%+v", i, s1, cur, subs)
		}
	}

	// 会话结束（Busy=false）→ 下一轮 Project 自动清理，不再残留。
	host.setBusy("sess_run", false)
	if _, err := srv.project(ctx, uid); err != nil {
		t.Fatal(err)
	}
	subs = bootstrapSubjects()
	if _, ok := findKey(subs, "live_sess_sess_run"); ok {
		t.Fatalf("finished live session must be removed from subjects/bootstrap: %+v", subs)
	}

	// 再次 Busy → 重新出现。
	host.setBusy("sess_run", true)
	if _, err := srv.project(ctx, uid); err != nil {
		t.Fatal(err)
	}
	subs = bootstrapSubjects()
	if _, ok := findKey(subs, "live_sess_sess_run"); !ok {
		t.Fatalf("re-started session should reappear: %+v", subs)
	}

	if host.writeCalls != 0 {
		t.Fatalf("must not call Ensure/Reserve/Run/Delete on host, got %d", host.writeCalls)
	}
}
