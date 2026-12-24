package k8sshell

import (
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
)

// 指标纪律（与 webapp 面板和外层 Service 对账，绝不双计）：
// - 不发 sandbox_run_count / sandbox_acquire_count / sandbox_setup_ms / sandbox_exec_overhead_ms /
//   sandbox_release_ack_ms：这些由外层 Service.managedInstance 统一发（我们保证 Instance 实现
//   Status() sandbox.InstanceStatus 返回正确 AcquirePath，且只写 CommandResult.ExecOverheadMs 字段）。
// - 不发 sandbox_dynamic_volume_hostmount_ms（未做 Dynamic Node Local Ephemeral Volumes HostMounted 实测）。
// - 不发 sandbox_removed_evicted_unarchived_count / sandbox_atomic_swap_count：绝不使用原子替换动态容器、
//   绝不在未归档时淘汰容器（先归档再删容器，删前必有状态确认），正常路径恒 0 不发。

type metricPoint struct {
	name   string
	value  float64
	labels map[string]string
}

func emitMetricPoints(pts []metricPoint) {
	for _, p := range pts {
		sandbox.RecordSandboxMetric(p.name, p.value, p.labels)
	}
}

func msDuration(d time.Duration) float64 {
	return float64(d.Microseconds()) / 1000.0
}

func (d *Driver) putMetric(op string, elapsedMs float64) {
	sandbox.RecordSandboxMetric(metrics.MSandboxShellPutMs, elapsedMs, map[string]string{
		"runtime": DriverName, "driver": DriverName, "op": op,
	})
}

func (d *Driver) readyMetric(ms float64) {
	sandbox.RecordSandboxMetric(metrics.MSandboxShellContainerReadyMs, ms, map[string]string{
		"runtime": DriverName, "driver": DriverName,
	})
}

func (d *Driver) supervisorRTTMetric(rttMs float64) {
	sandbox.RecordSandboxMetric(metrics.MSandboxSupervisorRttMs, rttMs, map[string]string{
		"runtime": DriverName,
	})
}

func (d *Driver) cleanupFailedMetric(reason string) {
	sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
		"runtime": DriverName, "driver": DriverName, "reason": reason,
	})
}

// slotRecyclableMetric 上报 sandbox_slot_recyclable_ms。
// 口径（统一语义）：从 Release 请求开始（fence 起点）到槽位确认可回收（或按策略退役整壳完成回收）的毫秒数。
//   - outcome="ok"：槽位清理与日志归档完成、壳健康回到 idle_clean，可立即被同桶新租约领取。
//   - outcome="retired"：槽位按策略（超时/OOM/超龄/OnDemand 或清理异常）随整壳退役删除完成回收。
//   - outcome="timeout"：槽位清尾（如等待旧容器 status 消失）超时后转整壳退役销毁。
func (d *Driver) slotRecyclableMetric(ms float64, outcome string) {
	sandbox.RecordSandboxMetric(metrics.MSandboxSlotRecyclableMs, ms, map[string]string{
		"runtime": DriverName, "driver": DriverName, "outcome": outcome,
	})
}

// poolGaugePointsLocked 生成桶内 5 种 state 的当前精确计数 gauge（调用方需持 d.mu，锁外发送）。
func (d *Driver) poolGaugePointsLocked(b *bucket) []metricPoint {
	counts := map[string]int{}
	for _, st := range allShellStates {
		counts[st] = 0
	}
	for _, sh := range b.shells {
		if _, ok := counts[sh.state]; ok {
			counts[sh.state]++
		}
	}
	pts := make([]metricPoint, 0, len(allShellStates))
	for _, st := range allShellStates {
		pts = append(pts, metricPoint{
			name:  metrics.MSandboxPoolShells,
			value: float64(counts[st]),
			labels: map[string]string{
				"runtime": DriverName,
				"pool":    b.short,
				"state":   st,
			},
		})
	}
	return pts
}
