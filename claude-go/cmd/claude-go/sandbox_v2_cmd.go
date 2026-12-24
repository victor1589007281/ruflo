package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/anthropic/claude-go/pkg/basedir"
	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/drivers"
)

// 集群安全红线：沙箱 CLI 绝不回退到 kubeconfig current-context，且显式拒绝受保护集群。
var protectedSandboxContexts = map[string]bool{
	"kind-hakit":         true,
	"kind-dbk8s-e2e":     true,
	"kind-dbk8s-net-dev": true,
}

type sandboxCLIFlags struct {
	driver          string
	kubeconfig      string
	contextName     string
	namespace       string
	serviceAccount  string
	image           string
	supervisorImage string
	runtimeClass    string
	network         string // inherit | none | allow
	trustDomain     string
	purpose         string
	timeout         time.Duration
	sandboxCwd      string
	workdir         string
	poolMinIdle     int
	poolMax         int
	poolMode        string
	strict          bool
	portForward     bool
	out             string
	iters           int
	driversCSV      string
	autoWorkdir     string // 未显式传 --workdir 时惰性创建的进程内复用临时目录，退出前统一清理
}

func cleanupAutoWorkdir(f *sandboxCLIFlags) {
	if f != nil && f.workdir == "" && f.autoWorkdir != "" {
		_ = os.RemoveAll(f.autoWorkdir)
		f.autoWorkdir = ""
	}
}

func (f *sandboxCLIFlags) bind(cmd *cobra.Command, isK8sDefault bool) {
	cmd.Flags().StringVar(&f.driver, "driver", "docker", "沙箱驱动（microvm / k8s-dynamic-shell / k8s-pod / k8s / docker / native-cgroupv2 / process-unsafe）")
	cmd.Flags().StringVar(&f.kubeconfig, "kubeconfig", "", "kubeconfig 路径（空则按默认规则读取）")
	cmd.Flags().StringVar(&f.contextName, "context", "", "显式 K8s context（K8s 驱动必填，绝不回退 current-context）")
	cmd.Flags().StringVar(&f.namespace, "namespace", "claude-go-sandbox", "沙箱专用 namespace")
	cmd.Flags().StringVar(&f.serviceAccount, "service-account", "claude-go-sandbox", "沙箱 Pod ServiceAccount")
	cmd.Flags().StringVar(&f.image, "image", "", "沙箱工具镜像（默认 golang:1.24 或配置默认）")
	cmd.Flags().StringVar(&f.supervisorImage, "supervisor-image", "", "k8s-dynamic-shell 控制端 supervisor 镜像")
	cmd.Flags().StringVar(&f.runtimeClass, "runtime-class", "", "RuntimeClass 名称（可空）")
	cmd.Flags().StringVar(&f.network, "network", "none", "网络模式：none(禁网) | allow(出网) | inherit(跟随默认)")
	cmd.Flags().StringVar(&f.trustDomain, "trust-domain", sandbox.TrustDomainInternal, "信任域标签（池分桶维度）")
	cmd.Flags().StringVar(&f.purpose, "purpose", "sandbox-smoke", "用途标签（写入指标 purpose）")
	cmd.Flags().DurationVar(&f.timeout, "timeout", 30*time.Second, "单次命令超时")
	cmd.Flags().StringVar(&f.sandboxCwd, "sandbox-cwd", "", "沙箱内工作目录（默认 K8s 为 /tmp、本地为宿主临时目录）")
	cmd.Flags().StringVar(&f.workdir, "workdir", "", "宿主本地 runner 的工作目录（docker 会挂载到 /workspace）")
	cmd.Flags().IntVar(&f.poolMinIdle, "pool-min-idle", 1, "预热最小空闲数（k8s-dynamic-shell / microvm 生效）")
	cmd.Flags().IntVar(&f.poolMax, "pool-max", 4, "最大温池壳数（k8s-dynamic-shell / microvm 生效）")
	cmd.Flags().StringVar(&f.poolMode, "pool-mode", string(sandbox.PoolAuto), "领取池策略：auto | require-warm | on-demand-only")
	cmd.Flags().BoolVar(&f.strict, "strict", false, "命令非零退出或断言失败时进程以非零退出")
	cmd.Flags().BoolVar(&f.portForward, "port-forward", true, "k8s-dynamic-shell 宿主机控制面经 kubelet port-forward 连 supervisor（false 直连 PodIP）")
	_ = isK8sDefault
}

