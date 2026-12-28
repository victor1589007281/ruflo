package botruntime

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

const defaultRoleBackupDir = "/mnt/data/claude-go/bot/backups"

// resolveRoleSubjectKey 若 subjectKey 已被合并进主角色（bot_role_meta.merged_into），返回主角色固定 key。
func (r *Runtime) resolveRoleSubjectKey(ctx context.Context, userID, subjectKey string) string {
	subjectKey = strings.TrimSpace(subjectKey)
	if subjectKey == "" || userID == "" {
		return subjectKey
	}
	m, err := r.loadRoleMeta(ctx, userID, subjectKey)
	if err == nil && m != nil && strings.TrimSpace(m.MergedInto) != "" {
		return strings.TrimSpace(m.MergedInto)
	}
	return subjectKey
}

func isScheduleDerivedKey(key string) bool {
	return strings.HasPrefix(strings.TrimSpace(key), "subj_sched_")
}

func normalizeExecutorTypeForRole(meta *roleMetaRow) string {
	if meta != nil && strings.TrimSpace(meta.ExecutorType) != "" {
		switch strings.ToLower(strings.TrimSpace(meta.ExecutorType)) {
		case "claude_native", "native":
			return "claude_native"
		case "oneshot_agent":
			return "oneshot_agent"
		case "webapp_claude", "claude-cli", "claude_cli":
			return "webapp_claude"
		}
	}
	return "webapp_claude"
}

func isMigratedNativeRole(meta *roleMetaRow) bool {
	return meta != nil && normalizeExecutorTypeForRole(meta) == "claude_native" && strings.TrimSpace(meta.SessionID) != ""
}

func roleFromExecutor(sub botcontract.Subject, meta *roleMetaRow) string {
	if sub.Kind == botcontract.KindWorkflow {
		return "workflow"
	}
	switch normalizeExecutorTypeForRole(meta) {
	case "claude_native", "oneshot_agent":
		return "native"
	}
	if meta != nil && strings.TrimSpace(meta.ExecutorType) == "workflow" {
		return "workflow"
	}
	return "claude-cli"
}

func isEphemeralOrExternalSessionID(sid string) bool {
	sid = strings.TrimSpace(sid)
	if sid == "" || sid == botcontract.SuperBotSessionID || isLegacyBotSessionID(sid) {
		return true
	}
	for _, p := range []string{"bot_sess_", "live_sess_", "ext_sess_", "eph_", "local_sess_"} {
		if strings.HasPrefix(sid, p) {
			return true
		}
	}
	return false
}

// isRoleManageableSubject 过滤出桌面固定角色（排除 Super Bot 自身、外部 webapp 会话投影与临时会话卡片）。
func isRoleManageableSubject(sub botcontract.Subject, meta *roleMetaRow) bool {
	if strings.TrimSpace(sub.Key) == "" || sub.Key == botcontract.SuperBotSubjectKey || sub.SessionID == botcontract.SuperBotSessionID {
		return false
	}
	if sub.Kind == botcontract.KindClaudeSession || sub.Kind == "claude_session" {
		return false
	}
	if sub.Kind == botcontract.KindBot || sub.Kind == botcontract.KindWorkflow || sub.Kind == botcontract.KindAgent || sub.Kind == "" {
		if meta != nil && meta.ExecutorType != "" {
			return true
		}
		if isEphemeralOrExternalSessionID(sub.SessionID) && !isScheduleDerivedKey(sub.Key) {
			// 尚未绑定会话但属于固定角色的也保留；仅排除明确临时前缀的 key。
			if strings.HasPrefix(sub.Key, "eph_") || strings.HasPrefix(sub.Key, "tmp_") {
				return false
			}
		}
		return true
	}
	return meta != nil && meta.ExecutorType != ""
}

func metaForSubject(metaMap map[string]roleMetaRow, key string) *roleMetaRow {
	if m, ok := metaMap[key]; ok {
		cp := m
		return &cp
	}
	return nil
}

// ListRoles 返回角色管理列表（合并 subjects 与 bot_role_meta；归档角色带 archived=true 一并返回供前端筛选）。
func (r *Runtime) ListRoles(ctx context.Context, userID string) ([]botcontract.RoleDTO, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userID 不能为空", botcontract.ErrInvalidInput)
	}
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return nil, err
	}
	metaMap, merr := r.listRoleMeta(ctx, userID)
	if merr != nil {
		metaMap = map[string]roleMetaRow{}
	}

	out := make([]botcontract.RoleDTO, 0, len(subs))
	seen := make(map[string]bool, len(subs))
	for _, sub := range subs {
		m := metaForSubject(metaMap, sub.Key)
		if !isRoleManageableSubject(sub, m) {
			continue
		}
		seen[sub.Key] = true
		out = append(out, roleDTOFrom(sub, m))
	}
	// 补齐仅存在于 meta 的角色行（极端情况下 subject 行被外部清理）。
	for k, m := range metaMap {
		if seen[k] || k == botcontract.SuperBotSubjectKey {
			continue
		}
		sub := botcontract.Subject{Key: k, Kind: botcontract.KindBot, Name: k, SessionID: m.SessionID}
		out = append(out, roleDTOFrom(sub, &m))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].SubjectKey < out[j].SubjectKey })
	return out, nil
}

