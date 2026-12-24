package sandbox

import (
	"os"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/metrics"
)

type BoolPtr = *bool

type Config struct {
	Enabled             BoolPtr      `json:"enabled,omitempty"`
	Mode                string       `json:"mode,omitempty"` // auto|native-cgroupv2|docker|k8s|process
	RequiredForTeam     BoolPtr      `json:"requiredForTeam,omitempty"`
	AllowUnsafeFallback bool         `json:"allowUnsafeFallback,omitempty"`
	DefaultImage        string       `json:"defaultImage,omitempty"`
	NetworkDisabled     BoolPtr      `json:"networkDisabled,omitempty"`
	OutputMaxBytes      int64        `json:"outputMaxBytes,omitempty"`
	PreviewMaxBytes     int          `json:"previewMaxBytes,omitempty"`
	LogMaxBytes         int64        `json:"logMaxBytes,omitempty"`
	PidsMax             int          `json:"pidsMax,omitempty"`
	MetricsEnabled      BoolPtr      `json:"metricsEnabled,omitempty"`
	StateDir            string       `json:"-"`
	Docker              DockerConfig `json:"docker,omitempty"`
	Native              NativeConfig `json:"native,omitempty"`
	K8S                 K8SConfig    `json:"k8s,omitempty"`
	// v2.0 灰度与服务化配置段（与 docs §13.1 的键路径对应）。
	Service          ServiceConfig           `json:"service,omitempty"`           // sandbox.service.enabled 等
	Bash             ViaServiceConfig        `json:"bash,omitempty"`              // sandbox.bash.via_service
	CoderVerify      ViaServiceConfig        `json:"coder_verify,omitempty"`      // sandbox.coder_verify.via_service
	TeamVerification TeamVerificationConfig  `json:"team_verification,omitempty"` // sandbox.team_verification.driver
	Drivers          map[string]DriverConfig `json:"driver,omitempty"`            // sandbox.driver."k8s-pod".enabled 等
	Ledger           LedgerConfig            `json:"ledger,omitempty"`            // sandbox.ledger.path 等
	Resolved         runtimeConfig           `json:"-"`
}

// ViaServiceConfig 灰度开关（via_service 与规划文档键名一致）。
type ViaServiceConfig struct {
	ViaService bool `json:"via_service,omitempty"`
}

// TeamVerificationConfig Team 验证路由配置。
type TeamVerificationConfig struct {
	Driver        string              `json:"driver,omitempty"` // 空或 "legacy" 走旧 DefaultManager 路径
	ByTrustDomain map[string][]string `json:"by_trust_domain,omitempty"`
	AllowFallback bool                `json:"allow_fallback,omitempty"`
}

// PoolSectionConfig 壳池水位配置（F9a）。
type PoolSectionConfig struct {
	MinIdleShells        int `json:"minIdleShells,omitempty"`
	MaxShells            int `json:"maxShells,omitempty"`
	MaxShellsPerNode     int `json:"maxShellsPerNode,omitempty"`
	ReplenishConcurrency int `json:"replenishConcurrency,omitempty"`
	MaxShellAgeSeconds   int `json:"maxShellAgeSeconds,omitempty"`
	MaxIdleSeconds       int `json:"maxIdleSeconds,omitempty"`
}

// DriverConfig 单个新后端 Driver 的配置段。
type DriverConfig struct {
	Enabled               bool              `json:"enabled,omitempty"`
	Kubeconfig            string            `json:"kubeconfig,omitempty"`
	Context               string            `json:"context,omitempty"`
	Namespace             string            `json:"namespace,omitempty"`
	ServiceAccount        string            `json:"serviceAccount,omitempty"`
	Image                 string            `json:"image,omitempty"`
	Images                []string          `json:"images,omitempty"`
	SupervisorImage       string            `json:"supervisorImage,omitempty"`
	RuntimeClass          string            `json:"runtimeClass,omitempty"`
	NodeSelector          map[string]string `json:"nodeSelector,omitempty"`
	PVCName               string            `json:"pvcName,omitempty"`
	WorkspaceMode         string            `json:"workspaceMode,omitempty"`
	WorkspaceMountPath    string            `json:"workspaceMountPath,omitempty"`
	DefaultTimeoutSeconds int               `json:"defaultTimeoutSeconds,omitempty"`
	Pool                  PoolSectionConfig `json:"pool,omitempty"`
}

// LedgerConfig 租约账本配置。
type LedgerConfig struct {
	Enabled *bool  `json:"enabled,omitempty"`
	Path    string `json:"path,omitempty"`
}

