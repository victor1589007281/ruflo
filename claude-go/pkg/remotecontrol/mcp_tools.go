package remotecontrol

// mcp_tools.go — WP9 Agent 间互通原生工具（rc_sessions_list / rc_session_send / rc_session_wait /
// rc_session_approve / rc_session_interrupt）。
//
// 安全模型（A11）：
//   - 调用方 app 身份只取自服务端注入的 ctx（types.AppFromContext 且 HasApp、非 unknown/claimed:/internal:/user:），
//     拒绝 input 中任何 callerAppId/caller_app_id 自报字段；绝不回退 ownerID 或模型自报身份。
//   - 所有上游请求只带 Authorization: Bearer <opts.TokenFunc()>，不带 X-RC-User / X-App-Id / ?token=。
//     即便 TokenFunc 返回 admin token，本文件仍在工具内部显式执行：
//       1) 目标会话 ACL/owner 校验（ownerKey == "app:"+app 或 acl 包含 "app:"+app）；
//       2) 写操作（send/approve/interrupt）额外要求源会话 config.agentInterop == true 且源 allowRules
//          命中对应的 rc_session_* 工具名。
//   - rc_session_approve 的高风险判定以目标 /rc/state pending 里的服务端 toolName/input 为准，绝不轻信
//     调用方传来的 toolName，绝不自动放行 Bash/Write/Edit/mcp__*/rc_session_* 等，也绝不转发 updated_input。
//   - 业务失败/参数错误/策略拒绝一律返回 (*tool.ToolResult{IsError:true}, nil)，不返回非 nil Go error。

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/trace"
	"github.com/anthropic/claude-go/pkg/types"
)

// 工具名常量（导出，带 RCTool 前缀）。
const (
	RCToolSessionsListName     = "rc_sessions_list"
	RCToolSessionSendName      = "rc_session_send"
	RCToolSessionWaitName      = "rc_session_wait"
	RCToolSessionApproveName   = "rc_session_approve"
	RCToolSessionInterruptName = "rc_session_interrupt"
)

const (
	rcToolMaxMessageBytes    = 256 * 1024
	rcToolMaxMessageRunes    = 2000
	rcToolMaxListCandidates  = 200
	rcToolMaxSSEEventBytes   = 16 << 20 // 单个 SSE 事件 data 累计上限 16MB
	rcToolHTTPTimeout        = 10 * time.Second
	rcToolDefaultWaitSeconds = 300
	rcToolMaxWaitSeconds     = 600
	rcToolReconnectBackoff   = 200 * time.Millisecond
)

type rcToolAllowRule = AllowRule

var (
	// rcToolHTTPClient 普通 JSON 请求使用的默认 HTTP client（带 10s 超时）。
	// 测试默认直接用 httptest.NewServer 的真实 URL，无需改此全局变量。
	rcToolHTTPClient = &http.Client{Timeout: rcToolHTTPTimeout}
	// rcToolStreamClient SSE 流式请求专用 client：绝不设置 Timeout，靠 request context 控制生命周期。
	rcToolStreamClient = &http.Client{Timeout: 0}

	rcToolDirectoryMu sync.RWMutex
	rcToolDirectory   func() []string
)

// RegisterRCDirectory 注入本地会话 ID 目录函数（可选，供 serve 进程内直接提供已知会话列表）。
// 传入 nil 表示清除。并发安全。
func RegisterRCDirectory(fn func() []string) {
	rcToolDirectoryMu.Lock()
	rcToolDirectory = fn
	rcToolDirectoryMu.Unlock()
}

func rcToolLoadDirectory() func() []string {
	rcToolDirectoryMu.RLock()
	defer rcToolDirectoryMu.RUnlock()
	return rcToolDirectory
}

// RegisterRCTools 把 5 个 rc_session_* 原生工具注册到 reg。签名冻结于 hooks.go 的 RCToolsOptions 约定。
func RegisterRCTools(reg *tool.Registry, opts RCToolsOptions) error {
	if reg == nil {
		return errors.New("remotecontrol: RegisterRCTools requires a non-nil tool.Registry")
	}
	opts.BaseURL = strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	for _, name := range []string{
		RCToolSessionsListName,
		RCToolSessionSendName,
		RCToolSessionWaitName,
		RCToolSessionApproveName,
		RCToolSessionInterruptName,
	} {
		reg.Register(&rcToolSessionTool{name: name, opts: opts})
	}
	return nil
}

// rcToolSessionTool 通过 name 区分五个工具的具体行为，不可变、可多 goroutine 并发复用。
type rcToolSessionTool struct {
	name string
	opts RCToolsOptions
}

var _ tool.Tool = (*rcToolSessionTool)(nil)

func (t *rcToolSessionTool) Name() string { return t.name }

func (t *rcToolSessionTool) IsReadOnly(input json.RawMessage) bool {
	return t.name == RCToolSessionsListName || t.name == RCToolSessionWaitName
}

func (t *rcToolSessionTool) IsConcurrencySafe(input json.RawMessage) bool {
	return t.IsReadOnly(input)
}

func (t *rcToolSessionTool) CheckPermissions(input json.RawMessage, tctx *tool.ToolContext) *types.PermissionResult {
	if t.name != RCToolSessionInterruptName {
		// list/wait 只读；send/approve 的策略门禁全部在 Call 内执行（避免引擎二次弹卡或漏门禁）。
		return nil
	}
	if tctx != nil && tctx.Confirmed != nil && tctx.Confirmed.IsConfirmed(t.name, input) {
		return nil
	}
	return &types.PermissionResult{
		Behavior: types.PermissionAsk,
		Reason:   "中断其他会话执行需要确认（或源会话 permMode=bypass / allowRules 放行）",
	}
}

// 不实现 NeedsConfirmation()：避免 toolgate.go 在未注入 tctx.Confirmed 时对工具 fail-closed 直接拒执行。

