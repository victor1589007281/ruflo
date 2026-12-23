package remotecontrol

import (
	"context"
	"fmt"
	"os"
	"sync"
	"syscall"
	"testing"
	"time"
)

// wp5CheckingBus 包装 Bus，在发布 interrupted 帧的同一时刻检查磁盘 Store 是否已持久化中断状态。
type wp5CheckingBus struct {
	Bus
	store                  Store
	mu                     sync.Mutex
	sawInterruptedPublish  bool
	persistedBeforePublish bool
}

func (b *wp5CheckingBus) Publish(msgType string, fields map[string]any) (Frame, error) {
	if msgType == MsgInterrupted {
		st, err := b.store.Load()
		b.mu.Lock()
		b.sawInterruptedPublish = true
		b.persistedBeforePublish = err == nil && st != nil && st.Phase == PhaseInterrupted &&
			st.Interrupted != nil && st.Interrupted.Reason == "server_restart" && !st.Busy
		b.mu.Unlock()
	}
	return b.Bus.Publish(msgType, fields)
}

func TestWP5FlockAndRestore(t *testing.T) {
	t.Run("flock-contention-and-release", func(t *testing.T) {
		dir := t.TempDir()
		m1 := wp5NewTestManager(t, dir, wp5Secret)
		m2 := wp5NewTestManager(t, dir, wp5Secret)
		sid := "wp5_flock_sess"

		if rec := wp5DoReq(m1, "GET", sid, []string{"state"}, wp5Secret, nil, nil); rec.Code != 200 {
			t.Fatalf("m1 load: %d", rec.Code)
		}
		// 记录 lock 文件 inode，证明全程未 unlink
		var stBefore syscall.Stat_t
		lockPath := dir + "/" + sid + ".lock"
		if err := syscall.Stat(lockPath, &stBefore); err != nil {
			t.Fatal(err)
		}

		// 第二个 Manager 拿同一会话 → 冲突 409，不双管
		rec2 := wp5DoReq(m2, "GET", sid, []string{"state"}, wp5Secret, nil, nil)
		if rec2.Code != 409 {
			t.Fatalf("m2 same session: want 409, got %d body=%s", rec2.Code, rec2.Body.String())
		}
		if te, ok := m2.LocalTurnEngine(sid); ok || te != nil {
			t.Fatal("m2 should not hold LocalTurnEngine for flock-conflicted session")
		}
		if ids := m2.SessionIDs(); len(ids) != 0 {
			t.Fatalf("m2 SessionIDs should be empty, got %v", ids)
		}
		// m2 RestoreAll 也不得抢锁恢复该会话
		m2.RestoreAll(context.Background())
		if ids := m2.SessionIDs(); len(ids) != 0 {
			t.Fatalf("m2 RestoreAll must skip flock-held session: %v", ids)
		}

		// 同一 Manager 并发首次加载同一 sid → 只建一个 entry，全部成功
		sidConc := "wp5_flock_conc"
		var wg sync.WaitGroup
		codes := make([]int, 12)
		for i := 0; i < 12; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				codes[i] = wp5DoReq(m1, "GET", sidConc, []string{"state"}, wp5Secret, nil, nil).Code
			}(i)
		}
		wg.Wait()
		for i, c := range codes {
			if c != 200 {
				t.Fatalf("concurrent load #%d status=%d", i, c)
			}
		}
		countID := 0
		for _, id := range m1.SessionIDs() {
			if id == sidConc {
				countID++
			}
		}
		if countID != 1 {
			t.Fatalf("sidConc loaded %d times", countID)
		}

		m1.Shutdown(context.Background())

		// m1 释放锁后 m2 可加载成功
		if rec := wp5DoReq(m2, "GET", sid, []string{"state"}, wp5Secret, nil, nil); rec.Code != 200 {
			t.Fatalf("m2 load after m1 shutdown: want 200, got %d", rec.Code)
		}
		var stAfter syscall.Stat_t
		if err := syscall.Stat(lockPath, &stAfter); err != nil {
			t.Fatalf(".lock file was unlinked! %v", err)
		}
		if stAfter.Ino != stBefore.Ino {
			t.Fatalf(".lock inode changed (unlinked): before=%d after=%d", stBefore.Ino, stAfter.Ino)
		}
		_ = m1.SessionIDs() // Shutdown 后查询安全
	})

	t.Run("tier2-busy-restart-interrupted-then-resume", func(t *testing.T) {
		dir := t.TempDir()
		sid := "wp5_restore_tier2"
		store, err := NewStateStore(dir, sid)
		if err != nil {
			t.Fatal(err)
		}
		base := time.Now().Add(-2 * time.Minute)
		st := DefaultPersistedState(sid)
		st.Busy = true
		st.Phase = PhaseRunning
		st.OwnerApp = "webapp"
		st.OwnerKey = "user:42"
		st.Turn = &TurnInfo{ID: "turn-crash", StartedAt: base, LastUserText: "长跑任务"}
		st.Outbox = []OutboxItem{
			{ItemID: "it-run", TurnID: "turn-crash", Text: "长跑任务", Status: "running", EnqueuedAt: base},
			{ItemID: "it-q", TurnID: "turn-q", Text: "排队的下一条", Status: "queued", EnqueuedAt: base.Add(time.Second)},
		}
		st.Pending = []PendingItem{
			{ID: "perm-orphan", Kind: "permission", ToolName: "Bash", Status: "pending", CreatedAt: base, ExpiresAt: time.Now().Add(10 * time.Minute)},
		}
		st.Config.RunnerMode = RunnerModeInProcess
		if err := store.Save(st); err != nil {
			t.Fatal(err)
		}

		var checkBus *wp5CheckingBus
		fake := wp5NewFakeRunner()
		m := wp5NewCustomManager(t, dir, wp5Secret, nil, fake, func(mm *Manager) {
			// 在 entry 初始化完成前挂上检查 bus（testOnTurnEngine 在 initEntry 内同步调用）
			prevHook := mm.testOnTurnEngine
			mm.testOnTurnEngine = func(s string, te TurnEngine) {
				if s == sid {
					if e, ok := mm.getLoadedEntry(s); ok {
						cb := &wp5CheckingBus{Bus: e.bus, store: e.store}
						checkBus = cb
						e.bus = cb
						if tc, ok := te.(*TurnController); ok {
							tc.deps.Bus = cb
						}
					}
				}
				if prevHook != nil {
					prevHook(s, te)
				}
			}
		})

		m.RestoreAll(context.Background())

		// 用全新的 StateStore 直接读磁盘验证持久化
		diskStore, _ := NewStateStore(dir, sid)
		diskSt, err := diskStore.Load()
		if err != nil || diskSt == nil {
			t.Fatalf("reload disk state: %v", err)
		}
		if diskSt.Phase != PhaseInterrupted || diskSt.Busy {
			t.Fatalf("disk state after tier2: phase=%q busy=%v", diskSt.Phase, diskSt.Busy)
		}
		if diskSt.Interrupted == nil || diskSt.Interrupted.Reason != "server_restart" {
			t.Fatalf("Interrupted = %+v, want reason=server_restart", diskSt.Interrupted)
		}
		if diskSt.Interrupted.TurnID != "turn-crash" || diskSt.Interrupted.LastUserText != "长跑任务" {
			t.Fatalf("Interrupted details = %+v", diskSt.Interrupted)
		}
		if diskSt.Runner.Alive {
			t.Fatal("Runner.Alive should be false after inprocess crash")
		}
		if len(diskSt.Pending) != 0 || len(diskSt.PendingQuestions) != 0 {
			t.Fatalf("pending not cleared: %+v", diskSt.Pending)
		}
		var runSt, qSt string
		for _, it := range diskSt.Outbox {
			if it.ItemID == "it-run" {
				runSt = it.Status
			}
			if it.ItemID == "it-q" {
				qSt = it.Status
			}
		}
		if runSt != "cancelled" || qSt != "queued" {
			t.Fatalf("outbox statuses: running->%q queued->%q (want cancelled/queued)", runSt, qSt)
		}

		// persist-before-publish：发布 interrupted 帧时刻磁盘已落盘 + NDJSON 里确有该帧
		if checkBus == nil {
			t.Fatal("checkBus not installed")
		}
		checkBus.mu.Lock()
		sawPub, persistedOK := checkBus.sawInterruptedPublish, checkBus.persistedBeforePublish
		checkBus.mu.Unlock()
		if !sawPub || !persistedOK {
			t.Fatalf("persist-before-publish violated: sawPublish=%v persistedAtPublish=%v", sawPub, persistedOK)
		}
		frames, _, err := diskStore.ReadNDJSONTail(0)
		if err != nil {
			t.Fatal(err)
		}
		interruptedFrames := 0
		for _, f := range frames {
			if f.Msg["type"] == MsgInterrupted {
				interruptedFrames++
				if f.Msg["reason"] != "server_restart" {
					t.Fatalf("interrupted frame reason = %v", f.Msg["reason"])
				}
			}
		}
		if interruptedFrames != 1 {
			t.Fatalf("interrupted NDJSON frame count = %d, want 1", interruptedFrames)
		}

		// 已中断会话不因首次 HandleRC 懒 Ensure 或 RestoreAll 自动重放（runner 不被调用）
		m.RestoreAll(context.Background())
		if n := wp5PublishCount(m, sid, MsgInterrupted); n != 1 {
			t.Fatalf("repeated RestoreAll duplicated interrupted frame: %d", n)
		}
		if runs, _ := fake.snapshot(); runs != 0 {
			t.Fatalf("interrupted session auto-ran turns on restore: %d", runs)
		}

		// GET /rc/interrupted 与 GET /rc/state（owner 保留）
		recIntInfo := wp5DoReq(m, "GET", sid, []string{"interrupted"}, wp5Secret, nil, nil)
		if recIntInfo.Code != 200 {
			t.Fatalf("GET interrupted: %d", recIntInfo.Code)
		}
		interObj := wp5JSONBody(t, recIntInfo)["interrupted"].(map[string]any)
		if interObj["reason"] != "server_restart" {
			t.Fatalf("interrupted endpoint body: %v", interObj)
		}
		recOwner := wp5DoReq(m, "GET", sid, []string{"state"}, wp5WebappToken, map[string]string{"X-RC-User": "42"}, nil)
		if recOwner.Code != 200 || wp5JSONBody(t, recOwner)["ownerKey"] != "user:42" {
			t.Fatalf("owner lost on tier2: %d %s", recOwner.Code, recOwner.Body.String())
		}

		// /rc/resume 用 fake runner 恢复执行
		recResume := wp5DoReq(m, "POST", sid, []string{"resume"}, wp5WebappToken, map[string]string{"X-RC-User": "42"}, map[string]any{"instruction": "接着干"})
		if recResume.Code != 202 || wp5JSONBody(t, recResume)["ok"] != true {
			t.Fatalf("resume: %d %s", recResume.Code, recResume.Body.String())
		}
		// WP3 Resume 解锁泵后先按 FIFO 消费保留的 queued 项，再执行新 instruction；
		// 两者都应被 fake runner 执行。
		seenResumeMsg, seenQueued := false, false
		deadlineResume := time.After(3 * time.Second)
		for !(seenResumeMsg && seenQueued) {
			select {
			case it := <-fake.runCh:
				if it.Text == "接着干" {
					seenResumeMsg = true
				}
				if it.Text == "排队的下一条" {
					seenQueued = true
				}
			case <-deadlineResume:
				t.Fatalf("resume runs missing: resumeMsg=%v queued=%v", seenResumeMsg, seenQueued)
			}
		}
		wp5WaitFor(t, 3*time.Second, "resumed turn finishes", func() bool {
			b := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
			return b["busy"] == false && b["interrupted"] == nil
		})
	})

	t.Run("tier1-attach-fake-te-order-and-shutdown-no-kill", func(t *testing.T) {
		dir := t.TempDir()
		sid := "wp5_restore_tier1_stub"
		ticks, ok := adoptProcessStartTime(os.Getpid())
		if !ok || ticks <= 0 {
			t.Fatalf("adoptProcessStartTime(self) failed: %d", ticks)
		}
		store, _ := NewStateStore(dir, sid)
		now := time.Now()
		st := DefaultPersistedState(sid)
		st.Config.RunnerMode = RunnerModeDetached
		st.Busy = true
		st.Phase = PhaseRunning
		st.OwnerApp = "webapp"
		st.OwnerKey = "user:88"
		st.RunnerID = "r-att-1"
		st.Turn = &TurnInfo{ID: "turn-det", StartedAt: now, LastUserText: "detached work"}
		st.Outbox = []OutboxItem{{ItemID: "it-det", TurnID: "turn-det", Text: "detached work", Status: "running", EnqueuedAt: now}}
		if err := store.Save(st); err != nil {
			t.Fatal(err)
		}
		// meta.RunnerID 故意留空以验证从 st.RunnerID 补齐
		if err := store.SaveRunnerMeta(&RunnerMeta{
			Pid: os.Getpid(), ProcessStartTime: ticks, RunnerID: "", Kind: "native", Config: st.Config, StartedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		var mu sync.Mutex
		stubs := map[string]*wp5StubTE{}
		m := wp5NewCustomManager(t, dir, wp5Secret, nil, nil, func(mm *Manager) {
			mm.testTurnEngineFactory = func(s string, deps TurnDeps) (TurnEngine, error) {
				te := wp5NewStubTE(s, deps)
				mu.Lock()
				stubs[s] = te
				mu.Unlock()
				return te, nil
			}
		})
		m.RestoreAll(context.Background())

		mu.Lock()
		stub := stubs[sid]
		mu.Unlock()
		if stub == nil {
			t.Fatal("tier1 stub TE not created via factory")
		}
		if stub.attachMeta == nil {
			t.Fatal("SetAttachMeta not called before Ensure")
		}
		if stub.attachMeta.Pid != os.Getpid() || stub.attachMeta.ProcessStartTime != ticks || stub.attachMeta.RunnerID != "r-att-1" {
			t.Fatalf("attachMeta mismatch: %+v", stub.attachMeta)
		}
		if stub.resumeTurn == nil || stub.resumeTurn.TurnID != "turn-det" || stub.resumeTurn.Status != "running" {
			t.Fatalf("resumeTurn mismatch: %+v", stub.resumeTurn)
		}
		wantOrder := []string{"SetAttachMeta", "Ensure"}
		if fmt.Sprint(stub.order) != fmt.Sprint(wantOrder) {
			t.Fatalf("TE order = %v, want %v (SetAttachMeta must precede Ensure)", stub.order, wantOrder)
		}
		if wp5PublishCount(m, sid, MsgInterrupted) != 0 {
			t.Fatal("tier1 attach must never write interrupted frame")
		}
		if len(m.SessionIDs()) != 1 || m.SessionIDs()[0] != sid {
			t.Fatalf("SessionIDs = %v", m.SessionIDs())
		}
		// 活跃 proxy runnerID 登记：其它代际 ingest 直接丢弃
		if rec := wp5DoReq(m, "GET", sid, []string{"state"}, wp5WebappToken, map[string]string{"X-RC-User": "88"}, nil); rec.Code != 200 {
			t.Fatalf("owner after attach: %d", rec.Code)
		}

		m.Shutdown(context.Background())
		if len(stub.disposeKills) != 1 || stub.disposeKills[0] != false {
			t.Fatalf("Shutdown must call Dispose(kill=false) exactly once: %v", stub.disposeKills)
		}
	})

	t.Run("tier1-attach-real-turncontroller-no-duplicate-turn-start", func(t *testing.T) {
		dir := t.TempDir()
		sid := "wp5_restore_tier1_tc"
		ticks, _ := adoptProcessStartTime(os.Getpid())
		store, _ := NewStateStore(dir, sid)
		now := time.Now()
		st := DefaultPersistedState(sid)
		st.Config.RunnerMode = RunnerModeDetached
		st.Busy = true
		st.Phase = PhaseRunning
		st.RunnerID = "r-att-real"
		st.Turn = &TurnInfo{ID: "turn-adopt", StartedAt: now, LastUserText: "在跑的任务"}
		st.Outbox = []OutboxItem{{ItemID: "it-adopt", TurnID: "turn-adopt", Text: "在跑的任务", Status: "running", EnqueuedAt: now}}
		if err := store.Save(st); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveRunnerMeta(&RunnerMeta{
			Pid: os.Getpid(), ProcessStartTime: ticks, RunnerID: "r-att-real", Kind: "native", Config: st.Config, StartedAt: now,
		}); err != nil {
			t.Fatal(err)
		}

		fake := wp5NewFakeRunner() // 不阻塞，观察完成后收尾
		m := wp5NewCustomManager(t, dir, wp5Secret, nil, fake, nil)
		m.RestoreAll(context.Background())

		// attached fake runner 的 RunTurn 被调用一次（收养观察），且 TurnID 正确
		select {
		case it := <-fake.runCh:
			if it.TurnID != "turn-adopt" || it.ItemID != "it-adopt" {
				t.Fatalf("adopt RunTurn item = %+v", it)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("tier1 attach real TurnController did not run adopt observation")
		}
		wp5WaitFor(t, 3*time.Second, "adopted turn finalized", func() bool {
			s := wp5JSONBody(t, wp5DoReq(m, "GET", sid, []string{"state"}, wp5Secret, nil, nil))
			return s["busy"] == false
		})
		if wp5PublishCount(m, sid, MsgTurnStart) != 0 {
			t.Fatalf("attach must not emit duplicate turn_start: count=%d", wp5PublishCount(m, sid, MsgTurnStart))
		}
		if wp5PublishCount(m, sid, MsgInterrupted) != 0 {
			t.Fatal("attach must not publish interrupted")
		}
		_, killFalseCalls := fake.snapshot()
		m.Shutdown(context.Background())
		runs, kills := fake.snapshot()
		_ = killFalseCalls
		if runs != 1 {
			t.Fatalf("fake runner runCalls = %d, want 1", runs)
		}
		for _, k := range kills {
			if k {
				t.Fatalf("Shutdown disposed detached runner with kill=true: %v", kills)
			}
		}
	})

	t.Run("tier3-idle-restores-owner-and-ensure-and-adopt-pid-guard", func(t *testing.T) {
		if adoptProcessAlive(os.Getpid(), 1) {
			t.Fatal("wrong starttime must not be treated alive")
		}
		if _, ok := adoptProcessStartTime(99999999); ok {
			t.Fatal("nonexistent pid must not return starttime")
		}
		if adoptProcessAlive(os.Getpid(), 0) {
			t.Fatal("zero expected starttime must be false")
		}

		dir := t.TempDir()
		sid := "wp5_restore_tier3"
		store, _ := NewStateStore(dir, sid)
		st := DefaultPersistedState(sid)
		st.OwnerApp = "webapp"
		st.OwnerKey = "user:7"
		st.Config.Model = "m-idle"
		if err := store.Save(st); err != nil {
			t.Fatal(err)
		}
		fake := wp5NewFakeRunner()
		m := wp5NewCustomManager(t, dir, wp5Secret, nil, fake, nil)
		m.RestoreAll(context.Background())
		te, ok := m.LocalTurnEngine(sid)
		if !ok || te == nil {
			t.Fatal("tier3 LocalTurnEngine missing after RestoreAll")
		}
		stAfter := te.Snapshot()
		if stAfter.OwnerKey != "user:7" || stAfter.OwnerApp != "webapp" || stAfter.Interrupted != nil {
			t.Fatalf("tier3 owner/state not preserved: %+v", stAfter)
		}
		if wp5PublishCount(m, sid, MsgInterrupted) != 0 {
			t.Fatal("tier3 must not publish interrupted")
		}
	})

}
