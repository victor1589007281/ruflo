package k8sclient

import (
	"context"
	"fmt"
	"io"
	"time"
)

// Config 是纯 net/http Kubernetes 客户端配置。
// Token / client cert / client key 只保存在内存并放进 TLS/Authorization header，绝不写日志或指标。
type Config struct {
	Kubeconfig            string
	Context               string
	Namespace             string
	Server                string
	Token                 string
	CAData                []byte
	CAFile                string
	ClientCertData        []byte
	ClientKeyData         []byte
	ClientCertFile        string
	ClientKeyFile         string
	InsecureSkipTLSVerify bool
	Timeout               time.Duration
	UserAgent             string
}

// StatusError 是 Kubernetes API 非 2xx 响应的结构化错误（用于精确判断 403/404/409/422，绝不盲重试 403/422）。
type StatusError struct {
	Code    int
	Reason  string
	Message string
}

func (e *StatusError) Error() string {
	if e == nil {
		return "<nil>"
	}
	return fmt.Sprintf("k8s api error status=%d reason=%s: %s", e.Code, e.Reason, e.Message)
}

// WatchStream 是 List+Watch 中 Watch 事件的只读迭代器（事件类型 ADDED/MODIFIED/DELETED/BOOKMARK/ERROR）。
type WatchStream interface {
	Next() (eventType string, pod *Pod, err error)
	Close() error
}

// API 是 k8sclient 客户端公开方法面（*Client 与测试 fake 均可满足）。
// 子 Driver 包建议在自己的包内声明窄接口（签名与本接口对应子集逐字一致），便于 fake 解耦。
type API interface {
	Namespace() string
	BaseURL() string
	ServerVersion(ctx context.Context) (gitVersion string, gitCommit string, err error)
	GetPod(ctx context.Context, ns, name string) (*Pod, error)
	GetPodRaw(ctx context.Context, ns, name string) (map[string]any, error)
	CreatePod(ctx context.Context, ns string, pod *Pod) (*Pod, error)
	CreatePodDryRun(ctx context.Context, ns string, pod *Pod) (*Pod, error)
	ListPodEvents(ctx context.Context, ns, podName string) ([]Event, error)
	DeletePod(ctx context.Context, ns, name string, graceSeconds *int64) error
	PutDynamicPod(ctx context.Context, ns, name string, rawPod map[string]any) (*Pod, error)
	UpdatePodDynamic(ctx context.Context, ns, name string, mutate func(rawPod map[string]any) error) (*Pod, error)
	ListPods(ctx context.Context, ns, labelSelector string, limit int64) (*PodList, error)
	WatchPods(ctx context.Context, ns, labelSelector, resourceVersion string) (WatchStream, error)
	PodLog(ctx context.Context, ns, podName, containerName string, tailLines *int64) (string, error)
	PodLogStream(ctx context.Context, ns, podName, containerName string) (io.ReadCloser, error)
	CreateJob(ctx context.Context, ns string, job *Job) (*Job, error)
	GetJob(ctx context.Context, ns, name string) (*Job, error)
	ListJobs(ctx context.Context, ns, labelSelector string) (*JobList, error)
	DeleteJob(ctx context.Context, ns, name string, graceSeconds *int64) error
	ListNodes(ctx context.Context, labelSelector string) (*NodeList, error)
	SelfSubjectAccess(ctx context.Context, verb, group, resource, subresource, namespace string) (bool, string, error)
	CreateNetworkPolicy(ctx context.Context, ns string, np *NetworkPolicy) (*NetworkPolicy, error)
	DeleteNetworkPolicy(ctx context.Context, ns, name string) error
}

// New 解析 kubeconfig（context → cluster → user，支持 client cert/key 或 bearer token）或显式 Server/CA/Token，
// 构造纯 net/http 客户端。本构造函数签名为冻结契约，具体实现由 k8sclient 传输实现文件提供。
func New(cfg Config) (*Client, error) {
	return newClient(cfg)
}
