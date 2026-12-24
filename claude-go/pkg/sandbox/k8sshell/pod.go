package k8sshell

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
	"github.com/anthropic/claude-go/pkg/sandbox/k8spolicy"
)

func boolPtr(b bool) *bool    { return &b }
func int32Ptr(n int32) *int32 { return &n }
func strPtr(s string) *string { return &s }
func protoTCPPtr() *string    { s := "TCP"; return &s }

func guaranteedResources(cpu, mem string) map[string]any {
	// K8s Guaranteed QoS 要求每个容器（含 initContainers，见 pkg/apis/core/helper/qos ComputePodQOS）
	// 的 cpu 与 memory 均 requests == limits 且非零。动态容器只允许 cpu/memory 两种资源键。
	return map[string]any{
		"requests": map[string]any{"cpu": cpu, "memory": mem},
		"limits":   map[string]any{"cpu": cpu, "memory": mem},
	}
}

func workerResources(res sandbox.ResourceSpec) (cpu, mem string) {
	cpu = "250m"
	if res.CPUMillis > 0 {
		cpu = fmt.Sprintf("%dm", res.CPUMillis)
	}
	mem = "256Mi"
	if res.MemoryMB > 0 {
		mem = fmt.Sprintf("%dMi", res.MemoryMB)
	}
	return cpu, mem
}

func (d *Driver) keeperPort() int {
	p := d.cfg.Port + 1
	if p > 65535 {
		p = d.cfg.Port - 1
	}
	if p <= 0 {
		p = 17644
	}
	return p
}

func (d *Driver) resolveImage(requested string) (string, error) {
	img := strings.TrimSpace(requested)
	if img == "" {
		img = d.cfg.Image
	}
	if img == "" {
		return "", errors.New("k8sshell: no container image specified (cfg.Image / cfg.Images empty)")
	}
	if len(d.cfg.Images) > 0 {
		allowed := false
		for _, a := range d.cfg.Images {
			if a == img {
				allowed = true
				break
			}
		}
		if !allowed {
			return "", fmt.Errorf("k8sshell admission denied: image %q not in cfg.Images whitelist", img)
		}
	}
	return img, nil
}

func (d *Driver) workerMounts() (mounts []any, wsMount string, hasWS bool) {
	mounts = append(mounts, map[string]any{
		"name": volSbxBin, "mountPath": workerSbxBinPath, "readOnly": true,
	})
	wsMount = d.cfg.WorkspaceMountPath
	if d.cfg.WorkspaceMode != sandbox.WorkspaceNone {
		hasWS = true
		mounts = append(mounts, map[string]any{
			"name": volWorkspace, "mountPath": wsMount,
		})
	} else {
		wsMount = ""
	}
	return mounts, wsMount, hasWS
}

// buildWorkerContainer 构造 JSON-compatible 动态 worker 容器 map。
// 严格遵守 pods/dynamic 新增校验：无 privileged、无 cgroupOptions、无 ports（含 hostPort）、
// resources 仅 cpu/memory 且 requests==limits（Guaranteed QoS 不因动态增减改变）。
func (d *Driver) buildWorkerContainer(cname, image, token string, res sandbox.ResourceSpec) map[string]any {
	cpu, mem := workerResources(res)
	mounts, wsMount, _ := d.workerMounts()
	wd := wsMount
	if wd == "" {
		wd = "/tmp"
	}
	cmd := []any{
		supervisorBin,
		"--mode=supervisor",
		"--listen",
		fmt.Sprintf("0.0.0.0:%d", d.cfg.Port),
		"--ready-file",
		"/tmp/sbx-ready",
	}
	// token 只通过 env SBX_TOKEN 传，不进命令行 argv（防 ps 泄露）；不写 ports 字段（监听端口无需声明 containerPort 也可达）。
	env := []any{
		map[string]any{"name": "SBX_TOKEN", "value": token},
	}
	return map[string]any{
		"name":       cname,
		"image":      image,
		"command":    cmd,
		"workingDir": wd,
		"env":        env,
		"resources":  guaranteedResources(cpu, mem),
		"securityContext": map[string]any{
			"allowPrivilegeEscalation": false,
			"capabilities":             map[string]any{"drop": []any{"ALL"}},
			"seccompProfile":           map[string]any{"type": "RuntimeDefault"},
		},
		"volumeMounts": mounts,
	}
}

