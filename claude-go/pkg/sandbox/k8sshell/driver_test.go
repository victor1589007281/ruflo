package k8sshell

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

func TestColdShellProvisionAndContract(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.ServiceAccount = "sbx-sa"
	})
	ctx := context.Background()

	inst, err := d.Acquire(ctx, poolAcquireSpec(sandbox.TrustDomainInternal))
	if err != nil {
		t.Fatalf("cold Acquire failed: %v", err)
	}
	st := instStatus(inst)
	cname := st.ContainerName
	if st.AcquirePath != sandbox.AcquireShellProvision || st.Phase != "Active" {
		t.Fatalf("unexpected status: %+v", st)
	}
	if st.IsolationClass != sandbox.IsolationContainer || st.Driver != DriverName {
		t.Fatalf("unexpected isolation/driver: %+v", st)
	}
	if !strings.HasPrefix(cname, workerPrefix) || len(cname) != 12 {
		t.Fatalf("worker container name %q not w-<10hex>", cname)
	}
	if fk.createPodCalls != 1 {
		t.Fatalf("expected 1 CreatePod, got %d", fk.createPodCalls)
	}

	// 静态壳 Pod 契约
	p := fk.createdPods[0]
	if p.Spec.AutomountServiceAccountToken == nil || *p.Spec.AutomountServiceAccountToken {
		t.Fatal("shell pod must set automountServiceAccountToken=false")
	}
	if p.Spec.ServiceAccountName != "sbx-sa" {
		t.Fatalf("ServiceAccountName = %q", p.Spec.ServiceAccountName)
	}
	if len(p.Spec.Containers) != 1 || p.Spec.Containers[0].Name != keeperName {
		t.Fatalf("initial shell pod containers must be only sbx-keeper: %+v", p.Spec.Containers)
	}
	keeper := p.Spec.Containers[0]
	kJoined := strings.Join(keeper.Command, " ")
	if !strings.Contains(kJoined, "127.0.0.1:17644") || !strings.Contains(kJoined, "/sbxbin/sandbox-supervisor") {
		t.Fatalf("keeper command unexpected: %v", keeper.Command)
	}
	if len(p.Spec.InitContainers) != 1 || p.Spec.InitContainers[0].Name != initName {
		t.Fatalf("expected sbx-init initContainer, got %+v", p.Spec.InitContainers)
	}
	initJoined := strings.Join(p.Spec.InitContainers[0].Command, " ")
	if !strings.Contains(initJoined, "/opt/sbx/sandbox-supervisor") || !strings.Contains(initJoined, "chmod") {
		t.Fatalf("init command must copy supervisor binary and chmod: %s", initJoined)
	}
	if computeFakeQoS(&p) != "Guaranteed" {
		t.Fatal("shell pod with init+keeper must be Guaranteed QoS")
	}

	// token 只在 worker env 中，不在 Pod label/annotation、命令行或容器名中
	shName := inst.(*Instance).shell.name
	d.mu.Lock()
	tok := d.tokens[shName]
	d.mu.Unlock()
	if len(tok) != 32 {
		t.Fatalf("token length should be 32 hex, got %d", len(tok))
	}
	for k, v := range p.Metadata.Labels {
		if strings.Contains(v, tok) || strings.Contains(k, tok) {
			t.Fatal("token leaked into pod label")
		}
	}
	for k, v := range p.Metadata.Annotations {
		if strings.Contains(v, tok) || strings.Contains(k, tok) {
			t.Fatal("token leaked into pod annotation")
		}
	}

	fk.mu.Lock()
	workerRaw := fk.lastAddedRaw[cname]
	fk.mu.Unlock()
	if workerRaw == nil {
		t.Fatal("worker container raw map not recorded")
	}
	if _, ok := workerRaw["ports"]; ok {
		t.Fatal("dynamic worker must not declare ports")
	}
	if _, ok := workerRaw["cgroupOptions"]; ok {
		t.Fatal("dynamic worker must not declare cgroupOptions")
	}
	cmdAny := workerRaw["command"].([]any)
	var cmdParts []string
	for _, c := range cmdAny {
		cmdParts = append(cmdParts, c.(string))
	}
	cmdStr := strings.Join(cmdParts, " ")
	if strings.Contains(cmdStr, tok) {
		t.Fatal("token leaked in worker argv")
	}
	if !strings.Contains(cmdStr, "/opt/sbx/sandbox-supervisor") || !strings.Contains(cmdStr, "--listen 0.0.0.0:17643") {
		t.Fatalf("worker command unexpected: %s", cmdStr)
	}
	envAny := workerRaw["env"].([]any)
	foundTokEnv := false
	for _, e := range envAny {
		em := e.(map[string]any)
		if em["name"] == "SBX_TOKEN" && em["value"] == tok {
			foundTokEnv = true
		}
	}
	if !foundTokEnv {
		t.Fatal("worker env missing SBX_TOKEN matching shell token")
	}
	sc := workerRaw["securityContext"].(map[string]any)
	if sc["allowPrivilegeEscalation"] != false {
		t.Fatalf("allowPrivilegeEscalation must be false: %v", sc)
	}
	if _, ok := sc["privileged"]; ok {
		t.Fatal("privileged key must be absent")
	}
	scDrop := sc["capabilities"].(map[string]any)["drop"].([]any)
	if len(scDrop) != 1 || scDrop[0] != "ALL" {
		t.Fatalf("capabilities.drop must be [ALL]: %v", scDrop)
	}
	if sc["seccompProfile"].(map[string]any)["type"] != "RuntimeDefault" {
		t.Fatal("seccompProfile must be RuntimeDefault")
	}
	resMap := workerRaw["resources"].(map[string]any)
	reqs := resMap["requests"].(map[string]any)
	lims := resMap["limits"].(map[string]any)
	if len(reqs) != 2 || reqs["cpu"] == nil || reqs["memory"] == nil || reqs["cpu"] != lims["cpu"] || reqs["memory"] != lims["memory"] {
		t.Fatalf("worker resources must be cpu/memory only and requests==limits: %v", resMap)
	}
	var foundSbxBinRO bool
	for _, vm := range workerRaw["volumeMounts"].([]any) {
		m := vm.(map[string]any)
		if m["name"] == volSbxBin && m["mountPath"] == "/opt/sbx" && m["readOnly"] == true {
			foundSbxBinRO = true
		}
	}
	if !foundSbxBinRO {
		t.Fatal("worker must mount sbxbin readOnly at /opt/sbx")
	}

	// Ping 一次记一次 RTT，worker 内执行成功
	fd.mu.Lock()
	var client0 *fakeAgentClient
	if len(fd.clients) > 0 {
		client0 = fd.clients[0]
	}
	fd.mu.Unlock()
	if client0 == nil || client0.pingCalls.Load() != 1 {
		t.Fatalf("expected exactly 1 Ping during Acquire, got %+v", client0)
	}
	res := mustExecOK(t, ctx, inst, "echo", "hi")
	if !strings.Contains(res.StdoutPreview, "ok-output") || res.Runtime != DriverName || res.DriverName != DriverName {
		t.Fatalf("unexpected exec result fields: %+v", res)
	}
	if res.AcquirePath != sandbox.AcquireShellProvision || res.IsolationClass != "container" || res.SetupDuration != 0 {
		t.Fatalf("unexpected result acquire/isolation/setup fields: %+v", res)
	}
	if client0.pingCalls.Load() != 1 {
		t.Fatalf("Exec must not issue extra Ping: %d", client0.pingCalls.Load())
	}

	// Inspect 可用，Close 不删集群 Pod
	ist, err := d.Inspect(ctx, inst.ID())
	if err != nil || ist.Phase != "Active" || ist.ContainerName != cname {
		t.Fatalf("Inspect mismatch: %+v err=%v", ist, err)
	}
	beforeClosePods := fk.liveShellPods()
	if err := d.Close(ctx); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if fk.liveShellPods() != beforeClosePods {
		t.Fatal("Close must not delete shell Pods from cluster")
	}
	if _, err := d.Acquire(ctx, poolAcquireSpec("t")); err == nil {
		t.Fatal("Acquire after Close must fail")
	}
}

