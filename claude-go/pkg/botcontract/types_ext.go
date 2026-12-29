package botcontract

import "encoding/json"

// OneShotConfig 是一次性受限执行（oneshot_agent）的配置覆盖。
type OneShotConfig struct {
	Enabled      bool     `json:"enabled,omitempty"`
	ModelAlias   string   `json:"modelAlias,omitempty"`
	ToolProfile  string   `json:"toolProfile,omitempty"`
	AllowedTools []string `json:"allowedTools,omitempty"`
}

// IsOneShot 报告 DispatchRequest 是否为一次性执行模式。
func (r DispatchRequest) IsOneShot() bool {
	return r.ExecutorType == "oneshot_agent" || r.OneShot.Enabled
}

// MarshalJSON 同时输出 snake_case 与 camelCase 的新增字段，保证 BFF / 前端两种读法都能拿到。
func (c ResultCard) MarshalJSON() ([]byte, error) {
	type plain ResultCard
	raw, err := json.Marshal(plain(c))
	if err != nil {
		return nil, err
	}
	m := map[string]json.RawMessage{}
	_ = json.Unmarshal(raw, &m)
	if c.ReportMarkdown != "" {
		b1, _ := json.Marshal(c.ReportMarkdown)
		m["report_markdown"] = b1
		m["reportMarkdown"] = b1
	}
	if c.RunID != "" {
		b2, _ := json.Marshal(c.RunID)
		m["run_id"] = b2
		m["runId"] = b2
	}
	return json.Marshal(m)
}

// UnmarshalJSON 兼容 snake_case / camelCase 两种结果卡字段名。
func (c *ResultCard) UnmarshalJSON(data []byte) error {
	type plain ResultCard
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	var aux struct {
		ReportMarkdownCamel string `json:"reportMarkdown"`
		RunIDCamel          string `json:"runId"`
	}
	if err := json.Unmarshal(data, &aux); err == nil {
		if p.ReportMarkdown == "" {
			p.ReportMarkdown = aux.ReportMarkdownCamel
		}
		if p.RunID == "" {
			p.RunID = aux.RunIDCamel
		}
	}
	*c = ResultCard(p)
	return nil
}

func (o *OneShotConfig) UnmarshalJSON(data []byte) error {
	var b bool
	if err := json.Unmarshal(data, &b); err == nil {
		*o = OneShotConfig{Enabled: b}
		return nil
	}
	type plain OneShotConfig
	var p plain
	if err := json.Unmarshal(data, &p); err != nil {
		return err
	}
	if !p.Enabled {
		// 传了对象（非 false 布尔）即表示启用一次性执行
		p.Enabled = true
	}
	*o = OneShotConfig(p)
	return nil
}

// UnmarshalJSON 兼容 camelCase 与 snake_case 字段名（含 maxRunTokens 作为 maxTokens 别名）。
func (r *DispatchRequest) UnmarshalJSON(data []byte) error {
	var raw map[string]json.RawMessage
	if err := json.Unmarshal(data, &raw); err != nil {
		return err
	}
	pickStr := func(dst *string, keys ...string) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				var s string
				if json.Unmarshal(v, &s) == nil {
					*dst = s
					return
				}
			}
		}
	}
	pickInt := func(dst *int, keys ...string) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				var n int
				if json.Unmarshal(v, &n) == nil {
					*dst = n
					return
				}
			}
		}
	}
	pickBool := func(dst *bool, keys ...string) {
		for _, k := range keys {
			if v, ok := raw[k]; ok {
				var b bool
				if json.Unmarshal(v, &b) == nil {
					*dst = b
					return
				}
			}
		}
	}
	var out DispatchRequest
	pickStr(&out.SubjectKey, "subjectKey", "subject_key")
	pickStr(&out.Species, "species")
	pickStr(&out.Name, "name")
	pickStr(&out.Role, "role")
	pickStr(&out.Title, "title")
	pickStr(&out.Prompt, "prompt")
	pickStr(&out.ModelAlias, "modelAlias", "model_alias")
	pickBool(&out.ModelExplicit, "modelExplicit", "model_explicit")
	pickStr(&out.Cwd, "cwd")
	pickStr(&out.ToolProfile, "toolProfile", "tool_profile")
	pickBool(&out.Irreversible, "irreversible")
	pickStr(&out.SubjectKind, "subjectKind", "subject_kind")
	pickStr(&out.SessionID, "sessionId", "session_id")
	pickStr(&out.ExecutorType, "executorType", "executor_type")
	pickStr(&out.AgentName, "agentName", "agent_name")
	pickInt(&out.MaxTurns, "maxTurns", "max_turns")
	pickInt(&out.MaxTokens, "maxTokens", "max_tokens", "maxRunTokens", "max_run_tokens")
	pickInt(&out.TimeoutSec, "timeoutSec", "timeout_sec")
	pickStr(&out.SessionPolicy, "sessionPolicy", "session_policy")
	pickStr(&out.PermMode, "permMode", "perm_mode")
	pickBool(&out.MaxTurnsUnlimited, "maxTurnsUnlimited", "max_turns_unlimited")
	pickBool(&out.TurnBudgetOnly, "turnBudgetOnly", "turn_budget_only")
	for _, k := range []string{"budget"} {
		if v, ok := raw[k]; ok {
			_ = json.Unmarshal(v, &out.Budget)
			break
		}
	}

	for _, k := range []string{"allowedTools", "allowed_tools"} {
		if v, ok := raw[k]; ok {
			var tools []string
			if json.Unmarshal(v, &tools) == nil {
				out.AllowedTools = tools
				break
			}
		}
	}
	for _, k := range []string{"oneShot", "one_shot"} {
		if v, ok := raw[k]; ok {
			_ = json.Unmarshal(v, &out.OneShot)
			break
		}
	}
	*r = out
	return nil
}
