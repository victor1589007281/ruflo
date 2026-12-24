package k8spod

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func randomHex(n int) string {
	b := make([]byte, (n+1)/2)
	if _, err := rand.Read(b); err != nil {
		// Fallback keeps names unique-enough in entropy failure scenarios without panicking.
		v := time.Now().UnixNano()
		return fmt.Sprintf("%x", v)[:min(n, len(fmt.Sprintf("%x", v)))]
	}
	return hex.EncodeToString(b)[:n]
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:16]
}

func boolPtr(b bool) *bool    { return &b }
func int64Ptr(v int64) *int64 { return &v }
func strPtr(s string) *string { return &s }

func truncateStr(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	return s[:max] + "..."
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func joinNonEmpty(parts ...string) string {
	var out []string
	for _, p := range parts {
		if strings.TrimSpace(p) != "" {
			out = append(out, p)
		}
	}
	return strings.Join(out, "; ")
}

func statusCodeOf(err error) int {
	var se *k8sclient.StatusError
	if errors.As(err, &se) {
		return se.Code
	}
	return 0
}

func isNotFound(err error) bool {
	return err != nil && statusCodeOf(err) == http.StatusNotFound
}

func isForbidden(err error) bool {
	return err != nil && statusCodeOf(err) == http.StatusForbidden
}

func labelValueSafe(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	var b strings.Builder
	lastDash := true
	for _, r := range s {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9'):
			b.WriteRune(r)
			lastDash = false
		default:
			if !lastDash {
				b.WriteByte('-')
				lastDash = true
			}
		}
	}
	out := strings.Trim(b.String(), "-")
	if len(out) > 63 {
		out = strings.Trim(out[:63], "-")
	}
	if out == "" {
		return "x"
	}
	return out
}

func npNameFor(podName string) string {
	name := "np-" + podName
	if len(name) > 63 {
		name = strings.TrimRight(name[:63], "-")
	}
	return name
}

func isOwnedPod(p *k8sclient.Pod) bool {
	if p == nil || p.Metadata.Labels == nil {
		return false
	}
	return p.Metadata.Labels[labelSandbox] == "true" && p.Metadata.Labels[labelDriver] == driverName
}

// labelsMatchSelector performs simple equality-set labelSelector matching client-side as a safety net
// on top of the server's own labelSelector filtering (handles fake servers that return unfiltered lists).
func labelsMatchSelector(labels map[string]string, selector string) bool {
	for _, term := range strings.Split(selector, ",") {
		term = strings.TrimSpace(term)
		if term == "" {
			continue
		}
		k, v, ok := strings.Cut(term, "=")
		if !ok || labels[strings.TrimSpace(k)] != strings.TrimSpace(v) {
			return false
		}
	}
	return true
}

func isHostLocalPath(cwd, wsMount string) bool {
	if cwd == "" {
		return true
	}
	if cwd == wsMount || strings.HasPrefix(cwd, wsMount+"/") {
		return false
	}
	if !strings.HasPrefix(cwd, "/") {
		return false // relative path: resolved under workspace mount
	}
	for _, prefix := range []string{"/home/", "/Users/", "/root/", "/tmp/", "/var/folders/", "/private/var/"} {
		if strings.HasPrefix(cwd, prefix) {
			return true
		}
	}
	if hostWd, err := os.Getwd(); err == nil && hostWd != "" {
		if cwd == hostWd || strings.HasPrefix(cwd, hostWd+"/") {
			return true
		}
	}
	return false
}

