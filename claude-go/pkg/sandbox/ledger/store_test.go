package ledger

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

func newTestStore(t *testing.T) (*Store, string) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "nested", "sub", "leases.db")
	s, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() })
	return s, path
}

func sampleRecord(leaseID string, epoch uint64, state string, createdAt time.Time) sandbox.LedgerRecord {
	return sandbox.LedgerRecord{
		LeaseID:       leaseID,
		SandboxID:     "sb-" + leaseID,
		Driver:        "k8s-dynamic-shell",
		Epoch:         epoch,
		TrustDomain:   sandbox.TrustDomainUntrusted,
		OwnerHash:     "sha256:deadbeef",
		State:         state,
		Namespace:     "claude-go-sandbox",
		PodName:       "pod-" + leaseID,
		ContainerName: "main",
		CreatedAt:     createdAt,
		ExpiresAt:     createdAt.Add(30 * time.Minute),
		ReleaseAckAt:  createdAt.Add(5 * time.Minute),
		RecyclableAt:  createdAt.Add(6 * time.Minute),
		Detail:        "ok",
	}
}

func assertRecordEqual(t *testing.T, got, want *sandbox.LedgerRecord) {
	t.Helper()
	if got == nil || want == nil {
		if got != want {
			t.Fatalf("record mismatch: got %+v want %+v", got, want)
		}
		return
	}
	// 时间字段统一用 time.Equal 比较（避免 location 指针差异），其余字段精确比较
	gc, wc := *got, *want
	gc.CreatedAt, wc.CreatedAt = time.Time{}, time.Time{}
	gc.ExpiresAt, wc.ExpiresAt = time.Time{}, time.Time{}
	gc.ReleaseAckAt, wc.ReleaseAckAt = time.Time{}, time.Time{}
	gc.RecyclableAt, wc.RecyclableAt = time.Time{}, time.Time{}
	if gc != wc {
		t.Fatalf("record fields mismatch:\ngot  %+v\nwant %+v", gc, wc)
	}
	for _, pair := range [][2]time.Time{
		{got.CreatedAt, want.CreatedAt},
		{got.ExpiresAt, want.ExpiresAt},
		{got.ReleaseAckAt, want.ReleaseAckAt},
		{got.RecyclableAt, want.RecyclableAt},
	} {
		if !pair[0].Equal(pair[1]) {
			t.Fatalf("time mismatch: got %v want %v", pair[0], pair[1])
		}
	}
}

func TestNewSQLiteCreatesDirAndHandlesQueryInPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "a", "b")
	path := filepath.Join(dir, "db.sqlite")
	s, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("NewSQLite: %v", err)
	}
	var uv int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if uv != SchemaVersion {
		t.Fatalf("user_version = %d, want %d", uv, SchemaVersion)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	info, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("stat dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("dir perm = %o, want 700", info.Mode().Perm())
	}

	// path 已含 '?' 时应使用 '&' 拼接 pragma
	s2, err := NewSQLite(path + "?_pragma=cache_size(-2000)")
	if err != nil {
		t.Fatalf("NewSQLite with existing query: %v", err)
	}
	defer s2.Close()
	if err := s2.Put(context.Background(), sampleRecord("q1", 1, StateActive, time.Now())); err != nil {
		t.Fatalf("Put on query DSN: %v", err)
	}
}