func TestWarmPoolHitAndPoolModes(t *testing.T) {
	ctx := context.Background()

	t.Run("MinIdlePrewarmThenRequireWarmHit", func(t *testing.T) {
		fk := newFakeKube()
		fd := newFakeDialer()
		d := newTestDriver(t, fk, fd, func(c *Config) {
			c.Pool.MinIdleShells = 2
			c.Pool.MaxShells = 6
			c.Pool.ReplenishConcurrency = 2
		})
		if err := d.ReconcileOnce(ctx); err != nil {
			t.Fatalf("ReconcileOnce: %v", err)
		}
		if got := sumShellState(d, ShellIdleClean); got != 2 {
			t.Fatalf("expected 2 idle_clean after ReconcileOnce, got %d (snapshot=%+v)", got, d.PoolSnapshot())
		}
		if got := sumShellState(d, ShellPreparing); got != 0 {
			t.Fatalf("preparing shells still in flight after synchronous ReconcileOnce: %d", got)
		}
		if fk.createPodCalls != 2 {
			t.Fatalf("expected 2 warm shell pods created, got %d", fk.createPodCalls)
		}
		fk.mu.Lock()
		for _, st := range fk.pods {
			if len(st.pod.Spec.Containers) != 1 || st.pod.Spec.Containers[0].Name != keeperName {
				t.Fatalf("warm idle shell must only have keeper container: %+v", st.pod.Spec.Containers)
			}
		}
		fk.mu.Unlock()

		acqStart := time.Now()
		reqWarm := testDriverAcquire(sandbox.TrustDomainInternal, "", sandbox.PoolRequireWarm)
		inst1, err := d.Acquire(ctx, reqWarm)
		if err != nil {
			t.Fatalf("RequireWarm hit 1 failed: %v", err)
		}
		if instStatus(inst1).AcquirePath != sandbox.AcquirePoolHit {
			t.Fatalf("expected pool-hit, got %s", instStatus(inst1).AcquirePath)
		}
		// 壳 Pod 在本次 Acquire 之前就已存在（命中预创建壳，而不是现场建壳后标 pool-hit）
		sh1 := inst1.(*Instance).shell
		if !sh1.createdAt.Before(acqStart) {
			t.Fatal("pool-hit must bind pre-existing shell pod (created before Acquire)")
		}
		inst2, err := d.Acquire(ctx, reqWarm)
		if err != nil || instStatus(inst2).AcquirePath != sandbox.AcquirePoolHit {
			t.Fatalf("RequireWarm hit 2 failed: %v", err)
		}
		if inst2.(*Instance).shell.name == sh1.name {
			t.Fatal("two concurrent warm leases must not share the same shell")
		}
		_ = inst1.Release(ctx)
		_ = inst2.Release(ctx)
	})

	t.Run("ZeroMinIdleDeterministicPoolReuseAndOnDemand", func(t *testing.T) {
		fk := newFakeKube()
		fd := newFakeDialer()
		// MinIdleShells=0：后台不补水位，池状态完全由测试驱动，便于精确断言 createPodCalls。
		d := newTestDriver(t, fk, fd, func(c *Config) {
			c.Pool.MinIdleShells = 0
			c.Pool.MaxShells = 6
		})

		// 1) 空池 RequireWarm -> ErrPoolExhausted，绝不建 Pod
		_, err := d.Acquire(ctx, testDriverAcquire(sandbox.TrustDomainInternal, "", sandbox.PoolRequireWarm))
		if !isPoolExhausted(err) {
			t.Fatalf("empty pool RequireWarm expected ErrPoolExhausted, got %v", err)
		}
		if fk.createPodCalls != 0 {
			t.Fatal("RequireWarm miss must not create shell pods")
		}

		// 2) 冷建 PoolAuto -> shell-provision，释放回收成 1 个 idle_clean
		coldInst, err := d.Acquire(ctx, testDriverAcquire(sandbox.TrustDomainInternal, "", sandbox.PoolAuto))
		if err != nil {
			t.Fatal(err)
		}
		if instStatus(coldInst).AcquirePath != sandbox.AcquireShellProvision {
			t.Fatalf("cold PoolAuto expected shell-provision, got %s", instStatus(coldInst).AcquirePath)
		}
		warmShellName := coldInst.(*Instance).shell.name
		if err := coldInst.Release(ctx); err != nil {
			t.Fatal(err)
		}
		if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellIdleClean) == 1 }) {
			t.Fatalf("cold shell did not recycle to idle_clean: %+v", d.PoolSnapshot())
		}

		// 3) RequireWarm 命中刚回收的 idle_clean 壳：不 CreatePod，直接动态加 worker
		warmInst, err := d.Acquire(ctx, testDriverAcquire(sandbox.TrustDomainInternal, "", sandbox.PoolRequireWarm))
		if err != nil {
			t.Fatalf("RequireWarm hit on recycled shell: %v", err)
		}
		if instStatus(warmInst).AcquirePath != sandbox.AcquirePoolHit || warmInst.(*Instance).shell.name != warmShellName {
			t.Fatalf("RequireWarm should reuse shell %s via pool-hit: %+v", warmShellName, instStatus(warmInst))
		}
		if fk.createPodCalls != 1 {
			t.Fatalf("pool-hit must not CreatePod, got createPodCalls=%d", fk.createPodCalls)
		}
		mustExecOK(t, ctx, warmInst, "echo", "warm")
		_ = warmInst.Release(ctx)
		if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellIdleClean) == 1 }) {
			t.Fatal("warm shell did not return to idle_clean")
		}

		// 4) PoolOnDemandOnly：池里有 idle 壳也跳过池新建壳，Release 后整壳退役删除
		idleShellPodBefore := fk.liveShellPods()
		instOD, err := d.Acquire(ctx, testDriverAcquire(sandbox.TrustDomainInternal, "", sandbox.PoolOnDemandOnly))
		if err != nil {
			t.Fatal(err)
		}
		if instStatus(instOD).AcquirePath != sandbox.AcquireShellProvision {
			t.Fatalf("OnDemandOnly must report shell-provision, got %s", instStatus(instOD).AcquirePath)
		}
		odShellName := instOD.(*Instance).shell.name
		if odShellName == warmShellName || sumShellState(d, ShellIdleClean) != 1 {
			t.Fatal("OnDemandOnly must not claim existing idle_clean shell")
		}
		_ = instOD.Release(ctx)
		if !waitUntil(4*time.Second, func() bool {
			_, gerr := fk.GetPod(ctx, fk.ns, odShellName)
			return gerr != nil && isStatusCode(gerr, 404)
		}) {
			t.Fatal("OnDemandOnly shell must be retired and deleted after Release")
		}
		if fk.liveShellPods() != idleShellPodBefore {
			t.Fatalf("untouched warm idle shell should remain in cluster, live pods=%d want %d", fk.liveShellPods(), idleShellPodBefore)
		}
		if _, gerr := fk.GetPod(ctx, fk.ns, warmShellName); gerr != nil {
			t.Fatalf("original warm shell %s should still exist: %v", warmShellName, gerr)
		}
	})
}

