package k8sshell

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
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

type jsonlEvent struct {
	Name   string            `json:"name"`
	Value  float64           `json:"value"`
	Module string            `json:"module"`
	Labels map[string]string `json:"labels"`
}

func readSandboxJSONL(t *testing.T, stateDir string) ([]jsonlEvent, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(stateDir, "metrics", "sandbox.jsonl"))
	if err != nil {
		t.Fatalf("read metrics/sandbox.jsonl: %v", err)
	}
	var out []jsonlEvent
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var ev jsonlEvent
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			t.Fatalf("bad JSONL line %q: %v", line, err)
		}
		if ev.Name == "" {
			t.Fatalf("metric line missing name: %s", line)
		}
		out = append(out, ev)
	}
	return out, string(raw)
}

func assertLabelKeys(t *testing.T, ev jsonlEvent, want ...string) {
	t.Helper()
	if len(ev.Labels) != len(want) {
		t.Fatalf("metric %s labels = %v, want exact keys %v", ev.Name, ev.Labels, want)
	}
	for _, k := range want {
		if _, ok := ev.Labels[k]; !ok {
			t.Fatalf("metric %s missing label %q in %v", ev.Name, k, ev.Labels)
		}
	}
}

func TestMetricsJSONLContractNoFakeMetricsAndNoTokenLeak(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	stateDir := t.TempDir()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.StateDir = stateDir
		c.StartupTimeout = 1 * time.Second
		c.Pool.MaxShells = 8
	})

	// 开启当前测试目录的指标落盘（不碰进程全局默认目录）。
	sandbox.Configure(sandbox.Config{
		StateDir:       stateDir,
		MetricsEnabled: boolPtr(true),
	})

	ctx := context.Background()

	// 第 1 轮：正常命令 -> clean slot recycle（outcome=ok）
	inst1, err := d.Acquire(ctx, poolAcquireSpec("td-metrics"))
	if err != nil {
		t.Fatal(err)
	}
	mustExecOK(t, ctx, inst1, "echo", "round1-ok")
	if err := inst1.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(4*time.Second, func() bool { return instStatus(inst1).Phase == "IdleClean" }) {
		t.Fatalf("inst1 should recycle to IdleClean: %+v", instStatus(inst1))
	}

	// 第 2 轮：pool-hit 后 Exec 超时 -> 整壳退役（outcome=retired）
	inst2, err := d.Acquire(ctx, poolAcquireSpec("td-metrics"))
	if err != nil {
		t.Fatal(err)
	}
	if instStatus(inst2).AcquirePath != sandbox.AcquirePoolHit {
		t.Fatalf("expected round2 pool-hit, got %s", instStatus(inst2).AcquirePath)
	}
	inst2.(*Instance).client.(*fakeAgentClient).execFn = func(ctx context.Context, req agentproto.ExecRequest) (<-chan agentproto.ExecEvent, error) {
		ch := make(chan agentproto.ExecEvent)
		go func() {
			<-ctx.Done()
			close(ch)
		}()
		return ch, nil
	}
	specTo := sandbox.CommandSpec{Args: []string{"sleep", "99"}}
	specTo.Limits.Timeout = 80 * time.Millisecond
	res2, err2 := inst2.Exec(ctx, specTo)
	if err2 == nil || res2.FailureKind != sandbox.FailureTimeout {
		t.Fatalf("round2 expected timeout, got %+v err=%v", res2, err2)
	}
	_ = inst2.Release(ctx)
	if !waitUntil(5*time.Second, func() bool { return instStatus(inst2).SlotRecyclableMs > 0 }) {
		t.Fatalf("inst2 retire recycle did not finish: %+v", instStatus(inst2))
	}

	// 第 3 轮：worker status 清理超时 -> outcome=timeout + cleanup_failed_count{terminate_timeout}
	inst3, err := d.Acquire(ctx, poolAcquireSpec("td-metrics"))
	if err != nil {
		t.Fatal(err)
	}
	c3 := instStatus(inst3).ContainerName
	fk.mu.Lock()
	fk.removeStatusClearPolls = 100000
	fk.mu.Unlock()
	_ = inst3.Release(ctx)
	// 等 remove PUT 已携带大 statusGoneAfter 值写入状态后再恢复默认，避免污染其它壳
	if !waitUntil(3*time.Second, func() bool {
		fk.mu.Lock()
		defer fk.mu.Unlock()
		for _, op := range fk.dynamicOps {
			for _, rm := range op.removed {
				if rm == c3 {
					return true
				}
			}
		}
		return false
	}) {
		t.Fatal("remove PUT for c3 never happened")
	}
	fk.mu.Lock()
	fk.removeStatusClearPolls = 1
	fk.mu.Unlock()
	if !waitUntil(5*time.Second, func() bool { return instStatus(inst3).SlotRecyclableMs > 0 }) {
		t.Fatalf("inst3 timeout recycle did not finish: %+v", instStatus(inst3))
	}

	// 第 4 个实例：注入 DeletePod 500 触发 cleanup_failed_count{delete_failed}，随后恢复并退役干净
	inst4, err := d.Acquire(ctx, poolAcquireSpec("td-metrics"))
	if err != nil {
		t.Fatal(err)
	}
	fk.mu.Lock()
	fk.failDeletePodErr = &k8sclient.StatusError{Code: 500, Reason: "InternalError", Message: "injected"}
	fk.mu.Unlock()
	if derr := d.Destroy(ctx, inst4.ID(), "inject delete failure"); derr == nil {
		t.Fatal("Destroy expected error while DeletePod fails")
	}
	fk.mu.Lock()
	fk.failDeletePodErr = nil
	fk.mu.Unlock()
	if derr := d.Destroy(ctx, inst4.ID(), "retry destroy after fault cleared"); derr != nil {
		t.Fatalf("Destroy retry after clearing DeletePod error should succeed: %v", derr)
	}

	// 等全部壳稳定（无 active/preparing/cleaning_slot，inst4 已完成 Terminated）
	if !waitUntil(5*time.Second, func() bool {
		return sumShellState(d, ShellActive) == 0 &&
			sumShellState(d, ShellCleaningSlot) == 0 &&
			sumShellState(d, ShellPreparing) == 0 &&
			sumShellState(d, ShellRetiring) == 0 &&
			instStatus(inst4).Phase == "Terminated"
	}) {
		t.Fatalf("pool did not settle: %+v", d.PoolSnapshot())
	}

	events, raw := readSandboxJSONL(t, stateDir)

	forbidden := map[string]bool{
		"sandbox_run_count":                        true,
		"sandbox_acquire_count":                    true,
		"sandbox_setup_ms":                         true,
		"sandbox_exec_overhead_ms":                 true,
		"sandbox_release_ack_ms":                   true,
		"sandbox_dynamic_volume_hostmount_ms":      true,
		"sandbox_atomic_swap_count":                true,
		"sandbox_removed_evicted_unarchived_count": true,
	}

	seenStates := map[string]bool{}
	putAdd, putRemove, readyCount, rttCount, slotCount := 0, 0, 0, 0, 0
	slotOutcomes := map[string]int{}
	cleanupReasons := map[string]bool{}
	latestPoolGauge := map[string]map[string]float64{}

	for _, ev := range events {
		if forbidden[ev.Name] {
			t.Fatalf("Driver must never emit outer-owned or zero-value metric %q", ev.Name)
		}
		switch ev.Name {
		case metrics.MSandboxPoolShells:
			assertLabelKeys(t, ev, "runtime", "pool", "state")
			if ev.Labels["runtime"] != DriverName {
				t.Fatalf("pool_shells runtime label = %q", ev.Labels["runtime"])
			}
			if len(ev.Labels["pool"]) != 8 {
				t.Fatalf("pool label should be 8 hex chars, got %q", ev.Labels["pool"])
			}
			seenStates[ev.Labels["state"]] = true
			if latestPoolGauge[ev.Labels["pool"]] == nil {
				latestPoolGauge[ev.Labels["pool"]] = map[string]float64{}
			}
			latestPoolGauge[ev.Labels["pool"]][ev.Labels["state"]] = ev.Value
		case metrics.MSandboxShellPutMs:
			assertLabelKeys(t, ev, "runtime", "driver", "op")
			if ev.Labels["driver"] != DriverName || ev.Value < 0 {
				t.Fatalf("bad shell_put_ms fields: %+v", ev)
			}
			switch ev.Labels["op"] {
			case "add":
				putAdd++
			case "remove":
				putRemove++
			default:
				t.Fatalf("invalid shell_put_ms op %q", ev.Labels["op"])
			}
		case metrics.MSandboxShellContainerReadyMs:
			assertLabelKeys(t, ev, "runtime", "driver")
			if ev.Labels["driver"] != DriverName {
				t.Fatalf("ready driver label = %q", ev.Labels["driver"])
			}
			readyCount++
		case metrics.MSandboxSupervisorRttMs:
			assertLabelKeys(t, ev, "runtime")
			if ev.Labels["runtime"] != DriverName || ev.Value <= 0 {
				t.Fatalf("bad supervisor_rtt_ms: %+v", ev)
			}
			rttCount++
		case metrics.MSandboxSlotRecyclableMs:
			assertLabelKeys(t, ev, "runtime", "driver", "outcome")
			if ev.Labels["driver"] != DriverName || ev.Value <= 0 {
				t.Fatalf("bad slot_recyclable_ms: %+v", ev)
			}
			slotOutcomes[ev.Labels["outcome"]]++
			slotCount++
		case metrics.MSandboxCleanupFailedCount:
			assertLabelKeys(t, ev, "runtime", "driver", "reason")
			switch ev.Labels["reason"] {
			case "delete_failed", "terminate_timeout", "volume_cleanup":
				cleanupReasons[ev.Labels["reason"]] = true
			default:
				t.Fatalf("unexpected cleanup_failed reason %q", ev.Labels["reason"])
			}
		}
	}

	// 必须出现的指标与标签完整性
	if len(seenStates) != 5 {
		t.Fatalf("pool_shells must emit all 5 states, saw %v", seenStates)
	}
	for st := range map[string]bool{ShellIdleClean: true, ShellPreparing: true, ShellActive: true, ShellCleaningSlot: true, ShellRetiring: true} {
		if !seenStates[st] {
			t.Fatalf("missing shell state %q in pool_shells gauges", st)
		}
	}
	// 4 次成功 Acquire（每次 1 次 Ping 成功 + 1 次 worker Running + 1 次 add PUT），clean+timeout 两轮各 1 次 remove PUT
	if rttCount != 4 {
		t.Fatalf("expected exactly 4 sandbox_supervisor_rtt_ms (1 per successful Acquire Ping), got %d", rttCount)
	}
	if readyCount != 4 {
		t.Fatalf("expected 4 shell_container_ready_ms, got %d", readyCount)
	}
	if putAdd != 4 || putRemove != 2 {
		t.Fatalf("expected put add=4 remove=2, got add=%d remove=%d", putAdd, putRemove)
	}
	if putAdd+putRemove != fk.updateWrapperCalls {
		t.Fatalf("put metric count %d != UpdatePodDynamic wrapper calls %d", putAdd+putRemove, fk.updateWrapperCalls)
	}
	if slotCount != 3 || slotOutcomes["ok"] != 1 || slotOutcomes["retired"] != 1 || slotOutcomes["timeout"] != 1 {
		t.Fatalf("slot_recyclable_ms outcomes mismatch: total=%d map=%v", slotCount, slotOutcomes)
	}
	if !cleanupReasons["delete_failed"] || !cleanupReasons["terminate_timeout"] {
		t.Fatalf("expected delete_failed and terminate_timeout cleanup reasons, got %v", cleanupReasons)
	}

	// 最终 pool gauge 与 PoolSnapshot 精确一致
	for _, row := range d.PoolSnapshot() {
		v, ok := latestPoolGauge[row.Bucket][row.State]
		if !ok {
			t.Fatalf("no final gauge emitted for pool=%s state=%s", row.Bucket, row.State)
		}
		if int(v) != row.Count {
			t.Fatalf("latest gauge pool=%s state=%s = %v, PoolSnapshot=%d", row.Bucket, row.State, v, row.Count)
		}
	}

	// token 零泄露：指标 JSONL、InstanceStatus.Detail、Pod labels/annotations
	var tokens []string
	fd.mu.Lock()
	tokens = append(tokens, fd.dialTokens...)
	fd.mu.Unlock()
	d.mu.Lock()
	for _, tk := range d.tokens {
		tokens = append(tokens, tk)
	}
	d.mu.Unlock()
	if len(tokens) < 4 {
		t.Fatalf("expected tokens recorded from dials, got %d", len(tokens))
	}
	if containsToken(raw, tokens) {
		t.Fatal("secret shell token leaked into metrics/sandbox.jsonl (raw log content suppressed)")
	}
	for _, i := range []sandbox.Instance{inst1, inst2, inst3, inst4} {
		ib, _ := json.Marshal(instStatus(i))
		if containsToken(string(ib), tokens) {
			t.Fatal("token leaked into InstanceStatus JSON")
		}
	}
	for _, p := range fk.createdPods {
		lb, _ := json.Marshal(map[string]any{"labels": p.Metadata.Labels, "ann": p.Metadata.Annotations})
		if containsToken(string(lb), tokens) {
			t.Fatal("token leaked into shell Pod labels/annotations")
		}
	}

	// 所有 label value 本身也不能携带 token
	for _, ev := range events {
		for k, v := range ev.Labels {
			if strings.Contains(k, "token") || containsToken(v, tokens) {
				t.Fatalf("token leaked into metric label %q", k)
			}
		}
	}
}