func TestPutGetRoundTripAndMissing(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()

	got, err := s.Get(ctx, "missing")
	if err != nil || got != nil {
		t.Fatalf("missing Get = (%v, %v), want (nil, nil)", got, err)
	}

	now := time.Date(2026, 12, 23, 10, 20, 30, 123456789, time.UTC)
	rec := sampleRecord("l1", 3, StateActive, now)
	if err := s.Put(ctx, rec); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err = s.Get(ctx, "l1")
	if err != nil || got == nil {
		t.Fatalf("Get: %v %v", got, err)
	}
	assertRecordEqual(t, got, &rec)

	// 返回指针副本：修改返回值不影响库内数据
	got.Detail = "mutated"
	got2, _ := s.Get(ctx, "l1")
	assertRecordEqual(t, got2, &rec)

	// 零时间字段往返仍为 IsZero
	zrec := sandbox.LedgerRecord{LeaseID: "z1", Epoch: 0, State: StateActive}
	if err := s.Put(ctx, zrec); err != nil {
		t.Fatalf("Put zero times: %v", err)
	}
	zgot, _ := s.Get(ctx, "z1")
	if zgot == nil || !zgot.CreatedAt.IsZero() || !zgot.ExpiresAt.IsZero() || !zgot.ReleaseAckAt.IsZero() || !zgot.RecyclableAt.IsZero() {
		t.Fatalf("zero times not preserved: %+v", zgot)
	}

	if _, err := s.GetBySandboxID(ctx, rec.SandboxID); err != nil {
		t.Fatalf("GetBySandboxID: %v", err)
	}
	bySb, err := s.GetBySandboxID(ctx, rec.SandboxID)
	if err != nil || bySb == nil || bySb.LeaseID != "l1" {
		t.Fatalf("GetBySandboxID = %+v, %v", bySb, err)
	}
	missSb, err := s.GetBySandboxID(ctx, "nope")
	if err != nil || missSb != nil {
		t.Fatalf("missing GetBySandboxID = %v, %v", missSb, err)
	}
}

func TestPutEpochFencing(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 23, 11, 0, 0, 0, time.UTC)

	rec5 := sampleRecord("l1", 5, StateActive, base)
	if err := s.Put(ctx, rec5); err != nil {
		t.Fatalf("Put epoch 5: %v", err)
	}

	// 旧 epoch 覆盖被拒，原值不变
	stale := sampleRecord("l1", 4, StateFailed, base.Add(time.Hour))
	stale.Detail = "stale write"
	err := s.Put(ctx, stale)
	if !errors.Is(err, sandbox.ErrLeaseFenced) {
		t.Fatalf("expected ErrLeaseFenced, got %v", err)
	}
	got, _ := s.Get(ctx, "l1")
	assertRecordEqual(t, got, &rec5)

	// 同 epoch 允许覆盖
	same := rec5
	same.Detail = "same epoch update"
	same.State = StateReleaseAck
	if err := s.Put(ctx, same); err != nil {
		t.Fatalf("Put same epoch: %v", err)
	}
	got, _ = s.Get(ctx, "l1")
	assertRecordEqual(t, got, &same)

	// 更大 epoch 允许覆盖
	next := rec5
	next.Epoch = 6
	next.Detail = "new epoch"
	if err := s.Put(ctx, next); err != nil {
		t.Fatalf("Put higher epoch: %v", err)
	}
	got, _ = s.Get(ctx, "l1")
	assertRecordEqual(t, got, &next)
}

