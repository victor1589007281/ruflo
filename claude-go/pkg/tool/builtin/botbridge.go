package builtin

import (
	"context"
	"encoding/json"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/tool"
	"github.com/anthropic/claude-go/pkg/types"
)

// Bot 桌面桥接工具名常量。Super Bot 编排工具与 worker 汇报工具共享同一桥接入口。
const (
	BotToolRequestDecision = "bot_request_decision"
	BotToolReportResult    = "bot_report_result"
	BotToolDispatch        = "bot_dispatch"
	BotToolListSubjects    = "bot_list_subjects"
	BotToolListItems       = "bot_list_items"
	BotToolNudgeSubject    = "bot_nudge_subject"
	BotToolSnoozeItem      = "bot_snooze_item"
	BotToolFocus           = "bot_focus"
	// BotToolWebappSessionCreate 真正创建一个新的 webapp 会话（非工位 bot_sess_）并提交首条任务指令。
	BotToolWebappSessionCreate = "webapp_session_create"
	// BotToolClassifySessions 按现有会话分类目录自动归类 webapp 会话（默认先预览）。
	BotToolClassifySessions = "bot_classify_sessions"
)

// BotBridgeHandler 处理 bot_* 工具的业务实现（由 botruntime.Runtime 实现）。
// sessionID 来自 ToolContext.SessionID（由引擎写入，模型不可伪造），toolName 为工具名。
type BotBridgeHandler interface {
	HandleBotTool(ctx context.Context, sessionID, toolName string, args json.RawMessage) (string, error)
}

var (
	botBridgeMu      sync.RWMutex
	botBridgeHandler BotBridgeHandler
)

// SetBotBridgeHandler 设置全局桥接处理器；测试可传 nil 清理。
func SetBotBridgeHandler(h BotBridgeHandler) {
	botBridgeMu.Lock()
	botBridgeHandler = h
	botBridgeMu.Unlock()
}

// HasBotBridge 报告当前是否挂载了 bot 桥接处理器。
func HasBotBridge() bool { return getBotBridgeHandler() != nil }

// IsBotBridgeTool 报告工具名是否属于依赖 bot 桥的桥接工具。
func IsBotBridgeTool(name string) bool {
	_, ok := botBridgeToolNameSet[name]
	return ok
}

var botBridgeToolNameSet = func() map[string]bool {
	m := make(map[string]bool)
	for _, t := range botBridgeToolDefs() {
		m[t.Name()] = true
	}
	return m
}()

func getBotBridgeHandler() BotBridgeHandler {
	botBridgeMu.RLock()
	defer botBridgeMu.RUnlock()
	return botBridgeHandler
}

// botBridgeTool 是全部 bot_* 桥接工具共用的轻量实现。
// 桥接未装配或缺少会话身份时返回 IsError=true，绝不静默假成功。
type botBridgeTool struct {
	name     string
	desc     string
	schema   string
	readOnly bool
}

func (t *botBridgeTool) Name() string                 { return t.name }
func (t *botBridgeTool) Description() string          { return t.desc }
func (t *botBridgeTool) InputSchema() json.RawMessage { return json.RawMessage(t.schema) }
func (t *botBridgeTool) IsReadOnly(_ json.RawMessage) bool {
	return t.readOnly
}
func (t *botBridgeTool) IsConcurrencySafe(_ json.RawMessage) bool {
	return false
}
func (t *botBridgeTool) CheckPermissions(_ json.RawMessage, _ *tool.ToolContext) *types.PermissionResult {
	return nil
}

func (t *botBridgeTool) Call(ctx context.Context, input json.RawMessage, tctx *tool.ToolContext) (*tool.ToolResult, error) {
	if tctx == nil || strings.TrimSpace(tctx.SessionID) == "" {
		return &tool.ToolResult{Content: "缺少会话身份，无法路由 bot 工具", IsError: true}, nil
	}
	h := getBotBridgeHandler()
	if h == nil {
		return &tool.ToolResult{Content: "bot 桥接未装配", IsError: true}, nil
	}
	if len(input) == 0 {
		input = json.RawMessage(`{}`)
	}
	out, err := h.HandleBotTool(ctx, tctx.SessionID, t.name, input)
	if err != nil {
		msg := err.Error()
		if msg == "" {
			msg = "bot 工具执行失败"
		}
		return &tool.ToolResult{Content: msg, IsError: true}, nil
	}
	return &tool.ToolResult{Content: out}, nil
}

