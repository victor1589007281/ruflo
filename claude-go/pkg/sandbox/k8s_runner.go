package sandbox

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

const (
	legacyK8SDriver     = "legacy-k8s"
	legacyK8SJobCont    = "runner"
	legacyK8SDefaultNS  = "claude-go-sandbox"
	legacyK8SProbeTTL   = 20 * time.Second
	legacyK8SPollPeriod = 250 * time.Millisecond
)

type k8sProbeCacheEntry struct {
	res ProbeResult
	at  time.Time
}

// K8SRunner 旧 batch/v1 Job 命令后端（Runner 接口：Name="k8s"）。
// 零值 &K8SRunner{} 可直接使用（内部互斥锁与缓存按需初始化）。
// 全程走纯 HTTP k8sclient，无任何子进程；client 按 kubeconfig+namespace 缓存。
type K8SRunner struct {
	mu      sync.Mutex
	clients map[string]*k8sclient.Client
	probes  map[string]k8sProbeCacheEntry
}

var _ Runner = (*K8SRunner)(nil)

// Name 返回 runner 标识, 恒为 "k8s"。
func (r *K8SRunner) Name() string { return "k8s" }

func (r *K8SRunner) clientFor(kcfg K8SConfig) (*k8sclient.Client, string, error) {
	ns := firstNonEmpty(kcfg.Namespace, legacyK8SDefaultNS)
	kcPath := strings.TrimSpace(kcfg.Kubeconfig)
	if kcPath == "" {
		kcPath = strings.TrimSpace(os.Getenv("KUBECONFIG"))
	}
	ctxName := strings.TrimSpace(kcfg.Context)
	key := kcPath + "\x00" + ctxName + "\x00" + ns
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = make(map[string]*k8sclient.Client)
	}
	if c := r.clients[key]; c != nil {
		return c, key, nil
	}
	c, err := k8sclient.New(k8sclient.Config{
		Kubeconfig: kcPath,
		Context:    ctxName,
		Namespace:  ns,
		Timeout:    15 * time.Second,
	})
	if err != nil {
		return nil, key, err
	}
	// 受保护集群护栏：即使上层漏传 Context 静默回退到 current-context，也绝不向受保护集群写入沙箱对象。
	switch c.ContextName() {
	case "kind-hakit", "kind-dbk8s-e2e", "kind-dbk8s-net-dev":
		return nil, key, fmt.Errorf("legacy k8s sandbox refuses protected kubeconfig context %q (must pass explicit non-protected context)", c.ContextName())
	}
	r.clients[key] = c
	return c, key, nil
}