func TestUpdateStateSemantics(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC)

	// 记录不存在 -> ErrInstanceNotFound，且不创建记录
	err := s.UpdateState(ctx, "ghost", 1, StateRetired, "gone")
	if !errors.Is(err, sandbox.ErrInstanceNotFound) {
		t.Fatalf("expected ErrInstanceNotFound, got %v", err)
	}
	if got, _ := s.Get(ctx, "ghost"); got != nil {
		t.Fatalf("ghost record created: %+v", got)
	}

	// expectedEpoch == 0 严格匹配 epoch==0，不通配
	rec0 := sampleRecord("l0", 0, StateActive, base)
	if err := s.Put(ctx, rec0); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateState(ctx, "l0", 0, StateReleaseAck, "ack0"); err != nil {
		t.Fatalf("UpdateState epoch 0 on epoch 0: %v", err)
	}
	got0, _ := s.Get(ctx, "l0")
	if got0.State != StateReleaseAck || got0.Detail != "ack0" || got0.ReleaseAckAt.IsZero() {
		t.Fatalf("unexpected after epoch0 update: %+v", got0)
	}
	if err := s.UpdateState(ctx, "l0", 1, StateFailed, "bad"); !errors.Is(err, sandbox.ErrLeaseFenced) {
		t.Fatalf("expected ErrLeaseFenced for epoch mismatch 1 vs 0, got %v", err)
	}

	// 高 epoch 记录：expectedEpoch=0 也必须 fence
	rec := sampleRecord("l1", 3, StateActive, base)
	if err := s.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	for _, wantEp := range []uint64{0, 2, 4} {
		err := s.UpdateState(ctx, "l1", wantEp, StateFailed, "should not apply")
		if !errors.Is(err, sandbox.ErrLeaseFenced) {
			t.Fatalf("expected ErrLeaseFenced for expectedEpoch=%d, got %v", wantEp, err)
		}
		got, _ := s.Get(ctx, "l1")
		if got.State != StateActive || got.Detail != rec.Detail || !got.ReleaseAckAt.Equal(rec.ReleaseAckAt) {
			t.Fatalf("state changed on fenced update: %+v", got)
		}
	}

	// release_ack 填 release_ack_at（rec 原已有非零 release_ack_at 时保留原值；另测空值填充）
	recFresh := sampleRecord("l2", 1, StateActive, base)
	recFresh.ReleaseAckAt = time.Time{}
	recFresh.RecyclableAt = time.Time{}
	if err := s.Put(ctx, recFresh); err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := s.UpdateState(ctx, "l2", 1, StateReleaseAck, "released"); err != nil {
		t.Fatal(err)
	}
	after := time.Now()
	g2, _ := s.Get(ctx, "l2")
	if g2.ReleaseAckAt.IsZero() || g2.ReleaseAckAt.Before(before.Add(-time.Second)) || g2.ReleaseAckAt.After(after.Add(time.Second)) {
		t.Fatalf("ReleaseAckAt not filled properly: %v", g2.ReleaseAckAt)
	}
	if !g2.RecyclableAt.IsZero() {
		t.Fatalf("RecyclableAt should still be zero: %v", g2.RecyclableAt)
	}
	firstAck := g2.ReleaseAckAt

	// recyclable 填 recyclable_at 且保留已有 release_ack_at
	if err := s.UpdateState(ctx, "l2", 1, StateRecyclable, "recycled"); err != nil {
		t.Fatal(err)
	}
	g2r, _ := s.Get(ctx, "l2")
	if g2r.RecyclableAt.IsZero() || !g2r.ReleaseAckAt.Equal(firstAck) {
		t.Fatalf("RecyclableAt / ReleaseAckAt wrong: %+v", g2r)
	}

	// recyclable 在 release_ack_at 为空时顺手补上
	recFresh2 := sampleRecord("l3", 1, StateActive, base)
	recFresh2.ReleaseAckAt = time.Time{}
	recFresh2.RecyclableAt = time.Time{}
	if err := s.Put(ctx, recFresh2); err != nil {
		t.Fatal(err)
	}
	if err := s.UpdateState(ctx, "l3", 1, StateRecyclable, "recycled direct"); err != nil {
		t.Fatal(err)
	}
	g3, _ := s.Get(ctx, "l3")
	if g3.ReleaseAckAt.IsZero() || g3.RecyclableAt.IsZero() {
		t.Fatalf("recyclable should fill empty timestamps: %+v", g3)
	}

	// 非空自定义状态不强制拒绝；空状态拒绝
	if err := s.UpdateState(ctx, "l3", 1, "custom_pause", "custom"); err != nil {
		t.Fatalf("custom state rejected: %v", err)
	}
	if err := s.UpdateState(ctx, "l3", 1, "", "empty"); err == nil {
		t.Fatal("empty state should return error")
	}
}

