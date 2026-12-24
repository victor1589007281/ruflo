package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

func buildSandboxK8sClient(f *sandboxCLIFlags) (*k8sclient.Client, error) {
	return k8sclient.New(k8sclient.Config{
		Kubeconfig: f.kubeconfig,
		Context:    f.contextName,
		Namespace:  f.namespace,
		Timeout:    30 * time.Second,
		UserAgent:  "claude-go-sandbox-bench/1.0",
	})
}

func runSandboxBench(ctx context.Context, stateDirFlag string, f *sandboxCLIFlags) error {
	if f.iters <= 0 {
		f.iters = 20
	}
	if f.iters > 200 {
		f.iters = 200
	}
	if err := validateK8sContextForDrivers([]string{f.driver}, f.contextName); err != nil {
		return err
	}
	// bench 默认 allow 网络与禁网均可，但镜像须本地已有避免把拉镜像混入预热分布（报告同时给冷启动子样本）。
	bundle, err := buildStandaloneService(stateDirFlag, f, []string{f.driver})
	if err != nil {
		return err
	}
	// bundle.Close 幂等（sync.Once）：defer 兜底早退路径，正常路径在生成报告前显式 Close 以清理壳残留。
	defer func() {
		cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		_ = bundle.Close(cctx)
	}()
	svc := bundle.Service
	svcCfg := svc.ConfigSnapshot()
	benchStart := time.Now().UTC()

	cwd, err := resolveSandboxExecCwd(f, f.driver)
	if err != nil {
		return err
	}
	defer cleanupAutoWorkdir(f)
	var setupMs, acqMs, execWallMs, durationMs, releaseMs, e2eMs []float64
	byPath := map[string][]float64{}
	poolHitCount := 0
	okCount := 0
	errSamples := []string{}
	paths := map[string]int{}

	for i := 0; i < f.iters; i++ {
		if err := ctx.Err(); err != nil {
			break
		}
		acq := sandbox.AcquireSpec{
			TrustDomain: f.trustDomain, Purpose: firstNonEmptyStr(f.purpose, "sandbox-bench"),
			PreferredDrivers: []string{f.driver}, PoolMode: sandbox.PoolMode(f.poolMode),
			InstanceReuse: "per_command",
			Resources: sandbox.ResourceSpec{
				MemoryMB: 512, CPUMillis: 500, PidsMax: 256,
				Timeout: f.timeout, OutputMaxBytes: 4 * 1024 * 1024,
			},
		}
		spec := sandbox.CommandSpec{
			Args: []string{"sh", "-c", "echo bench-ok"}, Purpose: firstNonEmptyStr(f.purpose, "sandbox-bench"),
			Cwd: cwd, Image: f.image, TrustDomain: f.trustDomain,
			Limits: sandbox.ResourceLimits{
				Timeout: f.timeout, MemoryMaxMB: 512, OutputMaxBytes: 4 * 1024 * 1024,
				PreviewMaxBytes: 64 * 1024, LogMaxBytes: 1024 * 1024,
			},
		}
		if err := applyNetworkFlags(f.network, &spec, &acq); err != nil {
			return err
		}
		if strings.TrimPrefix(f.driver, "legacy:") == "process-unsafe" {
			applyNetworkFlags("allow", &spec, &acq)
		}
		acq = sandbox.NormalizeAcquireSpec(acq, svcCfg)

		tAll := time.Now()
		inst, aerr := svc.Acquire(ctx, acq)
		aMs := msDur(time.Since(tAll))
		if aerr != nil || inst == nil {
			if len(errSamples) < 5 {
				errSamples = append(errSamples, fmt.Sprint(aerr))
			}
			continue
		}
		ap := instAcquirePath(inst)
		tEx := time.Now()
		res, eerr := inst.Exec(ctx, spec)
		exMs := msDur(time.Since(tEx))
		rctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		tRel := time.Now()
		_ = inst.Release(rctx)
		relMs := msDur(time.Since(tRel))
		cancel()
		totalMs := msDur(time.Since(tAll))

		paths[ap]++
		if eerr == nil && res != nil && res.ExitCode == 0 && !res.Failed() {
			okCount++
			if ap == sandbox.AcquirePoolHit {
				poolHitCount++
			}
			acqMs = append(acqMs, aMs)
			execWallMs = append(execWallMs, exMs)
			relMsF := relMs
			releaseMs = append(releaseMs, relMsF)
			e2eMs = append(e2eMs, totalMs)
			if res != nil {
				durationMs = append(durationMs, msDur(res.Duration))
				setupMs = append(setupMs, msDur(res.SetupDuration))
			}
			byPath[ap] = append(byPath[ap], aMs)
		} else if len(errSamples) < 5 {
			msg := "unknown"
			if eerr != nil {
				msg = eerr.Error()
			}
			errSamples = append(errSamples, msg)
		}
	}

	summ := func(v []float64) map[string]any {
		return map[string]any{
			"count": len(v), "p50": percentile(v, 0.50), "p95": percentile(v, 0.95), "p99": percentile(v, 0.99),
		}
	}
	pathSummary := map[string]any{}
	for k, v := range byPath {
		pathSummary[k] = map[string]any{"count": len(v), "acquireP50Ms": percentile(v, 0.5), "acquireP95Ms": percentile(v, 0.95)}
	}
	var poolHitRate any
	if n := okCount; n > 0 {
		poolHitRate = float64(poolHitCount) / float64(n)
	}

	report := map[string]any{
		"generatedAt": time.Now().Format(time.RFC3339),
		"driver":      f.driver, "iterations": f.iters, "succeeded": okCount, "failed": f.iters - okCount,
		"acquirePathCounts": paths, "poolHitRate": poolHitRate, "acquirePaths": pathSummary,
		"acquireWallMs": summ(acqMs), "setupMs": summ(setupMs),
		"execWallMs": summ(execWallMs), "reportedDurationMs": summ(durationMs),
		"releaseMs": summ(releaseMs), "endToEndMs": summ(e2eMs),
		"stateDir":     resolveSandboxStateDir(stateDirFlag),
		"purpose":      firstNonEmptyStr(f.purpose, "sandbox-bench"),
		"targetNote":   "方案表 A/B/C 目标参考（非 kind 环境 SLO 承诺）；p50/p95/p99 仅统计 exit=0 成功样本",
		"errorsSample": errSamples,
	}
	// 显式先 Close 再清理本次 bench 新建的壳 Pod，保证进程退出后集群 0 残留并把残留情况写进报告。
	cctx, ccancel := context.WithTimeout(context.Background(), 30*time.Second)
	_ = bundle.Close(cctx)
	ccancel()
	short := strings.TrimPrefix(f.driver, "legacy:")
	if short == "k8s" || short == "k8s-pod" || short == "k8s-dynamic-shell" {
		resBefore := collectSandboxResiduals(ctx, f, []string{f.driver})
		cleaned, cleanErrs := cleanupSmokeCreatedPods(f, benchStart)
		resAfter := collectSandboxResiduals(ctx, f, []string{f.driver})
		resAfter["driverCloseLeftoverPodCount"] = resBefore["labelledPodCount"]
		resAfter["explicitlyCleanedPods"] = cleaned
		if len(cleanErrs) > 0 {
			resAfter["cleanupErrors"] = cleanErrs
		}
		report["residuals"] = resAfter
	}
	if short == "microvm" {
		report["residuals"] = collectMicroVMResiduals()
	}
	return writeJSONOut(f.out, report)
}

func firstNonEmptyStr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