func resolveSandboxStateDir(stateDirFlag string) string {
	cwd, _ := os.Getwd()
	return basedir.ResolveDefault(stateDirFlag, cwd)
}

func applyNetworkFlags(net string, spec *sandbox.CommandSpec, acq *sandbox.AcquireSpec) error {
	switch strings.ToLower(strings.TrimSpace(net)) {
	case "", "inherit":
		spec.NetworkMode = sandbox.NetworkInherit
		spec.NetworkDisabled = false
	case "none", "disabled":
		spec.NetworkMode = sandbox.NetworkDisabled
		spec.NetworkDisabled = true
	case "allow", "allowed":
		spec.NetworkMode = sandbox.NetworkAllowed
		spec.NetworkDisabled = false
	default:
		return fmt.Errorf("unsupported --network %q (expect none|allow|inherit)", net)
	}
	if acq != nil {
		acq.NetworkMode = spec.NetworkMode
		acq.NetworkDisabled = spec.NetworkDisabled
	}
	return nil
}

func validateK8sContextForDrivers(driverNames []string, ctxName string) error {
	for _, d := range driverNames {
		d = strings.TrimPrefix(d, "legacy:")
		if d != "k8s" && d != "k8s-pod" && d != "k8s-dynamic-shell" {
			continue
		}
		if strings.TrimSpace(ctxName) == "" {
			return fmt.Errorf("沙箱 K8s 驱动 %s 要求显式 --context，拒绝回退 kubeconfig current-context", d)
		}
		if protectedSandboxContexts[ctxName] {
			return fmt.Errorf("拒绝在受保护生产/测试集群 context %q 上执行沙箱写操作", ctxName)
		}
	}
	return nil
}

func networkDisabledDefault(net string) bool {
	switch strings.ToLower(strings.TrimSpace(net)) {
	case "none", "disabled":
		return true
	default: // "allow" / "inherit" / 空：不强制 cfgDefault 禁网，交由 NetworkMode 与能力声明决定
		return false
	}
}

