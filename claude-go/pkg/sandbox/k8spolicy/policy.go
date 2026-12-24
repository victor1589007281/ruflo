// Package k8spolicy 提供沙箱 Pod / 动态容器 / NetworkPolicy / 准入策略与只读自检（SelfCheck）纯策略函数。
// 本包只依赖 k8sclient 与标准库/YAML，绝不 import pkg/sandbox 根包，保持纯策略层无循环依赖。
package k8spolicy

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

const (
	// LabelSandbox 标识沙箱 Pod 的 label key。
	LabelSandbox = "claude-go.sandbox"
	// LabelDriver 标识沙箱驱动名的 label key。
	LabelDriver = "claude-go.sandbox-driver"
	// LabelAdmissionScope 标识启用沙箱 VAP 校验的 namespace label key（VAP 只在该标签为 "true" 的 namespace 生效）。
	LabelAdmissionScope = "claude-go.sandbox-admission"
)

func boolPtr(b bool) *bool { return &b }

// SandboxLabels 返回沙箱 Pod 标准标签：{"claude-go.sandbox":"true","claude-go.sandbox-driver":driver}。
func SandboxLabels(driver string) map[string]string {
	return map[string]string{
		LabelSandbox: "true",
		LabelDriver:  driver,
	}
}

// HardenedSecurityContext 返回加固容器安全上下文：
// allowPrivilegeEscalation=false、capabilities.drop=["ALL"]、seccompProfile={type:"RuntimeDefault"}，
// privileged 留空（nil，不设 true）。
func HardenedSecurityContext() *k8sclient.SecurityContext {
	return &k8sclient.SecurityContext{
		AllowPrivilegeEscalation: boolPtr(false),
		Capabilities: &k8sclient.CapabilitiesSecurity{
			Drop: []string{"ALL"},
		},
		SeccompProfile: &k8sclient.SeccompProfile{Type: "RuntimeDefault"},
	}
}