func TestProbeSuccessFailureAndRBACVerb(t *testing.T) {
	ctx := context.Background()

	t.Run("SuccessReadOnly", func(t *testing.T) {
		fk := newFakeKube()
		d := newTestDriver(t, fk, newFakeDialer(), nil)
		res := d.Probe(ctx)
		if !res.OK || res.Runtime != DriverName {
			t.Fatalf("expected probe OK, got %+v", res)
		}
		if !res.CanMemory || !res.CanCPU || res.CanPids {
			t.Fatalf("probe resource flags mismatch: %+v", res)
		}
		if fk.createPodCalls != 0 || fk.updateWrapperCalls != 0 || fk.deletePodCalls != 0 {
			t.Fatalf("Probe must be strictly read-only (no pod create/delete/dynamic update): create=%d update=%d del=%d", fk.createPodCalls, fk.updateWrapperCalls, fk.deletePodCalls)
		}
		fk.mu.Lock()
		calls := append([]string(nil), fk.ssarCalls...)
		fk.mu.Unlock()
		joined := strings.Join(calls, ",")
		if !strings.Contains(joined, "update/pods/dynamic") {
			t.Fatalf("RBAC SelfSubjectAccess must check verb=update resource=pods subresource=dynamic, got %v", calls)
		}
		for _, c := range calls {
			if strings.HasPrefix(c, "put/") {
				t.Fatalf("RBAC verb must be 'update' not HTTP 'put': %q", c)
			}
		}
	})

	cases := []struct {
		name  string
		setup func(fk *fakeKube, c *Config)
		want  string
	}{
		{
			name:  "MissingDynamicContainersFeature",
			setup: func(fk *fakeKube, c *Config) { fk.nodes[0].Status.DeclaredFeatures = nil },
			want:  "DynamicContainers",
		},
		{
			name:  "NoNodes",
			setup: func(fk *fakeKube, c *Config) { fk.nodes = nil },
			want:  "nodes",
		},
		{
			name:  "DenyUpdatePodsDynamic",
			setup: func(fk *fakeKube, c *Config) { fk.ssarDeny["update/pods/dynamic"] = true },
			want:  "update",
		},
		{
			name:  "DenyCreatePods",
			setup: func(fk *fakeKube, c *Config) { fk.ssarDeny["create/pods"] = true },
			want:  "RBAC",
		},
		{
			name:  "SSARError",
			setup: func(fk *fakeKube, c *Config) { fk.ssarErr = errors.New("apiserver unavailable") },
			want:  "unavailable",
		},
		{
			name:  "NoImage",
			setup: func(fk *fakeKube, c *Config) { c.Image = ""; c.Images = nil },
			want:  "image",
		},
		{
			name:  "BlankSupervisorImage",
			setup: func(fk *fakeKube, c *Config) { c.SupervisorImage = "   " },
			want:  "SupervisorImage",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fk := newFakeKube()
			d := newTestDriver(t, fk, newFakeDialer(), func(c *Config) { tc.setup(fk, c) })
			res := d.Probe(ctx)
			if res.OK {
				t.Fatalf("expected probe failure (%s), got OK: %+v", tc.name, res)
			}
			if !strings.Contains(res.Detail, tc.want) {
				t.Fatalf("probe detail %q does not mention %q", res.Detail, tc.want)
			}
			if fk.createPodCalls != 0 {
				t.Fatal("failed Probe must not create test pods")
			}
		})
	}
}

