package k8spod

import (
	"context"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

type podTiming struct {
	hasReady  bool
	readyMs   float64
	hasSched  bool
	schedMs   float64
	hasPull   bool
	pullMs    float64
	cold      string
	pullBasis string
}

func (t *podTiming) emit() {
	base := map[string]string{"runtime": driverName, "driver": driverName}
	if t.hasReady && t.readyMs >= 0 {
		sandbox.RecordSandboxMetric(metrics.MSandboxPodReadyMs, t.readyMs, base)
	}
	if t.hasSched && t.schedMs >= 0 {
		sandbox.RecordSandboxMetric(metrics.MSandboxPodScheduleMs, t.schedMs, base)
	}
	if t.hasPull && t.pullMs > 0 {
		lbl := map[string]string{
			"runtime": driverName,
			"driver":  driverName,
			"cold":    firstNonEmptyStr(t.cold, "true"),
			"basis":   firstNonEmptyStr(t.pullBasis, "events"),
		}
		sandbox.RecordSandboxMetric(metrics.MSandboxImagePullMs, t.pullMs, lbl)
	}
}

type pollOutcome struct {
	createdAt            time.Time
	scheduledAt          time.Time
	hasSched             bool
	runningAt            time.Time
	hasRunning           bool
	term                 *k8sclient.TerminatedState
	phase                string
	sawContainerCreating bool
	waitReason           string
	waitMsg              string
	unschedulable        bool
	unschedMsg           string
	timedOut             bool
	timeoutStage         string // "startup" | "exec"
	canceled             bool
	setupFailed          bool
	setupDetail          string
	lastPollErr          string
}

func (d *Driver) pollUntilDone(ctx context.Context, ns, podName string, tCreate time.Time, timeout time.Duration, createdPod *k8sclient.Pod) (*pollOutcome, *podTiming) {
	interval := d.cfg.PollInterval
	if interval <= 0 {
		interval = 50 * time.Millisecond
	}
	startupGrace := d.cfg.StartupGrace
	if startupGrace <= 0 {
		startupGrace = 90 * time.Second
	}

	pr := &pollOutcome{createdAt: tCreate}
	createdSet := false
	if createdPod != nil && !createdPod.Metadata.CreationTimestamp.IsZero() {
		pr.createdAt = createdPod.Metadata.CreationTimestamp
		createdSet = true
	}
	stage := "startup"
	deadline := time.Now().Add(startupGrace)
	var graceUntil time.Time
	terminalPhaseGrace := maxDuration(5*interval, 250*time.Millisecond)
	timing := &podTiming{}

loop:
	for {
		now := time.Now()
		if !now.Before(deadline) {
			pr.timedOut = true
			pr.timeoutStage = stage
			break
		}
		if !graceUntil.IsZero() && !now.Before(graceUntil) {
			if pr.phase == "Failed" {
				pr.setupFailed = true
				pr.setupDetail = firstNonEmptyStr(pr.setupDetail, "pod phase Failed before container terminated status")
			}
			break
		}

		// Wait for next tick (respecting deadline, terminal grace, and parent ctx cancellation).
		waitDur := interval
		for _, lim := range []time.Time{deadline, graceUntil} {
			if !lim.IsZero() {
				if rem := time.Until(lim); rem < waitDur {
					waitDur = rem
				}
			}
		}
		if waitDur < 0 {
			waitDur = 0
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-ctx.Done():
			timer.Stop()
			pr.canceled = true
			break loop
		case <-timer.C:
		}

		// Use a bounded per-call ctx so a slow API server cannot push us far past the timeout.
		callTO := minDuration(10*time.Second, time.Until(deadline))
		if !graceUntil.IsZero() {
			if rem := time.Until(graceUntil); rem < callTO && rem > 0 {
				callTO = rem
			}
		}
		if callTO < 20*time.Millisecond {
			callTO = 20 * time.Millisecond
		}
		gctx, gcancel := context.WithTimeout(ctx, callTO)
		pod, err := d.cfg.Client.GetPod(gctx, ns, podName)
		gcancel()
		if err != nil {
			if ctx.Err() != nil {
				pr.canceled = true
				break
			}
			if isForbidden(err) {
				pr.setupFailed = true
				pr.setupDetail = "GetPod forbidden: " + truncateStr(err.Error(), 200)
				break
			}
			pr.lastPollErr = truncateStr(err.Error(), 120)
			continue
		}
		if pod == nil {
			continue
		}
		if !createdSet && !pod.Metadata.CreationTimestamp.IsZero() {
			pr.createdAt = pod.Metadata.CreationTimestamp
			createdSet = true
		}
		pr.phase = pod.Status.Phase
		for _, c := range pod.Status.Conditions {
			if c.Type != "PodScheduled" {
				continue
			}
			if c.Status == "False" && c.Reason == "Unschedulable" {
				pr.unschedulable = true
				pr.unschedMsg = firstNonEmptyStr(c.Message, "PodScheduled=False Reason=Unschedulable")
			}
			if c.Status == "True" && !pr.hasSched {
				pr.hasSched = true
				if !c.LastTransitionTime.IsZero() {
					pr.scheduledAt = c.LastTransitionTime
				} else {
					pr.scheduledAt = time.Now()
				}
			}
		}
		if pr.unschedulable {
			break // fail fast on Unschedulable rather than waiting for StartupGrace
		}

		var cs *k8sclient.ContainerStatus
		for i := range pod.Status.ContainerStatuses {
			if pod.Status.ContainerStatuses[i].Name == containerName {
				cs = &pod.Status.ContainerStatuses[i]
				break
			}
		}
		if cs != nil {
			switch {
			case cs.State.Terminated != nil:
				term := *cs.State.Terminated
				pr.term = &term
				if !pr.hasRunning && !term.StartedAt.IsZero() {
					pr.hasRunning = true
					pr.runningAt = term.StartedAt
				}
				break loop
			case cs.State.Running != nil:
				if !pr.hasRunning {
					pr.hasRunning = true
					pr.runningAt = cs.State.Running.StartedAt
					if pr.runningAt.IsZero() {
						pr.runningAt = time.Now()
					}
				}
				if stage == "startup" {
					// Command timeout clock starts once the container is Running (image pull/schedule does not eat it).
					stage = "exec"
					deadline = time.Now().Add(timeout)
					graceUntil = time.Time{}
				}
			case cs.State.Waiting != nil:
				pr.sawContainerCreating = true
				pr.waitReason = cs.State.Waiting.Reason
				pr.waitMsg = cs.State.Waiting.Message
				if fatalContainerWaitingReason(pr.waitReason) {
					pr.setupFailed = true
					pr.setupDetail = pr.waitReason + ": " + truncateStr(pr.waitMsg, 200)
					break loop
				}
			}
		}
		if pr.term == nil && (pod.Status.Phase == "Succeeded" || pod.Status.Phase == "Failed") {
			// Container status lags pod phase occasionally: allow a brief bounded grace for Terminated to appear.
			if graceUntil.IsZero() {
				graceUntil = time.Now().Add(terminalPhaseGrace)
				if graceUntil.After(deadline) {
					graceUntil = deadline
				}
			}
		}
	}

	// Compute timing metrics from measured timestamps only.
	if pr.hasSched {
		ms := pr.scheduledAt.Sub(pr.createdAt).Milliseconds()
		if ms < 0 {
			ms = 0
		}
		timing.hasSched = true
		timing.schedMs = float64(ms)
	}
	if pr.hasRunning {
		startedAt := pr.runningAt
		if startedAt.IsZero() && pr.term != nil {
			startedAt = pr.term.StartedAt
		}
		if !startedAt.IsZero() {
			ms := startedAt.Sub(pr.createdAt).Milliseconds()
			if ms < 0 {
				ms = 0
			}
			timing.hasReady = true
			timing.readyMs = float64(ms)
		}
	}
	if pr.hasRunning || pr.sawContainerCreating {
		d.fillImagePullMetric(podName, pr, timing)
	}
	return pr, timing
}

func (d *Driver) fillImagePullMetric(podName string, pr *pollOutcome, timing *podTiming) {
	d.eventsMu.Lock()
	off := d.eventsOff
	d.eventsMu.Unlock()
	cold := coldLabelEstimate(pr)
	if !off {
		ectx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		evs, err := d.cfg.Client.ListPodEvents(ectx, d.namespace, podName)
		cancel()
		if err != nil {
			if isForbidden(err) {
				d.eventsMu.Lock()
				d.eventsOff = true
				d.eventsMu.Unlock()
			}
			// Events RBAC unavailable or API failed: degrade (skip image_pull inference), never fail the run.
			return
		}
		cold = parsePullEvents(evs, cold)
		// Exact event-based duration when both Pulling and Pulled timestamps exist and are strictly ordered.
		var pullStart, pulledAt time.Time
		hasPulling, hasPulled := false, false
		for _, ev := range evs {
			switch ev.Reason {
			case "Pulling":
				ts := ev.LastTimestamp
				if ts.IsZero() {
					ts = ev.FirstTimestamp
				}
				if !ts.IsZero() && (!hasPulling || ts.Before(pullStart)) {
					pullStart = ts
					hasPulling = true
				}
			case "Pulled":
				ts := ev.LastTimestamp
				if ts.IsZero() {
					ts = ev.FirstTimestamp
				}
				if !ts.IsZero() && (!hasPulled || ts.After(pulledAt)) {
					pulledAt = ts
					hasPulled = true
				}
			}
		}
		if hasPulled && hasPulling && !pulledAt.IsZero() && !pullStart.IsZero() {
			ms := pulledAt.Sub(pullStart).Milliseconds()
			if ms > 0 {
				timing.hasPull = true
				timing.pullMs = float64(ms)
				timing.cold = cold
				timing.pullBasis = "events"
				return
			}
		}
	}
	// Lifecycle approximation: no Pulling event (or events unavailable) but image was pulled (cold=true).
	if cold == "true" && pr.hasRunning && pr.hasSched {
		ms := pr.runningAt.Sub(pr.scheduledAt).Milliseconds()
		if ms > 0 {
			timing.hasPull = true
			timing.pullMs = float64(ms)
			timing.cold = cold
			timing.pullBasis = "pod-lifecycle"
		}
	}
}

func parsePullEvents(evs []k8sclient.Event, fallbackCold string) string {
	hasPulling, hasPulled := false, false
	pulledMsg := ""
	for _, ev := range evs {
		if ev.Reason == "Pulled" {
			hasPulled = true
			if ev.Message != "" {
				pulledMsg = ev.Message
			}
		}
		if ev.Reason == "Pulling" {
			hasPulling = true
		}
	}
	if hasPulled {
		if strings.Contains(strings.ToLower(pulledMsg), "already present") {
			return "false"
		}
		return "true"
	}
	if hasPulling {
		return "true"
	}
	return fallbackCold
}

func coldLabelEstimate(pr *pollOutcome) string {
	if pr.sawContainerCreating {
		return "true"
	}
	return "false"
}