// Probe 探测 k8s 后端：开关未显式开启立即 OK=false（Detail 含 "disabled"）；否则通过纯 HTTP
// 查询 ServerVersion 并对 create batch/jobs 做 SelfSubjectAccessReview。结果缓存 20s TTL
// （TTL 内不发起 API 请求，Latency 保留首次实测值）。不要求 WorkspacePVC：未配 PVC 时用 emptyDir。
func (r *K8SRunner) Probe(ctx context.Context) ProbeResult {
	start := time.Now()
	cfg := CurrentConfig()
	base := ProbeResult{Runtime: r.Name(), CanMemory: true, CanPids: false, CanCPU: true}
	if cfg.K8S.Enabled == nil || !*cfg.K8S.Enabled {
		base.OK = false
		base.Detail = "k8s runtime disabled"
		base.Latency = time.Since(start)
		return base
	}
	client, key, err := r.clientFor(cfg.K8S)
	if err != nil {
		base.OK = false
		base.Detail = "k8s client init failed: " + truncK8SMsg(err.Error(), 240)
		base.Latency = time.Since(start)
		return base
	}

	r.mu.Lock()
	if r.probes == nil {
		r.probes = make(map[string]k8sProbeCacheEntry)
	}
	if e, ok := r.probes[key]; ok && time.Since(e.at) < legacyK8SProbeTTL {
		r.mu.Unlock()
		return e.res
	}
	r.mu.Unlock()

	pctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	ns := client.Namespace()
	ver, _, verr := client.ServerVersion(pctx)
	allowed, reason, ssarErr := client.SelfSubjectAccess(pctx, "create", "batch", "jobs", "", ns)

	base.OK = verr == nil && ssarErr == nil && allowed
	parts := []string{"namespace=" + ns}
	if verr != nil {
		parts = append(parts, "version error="+truncK8SMsg(verr.Error(), 160))
	} else {
		parts = append(parts, "server="+ver)
	}
	switch {
	case ssarErr != nil:
		parts = append(parts, "SSAR(create batch/jobs) error="+truncK8SMsg(ssarErr.Error(), 160))
	case !allowed:
		parts = append(parts, "create batch/jobs denied("+truncK8SMsg(reason, 120)+")")
	default:
		parts = append(parts, "create batch/jobs=allowed")
	}
	if cfg.K8S.WorkspacePVC != "" {
		parts = append(parts, "workspace=pvc")
	} else {
		parts = append(parts, "workspace=emptyDir")
	}
	base.Detail = strings.Join(parts, "; ")
	base.Latency = time.Since(start)

	r.mu.Lock()
	r.probes[key] = k8sProbeCacheEntry{res: base, at: time.Now()}
	r.mu.Unlock()
	return base
}

