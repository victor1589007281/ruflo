// Package drivers 负责把 sandbox.ServiceConfig 装配成统一的 sandbox.SandboxService 实例。
// 集中在这里 import 各子 Driver 包，避免根包 sandbox 反向依赖 k8spod/k8sshell/ledger 形成循环。
package drivers

import (
	"context"
	"fmt"
	"path/filepath"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
	"github.com/anthropic/claude-go/pkg/sandbox/k8spod"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sshell"
	"github.com/anthropic/claude-go/pkg/sandbox/ledger"
	"github.com/anthropic/claude-go/pkg/sandbox/microvm"
)

// Option 允许调用方覆盖默认构造（用于测试注入 fake 或关闭 legacy driver）。
type Option func(*buildOptions)

type buildOptions struct {
	overrides    map[string]sandbox.Driver
	skipLegacy   bool
	extraOptions []sandbox.ServiceOption
	netDisabled  *bool
	portForward  bool
	microvmCfg   *microvm.Config
}

// WithPortForwardSupervisorDial 让 k8s-dynamic-shell 通过 kubelet port-forward 隧道连 supervisor
// （宿主机控制面且 Pod 网段路由不可达时开启；默认 false 走直连 PodIP）。
func WithPortForwardSupervisorDial(v bool) Option {
	return func(o *buildOptions) { o.portForward = v }
}

// WithDriver 覆盖指定名称 Driver 的构造结果（不构造对应的真实后端客户端）。
func WithDriver(d sandbox.Driver) Option {
	return func(o *buildOptions) {
		if d == nil {
			return
		}
		if o.overrides == nil {
			o.overrides = make(map[string]sandbox.Driver)
		}
		o.overrides[d.Name()] = d
	}
}

// WithoutLegacyDrivers 不自动追加 legacy Manager 的四个 Driver。
func WithoutLegacyDrivers() Option {
	return func(o *buildOptions) { o.skipLegacy = true }
}

// WithServiceOptions 透传额外的 sandbox.ServiceOption（如 WithNetworkDefaults）。
func WithServiceOptions(opts ...sandbox.ServiceOption) Option {
	return func(o *buildOptions) { o.extraOptions = append(o.extraOptions, opts...) }
}

// WithMicroVMConfig 覆盖 microvm Driver 的扩展配置（资产目录、内核路径等；测试与 CLI 使用）。
func WithMicroVMConfig(cfg microvm.Config) Option {
	return func(o *buildOptions) { o.microvmCfg = &cfg }
}

// WithNetworkDisabledDefault 覆盖沙箱全局默认禁网快照（主要供独立测试与 CLI 使用）。
func WithNetworkDisabledDefault(v bool) Option {
	return func(o *buildOptions) { o.netDisabled = &v }
}

// Bundle 持有装配出的 SandboxService 及其附属资源（壳池后台协程、SQLite 账本）的生命周期。
type Bundle struct {
	Service *sandbox.Service
	closers []func(context.Context) error
	once    sync.Once
}

// Close 关闭底层 Service（释放会话与账本）并停止壳池等后台组件，幂等可重入。
func (b *Bundle) Close(ctx context.Context) error {
	var err error
	b.once.Do(func() {
		if b.Service != nil {
			_ = b.Service.Close(ctx)
		}
		for _, fn := range b.closers {
			if fn != nil {
				_ = fn(ctx)
			}
		}
	})
	return err
}

type bundleService struct {
	*sandbox.Service
	bundle *Bundle
}

func (s *bundleService) Close(ctx context.Context) error { return s.bundle.Close(ctx) }

// ManagedService 返回同时实现 sandbox.SandboxService 与 io.Closer 语义（Close(ctx)）的门面。
func (b *Bundle) ManagedService() sandbox.SandboxService {
	return &bundleService{Service: b.Service, bundle: b}
}

func driverK8sClientConfig(dc sandbox.DriverConfig, fallbackNS string) k8sclient.Config {
	ns := dc.Namespace
	if ns == "" {
		ns = fallbackNS
	}
	return k8sclient.Config{
		Kubeconfig: dc.Kubeconfig,
		Context:    dc.Context,
		Namespace:  ns,
		Timeout:    30 * time.Second,
		UserAgent:  "claude-go-sandbox/1.0",
	}
}

