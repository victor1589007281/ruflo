package k8spolicy

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// VersionInfo 记录 apiserver 版本信息。
type VersionInfo struct {
	GitVersion string `json:"gitVersion"`
	GitCommit  string `json:"gitCommit"`
}

// SelfCheckReport 是 SelfCheck 的结构化报告（只读 + dry-run 采集，绝不创建真实 Pod/Job）。
type SelfCheckReport struct {
	Version                   VersionInfo       `json:"version"`
	DynamicContainersDeclared bool              `json:"dynamicContainersDeclared"`
	DynamicVolumesDeclared    bool              `json:"dynamicVolumesDeclared"`
	DeclaredFeatures          []string          `json:"declaredFeatures"`
	RBAC                      map[string]bool   `json:"rbac"` // 形如 "pods:get"、"pods/dynamic:put"（完整键清单见 SelfCheck 文档）
	DryRunCreateOK            bool              `json:"dryRunCreateOK"`
	DryRunError               string            `json:"dryRunError"`
	PSABlocksSandboxPods      bool              `json:"psaBlocksSandboxPods"`
	PSANamespaceLabels        map[string]string `json:"psaNamespaceLabels"`
	RemediationHints          []string          `json:"remediationHints"`
	OK                        bool              `json:"ok"` // 只综合动态壳必需项：DynamicContainersDeclared && pods get/list/create/delete && pods/dynamic:put
}

type rbacCheckItem struct {
	key       string
	verb      string
	group     string
	resource  string
	subres    string
	isCluster bool // true 时 SAR namespace 传 ""（集群作用域），否则传目标沙箱 ns
}

var selfCheckRBACItems = []rbacCheckItem{
	{key: "pods:get", verb: "get", resource: "pods"},
	{key: "pods:list", verb: "list", resource: "pods"},
	{key: "pods:create", verb: "create", resource: "pods"},
	{key: "pods:delete", verb: "delete", resource: "pods"},
	{key: "pods/dynamic:put", verb: "update", resource: "pods", subres: "dynamic"},
	{key: "networkpolicies:get", verb: "get", group: "networking.k8s.io", resource: "networkpolicies"},
	{key: "networkpolicies:list", verb: "list", group: "networking.k8s.io", resource: "networkpolicies"},
	{key: "networkpolicies:create", verb: "create", group: "networking.k8s.io", resource: "networkpolicies"},
	{key: "networkpolicies:delete", verb: "delete", group: "networking.k8s.io", resource: "networkpolicies"},
	{key: "jobs:get", verb: "get", group: "batch", resource: "jobs"},
	{key: "jobs:list", verb: "list", group: "batch", resource: "jobs"},
	{key: "jobs:create", verb: "create", group: "batch", resource: "jobs"},
	{key: "jobs:delete", verb: "delete", group: "batch", resource: "jobs"},
	{key: "nodes:get", verb: "get", resource: "nodes", isCluster: true},
	{key: "nodes:list", verb: "list", resource: "nodes", isCluster: true},
}

