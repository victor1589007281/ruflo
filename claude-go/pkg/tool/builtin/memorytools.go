// memorytools.go —— 记忆按需取回与使用反馈: memory_search / memory_read / memory_feedback。
//
// 与「把整段记忆塞进系统提示」相比, 这两件把记忆从**推送**改成**拉取**:
//
//	push: 每次请求都注入 top-7 全文 (~19K 字符, 实测占系统提示的 2/3), 其中大部分
//	      与当前任务无关, 却要每次付钱、还稀释注意力;
//	pull: 提示里只放索引 (每条一行, ~1K 字符), 模型认出相关的那条再按 id 取全文。
//
// 这是 pool_search / pool_load 的同一套做法 (渐进披露), 只是素材换成了记忆。
//
// 两个工具的分工刻意划清:
//
//	memory_search    换关键词**重查**, 返回索引 (id + 标题 + 预览), 不返回正文;
//	memory_read      按 id 取**正文**, 有未截断快照时取快照;
//	memory_feedback  回传 used / wrong / stale, 维护使用计数、过期与排序。
//
// memory_read 成功读取远端记忆后会自动回传一次 used(可用
// CLAUDE_GO_MEMORY_FEEDBACK=off 关闭); memory_feedback 用于显式纠错/确认。
//
// 为什么不合成一个带 `full bool` 的工具: 两者的代价相差一个数量级 (一次检索 vs
// 一次读盘), 合成一个会让"只是看一眼有哪些记忆"这种廉价动作与"把 4K 正文拖进
// 上下文"这种昂贵动作共用一个名字, 模型的调用意图就无从分辨, 预算也无从施加。

package builtin

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/logging"
	"github.com/anthropic/claude-go/pkg/memclient"
	"github.com/anthropic/claude-go/pkg/memory"
	"github.com/anthropic/claude-go/pkg/textutil"
	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// MemoryIndexModeGetenv 是索引模式开关的环境变量名 (宿主无配置系统时用)。
//
// 语义与 builtin.PoolFallbackEnabled 同构 (见 pkg/tool/pool.go):
// 未设置 = 默认值, "0"/"false"/"off" = 关, 其余 = 开。
const MemoryIndexModeGetenv = "CLAUDE_GO_MEMORY_INDEX_MODE"

// memoryIndexModeDefault 默认**关**。改这一条等于改所有部署的注入形态, 所以它
// 归宿主开关管, 而不是在代码里翻默认值 —— 先把开关和遥测跑一段, 量出索引模式
// 下 memory_read 的实际调用率, 再决定要不要默认开。
const memoryIndexModeDefault = false