func botBridgeToolDefs() []*botBridgeTool {
	return []*botBridgeTool{
		{
			name: BotToolRequestDecision,
			desc: "需要人类拍板决策时调用：提交问题与候选选项生成待拍板卡片。普通同事调用后应立即结束本轮回复等待人类答复；Super Bot 调用后创建拍板卡并继续向用户简要说明。",
			schema: `{
				"type": "object",
				"properties": {
					"question": {"type": "string", "description": "需要人类拍板的具体问题（必填）"},
					"options": {
						"type": "array",
						"description": "候选选项，建议 2-4 个；允许为空数组表示自由回答",
						"items": {
							"type": "object",
							"properties": {
								"id": {"type": "string", "description": "选项 ID，可空（空时自动编号）"},
								"label": {"type": "string", "description": "选项展示文本"},
								"style": {"type": "string", "description": "可选样式 primary | ghost | danger"}
							},
							"required": ["label"]
						}
					},
					"context": {"type": "string", "description": "决策背景、影响与依据（可选）"},
					"tier": {"type": "string", "enum": ["P0", "P1", "P2", "P3"], "description": "注意力档位，默认 P1"},
					"subjectKey": {"type": "string", "description": "关联同事 key（Super Bot 调用时可选）"}
				},
				"required": ["question"]
			}`,
		},
		{
			name: BotToolReportResult,
			desc: "完成阶段性或全部工作后汇报结构化结果卡，并自动生成审阅卡片供人类审阅。",
			schema: `{
				"type": "object",
				"properties": {
					"title": {"type": "string", "description": "结果标题（必填）"},
					"summary": {"type": "string", "description": "结果摘要（必填）"},
					"verdict": {"type": "string", "enum": ["pass", "fail", "info"], "description": "自评结论"},
					"metrics": {"type": "array", "items": {"type": "string"}, "description": "关键指标，如 p99=39ms"},
					"checks": {"type": "array", "items": {"type": "string"}, "description": "已执行验证项"},
					"risks": {"type": "array", "items": {"type": "string"}, "description": "风险与遗留问题"},
					"artifacts": {"type": "array", "items": {"type": "string"}, "description": "产物路径或链接"}
				},
				"required": ["title", "summary"]
			}`,
		},
		{
			name: BotToolDispatch,
			desc: "派活给一位同事（专家 agent）：创建或复用同事工位并异步下发任务。返回 subjectKey、runId、sessionId。",
			schema: `{
				"type": "object",
				"properties": {
					"title": {"type": "string", "description": "任务标题（必填）"},
					"prompt": {"type": "string", "description": "完整任务指令（必填）"},
					"species": {"type": "string", "description": "物种：dog/owl/fox/bee/squirrel/otter/octopus，默认 dog"},
					"name": {"type": "string", "description": "同事昵称"},
					"role": {"type": "string", "description": "角色职责，如 性能压测"},
					"modelAlias": {"type": "string", "description": "模型别名，默认 kimi:k3.2-flash"},
					"subjectKey": {"type": "string", "description": "指定已有或指定工位 key（可选）"},
					"irreversible": {"type": "boolean", "description": "是否涉及不可逆操作，默认 false"}
				},
				"required": ["title", "prompt"]
			}`,
		},
		{
			name: BotToolWebappSessionCreate,
			desc: "真正创建一个新的 webapp 会话（在 webapp 会话列表可见、可通过 /session/<sessionId> 打开），并提交首条任务指令。当用户说『创建一个新的 webapp 会话』『开一个 webapp 会话处理 X』时必须使用本工具，严禁用 bot_dispatch 建 bot_sess_ 冒充。返回 {sessionId, openUrl}，请把 openUrl 链接告诉用户。",
			schema: `{
				"type": "object",
				"properties": {
					"title": {"type": "string", "description": "会话标题（必填，不超过 200 字）"},
					"prompt": {"type": "string", "description": "首条任务指令（必填，不超过 10000 字）"},
					"model": {"type": "string", "description": "可选模型别名；留空则不传，使用 webapp 默认模型"},
					"cwd": {"type": "string", "description": "可选工作目录；非空时必须是已存在的目录"},
					"remoteBackend": {"type": "string", "enum": ["local", "claude-go"], "description": "远端执行后端，默认 local"},
					"permMode": {"type": "string", "enum": ["default", "dontAsk", "bypass"], "description": "可选权限模式，留空按 webapp 规则默认"},
					"executionTrack": {"type": "string", "enum": ["bunny", "rc"], "description": "可选执行轨道：bunny（多 worker 粘性并发，默认）或 rc（Remote Control 串行）"}
				},
				"required": ["title", "prompt"]
			}`,
		},
		{
			name:     BotToolClassifySessions,
			desc:     "按用户现有会话分类目录（session_folders）的名称与目录内会话标题自动归类 webapp 会话。只修改会话所属分类（folder_id），不会重启会话轨道；拿不准的会话保守保留未分类。默认 dryRun=true 只返回归类建议不写入；建议先预览并把建议去向告诉用户确认，用户同意后再用 dryRun=false 执行。",
			readOnly: false,
			schema: `{
				"type": "object",
				"properties": {
					"scope": {"type": "string", "enum": ["unfiled", "all"], "description": "unfiled 只整理未分类会话（默认）；all 允许调整已有归属"},
					"sessionIds": {"type": "array", "items": {"type": "string"}, "description": "可选：只处理指定会话 id 列表"},
					"dryRun": {"type": "boolean", "description": "true 只预览不写入（默认 true，先给用户看建议）；false 实际写入归类"},
					"allowCreateFolders": {"type": "boolean", "description": "是否允许为 ≥4 条聚堆主题建议新建目录，默认 false"},
					"maxAssign": {"type": "integer", "description": "单次最多归类条数，默认 80，上限 500"}
				}
			}`,
		},
		{
			name:     BotToolListSubjects,
			desc:     "列出桌面上同事工位（subjects）的当前状态、任务与摘要。",
			readOnly: true,
			schema: `{
				"type": "object",
				"properties": {
					"limit": {"type": "integer", "description": "最多返回条数，默认 50"}
				}
			}`,
		},
		{
			name:     BotToolListItems,
			desc:     "列出待拍板/待审阅等桌面卡片事项（items），默认列出 needs_you 与 snoozed。",
			readOnly: true,
			schema: `{
				"type": "object",
				"properties": {
					"states": {"type": "array", "items": {"type": "string"}, "description": "状态过滤：needs_you/snoozed/resolved/superseded"},
					"limit": {"type": "integer", "description": "最多返回条数，默认 30"}
				}
			}`,
		},
		{
			name: BotToolNudgeSubject,
			desc: "催办或向指定同事插话。mode: steer 插话 / supplement 补充到下一轮 / auto 自动选择（默认）。返回诚实 disposition。",
			schema: `{
				"type": "object",
				"properties": {
					"subjectKey": {"type": "string", "description": "同事 key（必填）"},
					"text": {"type": "string", "description": "催办或补充内容（必填）"},
					"mode": {"type": "string", "enum": ["steer", "supplement", "auto"], "description": "模式，默认 auto"}
				},
				"required": ["subjectKey", "text"]
			}`,
		},
		{
			name: BotToolSnoozeItem,
			desc: "将一张待办/拍板卡片延后指定分钟数再提醒。",
			schema: `{
				"type": "object",
				"properties": {
					"itemId": {"type": "string", "description": "卡片 ID（必填）"},
					"minutes": {"type": "integer", "description": "延后分钟数，默认 30"}
				},
				"required": ["itemId"]
			}`,
		},
		{
			name: BotToolFocus,
			desc: "开启、关闭或切换用户专注（番茄钟）状态；专注期间低优先级提醒静默。",
			schema: `{
				"type": "object",
				"properties": {
					"active": {"type": "boolean", "description": "true 开启 / false 关闭；不传表示切换当前状态"},
					"minutes": {"type": "integer", "description": "开启时的持续分钟数，默认 25"}
				}
			}`,
		},
	}
}

// registerBotBridgeTools 把全部 bot_* 桥接工具注册进 registry。
// 幂等：已在 registry 中的同名工具跳过，允许在 Base 与 Profile 注册入口同时调用。
func registerBotBridgeTools(reg *tool.Registry) {
	if reg == nil {
		return
	}
	for _, t := range botBridgeToolDefs() {
		if _, exists := reg.Get(t.name); exists {
			continue
		}
		reg.Register(t)
	}
}