// buildStandaloneService 为 CLI run/smoke/bench 构造独立 SandboxService（不经全局 DefaultService 污染）。
func buildStandaloneService(stateDirFlag string, f *sandboxCLIFlags, driverNames []string) (*drivers.Bundle, error) {
	if err := validateK8sContextForDrivers(driverNames, f.contextName); err != nil {
		return nil, err
	}
	if len(driverNames) == 0 {
		return nil, errors.New("driver list must not be empty")
	}
	stateDir := resolveSandboxStateDir(stateDirFlag)
	netDis := networkDisabledDefault(f.network)
	metricsOn := true
	img := f.image
	if img == "" {
		img = "golang:1.24"
	}
	sa := f.serviceAccount
	if sa == "" {
		sa = "claude-go-sandbox"
	}

	driverCfgs := make(map[string]sandbox.DriverConfig)
	scfg := sandbox.ServiceConfig{
		Enabled:             true,
		AllowUnsafeFallback: false,
		DefaultOrder:        append([]string(nil), driverNames...),
		Drivers:             driverCfgs,
	}
	for _, name := range driverNames {
		name = strings.TrimSpace(name)
		switch name {
		case "k8s-pod":
			driverCfgs[name] = sandbox.DriverConfig{
				Enabled: true, Kubeconfig: f.kubeconfig, Context: f.contextName,
				Namespace: f.namespace, ServiceAccount: sa, Image: img, RuntimeClass: f.runtimeClass,
				DefaultTimeoutSeconds: int(f.timeout.Seconds()),
			}
		case "k8s-dynamic-shell":
			poolMin := f.poolMinIdle
			if poolMin < 0 {
				poolMin = 0
			}
			poolMax := f.poolMax
			if poolMax < poolMin {
				poolMax = poolMin
			}
			driverCfgs[name] = sandbox.DriverConfig{
				Enabled: true, Kubeconfig: f.kubeconfig, Context: f.contextName,
				Namespace: f.namespace, ServiceAccount: sa, Image: img, Images: []string{img},
				SupervisorImage: f.supervisorImage, RuntimeClass: f.runtimeClass,
				DefaultTimeoutSeconds: int(f.timeout.Seconds()),
				WorkspaceMode:         sandbox.WorkspaceEmptyDir,
				Pool: sandbox.PoolSectionConfig{
					MinIdleShells: poolMin, MaxShells: poolMax,
					ReplenishConcurrency: 2, MaxShellAgeSeconds: 900, MaxIdleSeconds: 600,
				},
			}
			if f.supervisorImage == "" {
				return nil, errors.New("k8s-dynamic-shell 需要显式 --supervisor-image")
			}
		case "microvm":
			poolMin := f.poolMinIdle
			if poolMin < 0 {
				poolMin = 0
			}
			poolMax := f.poolMax
			if poolMax < poolMin {
				poolMax = poolMin
			}
			driverCfgs[name] = sandbox.DriverConfig{
				Enabled:               true,
				DefaultTimeoutSeconds: int(f.timeout.Seconds()),
				WorkspaceMode:         sandbox.WorkspaceEmptyDir,
				Pool: sandbox.PoolSectionConfig{
					MinIdleShells: poolMin, MaxShells: poolMax,
					ReplenishConcurrency: 2, MaxShellAgeSeconds: 900, MaxIdleSeconds: 600,
				},
			}
		case "docker", "legacy:docker", "native-cgroupv2", "process-unsafe", "k8s", "legacy:k8s", "legacy:native-cgroupv2":
			// legacy drivers 由 NewDefaultLegacyDrivers 提供
		default:
			return nil, fmt.Errorf("未知 sandbox driver %q", name)
		}
	}
	scfg.Drivers = driverCfgs

	k8sCfg := sandbox.K8SConfig{}
	for _, name := range driverNames {
		if strings.TrimPrefix(strings.TrimSpace(name), "legacy:") == "k8s" {
			k8sEnabled := true
			// Context 已由 validateK8sContextForDrivers 强制非空且非受保护集群，绝不回退 current-context。
			k8sCfg = sandbox.K8SConfig{
				Enabled: &k8sEnabled, Context: f.contextName, Kubeconfig: f.kubeconfig,
				Namespace: f.namespace, ServiceAccount: sa, Image: img,
			}
			break
		}
	}

	sandbox.Configure(sandbox.Config{
		Mode:            "auto",
		NetworkDisabled: &netDis,
		MetricsEnabled:  &metricsOn,
		DefaultImage:    img,
		K8S:             k8sCfg,
		StateDir:        stateDir,
		Service:         scfg,
		Drivers:         driverCfgs,
	})
	// 独立 CLI 默认保守路由：未显式命中的候选失败时不自动跨级降级，除非用户显式开 --pool 或 unsafe。
	sandboxCfg := sandbox.CurrentConfig()
	svcCfg := sandboxCfg.Service
	svcCfg.DefaultOrder = append([]string(nil), driverNames...)

	bundle, err := drivers.Build(svcCfg, sandbox.DefaultManager(), drivers.WithNetworkDisabledDefault(netDis), drivers.WithPortForwardSupervisorDial(f.portForward))
	if err != nil {
		return nil, err
	}
	return bundle, nil
}

func (f *sandboxCLIFlags) makeAcquireSpec(svcCfg sandbox.ServiceConfig, driverName string) (sandbox.AcquireSpec, error) {
	img := f.image
	if img == "" {
		img = "golang:1.24"
	}
	acq := sandbox.AcquireSpec{
		TrustDomain:      f.trustDomain,
		Purpose:          f.purpose,
		Image:            img,
		PreferredDrivers: []string{driverName},
		PoolMode:         sandbox.PoolMode(f.poolMode),
		RequireIsolation: strings.TrimPrefix(driverName, "legacy:") != "process-unsafe",
		InstanceReuse:    "per_command",
		Resources: sandbox.ResourceSpec{
			MemoryMB: 512, CPUMillis: 500, PidsMax: 256,
			Timeout: f.timeout, OutputMaxBytes: 4 * 1024 * 1024,
		},
	}
	if err := applyNetworkFlags(f.network, &sandbox.CommandSpec{}, &acq); err != nil {
		return acq, err
	}
	return sandbox.NormalizeAcquireSpec(acq, svcCfg), nil
}

