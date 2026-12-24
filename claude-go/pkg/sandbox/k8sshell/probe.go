package k8sshell

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func hasFeature(node k8sclient.Node, feature string) bool {
	for _, f := range node.Status.DeclaredFeatures {
		if f == feature {
			return true
		}
	}
	return false
}

// Probe 只读探测集群与权限是否支持动态壳：绝不 fork kubectl、绝不创建测试 Pod。
// 检查项：
//  1. 配置：API 非空、worker 镜像非空、SupervisorImage 非空且 Port 合法；
//  2. 节点 DeclaredFeatures：候选节点非空且声明 "DynamicContainers"（动态卷模式还要求 DynamicNodeLocalEphemeralVolumes）；
//  3. SelfSubjectAccess RBAC：pods/dynamic 的 verb 是 "update"（不是 HTTP 方法名 put）以及 create/get pods。
func (d *Driver) Probe(ctx context.Context) sandbox.ProbeResult {
	start := time.Now()
	probe := func(ok bool, detail string) sandbox.ProbeResult {
		return sandbox.ProbeResult{
			Runtime: DriverName, OK: ok, Detail: detail,
			Latency: time.Since(start), CanMemory: true, CanCPU: true, CanPids: false,
		}
	}

	if d == nil || d.api == nil {
		return probe(false, "k8sshell: API client is nil")
	}
	if d.cfg.Image == "" && len(d.cfg.Images) == 0 {
		return probe(false, "k8sshell: worker image empty (cfg.Image and cfg.Images both empty)")
	}
	if strings.TrimSpace(d.cfg.SupervisorImage) == "" {
		return probe(false, "k8sshell: SupervisorImage empty")
	}
	if d.cfg.Port <= 0 || d.cfg.Port > 65535 {
		return probe(false, fmt.Sprintf("k8sshell: invalid supervisor port %d", d.cfg.Port))
	}

	// 1) 节点特性门控（按 NodeSelector 过滤候选节点；无 NodeSelector 时检查全部节点）。
	var selector string
	if len(d.cfg.NodeSelector) > 0 {
		var parts []string
		for k, v := range d.cfg.NodeSelector {
			parts = append(parts, k+"="+v)
		}
		selector = strings.Join(parts, ",")
	}
	nl, err := d.api.ListNodes(ctx, selector)
	if err != nil {
		return probe(false, truncateDetail(fmt.Sprintf("ListNodes failed: %v", err)))
	}
	if nl == nil || len(nl.Items) == 0 {
		return probe(false, "k8sshell: no candidate nodes found; cannot verify DynamicContainers declared feature")
	}
	var missingDynamic, missingVol []string
	needVol := d.cfg.WorkspaceMode != "" && d.cfg.WorkspaceMode != sandbox.WorkspaceEmptyDir && d.cfg.WorkspaceMode != sandbox.WorkspacePVC && d.cfg.WorkspaceMode != sandbox.WorkspaceNone
	for _, n := range nl.Items {
		if !hasFeature(n, "DynamicContainers") {
			missingDynamic = append(missingDynamic, n.Metadata.Name)
		}
		if needVol && !hasFeature(n, "DynamicNodeLocalEphemeralVolumes") {
			missingVol = append(missingVol, n.Metadata.Name)
		}
	}
	if len(missingDynamic) > 0 {
		return probe(false, fmt.Sprintf("k8sshell: nodes missing DynamicContainers declared feature: %s (need kubelet DynamicContainers feature gate, v1.38+)", strings.Join(missingDynamic, ",")))
	}
	if len(missingVol) > 0 {
		return probe(false, fmt.Sprintf("k8sshell: nodes missing DynamicNodeLocalEphemeralVolumes declared feature: %s", strings.Join(missingVol, ",")))
	}

	// 2) RBAC SelfSubjectAccess：pods/dynamic 授权 verb 为 update；另需 create pods / get pods。
	checks := []struct {
		verb        string
		resource    string
		subresource string
	}{
		{"update", "pods", "dynamic"},
		{"create", "pods", ""},
		{"get", "pods", ""},
	}
	for _, c := range checks {
		allowed, reason, serr := d.api.SelfSubjectAccess(ctx, c.verb, "", c.resource, c.subresource, d.namespace)
		target := c.resource
		if c.subresource != "" {
			target += "/" + c.subresource
		}
		if serr != nil {
			return probe(false, truncateDetail(fmt.Sprintf("SelfSubjectAccess check unavailable for %s %s in ns %s: %v", c.verb, target, d.namespace, serr)))
		}
		if !allowed {
			return probe(false, truncateDetail(fmt.Sprintf("RBAC denied: verb=%s resource=%s namespace=%s (%s)", c.verb, target, d.namespace, reason)))
		}
	}

	return probe(true, fmt.Sprintf("k8s-dynamic-shell probe ok: DynamicContainers on %d node(s), RBAC update pods/dynamic allowed", len(nl.Items)))
}