// Run 在 k8s 上以一次性 batch/v1 Job 执行命令：纯 HTTP 建 Job → 轮询 GetJob + ListPods →
// 有界读容器日志 → 按 输出超限 > 超时 > OOM > 进程失败 归类 → defer 回收 Job 与 NetworkPolicy。
// 退出码取自容器 Terminated.ExitCode（绝不伪造 1，拿不到时填 -1）。
func (r *K8SRunner) Run(ctx context.Context, spec CommandSpec) (*CommandResult, error) {
	cfg := CurrentConfig()
	cwdEmpty := spec.Cwd == ""
	spec = spec.normalized()
	result := &CommandResult{
		ID: spec.ID, Runtime: r.Name(), Purpose: spec.Purpose, Cwd: spec.Cwd, Args: append([]string(nil), spec.Args...),
		DriverName: legacyK8SDriver, AcquirePath: AcquireLegacy, IsolationClass: string(IsolationContainer),
		TrustDomain: spec.TrustDomain, ExitCode: -1,
	}
	start := time.Now()
	if len(spec.Args) == 0 {
		result.FailureKind = FailureSetup
		result.Err = errors.New("empty command args")
		result.Duration = time.Since(start)
		return result, result.Err
	}
	probe := r.Probe(ctx)
	if !probe.OK {
		result.FailureKind = FailureRuntime
		result.RuntimeDetail = probe.Detail
		result.Err = fmt.Errorf("%s: %s", FailureRuntime, probe.Detail)
		result.Duration = time.Since(start)
		return result, result.Err
	}
	client, _, err := r.clientFor(cfg.K8S)
	if err != nil {
		result.FailureKind = FailureSetup
		result.Err = fmt.Errorf("k8s client init: %w", err)
		result.Duration = time.Since(start)
		return result, result.Err
	}
	ns := firstNonEmpty(cfg.K8S.Namespace, legacyK8SDefaultNS)
	jobName := k8sJobName(spec.ID)
	npName := "np-" + jobName
	npAttempted := false
	timeout := spec.Limits.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	runCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	var (
		jobCreatedAt time.Time
		jobCreateRTT time.Duration
		runningAt    time.Time
		hasRunning   bool
	)
	// 唯一清理与 setup 指标出口：15s 独立超时 ctx，不受 runCtx 超时/取消影响。
	defer func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		g := int64(5)
		var notes []string
		if derr := client.DeleteJob(cctx, ns, jobName, &g); derr != nil {
			RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
				"runtime": "k8s", "driver": legacyK8SDriver, "reason": "delete_failed",
			})
			notes = append(notes, "delete job failed: "+truncK8SMsg(derr.Error(), 160))
		}
		if npAttempted {
			if derr := client.DeleteNetworkPolicy(cctx, ns, npName); derr != nil {
				RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
					"runtime": "k8s", "driver": legacyK8SDriver, "reason": "delete_failed",
				})
				notes = append(notes, "delete networkpolicy failed: "+truncK8SMsg(derr.Error(), 160))
			}
		}
		if len(notes) > 0 {
			result.RuntimeDetail = joinK8SParts(result.RuntimeDetail, "cleanup_warning="+strings.Join(notes, "; "))
		}
		// setup_ms 由本 Runner 自报一次（acquire_path=legacy），外层 Service 见 SetupDuration=0 且
		// AcquirePath=legacy 不会重复上报 setup_ms；外层/Manager 统一记 sandbox_run_count。
		setupMs := jobCreateRTT.Milliseconds()
		basis := "create_rtt"
		if hasRunning && !jobCreatedAt.IsZero() {
			ms := runningAt.Sub(jobCreatedAt).Milliseconds()
			if ms >= 0 {
				setupMs = ms
				basis = "job_running"
			}
		}
		if setupMs < 0 {
			setupMs = 0
		}
		RecordSandboxMetric(metrics.MSandboxSetupMs, float64(setupMs), map[string]string{
			"runtime":      "k8s",
			"driver":       legacyK8SDriver,
			"acquire_path": AcquireLegacy,
			"basis":        basis,
		})
		result.SetupDuration = 0
		result.AcquirePath = AcquireLegacy
		result.Duration = time.Since(start)
	}()

	// 禁网 NP 必须先于 Job 建好；NP 创建失败（含 403）宁可报 FailureSetup 也绝不带网裸跑。
	if EffectiveNetworkDisabled(cfg.NetworkDisabled, spec.NetworkMode, spec.NetworkDisabled) {
		npAttempted = true
		np := buildLegacyDenyNetworkPolicy(ns, npName, jobName)
		if _, npErr := client.CreateNetworkPolicy(runCtx, ns, np); npErr != nil {
			result.FailureKind = FailureSetup
			result.RuntimeDetail = "create deny-all networkpolicy failed (refusing to run with network): " + truncK8SMsg(npErr.Error(), 300)
			result.Err = fmt.Errorf("%s: networkpolicy create failed: %w", FailureSetup, npErr)
			return result, result.Err
		}
	}

	job := buildLegacyK8SJob(jobName, ns, spec, cfg, cwdEmpty)
	jobCreatedAt = time.Now()
	cStart := time.Now()
	_, cjErr := client.CreateJob(runCtx, ns, job)
	jobCreateRTT = time.Since(cStart)
	if cjErr != nil {
		result.FailureKind = FailureSetup
		result.RuntimeDetail = "create job failed: " + truncK8SMsg(cjErr.Error(), 400)
		result.Err = fmt.Errorf("%s: create job: %w", FailureSetup, cjErr)
		return result, result.Err
	}

	po := &legacyK8SPollState{}
	pollCtxFn := func(pctx context.Context) {
		po.pollOnce(pctx, client, ns, jobName, &runningAt, &hasRunning)
	}

	ticker := time.NewTicker(legacyK8SPollPeriod)
	defer ticker.Stop()
	pollCtxFn(runCtx)
	for !po.terminal && runCtx.Err() == nil {
		select {
		case <-runCtx.Done():
		case <-ticker.C:
			pollCtxFn(runCtx)
		}
	}

	// 循环结束后补查窗口：给 kubelet/Job controller 一点把 Terminated.ExitCode 写进 Pod status 的时间。
	extraBase := context.Background()
	if runCtx.Err() == nil {
		extraBase = runCtx
	}
	extraCtx, extraCancel := context.WithTimeout(extraBase, 1500*time.Millisecond)
	for i := 0; i < 15 && !po.exitFound && extraCtx.Err() == nil; i++ {
		po.pollPods(extraCtx, client, ns, jobName, &runningAt, &hasRunning)
		if !po.exitFound {
			t := time.NewTimer(100 * time.Millisecond)
			select {
			case <-extraCtx.Done():
				t.Stop()
			case <-t.C:
			}
		}
	}
	extraCancel()

	return r.finishLegacyResult(runCtx, client, ns, jobName, timeout, result, po, spec)
}