func TestListActiveAndListByStates(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Date(2026, 12, 23, 8, 0, 0, 0, time.UTC)

	specs := []struct {
		id    string
		state string
		off   time.Duration
	}{
		{"a-new", StateActive, 30 * time.Minute},
		{"a-old", StateActive, 10 * time.Minute},
		{"a-mid", StateActive, 20 * time.Minute},
		{"rel", StateReleaseAck, 5 * time.Minute},
		{"rec", StateRecyclable, 6 * time.Minute},
		{"ret", StateRetired, 7 * time.Minute},
		{"fail", StateFailed, 8 * time.Minute},
	}
	for _, sp := range specs {
		if err := s.Put(ctx, sampleRecord(sp.id, 1, sp.state, base.Add(sp.off))); err != nil {
			t.Fatal(err)
		}
	}
	// 覆盖成非 active 的记录不应出现在 ListActive
	upd := sampleRecord("a-new", 2, StateRecyclable, base.Add(30*time.Minute))
	if err := s.Put(ctx, upd); err != nil {
		t.Fatal(err)
	}

	active, err := s.ListActive(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(active) != 2 || active[0].LeaseID != "a-old" || active[1].LeaseID != "a-mid" {
		t.Fatalf("ListActive = %+v", active)
	}
	empty, err := s.ListByStates(ctx, nil)
	if err != nil || len(empty) != 0 {
		t.Fatalf("ListByStates(nil) = %v, %v", empty, err)
	}
	sub, err := s.ListByStates(ctx, []string{StateFailed, StateRetired, "nonexistent"})
	if err != nil || len(sub) != 2 || sub[0].LeaseID != "ret" || sub[1].LeaseID != "fail" {
		t.Fatalf("ListByStates = %+v, %v", sub, err)
	}
}

func TestCloseIdempotentAndReopenPersistence(t *testing.T) {
	s, path := newTestStore(t)
	ctx := context.Background()
	rec := sampleRecord("persist-1", 9, StateActive, time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC))
	if err := s.Put(ctx, rec); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("first Close: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("second Close should be idempotent nil, got %v", err)
	}

	s2, err := NewSQLite(path)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()
	got, err := s2.Get(ctx, "persist-1")
	if err != nil {
		t.Fatal(err)
	}
	assertRecordEqual(t, got, &rec)
}

func TestStoreConcurrentAccess(t *testing.T) {
	s, _ := newTestStore(t)
	ctx := context.Background()
	base := time.Now()

	// 预建一条共享记录，多 goroutine 以递增 epoch 并发 Put
	shared := sampleRecord("shared", 1, StateActive, base)
	if err := s.Put(ctx, shared); err != nil {
		t.Fatal(err)
	}

	var wg sync.WaitGroup
	errsCh := make(chan error, 256)

	// 并发写不同 lease + 同 lease 递增 epoch：最终共享记录 epoch 必须等于最大值
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 15; i++ {
				rec := sampleRecord(fmt.Sprintf("g-%d-%d", g, i), uint64(i+1), StateActive, base.Add(time.Duration(i)*time.Millisecond))
				if err := s.Put(ctx, rec); err != nil {
					errsCh <- err
					return
				}
				if _, err := s.Get(ctx, rec.LeaseID); err != nil {
					errsCh <- err
					return
				}
				if _, err := s.ListActive(ctx); err != nil {
					errsCh <- err
					return
				}
			}
		}(g)
	}
	for ep := uint64(2); ep <= 60; ep++ {
		wg.Add(1)
		go func(ep uint64) {
			defer wg.Done()
			rec := shared
			rec.Epoch = ep
			rec.Detail = fmt.Sprintf("epoch-%d", ep)
			// 并发下比已提交更大 epoch 晚到的 Put 必须被 fence（ErrLeaseFenced 为正常预期）
			if err := s.Put(ctx, rec); err != nil && !errors.Is(err, sandbox.ErrLeaseFenced) {
				errsCh <- err
			}
		}(ep)
	}

	// 并发 UpdateState：带同 epoch 的必然有一个成功，其它收到 ErrLeaseFenced（测试内重读 epoch 后单层推进）
	for g := 0; g < 6; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < 20; i++ {
				id := fmt.Sprintf("upd-%d", g)
				_ = s.Put(ctx, sampleRecord(id, 1, StateActive, base))
				err := s.UpdateState(ctx, id, 1, StateReleaseAck, "ack")
				if err != nil && !errors.Is(err, sandbox.ErrLeaseFenced) && !errors.Is(err, sandbox.ErrInstanceNotFound) {
					errsCh <- err
					return
				}
			}
		}(g)
	}

	wg.Wait()
	close(errsCh)
	for err := range errsCh {
		t.Fatalf("concurrent op error: %v", err)
	}

	got, err := s.Get(ctx, "shared")
	if err != nil || got == nil {
		t.Fatalf("final Get shared: %v", err)
	}
	if got.Epoch != 60 || got.Detail != "epoch-60" {
		t.Fatalf("shared final epoch = %d detail=%s, want 60 epoch-60 (older epoch overwrote newer!)", got.Epoch, got.Detail)
	}
}