// UpdateRoleConfig 更新 bot_role_meta（不触发任何模型回合），返回更新后的 RoleDTO。
func (r *Runtime) UpdateRoleConfig(ctx context.Context, userID, subjectKey string, patch botcontract.RoleConfigPatch) (*botcontract.RoleDTO, error) {
	subjectKey = strings.TrimSpace(subjectKey)
	if subjectKey == "" {
		return nil, fmt.Errorf("subjectKey 不能为空")
	}
	uid := r.resolveScheduleUserID(ctx, userID, subjectKey)
	m := roleMetaRow{UserID: uid, SubjectKey: subjectKey, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
	if cur, err := r.loadRoleMeta(ctx, uid, subjectKey); err == nil && cur != nil {
		m = *cur
	}
	m.UserID = uid
	m.SubjectKey = subjectKey
	// 先完成全部入参校验，任何校验失败都不写库（保持 ErrInvalidInput 供上层映射 HTTP 400）。
	if patch.MaxTurns != nil && *patch.MaxTurns < 0 {
		return nil, fmt.Errorf("%w: maxTurns 必须 >= 0（got %d，0 表示继承，负数非法）", botcontract.ErrInvalidInput, *patch.MaxTurns)
	}
	if patch.MaxTokens != nil && *patch.MaxTokens < 0 {
		return nil, fmt.Errorf("%w: maxTokens 必须 >= 0（got %d，0 表示继承，负数非法）", botcontract.ErrInvalidInput, *patch.MaxTokens)
	}
	if patch.TimeoutSec != nil && (*patch.TimeoutSec <= 0 || *patch.TimeoutSec > 86400) {
		return nil, fmt.Errorf("%w: timeoutSec 必须在 1..86400 之间（got %d，0 表示未指定）", botcontract.ErrInvalidInput, *patch.TimeoutSec)
	}
	var nextBudget *budget.Contract
	if patch.Budget != nil {
		nb, err := validateExplicitBudgetInput(patch.Budget, budget.SourceRoleMeta)
		if err != nil {
			return nil, fmt.Errorf("%w: invalid budget: %v", botcontract.ErrInvalidInput, err)
		}
		nb.Source = budget.SourceRoleMeta
		nextBudget = nb
	}

	if patch.PermMode != nil {
		pm := strings.TrimSpace(*patch.PermMode)
		switch pm {
		case "", "default", "dontAsk", "bypass", "acceptEdits", "plan":
			m.PermMode = pm
		default:
			return nil, fmt.Errorf("%w: 非法 permMode %q（仅支持 default/dontAsk/bypass/acceptEdits/plan 或空串）", botcontract.ErrInvalidInput, pm)
		}
	}

	// 先应用 Budget 契约，再用显式给出的平铺字段覆盖对应维度，最后处理 MaxTurnsUnlimited 便捷键。
	if nextBudget != nil {
		m.Budget = nextBudget
		m.MaxTurns = nextBudget.LegacyMaxTurns()
		m.MaxTokens = nextBudget.LegacyMaxTokens()
		m.MaxTurnsUnlimited = nextBudget.MaxTurns.Mode == budget.ModeUnlimited
		if ws := nextBudget.LegacyTimeoutSec(); ws > 0 {
			m.TimeoutSec = ws
		}
	}
	if patch.MaxTurns != nil {
		m.MaxTurns = *patch.MaxTurns
		if m.Budget != nil {
			if *patch.MaxTurns == 0 {
				m.Budget.MaxTurns = budget.Inherit()
			} else {
				m.Budget.MaxTurns = budget.Bounded(*patch.MaxTurns)
			}
		}
		if *patch.MaxTurns > 0 {
			m.MaxTurnsUnlimited = false
		}
	}
	if patch.MaxTokens != nil {
		m.MaxTokens = *patch.MaxTokens
		if m.Budget != nil {
			if *patch.MaxTokens == 0 {
				m.Budget.MaxTokens = budget.Inherit()
			} else {
				m.Budget.MaxTokens = budget.Bounded(*patch.MaxTokens)
			}
		}
	}
	if patch.TimeoutSec != nil {
		m.TimeoutSec = *patch.TimeoutSec
		if m.Budget != nil {
			m.Budget.WallTimeoutSec = budget.Bounded(*patch.TimeoutSec)
		}
	}
	if patch.MaxTurnsUnlimited != nil {
		m.MaxTurnsUnlimited = *patch.MaxTurnsUnlimited
		if *patch.MaxTurnsUnlimited {
			m.MaxTurns = 0
			if m.Budget == nil {
				b, err := looseFlatBudget(m.MaxTurns, m.TimeoutSec, m.MaxTokens, true, budget.SourceRoleMeta)
				if err != nil {
					return nil, fmt.Errorf("%w: %v", botcontract.ErrInvalidInput, err)
				}
				m.Budget = b
			}
			m.Budget.MaxTurns = budget.Unlimited()
		} else if m.Budget != nil && m.Budget.MaxTurns.Mode == budget.ModeUnlimited {
			m.Budget.MaxTurns = budget.Inherit()
		}
	}
	if m.Budget != nil {
		m.Budget = m.Budget.FreezeEffective()
	}
	if patch.ModelAlias != nil {
		m.ModelAlias = strings.TrimSpace(*patch.ModelAlias)
	}
	if patch.Cwd != nil {
		m.Cwd = strings.TrimSpace(*patch.Cwd)
	}
	m.UpdatedAt = nowStr()
	if err := r.upsertRoleMeta(ctx, m); err != nil {
		return nil, err
	}

	if sub, ok, err := r.findSubject(ctx, uid, subjectKey); err == nil && ok {
		dto := roleDTOFrom(sub, &m)
		return &dto, nil
	}
	dto := roleDTOFrom(botcontract.Subject{Key: subjectKey, Kind: botcontract.KindBot, Name: subjectKey, SessionID: m.SessionID}, &m)
	return &dto, nil
}

// FilterMergedSubjects 从桌面/bootstrap/subjects 投影中剔除已 merged_into 并入主角色的旧主体；
// 只过滤展示与工具列表，绝不删除 subjects 行或 runs 历史（runs 历史通过 LegacySubjectKeys 继续可查）。
func (r *Runtime) FilterMergedSubjects(ctx context.Context, userID string, subs []botcontract.Subject) []botcontract.Subject {
	if len(subs) == 0 || strings.TrimSpace(userID) == "" {
		return subs
	}
	metaMap, err := r.listRoleMeta(ctx, userID)
	if err != nil || len(metaMap) == 0 {
		return subs
	}
	merged := make(map[string]bool)
	for k, m := range metaMap {
		if strings.TrimSpace(m.MergedInto) != "" {
			merged[k] = true
		}
	}
	if len(merged) == 0 {
		return subs
	}
	out := make([]botcontract.Subject, 0, len(subs))
	for _, s := range subs {
		if !merged[s.Key] {
			out = append(out, s)
		}
	}
	return out
}

// BindNativeRole 把目标主体（含原 KindClaudeSession 常设会话）落库为固定 claude_native 角色，
// 并把 mergeSubjectKeys 指定的旧派生/临时角色合并进它（bot_role_meta.merged_into + archived）。
// 全程只做 VACUUM INTO 备份 + 元数据/投影写库，绝不触发任何模型回合，也不会新建 subj_sched_* 派生卡。
func (r *Runtime) BindNativeRole(ctx context.Context, userID string, req botcontract.RoleBindNativeRequest) (*botcontract.RoleBindNativeResponse, error) {
	targetKey := strings.TrimSpace(req.SubjectKey)
	if targetKey == "" {
		return nil, fmt.Errorf("%w: subjectKey 不能为空", botcontract.ErrInvalidInput)
	}
	if targetKey == botcontract.SuperBotSubjectKey {
		return nil, fmt.Errorf("%w: 不能把 Super Bot 自身绑定为普通角色", botcontract.ErrInvalidInput)
	}
	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" || isLegacyBotSessionID(sessionID) || sessionID == botcontract.SuperBotSessionID {
		return nil, fmt.Errorf("%w: sessionId 必须是有效的真实 webapp 会话 ID", botcontract.ErrInvalidInput)
	}
	permMode := strings.TrimSpace(req.PermMode)
	if permMode == "" {
		permMode = "bypass"
	}
	switch permMode {
	case "default", "dontAsk", "bypass", "acceptEdits", "plan":
	default:
		return nil, fmt.Errorf("非法 permMode %q（仅支持 default/dontAsk/bypass/acceptEdits/plan）", permMode)
	}
	if req.TimeoutSec < 0 || req.TimeoutSec > 86400 {
		return nil, fmt.Errorf("timeoutSec 必须在 0..86400 之间")
	}
	if req.MaxTurns < 0 || req.MaxTokens < 0 {
		return nil, fmt.Errorf("maxTurns/maxTokens 必须 >= 0")
	}

	uid := r.resolveScheduleUserID(ctx, userID, targetKey)
	mergeKeys := make([]string, 0, len(req.MergeSubjectKeys))
	for _, k := range req.MergeSubjectKeys {
		k = strings.TrimSpace(k)
		if k != "" && k != targetKey {
			mergeKeys = appendUniqueStr(mergeKeys, k)
		}
	}

	// 1. 先备份再写库：备份失败直接中止，绝不带伤写入。
	backupPath, err := r.backupBeforeRoleMigration(ctx, nil)
	if err != nil {
		return nil, err
	}

	existingSub, hasSub, err := r.findSubject(ctx, uid, targetKey)
	if err != nil {
		return nil, err
	}
	tm := roleMetaRow{UserID: uid, SubjectKey: targetKey, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
	if cur, merr := r.loadRoleMeta(ctx, uid, targetKey); merr == nil && cur != nil {
		tm = *cur
	}
	tm.UserID = uid
	tm.SubjectKey = targetKey
	tm.ExecutorType = "claude_native"
	tm.SessionID = sessionID
	tm.PermMode = permMode
	tm.SessionPolicy = "reuse_role_session"
	tm.IsScheduleDerived = false
	tm.Archived = false
	tm.MergedInto = ""
	if strings.TrimSpace(req.Cwd) != "" {
		tm.Cwd = strings.TrimSpace(req.Cwd)
	}
	if strings.TrimSpace(req.ModelAlias) != "" {
		tm.ModelAlias = strings.TrimSpace(req.ModelAlias)
	}
	if req.TimeoutSec > 0 {
		tm.TimeoutSec = req.TimeoutSec
	} else if tm.TimeoutSec <= 0 {
		tm.TimeoutSec = 1800
	}
	if req.MaxTurns > 0 {
		tm.MaxTurns = req.MaxTurns
	}
	if req.MaxTokens > 0 {
		tm.MaxTokens = req.MaxTokens
	}

	name := strings.TrimSpace(req.Name)
	if name == "" && hasSub {
		name = strings.TrimSpace(existingSub.Name)
	}
	if name == "" {
		name = targetKey
	}
	roleName := strings.TrimSpace(req.Role)
	if roleName == "" && hasSub && strings.TrimSpace(existingSub.Role) != "" && existingSub.Role != "webapp 会话" {
		roleName = strings.TrimSpace(existingSub.Role)
	}
	if roleName == "" {
		roleName = name
	}

	// 2. 收集被合并主体的历史会话与 key，挂到主角色 legacy 列表以便追溯。
	for _, mk := range mergeKeys {
		sm, _ := r.loadRoleMeta(ctx, uid, mk)
		sub, ok, _ := r.findSubject(ctx, uid, mk)
		srcSid := ""
		if sm != nil {
			srcSid = strings.TrimSpace(sm.SessionID)
		}
		if srcSid == "" && ok {
			srcSid = strings.TrimSpace(sub.SessionID)
		}
		if srcSid != "" && srcSid != sessionID && !isLegacyBotSessionID(srcSid) {
			tm.LegacySessionIDs = appendUniqueStr(tm.LegacySessionIDs, srcSid)
		}
		tm.LegacySubjectKeys = appendUniqueStr(tm.LegacySubjectKeys, mk)
	}
	tm.LegacySessionIDs = appendUniqueStr(tm.LegacySessionIDs)
	tm.LegacySubjectKeys = appendUniqueStr(tm.LegacySubjectKeys)
	tm.UpdatedAt = nowStr()

	// 3. 写目标主体投影（UpsertSubjectSpec 保留既有 State/Bubble/Progress，绝不重置运行状态）。
	host := ""
	if hasSub {
		host = strings.TrimSpace(existingSub.Host)
	}
	if host == "" || host == "webapp" {
		host = "local"
	}
	targetSub := botcontract.Subject{
		Key:       targetKey,
		Kind:      botcontract.KindBot,
		Name:      name,
		Role:      roleName,
		Host:      host,
		SessionID: sessionID,
	}
	if err := r.st.UpsertSubjectSpec(ctx, uid, targetSub); err != nil {
		return nil, err
	}
	if err := r.upsertRoleMeta(ctx, tm); err != nil {
		return nil, err
	}

	// 4. 写源角色 meta：merged_into + archived，保留原 SessionID 与历史 runs（不删 subjects/runs 行）。
	for _, mk := range mergeKeys {
		sm := roleMetaRow{UserID: uid, SubjectKey: mk, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
		if cur, merr := r.loadRoleMeta(ctx, uid, mk); merr == nil && cur != nil {
			sm = *cur
		}
		sm.UserID = uid
		sm.SubjectKey = mk
		if sm.SessionID == "" {
			if srcSub, ok, _ := r.findSubject(ctx, uid, mk); ok {
				sm.SessionID = strings.TrimSpace(srcSub.SessionID)
			}
		}
		sm.MergedInto = targetKey
		sm.Archived = true
		sm.UpdatedAt = nowStr()
		if err := r.upsertRoleMeta(ctx, sm); err != nil {
			return nil, err
		}
	}

	subAfter, ok, _ := r.findSubject(ctx, uid, targetKey)
	if !ok {
		subAfter = targetSub
	}
	dto := roleDTOFrom(subAfter, &tm)
	return &botcontract.RoleBindNativeResponse{
		OK:         true,
		Target:     dto,
		MergedKeys: mergeKeys,
		BackupPath: backupPath,
	}, nil
}

func roleDTOFrom(sub botcontract.Subject, m *roleMetaRow) botcontract.RoleDTO {
	execType := normalizeExecutorTypeForRole(m)
	timeoutSec := 1800
	sessionPolicy := "reuse_role_session"
	agentName, modelAlias, permMode, sessionID := "", "", "", sub.SessionID
	cwd, mergedInto := "", ""
	maxTurns, maxTokens := 0, 0
	maxTurnsUnlimited := false
	var budgetC *budget.Contract
	legacySess := []string{}
	legacySubj := []string{}
	isSched := isScheduleDerivedKey(sub.Key)
	archived := false
	if m != nil {
		agentName = m.AgentName
		modelAlias = m.ModelAlias
		permMode = m.PermMode
		cwd = m.Cwd
		mergedInto = strings.TrimSpace(m.MergedInto)
		maxTurns = m.MaxTurns
		maxTokens = m.MaxTokens
		budgetC = cloneBudgetContract(m.Budget)
		maxTurnsUnlimited = m.MaxTurnsUnlimited || budgetMaxTurnsUnlimited(m.Budget)
		if m.TimeoutSec > 0 {
			timeoutSec = m.TimeoutSec
		}
		if strings.TrimSpace(m.SessionPolicy) != "" {
			sessionPolicy = strings.TrimSpace(m.SessionPolicy)
		}
		if strings.TrimSpace(m.SessionID) != "" {
			sessionID = m.SessionID
		}
		legacySess = append(legacySess, m.LegacySessionIDs...)
		legacySubj = append(legacySubj, m.LegacySubjectKeys...)
		isSched = isSched || m.IsScheduleDerived
		archived = m.Archived || strings.TrimSpace(m.MergedInto) != ""
	}
	return botcontract.RoleDTO{
		SubjectKey:        sub.Key,
		Name:              sub.Name,
		ExecutorType:      execType,
		AgentName:         agentName,
		ModelAlias:        modelAlias,
		MaxTurns:          maxTurns,
		MaxTokens:         maxTokens,
		Budget:            budgetC,
		MaxTurnsUnlimited: maxTurnsUnlimited,
		TimeoutSec:        timeoutSec,
		SessionPolicy:     sessionPolicy,
		PermMode:          permMode,
		SessionID:         sessionID,
		Cwd:               cwd,
		LegacySessionIDs:  appendUniqueStr(legacySess),
		LegacySubjectKeys: appendUniqueStr(legacySubj),
		MergedInto:        mergedInto,
		IsScheduleDerived: isSched,
		Archived:          archived,
	}
}

var scheduleSuffixes = []string{"定时任务", "定时", "日报", "周报", "月报", "季报", "年报", "报告", "汇总", "同步", "调度", "任务"}

// normalizeRoleCore 归一化角色名用于派生定时主体 -> 主角色匹配（去日报/定时等后缀、空白与标点、转小写）。
func normalizeRoleCore(name string) string {
	s := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	for _, r := range s {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	s = b.String()
	changed := true
	for changed && len([]rune(s)) > 2 {
		changed = false
		for _, suf := range scheduleSuffixes {
			if strings.HasSuffix(s, suf) && len([]rune(strings.TrimSuffix(s, suf))) >= 2 {
				s = strings.TrimSuffix(s, suf)
				changed = true
			}
		}
	}
	return s
}

func longestCommonPrefixRunes(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	n := len(ra)
	if len(rb) < n {
		n = len(rb)
	}
	i := 0
	for i < n && ra[i] == rb[i] {
		i++
	}
	return i
}

// matchMainRole 为派生主体找唯一明确的主角色；识别不出或分数接近多个候选时返回 false（不强行合并）。
func matchMainRole(sub botcontract.Subject, mains []botcontract.Subject) (botcontract.Subject, bool) {
	cands := []string{sub.Name, sub.Role}
	bestIdx, bestScore, secondScore := -1, 0, 0
	for _, cand := range cands {
		core := normalizeRoleCore(cand)
		if core == "" {
			continue
		}
		for i, m := range mains {
			mCands := []string{m.Name, m.Role}
			score := 0
			for _, mc := range mCands {
				mcore := normalizeRoleCore(mc)
				if mcore == "" {
					continue
				}
				switch {
				case core == mcore:
					if 100 > score {
						score = 100
					}
				case strings.Contains(core, mcore) || strings.Contains(mcore, core):
					s := 80 + minInt(len([]rune(core)), len([]rune(mcore)))
					if s > score {
						score = s
					}
				default:
					lcp := longestCommonPrefixRunes(core, mcore)
					if lcp >= 4 {
						s := 50 + lcp
						if s > score {
							score = s
						}
					}
				}
			}
			if score > bestScore {
				secondScore = bestScore
				bestScore = score
				bestIdx = i
			} else if score > secondScore {
				secondScore = score
			}
		}
	}
	if bestIdx < 0 || bestScore < 54 {
		return botcontract.Subject{}, false
	}
	// 要求明确最优：完全相等或包含匹配可直接胜出，模糊前缀匹配要求与次优拉开差距。
	if bestScore < 80 && secondScore >= bestScore-2 {
		return botcontract.Subject{}, false
	}
	return mains[bestIdx], true
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}

func slugAgentName(sub botcontract.Subject) string {
	base := firstNonEmptyStr(sub.Role, sub.Name)
	if base == "" {
		return ""
	}
	// 保留简短可读标识（非 ASCII 名称不强造拼音，直接留空由角色名展示）。
	var b strings.Builder
	for _, r := range strings.ToLower(base) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else if r == ' ' || r == '_' || r == '-' {
			b.WriteByte('_')
		}
	}
	return strings.Trim(b.String(), "_")
}

func migrationWarnings(sub botcontract.Subject, m *roleMetaRow, fromExec string, extra ...string) []string {
	warns := append([]string{}, extra...)
	profile := ""
	allowed := []string{}
	if m != nil {
		profile = m.ToolProfile
		allowed = m.AllowedTools
	}
	hasSearch := profile == "research"
	for _, t := range allowed {
		if t == "WebSearch" || t == "WebFetch" {
			hasSearch = true
		}
	}
	if hasSearch {
		warns = append(warns, "角色配置了 WebSearch/WebFetch：native runner 是否具备联网检索工具取决于本地部署的内置工具/MCP 配置，未挂载时模型会如实说明而非静默完成")
	}
	if fromExec != "native" {
		warns = append(warns, "native 会话不依赖 bot_report_result/bot_request_decision 桥接 MCP：结果卡由 ParseReportMarkdown 确定性兜底生成，需拍板时在最终报告中写明问题")
	}
	return warns
}

// PreviewRoleMigration 计算只读迁移预览（绝不创建会话或写库）。
func (r *Runtime) PreviewRoleMigration(ctx context.Context, userID string) (*botcontract.RoleMigrationPreview, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userID 不能为空", botcontract.ErrInvalidInput)
	}
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return nil, err
	}
	metaMap, _ := r.listRoleMeta(ctx, userID)

	// 主角色候选：非派生、未归档、非 Super Bot 的可管理固定角色。
	var mains []botcontract.Subject
	for _, sub := range subs {
		m := metaForSubject(metaMap, sub.Key)
		if !isRoleManageableSubject(sub, m) || m != nil && (m.Archived || m.MergedInto != "") {
			continue
		}
		isSched := isScheduleDerivedKey(sub.Key) || m != nil && m.IsScheduleDerived
		if !isSched {
			mains = append(mains, sub)
		}
	}

	preview := &botcontract.RoleMigrationPreview{
		OK:        true,
		Items:     make([]botcontract.RoleMigrationItem, 0, len(subs)),
		MergePlan: []botcontract.RoleMergePlanItem{},
	}
	for _, sub := range subs {
		m := metaForSubject(metaMap, sub.Key)
		if !isRoleManageableSubject(sub, m) {
			continue
		}
		if m != nil && (m.Archived || strings.TrimSpace(m.MergedInto) != "") {
			// 已合并归档的主体不再重复出现在待迁移列表中。
			continue
		}
		fromExec := roleFromExecutor(sub, m)
		toAgent := ""
		if m != nil {
			toAgent = m.AgentName
		}
		if toAgent == "" {
			toAgent = slugAgentName(sub)
		}
		isSched := isScheduleDerivedKey(sub.Key) || m != nil && m.IsScheduleDerived
		metaSessID := ""
		if m != nil {
			metaSessID = m.SessionID
		}
		item := botcontract.RoleMigrationItem{
			SubjectKey:       sub.Key,
			Name:             sub.Name,
			FromExecutor:     fromExec,
			FromSessionID:    firstNonEmptyStr(metaSessID, sub.SessionID),
			ToExecutor:       "claude_native",
			ToAgentName:      toAgent,
			TargetSubjectKey: sub.Key,
			Warnings:         []string{},
		}
		switch {
		case isMigratedNativeRole(m) && !isSched:
			item.Action = "keep"
			item.Warnings = []string{}
		case isSched:
			// 已迁移为 native 但仍是派生孤儿：若识别到主角色建议 merge，否则 keep 独立保留。
			if main, ok := matchMainRole(sub, mains); ok {
				item.Action = "merge"
				item.TargetSubjectKey = main.Key
				item.Warnings = migrationWarnings(sub, m, fromExec, "定时派生主体将合并到主角色 "+main.Name+"，后续派发往主角色固定 subjectKey 归集")
				preview.MergePlan = append(preview.MergePlan, botcontract.RoleMergePlanItem{
					FromSubjectKey: sub.Key,
					IntoSubjectKey: main.Key,
					Name:           sub.Name,
				})
			} else if isMigratedNativeRole(m) {
				item.Action = "keep"
				item.TargetSubjectKey = sub.Key
				item.Warnings = []string{"未识别到对应主角色，保留为独立角色（不强行合并）"}
			} else {
				item.Action = "convert"
				item.TargetSubjectKey = sub.Key
				item.Warnings = migrationWarnings(sub, m, fromExec, "未识别到对应主角色，保留为独立角色（不强行合并）")
			}
		default:
			item.Action = "convert"
			item.TargetSubjectKey = sub.Key
			item.Warnings = migrationWarnings(sub, m, fromExec)
			if sub.Kind == botcontract.KindWorkflow {
				item.Warnings = append(item.Warnings, "workflow 主体转为 claude_native 角色后由 native 会话直接执行该任务提示，不再走原 workflow DAG")
			}
		}
		preview.Items = append(preview.Items, item)
	}
	sort.Slice(preview.Items, func(i, j int) bool { return preview.Items[i].SubjectKey < preview.Items[j].SubjectKey })
	sort.Slice(preview.MergePlan, func(i, j int) bool { return preview.MergePlan[i].FromSubjectKey < preview.MergePlan[j].FromSubjectKey })
	return preview, nil
}