// SelfCheck 对目标 namespace 做只读 + dry-run 自检（绝不创建真实 Pod/Job）：
//  1. ServerVersion 记录 gitVersion/gitCommit；
//  2. ListNodes 检查 status.declaredFeatures 中是否声明 DynamicContainers 与 DynamicNodeLocalEphemeralVolumes（分字段报告）；
//  3. SelfSubjectAccess 检查 RBAC（键形如 "pods:get"、"pods/dynamic:put"、"networkpolicies:create"、"jobs:delete"、"nodes:list" 等 15 项）；
//  4. 读取 Namespace labels（PSANamespaceLabels），并提交非特权探针 Pod 的 CreatePodDryRun（dryRun=All，绝不落盘创建）。
//     若因 PSA 策略拒绝 dry-run，记录 PSABlocksSandboxPods=true 与原因，并在 RemediationHints 给出修复建议。
//
// OK 综合判定只基于动态壳必需项：DynamicContainersDeclared 为 true 且
// pods get/list/create/delete 与 pods/dynamic put 五项 RBAC 全部为 true。
// DryRunCreateOK / PSA 拒绝等作为独立诊断字段与 RemediationHints 呈现，保证报告始终可读。
func SelfCheck(ctx context.Context, c *k8sclient.Client, ns string) (*SelfCheckReport, error) {
	if c == nil {
		return nil, errors.New("k8spolicy: nil k8s client")
	}
	if ns == "" {
		ns = c.Namespace()
	}
	r := &SelfCheckReport{
		RBAC:               map[string]bool{},
		PSANamespaceLabels: map[string]string{},
		RemediationHints:   []string{},
		DeclaredFeatures:   []string{},
	}
	addHint := func(format string, args ...any) {
		msg := fmt.Sprintf(format, args...)
		for _, h := range r.RemediationHints {
			if h == msg {
				return
			}
		}
		r.RemediationHints = append(r.RemediationHints, msg)
	}

	// 1) apiserver 版本
	gv, gc, err := c.ServerVersion(ctx)
	if err != nil {
		addHint("读取 /version 失败（%v）：请检查 apiserver 地址、CA/Token 与网络连通性。", err)
	} else {
		r.Version = VersionInfo{GitVersion: gv, GitCommit: gc}
	}

	// 2) 节点 declaredFeatures（只读 ListNodes）
	nodes, err := c.ListNodes(ctx, "")
	if err != nil {
		addHint("ListNodes 失败（%v）：请为当前身份授予 nodes get/list（只读）权限，或通过集群侧指标确认节点声明特性。", err)
	} else {
		featureSet := map[string]bool{}
		dcCount := 0
		for _, n := range nodes.Items {
			if hasString(n.Status.DeclaredFeatures, "DynamicContainers") {
				dcCount++
			}
			for _, f := range n.Status.DeclaredFeatures {
				featureSet[f] = true
			}
		}
		for f := range featureSet {
			r.DeclaredFeatures = append(r.DeclaredFeatures, f)
		}
		r.DynamicContainersDeclared = featureSet["DynamicContainers"]
		r.DynamicVolumesDeclared = featureSet["DynamicNodeLocalEphemeralVolumes"]
		if len(nodes.Items) == 0 {
			addHint("ListNodes 返回 0 个节点：集群无 Ready 工作节点，沙箱 Pod 无法调度运行。")
		} else if !r.DynamicContainersDeclared {
			addHint("没有节点在 status.declaredFeatures 中声明 DynamicContainers：请在 kube-apiserver/kubelet 开启 DynamicContainers 与 NodeDeclaredFeatures feature gate（DynamicContainers 同时依赖 InPlacePodLevelResourcesVerticalScaling），并确认节点已重启上报。")
		} else if dcCount < len(nodes.Items) {
			addHint("部分节点（%d/%d）声明了 DynamicContainers：建议对所有承载沙箱 Pod 的节点开启 DynamicContainers/NodeDeclaredFeatures 或配置 nodeSelector 定向到已开启节点。", dcCount, len(nodes.Items))
		}
		if !r.DynamicVolumesDeclared {
			addHint("节点未声明 DynamicNodeLocalEphemeralVolumes（仅在使用动态临时卷时需要）：如需动态卷请开启 DynamicNodeLocalEphemeralVolumes feature gate；不使用动态卷可忽略此项。")
		}
	}

	// 3) RBAC SelfSubjectAccess 检查
	ssarFailedHinted := false
	for _, item := range selfCheckRBACItems {
		checkNS := ns
		if item.isCluster {
			checkNS = ""
		}
		allowed, reason, err := c.SelfSubjectAccess(ctx, item.verb, item.group, item.resource, item.subres, checkNS)
		if err != nil {
			r.RBAC[item.key] = false
			if !ssarFailedHinted {
				addHint("SelfSubjectAccessReview 调用失败（%v）：请确保已授予 authorization.k8s.io selfsubjectaccessreviews create（参考 deploy/sandbox/policy/rbac.yaml），或用有权限的身份运行 SelfCheck。", err)
				ssarFailedHinted = true
			}
			continue
		}
		r.RBAC[item.key] = allowed
		if !allowed {
			groupLabel := item.group
			if groupLabel == "" {
				groupLabel = "core"
			}
			resLabel := item.resource
			if item.subres != "" {
				resLabel += "/" + item.subres
			}
			addHint("RBAC 权限不足：当前身份缺少 %s（group=%s resource=%s verb=%s namespace=%s）权限（%s）；请参考 deploy/sandbox/policy/rbac.yaml 配置最小权限 Role/RoleBinding。注意：dryRun=All 创建同样要求真实 create 权限。", item.key, groupLabel, resLabel, item.verb, checkNS, reason)
		}
	}

	// 4) Namespace 标签 + dry-run 探针
	labels, err := c.GetNamespaceLabels(ctx, ns)
	if err != nil {
		addHint("读取 namespace %q 标签失败（%v）：请确认 namespace 存在及 get namespaces 权限（或人工核对 PSA 标签）。", ns, err)
	} else {
		for k, v := range labels {
			r.PSANamespaceLabels[k] = v
		}
		if enforce := labels["pod-security.kubernetes.io/enforce"]; enforce == "privileged" {
			addHint("namespace %q 的 PSA enforce=privileged 较宽松：建议设为 baseline（本策略仍用 VAP 禁 privileged 兜底），生产沙箱推荐 baseline + VAP 双层防护。", ns)
		}
	}

	probe := &k8sclient.Pod{
		APIVersion: "v1",
		Kind:       "Pod",
		Metadata: k8sclient.ObjectMeta{
			Name:      "claude-go-selfcheck-probe",
			Namespace: ns,
			Labels:    SandboxLabels("selfcheck"),
		},
		Spec: k8sclient.PodSpec{
			RestartPolicy: "Never",
			Containers: []k8sclient.Container{{
				Name:            "probe",
				Image:           "registry.k8s.io/pause:3.10",
				SecurityContext: HardenedSecurityContext(),
			}},
		},
	}
	_, err = c.CreatePodDryRun(ctx, ns, probe)
	if err == nil {
		r.DryRunCreateOK = true
		r.PSABlocksSandboxPods = false
	} else {
		r.DryRunCreateOK = false
		r.DryRunError = err.Error()
		r.PSABlocksSandboxPods = isPSARejection(err)

		var statusErr *k8sclient.StatusError
		switch {
		case errors.As(err, &statusErr) && statusErr.Code == 404:
			r.PSABlocksSandboxPods = false
			addHint("沙箱 namespace %q 不存在或 dry-run 返回 404（%s）：请先执行 kubectl apply -f deploy/sandbox/policy/namespace.yaml 创建沙箱 namespace。", ns, statusErr.Message)
		case r.PSABlocksSandboxPods:
			addHint("PSA 拒绝了沙箱基线 dry-run Pod：%s", statusErrMessage(statusErr, err))
			addHint("PSA 修复建议：沙箱探针/工作负载为非 privileged 容器（allowPrivilegeEscalation=false、capabilities.drop=[ALL]、seccompProfile=RuntimeDefault），可满足 pod-security.kubernetes.io/enforce=baseline；请检查 namespace %q 的 PSA enforce 标签是否过严（如 enforce=restricted 要求 runAsNonRoot）或配置专用沙箱 namespace/SA 豁免，切勿将非沙箱 namespace 调成 privileged。", ns)
		default:
			addHint("CreatePodDryRun 探针未通过（%s）：若因 RBAC 拒绝请补齐 pods create 权限；若因 VAP/PSA 策略拒绝请根据上方 message 调整探针容器配置或沙箱准入策略。该项单独诊断，不直接计入 OK。", statusErrMessage(statusErr, err))
		}
	}

	r.OK = r.DynamicContainersDeclared &&
		r.RBAC["pods:get"] &&
		r.RBAC["pods:list"] &&
		r.RBAC["pods:create"] &&
		r.RBAC["pods:delete"] &&
		r.RBAC["pods/dynamic:put"]
	return r, nil
}

func statusErrMessage(se *k8sclient.StatusError, fallback error) string {
	if se != nil {
		return fmt.Sprintf("status=%d reason=%s message=%s", se.Code, se.Reason, se.Message)
	}
	return fallback.Error()
}

func isPSARejection(err error) bool {
	msg := strings.ToLower(err.Error())
	// K8s Pod Security Admission enforce 拒绝典型信息：
	// `is forbidden: violates PodSecurity "restricted:latest": ...` 或包含 pod-security / seccomp / runAsNonRoot 标签提示
	return strings.Contains(msg, "podsecurity") ||
		strings.Contains(msg, "pod-security") ||
		strings.Contains(msg, "pod security") ||
		(strings.Contains(msg, "violates") && (strings.Contains(msg, "restricted") || strings.Contains(msg, "baseline")))
}

func hasString(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}
