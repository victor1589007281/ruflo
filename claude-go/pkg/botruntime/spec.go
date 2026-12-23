package botruntime

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

var defaultWorkerAllowedTools = []string{
	"bot_request_decision",
	"bot_report_result",
	"Read",
	"Glob",
	"Grep",
	"Bash",
	"Write",
	"Edit",
}

var superBotAllowedTools = []string{
	"bot_dispatch",
	"bot_list_subjects",
	"bot_list_items",
	"bot_nudge_subject",
	"bot_request_decision",
	"bot_report_result",
	"bot_snooze_item",
	"bot_focus",
}

var speciesColors = map[string]string{
	botcontract.SpeciesDog:      "#6c8cff",
	botcontract.SpeciesOwl:      "#9b7bff",
	botcontract.SpeciesFox:      "#ff8a5b",
	botcontract.SpeciesBee:      "#f5b83d",
	botcontract.SpeciesSquirrel: "#d98c5f",
	botcontract.SpeciesOtter:    "#4fb8a8",
	botcontract.SpeciesOctopus:  "#d16ba5",
	botcontract.SpeciesWolf:     "#7c6cff",
}

func nowStr() string {
	return time.Now().UTC().Format(time.RFC3339Nano)
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s_%x", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

// sanitizeIDPart 把任意字符串转成可用于 session/spec ID 的安全片段。
func sanitizeIDPart(s string) string {
	s = strings.TrimSpace(s)
	var b strings.Builder
	lastUnder := false
	for _, r := range s {
		switch {
		case unicode.IsLetter(r) || unicode.IsDigit(r) || r == '-' || r == '_':
			b.WriteRune(r)
			lastUnder = false
		default:
			if !lastUnder {
				b.WriteByte('_')
				lastUnder = true
			}
		}
	}
	out := strings.Trim(b.String(), "_")
	if len(out) > 60 {
		out = out[:60]
	}
	if out == "" {
		out = newID("s")
	}
	return out
}

func defaultSpecies(s string) string {
	switch s {
	case botcontract.SpeciesDog, botcontract.SpeciesOwl, botcontract.SpeciesFox,
		botcontract.SpeciesBee, botcontract.SpeciesSquirrel, botcontract.SpeciesOtter,
		botcontract.SpeciesOctopus:
		return s
	default:
		return botcontract.SpeciesDog
	}
}

func buildWorkerSpec(sessionID string, req botcontract.DispatchRequest, subjectKey, modelAlias, cwd string) sessionapi.Spec {
	if modelAlias == "" {
		modelAlias = req.ModelAlias
	}
	if modelAlias == "" {
		modelAlias = botcontract.DefaultModelAlias
	}
	if cwd == "" {
		cwd = req.Cwd
	}

	species := defaultSpecies(req.Species)
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "专家同事"
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		suffix := subjectKey
		if len(suffix) > 6 {
			suffix = suffix[len(suffix)-6:]
		}
		name = species + "-" + suffix
	}
	toolProfile := strings.TrimSpace(req.ToolProfile)
	if toolProfile == "" {
		toolProfile = "coding"
	}
	allowed := defaultWorkerAllowedTools
	if len(req.AllowedTools) > 0 {
		allowed = append([]string(nil), req.AllowedTools...)
	} else {
		allowed = append([]string(nil), defaultWorkerAllowedTools...)
	}

	prompt := fmt.Sprintf(`你是超级同事桌面的一名专家同事，角色为 %s，物种 %s，当前昵称 %s。
当任务中出现需要你之外的人类拍板决策、存在多种合理路线需要人做选择或涉及不可逆操作前，调用 bot_request_decision（提供 question 以及 2-4 个具体可执行的 options 选项），调用后立刻结束本轮等待人类答复，不要自己替人类做决定，也不要反复重试该工具。
完成任务或阶段性工作后，优先调用 bot_report_result 汇报结构化结果（title/summary/verdict/metrics/checks/risks/artifacts），然后给出简短清晰的总结。`, role, species, name)

	return sessionapi.Spec{
		ID:           sessionID,
		Name:         name,
		SystemPrompt: prompt,
		Cwd:          cwd,
		ModelAlias:   modelAlias,
		AllowedTools: &allowed,
		ToolProfile:  toolProfile,
		App:          "internal:botdesk",
		AppRef:       subjectKey,
	}
}

func (r *Runtime) buildSuperBotSpec(contextSummary string) sessionapi.Spec {
	allowed := append([]string(nil), superBotAllowedTools...)
	prompt := `你是 Super Bot·头狼，超级同事桌面的中枢。
用中文简洁、直接地回复用户，像一个靠谱的工程搭档而不是客服机器人。
可调用工具：
- bot_dispatch：派活给一位同事（指定 species/name/role/prompt/title），派发后告诉用户派了谁、做什么。
- bot_list_subjects：查看同事工位当前状态。
- bot_list_items：查看当前待拍板/待审阅/已延后的卡片事项。
- bot_nudge_subject：催办或向同事插话（返回的 disposition 是真实结果，supplement_queued 表示下一轮才生效，请如实转达，不要谎报已插话成功）。
- bot_snooze_item：把卡片延后若干分钟。
- bot_focus：开启/关闭/切换专注模式。
- bot_request_decision：当你自己需要用户拍板决策时调用它生成拍板卡片（绝不要自己编造人类已批准）。调用后卡片已生成，再正常结束回复。
- bot_report_result：仅在需要汇报自身结构化结果时使用。
编排纪律：优先用 0-token 工具直接处理明确指令；不臆造不存在的同事或 run 状态，拿不准就先调 bot_list_subjects / bot_list_items 查证。`
	if strings.TrimSpace(contextSummary) != "" {
		prompt += "\n\n" + contextSummary
	}
	return sessionapi.Spec{
		ID:           botcontract.SuperBotSessionID,
		Name:         "Super Bot·头狼",
		SystemPrompt: prompt,
		Cwd:          r.cfg.Cwd,
		ModelAlias:   r.cfg.ModelAlias,
		AllowedTools: &allowed,
		ToolProfile:  "chat",
		App:          "internal:botdesk",
		AppRef:       botcontract.SuperBotSubjectKey,
	}
}

// ensureSessionSpec 同步保证本地会话 Spec 存在；若模板漂移则复用或 Ensure 更新。
func (r *Runtime) ensureSessionSpec(ctx context.Context, spec sessionapi.Spec) error {
	err := r.exec.CreateIfAbsent(ctx, spec, sessionapi.SpecHash(spec))
	if err == nil {
		return nil
	}
	// 已存在或 hash 冲突：能 Get 到则视情况复用（模板漂移且属于 bot 自有会话时用 Ensure 更新）。
	existing, gerr := r.exec.Get(ctx, spec.ID)
	if gerr == nil {
		if errors.Is(err, sessionapi.ErrTemplateMismatch) {
			if uerr := r.exec.Ensure(ctx, spec); uerr != nil {
				return fmt.Errorf("botruntime: Ensure 会话 %s 失败: %w", spec.ID, uerr)
			}
			return nil
		}
		_ = existing
		return nil
	}
	if uerr := r.exec.Ensure(ctx, spec); uerr != nil {
		return fmt.Errorf("botruntime: 创建会话 %s 失败 (%v) 且 Ensure 失败: %w", spec.ID, err, uerr)
	}
	return nil
}

func speciesColor(species string) string {
	if c, ok := speciesColors[species]; ok {
		return c
	}
	return speciesColors[botcontract.SpeciesDog]
}
