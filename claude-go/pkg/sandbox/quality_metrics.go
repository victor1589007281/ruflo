package sandbox

import (
	"strings"

	"github.com/anthropic/claude-go/pkg/metrics"
)

// RecordSandboxMetric 是子 Driver 包写入统一沙箱指标 JSONL（与可选 Prom）的唯一入口。
// labels 会被复制后传入采集器，调用方可在调用后安全复用 map；绝不写入 token 或高基数值。
func RecordSandboxMetric(name string, value float64, labels map[string]string) {
	c := MetricsCollector()
	if c == nil || name == "" {
		return
	}
	cp := make(map[string]string, len(labels))
	for k, v := range labels {
		if k != "" {
			cp[k] = v
		}
	}
	c.RecordWithLabels("sandbox", name, value, cp)
}

// IsolationClassForRuntime 为指标标签推导后端的隔离等级（与 Capabilities 声明保持一致）。
func IsolationClassForRuntime(runtime string) string {
	switch strings.TrimPrefix(runtime, "legacy:") {
	case "native-cgroupv2", "native":
		return string(IsolationCgroup)
	case "docker", "k8s", "k8s-pod":
		return string(IsolationContainer)
	case "k8s-dynamic-shell":
		return string(IsolationContainer)
	case "microvm":
		return string(IsolationMicroVM)
	case "process-unsafe", "process":
		return string(IsolationProcess)
	default:
		return string(IsolationContainer)
	}
}

// recordServiceRunMetrics 在 managedInstance 路径统一记录一次运行指标与 setup/开销补充指标。
// 注意：底层 Runner.Run 内部不重复调用 recordRunMetrics，因此此处只记一次，无双计。
func recordServiceRunMetrics(spec CommandSpec, result *CommandResult, acq AcquireSpec, caps Capabilities, netDisabledDefault bool) {
	recordRunMetrics(spec, result)

	if result.SetupDuration > 0 || result.AcquirePath != AcquireLegacy {
		RecordSandboxMetric(metrics.MSandboxSetupMs, float64(result.SetupDuration.Milliseconds()), map[string]string{
			"runtime":         result.Runtime,
			"driver":          result.DriverName,
			"acquire_path":    result.AcquirePath,
			"purpose":         firstNonEmpty(spec.Purpose, result.Purpose, "command"),
			"isolation_class": result.IsolationClass,
			"pool_hit":        boolLabel(result.AcquirePath == AcquirePoolHit),
		})
	}
	if result.ExecOverheadMs > 0 {
		RecordSandboxMetric(metrics.MSandboxExecOverheadMs, result.ExecOverheadMs, map[string]string{
			"runtime":   result.Runtime,
			"transport": firstNonEmpty(caps.ExecTransport, "unknown"),
		})
	}
}

func boolLabel(v bool) string {
	if v {
		return "true"
	}
	return "false"
}