func (t *rcToolSessionTool) InputSchema() json.RawMessage {
	var props string
	switch t.name {
	case RCToolSessionsListName:
		props = `{}`
	case RCToolSessionSendName:
		props = `{
			"sessionId":{"type":"string","description":"目标会话 ID（别名 targetSessionId，二者至少给一个非空）"},
			"targetSessionId":{"type":"string","description":"sessionId 的别名"},
			"text":{"type":"string","description":"要发送给目标会话的消息正文（别名 message；非空，≤256KB）"},
			"message":{"type":"string","description":"text 的别名"},
			"turnKey":{"type":"string","description":"可选幂等键；不传自动生成 it- 前缀随机键，重试时请传同一个 turnKey"}
		}`
	case RCToolSessionWaitName:
		props = `{
			"sessionId":{"type":"string","description":"目标会话 ID（别名 targetSessionId，二者至少给一个非空）"},
			"targetSessionId":{"type":"string","description":"sessionId 的别名"},
			"turnId":{"type":"string","description":"可选：只等待该 turnId 的 turn_done；省略则等下一个任意 turn_done"},
			"afterSeq":{"type":"number","description":"可选 SSE 游标 seq，从该序号之后开始订阅；省略取目标 /rc/state 当前 seq"},
			"timeoutSeconds":{"type":"number","description":"可选等待秒数（<=0 用服务端默认 300，最大 600）"}
		}`
	case RCToolSessionApproveName:
		props = `{
			"sessionId":{"type":"string","description":"目标会话 ID（别名 targetSessionId，二者至少给一个非空）"},
			"targetSessionId":{"type":"string","description":"sessionId 的别名"},
			"id":{"type":"string","description":"目标会话 pending 权限请求 ID（别名 permissionId，必填非空）"},
			"permissionId":{"type":"string","description":"id 的别名"},
			"allow":{"type":"boolean","description":"必填布尔值 true/false，必须显式给出：true=批准（仅低风险工具自动放行），false=拒绝"},
			"message":{"type":"string","description":"可选审批说明/拒绝理由（≤2000 字符），透传给目标会话"},
			"always":{"type":"boolean","description":"可选布尔值（默认 false）：仅在本次已通过低风险校验后是否写入会话规则"},
			"toolName":{"type":"string","description":"可选工具名提示（不可用于降低风险等级；实际以目标 state pending 中的 toolName 为准）"}
		}`
	case RCToolSessionInterruptName:
		props = `{
			"sessionId":{"type":"string","description":"目标会话 ID（别名 targetSessionId，二者至少给一个非空）"},
			"targetSessionId":{"type":"string","description":"sessionId 的别名"},
			"mode":{"type":"string","enum":["stop","interrupt-and-send"],"description":"打断模式，默认 stop；interrupt-and-send 打断后可附带 text 继续发送"},
			"text":{"type":"string","description":"可选，仅 mode=interrupt-and-send 时有意义"},
			"turnKey":{"type":"string","description":"可选幂等键，仅 mode=interrupt-and-send 时透传"}
		}`
	}
	required := []string{}
	if t.name == RCToolSessionApproveName {
		required = []string{"allow"}
	}
	raw, _ := json.Marshal(map[string]any{
		"type":                 "object",
		"properties":           json.RawMessage(props),
		"required":             required,
		"additionalProperties": true,
	})
	return raw
}

func (t *rcToolSessionTool) Description() string {
	switch t.name {
	case RCToolSessionsListName:
		return "列出当前调用方应用（app）可访问的 Remote Control 会话摘要（仅包含 ownerKey==app:<你的app> 或 acl 显式授权你的会话）。" +
			"只读、并发安全。调用方身份由服务端 ctx 注入，绝不接受也不允许传 callerAppId/caller_app_id（传入即拒绝）。" +
			"无需开启 agentInterop。参数：无必填参数（可传空对象 {}）。返回 {sessions:[...],count:N}。"
	case RCToolSessionSendName:
		return "向另一个 Remote Control 会话投递一条用户消息（走 HTTP /rc/messages，不直接改目标 model/permMode）。" +
			"参数：sessionId（别名 targetSessionId，至少一个非空）、text（别名 message，非空且 ≤256KB）、turnKey（可选幂等键，不传自动生成 it- 前缀随机键）。" +
			"幂等与重试：发消息幂等靠 turnKey；若超时或不确定是否送达，重试必须传相同的 turnKey 避免重复执行。" +
			"安全限制：调用方身份由服务端 ctx 注入，绝不传 callerAppId/caller_app_id（任何非空/存在的 callerAppId 字段都会以 caller_spoof 拒绝）。" +
			"源会话必须开启 config.agentInterop=true 且源 allowRules 放行 rc_session_send，目标会话 ownerKey/acl 必须授权当前 app，否则拒绝。"
	case RCToolSessionWaitName:
		return "订阅目标会话的 Remote Control SSE 事件流并等待回合结束（turn_done）或需要介入的事件。" +
			"参数：sessionId（别名 targetSessionId）、turnId（可选，指定则只等该 turn 的 turn_done）、afterSeq（可选游标，默认取目标当前 seq）、timeoutSeconds（默认 300，上限 600）。" +
			"返回语义：收到 turn_done 返回 {finished:true,timedOut:false,status,turnId,text,...}；收到 interrupted 返回 {finished:true,interrupted:true,...}；" +
			"收到 permission_request 立即返回 {waiting_permission:true,permissionId,toolName,input}（绝不自动批准）；收到 question_request 返回 {waiting_question:true,...}。" +
			"若返回 timedOut:true 只代表本次等待超时、不代表任务失败——任务可能仍在运行，可再次调用本工具继续等待或查看状态。" +
			"只读、并发安全；调用方身份取自服务端 ctx，禁止传 callerAppId；目标 ACL 必须授权当前 app（不要求源 agentInterop）。"
	case RCToolSessionApproveName:
		return "处理目标会话的一张待审批权限卡（转发 /rc/permission）。参数：sessionId（别名 targetSessionId）、id（别名 permissionId，必填）、allow（必填布尔值 true/false，缺省报错）、message（可选 ≤2000 字）、always（可选 bool，仅低风险校验通过后透传）、toolName（可选提示）。" +
			"高风险审批策略（A11，不会自动放行）：allow:true 时只自动批准低风险只读工具（Read/Glob/Grep/LS/NotebookRead/TodoRead）或源/目标 allowRules 显式精确放行且非高风险的工具；" +
			"Bash/Shell/Write/Edit/MultiEdit/NotebookEdit/Task/Agent/WebFetch/WebSearch/BashOutput/KillShell/KillBash/mcp__* 以及未知工具一律拒绝（code=high_risk_requires_human，需人工审批）；" +
			"rc_session_* 自审批一律拒绝（code=self_approval_forbidden）。判定以目标 state pending 中该 id 的真实 toolName/input 为准，伪造 toolName 无效；" +
			"pending 中找不到该 id 返回 permission_not_pending。allow:false 可正常转发拒绝。绝不传/篡改 updated_input。禁止传 callerAppId。"
	case RCToolSessionInterruptName:
		return "打断目标会话当前正在执行的回合。参数：sessionId（别名 targetSessionId）、mode（stop 或 interrupt-and-send，默认 stop；其它值报错）、text/turnKey（仅 interrupt-and-send 时透传）。" +
			"本工具只向上游发一次 POST /rc/interrupt，绝不递归调用其它工具或代为审批权限卡。默认权限模式下宿主会先请求用户确认（permMode=bypass 或已确认时直接执行）。" +
			"安全限制：调用方身份取自服务端 ctx，禁止传 callerAppId；源会话须 agentInterop=true 且 allowRules 放行 rc_session_interrupt，目标 ownerKey/acl 须授权当前 app。"
	}
	return "Remote Control 跨会话互通工具（禁止 callerAppId 自报身份）。"
}

