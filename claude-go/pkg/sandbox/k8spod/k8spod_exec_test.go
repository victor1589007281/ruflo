package k8spod

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func TestExecFailureTaxonomyAndCleanup(t *testing.T) {
	cases := []struct {
		name       string
		cfgFn      func(cfg *Config)
		specFn     func(s *sandbox.CommandSpec)
		onGet      func(n int, p *k8sclient.Pod)
		logText    string
		wantKind   sandbox.FailureKind
		wantExit   int
		maxWallDur time.Duration
	}{
		{
			name: "exit code 42 -> process_failed with real exit code",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
			},
			onGet:    func(n int, p *k8sclient.Pod) { setContainerTerminated(p, 42, "Error", time.Now()) },
			wantKind: sandbox.FailureProcessFailed,
			wantExit: 42,
		},
		{
			name: "OOMKilled -> sandbox_oom",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
			},
			onGet:    func(n int, p *k8sclient.Pod) { setContainerTerminated(p, 137, "OOMKilled", time.Now()) },
			wantKind: sandbox.FailureOOM,
			wantExit: 137,
		},
		{
			name: "command timeout while Running -> sandbox_timeout and pod deleted",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 300 * time.Millisecond
			},
			cfgFn:      func(c *Config) { c.StartupGrace = 10 * time.Second },
			onGet:      func(n int, p *k8sclient.Pod) { setContainerRunning(p, time.Now().Add(-time.Second)) },
			wantKind:   sandbox.FailureTimeout,
			wantExit:   -1,
			maxWallDur: 3 * time.Second,
		},
		{
			name: "startup grace timeout -> setup failed",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
			},
			cfgFn:      func(c *Config) { c.StartupGrace = 300 * time.Millisecond },
			onGet:      func(n int, p *k8sclient.Pod) {},
			wantKind:   sandbox.FailureSetup,
			wantExit:   -1,
			maxWallDur: 3 * time.Second,
		},
		{
			name: "Unschedulable -> fast node capacity failure",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
			},
			cfgFn: func(c *Config) { c.StartupGrace = 15 * time.Second },
			onGet: func(n int, p *k8sclient.Pod) {
				p.Status.Phase = "Pending"
				p.Status.Conditions = []k8sclient.PodCondition{{
					Type: "PodScheduled", Status: "False", Reason: "Unschedulable", Message: "0/3 nodes are available",
				}}
			},
			wantKind:   sandbox.FailureNodeCapacity,
			wantExit:   -1,
			maxWallDur: 3 * time.Second,
		},
		{
			name: "ImagePullBackOff -> setup failed with reason",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
			},
			onGet: func(n int, p *k8sclient.Pod) {
				p.Status.Phase = "Pending"
				p.Status.ContainerStatuses = []k8sclient.ContainerStatus{{
					Name:  containerName,
					State: k8sclient.ContainerState{Waiting: &k8sclient.WaitingState{Reason: "ImagePullBackOff", Message: "back-off pulling image"}},
				}}
			},
			wantKind: sandbox.FailureSetup,
			wantExit: -1,
		},
		{
			name: "output > OutputMaxBytes -> output_limit (priority over exit 0)",
			specFn: func(s *sandbox.CommandSpec) {
				s.Limits.Timeout = 5 * time.Second
				s.Limits.OutputMaxBytes = 1024
				s.Limits.PreviewMaxBytes = 512
			},
			onGet:    func(n int, p *k8sclient.Pod) { setContainerTerminated(p, 0, "Completed", time.Now()) },
			logText:  strings.Repeat("x", 4096),
			wantKind: sandbox.FailureOutputLimit,
			wantExit: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakePodAPI("sbx-ns")
			f.logText = tc.logText
			f.onGet = tc.onGet
			cfg := Config{
				Client: f, NetworkDisabled: true,
				PollInterval: 15 * time.Millisecond, StartupGrace: 5 * time.Second,
			}
			if tc.cfgFn != nil {
				tc.cfgFn(&cfg)
			}
			d, err := NewDriver(cfg)
			if err != nil {
				t.Fatal(err)
			}
			inst, err := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{})
			if err != nil {
				t.Fatal(err)
			}
			spec := sandbox.CommandSpec{Args: []string{"sh", "-c", "test"}}
			if tc.specFn != nil {
				tc.specFn(&spec)
			}
			start := time.Now()
			res, err := inst.Exec(context.Background(), spec)
			wall := time.Since(start)
			if res == nil || res.FailureKind != tc.wantKind {
				t.Fatalf("FailureKind = %v, want %v (res=%+v)", res.FailureKind, tc.wantKind, res)
			}
			if res.Err == nil || err == nil {
				t.Fatalf("expected non-nil Err and error return, got res.Err=%v err=%v", res.Err, err)
			}
			if res.ExitCode != tc.wantExit {
				t.Fatalf("ExitCode = %d, want %d", res.ExitCode, tc.wantExit)
			}
			if tc.maxWallDur > 0 && wall > tc.maxWallDur {
				t.Fatalf("Exec wall time %v exceeded %v", wall, tc.maxWallDur)
			}
			if tc.wantKind == sandbox.FailureOutputLimit && (!res.OutputTruncated || len(res.StdoutPreview) != 512) {
				t.Fatalf("OutputTruncated/preview cap wrong: trunc=%v len=%d", res.OutputTruncated, len(res.StdoutPreview))
			}
			if tc.wantKind == sandbox.FailureProcessFailed && !strings.Contains(res.Err.Error(), "exit code 42") {
				t.Fatalf("process failed error should mention exit code: %v", res.Err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.pods) != 0 || len(f.nps) != 0 {
				t.Fatalf("Pod/NP leaked after failure: pods=%v nps=%v", f.pods, f.nps)
			}
		})
	}
}