func TestDriverNilAPIAndCapabilitiesContract(t *testing.T) {
	if _, err := NewDriver(Config{}); err == nil {
		t.Fatal("NewDriver with nil API must return error")
	}
	fk := newFakeKube()
	d := newTestDriver(t, fk, newFakeDialer(), nil)
	caps := d.Capabilities(context.Background())
	if !caps.PooledShells || caps.CleanInstancePool || caps.ShellTrustScope != "per-trust-domain" {
		t.Fatalf("pooled shell caps mismatch: %+v", caps)
	}
	if caps.IsolationClass != sandbox.IsolationContainer || !caps.SessionReuse || caps.FileAPI || !caps.K8SDynamicContainers || caps.K8SDynamicVolumes {
		t.Fatalf("caps mismatch: %+v", caps)
	}
	if err := sandbox.CheckCapability(sandbox.AcquireSpec{TrustDomain: "td", PoolMode: sandbox.PoolRequireWarm}, caps, false); err != nil {
		t.Fatalf("CheckCapability should pass for valid warm pool request: %v", err)
	}
	if err := sandbox.CheckCapability(sandbox.AcquireSpec{}, caps, false); !errors.Is(err, sandbox.ErrCapabilityMissing) {
		t.Fatalf("CheckCapability must reject empty TrustDomain on pooled shells: %v", err)
	}

	// ReadFile/WriteFile 诚实返回 ErrCapabilityMissing
	inst, err := d.Acquire(context.Background(), poolAcquireSpec("td-cap"))
	if err != nil {
		t.Fatal(err)
	}
	if err := inst.ReadFile(context.Background(), "/etc/hosts", &strings.Builder{}); !errors.Is(err, sandbox.ErrCapabilityMissing) {
		t.Fatalf("ReadFile should return ErrCapabilityMissing, got %v", err)
	}
	if err := inst.WriteFile(context.Background(), "/tmp/x", strings.NewReader("x")); !errors.Is(err, sandbox.ErrCapabilityMissing) {
		t.Fatalf("WriteFile should return ErrCapabilityMissing, got %v", err)
	}
	// 自定义 resources 映射到 worker requests/limits
	instR, err := d.Acquire(context.Background(), sandbox.DriverAcquireSpec{
		AcquireSpec: sandbox.AcquireSpec{
			TrustDomain: "td-res",
			Resources:   sandbox.ResourceSpec{CPUMillis: 500, MemoryMB: 512},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	cnR := instStatus(instR).ContainerName
	fk.mu.Lock()
	rm := fk.lastAddedRaw[cnR]
	fk.mu.Unlock()
	reqs := rm["resources"].(map[string]any)["requests"].(map[string]any)
	if reqs["cpu"] != "500m" || reqs["memory"] != "512Mi" {
		t.Fatalf("custom resources not mapped to worker: %v", reqs)
	}
	if _, err := d.Inspect(context.Background(), "no-such-id"); !errors.Is(err, sandbox.ErrInstanceNotFound) {
		t.Fatal("Inspect unknown ID must return ErrInstanceNotFound")
	}
	if err := d.Destroy(context.Background(), "no-such-id", "x"); !errors.Is(err, sandbox.ErrInstanceNotFound) {
		t.Fatal("Destroy unknown ID must return ErrInstanceNotFound")
	}
	_ = inst.Release(context.Background())
	_ = instR.Release(context.Background())
}