// ServiceConfig SandboxService 实例配置快照来源（实例创建后自持快照，不随全局 Configure 重建）。
type ServiceConfig struct {
	Enabled                bool                    `json:"enabled,omitempty"`
	AllowUnsafeFallback    bool                    `json:"allow_unsafe_fallback,omitempty"`
	ProbeTTLSeconds        int                     `json:"probeTtlSeconds,omitempty"`
	DefaultLeaseTTLSeconds int                     `json:"defaultLeaseTtlSeconds,omitempty"`
	SessionIdleTTLSeconds  int                     `json:"sessionIdleTtlSeconds,omitempty"`
	DefaultDriver          string                  `json:"defaultDriver,omitempty"`
	DefaultOrder           []string                `json:"defaultOrder,omitempty"`
	ByTrustDomain          map[string][]string     `json:"byTrustDomain,omitempty"`
	Ledger                 LedgerConfig            `json:"ledger,omitempty"`
	Drivers                map[string]DriverConfig `json:"drivers,omitempty"` // 由 Configure 合并顶层 sandbox.driver
}

func cloneDriverConfigMap(in map[string]DriverConfig) map[string]DriverConfig {
	if in == nil {
		return nil
	}
	out := make(map[string]DriverConfig, len(in))
	for k, v := range in {
		v.Images = append([]string(nil), v.Images...)
		if v.NodeSelector != nil {
			ns := make(map[string]string, len(v.NodeSelector))
			for kk, vv := range v.NodeSelector {
				ns[kk] = vv
			}
			v.NodeSelector = ns
		}
		out[k] = v
	}
	return out
}

func cloneServiceConfig(in ServiceConfig) ServiceConfig {
	out := in
	out.DefaultOrder = append([]string(nil), in.DefaultOrder...)
	if in.ByTrustDomain != nil {
		m := make(map[string][]string, len(in.ByTrustDomain))
		for k, v := range in.ByTrustDomain {
			m[k] = append([]string(nil), v...)
		}
		out.ByTrustDomain = m
	}
	out.Drivers = cloneDriverConfigMap(in.Drivers)
	return out
}

type DockerConfig struct {
	Image                  string `json:"image,omitempty"`
	DisableAutoPull        bool   `json:"disableAutoPull,omitempty"`
	KeepSandboxOnFailure   bool   `json:"keepSandboxOnFailure,omitempty"`
	TempSize               string `json:"tempSize,omitempty"`
	UseCurrentDockerDaemon bool   `json:"useCurrentDockerDaemon,omitempty"`
}

type NativeConfig struct {
	BasePath string `json:"basePath,omitempty"`
}

type K8SConfig struct {
	Enabled                 BoolPtr `json:"enabled,omitempty"`
	Context                 string  `json:"context,omitempty"`
	Kubeconfig              string  `json:"kubeconfig,omitempty"`
	Namespace               string  `json:"namespace,omitempty"`
	ServiceAccount          string  `json:"serviceAccount,omitempty"`
	Image                   string  `json:"image,omitempty"`
	WorkspacePVC            string  `json:"workspacePVC,omitempty"`
	WorkspaceSubPath        string  `json:"workspaceSubPath,omitempty"`
	WorkspaceMountPath      string  `json:"workspaceMountPath,omitempty"`
	TTLSecondsAfterFinished int32   `json:"ttlSecondsAfterFinished,omitempty"`
}

type runtimeConfig struct {
	Enabled             bool
	Mode                string
	RequiredForTeam     bool
	AllowUnsafeFallback bool
	DefaultImage        string
	NetworkDisabled     bool
	OutputMaxBytes      int64
	PreviewMaxBytes     int
	LogMaxBytes         int64
	PidsMax             int
	MetricsEnabled      bool
	StateDir            string
	Docker              DockerConfig
	Native              NativeConfig
	K8S                 K8SConfig
	Service             ServiceConfig
	Bash                ViaServiceConfig
	CoderVerify         ViaServiceConfig
	TeamVerification    TeamVerificationConfig
}

var (
	configMu      sync.RWMutex
	currentConfig = defaultRuntimeConfig()
)

