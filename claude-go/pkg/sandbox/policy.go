package sandbox

import (
	"sort"
	"strings"
	"time"
)

// NormalizeAcquireSpec 补齐 AcquireSpec 默认项（不修改调用方原值）。
func NormalizeAcquireSpec(acq AcquireSpec, cfg ServiceConfig) AcquireSpec {
	if acq.TrustDomain == "" {
		if acq.Purpose == "team-verification" {
			acq.TrustDomain = TrustDomainTeam
		} else {
			acq.TrustDomain = TrustDomainInternal
		}
	}
	if acq.PoolMode == "" {
		acq.PoolMode = PoolAuto
	}
	// 旧 RequireIsolation 映射为 cgroup 级下限（native-cgroupv2 及以上算隔离，排除裸 process），
	// 只有显式 AllowUnsafeFallback 才允许放宽该下限。
	if acq.MinIsolation == "" && acq.RequireIsolation && !acq.AllowUnsafeFallback {
		acq.MinIsolation = IsolationCgroup
	}
	if acq.LeaseTTL <= 0 {
		if cfg.DefaultLeaseTTLSeconds > 0 {
			acq.LeaseTTL = time.Duration(cfg.DefaultLeaseTTLSeconds) * time.Second
		} else {
			acq.LeaseTTL = 10 * time.Minute
		}
	}
	if acq.MaxIdleTTL <= 0 {
		if cfg.SessionIdleTTLSeconds > 0 {
			acq.MaxIdleTTL = time.Duration(cfg.SessionIdleTTLSeconds) * time.Second
		} else {
			acq.MaxIdleTTL = 60 * time.Second
		}
	}
	if acq.InstanceReuse == "" {
		acq.InstanceReuse = "lease"
	}
	return acq
}

// CandidateDriverNames 按调用方显式偏好、信任域路由表、默认驱动的顺序给出候选 Driver 名序列（去重）。
func CandidateDriverNames(acq AcquireSpec, cfg ServiceConfig, registered []string) []string {
	var out []string
	seen := map[string]bool{}
	add := func(names ...string) {
		for _, n := range names {
			n = strings.TrimSpace(n)
			if n == "" {
				continue
			}
			// 兼容别名：legacy runner 可直接写 docker / native-cgroupv2 / process，内部映射 legacy:<name>。
			if seen[n] {
				continue
			}
			seen[n] = true
			out = append(out, n)
		}
	}
	add(acq.PreferredDrivers...)
	if len(out) == 0 {
		add(cfg.ByTrustDomain[acq.TrustDomain]...)
	}
	if len(out) == 0 {
		if cfg.DefaultDriver != "" {
			add(cfg.DefaultDriver)
		} else {
			add(cfg.DefaultOrder...)
		}
	}
	if len(out) == 0 {
		add(registered...)
	}
	// 解析别名映射（registered 里存在的优先直配，否则尝试 legacy:<name>）。
	resolved := make([]string, 0, len(out))
	regSet := map[string]bool{}
	for _, r := range registered {
		regSet[r] = true
	}
	finalSeen := map[string]bool{}
	for _, n := range out {
		name := n
		if !regSet[name] && regSet["legacy:"+name] {
			name = "legacy:" + name
		}
		if !finalSeen[name] {
			finalSeen[name] = true
			resolved = append(resolved, name)
		}
	}
	return resolved
}

// DefaultRoutingByTrustDomain 返回默认按信任域的后端优先级（不指向 process；具体环境由部署覆盖）。
func DefaultRoutingByTrustDomain() map[string][]string {
	return map[string][]string{
		TrustDomainInternal:  {"k8s-pod", "docker", "native-cgroupv2"},
		TrustDomainTeam:      {"k8s-pod", "docker", "native-cgroupv2"},
		TrustDomainUntrusted: {"k8s-pod", "docker"},
	}
}

// FallbackAllowed 判断从已失败候选 fromName/fromCaps 降级到 toName/toCaps 是否被策略允许。
// 规则：同 Driver 总是允许（内部重试）；隔离等级不降的回退需 AllowFallback（或显式 AllowUnsafeFallback）；
// 隔离等级降低（例如落到 native/process）必须显式 AllowUnsafeFallback 且原请求未设不可降级的 MinIsolation。
func FallbackAllowed(fromCaps Capabilities, toCaps Capabilities, fromTried bool, acq AcquireSpec) bool {
	if !fromTried {
		return true // 第一个候选不涉及“回退”
	}
	fromRank := IsolationRank(fromCaps.IsolationClass)
	toRank := IsolationRank(toCaps.IsolationClass)
	if toRank < fromRank {
		return acq.AllowUnsafeFallback
	}
	return acq.AllowFallback || acq.AllowUnsafeFallback
}

// SortRegisteredNames 稳定排序辅助（测试与状态展示用）。
func SortRegisteredNames(names []string) []string {
	cp := append([]string(nil), names...)
	sort.Strings(cp)
	return cp
}

func acquireErrorKind(err error) FailureKind {
	if err == nil {
		return FailureNone
	}
	s := err.Error()
	switch {
	case containsAny(s, string(FailurePoolExhausted), ErrPoolExhausted.Error()):
		return FailurePoolExhausted
	case containsAny(s, string(FailureNodeCapacity)):
		return FailureNodeCapacity
	case containsAny(s, string(FailureAdmissionDenied), "Forbidden", "422"):
		return FailureAdmissionDenied
	case containsAny(s, ErrLeaseFenced.Error(), string(FailureLeaseFenced)):
		return FailureLeaseFenced
	case containsAny(s, ErrCapabilityMissing.Error(), string(FailureIsolationUnsupported)):
		return FailureIsolationUnsupported
	default:
		return FailureRuntime
	}
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if sub != "" && strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
