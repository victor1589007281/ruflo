package feishu

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/statestore"
)

// TestSessionHostCreateIfAbsentAndReservationRelease 锁定 M0 S3 的两个契约:
//   - CreateIfAbsent 同 hash 复用、不同 hash / 空 hash fail-closed template_mismatch;
//   - Reserve 后 ReleaseReservation 释放占位, 幂等且拒绝对不匹配 runID 破坏。
func TestSessionHostCreateIfAbsentAndReservationRelease(t *testing.T) {
	ss := statestore.NewFileStore(t.TempDir())
	sm := newTestSessionManager(t, ss, nil)
	host := sm.SessionHost()

	id := "verify-reviewer-cas-test"
	sp := sessionapi.Spec{
		ID:           id,
		Name:         "verify reviewer",
		SystemPrompt: "you verify reviews",
		Cwd:          t.TempDir(),
		MaxRunTokens: 20000,
	}
	hash := sessionapi.SpecHash(sp)
	createHost, ok := host.(sessionapi.CreateIfAbsentResultHost)
	if !ok {
		t.Fatal("生产 SessionHost 必须提供原子 created 结果")
	}
	created, err := createHost.CreateIfAbsentWithResult(sp, hash)
	if err != nil || !created {
		t.Fatalf("CreateIfAbsentWithResult new: created=%v err=%v, want true/nil", created, err)
	}
	// 同 hash 复用, 不报错且明确不是本次新建。
	created, err = createHost.CreateIfAbsentWithResult(sp, hash)
	if err != nil || created {
		t.Fatalf("CreateIfAbsentWithResult reuse: created=%v err=%v, want false/nil", created, err)
	}
	// 原 Host 方法仍保留给图执行器与旧调用方。
	if err := host.CreateIfAbsent(sp, hash); err != nil {
		t.Fatalf("CreateIfAbsent legacy reuse: %v", err)
	}
	// 不同 hash 必须 fail-closed。
	changed := sp
	changed.SystemPrompt = "different prompt"
	if err := host.CreateIfAbsent(changed, sessionapi.SpecHash(changed)); !errors.Is(err, sessionapi.ErrTemplateMismatch) {
		t.Fatalf("CreateIfAbsent mismatch err = %v, want ErrTemplateMismatch", err)
	}
	// 空 expectedHash 同样 fail-closed。
	if err := host.CreateIfAbsent(sp, ""); !errors.Is(err, sessionapi.ErrTemplateMismatch) {
		t.Fatalf("CreateIfAbsent empty hash err = %v, want ErrTemplateMismatch", err)
	}
	// 已有 spec 必须原样保留。
	got, err := host.Get(id)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if got.SystemPrompt != sp.SystemPrompt || got.MaxRunTokens != sp.MaxRunTokens {
		t.Fatalf("spec mutated: %+v", got)
	}

	runID, err := host.Reserve(id)
	if err != nil {
		t.Fatalf("Reserve: %v", err)
	}
	if runID == "" {
		t.Fatal("Reserve returned empty runID")
	}
	if reserved := sm.ReservedRunID(id); reserved != runID {
		t.Fatalf("ReservedRunID = %q, want %q", reserved, runID)
	}
	// 不匹配的 runID 不能释放别人的占位。
	if err := sm.ReleaseReservation(id, "wrong-run"); !errors.Is(err, sessionapi.ErrReservationLeak) {
		t.Fatalf("ReleaseReservation wrong run err = %v, want ErrReservationLeak", err)
	}
	if reserved := sm.ReservedRunID(id); reserved != runID {
		t.Fatalf("ReservedRunID after wrong release = %q, want %q", reserved, runID)
	}
	// 正确 runID 释放, 重复释放幂等。
	if err := sm.ReleaseReservation(id, runID); err != nil {
		t.Fatalf("ReleaseReservation: %v", err)
	}
	if reserved := sm.ReservedRunID(id); reserved != "" {
		t.Fatalf("ReservedRunID after release = %q, want empty", reserved)
	}
	if err := sm.ReleaseReservation(id, runID); err != nil {
		t.Fatalf("ReleaseReservation idempotent: %v", err)
	}
}