// roleBackupExec 供测试注入备份失败钩子（生产默认执行真实 VACUUM INTO）。
var roleBackupExec = func(ctx context.Context, db *sql.DB, targetPath string) error {
	escaped := strings.ReplaceAll(targetPath, "'", "''")
	_, err := db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'")
	return err
}

func resolveRoleBackupDir(override []string) string {
	if len(override) > 0 && strings.TrimSpace(override[0]) != "" {
		return strings.TrimSpace(override[0])
	}
	if d := strings.TrimSpace(os.Getenv("BOT_ROLE_BACKUP_DIR")); d != "" {
		return d
	}
	return defaultRoleBackupDir
}

// backupBeforeRoleMigration 在任何会话创建/写库之前对 bot SQLite 做 VACUUM INTO 备份。
func (r *Runtime) backupBeforeRoleMigration(ctx context.Context, override []string) (string, error) {
	dir := resolveRoleBackupDir(override)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建备份目录失败: %w", err)
	}
	// 若目录不可写或传入的是普通文件路径，预检能及时暴露。
	probe, err := os.CreateTemp(dir, ".bot-backup-probe-*")
	if err != nil {
		return "", fmt.Errorf("备份目录不可写: %w", err)
	}
	probePath := probe.Name()
	_ = probe.Close()
	_ = os.Remove(probePath)

	db, err := r.sideDBConn(ctx)
	if err != nil {
		return "", fmt.Errorf("打开 bot 数据库失败: %w", err)
	}
	now := time.Now()
	baseName := fmt.Sprintf("bot-pre-migrate-%s.db", now.Format("20060102T150405"))
	target := filepath.Join(dir, baseName)
	for i := 1; ; i++ {
		if _, serr := os.Stat(target); errors.Is(serr, os.ErrNotExist) {
			break
		}
		target = filepath.Join(dir, fmt.Sprintf("bot-pre-migrate-%s-%d-%d.db", now.Format("20060102T150405"), i, now.Nanosecond()%1000000))
	}

	bctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := roleBackupExec(bctx, db, target); err != nil {
		_ = os.Remove(target)
		return "", fmt.Errorf("VACUUM INTO 备份失败: %w", err)
	}
	if st, serr := os.Stat(target); serr != nil || st.Size() == 0 {
		return "", fmt.Errorf("备份文件校验失败: %v", serr)
	}
	return target, nil
}