func (d *Driver) buildShellPod(sh *shell, acq sandbox.AcquireSpec, bucketShort string) *k8sclient.Pod {
	falseVal := false
	grace := int64(5)
	labels := map[string]string{
		labelSandbox: "true",
		labelDriver:  DriverName,
		labelPool:    bucketShort,
		labelShellID: sh.shellIDLabel,
	}
	ann := map[string]string{
		"claude-go.sandbox-image":       sh.image,
		"claude-go.sandbox-networkMode": networkPolicyLabel(sh.networkDisabled),
	}
	vols := []k8sclient.Volume{
		{Name: volSbxBin, EmptyDir: &k8sclient.EmptyDirVolumeSource{}},
	}
	if d.cfg.WorkspaceMode != sandbox.WorkspaceNone {
		wv := k8sclient.Volume{Name: volWorkspace}
		if d.cfg.WorkspaceMode == sandbox.WorkspacePVC && d.cfg.PVCName != "" {
			wv.PersistentVolumeClaim = &k8sclient.PVCVolumeSource{ClaimName: d.cfg.PVCName}
		} else {
			wv.EmptyDir = &k8sclient.EmptyDirVolumeSource{}
		}
		vols = append(vols, wv)
	}

	supSec := &k8sclient.SecurityContext{
		AllowPrivilegeEscalation: &falseVal,
		Capabilities:             &k8sclient.CapabilitiesSecurity{Drop: []string{"ALL"}},
		SeccompProfile:           &k8sclient.SeccompProfile{Type: "RuntimeDefault"},
	}
	initC := k8sclient.Container{
		Name:  initName,
		Image: d.cfg.SupervisorImage,
		Command: []string{
			"/bin/sh", "-c",
			"(cp /opt/sbx/sandbox-supervisor /sbxbin/sandbox-supervisor || cp /sandbox-supervisor /sbxbin/sandbox-supervisor) && chmod +x /sbxbin/sandbox-supervisor",
		},
		Resources: k8sclient.ResourceRequirements{
			Requests: map[string]string{"cpu": "50m", "memory": "32Mi"},
			Limits:   map[string]string{"cpu": "50m", "memory": "32Mi"},
		},
		VolumeMounts: []k8sclient.VolumeMount{
			{Name: volSbxBin, MountPath: sbxBinMount},
		},
		SecurityContext: supSec,
	}
	// keeper 常驻占位保持壳 Pod 与 netns 存在；只监听 127.0.0.1 回环、不接用户命令（用户命令只在动态 worker 跑）。
	keeperC := k8sclient.Container{
		Name:  keeperName,
		Image: d.cfg.SupervisorImage,
		Command: []string{
			"/sbxbin/sandbox-supervisor", "--mode=supervisor",
			"--listen", fmt.Sprintf("127.0.0.1:%d", d.keeperPort()),
		},
		Resources: k8sclient.ResourceRequirements{
			Requests: map[string]string{"cpu": "50m", "memory": "32Mi"},
			Limits:   map[string]string{"cpu": "50m", "memory": "32Mi"},
		},
		VolumeMounts: []k8sclient.VolumeMount{
			{Name: volSbxBin, MountPath: sbxBinMount, ReadOnly: true},
		},
		SecurityContext: supSec,
	}

	spec := k8sclient.PodSpec{
		RestartPolicy:                 "Always",
		Containers:                    []k8sclient.Container{keeperC},
		InitContainers:                []k8sclient.Container{initC},
		Volumes:                       vols,
		AutomountServiceAccountToken:  boolPtr(false),
		TerminationGracePeriodSeconds: &grace,
		NodeSelector:                  d.cfg.NodeSelector,
		SecurityContext: &k8sclient.PodSecurityContext{
			SeccompProfile: &k8sclient.SeccompProfile{Type: "RuntimeDefault"},
		},
		TopologySpreadConstraints: []k8sclient.TopologySpreadConstraint{
			{
				MaxSkew:           1,
				TopologyKey:       "kubernetes.io/hostname",
				WhenUnsatisfiable: "ScheduleAnyway",
				LabelSelector: &k8sclient.LabelSelector{
					MatchLabels: map[string]string{labelDriver: DriverName},
				},
			},
		},
	}
	if d.cfg.ServiceAccount != "" {
		spec.ServiceAccountName = d.cfg.ServiceAccount
	}
	rc := acq.RuntimeClass
	if rc == "" {
		rc = d.cfg.RuntimeClass
	}
	if rc != "" {
		spec.RuntimeClassName = strPtr(rc)
	}

	return &k8sclient.Pod{
		APIVersion: "v1",
		Kind:       "Pod",
		Metadata: k8sclient.ObjectMeta{
			Name:        sh.name,
			Labels:      labels,
			Annotations: ann,
		},
		Spec: spec,
	}
}

