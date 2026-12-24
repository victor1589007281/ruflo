package k8spod

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/metrics"
	"github.com/anthropic/claude-go/pkg/sandbox"
)

// Exec runs a single command in a freshly created one-shot Pod and reliably cleans it up afterwards.
func (in *instance) Exec(ctx context.Context, spec sandbox.CommandSpec) (res *sandbox.CommandResult, err error) {
	execStart := time.Now()
	st := in.st
	res = &sandbox.CommandResult{
		ID:             spec.ID,
		Runtime:        driverName,
		DriverName:     driverName,
		IsolationClass: string(sandbox.IsolationContainer),
		Purpose:        spec.Purpose,
		Cwd:            spec.Cwd,
		Args:           append([]string(nil), spec.Args...),
		TrustDomain:    firstNonEmptyStr(spec.TrustDomain, st.lease.TrustDomain),
		AcquirePath:    sandbox.AcquireNewPod,
		ExitCode:       -1,
	}

	st.mu.Lock()
	released := st.released
	st.lastUsedAt = execStart
	st.mu.Unlock()
	if released {
		res.FailureKind = sandbox.FailureLeaseFenced
		res.Err = fmt.Errorf("%w: k8s-pod instance %s released", sandbox.ErrLeaseFenced, st.instanceID)
		res.RuntimeDetail = "instance lease already released (epoch fenced)"
		res.Duration = time.Since(execStart)
		return res, res.Err
	}

	res, err = in.execOnce(ctx, spec, res)
	if res.Duration <= 0 {
		res.Duration = time.Since(execStart)
	}
	if err == nil && res.Err != nil {
		err = res.Err
	}
	return res, err
}

