// transcript_observability.go — 把 P1 观测面 (hook trace / 工具结果度量) 接进
// 会话 transcript。
//
// # 为什么需要这一层
//
// ndjson 的 progress(phase:"hook"/"tool") 只活在**进程输出流**里: 运行结束、
// 前端没接、日志没留, 事后就再也查不到「这次跑了哪些 hook」「哪个工具结果被截断
// 成了多少字节」。webapp 的 claude-go 任务诊断只读 ~/.claude-go 落盘文件, 因此
// hook 选择 (#4) 与工具结果压缩/截断 (#14) 两维长期只能是 no_data / not_wired。
//
// 这里在 queryLoop 入口把 SessionStore 追加成第二个 hook 观测者, 并在工具结果
// 回灌消息序列时落一条元数据。两条通道**并列而不是替换**: 原有 ndjson 观测者
// 照常收到全部 trace, 行为逐字节不变。
package engine

import (
	"context"
	"regexp"
	"strconv"
	"strings"

	"github.com/anthropic/claude-go/pkg/engine/internal_hook"
	"github.com/anthropic/claude-go/pkg/session"
	"github.com/anthropic/claude-go/pkg/types"
)

// transcriptMetaSink 是会话存储的**可选**扩展能力。
//
// 不并进 SessionStoreInterface: 采集是附加能力, 老的自定义存储 (测试替身、
// 未来的其它宿主) 没有它也必须能编译、能运行, 只是这两维没有数据。
type transcriptMetaSink interface {
	AppendHookTrace(session.HookTraceEntry)
	AppendToolResultMeta(session.ToolResultEntry)
}

// attachTranscriptObservers 在 ctx 上叠加一个写 transcript 的 hook 观测者。
//
// 顺序: 先保留 ctx 里已有的观测者 (ndjson 桥), 再挂存储。观测者按顺序同步调用,
// 任何一个 panic 都会被 deliverHookTrace 的 recover 吞掉, 不影响本轮结果。
func (e *QueryEngine) attachTranscriptObservers(ctx context.Context) context.Context {
	sink, ok := e.SessionStore.(transcriptMetaSink)
	if !ok {
		return ctx
	}
	obs := []internal_hook.HookTraceObserver{storeHookTraceObserver{sink: sink}}
	if prev := internal_hook.HookTraceObserverFrom(ctx); prev != nil {
		obs = append([]internal_hook.HookTraceObserver{prev}, obs...)
	}
	return internal_hook.WithHookTraceObserver(ctx, hookTraceFanout{observers: obs})
}

// hookTraceFanout 把一条 trace 依次投递给多个观测者。
type hookTraceFanout struct {
	observers []internal_hook.HookTraceObserver
}

func (f hookTraceFanout) ObserveHookTrace(ctx context.Context, tr internal_hook.HookTrace) {
	for _, o := range f.observers {
		if o != nil {
			o.ObserveHookTrace(ctx, tr)
		}
	}
}

// storeHookTraceObserver 把 trace 落进 transcript。
//
// 过滤纪律与 ndjson 的 hookTraceBridge 完全一致 (两处口径必须相同, 否则页面与
// 日志会给出不同的 hook 计数):
//   - Skipped 不记 —— 那是前序 hook 的决定, 前序那条自己会记;
//   - 只记「做了事」的: Result 非空且非 no_op, 或出错/panic/超时。
type storeHookTraceObserver struct {
	sink transcriptMetaSink
}

func (o storeHookTraceObserver) ObserveHookTrace(_ context.Context, tr internal_hook.HookTrace) {
	if tr.Skipped {
		return
	}
	notable := tr.Result != "" && tr.Result != "no_op"
	if !notable && tr.Err == "" && tr.Panic == "" && !tr.TimedOut {
		return
	}
	o.sink.AppendHookTrace(session.HookTraceEntry{
		Name:       tr.Name,
		Phase:      tr.Phase.String(),
		Result:     tr.Result,
		DurationMs: tr.Duration.Milliseconds(),
		Error:      truncateHookText(tr.Err),
		Panic:      truncateHookText(tr.Panic),
		TimedOut:   tr.TimedOut,
	})
}

// hookTextLimit 与 ndjson 桥的 120 字符一致: 错误串可能拼进输入片段, 截断防的是
// 用户数据意外落进运维记录。
const hookTextLimit = 120

func truncateHookText(s string) string {
	if s == "" {
		return ""
	}
	r := []rune(s)
	if len(r) <= hookTextLimit {
		return s
	}
	return string(r[:hookTextLimit])
}

// recordToolResults 为每条 tool_result 落一条度量。
//
// 度量取自**最终的** cb.Content —— RunTools 已经跑过工具的字节上限
// (applyResultByteLimit) 与引擎的 24000 字符兜底压缩 (compactToolResultContent),
// 因此这里看到的与模型实际看到的是同一份内容, 截断标记也在这份内容里。
func (e *QueryEngine) recordToolResults(sink transcriptMetaSink, toolUseBlocks []types.ContentBlock, results []types.Message) {
	if sink == nil {
		return
	}
	for _, result := range results {
		for _, cb := range result.Content {
			if cb.Type != types.ContentBlockToolResult {
				continue
			}
			truncated, original, limit := detectToolResultTruncation(cb.Content)
			sink.AppendToolResultMeta(session.ToolResultEntry{
				ToolUseID:     cb.ToolUseID,
				ToolName:      toolNameForUseID(toolUseBlocks, cb.ToolUseID),
				Bytes:         len(cb.Content),
				IsError:       cb.IsError,
				Truncated:     truncated,
				OriginalBytes: original,
				Limit:         limit,
			})
		}
	}
}

var (
	// 工具声明的字节上限 (pkg/tool/resultlimit.go 的 truncationSuffixFmt)。
	toolResultTruncatedRe = regexp.MustCompile(`\[tool_result 已截断: \d+/(\d+) 字节, 上限 (\d+)\]`)
	// 引擎 24000 字符兜底压缩 (pkg/tool/orchestration.go 的 compactToolResultContent)。
	// 标记里的 original_chars 实际是 len(content) 的字节数, 沿用原字段名即可。
	toolResultCompactedRe = regexp.MustCompile(`original_chars: (\d+)`)
)

const toolResultCompactedMarker = "[tool_result compacted]"

// detectToolResultTruncation 从结果内容里的标记反解截断信息。
//
// 两种标记对应两道不同的闸, 必须都认: 只认工具声明的字节上限会漏掉通用压缩
// (多数大结果是被 24000 字符兜底压掉的), 只认压缩会漏掉声明了更小上限的工具。
func detectToolResultTruncation(content string) (truncated bool, originalBytes, limit int) {
	if m := toolResultTruncatedRe.FindStringSubmatch(content); m != nil {
		originalBytes, _ = strconv.Atoi(m[1])
		limit, _ = strconv.Atoi(m[2])
		return true, originalBytes, limit
	}
	if strings.HasPrefix(content, toolResultCompactedMarker) {
		if m := toolResultCompactedRe.FindStringSubmatch(content); m != nil {
			originalBytes, _ = strconv.Atoi(m[1])
		}
		return true, originalBytes, 0
	}
	return false, 0, 0
}