// buildShellNetworkPolicy 为禁网桶创建只匹配当前壳唯一 label 的 NetworkPolicy：
// ingress 放行控制面访问 supervisor 端口，egress 默认全拒（限制 worker 出网），绝不 selector {} 误伤全 namespace。
// 与 namespace baseline NetworkPolicy（default-deny + baseline-allow）的叠加关系：
// K8s 多 NP 规则按并集放行，本壳 NP 显式放行的 supervisor 端口入站不会被 namespace default-deny 拦掉，
// 同时本 NP 的 PolicyTypes 含 "Egress" 且 Egress 为空（即使 omitempty 省略字段，K8s 语义仍是全拒出站），
// 因此叠加后本壳出站仍被本 NP 全拒（其它更宽松 NP 若匹配本壳 selector 才会额外放行——本壳 label 唯一只有本 NP 匹配）。
func (d *Driver) buildShellNetworkPolicy(sh *shell) *k8sclient.NetworkPolicy {
	proto := protoTCPPtr()
	port := int32Ptr(int32(d.cfg.Port))
	selector := map[string]string{labelShellID: sh.shellIDLabel}
	np := k8spolicy.PodDenyEgressNetworkPolicy(sh.npName, selector, k8sclient.NetworkPolicyRule{
		Ports: []k8sclient.NetworkPolicyPort{{Protocol: proto, Port: port}},
	})
	np.Metadata.Labels = map[string]string{
		labelSandbox: "true",
		labelDriver:  DriverName,
		labelShellID: sh.shellIDLabel,
	}
	return np
}

func networkPolicyLabel(disabled bool) string {
	if disabled {
		return "none"
	}
	return "allow"
}

// ── pods/dynamic 变更辅助（重试 409 由 k8sclient.UpdatePodDynamic 内部单层负责，这里绝不写 409 循环） ──

func (d *Driver) dynamicAddWorker(ctx context.Context, podName string, ctr map[string]any) (putDone time.Time, err error) {
	// 本地预检加固规则，绝不把非法动态容器发给 API Server（422 防线前移）。
	if v := k8spolicy.IsHardenedDynamicContainer(ctr); len(v) > 0 {
		return time.Now(), fmt.Errorf("refusing non-hardened dynamic container: %v", v)
	}
	cname, _ := ctr["name"].(string)
	t0 := time.Now()
	_, err = d.api.UpdatePodDynamic(ctx, d.namespace, podName, func(raw map[string]any) error {
		spec, ok := raw["spec"].(map[string]any)
		if !ok {
			return errors.New("pod raw missing spec map")
		}
		ctrs, _ := spec["containers"].([]any)
		for _, c := range ctrs {
			if m, ok := c.(map[string]any); ok && m["name"] == cname {
				return fmt.Errorf("container %s already present in spec.containers", cname)
			}
		}
		spec["containers"] = append(ctrs, ctr)
		return nil
	})
	d.putMetric("add", msDuration(time.Since(t0)))
	return time.Now(), err
}

func (d *Driver) dynamicRemoveWorker(ctx context.Context, podName, cname string) error {
	if !strings.HasPrefix(cname, workerPrefix) {
		// 硬防线：绝不动态移除静态 keeper 或任何非动态 worker 容器。
		return fmt.Errorf("refusing to dynamically remove non-worker container %q", cname)
	}
	t0 := time.Now()
	_, err := d.api.UpdatePodDynamic(ctx, d.namespace, podName, func(raw map[string]any) error {
		spec, ok := raw["spec"].(map[string]any)
		if !ok {
			return errors.New("pod raw missing spec map")
		}
		ctrs, _ := spec["containers"].([]any)
		out := make([]any, 0, len(ctrs))
		for _, c := range ctrs {
			m, ok := c.(map[string]any)
			if ok && m["name"] == cname {
				continue
			}
			out = append(out, c) // 原 map 原样保留，不漏任何字段
		}
		spec["containers"] = out
		return nil
	})
	d.putMetric("remove", msDuration(time.Since(t0)))
	return err
}

func hasPodCondition(pod *k8sclient.Pod, condType, status string) bool {
	for _, c := range pod.Status.Conditions {
		if c.Type == condType && c.Status == status {
			return true
		}
	}
	return false
}