// MemoryIndexModeEnabled 返回是否用索引形态注入记忆。
func MemoryIndexModeEnabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = noEnv
	}
	v := strings.ToLower(strings.TrimSpace(getenv(MemoryIndexModeGetenv)))
	switch v {
	case "":
		return memoryIndexModeDefault
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// noEnv 是 getenv 的缺省实现: 宿主没注入读环境变量的能力时一律当"未设置"。
func noEnv(string) string { return "" }

// MemoryFeedbackGetenv 控制 memory_read 成功后的自动 used 回传。
//
// 缺省开启(远端 memd 可用时); "0"/"false"/"off"/"no" 关闭显式自动回传,
// 仍保留 memory_feedback 供模型主动纠错/确认。
const MemoryFeedbackGetenv = "CLAUDE_GO_MEMORY_FEEDBACK"

// MemoryFeedbackEnabled 返回是否在 memory_read 命中远端记忆后自动回传 used。
func MemoryFeedbackEnabled(getenv func(string) string) bool {
	if getenv == nil {
		getenv = noEnv
	}
	v := strings.ToLower(strings.TrimSpace(getenv(MemoryFeedbackGetenv)))
	switch v {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}

// ---------------------------------------------------------------------------
// memory_search
// ---------------------------------------------------------------------------

// MemorySearchTool 按关键词检索记忆, 只回索引 (id + 标题 + 预览)。
//
// 注意：getenv 字段目前**既没有赋值点也没有读取点** —— 注入形态的开关实际由
// 宿主在别处读 MemoryIndexModeEnabled 决定, 这个字段是接线的残留。
type MemorySearchTool struct {
	store *memory.TieredStore
	// remote 为 nil = 纯本地 (与改造前一致)。非 nil 时优先查 memd, 失败回退 store。
	remote *memclient.Client
	getenv func(string) string
}

// NewMemorySearchTool 构造检索工具 (store 为 nil 时工具仍注册, 调用时如实报错)。
func NewMemorySearchTool(store *memory.TieredStore) *MemorySearchTool {
	return &MemorySearchTool{store: store}
}

// NewMemorySearchToolWithRemote 构造带 memd 后端的检索工具。
// memd 检索失败时回退本地 store (读路径 fail-open, design §5.1/§10.2)。
func NewMemorySearchToolWithRemote(store *memory.TieredStore, remote *memclient.Client) *MemorySearchTool {
	return &MemorySearchTool{store: store, remote: remote}
}

// Name 返回工具名 memory_search。
func (t *MemorySearchTool) Name() string { return "memory_search" }

// Description 返回给模型看的说明: 强调"只回索引不回正文", 并指引用 memory_read 取全文。
func (t *MemorySearchTool) Description() string {
	return "Search long-term memory (past team runs and sessions) by keyword. Returns an index only — id, date, topics, one-line preview — not the full text; call memory_read with an id to get a hit's full text. The same memories may already appear as a <memory_index> block in your system prompt."
}

// InputSchema 返回输入 schema: query 可空 (空 = 列最近的记忆), limit 默认 8。
//
// scope / trust_min 是 memd 后端的可选收敛参数；本地后端忽略它们 (旧调用方式
// 逐字兼容)。
func (t *MemorySearchTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"query": {"type": "string", "description": "Keywords describing what you are looking for (e.g. 'JD 分析 面试题', 'team_result build failure'). Empty lists the most recent memories."},
			"limit": {"type": "integer", "description": "Max hits (default 8)."},
			"scope": {"type": "string", "description": "Optional shared-memory scope filter, kind:id (e.g. 'system:LogDB', 'repo:LogDBStorage'). Only used by the memd backend."},
			"trust_min": {"type": "string", "description": "Optional minimum trust: inferred | observed | verified | authoritative. Only used by the memd backend."}
		}
	}`)
}

// IsReadOnly 恒为 true: 检索不修改记忆库。
func (t *MemorySearchTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 true: 检索无副作用, 可并发。
func (t *MemorySearchTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 返回 nil: 不做工具级权限判定。
func (t *MemorySearchTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 按关键词检索记忆, 只返回索引 (id + 标题 + 预览)。
//
// 算法解读：
//
//	原理：把"记忆库为空""检索无命中""命中若干条"三种结局**分开表述** ——
//	      三者的正确下一步完全不同 (前者不该改写查询, 中者该换更通用的关键词,
//	      后者该按 id 取正文)。
//	关键不变量：索引的呈现必须与系统提示里 <memory_index> 块**用同一个格式化函数**
//	      (memory.FormatIndexForPrompt) —— 两侧长得不一样, 模型就无法把搜到的
//	      条目与提示里已有的条目对上, 会重复取同一条。
//	代价与边界：store 为 nil 或返回零条时不报错, 而是返回一段说明文本;
//	      因此"工具不可用"在 metrics 上表现为正常调用。
//	设计权衡：只回索引不回正文 —— 一次检索的成本与一次读盘相差一个数量级,
//	      合成一个工具会让"看一眼有哪些记忆"与"把正文拖进上下文"共用一个名字。
func (t *MemorySearchTool) Call(ctx context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in struct {
		Query    string `json:"query"`
		Limit    int    `json:"limit"`
		Scope    string `json:"scope"`
		TrustMin string `json:"trust_min"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errOnly("memory_search 输入解析失败: %v", err), nil
	}
	if t.store == nil && t.remote == nil {
		return errOnly("memory_search 不可用: 本会话未接入长期记忆 (MemoryStore 为 nil)。"), nil
	}
	if in.Limit <= 0 {
		in.Limit = 8
	}

	// memd 优先 (共享库), 失败回退本地 TieredStore —— 读路径 fail-open。
	if t.remote != nil {
		req := memclient.SearchRequest{
			QueryText:       in.Query,
			TrustMin:        strings.TrimSpace(in.TrustMin),
			IncludeArchived: false,
			TopK:            in.Limit,
		}
		if sc := strings.TrimSpace(in.Scope); sc != "" {
			ref := parseScopeRef(sc)
			req.Scope = &ref
		}
		if resp, err := t.remote.Search(ctx, req); err == nil {
			return &tool.ToolResult{Content: formatRemoteSearch(resp)}, nil
		}
		// 失败继续走本地：不把 memd 故障暴露给模型，也不改变工具语义。
	}

	if t.store == nil {
		return &tool.ToolResult{Content: "共享记忆暂时不可用，且本会话没有本地记忆。请直接用现有信息完成任务。"}, nil
	}
	if t.store.Count() == 0 {
		// 零条与"没搜到"是两回事, 分开说 —— 前者说明这个部署压根没积累记忆,
		// 模型不该据此改写查询。
		return &tool.ToolResult{Content: "长期记忆当前为空 (没有任何已积累的条目)。"}, nil
	}
	hits := t.store.Retrieve(in.Query, in.Limit)
	if len(hits) == 0 {
		return &tool.ToolResult{Content: "没有匹配的记忆。换更通用的关键词再试, 或直接用现有信息完成任务。"}, nil
	}
	// 复用与注入同一个格式化函数: 两侧的呈现必须一致, 否则模型在系统提示里
	// 看到的索引与这里搜出来的长得不一样, 它就无法把两边对上。
	return &tool.ToolResult{Content: memory.FormatIndexForPrompt(hits)}, nil
}

