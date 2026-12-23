// Package botmetrics 暴露超级同事云桌面（Super Desk）的 Prometheus 指标。
//
// 所有指标统一放在 Metrics 内部自建的 *prometheus.Registry 中，供
// GET /api/bot/metrics 通过 promhttp.HandlerFor(m.Registry(), ...) 抓取；
// 若调用方传入外部 Registerer（非 nil），同一批 collector 也会注册到该 Registerer，
// 外部注册冲突（AlreadyRegisteredError）会被忽略而不会 panic。
package botmetrics

import (
	"errors"
	"strconv"

	"github.com/prometheus/client_golang/prometheus"
)

const namespace = "bot_desk"

// Metrics 持有 Super Desk 的全部 Prometheus collectors。并发安全。
type Metrics struct {
	registry *prometheus.Registry

	runsTotal         *prometheus.CounterVec
	itemsTotal        *prometheus.CounterVec
	actionsTotal      *prometheus.CounterVec
	fastPathTotal     *prometheus.CounterVec
	ambiguousTotal    prometheus.Counter
	activeRuns        prometheus.Gauge
	streamDisconnects prometheus.Counter
}

// New 创建并注册一组指标。reg 为 nil 时仅注册到内部 registry；
// reg 非 nil 时同时注册到 reg（忽略 AlreadyRegisteredError）。
func New(reg prometheus.Registerer) *Metrics {
	own := prometheus.NewRegistry()
	m := &Metrics{
		registry: own,
		runsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "runs_total",
			Help:      "Total bot desk runs by current state.",
		}, []string{"state"}),
		itemsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "items_total",
			Help:      "Total bot desk items by kind and state.",
		}, []string{"kind", "state"}),
		actionsTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "actions_total",
			Help:      "Total bot desk action requests by kind and result.",
		}, []string{"kind", "result"}),
		fastPathTotal: prometheus.NewCounterVec(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "fast_path_total",
			Help:      "Total bot desk chat fast-path checks by hit outcome.",
		}, []string{"hit"}),
		ambiguousTotal: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "ambiguous_runs_total",
			Help:      "Total bot desk runs marked ambiguous (outcome unknown).",
		}),
		activeRuns: prometheus.NewGauge(prometheus.GaugeOpts{
			Namespace: namespace,
			Name:      "active_runs",
			Help:      "Current number of active bot desk runs.",
		}),
		streamDisconnects: prometheus.NewCounter(prometheus.CounterOpts{
			Namespace: namespace,
			Name:      "stream_disconnects_total",
			Help:      "Total bot desk SSE stream disconnects.",
		}),
	}

	collectors := []prometheus.Collector{
		m.runsTotal,
		m.itemsTotal,
		m.actionsTotal,
		m.fastPathTotal,
		m.ambiguousTotal,
		m.activeRuns,
		m.streamDisconnects,
	}
	own.MustRegister(collectors...)

	if reg != nil {
		for _, c := range collectors {
			if err := reg.Register(c); err != nil {
				var already prometheus.AlreadyRegisteredError
				if errors.As(err, &already) {
					continue
				}
			}
		}
	}
	return m
}

// Registry 返回内部可被抓取的 *prometheus.Registry。
func (m *Metrics) Registry() *prometheus.Registry {
	if m == nil {
		return nil
	}
	return m.registry
}

// IncRun 记录一次指定状态的 run 计数。
func (m *Metrics) IncRun(state string) {
	if m == nil || m.runsTotal == nil {
		return
	}
	m.runsTotal.WithLabelValues(state).Inc()
}

// IncItem 记录一次指定 kind/state 的 item 计数。
func (m *Metrics) IncItem(kind, state string) {
	if m == nil || m.itemsTotal == nil {
		return
	}
	m.itemsTotal.WithLabelValues(kind, state).Inc()
}

// IncAction 记录一次指定 kind/result 的动作计数。
func (m *Metrics) IncAction(kind, result string) {
	if m == nil || m.actionsTotal == nil {
		return
	}
	m.actionsTotal.WithLabelValues(kind, result).Inc()
}

// IncFastPath 记录一次 fast-path 命中或未命中。
func (m *Metrics) IncFastPath(hit bool) {
	if m == nil || m.fastPathTotal == nil {
		return
	}
	m.fastPathTotal.WithLabelValues(strconv.FormatBool(hit)).Inc()
}

// IncAmbiguous 记录一次 run 被标记为 ambiguous。
func (m *Metrics) IncAmbiguous() {
	if m == nil || m.ambiguousTotal == nil {
		return
	}
	m.ambiguousTotal.Inc()
}

// SetActiveRuns 设置当前活跃 run 数。
func (m *Metrics) SetActiveRuns(n int) {
	if m == nil || m.activeRuns == nil {
		return
	}
	m.activeRuns.Set(float64(n))
}

// IncStreamDisconnects 记录一次 SSE 断连。
func (m *Metrics) IncStreamDisconnects() {
	if m == nil || m.streamDisconnects == nil {
		return
	}
	m.streamDisconnects.Inc()
}