func writeJSONOut(out string, v any) error {
	b, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return err
	}
	if out != "" {
		if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
			return err
		}
		if err := os.WriteFile(out, b, 0o644); err != nil {
			return err
		}
	}
	fmt.Println(string(b))
	return nil
}

// addSandboxV2Subcommands 注册 run / smoke / bench 子命令（在 sandboxCmd 内调用）。
func addSandboxV2Subcommands(parent *cobra.Command, stateDirFlag *string) {
	runFlags := &sandboxCLIFlags{}
	runCmd := &cobra.Command{
		Use:   "run -- <argv...>",
		Short: "通过统一 SandboxService 在指定后端执行单条命令并输出 CommandResult JSON",
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return errors.New("usage: claude-go sandbox run --driver ... -- <command args...>")
			}
			bundle, err := buildStandaloneService(*stateDirFlag, runFlags, []string{runFlags.driver})
			if err != nil {
				return err
			}
			defer func() {
				cctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
				defer cancel()
				_ = bundle.Close(cctx)
			}()
			svc := bundle.Service
			acq, err := runFlags.makeAcquireSpec(svc.ConfigSnapshot(), runFlags.driver)
			if err != nil {
				return err
			}
			cwd := runFlags.sandboxCwd
			if cwd == "" {
				defer cleanupAutoWorkdir(runFlags)
				cwd, err = resolveSandboxExecCwd(runFlags, runFlags.driver)
				if err != nil {
					return err
				}
			}
			spec := sandbox.CommandSpec{
				Args: args, Purpose: runFlags.purpose, Cwd: cwd,
				TrustDomain: acq.TrustDomain, RequireIsolation: acq.RequireIsolation,
				Limits: sandbox.ResourceLimits{
					Timeout: runFlags.timeout, MemoryMaxMB: 512, CPUQuotaPercent: 50, PidsMax: 256,
					OutputMaxBytes: 4 * 1024 * 1024, PreviewMaxBytes: 128 * 1024, LogMaxBytes: 16 * 1024 * 1024,
				},
			}
			if err := applyNetworkFlags(runFlags.network, &spec, nil); err != nil {
				return err
			}
			ctx := cmd.Context()
			inst, acqErr := svc.Acquire(ctx, acq)
			if acqErr != nil {
				return writeJSONOut(runFlags.out, map[string]any{"ok": false, "phase": "acquire", "error": acqErr.Error()})
			}
			res, execErr := inst.Exec(ctx, spec)
			rctx, rcancel := context.WithTimeout(context.Background(), 20*time.Second)
			relErr := inst.Release(rctx)
			rcancel()
			outMap := map[string]any{
				"ok": execErr == nil && relErr == nil, "result": res,
				"acquireMs": float64(res.SetupDuration.Microseconds()) / 1000.0,
			}
			if execErr != nil {
				outMap["execError"] = execErr.Error()
			}
			if relErr != nil {
				outMap["releaseError"] = relErr.Error()
			}
			_ = writeJSONOut(runFlags.out, outMap)
			if runFlags.strict && (execErr != nil || relErr != nil || (res != nil && res.ExitCode != 0)) {
				return fmt.Errorf("sandbox command failed (exitCode=%v)", exitCodeOf(res))
			}
			return nil
		},
	}
	runFlags.bind(runCmd, false)
	// run 默认 purpose 为 command，bench 默认 purpose 为 sandbox-bench
	_ = runCmd.Flags().Lookup("purpose").Value.Set("command")
	parent.AddCommand(runCmd)

	smokeFlags := &sandboxCLIFlags{poolMinIdle: 1}
	smokeCmd := &cobra.Command{
		Use:   "smoke",
		Short: "多后端真实冒烟矩阵（退出码透传/超时/输出上限/OOM/跨信任域/池命中/残留核对）",
		RunE: func(cmd *cobra.Command, args []string) error {
			var list []string
			for _, s := range strings.Split(smokeFlags.driversCSV, ",") {
				if s = strings.TrimSpace(s); s != "" {
					list = append(list, s)
				}
			}
			return runSandboxSmoke(cmd.Context(), *stateDirFlag, smokeFlags, list)
		},
	}
	smokeFlags.bind(smokeCmd, true)
	smokeCmd.Flags().StringVar(&smokeFlags.driversCSV, "drivers", "k8s-dynamic-shell,k8s-pod,docker", "逗号分隔的待测后端列表")
	smokeCmd.Flags().StringVar(&smokeFlags.out, "out", "", "冒烟报告 JSON 输出路径")
	parent.AddCommand(smokeCmd)

	benchFlags := &sandboxCLIFlags{}
	benchCmd := &cobra.Command{
		Use:   "bench",
		Short: "单后端 N 次迭代延迟基准（输出 setup/总耗时/释放 p50/p95/p99 JSON）",
		RunE: func(cmd *cobra.Command, args []string) error {
			return runSandboxBench(cmd.Context(), *stateDirFlag, benchFlags)
		},
	}
	benchFlags.bind(benchCmd, true)
	_ = benchCmd.Flags().Lookup("purpose").Value.Set("sandbox-bench")
	benchCmd.Flags().IntVar(&benchFlags.iters, "iters", 20, "迭代次数")
	benchCmd.Flags().StringVar(&benchFlags.out, "out", "", "基准报告 JSON 输出路径")
	parent.AddCommand(benchCmd)
}

