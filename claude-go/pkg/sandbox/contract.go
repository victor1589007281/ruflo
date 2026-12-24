package sandbox

import (
	"context"
	"errors"
	"io"
	"time"
)

// v2.0 统一会话沙箱契约（与 docs/agent-runtime-target-state-plan.md §5.1 对齐）。
// 核心接口保持小：具体后端只实现真正支持的可选能力接口。

var (
	ErrCapabilityMissing = errors.New("sandbox capability missing")
	ErrLeaseFenced       = errors.New("sandbox lease fenced")
	ErrInstanceNotFound  = errors.New("sandbox instance not found")
	ErrPoolExhausted     = errors.New("sandbox pool exhausted")
)

// IsolationClass 隔离等级。
type IsolationClass string

const (
	IsolationProcess         IsolationClass = "process"
	IsolationCgroup          IsolationClass = "cgroup"
	IsolationContainer       IsolationClass = "container"
	IsolationSandboxedKernel IsolationClass = "sandboxed-kernel"
	IsolationMicroVM         IsolationClass = "microvm"
)

// AcquirePath 获取实例路径（诚实上报池命中/现场新建/恢复/旧路径，绝不粉饰）。
const (
	AcquirePoolHit        = "pool-hit"
	AcquireRestoreLocal   = "restore-local"
	AcquireRestoreRemote  = "restore-remote"
	AcquireShellProvision = "shell-provision"
	AcquireNewPod         = "new-pod"
	AcquireLegacy         = "legacy"
)

// PoolMode 池领取策略。
type PoolMode string

const (
	PoolAuto         PoolMode = "auto"
	PoolRequireWarm  PoolMode = "require-warm"
	PoolOnDemandOnly PoolMode = "on-demand-only"
)

// 工作区模式。
const (
	WorkspacePVC      = "pvc"
	WorkspaceGit      = "git"
	WorkspaceEmptyDir = "emptyDir"
	WorkspaceLocal    = "local"
	WorkspaceNone     = "none"
)

// 信任域。
const (
	TrustDomainInternal  = "trusted-internal"
	TrustDomainTeam      = "team-trusted"
	TrustDomainUntrusted = "untrusted"
)

// SandboxService 面向 Engine、BashTool、Team 验证与 CLI 的统一门面。
type SandboxService interface {
	Acquire(ctx context.Context, spec AcquireSpec) (Instance, error)
	Get(ctx context.Context, id string, lease Lease) (Instance, error)
	Run(ctx context.Context, spec CommandSpec) (*CommandResult, error)
}

// Instance 绑定单一租约的可执行实例；同租约内是否复用容器由 Capabilities.SessionReuse 决定。
type Instance interface {
	ID() string
	Lease() Lease
	Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error)
	ReadFile(ctx context.Context, path string, w io.Writer) error
	WriteFile(ctx context.Context, path string, r io.Reader) error
	// Release 幂等；返回语义为 release_ack（已 fence 新 exec 并下发停止），不承诺后台清尾已完成。
	Release(ctx context.Context) error
}

// PauseResumer 支持暂停并产出检查点的后端实现。
type PauseResumer interface {
	Pause(ctx context.Context) (CheckpointRef, error)
}

// LeaseResumer 支持从持久 checkpoint 恢复的后端实现。
type LeaseResumer interface {
	Resume(ctx context.Context, ref CheckpointRef, policy ResumePolicy) (Instance, error)
}

// WorkspaceFinalizer 收集 diff、测试报告与显式声明产物。
type WorkspaceFinalizer interface {
	CollectArtifacts(ctx context.Context, into io.Writer) (ArtifactManifest, error)
}

// Driver 每个后端唯一的获取实例入口。
type Driver interface {
	Name() string
	Probe(ctx context.Context) ProbeResult
	Capabilities(ctx context.Context) Capabilities
	Acquire(ctx context.Context, spec DriverAcquireSpec) (Instance, error)
	Inspect(ctx context.Context, id string) (InstanceStatus, error)
	Destroy(ctx context.Context, id string, reason string) error
}

// Lease 一次租约绑定；Epoch 单调递增，用于跨组件 fence 旧请求。
type Lease struct {
	ID          string    `json:"id"`
	SandboxID   string    `json:"sandboxId"`
	Epoch       uint64    `json:"epoch"`
	ExpiresAt   time.Time `json:"expiresAt"`
	TrustDomain string    `json:"trustDomain"`
	Driver      string    `json:"driver,omitempty"`
	SessionID   string    `json:"sessionId,omitempty"`
}

// GitWorkspaceSpec git 工作区来源。
type GitWorkspaceSpec struct {
	Remote  string `json:"remote,omitempty"`
	Branch  string `json:"branch,omitempty"`
	BaseRef string `json:"baseRef,omitempty"`
}

// WorkspaceSpec 沙箱内工作区描述（Cwd 指沙箱内路径，不是控制面本机路径）。
type WorkspaceSpec struct {
	Mode       string            `json:"mode,omitempty"`
	PVCName    string            `json:"pvcName,omitempty"`
	SubPath    string            `json:"subPath,omitempty"`
	MountPath  string            `json:"mountPath,omitempty"`
	Git        *GitWorkspaceSpec `json:"git,omitempty"`
	QuotaBytes int64             `json:"quotaBytes,omitempty"`
	Generation int64             `json:"generation,omitempty"`
}

