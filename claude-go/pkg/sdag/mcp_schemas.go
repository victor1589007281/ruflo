package sdag

type mcpToolDef struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func strSchema(desc string) map[string]any {
	return map[string]any{"type": "string", "description": desc}
}

func intSchema(desc string) map[string]any {
	return map[string]any{"type": "integer", "description": desc}
}

func boolSchema(desc string) map[string]any {
	return map[string]any{"type": "boolean", "description": desc}
}

func authSchema() map[string]any {
	return map[string]any{
		"type":        "object",
		"description": "调用凭证：{runId, runToken}。runToken 已包含在协调器唤醒消息的 curl 模板中，原样复用即可，切勿泄露给执行节点。",
		"properties": map[string]any{
			"runId":    strSchema("SDAG 运行 ID"),
			"runToken": strSchema("本次运行的协调器令牌（明文，仅来自唤醒消息）"),
		},
		"required": []string{"runId", "runToken"},
	}
}

func objSchema(props map[string]any, requiredFields ...string) map[string]any {
	all := map[string]any{"_auth": authSchema()}
	for k, v := range props {
		all[k] = v
	}
	required := append([]string{"_auth"}, requiredFields...)
	return map[string]any{
		"type":                 "object",
		"properties":           all,
		"required":             required,
		"additionalProperties": true,
	}
}

var sdagToolNames = map[string]bool{
	ToolReadState:       true,
	ToolInspect:         true,
	ToolDispatch:        true,
	ToolProposePatch:    true,
	ToolRunGate:         true,
	ToolRequestDecision: true,
	ToolCheckpoint:      true,
}

func isKnownSDAGTool(name string) bool {
	return sdagToolNames[name]
}