type roleMergeSourceInfo struct {
	FromKey   string
	Name      string
	SessionID string
}

func (r *Runtime) roleMigrationSessionExecutor() sessionapi.SessionExecutor {
	if r.botWorkerExec != nil {
		return r.botWorkerExec
	}
	return sessionapi.NewWebappExecutor()
}

// MigrateRoles 执行角色迁移（先 VACUUM INTO 备份，备份失败整体中止且零修改；重复迁移复用 native session 幂等）。
func (r *Runtime) MigrateRoles(ctx context.Context, userID string, req botcontract.RoleMigrateRequest) (*botcontract.RoleMigrateResponse, error) {
	return r.migrateRoles(ctx, userID, req, nil)
}

// MigrateRolesWithBackupDir 同 MigrateRoles，但允许调用方指定备份目录（测试注入 t.TempDir() 用，生产勿用）。
func (r *Runtime) MigrateRolesWithBackupDir(ctx context.Context, userID string, req botcontract.RoleMigrateRequest, backupDir string) (*botcontract.RoleMigrateResponse, error) {
	return r.migrateRoles(ctx, userID, req, []string{backupDir})
}

func (r *Runtime) migrateRoles(ctx context.Context, userID string, req botcontract.RoleMigrateRequest, backupDirOverride []string) (*botcontract.RoleMigrateResponse, error) {
	userID = strings.TrimSpace(userID)
	if userID == "" {
		return nil, fmt.Errorf("%w: userID 不能为空", botcontract.ErrInvalidInput)
	}
	preview, err := r.PreviewRoleMigration(ctx, userID)
	if err != nil {
		return nil, err
	}
	byKey := make(map[string]botcontract.RoleMigrationItem, len(preview.Items))
	for _, it := range preview.Items {
		byKey[it.SubjectKey] = it
	}

	applyMerge := req.ShouldApplyMerge()
	mode := strings.TrimSpace(req.Mode)
	selectedMode := mode == "selected"
	targets := map[string]bool{}
	if selectedMode && len(req.SubjectKeys) > 0 {
		for _, k := range req.SubjectKeys {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			k = r.resolveRoleSubjectKey(ctx, userID, k)
			if _, ok := byKey[k]; ok {
				targets[k] = true
			}
		}
	} else {
		// recommended（或未指定/selected 但 subjectKeys 为空时回退 recommended）
		selectedMode = false
		for k, it := range byKey {
			if it.Action != "keep" {
				targets[k] = true
			}
		}
	}

	// 计算本次要执行的 merge（selected 模式下仅当源或目标被选中时执行；执行 merge 时确保主角色进入处理集合）。
	mergesToApply := make([]botcontract.RoleMergePlanItem, 0)
	if applyMerge {
		for _, mp := range preview.MergePlan {
			if _, ok := byKey[mp.FromSubjectKey]; !ok {
				continue
			}
			include := !selectedMode || targets[mp.FromSubjectKey] || targets[mp.IntoSubjectKey]
			if !include {
				continue
			}
			mergesToApply = append(mergesToApply, mp)
			targets[mp.IntoSubjectKey] = true
			delete(targets, mp.FromSubjectKey)
		}
	}

	res := &botcontract.RoleMigrateResponse{
		OK:         true,
		Migrated:   []botcontract.RoleMigratedItem{},
		Errors:     []botcontract.RoleMigrateError{},
		BackupPath: "",
	}
	if len(targets) == 0 && len(mergesToApply) == 0 {
		return res, nil
	}

	// 1. 先备份；备份失败立即整体中止，绝不创建任何会话、写任何 meta/subject。
	backupPath, berr := r.backupBeforeRoleMigration(ctx, backupDirOverride)
	if berr != nil {
		res.OK = false
		return res, fmt.Errorf("角色迁移前备份失败，已中止（未做任何修改）: %w", berr)
	}
	res.BackupPath = backupPath

	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return nil, err
	}
	subMap := make(map[string]botcontract.Subject, len(subs))
	for _, s := range subs {
		subMap[s.Key] = s
	}
	metaMap, _ := r.listRoleMeta(ctx, userID)

	// 2. 合并关系落 meta（只写 bot_role_meta 归档/merged_into，不物理删除或改动源 subject/run/chat）。
	mergedByTarget := map[string][]roleMergeSourceInfo{}
	for _, mp := range mergesToApply {
		m := roleMetaRow{UserID: userID, SubjectKey: mp.FromSubjectKey, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
		if cur, ok := metaMap[mp.FromSubjectKey]; ok {
			m = cur
		}
		sub, hasSub := subMap[mp.FromSubjectKey]
		m.UserID = userID
		m.SubjectKey = mp.FromSubjectKey
		m.MergedInto = mp.IntoSubjectKey
		m.Archived = true
		m.IsScheduleDerived = true
		if hasSub && sub.SessionID != "" {
			m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs, sub.SessionID)
		}
		m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs)
		m.LegacySubjectKeys = appendUniqueStr(m.LegacySubjectKeys)
		m.UpdatedAt = nowStr()
		if err := r.upsertRoleMeta(ctx, m); err != nil {
			res.Errors = append(res.Errors, botcontract.RoleMigrateError{SubjectKey: mp.FromSubjectKey, Error: "合并标记写入失败: " + err.Error()})
			continue
		}
		sid := ""
		if hasSub {
			sid = sub.SessionID
		}
		mergedByTarget[mp.IntoSubjectKey] = append(mergedByTarget[mp.IntoSubjectKey], roleMergeSourceInfo{
			FromKey:   mp.FromSubjectKey,
			Name:      firstNonEmptyStr(mp.Name, sub.Name),
			SessionID: sid,
		})
	}

	// 3. 逐个目标角色创建/复用 native webapp 会话并更新 meta 与 subjects.session_id。
	procKeys := make([]string, 0, len(targets))
	for k := range targets {
		procKeys = append(procKeys, k)
	}
	sort.Strings(procKeys)

	exec := r.roleMigrationSessionExecutor()
	we, _ := exec.(*sessionapi.WebappExecutor)

	for _, k := range procKeys {
		sub, hasSub := subMap[k]
		if !hasSub {
			sub = botcontract.Subject{Key: k, Kind: botcontract.KindBot, Name: k}
			if m, ok := metaMap[k]; ok {
				sub.SessionID = m.SessionID
			} else {
				res.Errors = append(res.Errors, botcontract.RoleMigrateError{SubjectKey: k, Error: "角色不存在"})
				continue
			}
		}
		m := roleMetaRow{UserID: userID, SubjectKey: k, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
		if cur, ok := metaMap[k]; ok {
			m = cur
		}
		prevSessionID := sub.SessionID
		if prevSessionID == "" {
			prevSessionID = m.SessionID
		}
		alreadyNative := m.ExecutorType == "claude_native" && strings.TrimSpace(m.SessionID) != ""
		sessID := strings.TrimSpace(m.SessionID)
		if !alreadyNative || sessID == "" {
			sessID = deterministicRcSessionID(userID, "native:"+k)
			spec := buildNativeMigrationSpec(sessID, sub, m, r.cfg.Cwd, r.resolveRolePermModeForMeta(m))
			if err := ensureSessionSpecWith(ctx, exec, spec); err != nil {
				res.Errors = append(res.Errors, botcontract.RoleMigrateError{SubjectKey: k, Error: "创建 native 会话失败: " + err.Error()})
				continue
			}
			if we != nil {
				we.BindRoleSession(k, we.SessionIDFor(sessID))
			}
		} else {
			// 已是 native：保持原会话幂等复用（如 webapp 映射已知，重新绑定缓存即可）。
			if we != nil {
				we.BindRoleSession(k, we.SessionIDFor(sessID))
			}
		}

		webSessID := r.webappSessionIDFor(sessID)
		r.markNativeSession(sessID)
		r.markNativeSession(webSessID)
		r.markRCSession(sessID)
		r.markRCSession(webSessID)
		r.markNonBunnySession(sessID)
		r.markNonBunnySession(webSessID)

		// 更新 meta 的 legacy 与迁移后 session_id。
		if prevSessionID != "" && prevSessionID != sessID && prevSessionID != webSessID {
			m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs, prevSessionID)
		}
		// 移除误把当前 native session 放进 legacy 的情况
		m.LegacySessionIDs = filterOutStr(m.LegacySessionIDs, sessID, webSessID)
		m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs)
		m.LegacySubjectKeys = appendUniqueStr(m.LegacySubjectKeys)
		mergedKeys := make([]string, 0)
		for _, ms := range mergedByTarget[k] {
			mergedKeys = append(mergedKeys, ms.FromKey)
			m.LegacySubjectKeys = appendUniqueStr(m.LegacySubjectKeys, ms.FromKey)
			if ms.SessionID != "" && ms.SessionID != sessID && ms.SessionID != webSessID {
				m.LegacySessionIDs = appendUniqueStr(m.LegacySessionIDs, ms.SessionID)
			}
		}
		sort.Strings(mergedKeys)
		m.ExecutorType = "claude_native"
		m.SessionID = sessID
		if m.TimeoutSec <= 0 {
			m.TimeoutSec = 1800
		}
		if m.SessionPolicy == "" || m.SessionPolicy == "fresh_session" {
			m.SessionPolicy = "reuse_role_session"
		}
		if m.UserID == "" {
			m.UserID = userID
		}
		if m.SubjectKey == "" {
			m.SubjectKey = k
		}
		m.UpdatedAt = nowStr()
		if err := r.upsertRoleMeta(ctx, m); err != nil {
			res.Errors = append(res.Errors, botcontract.RoleMigrateError{SubjectKey: k, Error: "写入角色配置失败: " + err.Error()})
			continue
		}

		updSub := sub
		updSub.SessionID = webSessID
		if err := r.st.UpsertSubjectSpec(ctx, userID, updSub); err != nil {
			res.Errors = append(res.Errors, botcontract.RoleMigrateError{SubjectKey: k, Error: "更新角色 session 绑定失败: " + err.Error()})
			continue
		}

		res.Migrated = append(res.Migrated, botcontract.RoleMigratedItem{
			SubjectKey:        k,
			SessionID:         webSessID,
			PreviousSessionID: prevSessionID,
			ExecutorType:      "claude_native",
			MergedSubjects:    mergedKeys,
		})
	}
	return res, nil
}