// defaultRuntimeConfig 返回沙箱的内置默认配置 (启用 / auto 模式 / 团队必需 / 禁网 /
// 输出 4MiB、预览 128KiB、日志 16MiB / pids 256 / 开指标)。
// Configure 每次都从这里起步再叠加, 所以这里的值就是"未配置项"的实际取值。
func defaultRuntimeConfig() runtimeConfig {
	return runtimeConfig{
		Enabled:             true,
		Mode:                "auto",
		RequiredForTeam:     true,
		AllowUnsafeFallback: false,
		NetworkDisabled:     true,
		OutputMaxBytes:      4 * 1024 * 1024,
		PreviewMaxBytes:     128 * 1024,
		LogMaxBytes:         16 * 1024 * 1024,
		PidsMax:             256,
		MetricsEnabled:      true,
		Docker: DockerConfig{
			Image:    "golang:1.24",
			TempSize: "512m",
		},
		K8S: K8SConfig{
			Namespace:               "claude-go-sandbox",
			WorkspaceMountPath:      "/workspace",
			TTLSecondsAfterFinished: 3600,
		},
	}
}

// Configure 用传入的 Config 覆盖当前沙箱配置, 并让 manager 重新解析。
//
// 注意：语义是**整体替换而非增量合并** —— 每次从 defaultRuntimeConfig() 起步, 只把
// 本次显式给出的项盖上去, 没给的项一律回到默认值 (含 next.StateDir = cfg.StateDir
// 这种无条件赋值)。因此两次 Configure 之间不会保留上一次的调整。
//
// 这也是"零值即未设置"这一约定的来源: 字符串空、数值 <=0 都当作没配; 指针字段
// (BoolPtr) 用 nil 区分"没配"与"显式配成 false", 其余裸 bool 字段只能表达"开",
// 想显式关掉一个默认开的开关时它们做不到 (默认值本身就是关的, 所以当前不构成问题)。
func Configure(cfg Config) {
	configMu.Lock()
	defer configMu.Unlock()

	next := defaultRuntimeConfig()
	if cfg.Enabled != nil {
		next.Enabled = *cfg.Enabled
	}
	if cfg.Mode != "" {
		next.Mode = cfg.Mode
	}
	if cfg.RequiredForTeam != nil {
		next.RequiredForTeam = *cfg.RequiredForTeam
	}
	if cfg.AllowUnsafeFallback {
		next.AllowUnsafeFallback = true
	}
	if cfg.DefaultImage != "" {
		next.DefaultImage = cfg.DefaultImage
		next.Docker.Image = cfg.DefaultImage
	}
	if cfg.NetworkDisabled != nil {
		next.NetworkDisabled = *cfg.NetworkDisabled
	}
	if cfg.OutputMaxBytes > 0 {
		next.OutputMaxBytes = cfg.OutputMaxBytes
	}
	if cfg.PreviewMaxBytes > 0 {
		next.PreviewMaxBytes = cfg.PreviewMaxBytes
	}
	if cfg.LogMaxBytes > 0 {
		next.LogMaxBytes = cfg.LogMaxBytes
	}
	if cfg.PidsMax > 0 {
		next.PidsMax = cfg.PidsMax
	}
	if cfg.MetricsEnabled != nil {
		next.MetricsEnabled = *cfg.MetricsEnabled
	}
	next.StateDir = cfg.StateDir
	if cfg.Docker.Image != "" {
		next.Docker.Image = cfg.Docker.Image
	}
	if cfg.Docker.TempSize != "" {
		next.Docker.TempSize = cfg.Docker.TempSize
	}
	next.Docker.DisableAutoPull = cfg.Docker.DisableAutoPull
	next.Docker.KeepSandboxOnFailure = cfg.Docker.KeepSandboxOnFailure
	next.Docker.UseCurrentDockerDaemon = cfg.Docker.UseCurrentDockerDaemon
	if cfg.Native.BasePath != "" {
		next.Native.BasePath = cfg.Native.BasePath
	}
	if cfg.K8S.Enabled != nil {
		next.K8S.Enabled = cfg.K8S.Enabled
	}
	if cfg.K8S.Context != "" {
		next.K8S.Context = cfg.K8S.Context
	}
	if cfg.K8S.Kubeconfig != "" {
		next.K8S.Kubeconfig = cfg.K8S.Kubeconfig
	}
	if cfg.K8S.Namespace != "" {
		next.K8S.Namespace = cfg.K8S.Namespace
	}
	if cfg.K8S.ServiceAccount != "" {
		next.K8S.ServiceAccount = cfg.K8S.ServiceAccount
	}
	if cfg.K8S.Image != "" {
		next.K8S.Image = cfg.K8S.Image
	}
	if cfg.K8S.WorkspacePVC != "" {
		next.K8S.WorkspacePVC = cfg.K8S.WorkspacePVC
	}
	if cfg.K8S.WorkspaceSubPath != "" {
		next.K8S.WorkspaceSubPath = cfg.K8S.WorkspaceSubPath
	}
	if cfg.K8S.WorkspaceMountPath != "" {
		next.K8S.WorkspaceMountPath = cfg.K8S.WorkspaceMountPath
	}
	if cfg.K8S.TTLSecondsAfterFinished > 0 {
		next.K8S.TTLSecondsAfterFinished = cfg.K8S.TTLSecondsAfterFinished
	}
	scfg := cfg.Service
	if scfg.Drivers == nil {
		scfg.Drivers = map[string]DriverConfig{}
	}
	for k, v := range cfg.Drivers {
		scfg.Drivers[k] = v
	}
	if scfg.ByTrustDomain == nil && len(cfg.TeamVerification.ByTrustDomain) > 0 {
		scfg.ByTrustDomain = cfg.TeamVerification.ByTrustDomain
	}
	if scfg.DefaultDriver == "" && cfg.TeamVerification.Driver != "" && cfg.TeamVerification.Driver != "legacy" {
		scfg.DefaultDriver = cfg.TeamVerification.Driver
	}
	scfg.Ledger = cfg.Ledger
	scfg.AllowUnsafeFallback = scfg.AllowUnsafeFallback || next.AllowUnsafeFallback
	next.Service = cloneServiceConfig(scfg)
	next.Bash = cfg.Bash
	next.CoderVerify = cfg.CoderVerify
	next.TeamVerification = cfg.TeamVerification
	currentConfig = next
	resetDefaultManager()
}