func (in *instance) execOnce(ctx context.Context, spec sandbox.CommandSpec, res *sandbox.CommandResult) (outRes *sandbox.CommandResult, outErr error) {
	outRes = res
	d := in.d
	client := d.cfg.Client
	ns := d.namespace
	st := in.st

	if len(spec.Args) == 0 {
		return in.fail(outRes, sandbox.FailureSetup, "empty command args (spec.Args required)", nil)
	}
	image, imgErr := resolveImage(d, spec, st.acq.AcquireSpec)
	if imgErr != nil {
		return in.fail(outRes, sandbox.FailureAdmissionDenied, imgErr.Error(), imgErr)
	}
	timeout := spec.Limits.Timeout
	if timeout <= 0 {
		timeout = st.acq.Resources.Timeout
	}
	if timeout <= 0 {
		timeout = d.cfg.DefaultTimeout
	}
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	outputMax := spec.Limits.OutputMaxBytes
	if outputMax <= 0 {
		outputMax = st.acq.Resources.OutputMaxBytes
	}
	if outputMax <= 0 {
		outputMax = d.cfg.OutputMaxBytes
	}
	previewMax := spec.Limits.PreviewMaxBytes
	if previewMax <= 0 {
		previewMax = d.cfg.PreviewMaxBytes
	}
	logMax := spec.Limits.LogMaxBytes
	if logMax <= 0 {
		logMax = d.cfg.LogMaxBytes
	}
	ws, wsErr := resolveWorkspace(d, st.acq.AcquireSpec)
	if wsErr != nil {
		return in.fail(outRes, sandbox.FailureSetup, wsErr.Error(), wsErr)
	}
	cwd := firstNonEmptyStr(spec.Cwd, st.acq.Cwd)
	workingDir := containerWorkingDir(cwd, st.acq.Workspace.Mode, ws.mountPath)

	podName := "cg-pod-" + randomHex(10)
	npName := ""
	npCreated := false
	podAttempted := false
	grace := int64(5)
	var cleanupNotes []string

	// Track active pod for Release/Destroy; unregister and clean up in a single LIFO-ordered defer.
	st.mu.Lock()
	st.active[podName] = ""
	st.lastPod = podName
	st.phase = "Running"
	st.mu.Unlock()

	defer func() {
		cctx, ccancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer ccancel()
		if npCreated && npName != "" {
			if err := client.DeleteNetworkPolicy(cctx, ns, npName); err != nil && !isNotFound(err) {
				sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
					"runtime": driverName, "driver": driverName, "reason": "delete_failed",
				})
				cleanupNotes = append(cleanupNotes, "delete networkpolicy failed: "+truncateStr(err.Error(), 200))
			}
		}
		if podAttempted {
			if err := client.DeletePod(cctx, ns, podName, &grace); err != nil && !isNotFound(err) {
				sandbox.RecordSandboxMetric(metrics.MSandboxCleanupFailedCount, 1, map[string]string{
					"runtime": driverName, "driver": driverName, "reason": "delete_failed",
				})
				cleanupNotes = append(cleanupNotes, "delete pod failed: "+truncateStr(err.Error(), 200))
			}
		}

		st.mu.Lock()
		delete(st.active, podName)
		st.lastUsedAt = time.Now()
		if st.released {
			st.phase = "Terminated"
		} else if st.phase == "Running" {
			st.phase = "Active"
		}
		st.mu.Unlock()

		if len(cleanupNotes) > 0 && outRes != nil {
			note := "cleanup_warning=" + strings.Join(cleanupNotes, "; ")
			outRes.RuntimeDetail = joinNonEmpty(outRes.RuntimeDetail, note)
		}
	}()

	netDisabled := sandbox.EffectiveNetworkDisabled(d.cfg.NetworkDisabled, spec.NetworkMode, spec.NetworkDisabled)
	if netDisabled {
		npName = npNameFor(podName)
		st.mu.Lock()
		st.active[podName] = npName
		st.mu.Unlock()
		np := buildDenyAllNetworkPolicy(ns, npName, podName)
		if _, err := client.CreateNetworkPolicy(ctx, ns, np); err != nil {
			res.RuntimeDetail = "create deny-all networkpolicy failed: " + truncateStr(err.Error(), 300)
			kind := sandbox.FailureSetup
			if isForbidden(err) {
				kind = sandbox.FailureAdmissionDenied
			}
			return in.fail(outRes, kind, res.RuntimeDetail, err)
		}
		npCreated = true
	}

	podObj := buildPodObject(ns, podName, st.instanceID, st.lease.ID, image, workingDir, spec, st.acq.AcquireSpec, d.cfg, ws, timeout)
	tCreate := time.Now()
	podAttempted = true
	createdPod, cerr := client.CreatePod(ctx, ns, podObj)
	if cerr != nil {
		kind := sandbox.FailureSetup
		if isForbidden(cerr) {
			kind = sandbox.FailureAdmissionDenied
		}
		res.RuntimeDetail = "create pod failed: " + truncateStr(cerr.Error(), 400)
		return in.fail(outRes, kind, res.RuntimeDetail, cerr)
	}

	pr, timing := d.pollUntilDone(ctx, ns, podName, tCreate, timeout, createdPod)
	// Emit timing metrics once per Exec for whatever was actually measured (never fabricate).
	timing.emit()

	// Read bounded merged stdout+stderr logs from kubelet via /log.
	logNote := ""
	exceededOutput := false
	if pr.term != nil || pr.hasRunning || pr.phase == "Succeeded" || pr.phase == "Failed" {
		logOut, exOut, note := in.readBoundedLogs(ns, podName, ctx, outputMax, previewMax, logMax)
		res.StdoutPreview = logOut
		res.CombinedPreview = logOut
		res.StderrPreview = "" // K8s /log merges stdout+stderr; never fabricate a split stderr.
		res.OutputTruncated = exOut
		exceededOutput = exOut
		logNote = note
	}

	detailParts := []string{
		"pod=" + podName + " container=" + containerName,
		"logs=k8s-merged-stdout-stderr",
	}
	if timing.hasPull && timing.pullMs > 0 {
		detailParts = append(detailParts, fmt.Sprintf("image_pull_ms=%.0f(cold=%s,basis=%s)", timing.pullMs, timing.cold, timing.pullBasis))
	}
	if logNote != "" {
		detailParts = append(detailParts, logNote)
	}

	// If container terminated, its exit code is ground truth.
	if pr.term != nil {
		res.ExitCode = int(pr.term.ExitCode)
	} else {
		res.ExitCode = -1
	}

	// Failure classification priority: OutputLimit > Timeout/Setup/Admission/NodeCapacity > OOM > ProcessFailed.
	switch {
	case exceededOutput:
		res.FailureKind = sandbox.FailureOutputLimit
		res.Err = fmt.Errorf("%s: output exceeded %d bytes", sandbox.FailureOutputLimit, outputMax)
	case pr.unschedulable:
		res.FailureKind = sandbox.FailureNodeCapacity
		res.ExitCode = -1
		msg := firstNonEmptyStr(pr.unschedMsg, "pod scheduling failed: Unschedulable")
		res.Err = fmt.Errorf("%s: %s", sandbox.FailureNodeCapacity, truncateStr(msg, 256))
		detailParts = append(detailParts, "unschedulable="+truncateStr(msg, 200))
	case pr.canceled:
		if pr.hasRunning {
			res.FailureKind = sandbox.FailureTimeout
		} else {
			res.FailureKind = sandbox.FailureSetup
		}
		res.ExitCode = -1
		cause := ctx.Err()
		if cause == nil {
			cause = context.Canceled
		}
		res.Err = fmt.Errorf("k8s-pod exec context ended: %w", cause)
		detailParts = append(detailParts, "context_ended="+cause.Error())
	case pr.timedOut && pr.timeoutStage == "startup":
		res.FailureKind = sandbox.FailureSetup
		res.ExitCode = -1
		stDesc := firstNonEmptyStr(pr.waitReason, pr.phase, "pending")
		msg := truncateStr(pr.waitMsg, 160)
		res.Err = fmt.Errorf("k8s-pod startup timeout (pod did not become Running within StartupGrace, phase=%s)", pr.phase)
		detailParts = append(detailParts, "startup_timeout state="+stDesc+" "+msg)
	case pr.timedOut:
		res.FailureKind = sandbox.FailureTimeout
		if pr.term == nil {
			res.ExitCode = -1
		}
		res.Err = fmt.Errorf("%s after %s", sandbox.FailureTimeout, timeout)
		detailParts = append(detailParts, fmt.Sprintf("command timeout after %s", timeout))
	case pr.setupFailed || (pr.phase == "Failed" && pr.term == nil):
		res.FailureKind = sandbox.FailureSetup
		res.ExitCode = -1
		msg := firstNonEmptyStr(pr.setupDetail, pr.waitReason+": "+pr.waitMsg, pr.phase, "pod failed before container exit")
		res.Err = fmt.Errorf("%s: %s", sandbox.FailureSetup, truncateStr(msg, 256))
		detailParts = append(detailParts, "setup_failure="+truncateStr(msg, 200))
	case pr.term != nil && pr.term.Reason == "OOMKilled":
		res.FailureKind = sandbox.FailureOOM
		res.Err = errors.New(string(sandbox.FailureOOM))
		detailParts = append(detailParts, "oom_killed=true")
	case pr.term == nil && pr.phase == "Succeeded":
		res.FailureKind = sandbox.FailureNone
		res.ExitCode = 0
		res.Err = nil
		res.RuntimeDetail = joinNonEmpty(detailParts...)
		return outRes, nil
	case pr.term == nil:
		res.FailureKind = sandbox.FailureSetup
		res.ExitCode = -1
		res.Err = fmt.Errorf("pod finished without container terminated status (phase=%s %s)", pr.phase, pr.lastPollErr)
	default:
		// pr.term != nil and exit code classification
		if pr.term.ExitCode != 0 {
			res.FailureKind = sandbox.FailureProcessFailed
			res.Err = fmt.Errorf("exit code %d", res.ExitCode)
		} else {
			res.FailureKind = sandbox.FailureNone
			res.ExitCode = 0
			res.Err = nil
		}
	}
	res.RuntimeDetail = truncateStr(joinNonEmpty(detailParts...), 1500)
	if res.Failed() {
		return outRes, res.Err
	}
	return outRes, nil
}

