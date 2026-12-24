//go:build linux

package microvm

import (
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
)

// 指标纪律（与外层 Service.managedInstance 对齐，绝不双计）：
// - 不发 sandbox_run_count / sandbox_duration_ms / sandbox_acquire_count / sandbox_setup_ms /
//   sandbox_exec_overhead_ms / sandbox_release_ack_ms / sandbox_active_count：全部由 managedInstance 统一发。
// - Driver 只发 microvm 专属三项 + 池水位五态 gauge + 槽位回收 + 清理失败计数（+ supervisor RTT）。

const poolLabelDefault = "default"

func emitRestoreMetric(ms float64, mode, purpose string) {
	labels := map[string]string{"runtime": DriverName, "mode": mode}
	if purpose != "" {
		labels["purpose"] = purpose
	}
	sandbox.RecordSandboxMetric(metrics.MSandboxMicroVMRestoreMs, ms, labels)
}

func emitPoolAcquireMetric(ms float64, result, purpose string) {
	labels := map[string]string{"runtime": DriverName, "result": result}
	if purpose != "" {
		labels["purpose"] = purpose
	}
	sandbox.RecordSandboxMetric(metrics.MSandboxMicroVMPoolAcquireMs, ms, labels)
}

func emitColdBootMetric(ms float64, purpose string) {
	labels := map[string]string{"runtime": DriverName}
	if purpose != "" {
		labels["purpose"] = purpose
	}
	sandbox.RecordSandboxMetric(metrics.MSandboxMicroVMColdBootMs, ms, labels)
}

func emitSupervisorRTT(rtt time.Duration) {
	sandbox.RecordSandboxMetric(metrics.MSandboxSupervisorRttMs, msFloat(rtt), map[string]string{
		"runtime": DriverName,
	})
}

func emitSlotRecyclable(ms float64, outcome string) {
	sandbox.RecordSandboxMetric(metrics.MSandboxSlotRecyclableMs, ms, map[string]string{
		"runtime": DriverName, "driver": DriverName, "outcome": outcome,
	})
}

func emitCleanupFailed(reason string) {
	sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
		"runtime": DriverName, "driver": DriverName, "reason": reason,
	})
}

func msFloat(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

var allPoolStates = []string{"idle_clean", "preparing", "active", "cleaning_slot", "retiring"}