// podReadyForDynamic 判定是否满足 pods/dynamic 生命周期前置：Running + Initialized=True（K8s 实际 condition type 名）+ 非 Terminating。
func podReadyForDynamic(pod *k8sclient.Pod) bool {
	return pod != nil &&
		pod.Metadata.DeletionTimestamp == nil &&
		pod.Status.Phase == "Running" &&
		hasPodCondition(pod, "Initialized", "True")
}

// waitPodDynamicReady 先 GetPod 确认满足动态变更前置条件，不满足时有界等待至 timeout。
func (d *Driver) waitPodDynamicReady(ctx context.Context, podName string, timeout time.Duration) (*k8sclient.Pod, error) {
	deadline := time.Now().Add(timeout)
	var lastSeen string
	for {
		pod, err := d.api.GetPod(ctx, d.namespace, podName)
		if err != nil {
			if !isStatusCode(err, 404) {
				return nil, fmt.Errorf("get pod %s failed: %w", podName, err)
			}
			lastSeen = "pod not found"
		} else if pod == nil {
			lastSeen = "nil pod"
		} else if pod.Metadata.DeletionTimestamp != nil {
			return nil, fmt.Errorf("pod %s has DeletionTimestamp set (terminating)", podName)
		} else {
			if pod.Status.Phase == "Failed" || pod.Status.Phase == "Succeeded" {
				return nil, fmt.Errorf("pod %s terminal phase %s", podName, pod.Status.Phase)
			}
			if podReadyForDynamic(pod) {
				return pod, nil
			}
			lastSeen = "phase=" + pod.Status.Phase
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("pod %s not Running+Initialized within %s (%s)", podName, timeout, lastSeen)
		}
		if err := sleepCtx(ctx, d.pollInterval); err != nil {
			return nil, err
		}
	}
}

func findContainerStatus(pod *k8sclient.Pod, cname string) *k8sclient.ContainerStatus {
	if pod == nil {
		return nil
	}
	for i := range pod.Status.ContainerStatuses {
		if pod.Status.ContainerStatuses[i].Name == cname {
			return &pod.Status.ContainerStatuses[i]
		}
	}
	return nil
}

func hasStatusInAll(pod *k8sclient.Pod, cname string) bool {
	if findContainerStatus(pod, cname) != nil {
		return true
	}
	for _, s := range pod.Status.InitContainerStatuses {
		if s.Name == cname {
			return true
		}
	}
	for _, s := range pod.Status.EphemeralContainerStatuses {
		if s.Name == cname {
			return true
		}
	}
	return false
}

func specHasContainer(pod *k8sclient.Pod, cname string) bool {
	if pod == nil {
		return false
	}
	for _, c := range pod.Spec.Containers {
		if c.Name == cname {
			return true
		}
	}
	return false
}

// removedContainerCleaned 判定已从 spec.containers 移除的动态 worker 是否已安全终止、槽位可回 idle_clean。
// 安全前提（全部成立才放行）：
//  1. 容器已不在 pod.Spec.Containers（pods/dynamic 移除已提交；仍在 spec 一律视为未清理）。
//  2. 旧容器无 Running/Waiting 状态、ready=false，且满足其一：
//     - status.containerStatuses 中已查不到该容器（kubelet 已 RemoveContainer，彻底清走）；或
//     - cs.State.Terminated != nil：CRI 已报告容器退出（CONTAINER_EXITED），即容器 PID 1 已退出。
//     容器拥有独立 PID namespace，PID 1 退出后内核会杀掉该 PID namespace 内所有残留子进程，supervisor 监听
//     的 Pod 端口随之释放；动态 worker 不挂 subPath（无遗留 subPath 目录清理依赖），sbxbin 只读挂载，
//     workspace 与原有清尾逻辑一样在同一壳同信任域顺序租约间复用，不存在旧进程继续写卷的窗口。
//     下一次租约用 allocContainerNameLocked 生成全新随机名（d.usedContainerNames 全局去重），不会重用旧名，
//     因此残留的旧 Terminated status 不会触发 API validateAddedContainerName 重名 422。
//
// 注意：Running/Waiting 或未 Ready 归零的容器一律返回 false，绝不带着活着的旧 worker 提前复用壳。
func removedContainerCleaned(pod *k8sclient.Pod, cname string) bool {
	if pod == nil || specHasContainer(pod, cname) {
		return false
	}
	cs := findContainerStatus(pod, cname)
	if cs == nil {
		return true
	}
	return cs.State.Terminated != nil && cs.State.Running == nil && cs.State.Waiting == nil && !cs.Ready
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
