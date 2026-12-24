// Package k8sshell 实现基于 K8s v1.38 DynamicContainers（pods/dynamic 子资源）的动态壳沙箱 Driver（F6b）
// 与信任域隔离的壳池（F9a）。预置壳 Pod 环境（init 拷贝静态 supervisor + 常驻 keeper 保持 Pod/netns 稳定），
// 领取时通过 pods/dynamic 动态增删独立的 worker 容器并在其中运行 supervisor 执行用户命令。
package k8sshell

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strconv"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/sandbox"
	"github.com/anthropic/claude-go/pkg/sandbox/agentproto"
	"github.com/anthropic/claude-go/pkg/sandbox/k8sclient"
)

// DriverName 与 Runtime 名称统一使用 "k8s-dynamic-shell"，便于面板横向对比一行对应一个后端。
const DriverName = "k8s-dynamic-shell"

// ShellAPI 是 k8sclient.API 的窄子集（方法签名逐字一致，*k8sclient.Client 天然满足），便于单测注入内存 fake。
type ShellAPI interface {
	Namespace() string
	GetPod(ctx context.Context, ns, name string) (*k8sclient.Pod, error)
	GetPodRaw(ctx context.Context, ns, name string) (map[string]any, error)
	CreatePod(ctx context.Context, ns string, pod *k8sclient.Pod) (*k8sclient.Pod, error)
	DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error
	UpdatePodDynamic(ctx context.Context, ns, name string, mutate func(rawPod map[string]any) error) (*k8sclient.Pod, error)
	ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*k8sclient.PodList, error)
	PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error)
	SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error)
	ListNodes(ctx context.Context, labelSelector string) (*k8sclient.NodeList, error)
	CreateNetworkPolicy(ctx context.Context, ns string, np *k8sclient.NetworkPolicy) (*k8sclient.NetworkPolicy, error)
	DeleteNetworkPolicy(ctx context.Context, ns, name string) error
}

// Config 是 k8s-dynamic-shell Driver 的配置。
type Config struct {
	API                ShellAPI
	Dial               func(ctx context.Context, addr, token string) (agentproto.Client, error) // nil 默认 agentproto.Dial
	Namespace          string
	ServiceAccount     string
	Image              string
	Images             []string
	SupervisorImage    string
	Port               int           // 默认 17643
	DefaultTimeout     time.Duration // 默认 30s
	StartupTimeout     time.Duration // 等壳 Ready / 动态容器 Running / Dial 超时，默认 30s
	OutputMaxBytes     int64         // 默认 4MiB
	PreviewMaxBytes    int           // 默认 192KiB
	LogMaxBytes        int64         // 默认 16MiB
	NetworkDisabled    bool
	RuntimeClass       string
	NodeSelector       map[string]string
	StateDir           string // 动态容器日志归档目录根（<StateDir>/sandbox-logs/<shell>/<container>.log）；为空时仅内存归档
	WorkspaceMode      string // 默认 emptyDir；pvc 时用 PVCName；none 不挂工作卷
	PVCName            string
	WorkspaceMountPath string // 默认 /workspace
	Pool               sandbox.PoolSectionConfig
}

// PoolStateCount 是单个壳桶某状态下的壳数快照。
type PoolStateCount struct {
	Bucket      string `json:"bucket"` // 桶 key 的 sha256 前 8 hex（低基数）
	TrustDomain string `json:"trustDomain,omitempty"`
	State       string `json:"state"`
	Count       int    `json:"count"`
}

const (
	labelDriver      = "claude-go.sandbox-driver"
	labelSandbox     = "claude-go.sandbox"
	labelPool        = "claude-go.sandbox-pool"
	labelShellID     = "claude-go.sandbox-shell-id"
	keeperName       = "sbx-keeper"
	initName         = "sbx-init"
	workerPrefix     = "w-"
	volSbxBin        = "sbxbin"
	volWorkspace     = "workspace"
	sbxBinMount      = "/sbxbin"
	workerSbxBinPath = "/opt/sbx"
	supervisorBin    = "/opt/sbx/sandbox-supervisor"
	defaultSupImage  = "claude-go-sandbox-supervisor:latest"
)

// 壳状态（同时作为 sandbox_pool_shells 的 state label 取值，全部 5 种每次快照都发）。
const (
	ShellPreparing    = "preparing"
	ShellIdleClean    = "idle_clean"
	ShellActive       = "active"
	ShellCleaningSlot = "cleaning_slot"
	ShellRetiring     = "retiring"
)

var allShellStates = []string{ShellIdleClean, ShellPreparing, ShellActive, ShellCleaningSlot, ShellRetiring}

var (
	_ sandbox.Driver   = (*Driver)(nil)
	_ sandbox.Instance = (*Instance)(nil)
)

func randHex(nBytes int) string {
	b := make([]byte, nBytes)
	if _, err := rand.Read(b); err == nil {
		return hex.EncodeToString(b)
	}
	// crypto/rand 失败极少见；退化为时间戳哈希，仍保证格式合法。
	sum := sha256.Sum256([]byte(time.Now().UTC().Format(time.RFC3339Nano)))
	return hex.EncodeToString(sum[:nBytes])
}

func sha256Hex(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func shortHash(s string, n int) string {
	h := sha256Hex(s)
	if n > len(h) {
		n = len(h)
	}
	return h[:n]
}

func isStatusCode(err error, code int) bool {
	var se *k8sclient.StatusError
	if errors.As(err, &se) {
		return se.Code == code
	}
	if err == nil {
		return false
	}
	s := err.Error()
	return strings.Contains(s, "status="+strconv.Itoa(code))
}