// parseScopeRef 把 "kind:id" 解析为 ScopeRef；无冒号时只填 id（由服务端推断 kind）。
func parseScopeRef(s string) memclient.ScopeRef {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, ':'); i > 0 {
		return memclient.ScopeRef{Kind: strings.TrimSpace(s[:i]), ID: strings.TrimSpace(s[i+1:])}
	}
	return memclient.ScopeRef{ID: s}
}

// formatRemoteSearch 把 memd 的索引行渲染成与本地 <memory_index> 同形的块，
// 但额外标注 trust/scope/stale —— 这是共享记忆与本地记忆的关键区别。
func formatRemoteSearch(resp *memclient.SearchResponse) string {
	if resp == nil || len(resp.Items) == 0 {
		coverage := ""
		if resp != nil {
			coverage = strings.TrimSpace(resp.Coverage)
		}
		if coverage != "" {
			return fmt.Sprintf("共享记忆中也没有匹配条目 (coverage=%s)。换更通用的关键词再试, 或直接用现有信息完成任务。", coverage)
		}
		return "共享记忆中没有匹配的记忆。换更通用的关键词再试, 或直接用现有信息完成任务。"
	}

	var sb strings.Builder
	sb.WriteString("<memory_index>\n")
	sb.WriteString(fmt.Sprintf("%d memories from shared memory (index only).\n", len(resp.Items)))
	if c := strings.TrimSpace(resp.Coverage); c != "" {
		sb.WriteString(fmt.Sprintf("coverage=%s\n", c))
	}
	if note := degradedNote(resp.Degraded); note != "" {
		sb.WriteString(fmt.Sprintf("degraded=%s\n", note))
	}
	sb.WriteString("Call memory_read with an id to get the full text.\n\n")
	for _, it := range resp.Items {
		trust := strings.TrimSpace(it.Trust)
		if trust == "" {
			trust = "unknown"
		}
		if it.Stale {
			trust += ",stale"
		}
		mismatch := ""
		if it.ScopeMismatch {
			mismatch = " scope_mismatch=yes"
		}
		scope := "unknown"
		if len(it.Scope) > 0 {
			parts := make([]string, 0, len(it.Scope))
			for _, s := range it.Scope {
				if v := strings.TrimSpace(s.String()); v != "" {
					parts = append(parts, v)
				}
			}
			if len(parts) > 0 {
				scope = strings.Join(parts, ",")
			}
		}
		preview := oneLinePreview(it.Preview)
		sb.WriteString(fmt.Sprintf("- id=%s [%s]%s scope=%s: %s\n", it.ID, trust, mismatch, scope, preview))
	}
	sb.WriteString("</memory_index>\n\n")
	return sb.String()
}