func filterOutStr(list []string, vals ...string) []string {
	drop := make(map[string]bool, len(vals))
	for _, v := range vals {
		if v != "" {
			drop[v] = true
		}
	}
	out := make([]string, 0, len(list))
	for _, v := range list {
		if !drop[v] {
			out = append(out, v)
		}
	}
	return out
}

func (r *Runtime) resolveRolePermModeForMeta(m roleMetaRow) string {
	return resolveRolePermMode(m.PermMode, false, r.cfg.PermissionMode)
}

func buildNativeMigrationSpec(sessID string, sub botcontract.Subject, m roleMetaRow, cwd, permMode string) sessionapi.Spec {
	req := botcontract.DispatchRequest{
		Name:          sub.Name,
		Role:          sub.Role,
		Species:       sub.Species,
		AgentName:     m.AgentName,
		MaxTurns:      m.MaxTurns,
		MaxTokens:     m.MaxTokens,
		SessionPolicy: "reuse_role_session",
		ToolProfile:   m.ToolProfile,
		AllowedTools:  append([]string(nil), m.AllowedTools...),
	}
	req.ToolProfile = resolveEffectiveRoleToolProfile("", nil, req.AgentName, req.ToolProfile, req.AllowedTools)
	base := buildRoleWorkerSpec(sessID, req, sub.Key, m.ModelAlias, cwd, false, false)
	base.PermissionMode = permMode
	base.RoleKey = sub.Key
	base.SessionPolicy = "reuse_role_session"
	base.Executor = "native"
	base.ExecutionTrack = "rc"
	base.Backend = "webapp-claude-go-rc"
	return base
}