func TestSessionHostCreateIfAbsentWithResultConcurrent(t *testing.T) {
	ss := statestore.NewFileStore(t.TempDir())
	sm := newTestSessionManager(t, ss, nil)
	host := sm.SessionHost()
	createHost, ok := host.(sessionapi.CreateIfAbsentResultHost)
	if !ok {
		t.Fatal("生产 SessionHost 必须提供原子 created 结果")
	}
	sp := sessionapi.Spec{ID: "concurrent-cas-create", Name: "atomic"}
	hash := sessionapi.SpecHash(sp)

	const callers = 16
	start := make(chan struct{})
	errs := make(chan error, callers)
	var createdN atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < callers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			created, err := createHost.CreateIfAbsentWithResult(sp, hash)
			if err != nil {
				errs <- err
				return
			}
			if created {
				createdN.Add(1)
			}
		}()
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		t.Errorf("并发同 hash CAS 不应失败: %v", err)
	}
	if got := createdN.Load(); got != 1 {
		t.Fatalf("实际 created=true 次数 = %d, want 1", got)
	}
	if _, err := host.Get(sp.ID); err != nil {
		t.Fatalf("并发创建后 Get: %v", err)
	}
}

// TestLocalExecutorRealHostReservationReleased 固化 M0 S3 集成契约:
// 真实 SessionManager 上经 LocalExecutor Reserve→Run→Release 后，占位已由会话单出口
// 释放，1 秒内可再次 Reserve 同一 id（不会永久 busy）。
func TestLocalExecutorRealHostReservationReleased(t *testing.T) {
	srv := newFakeLLMServer(t, "核对完成")
	defer srv.Close()

	ss := statestore.NewFileStore(t.TempDir())
	sm := newTestSessionManagerWithLLM(t, ss, srv.URL, nil)
	host := sm.SessionHost()
	exec, err := sessionapi.NewLocalExecutor(host)
	if err != nil {
		t.Fatalf("NewLocalExecutor: %v", err)
	}

	const id = "verify-reviewer-s3-probe"
	sp := sessionapi.Spec{ID: id, Name: "reviewer", SystemPrompt: "只读核对", MaxRunTokens: 20000, App: "internal:agent-graph"}
	if err := exec.CreateIfAbsent(context.Background(), sp, sessionapi.SpecHash(sp)); err != nil {
		t.Fatalf("CreateIfAbsent: %v", err)
	}
	runID, err := exec.Reserve(context.Background(), id)
	if err != nil {
		t.Fatalf("Reserve first: %v", err)
	}
	if reserved := exec.ReservedRunID(id); reserved != runID {
		t.Fatalf("ReservedRunID = %q, want %q", reserved, runID)
	}
	reply, err := exec.Run(context.Background(), runID, id, "核对一下", nil)
	if err != nil {
		t.Fatalf("Run: %v", err)
	}
	if reply == "" {
		t.Fatal("Run returned empty reply")
	}
	archiveHost, ok := host.(sessionapi.RunArchiveHost)
	if !ok {
		t.Fatal("生产 SessionHost 必须提供图侧 run 归档")
	}
	archived, found := archiveHost.RunArchive().Lookup(id, runID)
	if !found {
		t.Fatal("真实 Host.Run 完成后找不到归档")
	}
	if archived.Status != sessionapi.RunCompleted || archived.Reply != reply ||
		archived.ID != runID || archived.SessionID != id || archived.StartedAt.IsZero() || archived.EndedAt.IsZero() {
		t.Fatalf("真实 Host.Run 归档不完整: %+v", archived)
	}
	if err := exec.Release(context.Background(), id, runID); err != nil {
		t.Fatalf("Release: %v", err)
	}
	start := time.Now()
	runID2, err := exec.Reserve(context.Background(), id)
	if err != nil {
		t.Fatalf("Reserve after release within 1s failed (占位泄漏?): %v", err)
	}
	if time.Since(start) > time.Second {
		t.Fatalf("second Reserve took %v (>1s)", time.Since(start))
	}
	if runID2 == runID {
		t.Fatalf("second Reserve reused runID %q", runID2)
	}
	if err := exec.Release(context.Background(), id, runID2); err != nil {
		t.Fatalf("Release second: %v", err)
	}
}