// containerWorkingDir maps Cwd to an in-container WorkingDir.
// Rule: Cwd is a control-plane host path whenever Workspace.Mode == WorkspaceLocal or the path looks like
// a host-local path (/home/..., os.Getwd() subtree, etc.) and is not already inside wsMount; in those cases we
// never pass a host path as container workingDir (default wsMount is used instead). PVC mode defaults to wsMount
// (/workspace by default). Relative paths resolve under wsMount; explicit non-host absolute paths (e.g. /app)
// are kept as-is.
func containerWorkingDir(cwd string, wsMode string, wsMount string) string {
	if wsMode == sandbox.WorkspaceLocal {
		return ""
	}
	if cwd == "" || isHostLocalPath(cwd, wsMount) {
		return wsMount
	}
	if cwd == wsMount || strings.HasPrefix(cwd, wsMount+"/") {
		return cwd
	}
	if strings.HasPrefix(cwd, "/") {
		return cwd
	}
	return path.Join(wsMount, cwd)
}

func envVarsFromMap(env map[string]string) []k8sclient.EnvVar {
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

func buildResources(limits sandbox.ResourceLimits, res sandbox.ResourceSpec) k8sclient.ResourceRequirements {
	memMB := limits.MemoryMaxMB
	if memMB <= 0 {
		memMB = res.MemoryMB
	}
	if memMB <= 0 {
		memMB = 256
	}
	cpuQty := "250m"
	if res.CPUMillis > 0 {
		cpuQty = fmt.Sprintf("%dm", res.CPUMillis)
	} else if limits.CPUQuotaPercent > 0 {
		cpuQty = fmt.Sprintf("%dm", limits.CPUQuotaPercent*10)
	}
	memQty := fmt.Sprintf("%dMi", memMB)
	// Only cpu and memory are declared: plain Pods do not enforce ephemeral-storage or pids here.
	return k8sclient.ResourceRequirements{
		Requests: map[string]string{"cpu": cpuQty, "memory": memQty},
		Limits:   map[string]string{"cpu": cpuQty, "memory": memQty},
	}
}

func resolveImage(d *Driver, spec sandbox.CommandSpec, acq sandbox.AcquireSpec) (string, error) {
	explicit := firstNonEmptyStr(spec.Image, acq.Image)
	img := firstNonEmptyStr(explicit, d.cfg.Image)
	if img == "" {
		img = "golang:1.24"
	}
	if len(d.cfg.Images) == 0 {
		return img, nil
	}
	allowed := make(map[string]bool, len(d.cfg.Images)+1)
	for _, im := range d.cfg.Images {
		allowed[im] = true
	}
	if d.cfg.Image != "" {
		allowed[d.cfg.Image] = true
	}
	if allowed[img] {
		return img, nil
	}
	// When the caller did not request a specific image and cfg.Image is unset, fall back to first whitelisted image.
	if explicit == "" && d.cfg.Image == "" && len(d.cfg.Images) > 0 && d.cfg.Images[0] != "" {
		return d.cfg.Images[0], nil
	}
	return "", fmt.Errorf("image %q is not in k8s-pod allowed Images whitelist", img)
}

type workspaceMountInfo struct {
	claimName string
	subPath   string
	mountPath string
	usePVC    bool
}

func resolveWorkspace(d *Driver, acq sandbox.AcquireSpec) (workspaceMountInfo, error) {
	ws := workspaceMountInfo{
		mountPath: firstNonEmptyStr(acq.Workspace.MountPath, d.cfg.WorkspaceMountPath, "/workspace"),
	}
	ws.claimName = firstNonEmptyStr(acq.Workspace.PVCName, d.cfg.PVCName)
	ws.usePVC = ws.claimName != "" || acq.Workspace.Mode == sandbox.WorkspacePVC
	if ws.usePVC {
		if ws.claimName == "" {
			return ws, errors.New("workspace mode pvc requested but no PVC name configured")
		}
		ws.subPath = firstNonEmptyStr(acq.Workspace.SubPath, d.cfg.PVCSubPath)
	}
	return ws, nil
}

func buildPodObject(namespace, podName, instanceID, leaseID string, image, workingDir string, spec sandbox.CommandSpec, acq sandbox.AcquireSpec, cfg Config, ws workspaceMountInfo, timeout time.Duration) *k8sclient.Pod {
	labels := map[string]string{
		labelSandbox: "true",
		labelDriver:  driverName,
		labelLease:   shortHash(leaseID),
		labelPodID:   podName,
		labelInstID:  labelValueSafe(instanceID),
	}
	deadlineSec := int64(timeout/time.Second) + int64(cfg.StartupGrace/time.Second) + 30
	if deadlineSec < int64(timeout/time.Second)+60 {
		deadlineSec = int64(timeout/time.Second) + 60
	}
	vol := k8sclient.Volume{Name: "workspace"}
	if ws.usePVC {
		vol.PersistentVolumeClaim = &k8sclient.PVCVolumeSource{ClaimName: ws.claimName}
	} else {
		vol.EmptyDir = &k8sclient.EmptyDirVolumeSource{}
	}
	mount := k8sclient.VolumeMount{Name: "workspace", MountPath: ws.mountPath}
	if ws.subPath != "" {
		mount.SubPath = ws.subPath
	}
	container := k8sclient.Container{
		Name:       containerName,
		Image:      image,
		Command:    append([]string(nil), spec.Args...),
		WorkingDir: workingDir,
		Env:        envVarsFromMap(spec.Env),
		Resources:  buildResources(spec.Limits, acq.Resources),
		SecurityContext: &k8sclient.SecurityContext{
			AllowPrivilegeEscalation: boolPtr(false),
			Capabilities:             &k8sclient.CapabilitiesSecurity{Drop: []string{"ALL"}},
		},
		VolumeMounts: []k8sclient.VolumeMount{mount},
	}
	podSpec := k8sclient.PodSpec{
		Containers:    []k8sclient.Container{container},
		RestartPolicy: "Never",
		SecurityContext: &k8sclient.PodSecurityContext{
			SeccompProfile: &k8sclient.SeccompProfile{Type: "RuntimeDefault"},
		},
		Volumes:                       []k8sclient.Volume{vol},
		ActiveDeadlineSeconds:         int64Ptr(deadlineSec),
		TerminationGracePeriodSeconds: int64Ptr(5),
		AutomountServiceAccountToken:  boolPtr(false), // never expose the sandbox K8s API token to untrusted commands
	}
	if cfg.ServiceAccount != "" {
		podSpec.ServiceAccountName = cfg.ServiceAccount
	}
	if len(cfg.NodeSelector) > 0 {
		ns := make(map[string]string, len(cfg.NodeSelector))
		for k, v := range cfg.NodeSelector {
			ns[k] = v
		}
		podSpec.NodeSelector = ns
	}
	if cfg.RuntimeClass != "" {
		podSpec.RuntimeClassName = strPtr(cfg.RuntimeClass)
	}
	return &k8sclient.Pod{
		APIVersion: "v1",
		Kind:       "Pod",
		Metadata: k8sclient.ObjectMeta{
			Name:      podName,
			Namespace: namespace,
			Labels:    labels,
		},
		Spec: podSpec,
	}
}

// buildDenyAllNetworkPolicy builds a NetworkPolicy isolating exactly the one sandbox Pod identified by podName.
//
// Why nil Ingress/Egress is safe and still serialized correctly with `omitempty`:
// Upstream Kubernetes (`pkg/apis/networking/types.go`, NetworkPolicySpec docs) specifies that for a pod selected
// by a NetworkPolicy whose `policyTypes` includes Ingress (resp. Egress), an empty/nil `ingress` (resp. `egress`)
// list allows NO traffic for that direction (only `[{}]` allows all traffic, and `[]` is likewise empty/deny-all).
// Therefore omitting `ingress`/`egress` via `omitempty` while explicitly setting
// `policyTypes: ["Ingress", "Egress"]` is semantically identical to `"ingress": []` / `"egress": []` (deny all).
//
// 并集边界说明：Kubernetes 多 NetworkPolicy 对同一 Pod 是并集放行关系——Pod 级 NetworkPolicy 与其它
// 同 selector 命中的 NP 效果叠加，命名空间级 baseline 放行（如允许同 ns/DNS 的 baseline-allow）不会被
// 本 Pod 级禁网策略收回；严格断网验证需在无 baseline 放行的干净 namespace 进行。
// selector 只写 claude-go.sandbox-id=<podName>（单 Pod 唯一标签），绝不写 claude-go.sandbox=true
// 以免把同 namespace 其它沙箱 Pod 一并断网或放行。
func buildDenyAllNetworkPolicy(namespace, npName, podName string) *k8sclient.NetworkPolicy {
	return &k8sclient.NetworkPolicy{
		APIVersion: "networking.k8s.io/v1",
		Kind:       "NetworkPolicy",
		Metadata: k8sclient.ObjectMeta{
			Name:      npName,
			Namespace: namespace,
			Labels: map[string]string{
				labelSandbox: "true",
				labelDriver:  driverName,
				labelPodID:   podName,
			},
		},
		Spec: k8sclient.NetworkPolicySpec{
			PodSelector: k8sclient.LabelSelector{
				MatchLabels: map[string]string{labelPodID: podName},
			},
			PolicyTypes: []string{"Ingress", "Egress"},
			Ingress:     nil,
			Egress:      nil,
		},
	}
}

// CleanupOrphans lists leftover k8s-pod sandbox Pods older than olderThan.
// When force=false it is a pure dry-run: candidate names are returned with ZERO Delete calls.
// When force=true matching Pods (and their associated NetworkPolicies) are deleted.
func CleanupOrphans(ctx context.Context, client PodAPI, namespace string, olderThan time.Duration, force bool) (deleted []string, err error) {
	if client == nil {
		return nil, errors.New("k8s-pod CleanupOrphans: client is nil")
	}
	ns := firstNonEmptyStr(namespace, client.Namespace(), "default")
	selector := labelSandbox + "=true," + labelDriver + "=" + driverName
	pl, err := client.ListPods(ctx, ns, selector, 1000)
	if err != nil {
		return nil, fmt.Errorf("list sandbox pods: %w", err)
	}
	if olderThan < 0 {
		olderThan = 0
	}
	now := time.Now()
	var errs []error
	for i := range pl.Items {
		p := &pl.Items[i]
		// Never touch non-sandbox or other-driver pods even if a fake/server returned them.
		if !isOwnedPod(p) || p.Metadata.Name == "" {
			continue
		}
		ref := p.Metadata.CreationTimestamp
		if ref.IsZero() {
			ref = containerFinishedTime(p)
		}
		if ref.IsZero() {
			if olderThan > 0 {
				continue // cannot prove age from timestamps: do not delete on guesswork
			}
		} else if now.Sub(ref) < olderThan {
			continue
		}
		name := p.Metadata.Name
		if !force {
			deleted = append(deleted, name)
			continue
		}
		g := int64(5)
		if derr := client.DeletePod(ctx, ns, name, &g); derr != nil && !isNotFound(derr) {
			sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
				"runtime": driverName, "driver": driverName, "reason": "delete_failed",
			})
			errs = append(errs, fmt.Errorf("delete orphan pod %s: %w", name, derr))
		} else {
			deleted = append(deleted, name)
		}
		if nerr := client.DeleteNetworkPolicy(ctx, ns, npNameFor(name)); nerr != nil && !isNotFound(nerr) {
			errs = append(errs, fmt.Errorf("delete orphan networkpolicy for %s: %w", name, nerr))
		}
	}
	sort.Strings(deleted)
	return deleted, errors.Join(errs...)
}

func containerFinishedTime(p *k8sclient.Pod) time.Time {
	var latest time.Time
	for _, cs := range p.Status.ContainerStatuses {
		if cs.State.Terminated != nil && cs.State.Terminated.FinishedAt.After(latest) {
			latest = cs.State.Terminated.FinishedAt
		}
	}
	return latest
}