// fail builds a non-nil failure result and its error. execOnce's cleanup defer still runs for resources created so far.
func (in *instance) fail(res *sandbox.CommandResult, kind sandbox.FailureKind, detail string, cause error) (*sandbox.CommandResult, error) {
	res.FailureKind = kind
	res.ExitCode = -1
	if cause != nil {
		res.Err = fmt.Errorf("%s: %w", kind, cause)
	} else {
		res.Err = fmt.Errorf("%s: %s", kind, detail)
	}
	if res.RuntimeDetail == "" {
		res.RuntimeDetail = truncateStr(detail, 400)
	}
	return res, res.Err
}

func (in *instance) readBoundedLogs(ns, podName string, ctx context.Context, outputMax int64, previewMax int, logMax int64) (preview string, exceededOutput bool, note string) {
	client := in.d.cfg.Client
	base := ctx
	if base == nil || base.Err() != nil {
		base = context.Background()
	}
	lctx, cancel := context.WithTimeout(base, 10*time.Second)
	defer cancel()

	raw, err := client.PodLog(lctx, ns, podName, containerName, nil)
	if err != nil && (statusCodeOf(err) == 400 || statusCodeOf(err) == 409) {
		// Container may have just finished and kubelet log endpoint briefly returns 409/400: retry once.
		t := time.NewTimer(100 * time.Millisecond)
		select {
		case <-lctx.Done():
			t.Stop()
		case <-t.C:
			raw, err = client.PodLog(lctx, ns, podName, containerName, nil)
		}
	}
	if err != nil {
		code := statusCodeOf(err)
		if code == 400 || code == 409 {
			return "", false, "pod log not ready (status " + fmt.Sprint(code) + ")"
		}
		return "", false, "pod log read failed: " + truncateStr(err.Error(), 160)
	}
	rawLen := int64(len(raw))
	exceededOutput = outputMax > 0 && rawLen > outputMax
	body := raw
	logCapped := logMax > 0 && rawLen > logMax
	if logCapped {
		body = body[:logMax]
	}
	if previewMax > 0 && len(body) > previewMax {
		body = body[:previewMax]
	}
	if exceededOutput {
		return body, true, fmt.Sprintf("log bytes=%d exceeded OutputMaxBytes=%d", rawLen, outputMax)
	}
	if logCapped {
		return body, false, fmt.Sprintf("log capped at LogMaxBytes=%d (total %d bytes)", logMax, rawLen)
	}
	return body, false, ""
}

func fatalContainerWaitingReason(reason string) bool {
	switch reason {
	case "ErrImagePull", "ImagePullBackOff", "InvalidImageName", "CreateContainerConfigError", "CreateContainerError", "RunContainerError", "CrashLoopBackOff":
		return true
	default:
		return false
	}
}

func minDuration(a, b time.Duration) time.Duration {
	if a < b {
		return a
	}
	return b
}

func maxDuration(a, b time.Duration) time.Duration {
	if a > b {
		return a
	}
	return b
}
