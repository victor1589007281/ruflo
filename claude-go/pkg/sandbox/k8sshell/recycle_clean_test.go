package k8sshell

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestRemovedContainerCleaned(t *testing.T) {
	ctr := func(name string) k8sclient.Container { return k8sclient.Container{Name: name} }
	cases := []struct {
		name string
		pod  *k8sclient.Pod
		want bool
	}{
		{name: "nil pod", pod: nil, want: false},
		{
			name: "still in spec and terminated",
			pod: &k8sclient.Pod{
				Spec:   k8sclient.PodSpec{Containers: []k8sclient.Container{ctr("w-a")}},
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{{Name: "w-a", State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{ExitCode: 0}}}}},
			},
			want: false,
		},
		{
			name: "removed and status gone",
			pod: &k8sclient.Pod{
				Spec: k8sclient.PodSpec{Containers: []k8sclient.Container{ctr(keeperName)}},
			},
			want: true,
		},
		{
			name: "removed but still running",
			pod: &k8sclient.Pod{
				Spec: k8sclient.PodSpec{Containers: []k8sclient.Container{ctr(keeperName)}},
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{
					{Name: "w-a", Ready: true, State: k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: time.Now()}}},
				}},
			},
			want: false,
		},
		{
			name: "removed but running not ready",
			pod: &k8sclient.Pod{
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{
					{Name: "w-a", Ready: false, State: k8sclient.ContainerState{Running: &k8sclient.RunningState{StartedAt: time.Now()}}},
				}},
			},
			want: false,
		},
		{
			name: "removed and waiting",
			pod: &k8sclient.Pod{
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{
					{Name: "w-a", State: k8sclient.ContainerState{Waiting: &k8sclient.WaitingState{Reason: "ContainerCreating"}}},
				}},
			},
			want: false,
		},
		{
			name: "removed and terminated",
			pod: &k8sclient.Pod{
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{
					{Name: "w-a", Ready: false, State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{ExitCode: 143, FinishedAt: time.Now()}}},
				}},
			},
			want: true,
		},
		{
			name: "removed terminated but ready true is not clean",
			pod: &k8sclient.Pod{
				Status: k8sclient.PodStatus{ContainerStatuses: []k8sclient.ContainerStatus{
					{Name: "w-a", Ready: true, State: k8sclient.ContainerState{Terminated: &k8sclient.TerminatedState{ExitCode: 0}}},
				}},
			},
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := removedContainerCleaned(tc.pod, "w-a"); got != tc.want {
				t.Fatalf("removedContainerCleaned() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecycleWithLingeringTerminatedStatusReusesShell(t *testing.T) {
	fk := newFakeKube()
	fk.modelKubeletRemovedRetention = true
	fk.terminateAfterPolls = 2 // 移除后 status 再停留 Running 2 轮才转 Terminated，且永不从 status 消失
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.Pool.MinIdleShells = 0
	})
	ctx := context.Background()

	const rounds = 12 // 超过 kubelet maxRemovedContainers=10
	seenNames := map[string]bool{}
	firstShell := ""
	for i := 0; i < rounds; i++ {
		spec := poolAcquireSpec("td-linger")
		if i > 0 {
			// 第 1 轮起强制只领预热/回收壳：绝不现场建壳，验证回收壳真实可复用。
			spec.PoolMode = sandbox.PoolRequireWarm
		}
		inst, err := d.Acquire(ctx, spec)
		if err != nil {
			t.Fatalf("round %d Acquire: %v (status=%+v)", i, err, instStatus(inst))
		}
		shName := inst.(*Instance).shell.name
		cn := instStatus(inst).ContainerName
		if i == 0 {
			firstShell = shName
		} else {
			if shName != firstShell {
				t.Fatalf("round %d expected shell %s, got %s", i, firstShell, shName)
			}
			if instStatus(inst).AcquirePath != sandbox.AcquirePoolHit {
				t.Fatalf("round %d expected pool-hit, got %s", i, instStatus(inst).AcquirePath)
			}
		}
		if seenNames[cn] {
			t.Fatalf("worker container name reused: %s", cn)
		}
		seenNames[cn] = true

		mustExecOK(t, ctx, inst, "echo", "round-ok")
		if err := inst.Release(ctx); err != nil {
			t.Fatalf("round %d Release: %v", i, err)
		}
		if !waitUntil(3*time.Second, func() bool { return instStatus(inst).Phase == "IdleClean" }) {
			t.Fatalf("round %d slot not recycled to IdleClean with lingering Terminated status: %+v", i, instStatus(inst))
		}
		st := instStatus(inst)
		if st.SlotRecyclableMs >= 1000 {
			t.Fatalf("round %d recycle took too long (%v ms) — must not wait 30s or full cleanTimeout", i, st.SlotRecyclableMs)
		}
		// 验证旧容器 status 确实仍以 Terminated 残留（不是因 status 消失才判 clean）。
		pod, gerr := fk.GetPod(ctx, fk.ns, shName)
		if gerr != nil {
			t.Fatalf("round %d GetPod: %v", i, gerr)
		}
		cs := findContainerStatus(pod, cn)
		if cs == nil || cs.State.Terminated == nil {
			t.Fatalf("round %d expected old container %s Terminated status lingering in pod status, got %+v", i, cn, cs)
		}
	}

	fk.mu.Lock()
	created := fk.createPodCalls
	deleted := fk.deletePodCalls
	fk.mu.Unlock()
	if created != 1 || deleted != 0 {
		t.Fatalf("expected 1 shell created and 0 retired across %d lingering-status recycles, got created=%d deleted=%d", rounds, created, deleted)
	}
}

func TestRecycleRefusesShellWhenOldWorkerStillRunning(t *testing.T) {
	fk := newFakeKube()
	fk.removeStatusClearPolls = 100000 // 移除后旧容器 status 一直保持 Running 不终止
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		// cleanTimeout = min(30s, max(StartupTimeout, 1s))：设为 1s 避免测试空等。
		c.StartupTimeout = time.Second
	})
	ctx := context.Background()

	inst, err := d.Acquire(ctx, poolAcquireSpec("td-stuck"))
	if err != nil {
		t.Fatal(err)
	}
	shName := inst.(*Instance).shell.name

	if err := inst.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(4*time.Second, func() bool {
		st := instStatus(inst)
		return st.Phase == "Retiring" && strings.Contains(st.Detail, "timed out")
	}) {
		t.Fatalf("expected shell retirement after terminate timeout for still-Running old worker, got %+v", instStatus(inst))
	}
	// 壳已被退役删除，绝不会以 idle_clean 复用。
	if !waitUntil(3*time.Second, func() bool {
		_, gerr := fk.GetPod(ctx, fk.ns, shName)
		return isStatusCode(gerr, 404)
	}) {
		t.Fatalf("expected stuck shell pod %s deleted on terminate timeout", shName)
	}
}