type legacyK8SPollState struct {
	terminal   bool
	complete   bool
	failed     bool
	failReason string
	failMsg    string
	exitFound  bool
	exitCode   int32
	exitReason string
	waitReason string
	podNames   []string
	lastErr    string
}

func (po *legacyK8SPollState) pollOnce(ctx context.Context, client *k8sclient.Client, ns, jobName string, runningAt *time.Time, hasRunning *bool) {
	if ctx.Err() != nil {
		return
	}
	j, err := client.GetJob(ctx, ns, jobName)
	if err != nil {
		po.lastErr = truncK8SMsg(err.Error(), 160)
	} else if j != nil {
		if j.Status.StartTime != nil || j.Status.Active > 0 {
			if !*hasRunning {
				*hasRunning = true
				if j.Status.StartTime != nil {
					*runningAt = *j.Status.StartTime
				} else {
					*runningAt = time.Now()
				}
			}
		}
		for _, c := range j.Status.Conditions {
			if c.Status != "True" {
				continue
			}
			if c.Type == "Complete" {
				po.complete = true
			}
			if c.Type == "Failed" {
				po.failed = true
				if c.Reason != "" {
					po.failReason = c.Reason
				}
				if c.Message != "" {
					po.failMsg = truncK8SMsg(c.Message, 200)
				}
			}
		}
		po.terminal = po.complete || po.failed
	}
	po.pollPods(ctx, client, ns, jobName, runningAt, hasRunning)
}

func (po *legacyK8SPollState) pollPods(ctx context.Context, client *k8sclient.Client, ns, jobName string, runningAt *time.Time, hasRunning *bool) {
	if ctx.Err() != nil {
		return
	}
	pl, err := client.ListPods(ctx, ns, "job-name="+jobName, 20)
	if err != nil || pl == nil {
		return
	}
	po.podNames = po.podNames[:0]
	for i := range pl.Items {
		p := &pl.Items[i]
		if p.Metadata.Name != "" {
			po.podNames = append(po.podNames, p.Metadata.Name)
		}
		for _, cs := range p.Status.ContainerStatuses {
			if cs.State.Terminated != nil && (cs.Name == legacyK8SJobCont || len(p.Status.ContainerStatuses) == 1) {
				t := cs.State.Terminated
				po.exitFound = true
				po.exitCode = t.ExitCode
				po.exitReason = t.Reason
			}
			if cs.State.Running != nil && !*hasRunning {
				*hasRunning = true
				*runningAt = cs.State.Running.StartedAt
				if runningAt.IsZero() {
					*runningAt = time.Now()
				}
			}
			if cs.State.Waiting != nil && cs.State.Waiting.Reason != "" {
				po.waitReason = cs.State.Waiting.Reason
			}
		}
	}
}