// Build 按 cfg.Drivers 中 Enabled=true 的项构造新后端 Driver，并按需追加 legacy Driver 与账本。
func Build(cfg sandbox.ServiceConfig, legacy *sandbox.Manager, opts ...Option) (*Bundle, error) {
	bo := &buildOptions{}
	for _, opt := range opts {
		if opt != nil {
			opt(bo)
		}
	}
	cur := sandbox.CurrentConfig()
	netDisabledDefault := cur.NetworkDisabled
	if bo.netDisabled != nil {
		netDisabledDefault = *bo.netDisabled
	}

	// 固定默认注册顺序：新容器后端在前，legacy 在后（显式 PreferredDrivers / DefaultOrder 会覆盖该顺序）。
	order := []string{"k8s-dynamic-shell", "k8s-pod"}
	drivers := make(map[string]sandbox.Driver)
	var closers []func(context.Context) error

	for _, name := range order {
		if d := bo.overrides[name]; d != nil {
			drivers[name] = d
			continue
		}
		dc, ok := cfg.Drivers[name]
		if !ok || !dc.Enabled {
			continue
		}
		ns := dc.Namespace
		if ns == "" {
			ns = cur.K8S.Namespace
		}
		if ns == "" {
			ns = "claude-go-sandbox"
		}
		kcCfg := driverK8sClientConfig(dc, ns)
		kc, err := k8sclient.New(kcCfg)
		if err != nil {
			return nil, fmt.Errorf("build %s k8s client: %w", name, err)
		}
		img := dc.Image
		if img == "" {
			img = cur.DefaultImage
		}
		if img == "" {
			img = "golang:1.24"
		}
		sa := dc.ServiceAccount
		if sa == "" {
			sa = "claude-go-sandbox"
		}
		outMax := cur.OutputMaxBytes
		previewMax := cur.PreviewMaxBytes
		logMax := cur.LogMaxBytes
		defTimeout := time.Duration(dc.DefaultTimeoutSeconds) * time.Second
		if defTimeout <= 0 {
			defTimeout = 30 * time.Second
		}

		switch name {
		case "k8s-pod":
			d, err := k8spod.NewDriver(k8spod.Config{
				Client:             kc,
				Namespace:          ns,
				ServiceAccount:     sa,
				Image:              img,
				Images:             dc.Images,
				RuntimeClass:       dc.RuntimeClass,
				PVCName:            dc.PVCName,
				WorkspaceMountPath: dc.WorkspaceMountPath,
				DefaultTimeout:     defTimeout,
				OutputMaxBytes:     outMax,
				PreviewMaxBytes:    previewMax,
				LogMaxBytes:        logMax,
				NetworkDisabled:    netDisabledDefault,
				NodeSelector:       dc.NodeSelector,
			})
			if err != nil {
				return nil, fmt.Errorf("build k8s-pod driver: %w", err)
			}
			drivers[name] = d
		case "k8s-dynamic-shell":
			if dc.SupervisorImage == "" {
				return nil, fmt.Errorf("driver k8s-dynamic-shell requires supervisorImage")
			}
			wsMode := dc.WorkspaceMode
			if wsMode == "" {
				wsMode = sandbox.WorkspaceEmptyDir
			}
			wsMount := dc.WorkspaceMountPath
			if wsMount == "" {
				wsMount = "/workspace"
			}
			dialFn := agentproto.Dial
			if bo.portForward {
				dialFn = NewPortForwardDialer(PortForwardDialConfig{
					API: kc, Namespace: ns, Kubeconfig: dc.Kubeconfig, Context: dc.Context,
				})
			}
			d, err := k8sshell.NewDriver(k8sshell.Config{
				API:                kc,
				Dial:               dialFn,
				Namespace:          ns,
				ServiceAccount:     sa,
				Image:              img,
				Images:             dc.Images,
				SupervisorImage:    dc.SupervisorImage,
				DefaultTimeout:     defTimeout,
				OutputMaxBytes:     outMax,
				PreviewMaxBytes:    previewMax,
				LogMaxBytes:        logMax,
				NetworkDisabled:    netDisabledDefault,
				RuntimeClass:       dc.RuntimeClass,
				NodeSelector:       dc.NodeSelector,
				StateDir:           cur.StateDir,
				WorkspaceMode:      wsMode,
				PVCName:            dc.PVCName,
				WorkspaceMountPath: wsMount,
				Pool:               dc.Pool,
			})
			if err != nil {
				return nil, fmt.Errorf("build k8s-dynamic-shell driver: %w", err)
			}
			drivers[name] = d
			closers = append(closers, d.Close)
		}
	}

	// microvm（QEMU/KVM 硬件虚拟化 + 本地快照温池）：独立于 k8s 后端装配，不影响上方 k8s 循环。
	if _, exists := drivers["microvm"]; !exists {
		dc, ok := cfg.Drivers["microvm"]
		if ok && dc.Enabled {
			mcfg := microvm.Config{
				DefaultTimeout:  time.Duration(dc.DefaultTimeoutSeconds) * time.Second,
				OutputMaxBytes:  cur.OutputMaxBytes,
				PreviewMaxBytes: cur.PreviewMaxBytes,
				LogMaxBytes:     cur.LogMaxBytes,
				NetworkDisabled: netDisabledDefault,
				Pool:            dc.Pool,
			}
			if bo.microvmCfg != nil {
				mcfg = *bo.microvmCfg
				if mcfg.DefaultTimeout <= 0 {
					mcfg.DefaultTimeout = time.Duration(dc.DefaultTimeoutSeconds) * time.Second
				}
				if mcfg.OutputMaxBytes <= 0 {
					mcfg.OutputMaxBytes = cur.OutputMaxBytes
				}
				if mcfg.PreviewMaxBytes <= 0 {
					mcfg.PreviewMaxBytes = cur.PreviewMaxBytes
				}
				if mcfg.LogMaxBytes <= 0 {
					mcfg.LogMaxBytes = cur.LogMaxBytes
				}
				if mcfg.Pool.MaxShells <= 0 {
					mcfg.Pool = dc.Pool
				}
				mcfg.NetworkDisabled = mcfg.NetworkDisabled || netDisabledDefault
			}
			d, err := microvm.NewDriver(mcfg)
			if err != nil {
				for _, fn := range closers {
					_ = fn(context.Background())
				}
				return nil, fmt.Errorf("build microvm driver: %w", err)
			}
			drivers["microvm"] = d
			closers = append(closers, d.Close)
		}
	}

	if !bo.skipLegacy && legacy != nil {
		for _, d := range sandbox.NewDefaultLegacyDrivers(legacy) {
			drivers[d.Name()] = d
		}
	}
	// 其余通过 WithDriver 注入的非标准命名 Driver 也全部注册。
	for name, d := range bo.overrides {
		if _, exists := drivers[name]; !exists {
			drivers[name] = d
		}
	}
	if len(drivers) == 0 {
		return nil, fmt.Errorf("no sandbox drivers enabled or registered")
	}

	var svcOpts []sandbox.ServiceOption
	svcOpts = append(svcOpts, sandbox.WithNetworkDefaults(netDisabledDefault, cur.AllowUnsafeFallback))
	if cfg.Ledger.Enabled == nil || *cfg.Ledger.Enabled {
		lPath := cfg.Ledger.Path
		if lPath == "" && cur.StateDir != "" {
			lPath = filepath.Join(cur.StateDir, "sandbox-ledger.db")
		}
		if lPath != "" {
			st, err := ledger.NewSQLite(lPath)
			if err != nil {
				return nil, fmt.Errorf("open sandbox ledger: %w", err)
			}
			svcOpts = append(svcOpts, sandbox.WithLedger(st))
		}
	}
	svcOpts = append(svcOpts, bo.extraOptions...)

	ordered := make([]sandbox.Driver, 0, len(drivers))
	seen := map[string]bool{}
	addD := func(d sandbox.Driver) {
		if d == nil || seen[d.Name()] {
			return
		}
		seen[d.Name()] = true
		ordered = append(ordered, d)
	}
	for _, n := range order {
		addD(drivers[n])
	}
	addD(drivers["microvm"])
	// 保证 slice 顺序稳定：把 legacy 固定序排在新后端之后。
	if legacy != nil && !bo.skipLegacy {
		for _, d := range sandbox.NewDefaultLegacyDrivers(legacy) {
			addD(drivers[d.Name()])
		}
	}
	// 剩余通过 WithDriver 注入的 Driver 全部注册（map 遍历顺序不影响正确性，因为 DefaultOrder 才决定默认路由）。
	for _, d := range drivers {
		addD(d)
	}

	svc, err := sandbox.NewSandboxService(cfg, ordered, svcOpts...)
	if err != nil {
		for _, fn := range closers {
			_ = fn(context.Background())
		}
		return nil, err
	}
	return &Bundle{Service: svc, closers: closers}, nil
}

// BuildDefault 是常规进程级装配入口（返回 SandboxService 接口，Close 时一并关闭壳池）。
func BuildDefault(cfg sandbox.ServiceConfig, legacy *sandbox.Manager, opts ...Option) (sandbox.SandboxService, error) {
	b, err := Build(cfg, legacy, opts...)
	if err != nil {
		return nil, err
	}
	return b.ManagedService(), nil
}