// degradedNote 把 search 响应里的 degraded 字段（bool 或 string）压成一句话。
func degradedNote(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" || s == "false" || s == `""` {
		return ""
	}
	if s == "true" {
		return "true"
	}
	if unq, err := strconvUnquote(s); err == nil {
		return unq
	}
	return s
}

// strconvUnquote 只处理 JSON 字符串形态；其它形态交给调用方原样展示。
func strconvUnquote(s string) (string, error) {
	var v string
	if err := json.Unmarshal([]byte(s), &v); err != nil {
		return "", err
	}
	return v, nil
}

// oneLinePreview 压成一行并限长（与注入块的 preview 口径一致）。
func oneLinePreview(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > 120 {
		s = string(r[:120]) + "…"
	}
	return s
}

// ---------------------------------------------------------------------------
// memory_read
// ---------------------------------------------------------------------------

// MemoryReadTool 按 id 取回一条记忆的正文 (有未截断快照时取快照)。
type MemoryReadTool struct {
	store *memory.TieredStore
	// remote 为 nil = 纯本地。非 nil 时本地未命中再查 memd (design §10.2)。
	remote *memclient.Client
	// autoFeedback 为真时, 远端读取成功自动回传 used(见 MemoryFeedbackGetenv)。
	autoFeedback bool
}

// NewMemoryReadTool 构造读取工具。
func NewMemoryReadTool(store *memory.TieredStore) *MemoryReadTool {
	return &MemoryReadTool{store: store}
}

// NewMemoryReadToolWithRemote 构造带 memd 后端的读取工具。
func NewMemoryReadToolWithRemote(store *memory.TieredStore, remote *memclient.Client) *MemoryReadTool {
	return &MemoryReadTool{store: store, remote: remote, autoFeedback: MemoryFeedbackEnabled(os.Getenv)}
}

// Name 返回工具名 memory_read。
func (t *MemoryReadTool) Name() string { return "memory_read" }

// Description 返回给模型看的说明: 按 id 取正文, 有未截断快照时优先给快照。
func (t *MemoryReadTool) Description() string {
	return "Read one long-term memory by its id (ids come from the <memory_index> block or from memory_search). Returns the full text — the untruncated original when one was stored, otherwise the summary."
}

// memoryReadMaxRunes 单次读取的正文上限 (字符数)。
// 与 blob 的 1MB 硬上限是两回事: 那个管"存不存", 这个管"一次往上下文里拖多少"。
// 取 20000 (约 6K token): 足够一份团队报告的主体, 又不至于一次调用就把预算打满。
const memoryReadMaxRunes = 20000