func TestReleaseInspectDestroyAndCleanupOrphans(t *testing.T) {
	f := newFakePodAPI("sbx-ns")
	d, err := NewDriver(Config{Client: f, PollInterval: 10 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	inst, err := d.Acquire(ctx, sandbox.DriverAcquireSpec{AcquireSpec: sandbox.AcquireSpec{LeaseTTL: 2 * time.Minute}})
	if err != nil {
		t.Fatal(err)
	}
	if l := inst.Lease(); time.Until(l.ExpiresAt) > 2*time.Minute+time.Second || time.Until(l.ExpiresAt) < 110*time.Second {
		t.Fatalf("custom LeaseTTL not respected: %v", l.ExpiresAt)
	}

	st, _ := d.Inspect(ctx, inst.ID())
	if st.ID != inst.ID() || st.Driver != "k8s-pod" || st.Phase == "" || st.AcquirePath != sandbox.AcquireNewPod || st.Lease.ID == "" {
		t.Fatalf("unexpected Inspect status: %+v", st)
	}
	if _, err := d.Inspect(ctx, "does-not-exist"); !errors.Is(err, sandbox.ErrInstanceNotFound) {
		t.Fatalf("Inspect unknown id must wrap ErrInstanceNotFound, got %v", err)
	}

	// Release idempotency and fencing.
	if err := inst.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if err := inst.Release(ctx); err != nil {
		t.Fatalf("second Release must be idempotent: %v", err)
	}
	res, err := inst.Exec(ctx, sandbox.CommandSpec{Args: []string{"echo", "hi"}})
	if err == nil || res.FailureKind != sandbox.FailureLeaseFenced || !errors.Is(err, sandbox.ErrLeaseFenced) {
		t.Fatalf("Exec after Release must be fenced with ErrLeaseFenced: res=%+v err=%v", res, err)
	}

	// Seed orphan and decoy pods. Force fake ListPods to ignore selectors to prove client-side checks.
	now := time.Now()
	putPod := func(name string, age time.Duration, lbl map[string]string) {
		f.pods[name] = &k8sclient.Pod{
			Metadata: k8sclient.ObjectMeta{Name: name, Namespace: "sbx-ns", Labels: lbl, CreationTimestamp: now.Add(-age)},
		}
	}
	ownedLabels := func(instID string) map[string]string {
		m := map[string]string{labelSandbox: "true", labelDriver: "k8s-pod"}
		if instID != "" {
			m[labelInstID] = labelValueSafe(instID)
		}
		return m
	}
	putPod("orphan-old", 2*time.Hour, ownedLabels("someone-else"))
	putPod("orphan-fresh", 1*time.Minute, ownedLabels(""))
	putPod("decoy-unlabeled", 2*time.Hour, map[string]string{labelSandbox: "true"})
	putPod("decoy-legacy-k8s", 2*time.Hour, map[string]string{labelSandbox: "true", labelDriver: "legacy-k8s"})
	inst2, _ := d.Acquire(ctx, sandbox.DriverAcquireSpec{})
	inst2ID := inst2.ID()
	putPod("pod-of-inst2", time.Hour, ownedLabels(inst2ID))
	putPod("pod-of-inst2-decoy", time.Hour, map[string]string{labelSandbox: "false", labelDriver: "k8s-pod", labelInstID: labelValueSafe(inst2ID)})
	f.ignoreSelector = true

	beforeDel := f.deletePodCnt
	cands, err := CleanupOrphans(ctx, f, "sbx-ns", time.Hour, false)
	if err != nil {
		t.Fatal(err)
	}
	// Candidates with olderThan=1h: orphan-old and pod-of-inst2; NOT orphan-fresh or decoys.
	wantCands := map[string]bool{"orphan-old": true, "pod-of-inst2": true}
	if len(cands) != len(wantCands) {
		t.Fatalf("dry-run candidates = %v, want %v", cands, wantCands)
	}
	for _, c := range cands {
		if !wantCands[c] {
			t.Fatalf("unexpected candidate %s in %v", c, cands)
		}
	}
	if f.deletePodCnt != beforeDel || f.deleteNPCnt != 0 {
		t.Fatalf("dry-run CleanupOrphans made Delete calls: pod=%d np=%d", f.deletePodCnt-beforeDel, f.deleteNPCnt)
	}

	// Destroy scoped to inst2 labels only (must not delete decoy with labelSandbox=false).
	if err := d.Destroy(ctx, inst2ID, "test"); err != nil {
		t.Fatal(err)
	}
	if _, ok := f.pods["pod-of-inst2"]; ok {
		t.Fatal("Destroy failed to delete instance's labeled pod")
	}
	if _, ok := f.pods["pod-of-inst2-decoy"]; !ok {
		t.Fatal("Destroy deleted pod without claude-go.sandbox=true label")
	}
	if _, ok := f.pods["orphan-old"]; !ok {
		t.Fatal("Destroy deleted another instance's pod")
	}

	// Force=true CleanupOrphans deletes old orphans only.
	deleted, err := CleanupOrphans(ctx, f, "sbx-ns", time.Hour, true)
	if err != nil {
		t.Fatal(err)
	}
	if len(deleted) != 1 || deleted[0] != "orphan-old" {
		t.Fatalf("force CleanupOrphans deleted = %v, want [orphan-old]", deleted)
	}
	for _, survivor := range []string{"orphan-fresh", "decoy-unlabeled", "decoy-legacy-k8s", "pod-of-inst2-decoy"} {
		if _, ok := f.pods[survivor]; !ok {
			t.Fatalf("CleanupOrphans wrongly deleted %s", survivor)
		}
	}
}

func TestPodTimingMetricsJSONLAndEventsDegradation(t *testing.T) {
	dir := t.TempDir()
	on := true
	off := false
	sandbox.Configure(sandbox.Config{StateDir: dir, MetricsEnabled: &on, NetworkDisabled: &off})
	t.Cleanup(sandbox.ResetConfigForTest)

	t0 := time.Now().Add(-2 * time.Second)
	f := newFakePodAPI("sbx-ns")
	f.creationTS = t0
	f.onGet = func(n int, p *k8sclient.Pod) {
		switch n {
		case 1:
			p.Status.Phase = "Pending"
			p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: t0.Add(200 * time.Millisecond)}}
		case 2:
			p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: t0.Add(200 * time.Millisecond)}}
			setContainerRunning(p, t0.Add(1500*time.Millisecond))
		default:
			p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: t0.Add(200 * time.Millisecond)}}
			setContainerTerminated(p, 0, "Completed", t0.Add(1500*time.Millisecond))
		}
	}
	f.events = []k8sclient.Event{
		{Reason: "Pulling", Message: `Pulling image "golang:1.24"`, LastTimestamp: t0.Add(300 * time.Millisecond)},
		{Reason: "Pulled", Message: `Successfully pulled image "golang:1.24"`, LastTimestamp: t0.Add(1300 * time.Millisecond)},
	}
	d, err := NewDriver(Config{Client: f, PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	inst, _ := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{})
	res, err := inst.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}})
	if err != nil || res.Failed() {
		t.Fatalf("metrics run failed: %+v %v", res, err)
	}

	raw, err := os.ReadFile(filepath.Join(dir, "metrics", "sandbox.jsonl"))
	if err != nil {
		t.Fatalf("read sandbox.jsonl: %v", err)
	}
	type evt struct {
		Name   string            `json:"name"`
		Value  float64           `json:"value"`
		Labels map[string]string `json:"labels"`
	}
	found := map[string]evt{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var e evt
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			t.Fatalf("bad jsonl line: %v", err)
		}
		if e.Name == metrics.MSandboxRunCount {
			t.Fatalf("Driver must NEVER emit %s", metrics.MSandboxRunCount)
		}
		if e.Labels["runtime"] == "k8s-pod" {
			found[e.Name] = e
		}
	}
	for _, want := range []string{"sandbox_pod_ready_ms", "sandbox_pod_schedule_ms", "sandbox_image_pull_ms"} {
		e, ok := found[want]
		if !ok {
			t.Fatalf("missing metric %s in sandbox.jsonl (found keys: %v)", want, found)
		}
		if e.Labels["driver"] != "k8s-pod" {
			t.Fatalf("%s driver label = %q", want, e.Labels["driver"])
		}
		if want == "sandbox_image_pull_ms" {
			if e.Value <= 0 || e.Labels["cold"] != "true" || e.Labels["basis"] != "events" {
				t.Fatalf("image_pull metric fields wrong: %+v", e)
			}
		} else if e.Value <= 0 {
			t.Fatalf("%s value not positive: %+v", want, e)
		}
	}

	// Events RBAC 403 must degrade gracefully and never fail Exec.
	f.eventsErr = &k8sclient.StatusError{Code: 403, Reason: "Forbidden", Message: "cannot list events"}
	f.onGet = func(n int, p *k8sclient.Pod) {
		p.Status.Conditions = []k8sclient.PodCondition{{Type: "PodScheduled", Status: "True", LastTransitionTime: time.Now()}}
		setContainerTerminated(p, 0, "Completed", time.Now())
	}
	res2, err := inst.Exec(context.Background(), sandbox.CommandSpec{Args: []string{"true"}})
	if err != nil || res2.Failed() {
		t.Fatalf("Exec must succeed despite events 403: %+v %v", res2, err)
	}
}
