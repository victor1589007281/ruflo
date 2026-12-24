package sandbox

import (
	"fmt"
	"strings"
)

// Capabilities 后端能力声明（路由硬过滤依据，必须与实现真实一致）。
type Capabilities struct {
	IsolationClass            IsolationClass `json:"isolationClass"`
	CleanInstancePool         bool           `json:"cleanInstancePool"`
	PooledShells              bool           `json:"pooledShells"`
	ShellTrustScope           string         `json:"shellTrustScope,omitempty"` // none|per-trust-domain|per-tenant
	SessionReuse              bool           `json:"sessionReuse"`
	PersistentRootfsInSession bool           `json:"persistentRootfsInSession"`
	Pause                     bool           `json:"pause"`
	FileAPI                   bool           `json:"fileAPI"`
	ExecTransport             string         `json:"execTransport"` // local|agent-stream|k8s-pod-exec
	WorkspaceModes            []string       `json:"workspaceModes"`
	NetworkModes              []string       `json:"networkModes"` // inherit|none|egress-proxy
	K8SDynamicContainers      bool           `json:"k8sDynamicContainers"`
	K8SDynamicVolumes         bool           `json:"k8sDynamicVolumes"`
	K8SNetworkIsolatedPods    bool           `json:"k8sNetworkIsolatedPods"`
	K8SPerPodPIDLimit         bool           `json:"k8sPerPodPIDLimit"`
	RuntimeClasses            []string       `json:"runtimeClasses,omitempty"`
	CanMemory                 bool           `json:"canMemory"`
	CanCPU                    bool           `json:"canCPU"`
	CanPids                   bool           `json:"canPids"`
}

// IsolationRank 隔离等级序（数值越大隔离越强；空串 -1 表示未指定下限）。
func IsolationRank(c IsolationClass) int {
	switch IsolationClass(strings.TrimSpace(string(c))) {
	case IsolationProcess:
		return 0
	case IsolationCgroup:
		return 1
	case IsolationContainer:
		return 2
	case IsolationSandboxedKernel:
		return 3
	case IsolationMicroVM:
		return 4
	default:
		return -1
	}
}

// EffectiveNetworkDisabled 计算三态网络请求叠加配置默认后的实际禁网语义。
// 显式 NetworkAllowed 可覆盖默认禁网；显式 NetworkDisabled 总是禁网；NetworkInherit 走旧 bool + 配置默认。
func EffectiveNetworkDisabled(cfgDefault bool, mode NetworkMode, legacyBool bool) bool {
	switch mode {
	case NetworkAllowed:
		return false
	case NetworkDisabled:
		return true
	default:
		return cfgDefault || legacyBool
	}
}

// NetworkPolicyLabel 返回用于指标 label 的有效网络策略标签（低基数：none / allow）。
func NetworkPolicyLabel(cfgDefault bool, mode NetworkMode, legacyBool bool) string {
	if EffectiveNetworkDisabled(cfgDefault, mode, legacyBool) {
		return "none"
	}
	return "allow"
}

func hasString(items []string, want string) bool {
	for _, it := range items {
		if it == want {
			return true
		}
	}
	return false
}

// CheckCapability 能力硬过滤：任何不满足的硬约束返回包装 ErrCapabilityMissing 的错误。
// MinIsolation 是不可被回退开关绕过的显式硬下限；旧 RequireIsolation 的映射由 NormalizeAcquireSpec 处理。
func CheckCapability(acq AcquireSpec, caps Capabilities, cfgNetDisabledDefault bool) error {
	if acq.MinIsolation != "" && IsolationRank(caps.IsolationClass) < IsolationRank(acq.MinIsolation) {
		return fmt.Errorf("%w: driver isolation %q below required %q", ErrCapabilityMissing, caps.IsolationClass, acq.MinIsolation)
	}
	if caps.IsolationClass == "" || IsolationRank(caps.IsolationClass) < 0 {
		return fmt.Errorf("%w: driver declared invalid isolationClass %q", ErrCapabilityMissing, caps.IsolationClass)
	}
	if caps.PooledShells {
		switch caps.ShellTrustScope {
		case "per-trust-domain", "per-tenant":
		default:
			return fmt.Errorf("%w: pooled shells must declare per-trust-domain or per-tenant scope, got %q", ErrCapabilityMissing, caps.ShellTrustScope)
		}
		if acq.TrustDomain == "" {
			return fmt.Errorf("%w: pooled shells require non-empty TrustDomain", ErrCapabilityMissing)
		}
	}
	if acq.PoolMode == PoolRequireWarm && !caps.PooledShells && !caps.CleanInstancePool {
		return fmt.Errorf("%w: PoolMode=require-warm requires a warm pool backend", ErrCapabilityMissing)
	}
	netDisabled := EffectiveNetworkDisabled(cfgNetDisabledDefault, acq.NetworkMode, acq.NetworkDisabled)
	if netDisabled {
		if !hasString(caps.NetworkModes, "none") {
			return fmt.Errorf("%w: effective network=none unsupported by capabilities %v", ErrCapabilityMissing, caps.NetworkModes)
		}
	} else if acq.NetworkMode == NetworkAllowed {
		if !hasString(caps.NetworkModes, "inherit") && !hasString(caps.NetworkModes, "egress-proxy") {
			return fmt.Errorf("%w: explicit NetworkAllowed unsupported by capabilities %v", ErrCapabilityMissing, caps.NetworkModes)
		}
	}
	return nil
}