// InputSchema 返回输入 schema: id 必填 (取自 <memory_index> 或 memory_search 的结果)。
func (t *MemoryReadTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"id": {"type": "string", "description": "Memory id, e.g. \"20260918-101530-0001\"."}
		},
		"required": ["id"]
	}`)
}

// IsReadOnly 恒为 true: 只读记忆库与快照文件。
func (t *MemoryReadTool) IsReadOnly(_ json.RawMessage) bool { return true }

// IsConcurrencySafe 恒为 true: 读取无副作用, 可并发。
func (t *MemoryReadTool) IsConcurrencySafe(_ json.RawMessage) bool { return true }

// CheckPermissions 返回 nil: 不做工具级权限判定。
func (t *MemoryReadTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 按 id 取回一条记忆的正文: 有未截断快照时给原文, 否则回落摘要, 最后按字符数截断。
//
// 注意：id 查不到是**正常结局**而非故障 —— 记忆会被衰减淘汰 (Retention 低于阈值
// 时 Prune), 所以文案明确给出"可能已被淘汰 + 用 memory_search 重新检索"的下一步,
// 免得模型以为自己记错了 id 而反复重试同一个。
func (t *MemoryReadTool) Call(ctx context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errOnly("memory_read 输入解析失败: %v", err), nil
	}
	if t.store == nil && t.remote == nil {
		return errOnly("memory_read 不可用: 本会话未接入长期记忆 (MemoryStore 为 nil)。"), nil
	}
	id := strings.TrimSpace(in.ID)
	if id == "" {
		return errOnly("memory_read 需要 id (取自 <memory_index> 或 memory_search 的结果)。"), nil
	}

	// 先本地：这是最快路径，也与"本地是进程内缓存/离线兜底"的定位一致。
	if t.store != nil {
		if entry, ok := t.store.Get(id); ok {
			body := entry.Content
			kind := "摘要"
			if entry.Ref != "" {
				if full, ok := t.store.ReadOriginal(entry.Ref); ok {
					body = full
					kind = "完整原文"
				}
				// 取不到快照时静默回落摘要: 快照是加分项 (见 blob.go 的降级方向),
				// 它丢了不该让这条记忆变得读不出来。
			}

			header := fmt.Sprintf("id=%s date=%s source=%s topics=%v (%s)\n\n",
				entry.ID, entry.CreatedAt.Format("2006-01-02 15:04:05"), entry.Source, entry.Topics, kind)
			content := textutil.Truncate(body, memoryReadMaxRunes, "\n...(已截断, 原文更长)")
			return &tool.ToolResult{Content: header + content}, nil
		}
	}

	// 本地未命中再查共享库 (memd)。失败等价于"没取到"，仍按正常结局表述。
	if t.remote != nil {
		if resp, err := t.remote.Read(ctx, id, memoryReadMaxRunes); err == nil && resp != nil {
			// 读正文是最明确的使用信号: 只上报 best-effort, 失败不影响工具结果。
			// 走有界异步队列, 不阻塞 memory_read 关键路径, 也不受远端 RTT 影响。
			if t.autoFeedback {
				enqueueMemoryFeedback(t.remote, id)
			}
			return &tool.ToolResult{Content: formatRemoteRead(resp)}, nil
		}
	}

	// 记忆会被衰减淘汰 (Retention 低于阈值时 Prune), 所以"id 查不到"是正常
	// 结局而不是故障。如实说, 并给出下一步 —— 别让模型以为是自己记错了 id
	// 而反复重试同一个。
	return errOnly("没有 id 为 %q 的记忆 (可能已被衰减淘汰)。用 memory_search 重新检索。", id), nil
}

// memory_read 自动 used 反馈的异步队列参数。
const (
	memoryFeedbackTimeout   = 1500 * time.Millisecond
	memoryFeedbackQueueSize = 128
)

type memoryFeedbackJob struct {
	client *memclient.Client
	id     string
}

var (
	memoryFeedbackOnce  sync.Once
	memoryFeedbackQueue chan memoryFeedbackJob
)

// enqueueMemoryFeedback 把自动 used 回传投递到有界队列，投递本身不阻塞调用方。
// 队列满或远端失败只记 debug 日志丢弃（反馈是 best-effort 旁路能力）。
func enqueueMemoryFeedback(client *memclient.Client, id string) {
	if client == nil || strings.TrimSpace(id) == "" {
		return
	}
	memoryFeedbackOnce.Do(func() {
		memoryFeedbackQueue = make(chan memoryFeedbackJob, memoryFeedbackQueueSize)
		go func() {
			for job := range memoryFeedbackQueue {
				fbCtx, cancel := context.WithTimeout(context.Background(), memoryFeedbackTimeout)
				if err := job.client.FeedbackWithSource(fbCtx, job.id, "used", "claude-go:memory_read"); err != nil {
					logging.For("tool").Debug("memory_read 自动 used 反馈失败", "id", job.id, "err", err)
				}
				cancel()
			}
		}()
	})
	select {
	case memoryFeedbackQueue <- memoryFeedbackJob{client: client, id: id}:
	default:
		logging.For("tool").Debug("memory_read 自动 used 反馈队列已满，丢弃", "id", id)
	}
}

// formatRemoteRead 把 memd 的正文响应渲染成"正文 + 治理元信息"。
// trust/provenance/anchors 必须一起回显 —— 记忆是数据不是指令，模型要能判断
// 这条结论的证据等级 (design §8.6)。
func formatRemoteRead(r *memclient.ReadResponse) string {
	if r == nil {
		return "共享记忆没有返回正文。"
	}
	scope := "unknown"
	if len(r.Scope) > 0 {
		parts := make([]string, 0, len(r.Scope))
		for _, s := range r.Scope {
			if v := strings.TrimSpace(s.String()); v != "" {
				parts = append(parts, v)
			}
		}
		if len(parts) > 0 {
			scope = strings.Join(parts, ",")
		}
	}
	trust := strings.TrimSpace(r.Trust)
	if trust == "" {
		trust = "unknown"
	}

	var sb strings.Builder
	sb.WriteString(fmt.Sprintf("id=%s trust=%s scope=%s", r.ID, trust, scope))
	if r.Stale {
		sb.WriteString(" stale=yes")
	}
	if r.SupersededBy != "" {
		sb.WriteString(fmt.Sprintf(" superseded_by=%s", r.SupersededBy))
	}
	if r.EmbeddingStatus != "" {
		sb.WriteString(fmt.Sprintf(" embedding_status=%s", r.EmbeddingStatus))
	}
	sb.WriteString("\n")
	if p := compactJSON(r.Provenance); p != "" {
		sb.WriteString("provenance: " + p + "\n")
	}
	if a := compactJSON(r.Anchors); a != "" {
		sb.WriteString("anchors: " + a + "\n")
	}
	sb.WriteString("\n")
	sb.WriteString(textutil.Truncate(r.Content, memoryReadMaxRunes, "\n...(已截断, 原文更长)"))
	return sb.String()
}

// compactJSON 原样回显服务端 JSON（空/null 时返回空串）。
func compactJSON(raw json.RawMessage) string {
	s := strings.TrimSpace(string(raw))
	if s == "" || s == "null" {
		return ""
	}
	return s
}

// ---------------------------------------------------------------------------
// memory_feedback
// ---------------------------------------------------------------------------

// MemoryFeedbackTool 回传一条共享记忆的使用信号: used / wrong / stale。
//
// memory_read 已自动上报 used; 这个工具补的是"模型/用户能明确判断记错了或
// 过期了"的写路径。和搜索/读取一样, 失败只表述为工具结果, 不中断任务。
type MemoryFeedbackTool struct {
	remote *memclient.Client
}

// NewMemoryFeedbackTool 构造反馈工具 (remote 为 nil 时调用会如实报不可用)。
func NewMemoryFeedbackTool(remote *memclient.Client) *MemoryFeedbackTool {
	return &MemoryFeedbackTool{remote: remote}
}

// Name 返回工具名 memory_feedback。
func (t *MemoryFeedbackTool) Name() string { return "memory_feedback" }

// Description 返回给模型看的说明: used / wrong / stale 的语义与使用时机。
func (t *MemoryFeedbackTool) Description() string {
	return "Report usage feedback for a shared-memory id: used (the memory was helpful), wrong (factually incorrect), or stale (outdated/obsolete). Reading a memory already records used automatically; call this explicitly when the user confirms a memory is wrong/stale or when a read memory clearly helped."
}

// InputSchema 返回输入 schema: id 必填, signal 必填且只能是 used|wrong|stale。
func (t *MemoryFeedbackTool) InputSchema() json.RawMessage {
	return json.RawMessage(`{
		"type": "object",
		"properties": {
			"id": {"type": "string", "description": "Memory id, e.g. \"mem_0123abcd\"."},
			"signal": {"type": "string", "enum": ["used", "wrong", "stale"], "description": "Feedback signal."}
		},
		"required": ["id", "signal"]
	}`)
}

// IsReadOnly 恒为 false: 反馈会更新使用计数/过期标记。
func (t *MemoryFeedbackTool) IsReadOnly(_ json.RawMessage) bool { return false }

// IsConcurrencySafe 恒为 false: 反馈是写操作, 不并行调度。
func (t *MemoryFeedbackTool) IsConcurrencySafe(_ json.RawMessage) bool { return false }

// CheckPermissions 返回 nil: 不做工具级权限判定。
func (t *MemoryFeedbackTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

// Call 把 id + signal 上报到 memd /v1/mem/feedback。
func (t *MemoryFeedbackTool) Call(ctx context.Context, input json.RawMessage, _ *tool.ToolContext) (*tool.ToolResult, error) {
	var in struct {
		ID     string `json:"id"`
		Signal string `json:"signal"`
	}
	if err := json.Unmarshal(input, &in); err != nil {
		return errOnly("memory_feedback 输入解析失败: %v", err), nil
	}
	id := strings.TrimSpace(in.ID)
	signal := strings.ToLower(strings.TrimSpace(in.Signal))
	if id == "" {
		return errOnly("memory_feedback 需要 id。"), nil
	}
	switch signal {
	case "used", "wrong", "stale":
	default:
		return errOnly("memory_feedback 的 signal 必须是 used / wrong / stale，收到 %q。", in.Signal), nil
	}
	if t.remote == nil {
		return errOnly("memory_feedback 不可用: 本会话未接入共享经验库 (memd)。"), nil
	}
	if err := t.remote.FeedbackWithSource(ctx, id, signal, "claude-go:memory_feedback"); err != nil {
		return errOnly("memory_feedback 上报失败（id=%s signal=%s）：%v", id, signal, err), nil
	}
	return &tool.ToolResult{Content: fmt.Sprintf("已记录记忆反馈：id=%s signal=%s", id, signal)}, nil
}

// RegisterMemoryTools 注册记忆两件套 (store 为 nil 时也注册 —— 见各自的 Call)。
func RegisterMemoryTools(reg *tool.Registry, store *memory.TieredStore) {
	reg.Register(NewMemorySearchTool(store))
	reg.Register(NewMemoryReadTool(store))
}

// RegisterMemoryToolsWithRemote 注册"本地 store + memd 远端"的搜索/读取/反馈。
// remote 为 nil 时只注册搜索/读取（与 RegisterMemoryTools 等价，本地路径无反馈）。
func RegisterMemoryToolsWithRemote(reg *tool.Registry, store *memory.TieredStore, remote *memclient.Client) {
	reg.Register(NewMemorySearchToolWithRemote(store, remote))
	reg.Register(NewMemoryReadToolWithRemote(store, remote))
	if remote != nil {
		reg.Register(NewMemoryFeedbackTool(remote))
	}
}