func exitCodeOf(res *sandbox.CommandResult) int {
	if res == nil {
		return -1
	}
	return res.ExitCode
}

func resolveSandboxExecCwd(f *sandboxCLIFlags, driver string) (string, error) {
	short := strings.TrimPrefix(driver, "legacy:")
	if short == "microvm" && f.workdir == "" {
		return "/tmp", nil
	}
	if f.workdir != "" && short != "microvm" {
		if err := os.MkdirAll(f.workdir, 0o755); err != nil {
			return "", err
		}
		if short == "docker" || short == "k8s" || short == "k8s-pod" || short == "k8s-dynamic-shell" {
			// docker 将宿主 workdir 挂到 /workspace；K8s 挂 PVC 时用 sandboxCwd
			if short == "docker" {
				return f.workdir, nil
			}
		}
		if short != "k8s-pod" && short != "k8s-dynamic-shell" {
			return f.workdir, nil
		}
	}
	switch short {
	case "docker":
		// docker runner 默认把 spec.Cwd 挂载到 /workspace
		wd := f.workdir
		if wd == "" {
			wd = f.autoWorkdir
			if wd == "" {
				var terr error
				wd, terr = os.MkdirTemp("", "claude-go-sbx-ws-")
				if terr != nil {
					return "", terr
				}
				f.autoWorkdir = wd
			}
		}
		if err := os.MkdirAll(wd, 0o755); err != nil {
			return "", err
		}
		return wd, nil
	case "k8s-pod", "k8s-dynamic-shell", "k8s", "microvm":
		return "/tmp", nil
	default:
		wd := f.workdir
		if wd == "" {
			if f.autoWorkdir != "" {
				return f.autoWorkdir, nil
			}
			var terr error
			wd, terr = os.MkdirTemp("", "claude-go-sbx-host-")
			if terr != nil {
				return "", terr
			}
			f.autoWorkdir = wd
		}
		return wd, nil
	}
}

// maybeInitDefaultSandboxService 在 gateway 启动且 sandbox.service.enabled 打开时装配默认统一沙箱门面。
// 默认开关关闭时完全不执行，保持生产网关零行为变化。
func maybeInitDefaultSandboxService() {
	if !sandbox.ServiceEnabled() {
		return
	}
	cur := sandbox.CurrentConfig()
	svc, err := drivers.BuildDefault(cur.Service, sandbox.DefaultManager())
	if err != nil {
		log.Printf("[sandbox] BuildDefault failed, keep DefaultService nil: %v", err)
		return
	}
	sandbox.SetDefaultService(svc)
	log.Printf("[sandbox] unified SandboxService enabled, drivers=%v", cur.Service.DefaultOrder)
}