func (t *rcToolSessionTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	m, err := rcToolParseInput(input)
	if err != nil {
		return rcToolErr("invalid_input", "工具入参必须是合法 JSON 对象: "+err.Error())
	}
	// 防伪：只要 input 里出现 callerAppId / caller_app_id 键就直接拒绝（不发任何 HTTP 请求）。
	if code, msg := interopCheckCallerSpoof(m); code != "" {
		return rcToolErr(code, msg)
	}
	app, errCode, errMsg := interopCallerApp(ctx)
	if errCode != "" {
		return rcToolErr(errCode, errMsg)
	}
	if _, ok := rcToolToken(t.opts); !ok {
		return rcToolErr("token_not_configured", "服务端未配置互通工具访问令牌（TokenFunc 为空或返回空串）")
	}
	if _, ok := rcToolBaseURL(t.opts); !ok {
		return rcToolErr("base_url_invalid", "互通工具 BaseURL 未配置或非法")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	switch t.name {
	case RCToolSessionsListName:
		return t.callList(ctx, app)
	case RCToolSessionSendName:
		return t.callSend(ctx, app, m, input, tctx)
	case RCToolSessionWaitName:
		return t.callWait(ctx, app, m)
	case RCToolSessionApproveName:
		return t.callApprove(ctx, app, m, input, tctx)
	case RCToolSessionInterruptName:
		return t.callInterrupt(ctx, app, m, input, tctx)
	default:
		return rcToolErr("unknown_tool", "未知互通工具: "+t.name)
	}
}

// ---------------------------------------------------------------------------
// 五个工具实现
// ---------------------------------------------------------------------------

func (t *rcToolSessionTool) callList(ctx context.Context, app string) (*tool.ToolResult, error) {
	summaries := make([]map[string]any, 0)
	dirFn := rcToolLoadDirectory()
	var candidates []string
	if dirFn != nil {
		candidates = dirFn()
	}
	if len(candidates) == 0 {
		status, body, err := rcToolDoJSON(ctx, t.opts, http.MethodGet, "/api/sessions", nil)
		if err != nil || status < 200 || status >= 300 {
			if dirFn != nil {
				// 已注册目录但本次为空、列表接口也不可用 → 返回空列表而非失败。
				return rcToolOK(map[string]any{"sessions": summaries, "count": 0})
			}
			extra := map[string]any{}
			if status > 0 {
				extra["status"] = status
			}
			msg := "获取会话列表失败"
			if status > 0 {
				msg = fmt.Sprintf("获取会话列表失败 (HTTP %d)", status)
			}
			return rcToolErrFields("list_sessions_failed", msg, extra)
		}
		candidates = interopExtractSessionIDs(body)
	}

	// 最多检查前 200 个去重后的候选 ID，防爆炸。
	uniq := make([]string, 0, len(candidates))
	uniqSeen := map[string]bool{}
	for _, id := range candidates {
		id = strings.TrimSpace(id)
		if id == "" || uniqSeen[id] {
			continue
		}
		uniqSeen[id] = true
		uniq = append(uniq, id)
		if len(uniq) >= rcToolMaxListCandidates {
			break
		}
	}
	for _, id := range uniq {
		st, code := rcToolFetchStateStatus(ctx, t.opts, id)
		if st == nil || code < 200 || code >= 300 {
			continue
		}
		if !interopTargetAllowed(st, app) {
			continue
		}
		cfg, _ := st["config"].(map[string]any)
		sid := rcToolString(st["sessionId"])
		if sid == "" {
			sid = id
		}
		summaries = append(summaries, map[string]any{
			"sessionId":    sid,
			"ownerKey":     rcToolString(st["ownerKey"]),
			"busy":         rcToolBool(st["busy"]),
			"phase":        rcToolString(st["phase"]),
			"model":        rcToolString(cfg["model"]),
			"permMode":     rcToolString(cfg["permMode"]),
			"executor":     rcToolString(cfg["executor"]),
			"runnerMode":   rcToolString(cfg["runnerMode"]),
			"agentInterop": rcToolBool(cfg["agentInterop"]),
			"updatedSeq":   st["seq"],
		})
	}
	return rcToolOK(map[string]any{"sessions": summaries, "count": len(summaries)})
}

func (t *rcToolSessionTool) callSend(ctx context.Context, app string, m map[string]any, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	targetID := rcToolTargetID(m)
	if targetID == "" {
		return rcToolErr("invalid_input", "sessionId（或 targetSessionId）不能为空")
	}
	text, _ := m["text"].(string)
	if strings.TrimSpace(text) == "" {
		if alt, ok := m["message"].(string); ok {
			text = alt
		}
	}
	if strings.TrimSpace(text) == "" {
		return rcToolErr("invalid_input", "text（或 message）不能为空字符串")
	}
	if len(text) > rcToolMaxMessageBytes {
		return rcToolErr("invalid_input", fmt.Sprintf("text 长度超过上限 %d 字节", rcToolMaxMessageBytes))
	}
	turnKey := strings.TrimSpace(rcToolString(m["turnKey"]))
	if turnKey == "" {
		turnKey = rcToolNewTurnKey(t.opts)
	}

	targetState, code, msg, ok := interopCheckTargetAccess(ctx, t.opts, app, targetID)
	_ = targetState
	if !ok {
		return rcToolErr(code, msg)
	}
	if _, code, msg, ok := interopAuthorizeSourceAction(ctx, t.opts, tctx, RCToolSessionSendName, input); !ok {
		return rcToolErr(code, msg)
	}

	status, body, err := rcToolDoJSON(ctx, t.opts, http.MethodPost, rcToolSessionPath(targetID, "messages"), map[string]any{
		"text":    text,
		"turnKey": turnKey,
	})
	if err != nil {
		return rcToolErr("http_request_failed", "发送消息请求失败: "+rcToolScrubToken(err.Error(), t.opts))
	}
	if status < 200 || status >= 300 {
		return rcToolUpstreamError("send_failed", status, body, t.opts)
	}

	res := map[string]any{}
	var upstream map[string]any
	if json.Unmarshal(body, &upstream) == nil && upstream != nil {
		for k, v := range upstream {
			res[k] = v
		}
	}
	res["turnKey"] = turnKey
	res["sessionId"] = targetID
	return rcToolOK(res)
}

func (t *rcToolSessionTool) callWait(ctx context.Context, app string, m map[string]any) (*tool.ToolResult, error) {
	targetID := rcToolTargetID(m)
	if targetID == "" {
		return rcToolErr("invalid_input", "sessionId（或 targetSessionId）不能为空")
	}
	wantTurnID := strings.TrimSpace(rcToolString(m["turnId"]))

	timeoutSec := rcToolIntValue(m["timeoutSeconds"])
	if timeoutSec <= 0 {
		timeoutSec = t.opts.DefaultTimeoutSeconds
	}
	if timeoutSec <= 0 {
		timeoutSec = rcToolDefaultWaitSeconds
	}
	if timeoutSec > rcToolMaxWaitSeconds {
		timeoutSec = rcToolMaxWaitSeconds
	}

	// 目标 ACL 门禁（先过 ACL 再订阅 SSE），同时拿目标当前 seq 作为默认游标。
	targetState, code, msg, ok := interopCheckTargetAccess(ctx, t.opts, app, targetID)
	if !ok {
		return rcToolErr(code, msg)
	}

	var startSeq uint64
	afterSeqSet := false
	if rawAfter, exists := m["afterSeq"]; exists && rawAfter != nil {
		if v, ok := rcToolUint64Val(rawAfter); ok {
			startSeq = v
			afterSeqSet = true
		}
	}
	if !afterSeqSet {
		if v, ok := rcToolUint64Val(targetState["seq"]); ok {
			startSeq = v
		}
	}
	curSeq := startSeq

	waitCtx, cancel := context.WithTimeout(ctx, time.Duration(timeoutSec)*time.Second)
	defer cancel()

	for {
		if ctx.Err() != nil {
			return &tool.ToolResult{Content: `{"cancelled":true,"timedOut":false}`, IsError: true}, nil
		}
		if waitCtx.Err() != nil {
			break
		}

		resp, err := rcToolOpenSSE(waitCtx, t.opts, targetID, curSeq)
		if err != nil {
			if ctx.Err() != nil {
				return &tool.ToolResult{Content: `{"cancelled":true,"timedOut":false}`, IsError: true}, nil
			}
			if waitCtx.Err() != nil {
				break
			}
			// 建流失败：退避后重连直到超时。
			if !interopSleepCtx(waitCtx, rcToolReconnectBackoff) {
				break
			}
			continue
		}

		if resp.StatusCode != http.StatusOK {
			_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
			_ = resp.Body.Close()
			if ctx.Err() != nil {
				return &tool.ToolResult{Content: `{"cancelled":true,"timedOut":false}`, IsError: true}, nil
			}
			return rcToolErrFields("sse_http_error", fmt.Sprintf("订阅目标会话 SSE 失败 (HTTP %d)", resp.StatusCode), map[string]any{"status": resp.StatusCode})
		}

		var donePayload map[string]any
		_, _ = interopReadSSEEvents(waitCtx, resp.Body, func(ev rcToolSSEEvent) bool {
			if u, perr := strconv.ParseUint(strings.TrimSpace(ev.ID), 10, 64); perr == nil && u > curSeq {
				curSeq = u
			}
			var outer map[string]any
			if err := json.Unmarshal(ev.Data, &outer); err != nil || outer == nil {
				return false
			}
			if seqVal, ok := rcToolUint64Val(outer["seq"]); ok && seqVal > curSeq {
				curSeq = seqVal
			}
			msgMap := outer
			if inner, ok := outer["msg"].(map[string]any); ok && inner != nil {
				msgMap = inner
			}
			typ := rcToolString(msgMap["type"])
			if typ == "" {
				typ = ev.Event
			}
			switch typ {
			case "turn_done":
				turnID := rcToolString(msgMap["turnId"])
				if wantTurnID != "" && turnID != wantTurnID {
					return false
				}
				textVal := msgMap["text"]
				if textVal == nil {
					textVal = msgMap["reply"]
				}
				if textVal == nil {
					textVal = ""
				}
				p := map[string]any{
					"status":    msgMap["status"],
					"turnId":    msgMap["turnId"],
					"text":      textVal,
					"timedOut":  false,
					"finished":  true,
					"sessionId": targetID,
				}
				if errVal, exists := msgMap["error"]; exists && errVal != nil && errVal != "" {
					p["error"] = errVal
				}
				donePayload = p
				return true
			case "interrupted":
				donePayload = map[string]any{
					"finished":    true,
					"interrupted": true,
					"reason":      msgMap["reason"],
					"turnId":      msgMap["turnId"],
					"text":        msgMap["lastUserText"],
					"timedOut":    false,
					"sessionId":   targetID,
				}
				return true
			case "permission_request":
				pid := msgMap["id"]
				if pid == nil {
					pid = msgMap["permissionId"]
				}
				if pid == nil {
					pid = msgMap["requestId"]
				}
				donePayload = map[string]any{
					"finished":           false,
					"waiting_permission": true,
					"permissionId":       pid,
					"toolName":           msgMap["toolName"],
					"input":              msgMap["input"],
					"summary":            "目标会话等待权限审批；请用 rc_session_approve（仅低风险自动放行）或人工处理",
					"timedOut":           false,
					"sessionId":          targetID,
				}
				return true
			case "question_request":
				qid := msgMap["id"]
				if qid == nil {
					qid = msgMap["questionId"]
				}
				donePayload = map[string]any{
					"finished":         false,
					"waiting_question": true,
					"questionId":       qid,
					"questions":        msgMap["questions"],
					"timedOut":         false,
					"sessionId":        targetID,
				}
				return true
			}
			return false
		})
		_ = resp.Body.Close()

		if donePayload != nil {
			return rcToolOK(donePayload)
		}
		if ctx.Err() != nil {
			return &tool.ToolResult{Content: `{"cancelled":true,"timedOut":false}`, IsError: true}, nil
		}
		if waitCtx.Err() != nil {
			break
		}
		// 流被对端提前关闭（EOF 等）且未超时 → 带最新 Last-Event-ID 游标退避重连。
		if !interopSleepCtx(waitCtx, rcToolReconnectBackoff) {
			break
		}
	}

	if ctx.Err() != nil {
		return &tool.ToolResult{Content: `{"cancelled":true,"timedOut":false}`, IsError: true}, nil
	}
	return rcToolOK(map[string]any{
		"timedOut":  true,
		"finished":  false,
		"sessionId": targetID,
		"seq":       curSeq,
		"hint":      "可再次调用 rc_session_wait 继续等待",
	})
}

func (t *rcToolSessionTool) callApprove(ctx context.Context, app string, m map[string]any, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	targetID := rcToolTargetID(m)
	if targetID == "" {
		return rcToolErr("invalid_input", "sessionId（或 targetSessionId）不能为空")
	}
	id := strings.TrimSpace(rcToolAliasString(m, "id", "permissionId"))
	if id == "" {
		return rcToolErr("invalid_input", "id（或 permissionId）不能为空")
	}
	// allow 必须显式提供且为 JSON bool，防止模型漏传被零值 false 误拒。
	allowRaw, hasAllow := m["allow"]
	allow, isBool := allowRaw.(bool)
	if !hasAllow || !isBool {
		return rcToolErr("invalid_input", "allow 字段必须显式提供布尔值 true 或 false，不能省略")
	}
	message := ""
	if rawMsg, exists := m["message"]; exists && rawMsg != nil {
		s, ok := rawMsg.(string)
		if !ok {
			return rcToolErr("invalid_input", "message 必须是字符串")
		}
		message = s
	}
	if utf8.RuneCountInString(message) > rcToolMaxMessageRunes {
		return rcToolErr("invalid_input", fmt.Sprintf("message 长度不能超过 %d 字符", rcToolMaxMessageRunes))
	}
	always := rcToolBool(m["always"])

	// 先做目标 ACL 检查，再做源策略门禁；两者通过后才考虑任何 /rc/permission 写请求。
	targetState, code, msg, ok := interopCheckTargetAccess(ctx, t.opts, app, targetID)
	if !ok {
		return rcToolErr(code, msg)
	}
	sourceState, code, msg, ok := interopAuthorizeSourceAction(ctx, t.opts, tctx, RCToolSessionApproveName, input)
	if !ok {
		return rcToolErr(code, msg)
	}

	// 以目标 /rc/state 中 pending 的服务端事实为准（防模型把 Bash 伪报成 Read）。
	pendingItem, found := interopFindPendingPermission(targetState, id)
	if !found {
		return rcToolErr("permission_not_pending", fmt.Sprintf("目标会话当前 pending 中不存在 id=%s 的待审批项（可能已决议或不在等待权限），拒绝审批", id))
	}
	toolName := rcToolString(pendingItem["toolName"])
	var pendingInput json.RawMessage
	if rawIn, ok := pendingItem["input"]; ok && rawIn != nil {
		if b, err := json.Marshal(rawIn); err == nil {
			pendingInput = b
		}
	}
	if len(pendingInput) == 0 {
		pendingInput = json.RawMessage(`{}`)
	}

	if allow {
		if interopIsSelfApprovalTool(toolName) {
			return rcToolErr("self_approval_forbidden", fmt.Sprintf("禁止通过 rc_session_approve 自动批准互通工具自身的权限请求（%s）", toolName))
		}
		if !interopCanAutoApproveLowRisk(toolName, pendingInput, sourceState, targetState) {
			return rcToolErr("high_risk_requires_human", fmt.Sprintf("高风险或非白名单工具 %q 不允许 Agent 自动批准，必须由人类在会话界面审批", toolName))
		}
	}

	body := map[string]any{
		"id":    id,
		"allow": allow,
	}
	if message != "" {
		body["message"] = message
	}
	if always {
		body["always"] = true
	}
	// 绝不包含 updated_input / updatedInput：不篡改他人审批入参。

	status, respBody, err := rcToolDoJSON(ctx, t.opts, http.MethodPost, rcToolSessionPath(targetID, "permission"), body)
	if err != nil {
		return rcToolErr("http_request_failed", "审批请求失败: "+rcToolScrubToken(err.Error(), t.opts))
	}
	if status < 200 || status >= 300 {
		codeStr := "permission_request_failed"
		if status == http.StatusConflict {
			codeStr = "permission_conflict"
		}
		upstreamMsg := interopExtractUpstreamError(respBody, t.opts)
		full := fmt.Sprintf("目标 /rc/permission 返回 HTTP %d（可能已过期、已决议或冲突）", status)
		if upstreamMsg != "" {
			full += ": " + upstreamMsg
		}
		return rcToolErrFields(codeStr, full, map[string]any{"status": status})
	}

	res := map[string]any{
		"ok":        true,
		"approved":  allow,
		"sessionId": targetID,
		"id":        id,
	}
	if allow {
		res["toolName"] = toolName
	}
	var up map[string]any
	if json.Unmarshal(respBody, &up) == nil && up != nil {
		for k, v := range up {
			res[k] = v
		}
		res["ok"] = true
		res["approved"] = allow
	}
	return rcToolOK(res)
}

func (t *rcToolSessionTool) callInterrupt(ctx context.Context, app string, m map[string]any, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	targetID := rcToolTargetID(m)
	if targetID == "" {
		return rcToolErr("invalid_input", "sessionId（或 targetSessionId）不能为空")
	}
	mode := strings.TrimSpace(rcToolString(m["mode"]))
	if mode == "" {
		mode = "stop"
	}
	if mode != "stop" && mode != "interrupt-and-send" {
		return rcToolErr("invalid_input", fmt.Sprintf("mode 只支持 stop 或 interrupt-and-send，收到: %q", mode))
	}

	_, code, msg, ok := interopCheckTargetAccess(ctx, t.opts, app, targetID)
	if !ok {
		return rcToolErr(code, msg)
	}
	if _, code, msg, ok := interopAuthorizeSourceAction(ctx, t.opts, tctx, RCToolSessionInterruptName, input); !ok {
		return rcToolErr(code, msg)
	}

	body := map[string]any{"mode": mode}
	if mode == "interrupt-and-send" {
		if text := rcToolString(m["text"]); text != "" {
			body["text"] = text
		}
		if tk := strings.TrimSpace(rcToolString(m["turnKey"])); tk != "" {
			body["turnKey"] = tk
		}
	}

	// 只发这一次 HTTP POST，绝不递归调用本进程其它工具或代为调用 /rc/permission。
	status, respBody, err := rcToolDoJSON(ctx, t.opts, http.MethodPost, rcToolSessionPath(targetID, "interrupt"), body)
	if err != nil {
		return rcToolErr("http_request_failed", "中断请求失败: "+rcToolScrubToken(err.Error(), t.opts))
	}
	if status < 200 || status >= 300 {
		return rcToolUpstreamError("interrupt_failed", status, respBody, t.opts)
	}
	return rcToolOK(map[string]any{"ok": true, "mode": mode})
}

// ---------------------------------------------------------------------------
// 身份 / 防伪 / 源策略 / 目标 ACL 辅助函数（interop 前缀）
// ---------------------------------------------------------------------------

// interopCallerApp 从 ctx 提取并校验调用方 app 身份；成功返回 app 与非空字符串之外的零值错误码。
func interopCallerApp(ctx context.Context) (app string, errCode string, errMsg string) {
	if ctx == nil || !types.HasApp(ctx) {
		return "", "app_identity_required", "缺少服务端注入的 app 身份（ctx 未显式设置 app），拒绝跨会话互通调用"
	}
	app = types.AppFromContext(ctx)
	trimmed := strings.TrimSpace(app)
	if trimmed == "" || trimmed == types.DefaultAppID {
		return "", "app_identity_required", "app 身份为空或 unknown，拒绝跨会话互通调用"
	}
	if types.IsClaimedApp(app) {
		return "", "claimed_app_forbidden", "claimed: 前缀的 app 为未经凭据背书的自报身份，禁止跨会话互通"
	}
	if strings.HasPrefix(app, "internal:") || strings.HasPrefix(app, "user:") || strings.Contains(app, ":") {
		return "", "app_identity_required", "仅允许纯应用 appId 身份进行互通（拒绝 internal:/user:/带冒号前缀）"
	}
	return app, "", ""
}

func interopCheckCallerSpoof(m map[string]any) (code string, msg string) {
	for _, k := range []string{"callerAppId", "caller_app_id"} {
		if _, exists := m[k]; exists {
			return "caller_spoof", "不接受 callerAppId 参数：调用方身份由服务端上下文（ctx）注入，不可由入参指定或伪造"
		}
	}
	return "", ""
}

func interopSourceSessionID(ctx context.Context, tctx *tool.ToolContext) string {
	if tctx != nil {
		if sid := strings.TrimSpace(tctx.SessionID); sid != "" {
			return sid
		}
	}
	return strings.TrimSpace(trace.From(ctx).SessionID)
}

// interopMatchAllowRules 判断规则列表是否命中 (toolName, inputJSON)。
func interopMatchAllowRules(rules []rcToolAllowRule, toolName string, inputJSON json.RawMessage) bool {
	toolName = strings.TrimSpace(toolName)
	if toolName == "" {
		return false
	}
	for _, r := range rules {
		tn := r.ToolName
		if tn == "" {
			continue
		}
		toolMatch := tn == "*" || strings.EqualFold(tn, toolName) ||
			(strings.HasPrefix(tn, "mcp__") && strings.HasPrefix(toolName, tn+"__"))
		if !toolMatch {
			continue
		}
		if r.Pattern == "" || interopPatternMatches(r.Pattern, r.Prefix, inputJSON) {
			return true
		}
	}
	return false
}

func interopPatternMatches(pattern string, prefix bool, inputJSON []byte) bool {
	if pattern == "" {
		return true
	}
	var fields []string
	var cmd string
	var m map[string]any
	if json.Unmarshal(inputJSON, &m) == nil && m != nil {
		for _, k := range []string{"command", "text", "message", "path"} {
			if s, ok := m[k].(string); ok {
				fields = append(fields, s)
				if k == "command" {
					cmd = s
				}
			}
		}
	}
	joined := strings.Join(fields, "\n")
	var compactBuf bytes.Buffer
	compact := string(inputJSON)
	if err := json.Compact(&compactBuf, inputJSON); err == nil {
		compact = compactBuf.String()
	}

	if prefix {
		return strings.HasPrefix(joined, pattern) || strings.HasPrefix(cmd, pattern)
	}
	pat := strings.Trim(pattern, "*")
	if pat == "" {
		return true
	}
	return strings.Contains(joined, pat) || strings.Contains(compact, pat) || strings.Contains(cmd, pat)
}

// interopCheckTargetAccess 显式校验目标会话存在且 ownerKey/acl 允许 app 访问。
// 返回目标 state（2xx 时）或错误码与可读错误说明（不回显目标敏感配置/ownerKey）。
func interopCheckTargetAccess(ctx context.Context, opts RCToolsOptions, app, targetID string) (targetState map[string]any, errCode string, errMsg string, ok bool) {
	targetID = strings.TrimSpace(targetID)
	if targetID == "" {
		return nil, "invalid_input", "目标 sessionId 不能为空", false
	}
	status, body, err := rcToolDoJSON(ctx, opts, http.MethodGet, rcToolSessionPath(targetID, "state"), nil)
	if err != nil {
		return nil, "target_not_found", "目标会话不存在或当前不可访问", false
	}
	if status < 200 || status >= 300 {
		return nil, "target_not_found", fmt.Sprintf("目标会话不存在或当前不可访问 (HTTP %d)", status), false
	}
	var st map[string]any
	if json.Unmarshal(body, &st) != nil || st == nil {
		return nil, "target_state_invalid", "目标会话状态响应格式异常", false
	}
	if !interopTargetAllowed(st, app) {
		return nil, "cross_owner_forbidden", "cross-owner target not permitted", false
	}
	return st, "", "", true
}

func interopTargetAllowed(st map[string]any, app string) bool {
	if app == "" {
		return false
	}
	want := "app:" + app
	if rcToolString(st["ownerKey"]) == want {
		return true
	}
	switch acl := st["acl"].(type) {
	case []any:
		for _, item := range acl {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	case []string:
		for _, s := range acl {
			if s == want {
				return true
			}
		}
	}
	return false
}

// interopAuthorizeSourceAction 源门禁三件套：有效 app（外层已校验）+ 源 state config.agentInterop==true +
// 源 allowRules 命中 sourceActionToolName。全部满足才返回源 state。
func interopAuthorizeSourceAction(ctx context.Context, opts RCToolsOptions, tctx *tool.ToolContext, sourceActionToolName string, inputJSON json.RawMessage) (sourceState map[string]any, errCode string, errMsg string, ok bool) {
	srcID := interopSourceSessionID(ctx, tctx)
	if srcID == "" {
		return nil, "source_session_unknown", "无法确定调用方源会话 ID（tctx.SessionID 与 trace SessionID 均为空），写操作 fail-closed 拒绝", false
	}
	status, body, err := rcToolDoJSON(ctx, opts, http.MethodGet, rcToolSessionPath(srcID, "state"), nil)
	if err != nil || status < 200 || status >= 300 {
		return nil, "source_policy_denied", "无法读取源会话策略状态（/rc/state 非 2xx 或网络失败），fail-closed 拒绝", false
	}
	var st map[string]any
	if json.Unmarshal(body, &st) != nil || st == nil {
		return nil, "source_policy_denied", "源会话策略状态格式异常，fail-closed 拒绝", false
	}
	cfg, _ := st["config"].(map[string]any)
	if !rcToolBool(cfg["agentInterop"]) {
		return nil, "agent_interop_disabled", "源会话未开启 config.agentInterop，拒绝跨会话写操作", false
	}
	rules := rcToolExtractAllowRules(st)
	if len(inputJSON) == 0 {
		inputJSON = json.RawMessage(`{}`)
	}
	if !interopMatchAllowRules(rules, sourceActionToolName, inputJSON) {
		return nil, "allow_rules_denied", fmt.Sprintf("源会话 allowRules 未放行 %s，拒绝跨会话写操作", sourceActionToolName), false
	}
	return st, "", "", true
}

func rcToolFetchStateStatus(ctx context.Context, opts RCToolsOptions, id string) (map[string]any, int) {
	status, body, err := rcToolDoJSON(ctx, opts, http.MethodGet, rcToolSessionPath(id, "state"), nil)
	if err != nil || status < 200 || status >= 300 {
		return nil, status
	}
	var st map[string]any
	if json.Unmarshal(body, &st) != nil {
		return nil, 500
	}
	return st, status
}

func interopExtractSessionIDs(body []byte) []string {
	extractFromElem := func(elem any) string {
		switch v := elem.(type) {
		case string:
			return strings.TrimSpace(v)
		case map[string]any:
			if s := rcToolString(v["id"]); s != "" {
				return strings.TrimSpace(s)
			}
			if s := rcToolString(v["sessionId"]); s != "" {
				return strings.TrimSpace(s)
			}
			if sp, ok := v["spec"].(map[string]any); ok {
				if s := rcToolString(sp["id"]); s != "" {
					return strings.TrimSpace(s)
				}
			}
		}
		return ""
	}
	var out []string
	var arr []any
	if json.Unmarshal(body, &arr) == nil {
		for _, e := range arr {
			if s := extractFromElem(e); s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	var obj map[string]any
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return nil
	}
	for _, key := range []string{"sessions", "items"} {
		if list, ok := obj[key].([]any); ok {
			for _, e := range list {
				if s := extractFromElem(e); s != "" {
					out = append(out, s)
				}
			}
			return out
		}
	}
	return nil
}

func rcToolExtractAllowRules(st map[string]any) []rcToolAllowRule {
	raw, ok := st["allowRules"]
	if !ok || raw == nil {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return nil
	}
	var rules []rcToolAllowRule
	if json.Unmarshal(b, &rules) != nil {
		return nil
	}
	return rules
}

// ---------------------------------------------------------------------------
// 审批风险策略辅助函数
// ---------------------------------------------------------------------------

func interopFindPendingPermission(st map[string]any, id string) (map[string]any, bool) {
	list, ok := st["pending"].([]any)
	if !ok || len(list) == 0 {
		return nil, false
	}
	for _, item := range list {
		m, ok := item.(map[string]any)
		if !ok || m == nil {
			continue
		}
		iid := rcToolString(m["id"])
		if iid == "" {
			iid = rcToolString(m["requestId"])
		}
		if iid != id {
			continue
		}
		if s := rcToolString(m["status"]); s != "" && s != "pending" {
			return nil, false
		}
		return m, true
	}
	return nil, false
}

func interopIsSelfApprovalTool(toolName string) bool {
	name := strings.ToLower(strings.TrimSpace(toolName))
	candidates := []string{
		RCToolSessionApproveName,
		RCToolSessionSendName,
		RCToolSessionInterruptName,
		RCToolSessionWaitName,
		RCToolSessionsListName,
	}
	for _, c := range candidates {
		if name == c {
			return true
		}
		if strings.HasPrefix(name, "mcp__") && strings.HasSuffix(name, "__"+c) {
			return true
		}
	}
	return false
}

func interopIsLowRiskTool(toolName string) bool {
	switch strings.ToLower(strings.TrimSpace(toolName)) {
	case "read", "glob", "grep", "ls", "notebookread", "todoread":
		return true
	}
	return false
}

func interopIsHighRiskTool(toolName string) bool {
	tn := strings.TrimSpace(toolName)
	if tn == "" || strings.HasPrefix(strings.ToLower(tn), "mcp__") {
		return true
	}
	switch strings.ToLower(tn) {
	case "bash", "shell", "write", "edit", "multiedit", "notebookedit",
		"task", "agent", "webfetch", "websearch", "bashoutput", "killshell", "killbash":
		return true
	}
	return false
}

func interopCanAutoApproveLowRisk(toolName string, inputJSON []byte, sourceState, targetState map[string]any) bool {
	if interopIsLowRiskTool(toolName) {
		return true
	}
	if interopIsHighRiskTool(toolName) {
		return false
	}
	// 非低风险白名单且不在已知高风险清单的其余工具：只有源/目标 allowRules 存在
	// ToolName 精确等于该工具名（非 "*"）且 pattern 匹配（或为空）的规则才放行。
	rules := append(rcToolExtractAllowRules(sourceState), rcToolExtractAllowRules(targetState)...)
	for _, r := range rules {
		if r.ToolName == "" || r.ToolName == "*" || r.ToolName != toolName {
			continue
		}
		if strings.HasPrefix(r.ToolName, "mcp__") || r.ToolName != strings.TrimSpace(r.ToolName) {
			continue
		}
		if r.Pattern == "" || interopPatternMatches(r.Pattern, r.Prefix, inputJSON) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// HTTP / SSE / JSON 底层工具（rcTool 前缀）
// ---------------------------------------------------------------------------

func rcToolToken(opts RCToolsOptions) (string, bool) {
	if opts.TokenFunc == nil {
		return "", false
	}
	tok := strings.TrimSpace(opts.TokenFunc())
	if tok == "" {
		return "", false
	}
	return tok, true
}

func rcToolBaseURL(opts RCToolsOptions) (string, bool) {
	base := strings.TrimRight(strings.TrimSpace(opts.BaseURL), "/")
	if base == "" {
		return "", false
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return "", false
	}
	return base, true
}

func rcToolSessionPath(targetID, sub string) string {
	return "/api/sessions/" + url.PathEscape(targetID) + "/rc/" + sub
}

func rcToolDoJSON(ctx context.Context, opts RCToolsOptions, method, path string, body any) (int, []byte, error) {
	tok, ok := rcToolToken(opts)
	if !ok {
		return 0, nil, errors.New("token not configured")
	}
	base, ok := rcToolBaseURL(opts)
	if !ok {
		return 0, nil, errors.New("base url invalid")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	reqCtx, cancel := context.WithTimeout(ctx, rcToolHTTPTimeout)
	defer cancel()

	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(raw)
	}
	u := base + path
	// 防御：URL 绝不携带 token= 查询参数。
	if pu, err := url.Parse(u); err == nil {
		q := pu.Query()
		q.Del("token")
		pu.RawQuery = q.Encode()
		u = pu.String()
	}
	req, err := http.NewRequestWithContext(reqCtx, method, u, reader)
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	// 绝不设置 X-RC-User 或 X-App-Id。

	client := rcToolHTTPClient
	if client == nil {
		client = &http.Client{Timeout: rcToolHTTPTimeout}
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
	if err != nil {
		return resp.StatusCode, nil, err
	}
	return resp.StatusCode, data, nil
}

func rcToolOpenSSE(ctx context.Context, opts RCToolsOptions, targetID string, cursor uint64) (*http.Response, error) {
	tok, ok := rcToolToken(opts)
	if !ok {
		return nil, errors.New("token not configured")
	}
	base, ok := rcToolBaseURL(opts)
	if !ok {
		return nil, errors.New("base url invalid")
	}
	curStr := strconv.FormatUint(cursor, 10)
	u := base + rcToolSessionPath(targetID, "events") + "?after=" + url.QueryEscape(curStr)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	req.Header.Set("Accept", "text/event-stream")
	req.Header.Set("Last-Event-ID", curStr)

	client := rcToolStreamClient
	if client == nil {
		client = &http.Client{Timeout: 0}
	}
	return client.Do(req)
}

func rcToolUpstreamError(prefix string, status int, body []byte, opts RCToolsOptions) (*tool.ToolResult, error) {
	upstreamCode := ""
	upMsg := interopExtractUpstreamErrorWithCode(body, opts, &upstreamCode)
	msg := fmt.Sprintf("%s: upstream HTTP %d", prefix, status)
	if upMsg != "" {
		msg += ": " + upMsg
	}
	extra := map[string]any{"status": status}
	if upstreamCode != "" {
		extra["upstreamCode"] = upstreamCode
	}
	return rcToolErrFields(prefix, msg, extra)
}

func interopExtractUpstreamError(body []byte, opts RCToolsOptions) string {
	return interopExtractUpstreamErrorWithCode(body, opts, nil)
}

func interopExtractUpstreamErrorWithCode(body []byte, opts RCToolsOptions, codeOut *string) string {
	scrubbed := rcToolScrubToken(string(body), opts)
	var m map[string]any
	if json.Unmarshal([]byte(scrubbed), &m) == nil && m != nil {
		if codeOut != nil {
			*codeOut = rcToolString(m["code"])
		}
		if s := rcToolString(m["error"]); s != "" {
			return rcToolTruncateRunes(s, 300)
		}
		if s := rcToolString(m["message"]); s != "" {
			return rcToolTruncateRunes(s, 300)
		}
	}
	return rcToolTruncateRunes(strings.TrimSpace(scrubbed), 300)
}

func rcToolScrubToken(s string, opts RCToolsOptions) string {
	if opts.TokenFunc != nil {
		if tok := strings.TrimSpace(opts.TokenFunc()); tok != "" {
			s = strings.ReplaceAll(s, tok, "***")
		}
	}
	return s
}

func rcToolTruncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

func rcToolNewTurnKey(opts RCToolsOptions) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "it-" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("it-%016x", rcToolNow(opts).UnixNano())
}

func rcToolNow(opts RCToolsOptions) time.Time {
	if opts.Now != nil {
		return opts.Now()
	}
	return time.Now()
}

func rcToolParseInput(input json.RawMessage) (map[string]any, error) {
	trimmed := strings.TrimSpace(string(input))
	if trimmed == "" {
		return map[string]any{}, nil
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(trimmed), &m); err != nil {
		return nil, err
	}
	if m == nil {
		m = map[string]any{}
	}
	return m, nil
}

func rcToolString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func rcToolAliasString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if s := strings.TrimSpace(rcToolString(m[k])); s != "" {
			return s
		}
	}
	return ""
}

func rcToolTargetID(m map[string]any) string {
	return rcToolAliasString(m, "sessionId", "targetSessionId")
}

func rcToolBool(v any) bool {
	b, _ := v.(bool)
	return b
}

func rcToolUint64Val(v any) (uint64, bool) {
	switch n := v.(type) {
	case float64:
		if n >= 0 && n == float64(uint64(n)) {
			return uint64(n), true
		}
	case int:
		if n >= 0 {
			return uint64(n), true
		}
	case uint64:
		return n, true
	case string:
		u, err := strconv.ParseUint(strings.TrimSpace(n), 10, 64)
		return u, err == nil
	case json.Number:
		u, err := strconv.ParseUint(n.String(), 10, 64)
		return u, err == nil
	}
	return 0, false
}

func rcToolIntValue(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case json.Number:
		f, _ := n.Float64()
		return int(f)
	case string:
		f, _ := strconv.ParseFloat(strings.TrimSpace(n), 64)
		return int(f)
	}
	return 0
}

func rcToolJSON(v any, isErr bool) (*tool.ToolResult, error) {
	b, err := json.Marshal(v)
	if err != nil {
		b = []byte(`{"error":"failed to marshal tool result","code":"marshal_error"}`)
		isErr = true
	}
	return &tool.ToolResult{Content: string(b), IsError: isErr}, nil
}

func rcToolOK(v any) (*tool.ToolResult, error) { return rcToolJSON(v, false) }

func rcToolErr(code, msg string) (*tool.ToolResult, error) {
	return rcToolJSON(map[string]any{"error": msg, "code": code}, true)
}

func rcToolErrFields(code, msg string, extra map[string]any) (*tool.ToolResult, error) {
	m := map[string]any{"error": msg, "code": code}
	for k, v := range extra {
		if k == "error" || k == "code" {
			continue
		}
		m[k] = v
	}
	return rcToolJSON(m, true)
}

func interopSleepCtx(ctx context.Context, d time.Duration) bool {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

type rcToolSSEEvent struct {
	ID    string
	Event string
	Data  []byte
}

// interopReadSSEEvents 读取 SSE 流：支持多行 data、空行触发、忽略 ":" 注释，单事件上限 16MB。
// 回调返回 true 表示命中目标事件、停止读取并立即向上层返回。返回 (stoppedByCallback, error)。
func interopReadSSEEvents(ctx context.Context, r io.Reader, onEvent func(rcToolSSEEvent) bool) (bool, error) {
	br := bufio.NewReaderSize(r, 64*1024)
	var dataLines []string
	var dataBytes int
	var eventName string
	// lastEventID 在 SSE 规范里跨事件保持，直到遇到新的非空 id 字段。
	var lastEventID string

	dispatch := func() bool {
		if len(dataLines) == 0 {
			eventName = ""
			dataBytes = 0
			return false
		}
		ev := rcToolSSEEvent{
			ID:    lastEventID,
			Event: eventName,
			Data:  []byte(strings.Join(dataLines, "\n")),
		}
		dataLines = nil
		dataBytes = 0
		eventName = ""
		return onEvent(ev)
	}

	for {
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		line, err := rcToolReadSSELine(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return false, io.EOF
			}
			return false, err
		}
		if line == "" {
			if dispatch() {
				return true, nil
			}
			continue
		}
		if strings.HasPrefix(line, ":") {
			continue // 心跳/注释行
		}
		field := line
		value := ""
		if idx := strings.IndexByte(line, ':'); idx >= 0 {
			field = line[:idx]
			value = line[idx+1:]
			if strings.HasPrefix(value, " ") {
				value = value[1:]
			}
		}
		switch field {
		case "data":
			dataLines = append(dataLines, value)
			dataBytes += len(value) + 1
			if dataBytes > rcToolMaxSSEEventBytes {
				return false, errors.New("rc_tool: SSE event exceeds 16MB limit")
			}
		case "id":
			if !strings.ContainsRune(value, 0) {
				lastEventID = value
			}
		case "event":
			eventName = value
		}
	}
}

func rcToolReadSSELine(br *bufio.Reader) (string, error) {
	var parts []byte
	for {
		frag, err := br.ReadSlice('\n')
		parts = append(parts, frag...)
		if len(parts) > rcToolMaxSSEEventBytes {
			return "", errors.New("rc_tool: SSE line exceeds 16MB limit")
		}
		if err == nil {
			break
		}
		if errors.Is(err, bufio.ErrBufferFull) {
			continue
		}
		// EOF 且 parts 非空：最后一行没有换行符也返回处理（下次再返回 EOF）。
		if errors.Is(err, io.EOF) && len(parts) > 0 {
			return strings.TrimRight(string(parts), "\r\n"), nil
		}
		return "", err
	}
	s := string(parts)
	s = strings.TrimSuffix(s, "\n")
	s = strings.TrimSuffix(s, "\r")
	return s, nil
}