func TestTrustDomainImageNetworkIsolation(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	d := newTestDriver(t, fk, fd, func(c *Config) {
		c.Image = "img-a:1"
		c.Images = []string{"img-a:1", "img-b:1"}
	})
	ctx := context.Background()

	instA, err := d.Acquire(ctx, testDriverAcquire("team-a", "img-a:1", sandbox.PoolAuto))
	if err != nil {
		t.Fatal(err)
	}
	shellA := instA.(*Instance).shell.name
	if err := instA.Release(ctx); err != nil {
		t.Fatal(err)
	}
	if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellIdleClean) == 1 }) {
		t.Fatalf("team-a shell did not return idle_clean: %+v", d.PoolSnapshot())
	}
	podsAfterARecycle := fk.createPodCalls

	// team-b 不能领 team-a 的 idle_clean 壳
	instB, err := d.Acquire(ctx, testDriverAcquire("team-b", "img-a:1", sandbox.PoolAuto))
	if err != nil {
		t.Fatal(err)
	}
	if instB.(*Instance).shell.name == shellA || instB.Lease().TrustDomain != "team-b" {
		t.Fatalf("cross trust-domain shell reuse detected: %+v", instStatus(instB))
	}
	if instB.(*Instance).trustDomain != "team-b" || instB.(*Instance).shell.trustDomain != "team-b" {
		t.Fatal("shell trustDomain mismatch")
	}
	if fk.createPodCalls != podsAfterARecycle+1 {
		t.Fatalf("team-b should cold-provision a new shell, createPodCalls=%d", fk.createPodCalls)
	}
	_ = instB.Release(ctx)
	if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellActive) == 0 }) {
		t.Fatal("instB slot not recycled")
	}

	// 同信任域不同镜像也不能领 img-a 的壳
	instImgB, err := d.Acquire(ctx, testDriverAcquire("team-a", "img-b:1", sandbox.PoolAuto))
	if err != nil {
		t.Fatal(err)
	}
	if instImgB.(*Instance).shell.name == shellA {
		t.Fatal("different image must not reuse shell")
	}
	_ = instImgB.Release(ctx)
	if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellActive) == 0 }) {
		t.Fatal("instImgB slot not recycled")
	}

	// 禁网请求不能领放网壳，并必须创建精确 selector 的 NetworkPolicy（含非空 Ingress 与 Egress policyType）
	netNone := testDriverAcquire("team-a", "img-a:1", sandbox.PoolAuto)
	netNone.NetworkMode = sandbox.NetworkDisabled
	instNetNone, err := d.Acquire(ctx, netNone)
	if err != nil {
		t.Fatal(err)
	}
	instNN := instNetNone.(*Instance)
	if !instNN.shell.networkDisabled {
		t.Fatal("network=none shell must be marked networkDisabled")
	}
	fk.mu.Lock()
	if len(fk.nps) == 0 {
		fk.mu.Unlock()
		t.Fatal("expected NetworkPolicy created for network=none shell")
	}
	var checkedNP bool
	for _, np := range fk.nps {
		if len(np.Spec.PodSelector.MatchLabels) == 0 {
			t.Fatal("NP selector must never be empty {} (would match all namespace pods)")
		}
		if np.Spec.PodSelector.MatchLabels[labelShellID] == "" {
			t.Fatalf("NP selector should match unique shell id label: %+v", np.Spec.PodSelector)
		}
		hasEgressType, hasIngressType := false, false
		for _, pt := range np.Spec.PolicyTypes {
			if pt == "Egress" {
				hasEgressType = true
			}
			if pt == "Ingress" {
				hasIngressType = true
			}
		}
		if !hasEgressType || !hasIngressType {
			t.Fatalf("NP PolicyTypes must include Egress and Ingress: %v", np.Spec.PolicyTypes)
		}
		if len(np.Spec.Ingress) == 0 || len(np.Spec.Ingress[0].Ports) == 0 {
			t.Fatal("NP must explicitly allow supervisor port ingress (overlaid with namespace baseline NP)")
		}
		portVal := *np.Spec.Ingress[0].Ports[0].Port
		if portVal != int32(d.cfg.Port) {
			t.Fatalf("NP ingress port = %d, want %d", portVal, d.cfg.Port)
		}
		checkedNP = true
	}
	fk.mu.Unlock()
	if !checkedNP {
		t.Fatal("no NP checked")
	}
	_ = instNetNone.Release(ctx)
	if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellRetiring) == 0 }) {
		// networkDisabled 壳清理后可回 idle_clean 属正常；这里只等 cleaning 完成
	}
	if !waitUntil(4*time.Second, func() bool { return sumShellState(d, ShellCleaningSlot) == 0 && sumShellState(d, ShellActive) == 0 }) {
		t.Fatal("netNone slot did not finish recycling")
	}

	// 镜像白名单拒绝
	before := fk.createPodCalls
	_, err = d.Acquire(ctx, testDriverAcquire("team-a", "evil:latest", sandbox.PoolAuto))
	if err == nil || !strings.Contains(err.Error(), "admission denied") {
		t.Fatalf("expected admission denied for non-whitelisted image, got %v", err)
	}
	if fk.createPodCalls != before {
		t.Fatal("rejected image must not create shell pod")
	}
}

