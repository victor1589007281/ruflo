// Package agentproto 定义动态壳 supervisor / relay 与控制面之间的 TCP 行分隔 JSON 协议。
// 纯协议与传输包：不 import pkg/sandbox 根包，避免循环依赖。
package agentproto

import (
	"context"
	"time"
)

const (
	ProtocolVersion = 1
	DefaultPort     = 17643
)

// Frame 类型常量（信封 Type 字段取值）。
const (
	TypeHello     = "hello"
	TypeHelloAck  = "hello_ack"
	TypeSetLease  = "set_lease"
	TypeExecStart = "exec_start"
	TypeStdin     = "stdin"
	TypeStdout    = "stdout"
	TypeStderr    = "stderr"
	TypeExit      = "exit"
	TypeCancel    = "cancel"
	TypePing      = "ping"
	TypePong      = "pong"
	TypeAck       = "ack"
	TypeError     = "error"
)

// ExecEvent 流事件类型（Client.Exec 返回通道元素 Type 字段取值）。
const (
	ExecEventStdout = "stdout"
	ExecEventStderr = "stderr"
	ExecEventExit   = "exit"
	ExecEventError  = "error"
)

// Frame 行分隔 JSON 信封（每帧以 '\n' 结尾；Data 为 base64 字节，由 encoding/json 原生编码）。
// Role 用于握手：supervisor 模式 = "supervisor"，relay 模式 = "relay"。
type Frame struct {
	Type          string       `json:"type"`
	Version       int          `json:"version,omitempty"`
	Role          string       `json:"role,omitempty"`
	ContainerName string       `json:"containerName,omitempty"`
	LeaseID       string       `json:"leaseId,omitempty"`
	Epoch         uint64       `json:"epoch,omitempty"`
	Token         string       `json:"token,omitempty"`
	RequestID     string       `json:"requestId,omitempty"`
	Code          string       `json:"code,omitempty"`
	Message       string       `json:"message,omitempty"`
	Exec          *ExecRequest `json:"exec,omitempty"`
	Data          []byte       `json:"data,omitempty"`
	Stream        string       `json:"stream,omitempty"`
	Exit          *ExecExit    `json:"exit,omitempty"`
	PingID        string       `json:"pingId,omitempty"`
}

// ExecRequest 执行请求：Command 为 argv（直接 exec 不经 shell 解释）。
type ExecRequest struct {
	RequestID      string   `json:"requestId"`
	ContainerName  string   `json:"containerName,omitempty"`
	LeaseID        string   `json:"leaseId,omitempty"`
	Epoch          uint64   `json:"epoch"`
	Command        []string `json:"command"`
	Cwd            string   `json:"cwd,omitempty"`
	Env            []string `json:"env,omitempty"` // KEY=VALUE 列表；空表示继承 supervisor 默认环境
	Stdin          []byte   `json:"stdin,omitempty"`
	TimeoutMs      int64    `json:"timeoutMs,omitempty"`
	OutputMaxBytes int64    `json:"outputMaxBytes,omitempty"`
}

// ExecExit 进程终止汇总（流以一条 Exit 或 Error 事件收尾）。
type ExecExit struct {
	ExitCode    int    `json:"exitCode"`
	FailureKind string `json:"failureKind,omitempty"` // 非空取值与 sandbox.FailureKind 对齐：timeout/output_limit/oom/pids_limit/process_failed
	DurationMs  int64  `json:"durationMs"`
}

// ExecEvent Client.Exec 返回的单条事件：Type 为 ExecEventStdout/Stderr 时读 Data，Exit 时读 ExitCode/FailureKind/DurationMs，Error 时读 Message。
type ExecEvent struct {
	Type        string
	Data        []byte
	ExitCode    int
	FailureKind string
	DurationMs  int64
	Message     string
	Code        string // 结构化错误码（Type=ExecEventError 时）：lease_fenced|duplicate_request|empty_command|internal
}

// Client 控制面对壳内 agent/supervisor/relay 的连接接口（并发安全：支持多路复用 Exec 流或串行 Exec，由实现声明）。
type Client interface {
	// SetLease 通知后端当前槽位绑定的 leaseID/epoch/containerName，旧 epoch 的 Exec 必须被拒绝（fence）。
	SetLease(ctx context.Context, containerName, leaseID string, epoch uint64) error
	// Exec 启动命令并返回事件通道（含 stdout/stderr/exit|error），ctx 取消或超时关闭时终止对应子进程并关闭通道。
	Exec(ctx context.Context, req ExecRequest) (<-chan ExecEvent, error)
	// Ping 测量一次往返时延（用于 supervisor RTT 指标）。
	Ping(ctx context.Context) (time.Duration, error)
	// Close 关闭底层连接（幂等）。
	Close() error
}
