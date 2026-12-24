package main

import (
	"context"
	"fmt"
	"math"
	"os"
	"sort"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

type smokeCaseResult struct {
	Driver        string          `json:"driver"`
	Case          string          `json:"case"`
	Pass          bool            `json:"pass"`
	Skipped       bool            `json:"skipped,omitempty"`
	SkipReason    string          `json:"skipReason,omitempty"`
	ExitCode      int             `json:"exitCode"`
	FailureKind   string          `json:"failureKind"`
	AcquirePath   string          `json:"acquirePath,omitempty"`
	Runtime       string          `json:"runtime"`
	DurationMs    float64         `json:"durationMs"`
	SetupMs       float64         `json:"setupMs"`
	ExecWallMs    float64         `json:"execWallMs"`
	ReleaseAckMs  float64         `json:"releaseAckMs"`
	StdoutPreview string          `json:"stdoutPreview,omitempty"`
	Note          string          `json:"note,omitempty"`
	Checks        map[string]bool `json:"checks,omitempty"`
	Error         string          `json:"error,omitempty"`
}

type sandboxSmokeReport struct {
	GeneratedAt string            `json:"generatedAt"`
	Context     string            `json:"context"`
	Namespace   string            `json:"namespace"`
	StateDir    string            `json:"stateDir"`
	Environment string            `json:"environment"`
	NetworkNote string            `json:"networkNote,omitempty"`
	Drivers     []string          `json:"drivers"`
	Cases       []smokeCaseResult `json:"cases"`
	Residuals   map[string]any    `json:"residuals,omitempty"`
	Summary     map[string]int    `json:"summary"`
}

func percentile(vals []float64, q float64) float64 {
	if len(vals) == 0 {
		return 0
	}
	cp := append([]float64(nil), vals...)
	sort.Float64s(cp)
	if len(cp) == 1 {
		return cp[0]
	}
	pos := q * float64(len(cp)-1)
	lo := int(math.Floor(pos))
	hi := int(math.Ceil(pos))
	if lo == hi {
		return cp[lo]
	}
	return cp[lo] + (cp[hi]-cp[lo])*(pos-float64(lo))
}

func msDur(d time.Duration) float64 { return float64(d.Microseconds()) / 1000.0 }

func instAcquirePath(inst sandbox.Instance) string {
	if sg, ok := inst.(interface{ Status() sandbox.InstanceStatus }); ok {
		return sg.Status().AcquirePath
	}
	return ""
}

func instContainerName(inst sandbox.Instance) string {
	if sg, ok := inst.(interface{ Status() sandbox.InstanceStatus }); ok {
		return sg.Status().ContainerName
	}
	return ""
}

type execOutcome struct {
	res        *sandbox.CommandResult
	execErr    error
	relErr     error
	acqErr     error
	acqWall    time.Duration
	execWall   time.Duration
	relWall    time.Duration
	leaseID    string
	instanceID string
	container  string
}

func runSingleAcquireExec(ctx context.Context, svc *sandbox.Service, acq sandbox.AcquireSpec, spec sandbox.CommandSpec, keepOpen bool) (execOutcome, sandbox.Instance) {
	out := execOutcome{}
	t0 := time.Now()
	inst, err := svc.Acquire(ctx, acq)
	out.acqWall = time.Since(t0)
	if err != nil || inst == nil {
		out.acqErr = err
		return out, nil
	}
	out.leaseID = inst.Lease().ID
	out.instanceID = inst.ID()
	out.container = instContainerName(inst)
	t1 := time.Now()
	res, eerr := inst.Exec(ctx, spec)
	out.execWall = time.Since(t1)
	out.res, out.execErr = res, eerr
	if c := instContainerName(inst); c != "" {
		out.container = c
	}
	if keepOpen {
		return out, inst
	}
	// Release 必须在独立有界 ctx 上进行，避免超时用例的已过期 ctx 让 Release 立即失败。
	rctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	r0 := time.Now()
	relErr := inst.Release(rctx)
	out.relWall = time.Since(r0)
	cancel()
	out.relErr = relErr
	return out, nil
}

func outcomeToCase(driver, name string, o execOutcome, checks map[string]bool) smokeCaseResult {
	c := smokeCaseResult{
		Driver: driver, Case: name, Checks: checks,
		SetupMs: msDur(o.acqWall), ExecWallMs: msDur(o.execWall), ReleaseAckMs: msDur(o.relWall),
		Pass: true,
	}
	if o.res != nil {
		c.ExitCode = o.res.ExitCode
		c.FailureKind = string(o.res.FailureKind)
		c.AcquirePath = o.res.AcquirePath
		c.Runtime = o.res.Runtime
		c.DurationMs = msDur(o.res.Duration)
		c.StdoutPreview = truncateStr(o.res.StdoutPreview, 240)
	}
	if o.acqErr != nil {
		c.Error = "acquire: " + o.acqErr.Error()
		c.Pass = false
	}
	if o.execErr != nil && c.Error == "" {
		// 命令超时/非零退出的 err 在部分后端非 nil；是否算用例失败由 checks 判定。
		c.Error = "exec: " + truncateStr(o.execErr.Error(), 200)
	}
	if o.relErr != nil {
		c.Error = strings.TrimSpace(c.Error + " release: " + o.relErr.Error())
	}
	allChecks := true
	for _, v := range checks {
		if !v {
			allChecks = false
		}
	}
	c.Pass = allChecks && o.acqErr == nil && o.relErr == nil
	return c
}

func truncateStr(s string, n int) string {
	s = strings.TrimSpace(s)
	r := []rune(s)
	if len(r) > n {
		return string(r[:n]) + "..."
	}
	return s
}

func runSandboxSmoke(ctx context.Context, stateDirFlag string, f *sandboxCLIFlags, driverNames []string) error {
	if len(driverNames) == 0 {
		return fmt.Errorf("empty driver list")
	}
	smokeStart := time.Now().UTC()
	bundle, err := buildStandaloneService(stateDirFlag, f, driverNames)
	if err != nil {
		return err
	}
	svc := bundle.Service

	hostWorkBase, err := os.MkdirTemp("", "claude-go-sbx-smoke-")
	if err != nil {
		_ = bundle.Close(context.Background())
		return err
	}
	defer os.RemoveAll(hostWorkBase)
	defer cleanupAutoWorkdir(f)

	rep := sandboxSmokeReport{
		GeneratedAt: time.Now().Format(time.RFC3339),
		Context:     f.contextName, Namespace: f.namespace,
		StateDir:    resolveSandboxStateDir(stateDirFlag),
		Environment: "kind/本地宿主实测环境，仅作功能与量级参考，不冒称 K-R1 专用节点池生产 SLO 达标结论",
		Drivers:     driverNames,
		Summary:     map[string]int{"pass": 0, "fail": 0, "skip": 0},
		NetworkNote: "后端 NetworkModes 不含 none 时（native-cgroupv2/process-unsafe）自动用 allow 执行其余按 --network 参数",
	}

	svcCfg := svc.ConfigSnapshot()

	for _, drv := range driverNames {
		short := strings.TrimPrefix(drv, "legacy:")
		drvCaps, _ := svc.CapabilitiesOf(ctx, drv)
		supportsNoneNet := false
		for _, nm := range drvCaps.NetworkModes {
			if nm == string(sandbox.NetworkDisabled) || nm == "none" {
				supportsNoneNet = true
			}
		}
		// 后端不支持 network=none 时冒烟显式用 allow 跑（在报告中注明），避免被 CheckCapability 硬过滤无样本。
		effectiveNet := f.network
		if !supportsNoneNet && (strings.ToLower(effectiveNet) == "none" || strings.ToLower(effectiveNet) == "disabled" || strings.ToLower(effectiveNet) == "inherit") {
			effectiveNet = "allow"
		}
		baseSpec := func() sandbox.CommandSpec {
			cwd, _ := resolveSandboxExecCwd(f, drv)
			if short != "docker" && short != "microvm" && f.workdir != "" {
				cwd = f.workdir
			}
			s := sandbox.CommandSpec{
				Cwd: cwd, Image: f.image, Purpose: f.purpose,
				TrustDomain: sandbox.TrustDomainTeam,
				Limits: sandbox.ResourceLimits{
					Timeout: f.timeout, MemoryMaxMB: 512, CPUQuotaPercent: 50, PidsMax: 256,
					OutputMaxBytes: 4 * 1024 * 1024, PreviewMaxBytes: 128 * 1024, LogMaxBytes: 16 * 1024 * 1024,
				},
			}
			if short == "docker" {
				// docker runner 会把 spec.Cwd 挂进容器 /workspace；这里用宿主专用临时目录做 Cwd 不影响命令用绝对路径。
				hostDir := hostWorkBase + "/" + strings.ReplaceAll(short, ":", "-")
				_ = os.MkdirAll(hostDir, 0o777)
				s.Cwd = hostDir
			}
			_ = applyNetworkFlags(effectiveNet, &s, nil)
			return s
		}
		makeAcq := func(extraFn func(*sandbox.AcquireSpec)) sandbox.AcquireSpec {
			acq := sandbox.AcquireSpec{
				TrustDomain: sandbox.TrustDomainTeam, Purpose: f.purpose,
				PreferredDrivers: []string{drv}, PoolMode: sandbox.PoolMode(f.poolMode),
				RequireIsolation: short != "process-unsafe",
				InstanceReuse:    "per_command",
				Resources: sandbox.ResourceSpec{
					MemoryMB: 512, CPUMillis: 500, PidsMax: 256,
					Timeout: f.timeout, OutputMaxBytes: 4 * 1024 * 1024,
				},
			}
			if short == "process-unsafe" {
				// process-unsafe 无 NetworkPolicy 能力：默认禁网下会被 CheckCapability 拒掉，需显式网络模式。
				specTmp := sandbox.CommandSpec{}
				_ = applyNetworkFlags(f.network, &specTmp, &acq)
				if specTmp.NetworkMode == sandbox.NetworkInherit {
					specTmp.NetworkMode = sandbox.NetworkAllowed
					specTmp.NetworkDisabled = false
					applyNetworkFlags("allow", &specTmp, &acq)
				}
				acq.RequireIsolation = false
			} else if err := applyNetworkFlags(f.network, &sandbox.CommandSpec{}, &acq); err != nil {
				_ = err
			}
			if extraFn != nil {
				extraFn(&acq)
			}
			return sandbox.NormalizeAcquireSpec(acq, svcCfg)
		}
		execWithSpec := func(name string, mutateSpec func(*sandbox.CommandSpec), mutateAcq func(*sandbox.AcquireSpec), checkFn func(*sandbox.CommandResult, execOutcome) map[string]bool) {
			spec := baseSpec()
			if mutateSpec != nil {
				mutateSpec(&spec)
			}

			o, _ := runSingleAcquireExec(ctx, svc, makeAcq(mutateAcq), spec, false)
			var checks map[string]bool
			if checkFn != nil {
				checks = checkFn(o.res, o)
			}
			rep.Cases = append(rep.Cases, outcomeToCase(short, name, o, checks))
		}

		// 1. 正常退出 0 + stdout/stderr 捕获
		stderrSeparate := false
		execWithSpec("exit0-stdout-stderr", func(s *sandbox.CommandSpec) {
			s.Args = []string{"sh", "-c", "echo sbx-out-ok; echo sbx-err-ok >&2"}
		}, nil, func(r *sandbox.CommandResult, o execOutcome) map[string]bool {
			if r == nil {
				return map[string]bool{"result_non_nil": false}
			}
			// K8s PodLog（k8s-pod / legacy k8s Job）平台层 stdout/stderr 合流写入 StdoutPreview（见 RuntimeDetail 说明），
			// 因此「stderr 内容不丢失」看合流；stderr 是否独立分流作为附加信息记入 Note 与布尔字段，不伪造分流能力也不误判失败。
			errCaptured := strings.Contains(r.StderrPreview, "sbx-err-ok") ||
				((short == "k8s-pod" || short == "k8s") && strings.Contains(r.StdoutPreview, "sbx-err-ok"))
			stderrSeparate = strings.Contains(r.StderrPreview, "sbx-err-ok")
			return map[string]bool{
				"exit_0":          r.ExitCode == 0 && !r.Failed(),
				"stdout_ok":       strings.Contains(r.StdoutPreview, "sbx-out-ok"),
				"stderr_captured": errCaptured,
			}
		})
		rep.Cases[len(rep.Cases)-1].Note = fmt.Sprintf("stderr_separate=%t (k8s PodLog 平台合流时 stderr 内容并入 stdoutPreview)", stderrSeparate)

		// 2. 非零退出码 42 原样透传 + failure_kind=process_failed（与沙箱故障区分）
		execWithSpec("exit42-passthrough", func(s *sandbox.CommandSpec) {
			s.Args = []string{"sh", "-c", "echo before-42; exit 42"}
		}, nil, func(r *sandbox.CommandResult, o execOutcome) map[string]bool {
			if r == nil {
				return map[string]bool{"result_non_nil": false}
			}
			return map[string]bool{
				"exit_42":             r.ExitCode == 42,
				"process_failed_kind": r.FailureKind == sandbox.FailureProcessFailed,
				"stdout_kept":         strings.Contains(r.StdoutPreview, "before-42"),
			}
		})

		// 3. 超时回收（2s 超时跑 20s sleep）
		execWithSpec("timeout-2s", func(s *sandbox.CommandSpec) {
			s.Args = []string{"sh", "-c", "sleep 20"}
			s.Limits.Timeout = 2 * time.Second
		}, func(a *sandbox.AcquireSpec) {
			a.Resources.Timeout = 2 * time.Second
		}, func(r *sandbox.CommandResult, o execOutcome) map[string]bool {
			if r == nil {
				return map[string]bool{"result_non_nil": false}
			}
			return map[string]bool{
				"failure_timeout": r.FailureKind == sandbox.FailureTimeout,
				"bounded_wall":    o.execWall < 15*time.Second,
				"released":        o.relErr == nil,
			}
		})

		// 4. 输出上限截断（64KiB 上限）
		execWithSpec("output-limit-64k", func(s *sandbox.CommandSpec) {
			s.Args = []string{"sh", "-c", "i=0; while [ $i -lt 4000 ]; do echo 0123456789abcdef0123456789abcdef; i=$((i+1)); done"}
			s.Limits.OutputMaxBytes = 64 * 1024
		}, func(a *sandbox.AcquireSpec) {
			a.Resources.OutputMaxBytes = 64 * 1024
		}, func(r *sandbox.CommandResult, o execOutcome) map[string]bool {
			if r == nil {
				return map[string]bool{"result_non_nil": false}
			}
			return map[string]bool{
				"failure_output_limit": r.FailureKind == sandbox.FailureOutputLimit,
				"preview_bounded":      len(r.CombinedPreview) <= 128*1024,
			}
		})

		// 5. 内存限额 OOM（process-unsafe 不支持内存限制 → 明确 skipped）
		caps, _ := svc.CapabilitiesOf(ctx, drv)
		if !caps.CanMemory && short != "process-unsafe" {
			caps.CanMemory = true // k8s 旧 runner 用 K8S limits.memory；部分 Capabilities 未标 CanMemory 时如实探测
		}
		if short == "process-unsafe" || !caps.CanMemory {
			rep.Cases = append(rep.Cases, smokeCaseResult{
				Driver: short, Case: "oom-memory-64m", Skipped: true, Pass: true,
				SkipReason: "该后端 Capabilities.CanMemory=false，不做内存限额测试",
			})
		} else {
			execWithSpec("oom-memory-64m", func(s *sandbox.CommandSpec) {
				s.Args = []string{"sh", "-c", "awk 'BEGIN{for(i=0;i<5000000;i++) a[i]=i\"abcdefghijklmnopqrstuvwxyz0123456789\"; print \"allocated\"}'"}
				s.Limits.MemoryMaxMB = 64
			}, func(a *sandbox.AcquireSpec) {
				a.Resources.MemoryMB = 64
			}, func(r *sandbox.CommandResult, o execOutcome) map[string]bool {
				if r == nil {
					return map[string]bool{"result_non_nil": false}
				}
				return map[string]bool{
					"failure_oom":    r.FailureKind == sandbox.FailureOOM,
					"not_oom_bypass": r.FailureKind != sandbox.FailureNone || r.ExitCode != 0,
				}
			})
		}

		// 6. 跨信任域隔离：tenant-alpha 写 canary，tenant-beta 读不到且不复用 alpha 的工作容器/实例
		{
			specA := baseSpec()
			specA.TrustDomain = "tenant-alpha"
			specA.Args = []string{"sh", "-c", "echo secret-alpha > /tmp/sbx-cross-trust-canary.txt"}
			oa, instA := runSingleAcquireExec(ctx, svc, makeAcq(func(a *sandbox.AcquireSpec) {
				a.TrustDomain = "tenant-alpha"
				a.PoolMode = sandbox.PoolAuto
			}), specA, false)
			containerA, leaseA := oa.container, oa.leaseID
			idA := oa.instanceID
			if instA != nil {
				containerA, leaseA = instContainerName(instA), instA.Lease().ID
				idA = instA.ID()
				_ = instA.Release(context.Background())
			}

			specB := baseSpec()
			specB.TrustDomain = "tenant-beta"
			specB.Args = []string{"sh", "-c", "if [ -f /tmp/sbx-cross-trust-canary.txt ]; then cat /tmp/sbx-cross-trust-canary.txt; else echo CANARY_ABSENT; fi"}
			ob, instB := runSingleAcquireExec(ctx, svc, makeAcq(func(a *sandbox.AcquireSpec) {
				a.TrustDomain = "tenant-beta"
				a.PoolMode = sandbox.PoolAuto
			}), specB, false)
			containerB, leaseB := ob.container, ob.leaseID
			idB := ob.instanceID
			if instB != nil {
				containerB, leaseB = instContainerName(instB), instB.Lease().ID
				idB = instB.ID()
				_ = instB.Release(context.Background())
			}
			bOut := ""
			bKind := ""
			bExit := -1
			bRun := ""
			bAcqP := ""
			bDur, bSetup := 0.0, msDur(ob.acqWall)
			bErr := ""
			if oa.acqErr != nil || ob.acqErr != nil {
				bErr = "cross-trust acquire failed"
			}
			if ob.res != nil {
				bOut, bKind, bExit, bRun, bAcqP = ob.res.StdoutPreview, string(ob.res.FailureKind), ob.res.ExitCode, ob.res.Runtime, ob.res.AcquirePath
				bDur = msDur(ob.res.Duration)
			}
			_ = leaseA
			_ = leaseB
			chk := map[string]bool{
				"beta_cannot_see_alpha_canary": strings.Contains(bOut, "CANARY_ABSENT") && !strings.Contains(bOut, "secret-alpha"),
				"leases_distinct":              leaseA != "" && leaseB != "" && leaseA != leaseB,
				"released_ok":                  oa.relErr == nil && ob.relErr == nil,
			}
			// k8s-dynamic-shell 共享壳池内不同动态 worker 容器名不同；k8s-pod/legacy 等独占 Pod 后端
			// 每次执行独立 Pod（ContainerName 固定为 "sbx" 或执行后 lastPod 清空），以实例 ID 判定执行载体不同。
			distinctTarget := idA != "" && idB != "" && idA != idB
			if containerA != "" && containerB != "" && containerA != "sbx" && containerB != "sbx" {
				distinctTarget = containerA != containerB
			}
			chk["worker_container_distinct"] = distinctTarget
			cr := outcomeToCase(short, "cross-trust-domain-isolation", ob, chk)
			cr.Runtime = bRun
			cr.ExitCode, cr.FailureKind, cr.AcquirePath = bExit, bKind, bAcqP
			cr.DurationMs, cr.SetupMs, cr.StdoutPreview = bDur, bSetup, truncateStr(bOut, 200)
			if oa.acqErr != nil {
				cr.Error = "alpha: " + oa.acqErr.Error()
			}
			if ob.acqErr != nil {
				cr.Error = strings.TrimSpace(cr.Error + " beta: " + ob.acqErr.Error())
			}
			cr.Pass = cr.Pass && oa.acqErr == nil && oa.execErr == nil
			_ = bKind
			_ = bErr
			rep.Cases = append(rep.Cases, cr)
		}

		// 7. k8s-dynamic-shell / microvm：池预热命中（PoolRequireWarm 绝不现场建）+ 会话内复用
		if short == "k8s-dynamic-shell" || short == "microvm" {
			warmOK := false
			warmDetail := ""
			wctx, wcancel := context.WithTimeout(ctx, 150*time.Second)
			for wctx.Err() == nil {
				acqWarm := makeAcq(func(a *sandbox.AcquireSpec) {
					a.PoolMode = sandbox.PoolRequireWarm
				})
				t0 := time.Now()
				inst, aerr := svc.Acquire(wctx, acqWarm)
				if aerr == nil && inst != nil {
					ap := instAcquirePath(inst)
					s := baseSpec()
					s.Args = []string{"sh", "-c", "echo warm-exec-ok"}
					r, eerr := inst.Exec(wctx, s)
					_ = inst.Release(context.Background())
					warmOK = ap == sandbox.AcquirePoolHit && eerr == nil && r != nil && r.ExitCode == 0
					warmDetail = fmt.Sprintf("AcquirePath=%s acquireMs=%.1f", ap, msDur(time.Since(t0)))
					break
				}
				time.Sleep(2 * time.Second)
			}
			wcancel()
			rep.Cases = append(rep.Cases, smokeCaseResult{
				Driver: short, Case: "pool-require-warm-hit", Pass: warmOK,
				Checks: map[string]bool{"pool_hit": warmOK}, StdoutPreview: warmDetail,
				ExitCode: -1,
			})

			// 会话内实例复用：同 session 两次 ExecSession 第二次 SetupDuration 应为 0
			acqSess := makeAcq(func(a *sandbox.AcquireSpec) {
				a.SessionID = "smoke-sess-" + fmt.Sprint(time.Now().UnixNano())
				a.InstanceReuse = "lease"
				a.PoolMode = sandbox.PoolAuto
			})
			s1 := baseSpec()
			s1.Args = []string{"sh", "-c", "echo sess-1"}
			r1, e1 := svc.ExecSession(ctx, acqSess, s1)
			r2, e2 := svc.ExecSession(ctx, acqSess, s1)
			sessErr := ""
			if e1 != nil {
				sessErr = "e1: " + e1.Error()
			}
			if e2 != nil {
				sessErr += " e2: " + e2.Error()
			}
			if r1 != nil || r2 != nil {
				sessErr += fmt.Sprintf(" (exit1=%d exit2=%d setup1=%.1fms setup2=%.1fms)", exitOf(r1), exitOf(r2), setupOf(r1), setupOf(r2))
			}
			rep.Cases = append(rep.Cases, smokeCaseResult{
				Driver: short, Case: "session-instance-reuse",
				Pass: e1 == nil && e2 == nil && r1 != nil && r2 != nil && r1.ExitCode == 0 && r2.ExitCode == 0 && r2.SetupDuration == 0,
				Checks: map[string]bool{
					"both_ok":           e1 == nil && e2 == nil && r1 != nil && r2 != nil && r1.ExitCode == 0 && r2.ExitCode == 0,
					"second_setup_zero": r2 != nil && r2.SetupDuration == 0,
				},
				AcquirePath: instStr(r2, func(r *sandbox.CommandResult) string { return r.AcquirePath }),
				Runtime:     short,
				Error:       strings.TrimSpace(sessErr),
			})
			svc.ReleaseIdleSession(acqSess.TenantID, acqSess.SessionID)
		}
	}

	// 汇总计数
	for _, c := range rep.Cases {
		if c.Skipped {
			rep.Summary["skip"]++
		} else if c.Pass {
			rep.Summary["pass"]++
		} else {
			rep.Summary["fail"]++
		}
	}

	// 关闭 bundle（释放会话实例、关闭壳池与账本）后核对集群残留。
	cctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	_ = bundle.Close(cctx)
	cancel()
	os.RemoveAll(hostWorkBase)

	// k8sshell.Driver.Close 只停后台协程、不删池化壳 Pod（设计上交由外层 reaper/调用方回收）。
	// smoke 作为一次性测试入口，必须显式清理本次新建的沙箱 Pod，既如实记录 Close 后遗留数，又保证集群 0 残留。
	resBefore := collectSandboxResiduals(ctx, f, driverNames)
	cleanedNames, cleanErrs := cleanupSmokeCreatedPods(f, smokeStart)
	resAfter := collectSandboxResiduals(ctx, f, driverNames)
	resAfter["driverCloseLeftoverPodCount"] = resBefore["labelledPodCount"]
	resAfter["explicitlyCleanedPods"] = cleanedNames
	if len(cleanErrs) > 0 {
		resAfter["cleanupErrors"] = cleanErrs
	}
	rep.Residuals = resAfter
	return writeJSONOut(f.out, rep)
}

func instStr(r *sandbox.CommandResult, fn func(*sandbox.CommandResult) string) string {
	if r == nil {
		return ""
	}
	return fn(r)
}

func collectSandboxResiduals(ctx context.Context, f *sandboxCLIFlags, driverNames []string) map[string]any {
	needK8s := false
	for _, d := range driverNames {
		s := strings.TrimPrefix(d, "legacy:")
		if s == "k8s" || s == "k8s-pod" || s == "k8s-dynamic-shell" {
			needK8s = true
		}
	}
	for _, d := range driverNames {
		if strings.TrimPrefix(d, "legacy:") == "microvm" {
			return collectMicroVMResiduals()
		}
	}
	if !needK8s {
		return map[string]any{}
	}
	kc, err := buildSandboxK8sClient(f)
	if err != nil {
		return map[string]any{"error": err.Error()}
	}
	lctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	out := map[string]any{}
	pods, err := kc.ListPods(lctx, f.namespace, "claude-go.sandbox=true", 500)
	if err != nil {
		out["listError"] = err.Error()
		return out
	}
	infos := make([]map[string]any, 0, len(pods.Items))
	leftoverWorkerContainers := 0
	for _, p := range pods.Items {
		cnames := []string{}
		for _, c := range p.Spec.Containers {
			cnames = append(cnames, c.Name)
			if strings.HasPrefix(c.Name, "w-") {
				leftoverWorkerContainers++
			}
		}
		infos = append(infos, map[string]any{
			"name": p.Metadata.Name, "phase": p.Status.Phase, "containers": cnames,
			"creationTimestamp": p.Metadata.CreationTimestamp,
		})
	}
	out["labelledPodsAfterSmoke"] = infos
	out["labelledPodCount"] = len(pods.Items)
	out["leftoverWorkerContainersWPrefix"] = leftoverWorkerContainers
	// 壳 NetworkPolicy 以名字前缀 cg-shell-np- 识别（其 label 是 claude-go.sandbox-shell-id，不是 claude-go.sandbox=true，
	// 绝不能按 label claude-go.sandbox=true 筛 NP，否则会误删基线 default-deny / baseline-allow）。
	if nps, nperr := kc.ListNetworkPolicies(lctx, f.namespace, "", 500); nperr == nil {
		shellNPs := []string{}
		for _, np := range nps.Items {
			if strings.HasPrefix(np.Metadata.Name, "cg-shell-np-") {
				shellNPs = append(shellNPs, np.Metadata.Name)
			}
		}
		out["shellNetworkPoliciesAfterSmoke"] = shellNPs
		out["shellNetworkPolicyCount"] = len(shellNPs)
	} else {
		out["networkPolicyListError"] = nperr.Error()
	}
	return out
}

// cleanupSmokeCreatedPods 只删除本次 smoke 启动后新建的 claude-go.sandbox=true Pod（按 CreationTimestamp 过滤）
// 以及同期新建的 cg-shell-np-* 壳 NetworkPolicy（严格按名字前缀+创建时间过滤，绝不碰基线 NP），
// 等待其从 API 消失并返回已清理名单与错误列表。
func cleanupSmokeCreatedPods(f *sandboxCLIFlags, smokeStart time.Time) ([]string, []string) {
	kc, err := buildSandboxK8sClient(f)
	if err != nil {
		return nil, []string{err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	pods, err := kc.ListPods(ctx, f.namespace, "claude-go.sandbox=true", 500)
	if err != nil {
		return nil, []string{err.Error()}
	}
	var names, errs []string
	threshold := smokeStart.Add(-5 * time.Second)
	for _, p := range pods.Items {
		if p.Metadata.CreationTimestamp.Before(threshold) {
			continue
		}
		g := int64(1)
		if derr := kc.DeletePod(ctx, f.namespace, p.Metadata.Name, &g); derr != nil {
			errs = append(errs, p.Metadata.Name+": "+derr.Error())
			continue
		}
		names = append(names, p.Metadata.Name)
	}
	npDeleted := make([]string, 0)
	if nps, nperr := kc.ListNetworkPolicies(ctx, f.namespace, "", 500); nperr == nil {
		for _, np := range nps.Items {
			name := np.Metadata.Name
			if !strings.HasPrefix(name, "cg-shell-np-") || np.Metadata.CreationTimestamp.Before(threshold) {
				continue
			}
			if derr := kc.DeleteNetworkPolicy(ctx, f.namespace, name); derr != nil {
				errs = append(errs, name+": "+derr.Error())
				continue
			}
			npDeleted = append(npDeleted, name)
			names = append(names, "networkpolicy/"+name)
		}
	} else {
		errs = append(errs, "list networkpolicies: "+nperr.Error())
	}
	for _, name := range names {
		if strings.HasPrefix(name, "networkpolicy/") {
			npName := strings.TrimPrefix(name, "networkpolicy/")
			deadline := time.Now().Add(10 * time.Second)
			for time.Now().Before(deadline) {
				nps2, lerr := kc.ListNetworkPolicies(ctx, f.namespace, "", 500)
				if lerr != nil {
					break
				}
				found := false
				for _, np := range nps2.Items {
					if np.Metadata.Name == npName {
						found = true
						break
					}
				}
				if !found {
					break
				}
				time.Sleep(300 * time.Millisecond)
			}
			continue
		}
		deadline := time.Now().Add(25 * time.Second)
		for time.Now().Before(deadline) {
			_, gerr := kc.GetPod(ctx, f.namespace, name)
			if gerr != nil {
				break // 404 或 API 错误视为已不可见（最终结果由 resAfter 复核）
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return names, errs
}

func exitOf(r *sandbox.CommandResult) int {
	if r == nil {
		return -999
	}
	return r.ExitCode
}

func setupOf(r *sandbox.CommandResult) float64 {
	if r == nil {
		return -1
	}
	return msDur(r.SetupDuration)
}

// collectMicroVMResiduals 检查宿主 /proc 中本后端 QEMU microVM 进程与实例运行目录残留（纯只读）。
func collectMicroVMResiduals() map[string]any {
	qemuPIDs := []int{}
	entries, _ := os.ReadDir("/proc")
	for _, e := range entries {
		pid := 0
		if _, err := fmt.Sscanf(e.Name(), "%d", &pid); err != nil || pid <= 0 {
			continue
		}
		b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if err != nil {
			continue
		}
		cmd := strings.ReplaceAll(string(b), "\x00", " ")
		if strings.Contains(cmd, "qemu-system-x86_64") && strings.Contains(cmd, "-machine microvm") {
			qemuPIDs = append(qemuPIDs, pid)
		}
	}
	runDir := os.Getenv("CLAUDE_GO_MICROVM_DIR")
	if runDir == "" {
		home, _ := os.UserHomeDir()
		runDir = home + "/.claude-go/microvm"
	}
	runDir += "/run"
	leftDirs := []string{}
	if subs, err := os.ReadDir(runDir); err == nil {
		for _, sub := range subs {
			if sub.IsDir() && strings.HasPrefix(sub.Name(), "drv-") {
				leftDirs = append(leftDirs, sub.Name())
			}
		}
	}
	return map[string]any{
		"microvmQemuProcessCount": len(qemuPIDs),
		"microvmQemuPIDs":         qemuPIDs,
		"microvmRunDirsLeft":      leftDirs,
	}
}