// ResourceSpec 实例/命令资源申请（0 表示继承会话或配置默认）。
type ResourceSpec struct {
	CPUMillis      int64         `json:"cpuMillis,omitempty"`
	MemoryMB       int           `json:"memoryMB,omitempty"`
	PidsMax        int           `json:"pidsMax,omitempty"`
	Timeout        time.Duration `json:"timeout,omitempty"`
	OutputMaxBytes int64         `json:"outputMaxBytes,omitempty"`
}

// AcquireSpec 外部调用方传入的获取请求。
type AcquireSpec struct {
	TenantID            string            `json:"tenantId,omitempty"`
	SessionID           string            `json:"sessionId,omitempty"`
	Team                string            `json:"team,omitempty"`
	Role                string            `json:"role,omitempty"`
	TrustDomain         string            `json:"trustDomain,omitempty"`
	Purpose             string            `json:"purpose,omitempty"`
	RequireIsolation    bool              `json:"requireIsolation,omitempty"`
	MinIsolation        IsolationClass    `json:"minIsolation,omitempty"`
	AllowFallback       bool              `json:"allowFallback,omitempty"`
	AllowUnsafeFallback bool              `json:"allowUnsafeFallback,omitempty"`
	PoolMode            PoolMode          `json:"poolMode,omitempty"`
	NetworkMode         NetworkMode       `json:"networkMode,omitempty"`
	NetworkDisabled     bool              `json:"networkDisabled,omitempty"` // 旧兼容 bool
	Image               string            `json:"image,omitempty"`
	TemplateRef         string            `json:"templateRef,omitempty"`
	Resources           ResourceSpec      `json:"resources,omitempty"`
	Workspace           WorkspaceSpec     `json:"workspace,omitempty"`
	Cwd                 string            `json:"cwd,omitempty"` // 沙箱内 cwd
	RuntimeClass        string            `json:"runtimeClass,omitempty"`
	LeaseTTL            time.Duration     `json:"leaseTtl,omitempty"`
	MaxIdleTTL          time.Duration     `json:"maxIdleTtl,omitempty"`
	InstanceReuse       string            `json:"instanceReuse,omitempty"` // "lease" | "per_command"
	PreferredDrivers    []string          `json:"preferredDrivers,omitempty"`
	IdempotencyKey      string            `json:"idempotencyKey,omitempty"`
	Labels              map[string]string `json:"labels,omitempty"`
}

// DriverAcquireSpec 路由层选定 Driver 后传入 Driver 的请求。
type DriverAcquireSpec struct {
	AcquireSpec
	DriverName string `json:"driverName"`
	BucketKey  string `json:"bucketKey,omitempty"`
}

// InstanceStatus 实例/槽位状态快照。
type InstanceStatus struct {
	ID               string         `json:"id"`
	Driver           string         `json:"driver"`
	Phase            string         `json:"phase"` // Preparing|IdleClean|Active|CleaningSlot|Retiring|Running|Failed|Terminated
	Lease            Lease          `json:"lease"`
	AcquirePath      string         `json:"acquirePath,omitempty"`
	FallbackFrom     string         `json:"fallbackFrom,omitempty"`
	TrustDomain      string         `json:"trustDomain,omitempty"`
	IsolationClass   IsolationClass `json:"isolationClass,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
	ReadyAt          time.Time      `json:"readyAt,omitempty"`
	LastUsedAt       time.Time      `json:"lastUsedAt,omitempty"`
	ReleaseAckMs     float64        `json:"releaseAckMs,omitempty"`
	SlotRecyclableMs float64        `json:"slotRecyclableMs,omitempty"`
	ContainerName    string         `json:"containerName,omitempty"` // k8s-dynamic-shell 当前动态容器名
	Detail           string         `json:"detail,omitempty"`
}

// CheckpointRef 检查点引用。
type CheckpointRef struct {
	ID        string    `json:"id"`
	Driver    string    `json:"driver"`
	URI       string    `json:"uri,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// ResumePolicy 恢复策略。
type ResumePolicy struct {
	TrustDomain  string        `json:"trustDomain,omitempty"`
	LeaseTTL     time.Duration `json:"leaseTtl,omitempty"`
	RequireClean bool          `json:"requireClean,omitempty"`
}

// ArtifactEntry 单个产物元信息。
type ArtifactEntry struct {
	Path      string `json:"path"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256,omitempty"`
}

// ArtifactManifest 产物清单。
type ArtifactManifest struct {
	SandboxID string          `json:"sandboxId"`
	CreatedAt time.Time       `json:"createdAt"`
	Entries   []ArtifactEntry `json:"entries"`
}

// LedgerRecord 租约账本持久化记录（不含原始敏感 token/环境变量）。
type LedgerRecord struct {
	LeaseID       string
	SandboxID     string
	Driver        string
	Epoch         uint64
	TrustDomain   string
	OwnerHash     string
	State         string // active|release_ack|recyclable|retired|failed
	Namespace     string
	PodName       string
	ContainerName string
	CreatedAt     time.Time
	ExpiresAt     time.Time
	ReleaseAckAt  time.Time
	RecyclableAt  time.Time
	Detail        string
}

// Ledger 租约账本接口（由 pkg/sandbox/ledger 提供 SQLite 实现，Service 可选注入）。
type Ledger interface {
	Put(ctx context.Context, rec LedgerRecord) error
	Get(ctx context.Context, leaseID string) (*LedgerRecord, error)
	UpdateState(ctx context.Context, leaseID string, expectedEpoch uint64, state string, detail string) error
	ListActive(ctx context.Context) ([]LedgerRecord, error)
	Close() error
}