func (r *K8SRunner) finishLegacyResult(runCtx context.Context, client *k8sclient.Client, ns, jobName string, timeout time.Duration, result *CommandResult, po *legacyK8SPollState, spec CommandSpec) (*CommandResult, error) {
	// 读合并日志（K8s 容器 log 是 stdout/stderr 合流，不伪造 StderrPreview）。
	var logNotes []string
	if len(po.podNames) > 0 {
		lbase := runCtx
		if lbase == nil || lbase.Err() != nil {
			lbase = context.Background()
		}
		lctx, lcancel := context.WithTimeout(lbase, 10*time.Second)
		raw, lerr := client.PodLog(lctx, ns, po.podNames[0], legacyK8SJobCont, nil)
		lcancel()
		if lerr != nil {
			logNotes = append(logNotes, "pod log error: "+truncK8SMsg(lerr.Error(), 160))
		} else {
			applyLegacyLogCaps(result, raw, spec.Limits)
		}
	} else {
		logNotes = append(logNotes, "no job pod observed")
	}
	logNotes = append([]string{"logs=merged-stdout-stderr"}, logNotes...)

	timedOut := runCtx.Err() != nil || po.failReason == "DeadlineExceeded"
	if result.OutputTruncated {
		result.FailureKind = FailureOutputLimit
		result.Err = fmt.Errorf("%s: output exceeded %d bytes", FailureOutputLimit, spec.Limits.OutputMaxBytes)
	} else if timedOut {
		result.FailureKind = FailureTimeout
		if !po.exitFound {
			result.ExitCode = -1
		}
		if runCtx.Err() != nil {
			result.Err = fmt.Errorf("%s after %s (%v)", FailureTimeout, timeout, runCtx.Err())
		} else {
			result.Err = fmt.Errorf("%s: activeDeadlineSeconds exceeded", FailureTimeout)
		}
	} else if po.exitFound && strings.Contains(strings.ToUpper(po.exitReason), "OOM") {
		result.FailureKind = FailureOOM
		result.ExitCode = int(po.exitCode)
		result.Err = errors.New(string(FailureOOM))
	} else if po.exitFound {
		result.ExitCode = int(po.exitCode)
		if result.ExitCode != 0 {
			result.FailureKind = FailureProcessFailed
			result.Err = fmt.Errorf("exit code %d", result.ExitCode)
		} else {
			result.FailureKind = FailureNone
			result.Err = nil
		}
	} else {
		// 拿不到容器退出码时绝不伪造 ExitCode=1，诚实填 -1。
		result.ExitCode = -1
		switch {
		case legacyFatalWaiting(po.waitReason):
			result.FailureKind = FailureSetup
			result.Err = fmt.Errorf("%s: container waiting reason %s", FailureSetup, po.waitReason)
		case po.failed:
			result.FailureKind = FailureProcessFailed
			result.Err = fmt.Errorf("job failed (%s) without container exit code: %s", po.failReason, po.failMsg)
		default:
			result.FailureKind = FailureProcessFailed
			result.Err = fmt.Errorf("container exit code unknown (last poll error: %s)", firstNonEmpty(po.lastErr, "none"))
		}
	}
	result.RuntimeDetail = joinK8SParts(strings.Join(logNotes, "; "), result.RuntimeDetail)
	if result.Failed() {
		return result, result.Err
	}
	return result, nil
}

func legacyFatalWaiting(reason string) bool {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError":
		return true
	default:
		return false
	}
}

func applyLegacyLogCaps(result *CommandResult, raw string, lim ResourceLimits) {
	result.OutputTruncated = lim.OutputMaxBytes > 0 && int64(len(raw)) > lim.OutputMaxBytes
	body := raw
	if lim.LogMaxBytes > 0 && int64(len(body)) > lim.LogMaxBytes {
		body = body[:lim.LogMaxBytes]
	}
	if lim.PreviewMaxBytes > 0 && len(body) > lim.PreviewMaxBytes {
		body = body[:lim.PreviewMaxBytes]
	}
	result.StdoutPreview = body
	result.CombinedPreview = body
	result.StderrPreview = "" // 合流日志：不臆造 stderr 内容
}

// k8sJobName 生成唯一合法的 Job 名：cg-job-<12 hex>，避免并发或重复 ID 撞名。
func k8sJobName(id string) string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("cg-job-%012x", time.Now().UnixNano()%0xffffffffffff)
	}
	return "cg-job-" + hex.EncodeToString(b[:])
}

