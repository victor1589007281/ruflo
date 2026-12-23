package botorch

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// guardHost 包装 fakeHost，记录任何写/执行型接口的调用次数，确保观测只读。
type guardHost struct {
	*fakeHost
	writeCalls atomic.Int32
}

func (h *guardHost) Ensure(spec sessionapi.Spec) error {
	h.writeCalls.Add(1)
	return h.fakeHost.Ensure(spec)
}
func (h *guardHost) CreateIfAbsent(spec sessionapi.Spec, hash string) error {
	h.writeCalls.Add(1)
	return h.fakeHost.CreateIfAbsent(spec, hash)
}
func (h *guardHost) Delete(id string) error {
	h.writeCalls.Add(1)
	return h.fakeHost.Delete(id)
}
func (h *guardHost) Clear(id string) error {
	h.writeCalls.Add(1)
	return h.fakeHost.Clear(id)
}
func (h *guardHost) Reserve(id string) (string, error) {
	h.writeCalls.Add(1)
	return h.fakeHost.Reserve(id)
}
func (h *guardHost) Run(ctx context.Context, id, text string) (string, error) {
	h.writeCalls.Add(1)
	return h.fakeHost.Run(ctx, id, text)
}

func liveOpenStore(t *testing.T) *botstore.Store {
	t.Helper()
	st, err := botstore.Open(t.TempDir() + "/bot.db")
	if err != nil {
		t.Fatalf("botstore.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func TestLiveSessionObservationsNilAndCanceled(t *testing.T) {
	st := liveOpenStore(t)
	h := &guardHost{fakeHost: newFakeHost()}
	h.addSpec("s1")
	h.setBusy("s1", true)

	for _, tc := range []struct {
		name string
		ctx  context.Context
		host sessionapi.Host
		st   *botstore.Store
	}{
		{"nil host", context.Background(), nil, st},
		{"nil store", context.Background(), h, nil},
		{"both nil", context.Background(), nil, nil},
	} {
		got := LiveSessionObservations(tc.ctx, tc.host, tc.st, "u1")
		if got == nil || len(got) != 0 {
			t.Fatalf("%s: expected non-nil empty slice, got %#v", tc.name, got)
		}
	}

	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	got := LiveSessionObservations(cctx, h, st, "u1")
	if got == nil || len(got) != 0 {
		t.Fatalf("canceled ctx: expected non-nil empty slice, got %#v", got)
	}
	if n := h.writeCalls.Load(); n != 0 {
		t.Fatalf("must never call write/exec host methods, got %d", n)
	}
}

func TestLiveSessionObservationsFiltersAndFields(t *testing.T) {
	st := liveOpenStore(t)
	ctx := context.Background()
	const uid = "u_live_1"

	h := &guardHost{fakeHost: newFakeHost()}
	put := func(sp sessionapi.Spec, busy bool) {
		if err := h.Ensure(sp); err != nil {
			t.Fatal(err)
		}
		h.setBusy(sp.ID, busy)
	}
	put(sessionapi.Spec{ID: "", Name: "empty"}, true)
	put(sessionapi.Spec{ID: botcontract.SuperBotSessionID, Name: "头狼"}, true)
	put(sessionapi.Spec{ID: "sess_not_busy", Name: "空闲"}, false)
	put(sessionapi.Spec{ID: "sess_taken_bot", Name: "bot占用"}, true)
	put(sessionapi.Spec{ID: "sess_taken_sess", Name: "session占用"}, true)
	put(sessionapi.Spec{ID: "sess_model", Name: "写代码水獭", App: "webapp", ModelAlias: "kimi:k3.2-flash"}, true)
	put(sessionapi.Spec{ID: "sess_plain"}, true)
	longID := "sess_very_long_identifier_that_exceeds_twenty_eight_chars_0123456789"
	longName := strings.Repeat("水", 40)
	longApp := strings.Repeat("app", 30)
	put(sessionapi.Spec{ID: longID, Name: longName, App: longApp, ModelAlias: "m:1"}, true)
	h.writeCalls.Store(0) // 只统计 LiveSessionObservations 内的调用

	// 已登记占用：bot 类 subject 占用 sess_taken_bot，claude_session 类占用 sess_taken_sess。
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
		Key: "bot_taken", Kind: botcontract.KindBot, SessionID: "sess_taken_bot",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
		Key: "cs_taken", Kind: botcontract.KindClaudeSession, SessionID: "sess_taken_sess",
	}); err != nil {
		t.Fatal(err)
	}
	// 其他 user 的占用不能影响本 user。
	if err := st.UpsertSubjectSpec(ctx, "u_other", botcontract.Subject{
		Key: "bot_other_user", Kind: botcontract.KindBot, SessionID: "sess_model",
	}); err != nil {
		t.Fatal(err)
	}
	// 上一轮自己投影的 live_sess_ 行不能把自己算成「已占用」。
	if err := st.UpsertSubjectSpec(ctx, uid, botcontract.Subject{
		Key: LiveSessionKeyPrefix + "sess_plain", Kind: botcontract.KindClaudeSession, SessionID: "sess_plain",
	}); err != nil {
		t.Fatal(err)
	}

	out := LiveSessionObservations(ctx, h, st, uid)
	if out == nil {
		t.Fatal("expected non-nil slice")
	}
	bySess := make(map[string]botcontract.SubjectObservation, len(out))
	for _, o := range out {
		bySess[o.SessionID] = o
	}

	for _, forbidden := range []string{"", botcontract.SuperBotSessionID, "sess_not_busy", "sess_taken_bot", "sess_taken_sess"} {
		if _, ok := bySess[forbidden]; ok {
			t.Fatalf("session %q should have been excluded, got %+v", forbidden, out)
		}
	}
	if len(bySess) != 3 {
		t.Fatalf("expected 3 live sessions, got %d (%+v)", len(bySess), out)
	}

	o1, ok := bySess["sess_model"]
	if !ok {
		t.Fatal("sess_model missing (other user's occupied SessionID must not block)")
	}
	if o1.Key != "live_sess_sess_model" || o1.Kind != botcontract.KindClaudeSession ||
		o1.Species != botcontract.SpeciesOtter || o1.Name != "写代码水獭" || o1.Role != "会话 · webapp" ||
		o1.Host != "local" || o1.Color != "#0284c7" || !o1.Busy || !o1.Steer || !o1.Supplement ||
		o1.RawStatus != "running" || o1.LastText != "运行中 · kimi:k3.2-flash" || o1.Progress != nil {
		t.Fatalf("unexpected observation fields for sess_model: %+v", o1)
	}

	o2 := bySess["sess_plain"]
	if o2.Name != "sess_plain" || o2.Role != "claude-go 会话" || o2.LastText != "正在执行会话回合" || o2.Key != "live_sess_sess_plain" {
		t.Fatalf("fallback fields wrong for sess_plain: %+v", o2)
	}

	o3 := bySess[longID]
	if o3.Key != "live_sess_"+longID {
		t.Fatalf("Key must not be truncated: %q", o3.Key)
	}
	if r := []rune(o3.Name); len(r) != 28 || string(r) != strings.Repeat("水", 28) {
		t.Fatalf("Name rune truncation wrong: %q (len=%d)", o3.Name, len(r))
	}
	if len([]rune(o3.Role)) > liveSessionRoleMaxRunes || !strings.HasPrefix(o3.Role, "会话 · ") {
		t.Fatalf("Role truncation wrong: %q", o3.Role)
	}
	if n := h.writeCalls.Load(); n != 0 {
		t.Fatalf("LiveSessionObservations called %d write/exec methods", n)
	}
}

func TestClaudeSessionAdapterSkipsLiveSessionPrefix(t *testing.T) {
	st := liveOpenStore(t)
	ctx := context.Background()
	if _, err := st.UpsertSubjects(ctx, "u1", []botcontract.Subject{{
		Key: "live_sess_sx", Kind: botcontract.KindClaudeSession, SessionID: "sx",
	}}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertSubjectSpec(ctx, "u1", botcontract.Subject{
		Key: "cs_normal", Kind: botcontract.KindClaudeSession, SessionID: "sy",
	}); err != nil {
		t.Fatal(err)
	}
	h := newFakeHost()
	h.addSpec("sx")
	h.addSpec("sy")

	a := &claudeSessionAdapter{baseAdapter{deps: Deps{Store: st, Host: h}}}
	obs, err := a.Observe(ctx, "u1")
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range obs {
		if strings.HasPrefix(o.Key, LiveSessionKeyPrefix) {
			t.Fatalf("claudeSessionAdapter must not replay live_sess_ rows, got %+v", obs)
		}
	}
	if len(obs) != 1 || obs[0].Key != "cs_normal" {
		t.Fatalf("expected only cs_normal, got %+v", obs)
	}
}