func TestSingleLayer409AndDialRetry(t *testing.T) {
	fk := newFakeKube()
	fd := newFakeDialer()
	fd.failFirstN = 3
	fk.mu.Lock()
	fk.inject409OnNextDynamicPut = 1
	fk.mu.Unlock()
	d := newTestDriver(t, fk, fd, nil)
	ctx := context.Background()

	wrapperBefore := fk.updateWrapperCalls
	putsBefore := fk.innerPutAttempts
	inst, err := d.Acquire(ctx, poolAcquireSpec("td-retry"))
	if err != nil {
		t.Fatalf("Acquire with transient 409 and dial refusals should succeed: %v", err)
	}
	wrapperAfter := fk.updateWrapperCalls
	putsAfter := fk.innerPutAttempts
	if wrapperAfter-wrapperBefore != 1 {
		t.Fatalf("Driver must call UpdatePodDynamic exactly once (single-layer 409 retry in k8sclient), wrapper delta=%d", wrapperAfter-wrapperBefore)
	}
	if putsAfter-putsBefore != 2 {
		t.Fatalf("fake internal PUT attempts should be 2 (initial 409 + 1 retry), got %d", putsAfter-putsBefore)
	}
	fd.mu.Lock()
	attempts := fd.attempts
	fd.mu.Unlock()
	if attempts < 4 {
		t.Fatalf("expected at least 4 dial attempts (3 refused + 1 ok), got %d", attempts)
	}
	mustExecOK(t, ctx, inst, "true")
	_ = inst.Release(ctx)
}
