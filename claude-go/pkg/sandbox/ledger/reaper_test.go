package ledger

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

type fakePodSource struct {
	mu               sync.Mutex
	ns               string
	pods             []k8sclient.Pod
	jobs             []k8sclient.Job
	listPodSelectors []string
	listJobSelectors []string
	deletedPods      []string
	deletedJobs      []string
	podErr           map[string]error
	jobErr           map[string]error
	onDeletePod      func(ns, name string)
	onDeleteJob      func(ns, name string)
}

func (f *fakePodSource) Namespace() string { return f.ns }

func (f *fakePodSource) ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	// 故意忽略 labelSelector 返回全部 pods：验证 Reaper 是否做了二次 label 校验
	f.listPodSelectors = append(f.listPodSelectors, labelSelector)
	return &k8sclient.PodList{Items: append([]k8sclient.Pod(nil), f.pods...)}, nil
}

func (f *fakePodSource) DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error {
	f.mu.Lock()
	f.deletedPods = append(f.deletedPods, ns+"/"+name)
	hook := f.onDeletePod
	err := f.podErr[name]
	f.mu.Unlock()
	if hook != nil {
		hook(ns, name)
	}
	return err
}

func (f *fakePodSource) ListJobs(ctx context.Context, ns, labelSelector string) (*k8sclient.JobList, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listJobSelectors = append(f.listJobSelectors, labelSelector)
	return &k8sclient.JobList{Items: append([]k8sclient.Job(nil), f.jobs...)}, nil
}

func (f *fakePodSource) DeleteJob(ctx context.Context, ns, name string, graceSeconds *int64) error {
	f.mu.Lock()
	f.deletedJobs = append(f.deletedJobs, ns+"/"+name)
	hook := f.onDeleteJob
	err := f.jobErr[name]
	f.mu.Unlock()
	if hook != nil {
		hook(ns, name)
	}
	return err
}

func (f *fakePodSource) counts() (int, int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.deletedPods), len(f.deletedJobs)
}

type fakeDocker struct {
	mu           sync.Mutex
	containers   []DockerContainer
	removeErr    map[string]error
	removedIDs   []string
	listCalls    int
	lastLabelKey string
}

func (f *fakeDocker) list(ctx context.Context) ([]DockerContainer, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listCalls++
	return append([]DockerContainer(nil), f.containers...), nil
}

func (f *fakeDocker) remove(ctx context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removedIDs = append(f.removedIDs, id)
	return f.removeErr[id]
}

func sandboxLabels(sbID string) map[string]string {
	return map[string]string{
		DefaultLabelKey:         "true",
		DefaultLabelKey + ".id": sbID,
	}
}

func makePod(ns, name string, labels map[string]string, phase string, created time.Time) k8sclient.Pod {
	return k8sclient.Pod{
		Metadata: k8sclient.ObjectMeta{Name: name, Namespace: ns, Labels: labels, CreationTimestamp: created},
		Status:   k8sclient.PodStatus{Phase: phase},
	}
}

func makeJob(ns, name string, labels map[string]string, created time.Time) k8sclient.Job {
	return k8sclient.Job{
		Metadata: k8sclient.ObjectMeta{Name: name, Namespace: ns, Labels: labels, CreationTimestamp: created},
	}
}

func fixedNow() time.Time {
	return time.Date(2026, 12, 23, 15, 0, 0, 0, time.UTC)
}

