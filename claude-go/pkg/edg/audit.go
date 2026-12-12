package edg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// Certificate 是一次"用确定性执行替代模型请求"的审计凭据。
//
// 它把**真实工具回执**与**被省掉的模型请求**绑在同一条记录里: 没有这条绑定,
// 事后只能看到"模型少调了一次", 无法证明那一步到底执行了什么、依据是什么。
type Certificate struct {
	Time string `json:"ts"`
	// Event 为空表示旧版节点凭据；新事件包括 submitted/rejected/accepted/armed/
	// node_executed/completed/aborted/native_fallback/abstained。
	Event     string `json:"event,omitempty"`
	RunID     string `json:"run_id,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	Role      string `json:"role,omitempty"`
	Team      string `json:"team,omitempty"`
	Workflow  string `json:"workflow,omitempty"`
	// TraceNodeID 是工作流 stage，NodeID 仍是 EDG 图内节点，两者不可混用。
	TraceNodeID string `json:"trace_node_id,omitempty"`
	TurnID      string `json:"turn_id,omitempty"`
	CallID      string `json:"call_id,omitempty"`
	GraphHash   string `json:"graph_sha256"`
	NodeID      string `json:"node_id"`
	Action      string `json:"action"`
	ToolUseID   string `json:"tool_use_id,omitempty"`
	// SkippedModelRequest 是被本次执行替代的那次模型请求的标识 (通常是
	// run 内请求序号), 用于把"省了哪一次"说清楚。
	SkippedModelRequest string    `json:"skipped_model_request,omitempty"`
	ExitCode            *int      `json:"exit_code,omitempty"`
	IsError             bool      `json:"is_error,omitempty"`
	DurationMS          int64     `json:"duration_ms"`
	PreImage            *PreImage `json:"pre_image,omitempty"`
	Terminal            bool      `json:"terminal,omitempty"`
	Reason              string    `json:"reason,omitempty"`
	Detail              string    `json:"detail,omitempty"`
	// Fixture 标记这条凭据来自自测/验证探针而不是生产 run。空值 = 生产。
	//
	// 为什么必须由执行侧打标: 负样本（故意提交坏图）与真实拒绝在事件字段上
	// 完全同形, 面板只看得见 "validation_failed"。审计文件本身知道这次 run 是
	// 探针, 就该把标签写进去; 事后靠 detail 文本猜属于最后手段。
	// 来源: CLAUDE_GO_EDG_FIXTURE (探针脚本设置), 由 engine.edgFixtureTag 读取,
	// 首次打标时会记一条 Warn —— 该变量是进程级的, 泄漏到真实部署会让整批凭据
	// 被面板按"只看生产"过滤掉, 必须在日志里留痕。
	Fixture        string   `json:"fixture,omitempty"`
	NodesTotal     int      `json:"nodes_total,omitempty"`
	NodesSucceeded int      `json:"nodes_succeeded,omitempty"`
	NodesFailed    int      `json:"nodes_failed,omitempty"`
	PendingNodes   []string `json:"pending_nodes,omitempty"`
}

// Digest 返回图的稳定摘要, 用于把同一张图的多条凭据串起来。
func Digest(g *Graph) string {
	if g == nil {
		return ""
	}
	b, err := json.Marshal(g)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

var auditMu sync.Mutex

// AuditPath 返回审计文件路径。
//
// 优先级: CLAUDE_GO_EDG_AUDIT (测试/容器显式挂载) > CLAUDE_GO_STATE_DIR/edg >
// ~/.claude-go/edg。
//
// 中间的 stateDir 一级是必需的: 容器里 HOME 常被设成 /tmp (worker 就是这样),
// 只看 HOME 会把凭据写进 Pod 的临时层 —— 重启即丢, 宿主机上的观测面永远读不到。
// 这不是"好看一点"的问题: 审计凭据是 EDG 唯一的事后证据, 丢了就无法回答
// "这次到底省了什么、执行了什么"。
func AuditPath() string {
	if p := os.Getenv("CLAUDE_GO_EDG_AUDIT"); p != "" {
		return p
	}
	if sd := os.Getenv("CLAUDE_GO_STATE_DIR"); sd != "" {
		return filepath.Join(sd, "edg", "audit.jsonl")
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return filepath.Join(os.TempDir(), "claude-go-edg", "audit.jsonl")
	}
	return filepath.Join(home, ".claude-go", "edg", "audit.jsonl")
}

// AppendAudit 追加一条凭据。审计失败不影响执行 —— 凭据是观测面, 不是闸门;
// 但错误会回传给调用方, 由它决定是否记录日志。
func AppendAudit(c Certificate) error {
	if c.Time == "" {
		c.Time = time.Now().UTC().Format(time.RFC3339Nano)
	}
	line, err := json.Marshal(c)
	if err != nil {
		return err
	}
	line = append(line, '\n')

	path := AuditPath()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}

	auditMu.Lock()
	defer auditMu.Unlock()
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(line); err != nil {
		f.Close()
		return err
	}
	return f.Close()
}