// IsHardenedDynamicContainer 检查通过 pods/dynamic 添加的单个容器 raw map 是否满足沙箱硬规则。
// 返回违规原因列表（合规时返回非 nil 的空切片）。规则：
//  1. 禁 securityContext.privileged == true；
//  2. 禁 hostCgroupNamespace == true（动态容器不得共享宿主 cgroup namespace）与 securityContext.cgroupOptions
//     （出现即违规，含空对象 {}；cgroupOptions 真实字段路径在 securityContext 下而非容器顶层，实测 v1.38
//     内建 pods/dynamic 校验与 PSA baseline 均不拦截这两项）；
//  3. 禁 ports[].hostPort 非 0（hostPort 缺省或为 0 合法）；
//  4. resources.requests 与 resources.limits 的键只允许 "cpu" 与 "memory"（禁 ephemeral-storage / 扩展资源等）。
func IsHardenedDynamicContainer(c map[string]any) []string {
	violations := []string{}
	if c == nil {
		violations = append(violations, "container map is nil")
		return violations
	}

	if sc, ok := c["securityContext"].(map[string]any); ok && sc != nil {
		if priv, ok := sc["privileged"].(bool); ok && priv {
			violations = append(violations, "securityContext.privileged=true is forbidden for dynamic containers")
		}
		if _, ok := sc["cgroupOptions"]; ok {
			violations = append(violations, "securityContext.cgroupOptions is forbidden for dynamic containers")
		}
	}

	if hcn, ok := c["hostCgroupNamespace"].(bool); ok && hcn {
		violations = append(violations, "hostCgroupNamespace=true is forbidden for dynamic containers")
	}
	if _, ok := c["cgroupOptions"]; ok {
		violations = append(violations, "cgroupOptions key is forbidden for dynamic containers")
	}

	if ports, ok := c["ports"].([]any); ok {
		for i, p := range ports {
			pm, ok := p.(map[string]any)
			if !ok {
				continue
			}
			hp, exists := pm["hostPort"]
			if exists && !isZeroHostPort(hp) {
				violations = append(violations, fmt.Sprintf("ports[%d].hostPort must be omitted or 0", i))
			}
		}
	}

	if res, ok := c["resources"].(map[string]any); ok && res != nil {
		for _, section := range []string{"requests", "limits"} {
			m, ok := res[section].(map[string]any)
			if !ok || m == nil {
				continue
			}
			keys := make([]string, 0, len(m))
			for k := range m {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for _, k := range keys {
				if k != "cpu" && k != "memory" {
					violations = append(violations, fmt.Sprintf("resources.%s[%q] is forbidden (only cpu and memory allowed)", section, k))
				}
			}
		}
	}
	return violations
}

func isZeroHostPort(v any) bool {
	switch n := v.(type) {
	case nil:
		return true
	case float64:
		return n == 0
	case float32:
		return n == 0
	case int:
		return n == 0
	case int32:
		return n == 0
	case int64:
		return n == 0
	case uint64:
		return n == 0
	case string:
		return n == "0"
	default:
		return false
	}
}

func copyLabels(m map[string]string) map[string]string {
	out := make(map[string]string, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// DefaultDenyNetworkPolicy 构造默认拒绝入站与出站的 NetworkPolicy：
// PolicyTypes=["Ingress","Egress"]，Ingress 与 Egress 均为非 nil 空切片（语义为显式空数组 [] = 全拒绝）。
// 注意：types.go 的 Ingress/Egress 带 json omitempty，直接 json.Marshal(struct) 会吞掉空数组；
// 请使用 NetworkPolicyToRaw / MarshalNetworkPolicyJSON / k8spolicy.CreateNetworkPolicy 发送，确保线上 JSON 含 "ingress":[]。
func DefaultDenyNetworkPolicy(name string, podSelector map[string]string) *k8sclient.NetworkPolicy {
	return &k8sclient.NetworkPolicy{
		APIVersion: "networking.k8s.io/v1",
		Kind:       "NetworkPolicy",
		Metadata: k8sclient.ObjectMeta{
			Name:   name,
			Labels: map[string]string{LabelSandbox: "true"},
		},
		Spec: k8sclient.NetworkPolicySpec{
			PodSelector: k8sclient.LabelSelector{MatchLabels: copyLabels(podSelector)},
			PolicyTypes: []string{"Ingress", "Egress"},
			Ingress:     []k8sclient.NetworkPolicyRule{},
			Egress:      []k8sclient.NetworkPolicyRule{},
		},
	}
}

// PodDenyEgressNetworkPolicy 构造只拒绝出站（Egress 显式空数组全拒绝）、保留指定入站规则的 NetworkPolicy。
// PolicyTypes=["Ingress","Egress"]；ingressRules 为空时 Ingress 默认放行所有入站（[{}]，便于 supervisor 连入），
// 若显式传入空切片语义之外的规则则按传入规则设置 Ingress。Egress 恒为非 nil 空切片（deny all egress）。
func PodDenyEgressNetworkPolicy(name string, podSelector map[string]string, ingressRules ...k8sclient.NetworkPolicyRule) *k8sclient.NetworkPolicy {
	ingress := ingressRules
	if len(ingress) == 0 {
		ingress = []k8sclient.NetworkPolicyRule{{}}
	}
	return &k8sclient.NetworkPolicy{
		APIVersion: "networking.k8s.io/v1",
		Kind:       "NetworkPolicy",
		Metadata: k8sclient.ObjectMeta{
			Name:   name,
			Labels: map[string]string{LabelSandbox: "true"},
		},
		Spec: k8sclient.NetworkPolicySpec{
			PodSelector: k8sclient.LabelSelector{MatchLabels: copyLabels(podSelector)},
			PolicyTypes: []string{"Ingress", "Egress"},
			Ingress:     ingress,
			Egress:      []k8sclient.NetworkPolicyRule{},
		},
	}
}

// NetworkPolicyToRaw 转换为 JSON map，保留 Go 切片 nil 与非 nil 空切片的语义差异：
// np.Spec.Ingress != nil（包括空切片 []）→ spec["ingress"] 显式存在（空切片时为 []）；
// np.Spec.Ingress == nil → 不设置 spec["ingress"]。解决 types.go omitempty 吞掉 "ingress":[] 的问题。
func NetworkPolicyToRaw(np *k8sclient.NetworkPolicy) (map[string]any, error) {
	if np == nil {
		return nil, errors.New("k8spolicy: nil NetworkPolicy")
	}
	b, err := json.Marshal(np)
	if err != nil {
		return nil, err
	}
	m := map[string]any{}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, err
	}
	if _, ok := m["apiVersion"]; !ok {
		m["apiVersion"] = "networking.k8s.io/v1"
	}
	if _, ok := m["kind"]; !ok {
		m["kind"] = "NetworkPolicy"
	}
	spec, _ := m["spec"].(map[string]any)
	if spec == nil {
		spec = map[string]any{}
		m["spec"] = spec
	}
	if np.Spec.Ingress != nil {
		if len(np.Spec.Ingress) == 0 {
			spec["ingress"] = []any{}
		} else {
			spec["ingress"] = np.Spec.Ingress
		}
	}
	if np.Spec.Egress != nil {
		if len(np.Spec.Egress) == 0 {
			spec["egress"] = []any{}
		} else {
			spec["egress"] = np.Spec.Egress
		}
	}
	return m, nil
}

// MarshalNetworkPolicyJSON 返回保留显式 "ingress":[] / "egress":[] 的 JSON 字节串。
func MarshalNetworkPolicyJSON(np *k8sclient.NetworkPolicy) ([]byte, error) {
	m, err := NetworkPolicyToRaw(np)
	if err != nil {
		return nil, err
	}
	return json.Marshal(m)
}

// CreateNetworkPolicy 通过 CreateNetworkPolicyRaw 提交 NetworkPolicy，保证显式空 ingress/egress 数组原样到达 apiserver。
// namespace 为空时取 np.Metadata.Namespace，再空则取客户端默认 namespace。
func CreateNetworkPolicy(ctx context.Context, c *k8sclient.Client, np *k8sclient.NetworkPolicy) (*k8sclient.NetworkPolicy, error) {
	if c == nil {
		return nil, errors.New("k8spolicy: nil client")
	}
	raw, err := NetworkPolicyToRaw(np)
	if err != nil {
		return nil, err
	}
	ns := np.Metadata.Namespace
	if ns == "" {
		ns = c.Namespace()
	}
	return c.CreateNetworkPolicyRaw(ctx, ns, raw)
}
