package botapi

import "github.com/anthropic/claude-go/pkg/botcontract"

// observeActionMetrics 在非幂等命中的动作真正执行后记录 Prometheus 指标。
// s.metrics 的各方法对 nil 接收者安全。
func (s *Server) observeActionMetrics(kind string, res botcontract.ActionResponse) {
	resultLabel := "failed"
	switch {
	case res.RequiresConfirm:
		resultLabel = "confirm"
	case res.OK:
		resultLabel = "ok"
	}
	s.metrics.IncAction(kind, resultLabel)

	if res.RequiresConfirm {
		// 第一步仅签发确认令牌，尚未产生状态变更，不计 items/runs。
		return
	}
	if kind == "dispatch" && res.OK {
		s.metrics.IncRun("queued")
	}
	for _, it := range res.Items {
		if it.Kind != "" && it.State != "" {
			s.metrics.IncItem(it.Kind, it.State)
		}
	}
}