func k8sBoolPtr(b bool) *bool    { return &b }
func k8sInt64Ptr(v int64) *int64 { return &v }
func k8sInt32Ptr(v int32) *int32 { return &v }

// buildK8SJobManifest 渲染 batch/v1 Job JSON（保留给测试与清单审阅）。
func buildK8SJobManifest(jobName string, spec CommandSpec) ([]byte, error) {
	cfg := CurrentConfig()
	ns := firstNonEmpty(cfg.K8S.Namespace, legacyK8SDefaultNS)
	job := buildLegacyK8SJob(jobName, ns, spec, cfg, spec.Cwd == "")
	return json.Marshal(job)
}

// buildLegacyK8SJob 构造 Job 对象。
// workingDir 规则（防止把控制面宿主机路径塞进容器）：
//   - cwdEmpty（调用方未显式传 Cwd）或 Cwd 为宿主机本地路径（os.Getwd() 子树、/home/、/Users/、/tmp/ 等前缀）
//     → 映射到容器内 mountPath（默认 /workspace）；
//   - 已位于 mountPath 内的路径（如 /workspace 或 /workspace/sub）→ 原样保留；
//   - 其它显式绝对容器路径（如 /app/work）→ 原样保留；相对路径 → 拼接在 mountPath 下。
func buildLegacyK8SJob(jobName, ns string, spec CommandSpec, cfg runtimeConfig, cwdEmpty bool) *k8sclient.Job {
	kcfg := cfg.K8S
	mountPath := firstNonEmpty(kcfg.WorkspaceMountPath, "/workspace")
	workingDir := mountPath
	cwd := spec.Cwd
	switch {
	case cwdEmpty || cwd == "":
		workingDir = mountPath
	case cwd == mountPath || strings.HasPrefix(cwd, mountPath+"/"):
		workingDir = cwd
	case k8sHostLocalPath(cwd):
		workingDir = mountPath
	case strings.HasPrefix(cwd, "/"):
		workingDir = cwd
	default:
		workingDir = strings.TrimRight(mountPath, "/") + "/" + cwd
	}

	image := firstNonEmpty(spec.Image, kcfg.Image, cfg.DefaultImage, "golang:1.24")
	ttl := kcfg.TTLSecondsAfterFinished
	if ttl <= 0 {
		ttl = 3600
	}
	timeout := spec.Limits.Timeout
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	deadlineSec := int64(timeout/time.Second) + 60
	memMB := spec.Limits.MemoryMaxMB
	if memMB <= 0 {
		memMB = 256
	}
	cpuMillis := 250
	if spec.Limits.CPUQuotaPercent > 0 {
		cpuMillis = spec.Limits.CPUQuotaPercent * 10
	}
	cpuQty := fmt.Sprintf("%dm", cpuMillis)
	memQty := fmt.Sprintf("%dMi", memMB)
	resources := k8sclient.ResourceRequirements{
		Requests: map[string]string{"cpu": cpuQty, "memory": memQty}, Limits: map[string]string{"cpu": cpuQty, "memory": memQty},
	}

	labels := map[string]string{"claude-go.sandbox": "true", "claude-go.sandbox-driver": legacyK8SDriver, "claude-go.sandbox-job": jobName}
	if spec.ID != "" {
		id := spec.ID
		if len(id) > 63 {
			id = id[:63]
		}
		labels["claude-go.sandbox.id"] = id
	}

	vol := k8sclient.Volume{Name: "workspace"}
	vm := k8sclient.VolumeMount{Name: "workspace", MountPath: mountPath}
	if kcfg.WorkspacePVC != "" {
		vol.PersistentVolumeClaim = &k8sclient.PVCVolumeSource{ClaimName: kcfg.WorkspacePVC}
		if kcfg.WorkspaceSubPath != "" {
			vm.SubPath = kcfg.WorkspaceSubPath
		}
	} else {
		vol.EmptyDir = &k8sclient.EmptyDirVolumeSource{}
	}

	podSpec := k8sclient.PodSpec{
		Containers: []k8sclient.Container{{
			Name: legacyK8SJobCont, Image: image, Command: append([]string(nil), spec.Args...), WorkingDir: workingDir,
			Env: legacyEnvVars(spec.Env), Resources: resources,
			SecurityContext: &k8sclient.SecurityContext{
				AllowPrivilegeEscalation: k8sBoolPtr(false), Capabilities: &k8sclient.CapabilitiesSecurity{Drop: []string{"ALL"}},
			},
			VolumeMounts: []k8sclient.VolumeMount{vm},
		}},
		RestartPolicy: "Never", SecurityContext: &k8sclient.PodSecurityContext{SeccompProfile: &k8sclient.SeccompProfile{Type: "RuntimeDefault"}},
		Volumes: []k8sclient.Volume{vol}, ActiveDeadlineSeconds: k8sInt64Ptr(deadlineSec), TerminationGracePeriodSeconds: k8sInt64Ptr(5),
		AutomountServiceAccountToken: k8sBoolPtr(false),
	}
	if kcfg.ServiceAccount != "" {
		podSpec.ServiceAccountName = kcfg.ServiceAccount
	}

	return &k8sclient.Job{
		APIVersion: "batch/v1", Kind: "Job",
		Metadata: k8sclient.ObjectMeta{Name: jobName, Namespace: ns, Labels: labels},
		Spec: k8sclient.JobSpec{
			TTLSecondsAfterFinished: k8sInt32Ptr(ttl), ActiveDeadlineSeconds: k8sInt64Ptr(deadlineSec), BackoffLimit: k8sInt32Ptr(0),
			Template: k8sclient.PodTemplateSpec{Metadata: k8sclient.ObjectMeta{Labels: labels}, Spec: podSpec},
		},
	}
}