// CurrentConfig 返回当前生效的运行时配置快照 (读锁下拷贝值, 调用方拿到的是副本)。
func CurrentConfig() runtimeConfig {
	configMu.RLock()
	defer configMu.RUnlock()
	cp := currentConfig
	cp.Service = cloneServiceConfig(currentConfig.Service)
	return cp
}

// ServiceEnabled 报告统一 SandboxService 总开关（环境变量可覆盖配置，便于灰度与回滚演练）。
func ServiceEnabled() bool {
	if v, ok := lookupBoolEnv("CLAUDE_GO_SANDBOX_SERVICE_ENABLED"); ok {
		return v
	}
	return CurrentConfig().Service.Enabled
}

// BashViaServiceEnabled 报告 Bash 工具是否走注入的 ToolSandbox。
func BashViaServiceEnabled() bool {
	if v, ok := lookupBoolEnv("CLAUDE_GO_SANDBOX_BASH_VIA_SERVICE"); ok {
		return v && ServiceEnabled()
	}
	return ServiceEnabled() && CurrentConfig().Bash.ViaService
}

// CoderVerifyViaServiceEnabled 报告 Coder 验证是否走 SandboxService。
func CoderVerifyViaServiceEnabled() bool {
	if v, ok := lookupBoolEnv("CLAUDE_GO_SANDBOX_CODER_VERIFY_VIA_SERVICE"); ok {
		return v
	}
	return ServiceEnabled() && CurrentConfig().CoderVerify.ViaService
}

func lookupBoolEnv(key string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(key))) {
	case "1", "true", "yes", "on":
		return true, true
	case "0", "false", "no", "off":
		return false, true
	default:
		return false, false
	}
}

// ResetConfigForTest 把配置与 manager 一起复位到默认值, 供测试用例之间清理全局状态。
func ResetConfigForTest() {
	configMu.Lock()
	currentConfig = defaultRuntimeConfig()
	configMu.Unlock()
	resetActiveMetrics()
	resetDefaultManager()
}

// MetricsCollector 按当前配置返回指标收集器: 关闭指标时返回 nil; 配了 StateDir 就
// 落到该目录的独立 collector, 否则用进程级全局 collector。
var metricsCollectorCache = struct {
	sync.Mutex
	byDir map[string]*metrics.Collector
}{byDir: make(map[string]*metrics.Collector)}

func MetricsCollector() *metrics.Collector {
	cfg := CurrentConfig()
	if !cfg.MetricsEnabled {
		return nil
	}
	if cfg.StateDir != "" {
		// 同一 StateDir 复用同一个 Collector：避免每次指标事件都重建内存索引并重复 MkdirAll，
		// 同时保证进程内 Summary/cumul 统计连续；JSONL 仍是同一文件追加。
		metricsCollectorCache.Lock()
		defer metricsCollectorCache.Unlock()
		if c := metricsCollectorCache.byDir[cfg.StateDir]; c != nil {
			return c
		}
		c := metrics.NewCollector(cfg.StateDir)
		metricsCollectorCache.byDir[cfg.StateDir] = c
		return c
	}
	return metrics.GlobalLLMCollector()
}