func sdagToolDefinitions() []mcpToolDef {
	clientCallIDProp := strSchema("可选幂等键：相同 clientCallId 的重复调用会直接返回缓存结果，不会重复执行副作用（写操作强烈推荐传入）。")
	return []mcpToolDef{
		{
			Name:        ToolReadState,
			Description: "【协调器只读工具】读取当前 DAG 运行的权威聚合状态：运行 status、specVersion、各节点 status/iteration/attempt/model/verdict/lastError、未决 openDecisions、budgetUsed、feedbackIters、lastCheckpoint 与 expectedNext。协调器在唤醒后第一步或需要确认最新状态时使用；includeOutputs=true 时附带各节点 outputs。所有参数必须携带 _auth（runToken 复用唤醒消息 curl 模板中的令牌）。",
			InputSchema: objSchema(map[string]any{
				"includeOutputs": boolSchema("是否在各节点摘要中包含 outputs 详情（默认 false）"),
			}),
		},
		{
			Name:        ToolInspect,
			Description: "【协调器只读工具】查看指定执行节点的近期会话转录（transcript 尾部）以及 LastError、GateResults、Verdict，用于判断节点卡住、失败原因或审查产出质量。lines 控制拉取条数（默认 8，上限 30），结果自动截断至 32KB。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"nodeId": strSchema("要检查的节点 ID（必须是 DAG spec 中定义的节点 id）"),
				"lines":  intSchema("拉取的最近消息条数（默认 8，最大 30）"),
			}, "nodeId"),
		},
		{
			Name:        ToolDispatch,
			Description: "【协调器调度工具】把一批处于 ready（或满足条件的失败重试）状态的节点派发给执行会话运行。通过 nodeIds 指定节点列表，可用 extraInstructions 为特定节点附加补充说明。禁止在参数中指定或修改 model（模型已锁定）。clientCallId 提供幂等性，防止网络重试或重复唤醒导致重复派发。返回各节点 accepted/turnKey 或拒绝原因。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"nodeIds": map[string]any{
					"type":        "array",
					"description": "要派发的节点 ID 列表（仅接受 ready 状态节点）",
					"items":       map[string]any{"type": "string"},
				},
				"extraInstructions": map[string]any{
					"type":                 "object",
					"description":          "按节点 ID 补充的额外指令：{\"<nodeId>\": \"补充说明\"}",
					"additionalProperties": map[string]any{"type": "string"},
				},
				"clientCallId": clientCallIDProp,
			}, "nodeIds"),
		},
		{
			Name:        ToolProposePatch,
			Description: "【协调器变更工具】提交 JSON-Patch 风格补丁动态调整运行中的 DAG（如 replace/add 修改某节点 prompt、retry 策略或 coordinator charter）。安全补丁直接应用并递增 specVersion；涉及 /model、maxIterations、/budget 或删除审批节点的敏感修改不会直接执行，而是自动创建 OpenDecision 交由人工审批（返回 applied:false, requiresApproval:true）。携带 clientCallId 保证幂等。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"patch": map[string]any{
					"type":        "array",
					"description": "补丁操作列表，每项形如 {op:\"replace\"|\"add\", path:\"/nodes/<id或下标>/prompt\", value:...}",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"op":    strSchema("操作类型：replace 或 add"),
							"path":  strSchema("JSON Pointer 路径"),
							"value": map[string]any{"description": "新值（类型取决于目标字段）"},
						},
						"required": []string{"op", "path"},
					},
				},
				"reason":       strSchema("本次修改的原因说明（会记入审计与决策上下文）"),
				"clientCallId": clientCallIDProp,
			}, "patch"),
		},
		{
			Name:        ToolRunGate,
			Description: "【协调器门禁工具】触发指定节点重跑其验收门禁（gates）。只允许执行该节点在 spec 中预先声明的命令（node.acceptance.gates 或 kind=gate 节点的 gate.command），绝不接受外部传入的任意 shell 命令；指定 gateId 时只跑该门禁，否则跑该节点全部门禁。异步执行，立即返回 {accepted, gateRunSeq}，结果稍后以事件回流。clientCallId 幂等。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"nodeId":       strSchema("要运行门禁的节点 ID"),
				"gateId":       strSchema("可选：spec 中声明的具体门禁 ID，缺省运行该节点全部已声明门禁"),
				"clientCallId": clientCallIDProp,
			}, "nodeId"),
		},
		{
			Name:        ToolRequestDecision,
			Description: "【协调器决策请求工具】当你遇到无法自行决定的岔路（如评审反复失败、需要人类确认方案、是否继续扩展迭代）时，创建一条结构化人工决策（OpenDecision）推送给用户选择。question 写清背景与问题，options 给出 2~4 个可选项（value 为机器可读值，label/description 面向用户）；blocking=true 且指定 nodeId 时会把该节点置为 waiting_human。提交后结束当前轮次等待唤醒即可，不要空轮询。clientCallId 幂等。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"question": strSchema("向用户/人类提出的问题（包含必要背景）"),
				"nodeId":   strSchema("可选：关联的节点 ID（节点级决策建议填写）"),
				"options": map[string]any{
					"type":        "array",
					"description": "候选选项列表",
					"items": map[string]any{
						"type": "object",
						"properties": map[string]any{
							"value":       strSchema("选项机器值，例如 approve / reject / retry"),
							"label":       strSchema("展示给用户的简短标签"),
							"description": strSchema("选项后果的详细说明"),
						},
						"required": []string{"value", "label"},
					},
				},
				"blocking":     boolSchema("为 true 且提供 nodeId 时，将该节点置为 waiting_human 阻塞等待回答"),
				"clientCallId": clientCallIDProp,
			}, "question", "options"),
		},
		{
			Name:        ToolCheckpoint,
			Description: "【协调器记忆工具】保存当前阶段的检查点摘要与下一步预期（summary、expectedNext，以及可选的各节点备注 nodeNotes）。系统重启或上下文压缩恢复后，协调器可凭 lastCheckpoint / expectedNext 快速恢复心智。这是纯记录操作，不会因为本次 checkpoint 调用而自我唤醒（避免自触发死循环）。建议每完成一批调度或阶段推进后调用。需携带 _auth。",
			InputSchema: objSchema(map[string]any{
				"summary":      strSchema("当前进度与关键结论的简明摘要"),
				"expectedNext": strSchema("预期的下一步动作/关注点（恢复时指引协调器继续）"),
				"nodeNotes": map[string]any{
					"type":                 "object",
					"description":          "可选：按节点 ID 记录的备注 {\"<nodeId>\": \"...\"}",
					"additionalProperties": true,
				},
				"clientCallId": clientCallIDProp,
			}, "summary"),
		},
	}
}