func buildLegacyDenyNetworkPolicy(ns, npName, jobName string) *k8sclient.NetworkPolicy {
	// selector 精确锁定本次 Job 的 Pod（claude-go.sandbox-job=<jobName>），不误伤其它沙箱；
	// PolicyTypes 含 Ingress/Egress 且规则列表为空即全拒出入（K8s 多 NP 并集语义见 k8spod 包注释）。
	return &k8sclient.NetworkPolicy{
		APIVersion: "networking.k8s.io/v1", Kind: "NetworkPolicy",
		Metadata: k8sclient.ObjectMeta{
			Name: npName, Namespace: ns,
			Labels: map[string]string{"claude-go.sandbox": "true", "claude-go.sandbox-driver": legacyK8SDriver, "claude-go.sandbox-job": jobName},
		},
		Spec: k8sclient.NetworkPolicySpec{
			PodSelector: k8sclient.LabelSelector{MatchLabels: map[string]string{"claude-go.sandbox-job": jobName}},
			PolicyTypes: []string{"Ingress", "Egress"},
		},
	}
}

func k8sHostLocalPath(p string) bool {
	if hostWd, err := os.Getwd(); err == nil && hostWd != "" {
		if p == hostWd || strings.HasPrefix(p, hostWd+"/") {
			return true
		}
	}
	for _, pre := range []string{"/home/", "/Users/", "/root/", "/tmp/", "/var/folders/", "/private/var/"} {
		if strings.HasPrefix(p, pre) {
			return true
		}
	}
	return false
}

func legacyEnvVars(env map[string]string) []k8sclient.EnvVar {
	if len(env) == 0 {
		return nil
	}
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]k8sclient.EnvVar, 0, len(keys))
	for _, k := range keys {
		out = append(out, k8sclient.EnvVar{Name: k, Value: env[k]})
	}
	return out
}

func truncK8SMsg(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func joinK8SParts(parts ...string) string {
	var kept []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			kept = append(kept, p)
		}
	}
	return strings.Join(kept, "; ")
}