func TestReaperInvariant1_DryRunNeverDeletesOrWritesLedger(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()
	store, _ := newTestStore(t)

	// 三种过期/终态来源：账本终态、孤儿过期 Pod、孤儿过期 Job、孤儿退出容器
	recFailed := sampleRecord("l-fail", 2, StateFailed, now.Add(-time.Hour))
	recFailed.PodName = "pod-failed"
	if err := store.Put(ctx, recFailed); err != nil {
		t.Fatal(err)
	}
	recActiveExpired := sampleRecord("l-exp", 4, StateActive, now.Add(-2*time.Hour))
	recActiveExpired.PodName = "pod-exp"
	recActiveExpired.ExpiresAt = now.Add(-time.Minute)
	if err := store.Put(ctx, recActiveExpired); err != nil {
		t.Fatal(err)
	}

	pods := &fakePodSource{
		ns: DefaultNamespace,
		pods: []k8sclient.Pod{
			makePod(DefaultNamespace, "pod-failed", sandboxLabels("sb-l-fail"), "Running", now.Add(-time.Hour)),
			makePod(DefaultNamespace, "pod-exp", sandboxLabels("sb-l-exp"), "Running", now.Add(-2*time.Hour)),
			makePod(DefaultNamespace, "pod-orphan", sandboxLabels("sb-orphan"), "Running", now.Add(-30*time.Minute)),
		},
		jobs: []k8sclient.Job{
			makeJob(DefaultNamespace, "job-orphan", sandboxLabels("sb-job"), now.Add(-30*time.Minute)),
		},
	}
	dk := &fakeDocker{containers: []DockerContainer{
		{ID: "cid-1", Names: []string{"/d-orphan"}, Labels: sandboxLabels("sb-d"), State: "exited", CreatedAt: now.Add(-time.Hour)},
	}}
	removed := 0
	rmFn := func(ctx context.Context, id string) error { removed++; return dk.remove(ctx, id) }

	r, err := NewReaper(ReaperConfig{
		Store: store, Pods: pods, DockerList: dk.list, DockerRemove: rmFn,
		Force: false, OlderThan: 10 * time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce: %v", err)
	}
	if !rep.DryRun {
		t.Fatalf("DryRun flag should be true")
	}
	if rep.Deleted != 0 {
		t.Fatalf("Deleted = %d, want 0", rep.Deleted)
	}
	np, nj := pods.counts()
	if np != 0 || nj != 0 || removed != 0 || len(dk.removedIDs) != 0 {
		t.Fatalf("delete calls in dry-run: pods=%d jobs=%d dockerRemoved=%d", np, nj, removed)
	}
	if rep.Candidates != 5 || len(rep.Actions) != 5 {
		t.Fatalf("Candidates = %d, actions = %d, want 5", rep.Candidates, len(rep.Actions))
	}
	for _, a := range rep.Actions {
		if a.Deleted {
			t.Fatalf("action marked Deleted in dry-run: %+v", a)
		}
	}
	// Force=false 绝不写账本状态
	got, _ := store.Get(ctx, "l-fail")
	if got.State != StateFailed {
		t.Fatalf("dry-run wrote ledger state: %+v", got)
	}
}

func TestReaperInvariant2_OnlySandboxLabelTrueTouched(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()

	pods := &fakePodSource{
		ns: DefaultNamespace,
		pods: []k8sclient.Pod{
			makePod(DefaultNamespace, "no-label", nil, "Failed", now.Add(-2*time.Hour)),
			makePod(DefaultNamespace, "false-label", map[string]string{DefaultLabelKey: "false"}, "Failed", now.Add(-2*time.Hour)),
			makePod(DefaultNamespace, "other-label", map[string]string{"app": "myapp"}, "Succeeded", now.Add(-2*time.Hour)),
			makePod(DefaultNamespace, "sb-true", sandboxLabels("sb-1"), "Failed", now.Add(-2*time.Hour)),
		},
		jobs: []k8sclient.Job{
			makeJob(DefaultNamespace, "job-no-label", nil, now.Add(-2*time.Hour)),
			makeJob(DefaultNamespace, "job-false", map[string]string{DefaultLabelKey: "0"}, now.Add(-2*time.Hour)),
			makeJob(DefaultNamespace, "job-true", sandboxLabels("sb-job1"), now.Add(-2*time.Hour)),
		},
	}
	dk := &fakeDocker{containers: []DockerContainer{
		{ID: "c-nolabel", Labels: nil, State: "exited", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "c-false", Labels: map[string]string{DefaultLabelKey: "false"}, State: "dead", CreatedAt: now.Add(-2 * time.Hour)},
		{ID: "c-true", Labels: sandboxLabels("sb-d1"), State: "exited", CreatedAt: now.Add(-2 * time.Hour)},
	}}

	r, err := NewReaper(ReaperConfig{
		Pods: pods, DockerList: dk.list, DockerRemove: dk.remove,
		Force: true, OlderThan: 10 * time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}

	if len(pods.listPodSelectors) == 0 || pods.listPodSelectors[0] != "claude-go.sandbox=true" {
		t.Fatalf("ListPods selector = %v, want claude-go.sandbox=true", pods.listPodSelectors)
	}
	if len(pods.listJobSelectors) == 0 || pods.listJobSelectors[0] != "claude-go.sandbox=true" {
		t.Fatalf("ListJobs selector = %v, want claude-go.sandbox=true", pods.listJobSelectors)
	}

	if rep.Candidates != 3 || rep.Deleted != 3 {
		t.Fatalf("Candidates=%d Deleted=%d, want 3/3 (only properly labeled)", rep.Candidates, rep.Deleted)
	}
	if len(pods.deletedPods) != 1 || pods.deletedPods[0] != DefaultNamespace+"/sb-true" {
		t.Fatalf("deletedPods = %v", pods.deletedPods)
	}
	if len(pods.deletedJobs) != 1 || pods.deletedJobs[0] != DefaultNamespace+"/job-true" {
		t.Fatalf("deletedJobs = %v", pods.deletedJobs)
	}
	if len(dk.removedIDs) != 1 || dk.removedIDs[0] != "c-true" {
		t.Fatalf("removedIDs = %v", dk.removedIDs)
	}

	// 自定义 LabelKey 也只认自定义 key
	pods2 := &fakePodSource{ns: "ns2", pods: []k8sclient.Pod{
		makePod("ns2", "p-default-lk", sandboxLabels("x"), "Failed", now.Add(-time.Hour)),
		makePod("ns2", "p-custom-lk", map[string]string{"my.io/sb": "true"}, "Failed", now.Add(-time.Hour)),
	}}
	r2, err := NewReaper(ReaperConfig{Pods: pods2, Namespace: "ns2", LabelKey: "my.io/sb", Force: true, OlderThan: time.Minute, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r2.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if len(pods2.deletedPods) != 1 || pods2.deletedPods[0] != "ns2/p-custom-lk" {
		t.Fatalf("custom LabelKey handling wrong: %v", pods2.deletedPods)
	}
	if pods2.listPodSelectors[0] != "my.io/sb=true" {
		t.Fatalf("custom selector = %q", pods2.listPodSelectors[0])
	}
}

func TestReaperInvariant3_ExpiryCriteriaAndActiveProtection(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()

	recs := []sandbox.LedgerRecord{
		// active 且未过期：即使创建时间很老也绝不删
		func() sandbox.LedgerRecord {
			r := sampleRecord("l-active-old", 1, StateActive, now.Add(-5*time.Hour))
			r.PodName = "pod-active-old"
			r.ExpiresAt = now.Add(time.Hour)
			return r
		}(),
		// active 但已过期：按过期判据回收
		func() sandbox.LedgerRecord {
			r := sampleRecord("l-active-exp", 1, StateActive, now.Add(-2*time.Hour))
			r.PodName = "pod-active-exp"
			r.ExpiresAt = now.Add(-time.Second)
			return r
		}(),
		// 账本 failed：按 namespace+pod_name 匹配回收
		func() sandbox.LedgerRecord {
			r := sampleRecord("l-failed", 1, StateFailed, now.Add(-5*time.Minute))
			r.PodName = "pod-failed"
			return r
		}(),
		// 账本 retired：按 sandbox_id 标签匹配回收（无 PodName）
		func() sandbox.LedgerRecord {
			r := sampleRecord("l-retired", 1, StateRetired, now.Add(-5*time.Minute))
			r.SandboxID = "sb-retired-match"
			r.PodName = ""
			return r
		}(),
	}
	store, _ := newTestStore(t)
	for _, r := range recs {
		if err := store.Put(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	pods := &fakePodSource{
		ns: DefaultNamespace,
		pods: []k8sclient.Pod{
			makePod(DefaultNamespace, "pod-active-old", sandboxLabels("sb-l-active-old"), "Running", now.Add(-5*time.Hour)),
			makePod(DefaultNamespace, "pod-active-exp", sandboxLabels("sb-l-active-exp"), "Running", now.Add(-2*time.Hour)),
			makePod(DefaultNamespace, "pod-failed", sandboxLabels("sb-l-failed"), "Running", now.Add(-5*time.Minute)),
			makePod(DefaultNamespace, "pod-by-sbid", map[string]string{DefaultLabelKey: "true", DefaultLabelKey + ".id": "sb-retired-match"}, "Running", now.Add(-5*time.Minute)),
			makePod(DefaultNamespace, "orphan-old", sandboxLabels("sb-orphan-old"), "Running", now.Add(-20*time.Minute)),
			makePod(DefaultNamespace, "orphan-young", sandboxLabels("sb-orphan-young"), "Running", now.Add(-2*time.Minute)),
			// 孤儿 Succeeded 终态超过 OlderThan（结束时间 15 分钟前）
			{
				Metadata: k8sclient.ObjectMeta{Name: "orphan-term-old", Namespace: DefaultNamespace, Labels: sandboxLabels("sb-t"), CreationTimestamp: now.Add(-18 * time.Minute)},
				Status: k8sclient.PodStatus{
					Phase: "Succeeded",
					ContainerStatuses: []k8sclient.ContainerStatus{{
						Name: "main", State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{FinishedAt: now.Add(-15 * time.Minute)}},
					}},
				},
			},
			// 孤儿 Succeeded 终态未超过 OlderThan（5 分钟前刚结束），且创建时间也未超 OlderThan -> 不删
			makePod(DefaultNamespace, "orphan-term-young", sandboxLabels("sb-ty"), "Succeeded", now.Add(-8*time.Minute)),
		},
	}
	dk := &fakeDocker{containers: []DockerContainer{
		// 活跃运行中的容器：无账本记录也不按 exited 清理（只处理 exited/dead/created）
		{ID: "c-running", Labels: sandboxLabels("sb-run"), State: "running", CreatedAt: now.Add(-time.Hour)},
		{ID: "c-exited-old", Labels: sandboxLabels("sb-ex1"), State: "exited", CreatedAt: now.Add(-time.Hour)},
		{ID: "c-exited-young", Labels: sandboxLabels("sb-ex2"), State: "exited", CreatedAt: now.Add(-time.Minute)},
		{ID: "c-dead-old", Labels: sandboxLabels("sb-dead"), State: "dead", CreatedAt: now.Add(-time.Hour)},
		{ID: "c-created-old", Labels: sandboxLabels("sb-cr"), State: "created", CreatedAt: now.Add(-time.Hour)},
		// 账本 active 未过期的 exited 容器：受账本 active 保护
		{ID: "c-exited-protected", Labels: sandboxLabels("sb-active-protect"), State: "exited", CreatedAt: now.Add(-time.Hour)},
	}}

	protectRec := sampleRecord("l-protect-sb", 1, StateActive, now.Add(-time.Hour))
	protectRec.ExpiresAt = now.Add(time.Hour)
	protectRec.SandboxID = "sb-active-protect"
	if err := store.Put(ctx, protectRec); err != nil {
		t.Fatal(err)
	}

	r, err := NewReaper(ReaperConfig{
		Store: store, Pods: pods, DockerList: dk.list, DockerRemove: dk.remove,
		Force: true, OlderThan: 10 * time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("unexpected errors: %v", rep.Errors)
	}

	deletedPods := map[string]bool{}
	for _, p := range pods.deletedPods {
		deletedPods[strings.TrimPrefix(p, DefaultNamespace+"/")] = true
	}
	wantPodsDeleted := map[string]bool{
		"pod-active-exp": true, "pod-failed": true, "pod-by-sbid": true,
		"orphan-old": true, "orphan-term-old": true,
	}
	for _, p := range pods.pods {
		if deletedPods[p.Metadata.Name] != wantPodsDeleted[p.Metadata.Name] {
			t.Errorf("pod %s deleted=%v, want %v", p.Metadata.Name, deletedPods[p.Metadata.Name], wantPodsDeleted[p.Metadata.Name])
		}
	}

	removedSet := map[string]bool{}
	for _, id := range dk.removedIDs {
		removedSet[id] = true
	}
	wantC := map[string]bool{"c-exited-old": true, "c-dead-old": true, "c-created-old": true}
	for _, c := range dk.containers {
		if removedSet[c.ID] != wantC[c.ID] {
			t.Errorf("container %s removed=%v, want %v", c.ID, removedSet[c.ID], wantC[c.ID])
		}
	}
}

func TestReaperInvariant4_NotFoundToleratedAndErrorsIsolated(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()

	pods := &fakePodSource{
		ns: DefaultNamespace,
		pods: []k8sclient.Pod{
			makePod(DefaultNamespace, "p-404", sandboxLabels("s1"), "Running", now.Add(-time.Hour)),
			makePod(DefaultNamespace, "p-err", sandboxLabels("s2"), "Running", now.Add(-time.Hour)),
			makePod(DefaultNamespace, "p-ok", sandboxLabels("s3"), "Running", now.Add(-time.Hour)),
		},
		jobs: []k8sclient.Job{
			makeJob(DefaultNamespace, "j-404", sandboxLabels("j1"), now.Add(-time.Hour)),
			makeJob(DefaultNamespace, "j-err", sandboxLabels("j2"), now.Add(-time.Hour)),
		},
		podErr: map[string]error{
			"p-404": &k8sclient.StatusError{Code: 404, Reason: "NotFound"},
			"p-err": errors.New("api server boom"),
		},
		jobErr: map[string]error{
			"j-404": &k8sclient.StatusError{Code: 404},
			"j-err": errors.New("forbidden"),
		},
	}
	dk := &fakeDocker{
		containers: []DockerContainer{
			{ID: "c-404", Labels: sandboxLabels("d1"), State: "exited", CreatedAt: now.Add(-time.Hour)},
			{ID: "c-err", Labels: sandboxLabels("d2"), State: "exited", CreatedAt: now.Add(-time.Hour)},
			{ID: "c-ok", Labels: sandboxLabels("d3"), State: "exited", CreatedAt: now.Add(-time.Hour)},
		},
		removeErr: map[string]error{
			"c-404": errors.New("Error response from daemon: No such container: c-404"),
			"c-err": errors.New("daemon unavailable"),
		},
	}

	r, err := NewReaper(ReaperConfig{
		Pods: pods, DockerList: dk.list, DockerRemove: dk.remove,
		Force: true, OlderThan: time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce returned error for item-level failures: %v", err)
	}
	// 3 pods + 2 jobs + 3 containers = 8 candidates
	if rep.Candidates != 8 {
		t.Fatalf("Candidates = %d, want 8", rep.Candidates)
	}
	// 成功/404：p-404、p-ok、j-404、c-404、c-ok = 5
	if rep.Deleted != 5 {
		t.Fatalf("Deleted = %d, want 5", rep.Deleted)
	}
	// 失败 3 个：p-err、j-err、c-err
	if len(rep.Errors) != 3 {
		t.Fatalf("Errors len = %d, want 3: %v", len(rep.Errors), rep.Errors)
	}
	actionByName := map[string]ReapAction{}
	for _, a := range rep.Actions {
		actionByName[a.Kind+":"+a.Name] = a
	}
	if !actionByName["job:j-404"].Deleted || actionByName["job:j-err"].Deleted {
		t.Fatalf("job Deleted flags wrong: %+v", actionByName)
	}
	byID := map[string]ReapAction{}
	for _, a := range rep.Actions {
		byID[a.ID] = a
	}
	if !byID["c-404"].Deleted || byID["c-err"].Deleted || !byID["c-ok"].Deleted {
		t.Fatalf("container Deleted flags wrong: %+v", rep.Actions)
	}
	if actionByName["pod:p-404"].Deleted == false || actionByName["pod:p-err"].Deleted == true || actionByName["pod:p-ok"].Deleted == false {
		t.Fatalf("pod Deleted flags wrong: %+v", actionByName)
	}
}

func TestReaperInvariant5_LedgerRetirementAndFencingIgnored(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()
	store, _ := newTestStore(t)

	// 1) failed 账本记录 + 对应 Pod 被删除 -> retired，epoch 不变
	r1 := sampleRecord("lease-failed", 7, StateFailed, now.Add(-time.Hour))
	r1.PodName = "pod-del-1"
	if err := store.Put(ctx, r1); err != nil {
		t.Fatal(err)
	}
	// 2) active 已过期但资源本就不存在 -> retired
	r2 := sampleRecord("lease-exp-absent", 3, StateActive, now.Add(-2*time.Hour))
	r2.PodName = "pod-absent"
	r2.ExpiresAt = now.Add(-time.Minute)
	if err := store.Put(ctx, r2); err != nil {
		t.Fatal(err)
	}
	// 3) active 未过期且 Pod 存活 -> 保持 active 不动
	r3 := sampleRecord("lease-active-alive", 2, StateActive, now.Add(-time.Hour))
	r3.PodName = "pod-alive"
	r3.ExpiresAt = now.Add(time.Hour)
	if err := store.Put(ctx, r3); err != nil {
		t.Fatal(err)
	}
	// 4) 测试 ErrLeaseFenced：删除回调中其它写入方抢先 bump epoch 到 99，Reaper 用旧 epoch 6 更新 -> 忽略且原记录不被覆盖
	r4 := sampleRecord("lease-race", 6, StateFailed, now.Add(-time.Hour))
	r4.PodName = "pod-race"
	if err := store.Put(ctx, r4); err != nil {
		t.Fatal(err)
	}

	pods := &fakePodSource{
		ns: DefaultNamespace,
		pods: []k8sclient.Pod{
			makePod(DefaultNamespace, "pod-del-1", sandboxLabels("sb-l-failed-x"), "Running", now.Add(-time.Hour)),
			makePod(DefaultNamespace, "pod-alive", map[string]string{DefaultLabelKey: "true", DefaultLabelKey + ".id": r3.SandboxID}, "Running", now.Add(-time.Hour)),
			makePod(DefaultNamespace, "pod-race", map[string]string{DefaultLabelKey: "true", DefaultLabelKey + ".id": r4.SandboxID}, "Running", now.Add(-time.Hour)),
		},
		onDeletePod: func(ns, name string) {
			if name == "pod-race" {
				// 并发写者把 lease-race 推进到 epoch 99 且状态保持 active（续期场景）
				bumped := sampleRecord("lease-race", 99, StateActive, now.Add(-time.Hour))
				bumped.PodName = "pod-race"
				if err := store.Put(ctx, bumped); err != nil {
					t.Errorf("concurrent Put in hook: %v", err)
				}
			}
		},
	}

	r, err := NewReaper(ReaperConfig{
		Store: store, Pods: pods, Force: true, OlderThan: 10 * time.Minute, Now: func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatalf("RunOnce err: %v", err)
	}
	if len(rep.Errors) != 0 {
		t.Fatalf("expected no Errors (ErrLeaseFenced must be ignored), got %v", rep.Errors)
	}

	g1, _ := store.Get(ctx, "lease-failed")
	if g1.State != StateRetired || g1.Epoch != 7 {
		t.Fatalf("lease-failed state/epoch = %s/%d, want retired/7", g1.State, g1.Epoch)
	}
	g2, _ := store.Get(ctx, "lease-exp-absent")
	if g2.State != StateRetired || g2.Epoch != 3 {
		t.Fatalf("lease-exp-absent state/epoch = %s/%d, want retired/3", g2.State, g2.Epoch)
	}
	g3, _ := store.Get(ctx, "lease-active-alive")
	if g3.State != StateActive {
		t.Fatalf("active unexpired lease state changed: %+v", g3)
	}
	g4, _ := store.Get(ctx, "lease-race")
	if g4.Epoch != 99 || g4.State != StateActive {
		t.Fatalf("fenced lease was clobbered by reaper: %+v", g4)
	}
}

func TestReaperDefaultsNilStoreAndPodsNamespace(t *testing.T) {
	ctx := context.Background()
	now := fixedNow()
	pods := &fakePodSource{
		ns: "custom-default-ns",
		pods: []k8sclient.Pod{
			makePod("custom-default-ns", "orphan", sandboxLabels("s"), "Running", now.Add(-20*time.Minute)),
			makePod("custom-default-ns", "orphan-young", sandboxLabels("s2"), "Running", now.Add(-5*time.Minute)), // 验证 OlderThan 默认 10min
		},
	}
	r, err := NewReaper(ReaperConfig{Pods: pods, Force: true, Now: func() time.Time { return now }})
	if err != nil {
		t.Fatal(err)
	}
	if r.namespace != "custom-default-ns" || r.labelKey != DefaultLabelKey || r.olderThan != defaultOlderThan {
		t.Fatalf("defaults wrong: ns=%s lk=%s older=%s", r.namespace, r.labelKey, r.olderThan)
	}
	rep, err := r.RunOnce(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// Store=nil：不写账本，只清理 K8s；候选应为 1 个 orphan（10min 内 young 不清理）
	if rep.Candidates != 1 || len(pods.deletedPods) != 1 || !strings.HasSuffix(pods.deletedPods[0], "orphan") {
		t.Fatalf("nil store reap = candidates=%d deleted=%v", rep.Candidates, pods.deletedPods)
	}

	// Pods=nil 时 Namespace 回退到 claude-go-sandbox
	r2, err := NewReaper(ReaperConfig{})
	if err != nil || r2.namespace != DefaultNamespace {
		t.Fatalf("fallback namespace = %s, err=%v", r2.namespace, err)
	}
}
