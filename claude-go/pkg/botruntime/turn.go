package botruntime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/admission"
	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/botstore"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/sessionapi"
	"github.com/anthropic/claude-go/pkg/termreason"
	"github.com/anthropic/claude-go/pkg/types"
)

type collectorCtxKey struct{}

type workerTurnParams struct {
	userID           string
	runID            string
	sessionID        string
	subjectKey       string
	prompt           string
	expectedInputID  string           // 非空时：若该 queued run_input 已被前序轮次消费，则不再重复跑一轮
	timeoutSec       int              // >0 时覆盖单轮 turn 超时（秒）
	budgetSource     string           // 预算来源（用于 TimeoutCause.Source 标识预算层）
	timeoutUnlimited bool             // 显式 wallTimeoutSec=unlimited，不做本地墙钟截断
	turnBudget       *budget.Contract // 仅本回合生效的预算（随 /turns 下发，不写入会话默认预算）
	turnSource       string           // 回合来源（"schedule" 时额外落一条过程摘要回执）
}

// Dispatch 同步创建会话、subject 身份与 queued run 行，然后异步起 worker turn。
func (r *Runtime) Dispatch(ctx context.Context, userID string, req botcontract.DispatchRequest) (*botcontract.Run, botcontract.Subject, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, botcontract.Subject{}, fmt.Errorf("%w: userID 不能为空", botcontract.ErrInvalidInput)
	}
	promptText := strings.TrimSpace(req.Prompt)
	if promptText == "" {
		promptText = strings.TrimSpace(req.Title)
	}
	if promptText == "" {
		return nil, botcontract.Subject{}, fmt.Errorf("%w: prompt 不能为空", botcontract.ErrInvalidInput)
	}
	// 平铺预算字段：负数非法（0 表示继承，绝不把负数当默认或无限）；显式 Budget 契约走严格校验。
	origMaxTurns, origMaxTokens, origTimeoutSec := req.MaxTurns, req.MaxTokens, req.TimeoutSec
	if req.MaxTurns < 0 {
		return nil, botcontract.Subject{}, fmt.Errorf("%w: maxTurns 必须 >= 0（got %d，0 表示继承，负数非法）", botcontract.ErrInvalidInput, req.MaxTurns)
	}
	if req.MaxTokens < 0 {
		return nil, botcontract.Subject{}, fmt.Errorf("%w: maxTokens 必须 >= 0（got %d，0 表示继承，负数非法）", botcontract.ErrInvalidInput, req.MaxTokens)
	}
	if req.TimeoutSec < 0 {
		return nil, botcontract.Subject{}, fmt.Errorf("%w: timeoutSec 必须 >= 0（got %d，0 表示继承，负数非法）", botcontract.ErrInvalidInput, req.TimeoutSec)
	}
	var reqBudgetInput *budget.Contract
	if req.Budget != nil {
		nb, err := validateExplicitBudgetInput(req.Budget, budget.SourceAPIRequest)
		if err != nil {
			return nil, botcontract.Subject{}, fmt.Errorf("%w: invalid budget: %v", botcontract.ErrInvalidInput, err)
		}
		reqBudgetInput = nb
	}
	r.noteUser(userID)

	species := defaultSpecies(req.Species)
	subjectKind := strings.TrimSpace(req.SubjectKind)
	if subjectKind == "" {
		subjectKind = botcontract.KindBot
	}
	role := strings.TrimSpace(req.Role)
	if role == "" {
		role = "专家同事"
	}
	title := strings.TrimSpace(req.Title)
	if title == "" {
		title = truncateRunes(promptText, 20)
	}

	existingSubs, _ := r.st.ListSubjects(ctx, userID)
	var existingSub *botcontract.Subject
	for i := range existingSubs {
		if existingSubs[i].Key != "" && existingSubs[i].Key == req.SubjectKey {
			existingSub = &existingSubs[i]
			break
		}
	}

	subjectKey := strings.TrimSpace(req.SubjectKey)
	// 未显式给 Name/Role 的复用派发（如 bot_ask_colleague 只传 subjectKey）：沿用已有角色名，
	// 绝不用 buildRoleWorkerSpec 的 species-后缀默认名覆盖卡片昵称和会话 title。
	if strings.TrimSpace(req.Name) == "" && existingSub != nil && strings.TrimSpace(existingSub.Name) != "" {
		req.Name = strings.TrimSpace(existingSub.Name)
	}
	if strings.TrimSpace(req.Role) == "" && existingSub != nil {
		if r0 := strings.TrimSpace(existingSub.Role); r0 != "" && r0 != "webapp 会话" {
			role = r0
		}
	}
	req.Role = role
	if subjectKey == "" && existingSub != nil {
		subjectKey = existingSub.Key
	}
	if subjectKey == "" {
		if req.SessionID != "" {
			subjectKey = "subj_" + sanitizeIDPart(req.SessionID)
		} else {
			subjectKey = newID("subj")
		}
	}

	modelAlias := strings.TrimSpace(req.ModelAlias)
	if modelAlias == "" {
		modelAlias = r.cfg.ModelAlias
	}
	cwd := strings.TrimSpace(req.Cwd)
	if cwd == "" {
		cwd = r.cfg.Cwd
	}

	// 若派生定时主体已合并进主角色，后续派发直接绑定到固定主角色 subjectKey，
	// 且卡片身份/会话绑定一律以主角色为准（调用方常先用旧 key 查出源卡片 Name/Role 再传入，绝不能带过去污染主角色）。
	if subjectKey != "" {
		for hop := 0; hop < 8; hop++ {
			preMeta, merr := r.loadRoleMeta(ctx, userID, subjectKey)
			if merr != nil || preMeta == nil || strings.TrimSpace(preMeta.MergedInto) == "" {
				break
			}
			nextKey := strings.TrimSpace(preMeta.MergedInto)
			subjectKey = nextKey
			req.SubjectKey = subjectKey

			req.Name = ""
			req.Role = ""
			req.SessionID = ""
			req.SubjectKind = ""
			req.Species = ""
			role = ""
			subjectKind = botcontract.KindBot
			species = defaultSpecies("")

			existingSub = nil
			for i := range existingSubs {
				if existingSubs[i].Key == subjectKey {
					existingSub = &existingSubs[i]
					break
				}
			}
			if existingSub != nil {
				if strings.TrimSpace(existingSub.Species) != "" {
					species = defaultSpecies(existingSub.Species)
					req.Species = species
				}
				if strings.TrimSpace(existingSub.Name) != "" {
					req.Name = strings.TrimSpace(existingSub.Name)
				}
				if r0 := strings.TrimSpace(existingSub.Role); r0 != "" && r0 != "webapp 会话" {
					role = r0
				}
				if strings.TrimSpace(existingSub.Kind) != "" {
					subjectKind = existingSub.Kind
					req.SubjectKind = subjectKind
				}
			}
			if role == "" {
				role = "专家同事"
			}
			req.Role = role
		}
	}

	// 合并角色固定执行配置（bot_role_meta）：req 显式给出的字段优先，未给出的取角色持久配置。
	// 先快照本次请求显式声明的工具档位/白名单，合并后再做最终解析，避免角色历史默认 coding
	// 盖住 agent 资产（如 research-scout → research）或本次显式 research 声明。
	requestedToolProfile := normalizeValidRoleToolProfile(req.ToolProfile)
	requestedAllowedTools := append([]string(nil), req.AllowedTools...)
	roleMeta, _ := r.loadRoleMeta(ctx, userID, subjectKey)
	if roleMeta != nil {
		if strings.TrimSpace(req.ExecutorType) == "" {
			req.ExecutorType = roleMeta.ExecutorType
		}
		if strings.TrimSpace(req.AgentName) == "" {
			req.AgentName = roleMeta.AgentName
		}
		if req.MaxTurns <= 0 {
			req.MaxTurns = roleMeta.MaxTurns
		}
		if req.MaxTokens <= 0 {
			req.MaxTokens = roleMeta.MaxTokens
		}
		if req.TimeoutSec <= 0 {
			req.TimeoutSec = roleMeta.TimeoutSec
		}
		if strings.TrimSpace(req.SessionPolicy) == "" {
			req.SessionPolicy = roleMeta.SessionPolicy
		}
		if strings.TrimSpace(req.PermMode) == "" {
			req.PermMode = roleMeta.PermMode
		}
		if strings.TrimSpace(req.ToolProfile) == "" {
			req.ToolProfile = roleMeta.ToolProfile
		}
		if len(req.AllowedTools) == 0 {
			req.AllowedTools = append([]string(nil), roleMeta.AllowedTools...)
		}
		if r.explicitDispatchModel(req) == "" && roleMeta.ModelAlias != "" {
			req.ModelAlias = roleMeta.ModelAlias
			req.ModelExplicit = true
		}
		// 角色持久 cwd：未显式传 Cwd 时优先沿用 bot_role_meta.cwd，避免每次定时跑回落默认 /workspace 覆盖会话目录。
		if strings.TrimSpace(req.Cwd) == "" && strings.TrimSpace(roleMeta.Cwd) != "" {
			cwd = strings.TrimSpace(roleMeta.Cwd)
			req.Cwd = cwd
		}
	}

	req.ToolProfile = resolveEffectiveRoleToolProfile(requestedToolProfile, requestedAllowedTools, req.AgentName, req.ToolProfile, req.AllowedTools)

	execType := strings.ToLower(strings.TrimSpace(req.ExecutorType))
	isOneShot := req.IsOneShot() || execType == "oneshot_agent"
	isNativeRole := execType == "claude_native" || execType == "native" || isOneShot
	isWebappClaudeRole := execType == "webapp_claude"

	// 合并角色预算层（roleMeta.Budget / 角色平铺预算）与当次请求预算层（req.Budget / 请求平铺字段）：
	// 请求层优先级高于角色层，逐字段 MergePriority。Budget 为 nil 的旧平铺调用仍保持原有提示词与行为。
	var roleLayer *budget.Contract
	if roleMeta != nil {
		if roleMeta.Budget != nil {
			roleLayer = cloneBudgetContract(roleMeta.Budget)
			if roleMeta.MaxTurnsUnlimited {
				roleLayer.MaxTurns = budget.Unlimited()
			}
		} else if roleMeta.MaxTurns != 0 || roleMeta.TimeoutSec != 0 || roleMeta.MaxTokens != 0 || roleMeta.MaxTurnsUnlimited {
			if rb, err := looseFlatBudget(roleMeta.MaxTurns, roleMeta.TimeoutSec, roleMeta.MaxTokens, roleMeta.MaxTurnsUnlimited, budget.SourceRoleMeta); err == nil {
				roleLayer = rb
			}
		}
	}
	var reqLayer *budget.Contract
	if reqBudgetInput != nil {
		reqLayer = cloneBudgetContract(reqBudgetInput)
	} else if origMaxTurns > 0 || origMaxTokens > 0 || origTimeoutSec > 0 || req.MaxTurnsUnlimited {
		if rb, err := looseFlatBudget(origMaxTurns, origTimeoutSec, origMaxTokens, req.MaxTurnsUnlimited, budget.SourceAPIRequest); err == nil {
			reqLayer = rb
		}
	}
	if reqLayer != nil {
		// 显式平铺值覆盖 reqBudget 对应维度（兼容同请求同时带 budget 与显式平铺字段的调用方）。
		if origMaxTurns > 0 {
			reqLayer.MaxTurns = budget.Bounded(origMaxTurns)
		}
		if req.MaxTurnsUnlimited && origMaxTurns == 0 {
			reqLayer.MaxTurns = budget.Unlimited()
		}
		if origMaxTokens > 0 {
			reqLayer.MaxTokens = budget.Bounded(origMaxTokens)
		}
		if origTimeoutSec > 0 {
			reqLayer.WallTimeoutSec = budget.Bounded(origTimeoutSec)
		}
	}

	wallUnlimited := false
	budgetSrc := ""
	if reqLayer != nil || roleLayer != nil {
		merged := mergeBudgetPriority(reqLayer, roleLayer)
		if merged != nil {
			switch merged.MaxTurns.Mode {
			case budget.ModeBounded:
				req.MaxTurns = merged.LegacyMaxTurns()
				req.MaxTurnsUnlimited = false
			case budget.ModeUnlimited:
				req.MaxTurns = 0
				req.MaxTurnsUnlimited = true
			}
			switch merged.MaxTokens.Mode {
			case budget.ModeBounded:
				req.MaxTokens = merged.LegacyMaxTokens()
			case budget.ModeUnlimited:
				req.MaxTokens = 0
			}
			if merged.WallTimeoutSec.Mode == budget.ModeBounded {
				if ws := merged.LegacyTimeoutSec(); ws > 0 {
					req.TimeoutSec = ws
				}
			} else if merged.WallTimeoutSec.Mode == budget.ModeUnlimited {
				wallUnlimited = true
			}
			req.Budget = merged.FreezeEffective()
			budgetSrc = merged.Source
		}
	}

	turnTimeoutSec := 0
	if wallUnlimited {
		turnTimeoutSec = 0
	} else if req.Budget != nil && req.Budget.WallTimeoutSec.Mode == budget.ModeBounded {
		turnTimeoutSec = req.Budget.LegacyTimeoutSec()
	} else if isNativeRole || isWebappClaudeRole {
		turnTimeoutSec = req.TimeoutSec
		if turnTimeoutSec <= 0 {
			turnTimeoutSec = 1800
		}
	}

	// R1：subjectKind == claude_session 且未给出有效外部 sessionID（或误传 bot_sess_）时，
	// 创建真实 webapp 会话，绝不落入本地 bot_sess_ 工位会话分支。
	if subjectKind == botcontract.KindClaudeSession && (strings.TrimSpace(req.SessionID) == "" || isLegacyBotSessionID(req.SessionID)) {
		out, createdSub, err := r.createWebappSessionCore(ctx, userID, createWebappSessionArgs{
			Title:          firstNonEmptyStr(strings.TrimSpace(req.Name), title),
			Prompt:         promptText,
			Model:          r.explicitDispatchModel(req),
			Cwd:            strings.TrimSpace(req.Cwd),
			RemoteBackend:  "",
			ExecutionTrack: r.colleagueTrack,
		}, subjectKey, species, role)
		if err != nil {
			return nil, botcontract.Subject{}, err
		}
		openURL, _ := out["openUrl"].(string)
		webSID, _ := out["sessionId"].(string)
		now := nowStr()
		runID := newID("run")
		run := &botcontract.Run{
			ID:         runID,
			UserID:     userID,
			SubjectKey: subjectKey,
			SessionID:  webSID,
			State:      botcontract.RunStateCompleted,
			Prompt:     promptText,
			Reply:      "已创建 webapp 会话并提交首条任务指令：" + openURL,
			ModelAlias: firstNonEmptyStr(out["model"].(string), ""),
			CreatedAt:  now,
			UpdatedAt:  now,
			FinishedAt: now,
		}
		_ = r.st.CreateRun(ctx, userID, run)
		if createdSub != nil {
			createdSub.RunID = runID
			_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{*createdSub})
		}
		return r.currentRun(ctx, userID, runID, run), r.latestSubject(ctx, userID, subjectKey, *createdSub), nil
	}
	// R1：已登记在 Host == "webapp" 的会话，复投其 webapp 会话，不走 LocalExecutor。
	if subjectKind == botcontract.KindClaudeSession {
		targetSub := existingSub
		if targetSub == nil && req.SessionID != "" {
			if bySess, ok, _ := r.findSubjectBySession(ctx, userID, req.SessionID); ok {
				targetSub = &bySess
			}
		}
		if targetSub != nil && isWebappHostedSubject(*targetSub) {
			rc, err := r.deliverToWebappSession(ctx, userID, *targetSub, promptText)
			if err != nil {
				return nil, botcontract.Subject{}, err
			}
			subj := r.latestSubject(ctx, userID, targetSub.Key, *targetSub)
			return r.currentRun(ctx, userID, rc.RunID, nil), subj, nil
		}
	}

	// 会话 ID 决策：外部 claude_session 显式复用 req.SessionID，绝不 CreateIfAbsent 覆盖外部会话。
	explicitReqSessionID := strings.TrimSpace(req.SessionID)
	var sessionID string
	spec := sessionapi.Spec{}
	if req.SessionID != "" && subjectKind == botcontract.KindClaudeSession {
		sessionID = req.SessionID
		spec = buildWorkerSpec(sessionID, req, subjectKey, modelAlias, cwd)
		spec.ExplicitSessionID = explicitReqSessionID
	} else if r.botWorkerExec != nil && subjectKind == botcontract.KindBot && (isNativeRole || isWebappClaudeRole) {
		// 固定角色 claude_native / oneshot_agent / webapp_claude：钉死 executionTrack='rc'、remoteBackend='claude-go'，
		// 绝不经 withColleagueTrack 改成 bunny。claude_native/oneshot 用 executor='native'，webapp_claude 用 'claude-cli'。
		// TurnBudgetOnly（如定时任务）：fresh_session 只能由显式 SessionPolicy 决定，task.Once/OneShot 不强制新开 session。
		var freshSession bool
		if req.TurnBudgetOnly {
			freshSession = strings.TrimSpace(req.SessionPolicy) == "fresh_session"
		} else {
			freshSession = isOneShot || strings.TrimSpace(req.SessionPolicy) == "fresh_session" || roleMetaFreshPolicy(roleMeta, isOneShot)
		}
		if freshSession {
			sessionID = newUUIDString()
			r.markRCSession(sessionID)
		} else {
			cand := explicitReqSessionID
			if cand == "" && roleMeta != nil {
				cand = roleMeta.SessionID
			}
			if cand == "" && existingSub != nil {
				cand = existingSub.SessionID
			}
			sessionID = r.resolveRcBotSessionID(userID, subjectKey, cand)
		}
		spec = buildRoleWorkerSpec(sessionID, req, subjectKey, r.explicitDispatchModel(req), cwd, freshSession, isWebappClaudeRole)
		if req.TurnBudgetOnly {
			spec.TurnBudgetOnly = true
			if !freshSession {
				spec.ExplicitSessionID = sessionID
			}
		} else if explicitReqSessionID != "" {
			spec.ExplicitSessionID = explicitReqSessionID
		}
		spec.PermissionMode = resolveRolePermMode(req.PermMode, isWebappClaudeRole, r.cfg.PermissionMode)
		spec.AllowedTools = mergeRoleAllowedTools(req.AllowedTools)
		if spec.Executor == "native" {
			r.markNativeSession(sessionID)
		} else {
			r.markRCSession(sessionID)
			r.markNonBunnySession(sessionID)
		}
		if err := ensureSessionSpecWith(ctx, r.botWorkerExec, spec); err != nil {
			return nil, botcontract.Subject{}, err
		}
		if we, ok := r.botWorkerExec.(*sessionapi.WebappExecutor); ok && spec.RoleKey != "" && !freshSession {
			we.BindRoleSession(spec.RoleKey, we.SessionIDFor(sessionID))
		}
		modelAlias = spec.ModelAlias
		// 持久化角色执行配置（保留迁移产生的 legacy 列表 / archived / 派生标记）。
		if roleMeta != nil {
			metaToSave := *roleMeta
			mergeRoleMetaFromDispatch(&metaToSave, req, spec, sessionID, execType, freshSession)
			_ = r.upsertRoleMeta(ctx, metaToSave)
		} else {
			metaToSave := roleMetaRow{UserID: userID, SubjectKey: subjectKey, LegacySessionIDs: []string{}, LegacySubjectKeys: []string{}}
			mergeRoleMetaFromDispatch(&metaToSave, req, spec, sessionID, execType, freshSession)
			_ = r.upsertRoleMeta(ctx, metaToSave)
		}
	} else if r.botWorkerExec != nil && subjectKind == botcontract.KindBot {
		// 同事 bot 改走 webapp Remote Control 会话（claude-cli，轮数上限按 req.MaxTurns / 默认预算执行）。
		cand := explicitReqSessionID
		if cand == "" && existingSub != nil {
			cand = existingSub.SessionID
		}
		sessionID = r.resolveRcBotSessionID(userID, subjectKey, cand)
		spec = r.withColleagueTrack(buildRcWorkerSpec(sessionID, req, subjectKey, r.explicitDispatchModel(req), cwd))
		if req.TurnBudgetOnly {
			spec.TurnBudgetOnly = true
			spec.ExplicitSessionID = sessionID
		} else if explicitReqSessionID != "" {
			spec.ExplicitSessionID = explicitReqSessionID
		}
		if err := ensureSessionSpecWith(ctx, r.botWorkerExec, spec); err != nil {
			return nil, botcontract.Subject{}, err
		}
		modelAlias = spec.ModelAlias
		if got, gerr := r.botWorkerExec.Get(ctx, sessionID); gerr == nil && strings.TrimSpace(got.ModelAlias) != "" {
			modelAlias = got.ModelAlias
		}
	} else {
		sessionID = strings.TrimSpace(req.SessionID)
		if sessionID == "" && existingSub != nil && existingSub.SessionID != "" {
			sessionID = existingSub.SessionID
		}
		if sessionID == "" {
			sessionID = "bot_sess_" + sanitizeIDPart(subjectKey)
		}
		spec = buildWorkerSpec(sessionID, req, subjectKey, modelAlias, cwd)
		if req.TurnBudgetOnly {
			spec.TurnBudgetOnly = true
		}
		if err := r.ensureSessionSpec(ctx, spec); err != nil {
			return nil, botcontract.Subject{}, err
		}
	}
	if spec.ModelAlias != "" {
		modelAlias = spec.ModelAlias
	}

	runID := newID("run")
	now := nowStr()
	run := &botcontract.Run{
		ID:         runID,
		UserID:     userID,
		SubjectKey: subjectKey,
		SessionID:  sessionID,
		State:      botcontract.RunStateQueued,
		Prompt:     promptText,
		ModelAlias: modelAlias,
		Attempt:    1,
		FenceToken: 1,
		BudgetJSON: budgetJSONString(req.Budget),
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := r.st.CreateRun(ctx, userID, run); err != nil {
		return nil, botcontract.Subject{}, err
	}

	cardSpecies := species
	cardColor := speciesColor(species)
	if strings.TrimSpace(req.Species) == "" && existingSub != nil {
		if es := strings.TrimSpace(existingSub.Species); es != "" {
			cardSpecies = es
		}
		if ec := strings.TrimSpace(existingSub.Color); ec != "" {
			cardColor = ec
		}
	}
	sub := botcontract.Subject{
		Key:          subjectKey,
		Kind:         subjectKind,
		Species:      cardSpecies,
		Name:         spec.Name,
		Role:         role,
		Host:         "local",
		Color:        cardColor,
		State:        botcontract.SubjectQueued,
		Bubble:       title,
		Steer:        true,
		Supplement:   true,
		SessionID:    sessionID,
		RunID:        runID,
		TemplateHash: sessionapi.SpecHash(spec),
	}
	if existingSub != nil {
		sub.Steer = existingSub.Steer
		sub.Supplement = existingSub.Supplement
		// 复用既有角色卡且调用方未显式指定 Name 时，保留原角色名，避免被 species-suffix 默认名覆盖。
		if strings.TrimSpace(req.Name) == "" && strings.TrimSpace(existingSub.Name) != "" {
			sub.Name = existingSub.Name
		}
	}
	if err := r.st.UpsertSubjectSpec(ctx, userID, sub); err != nil {
		_, _ = r.st.UpdateRunState(context.Background(), userID, runID, botcontract.RunStateQueued, botcontract.RunStateFailed, "", "登记 subject 失败: "+err.Error())
		return nil, sub, err
	}
	// 触发一次 subject.updated 事件（projector 后续周期投影会继续精修状态）。
	_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{sub})

	r.rememberSession(sessionID, userID, runID, subjectKey)

	started := r.goTurn(sessionID, func(bgCtx context.Context) {
		p := workerTurnParams{
			userID: userID, runID: runID, sessionID: sessionID,
			subjectKey: subjectKey, prompt: promptText,
			timeoutSec: turnTimeoutSec, budgetSource: budgetSrc, timeoutUnlimited: wallUnlimited,
		}
		if req.TurnBudgetOnly {
			p.turnSource = "schedule"
			p.turnBudget = cloneBudgetContract(req.Budget)
		}
		r.executeWorkerTurn(bgCtx, p)
	})
	if !started {
		_, _ = r.st.UpdateRunState(ctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateCancelled, "", "runtime 已停止")
	}
	return r.currentRun(ctx, userID, runID, run), r.latestSubject(ctx, userID, subjectKey, sub), nil
}

// SteerOrSupplement 催办/插话：mode = steer | supplement | auto（空 = auto）。
func (r *Runtime) SteerOrSupplement(ctx context.Context, userID, subjectKey, text, mode string) (botcontract.ChatReceipt, error) {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(subjectKey) == "" || strings.TrimSpace(text) == "" {
		return botcontract.ChatReceipt{}, fmt.Errorf("%w: userID/subjectKey/text 不能为空", botcontract.ErrInvalidInput)
	}
	r.noteUser(userID)
	mode = strings.TrimSpace(mode)
	if mode == "" {
		mode = "auto"
	}

	sub, found, err := r.findSubject(ctx, userID, subjectKey)
	if err != nil {
		return botcontract.ChatReceipt{}, err
	}
	if !found {
		return botcontract.ChatReceipt{}, fmt.Errorf("%w: subject %q", botcontract.ErrNotFound, subjectKey)
	}
	if isWebappHostedSubject(sub) {
		return r.deliverToWebappSession(ctx, userID, sub, text)
	}
	if r.botWorkerExec != nil && (sub.Kind == "" || sub.Kind == botcontract.KindBot) &&
		sub.Key != botcontract.SuperBotSubjectKey && sub.SessionID != botcontract.SuperBotSessionID {
		newSID := r.resolveRcBotSessionID(userID, sub.Key, sub.SessionID)
		if sub.SessionID != newSID {
			u := sub
			u.SessionID = newSID
			if err := r.st.UpsertSubjectSpec(ctx, userID, u); err != nil {
				return botcontract.ChatReceipt{}, err
			}
			if latest, ok, ferr := r.findSubject(ctx, userID, sub.Key); ferr == nil && ok {
				latest.SessionID = newSID
				u = latest
			}
			_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{u})
			sub = u
		}
	}
	exec := r.execForSession(sub.SessionID)
	sessionID := sub.SessionID
	var activeRunID string
	if active, err := r.st.ActiveRunBySession(ctx, userID, sessionID); err == nil && active != nil {
		activeRunID = active.ID
	}
	if activeRunID == "" {
		activeRunID = sub.RunID
	}

	if mode == "supplement" {
		return r.enqueueSupplementReceipt(ctx, userID, sessionID, subjectKey, activeRunID, text, "已加入补充队列，将在下一轮生效")
	}

	bunnySess := r.isBunnyBotSession(sessionID)
	reservedRunID := ""
	if sessionID != "" {
		reservedRunID = exec.ReservedRunID(sessionID)
	}
	busy := r.isSessionBusy(sessionID) || (!bunnySess && reservedRunID != "")

	if busy {
		// 尝试插话到当前执行轮（仅当确实拿到 ReservedRunID 时）。
		injectTarget := reservedRunID
		if injectTarget == "" && activeRunID != "" {
			if ar, gerr := r.st.GetRun(ctx, userID, activeRunID); gerr == nil && ar != nil {
				injectTarget = ar.HostRunID
			}
		}
		if injectTarget != "" {
			ok, injErr := exec.Inject(ctx, injectTarget, text)
			if ok && injErr == nil {
				// 只写审计事件，不写 queued run_input，避免下一轮重复注入。
				_ = r.st.MutateTx(ctx, userID, func(tx *botstore.Tx) error {
					_, err := tx.Event("run.steered", activeRunID, map[string]any{
						"sessionId": sessionID, "subjectKey": subjectKey, "text": text,
					})
					return err
				})
				return botcontract.ChatReceipt{
					ID:          newID("rc"),
					Action:      "nudge",
					Disposition: botcontract.DispSteered,
					Message:     "已插话到当前执行轮",
					SubjectKey:  subjectKey,
					RunID:       activeRunID,
				}, nil
			}
		}
		if bunnySess {
			// bunny 同事会话：不依赖单 run 占位注入，直接把补充任务投到该会话当前活跃 bunny worker 队列。
			if ok, _ := r.injectBunnyNudge(ctx, exec, sessionID, reservedRunID, activeRunID, text); ok {
				return botcontract.ChatReceipt{
					ID:          newID("rc"),
					Action:      "nudge",
					Disposition: botcontract.DispSteered,
					Message:     "已投递到该同事当前 bunny worker（排队为独立下一轮执行）",
					SubjectKey:  subjectKey,
					RunID:       activeRunID,
				}, nil
			}
		}
		// Inject 失败或当前无占位可注入：诚实入队补充。
		msg := "已加入补充队列，将在下一轮生效"
		if mode == "steer" {
			msg = "插话未送达当前执行轮，已加入补充队列，将在下一轮生效"
		}
		return r.enqueueSupplementReceipt(ctx, userID, sessionID, subjectKey, activeRunID, text, msg)
	}

	// 会话当前空闲且 mode != supplement：在该 subject 既有 sessionID 上起新 turn。
	if sessionID == "" {
		return botcontract.ChatReceipt{}, fmt.Errorf("%w: subject %s 未绑定 session_id", botcontract.ErrInvalidState, subjectKey)
	}
	spec, gerr := exec.Get(ctx, sessionID)
	if r.isRCSession(sessionID) {
		roleMeta, _ := r.loadRoleMeta(ctx, userID, subjectKey)
		fixedRole := (roleMeta != nil && isFixedRoleExecutorType(roleMeta.ExecutorType)) || r.isNativeSession(sessionID)
		if fixedRole {
			// 固定角色（claude_native / oneshot_agent / webapp_claude）绝不落 bunny：
			// 若既有 Spec 缺失或执行轨道被历史批绑定改成 bunny，按 bot_role_meta 重建并钉回 rc。
			if gerr != nil || spec.ID == "" || strings.TrimSpace(spec.ExecutionTrack) != "rc" {
				spec = r.buildFixedRoleSpecFromMeta(sessionID, sub, roleMeta, subjectKey, r.cfg.Cwd)
				spec.ID = sessionID
				if err := ensureSessionSpecWith(ctx, exec, spec); err != nil {
					return botcontract.ChatReceipt{}, err
				}
				r.markRCSession(sessionID)
				r.markNonBunnySession(sessionID)
				if spec.Executor == "native" {
					r.markNativeSession(sessionID)
				}
			}
		} else if gerr != nil || spec.ID == "" || (r.colleagueTrack == "bunny" && spec.ExecutionTrack != "bunny") {
			spec = r.withColleagueTrack(buildRcWorkerSpec(sessionID, botcontract.DispatchRequest{
				Species: sub.Species, Name: sub.Name, Role: sub.Role,
			}, subjectKey, "", r.cfg.Cwd))
			spec.ID = sessionID
			if err := ensureSessionSpecWith(ctx, exec, spec); err != nil {
				return botcontract.ChatReceipt{}, err
			}
		}
	} else if gerr != nil || spec.ID == "" {
		spec = buildWorkerSpec(sessionID, botcontract.DispatchRequest{
			Species: sub.Species, Name: sub.Name, Role: sub.Role,
		}, subjectKey, r.cfg.ModelAlias, r.cfg.Cwd)
		spec.ID = sessionID
		if err := r.ensureSessionSpec(ctx, spec); err != nil {
			return botcontract.ChatReceipt{}, err
		}
	}
	modelAlias := spec.ModelAlias
	if modelAlias == "" && !r.isRCSession(sessionID) {
		modelAlias = r.cfg.ModelAlias
	}

	runID := newID("run")
	now := nowStr()
	run := &botcontract.Run{
		ID:          runID,
		UserID:      userID,
		SubjectKey:  subjectKey,
		SessionID:   sessionID,
		ParentRunID: sub.RunID,
		State:       botcontract.RunStateQueued,
		Prompt:      text,
		ModelAlias:  modelAlias,
		Attempt:     1,
		FenceToken:  1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := r.st.CreateRun(ctx, userID, run); err != nil {
		return botcontract.ChatReceipt{}, err
	}
	updatedSub := sub
	updatedSub.RunID = runID
	updatedSub.State = botcontract.SubjectQueued
	updatedSub.Bubble = truncateRunes(text, 40)
	_ = r.st.UpsertSubjectSpec(ctx, userID, updatedSub)
	_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{updatedSub})

	r.rememberSession(sessionID, userID, runID, subjectKey)
	started := r.goTurn(sessionID, func(bgCtx context.Context) {
		r.executeWorkerTurn(bgCtx, workerTurnParams{
			userID: userID, runID: runID, sessionID: sessionID,
			subjectKey: subjectKey, prompt: text,
		})
	})
	if !started {
		_, _ = r.st.UpdateRunState(ctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateCancelled, "", "runtime 已停止")
		return botcontract.ChatReceipt{}, fmt.Errorf("botruntime: runtime 已停止，无法启动新轮")
	}
	return botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "nudge",
		Disposition: botcontract.DispStartedNewTurn,
		Message:     "同事当前空闲，已在原会话开始新一轮执行",
		SubjectKey:  subjectKey,
		RunID:       runID,
	}, nil
}

func (r *Runtime) enqueueSupplementReceipt(ctx context.Context, userID, sessionID, subjectKey, runID, text, msg string) (botcontract.ChatReceipt, error) {
	in := &botcontract.RunInput{
		ID:          newID("ri"),
		RunID:       runID,
		SessionID:   sessionID,
		SubjectKey:  subjectKey,
		UserID:      userID,
		Kind:        "supplement",
		Text:        text,
		Disposition: botcontract.DispSupplementQueued,
		State:       "queued",
		CreatedAt:   nowStr(),
	}
	if err := r.st.EnqueueRunInput(ctx, userID, in); err != nil {
		return botcontract.ChatReceipt{}, err
	}
	return botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "nudge",
		Disposition: botcontract.DispSupplementQueued,
		Message:     msg,
		SubjectKey:  subjectKey,
		RunID:       runID,
	}, nil
}

// ResumeForItem 人拍板后恢复：在同一会话 sessionID 上串行衔接新一轮（或并入正在等待消费的输入）。
func (r *Runtime) ResumeForItem(ctx context.Context, userID, itemID string) (*botcontract.Run, error) {
	if strings.TrimSpace(userID) == "" || strings.TrimSpace(itemID) == "" {
		return nil, fmt.Errorf("%w: userID/itemID 不能为空", botcontract.ErrInvalidInput)
	}
	r.noteUser(userID)
	it, err := r.st.GetItem(ctx, userID, itemID)
	if err != nil {
		return nil, err
	}

	decisionText := formatDecisionResolution(it)
	sessionID := strings.TrimSpace(it.SessionID)

	// 纯外部卡片（无 session_id）：收口关联 run 或返回干净 (nil, nil)（由 botapi 正常返回）。
	if sessionID == "" {
		if it.RunID != "" {
			if run, gerr := r.st.GetRun(ctx, userID, it.RunID); gerr == nil && run != nil {
				if run.State == botcontract.RunStateWaitingHuman {
					_, _ = r.st.UpdateRunState(ctx, userID, run.ID, botcontract.RunStateWaitingHuman, botcontract.RunStateCompleted, decisionText, "")
				}
				return r.st.GetRun(ctx, userID, run.ID)
			}
			if errors.Is(err, botcontract.ErrNotFound) {
				return nil, err
			}
		}
		return nil, nil
	}

	subjectKey := it.SubjectKey
	if subjectKey == "" {
		if m, ok := r.lookupSessionMeta(sessionID); ok {
			subjectKey = m.subjectKey
		} else if sub, found, _ := r.findSubjectBySession(ctx, userID, sessionID); found {
			subjectKey = sub.Key
		}
	}
	if sub, ok, _ := r.findSubject(ctx, userID, subjectKey); ok {
		if isWebappHostedSubject(sub) {
			fullAnswerEarly := "针对你之前提出的问题「" + it.Title + "」，人类选择了：" + formatDecisionResolution(it)
			rc, derr := r.deliverToWebappSession(ctx, userID, sub, fullAnswerEarly)
			if derr != nil {
				return nil, derr
			}
			return r.st.GetRun(ctx, userID, rc.RunID)
		}
		if r.botWorkerExec != nil && (sub.Kind == "" || sub.Kind == botcontract.KindBot) && sub.Key != botcontract.SuperBotSubjectKey {
			newSID := r.resolveRcBotSessionID(userID, sub.Key, sessionID)
			if sub.SessionID != newSID {
				u := sub
				u.SessionID = newSID
				_ = r.st.UpsertSubjectSpec(ctx, userID, u)
			}
			sessionID = newSID
		}
	}
	execForResume := r.execForSession(sessionID)
	r.rememberSession(sessionID, userID, it.RunID, subjectKey)

	// 尽量把原 waiting_human 的 run 标 completed（失败忽略，新一轮通过 parent_run_id 关联）。
	if it.RunID != "" {
		_, _ = r.st.UpdateRunState(ctx, userID, it.RunID, botcontract.RunStateWaitingHuman, botcontract.RunStateCompleted, "已由人工拍板收口，转交新一轮执行", "")
	}

	// 持久化答复到 run_inputs（kind=resume）。若当前会话有活跃轮尚未消费输入，它可能直接被活跃轮消费；
	// 否则由我们为本次恢复起的新一轮消费。双路径在 turn 内做去重检查，既不丢答复也不并发重入。
	fullAnswer := fmt.Sprintf("针对你之前提出的问题「%s」，人类选择了：%s", it.Title, decisionText)
	basePrompt := "【人工拍板结果】针对你之前提出的问题「" + it.Title + "」，人类选择了：" + decisionText + "。请按此决定继续执行后续工作，完成后调用 bot_report_result 汇报结果。"
	if r.isRCSession(sessionID) {
		basePrompt = "【人工拍板结果】针对你之前提出的问题「" + it.Title + "」，人类选择了：" + decisionText + "。请按此决定继续执行后续工作，完成后在最终回复里给出清晰结果摘要。"
	}
	inputID := newID("ri")
	in := &botcontract.RunInput{
		ID:          inputID,
		RunID:       it.RunID,
		SessionID:   sessionID,
		SubjectKey:  subjectKey,
		UserID:      userID,
		Kind:        "resume",
		Text:        fullAnswer,
		Disposition: botcontract.DispSupplementQueued,
		State:       "queued",
		CreatedAt:   nowStr(),
	}
	if err := r.st.EnqueueRunInput(ctx, userID, in); err != nil {
		return nil, err
	}

	modelAlias := ""
	if !r.isRCSession(sessionID) {
		modelAlias = r.cfg.ModelAlias
	}
	if spec, gerr := execForResume.Get(ctx, sessionID); gerr == nil && spec.ModelAlias != "" {
		modelAlias = spec.ModelAlias
	}

	runID := newID("run")
	now := nowStr()
	newRun := &botcontract.Run{
		ID:          runID,
		UserID:      userID,
		SubjectKey:  subjectKey,
		SessionID:   sessionID,
		ParentRunID: it.RunID,
		State:       botcontract.RunStateQueued,
		Prompt:      basePrompt,
		ModelAlias:  modelAlias,
		Attempt:     1,
		FenceToken:  1,
		CreatedAt:   now,
		UpdatedAt:   now,
	}
	if err := r.st.CreateRun(ctx, userID, newRun); err != nil {
		return nil, err
	}

	started := r.goTurn(sessionID, func(bgCtx context.Context) {
		r.executeWorkerTurn(bgCtx, workerTurnParams{
			userID: userID, runID: runID, sessionID: sessionID, subjectKey: subjectKey,
			prompt: basePrompt, expectedInputID: inputID,
		})
	})
	if !started {
		_, _ = r.st.UpdateRunState(ctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateCancelled, "", "runtime 已停止")
	}
	return r.currentRun(ctx, userID, runID, newRun), nil
}

func formatDecisionResolution(it *botcontract.BotItem) string {
	res := it.Resolution
	if res == nil {
		return "人工已确认（无附加说明）"
	}
	choice := ""
	switch {
	case res.OptionText != "" && res.Text != "" && res.OptionText != res.Text:
		choice = res.OptionText + "（补充说明：" + res.Text + "）"
	case res.OptionText != "":
		choice = res.OptionText
	case res.Text != "":
		choice = res.Text
	case res.OptionID != "":
		choice = res.OptionID
	default:
		choice = res.Action
	}
	if choice == "" {
		choice = "已确认"
	}
	if res.Action == "reject" && !strings.Contains(choice, "拒绝") && !strings.Contains(choice, "打回") {
		choice = "拒绝/打回：" + choice
	}
	return choice
}

// RunSuperBotTurn 执行一轮 Super Bot·头狼 会话。
// 只占用 L2 admission（或 session gate），不占用 worker L1 业务槽，避免 worker 满载时把中枢对话卡死。
func (r *Runtime) RunSuperBotTurn(ctx context.Context, userID, userText string, contextKeys []string) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	return r.RunSuperBotTurnWithAttachments(ctx, userID, userText, contextKeys, nil)
}

// RunSuperBotTurnWithAttachments 同 RunSuperBotTurn，但支持本轮携带附件（图片/视频/PDF/文件）。
// 附件在解析模型后按模型输入能力校验并转换为多模态内容块，不支持的类型明确报错。
func (r *Runtime) RunSuperBotTurnWithAttachments(ctx context.Context, userID, userText string, contextKeys []string, attachments []botcontract.ChatAttachment) (string, []botcontract.BotItem, []botcontract.ChatReceipt, error) {
	if strings.TrimSpace(userID) == "" || (strings.TrimSpace(userText) == "" && len(attachments) == 0) {
		return "", nil, nil, fmt.Errorf("%w: userID/userText 不能为空", botcontract.ErrInvalidInput)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	r.noteUser(userID)

	r.superBotMu.Lock()
	defer r.superBotMu.Unlock()

	sessionID := botcontract.SuperBotSessionID
	installBotSuperToolsHook()
	modelAlias, err := r.effectiveSuperBotModelAlias(ctx)
	if err != nil {
		return "", nil, nil, fmt.Errorf("botruntime: 解析 Super Bot 模型配置失败: %w", err)
	}
	// 附件能力门控与内容块组装（在锁内/建 run 前完成：能力不支持或文件非法直接失败，不产生空 run）。
	caps := r.resolveAttachmentCaps(ctx, modelAlias)
	effectiveText, extraBlocks, attErr := buildSuperBotAttachmentInput(userText, attachments, caps, r.cfg.MaxSuperBotAttachments)
	if attErr != nil {
		return "", nil, nil, attErr
	}
	summary := r.buildSuperBotContextSummary(ctx, userID, contextKeys)
	spec := r.buildSuperBotSpecForModel(summary, modelAlias)
	if err := r.ensureSessionSpec(ctx, spec); err != nil {
		return "", nil, nil, err
	}

	runID := newID("sbrun")
	now := nowStr()
	run := &botcontract.Run{
		ID:         runID,
		UserID:     userID,
		SubjectKey: botcontract.SuperBotSubjectKey,
		SessionID:  sessionID,
		State:      botcontract.RunStateQueued,
		Prompt:     userText,
		ModelAlias: modelAlias,
		Attempt:    1,
		FenceToken: 1,
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	if err := r.st.CreateRun(ctx, userID, run); err != nil {
		return "", nil, nil, err
	}
	r.rememberSession(sessionID, userID, runID, botcontract.SuperBotSubjectKey)

	okGate, releaseGate := r.acquireGate(ctx, sessionID, r.slotWaitTimeout)
	if !okGate {
		_, _ = r.st.UpdateRunState(context.Background(), userID, runID, botcontract.RunStateQueued, botcontract.RunStateFailed, "", "等待中枢会话锁超时")
		return "", nil, nil, errors.New("botruntime: Super Bot 会话正忙，等待超时")
	}
	defer releaseGate()

	hostRunID, err := r.reserveWithRetry(ctx, sessionID)
	if err != nil {
		_, _ = r.st.UpdateRunState(context.Background(), userID, runID, botcontract.RunStateQueued, botcontract.RunStateFailed, "", err.Error())
		return "", nil, nil, err
	}
	defer func() { _ = r.exec.Release(context.Background(), sessionID, hostRunID) }()

	hostCopy := hostRunID
	startedAt := nowStr()
	_, _ = r.st.UpdateRun(ctx, userID, runID, botcontract.RunPatch{HostRunID: &hostCopy, StartedAt: &startedAt})
	_, _ = r.st.UpdateRunState(ctx, userID, runID, botcontract.RunStateQueued, botcontract.RunStateRunning, "", "")

	lease, err := r.adm.Request(ctx, admission.Request{Kind: "turn", SessionID: sessionID, WorkerID: runID})
	if err != nil {
		_, _ = r.st.UpdateRunState(context.Background(), userID, runID, botcontract.RunStateRunning, botcontract.RunStateFailed, "", "admission: "+err.Error())
		return "", nil, nil, err
	}
	r.activeLeases.Add(1)
	defer func() {
		lease.Release()
		r.activeLeases.Add(-1)
	}()

	col := &turnCollector{userID: userID, runID: runID, subjectKey: botcontract.SuperBotSubjectKey, contextKeys: contextKeys}
	r.toolCollectors.Store(sessionID, col)
	defer r.toolCollectors.Delete(sessionID)

	// 原子 lease 初始续期 + 周期续期（仅 running 状态生效，不覆盖 ResultCard），Runtime.Stop 时随 bgCtx 停止。
	r.touchRunLease(userID, runID)
	stopRenew := r.startLeaseRenewal(userID, runID)
	defer stopRenew()

	baseCtx, cancelCause := context.WithCancelCause(ctx)
	unregisterCancel := r.registerRunCancel(runID, userID, sessionID, cancelCause)
	defer func() {
		unregisterCancel()
		cancelCause(context.Canceled)
	}()
	runCtx := context.WithValue(baseCtx, collectorCtxKey{}, col)

	reply, runErr := safeExecRunWithBlocks(runCtx, r.exec, hostRunID, sessionID, effectiveText, extraBlocks)

	// 用独立短超时背景 ctx 收口数据库状态与收集 items，确保用户 HTTP ctx 超时后已产出的卡片/回执仍能带回。
	dbCtx, dbCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer dbCancel()
	if usage, terr := r.exec.Tokens(dbCtx, hostRunID); terr == nil && usage != nil {
		_, _ = r.st.UpdateRun(dbCtx, userID, runID, botcontract.RunPatch{InputTokens: &usage.In, OutputTokens: &usage.Out})
	}
	if runErr == nil {
		_, _ = r.st.UpdateRunState(dbCtx, userID, runID, botcontract.RunStateRunning, botcontract.RunStateCompleted, reply, "")
	} else {
		state, lReply, errText, reason, reasonSrc := classifyRunErrorWithReason(runCtx, runErr, r.exec, sessionID, hostRunID)
		persistReply := reply
		if lReply != "" {
			persistReply = lReply
		}
		r.finishRunWithReason(dbCtx, userID, runID, botcontract.RunStateRunning, state, persistReply, errText, reason, reasonSrc)
	}

	ids, itemMap, receipts := col.snapshot()
	items := make([]botcontract.BotItem, 0, len(ids))
	seen := map[string]bool{}
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		if fresh, err := r.st.GetItem(dbCtx, userID, id); err == nil && fresh != nil {
			items = append(items, *fresh)
		} else if orig, ok := itemMap[id]; ok {
			items = append(items, orig)
		}
	}
	if reply == "" && runErr != nil {
		reply = "已执行部分操作，模型整理回复未完成：" + runErr.Error()
	}
	return reply, items, receipts, runErr
}

func (r *Runtime) buildSuperBotContextSummary(ctx context.Context, userID string, contextKeys []string) string {
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return ""
	}
	byKey := make(map[string]botcontract.Subject, len(subs))
	for _, s := range subs {
		byKey[s.Key] = s
	}
	var b strings.Builder
	if len(contextKeys) > 0 {
		b.WriteString("用户当前 @ 的上下文 subject keys：" + strings.Join(contextKeys, ", ") + "。\n")
	} else {
		b.WriteString("用户本轮未显式 @ 指定同事。\n")
	}
	b.WriteString("这些同事及桌面当前状态摘要：\n")
	count := 0
	writeSub := func(s botcontract.Subject) {
		count++
		fmt.Fprintf(&b, "- key=%s name=%s species=%s role=%s state=%s bubble=%s run_id=%s\n",
			s.Key, s.Name, s.Species, s.Role, s.State, truncateRunes(s.Bubble, 60), s.RunID)
	}
	for _, k := range contextKeys {
		if s, ok := byKey[k]; ok {
			writeSub(s)
		}
	}
	if len(contextKeys) == 0 {
		for _, s := range subs {
			if count >= 12 {
				break
			}
			writeSub(s)
		}
	}
	return b.String()
}

// executeWorkerTurn 执行一轮普通 worker turn（或 ResumeForItem 的新轮）。
// 严格顺序：session gate（串行化同会话） → L1 业务槽 → Reserve → L2 admission → Run → defer 逆序释放全部。
// ctx 必须是运行时级 bgCtx（而非 HTTP 请求 ctx），保证调用方断开连接不会杀死后台同事。
func (r *Runtime) executeWorkerTurn(ctx context.Context, p workerTurnParams) {
	r.executeWorkerTurnInner(ctx, p)
	// 自动结果卡与 AppendChat 回执在 L1/L2/gate 全部释放之后再写，避免占用并发槽做非模型 IO。
	// 超时/失败终态同样要写（内部使用脱离取消的 ctx 并只处理 completed/failed），不能因 ctx 取消而漏写部分输出。
	r.ensureAutoResultReceipt(context.Background(), p.userID, p.runID)
}

func (r *Runtime) executeWorkerTurnInner(ctx context.Context, p workerTurnParams) {
	defer func() {
		if rec := recover(); rec != nil {
			r.failRunFromCurrent(ctx, p.userID, p.runID, fmt.Sprintf("worker turn panic: %v", rec))
		}
	}()

	exec := r.execForSession(p.sessionID)
	slotWait := r.slotWaitTimeout
	defaultTimeout := r.turnTimeout
	if r.isRCSession(p.sessionID) {
		slotWait = r.rcSlotWaitTimeout
		defaultTimeout = r.rcTurnTimeout
	}
	// 超时优先级：显式 p.timeoutSec（角色/请求预算 timeoutSec） > 显式 unlimited（0 截断） > RC/全局默认超时。
	turnTimeout := defaultTimeout
	if p.timeoutUnlimited {
		turnTimeout = 0
	} else if p.timeoutSec > 0 {
		turnTimeout = time.Duration(p.timeoutSec) * time.Second
		if turnTimeout != defaultTimeout {
			log.Printf("[botruntime] turn timeout effective=%s (explicit timeoutSec=%d overrides default=%s) run=%s", turnTimeout, p.timeoutSec, defaultTimeout, p.runID)
		}
	}

	bunnySess := r.isBunnyBotSession(p.sessionID)
	okGate, releaseGate := r.acquireGate(ctx, p.sessionID, slotWait)
	if !okGate {
		r.failRunFromCurrent(context.Background(), p.userID, p.runID, "等待会话空闲超时（超过排队上限时间）")
		return
	}
	// gate 最后释放，保证释放 gate 前 host reservation / lease / L1 都已归还。
	defer releaseGate()

	// 若本 turn 关联一条 resume run_input，且它已被正在跑的上一轮消费掉，则不重复再跑一轮。
	if p.expectedInputID != "" && !r.runInputStillQueued(ctx, p.userID, p.sessionID, p.expectedInputID) {
		_, _ = r.st.UpdateRunState(ctx, p.userID, p.runID, botcontract.RunStateQueued, botcontract.RunStateCompleted, "人工拍板结果已并入正在执行的轮次", "")
		return
	}

	// bunny 同事会话的真实并发槽由远端 claude-go slots 池控制，不再占用本地 L1（默认仅 2）。
	if !bunnySess {
		if !r.acquireL1(ctx, slotWait) {
			r.failRunFromCurrent(context.Background(), p.userID, p.runID, "排队等待业务并发槽超时")
			return
		}
		defer r.releaseL1()
	}

	r.rememberSession(p.sessionID, p.userID, p.runID, p.subjectKey)

	hostRunID, err := r.reserveWithRetryOn(ctx, exec, p.sessionID)
	if err != nil {
		r.failRunFromCurrent(context.Background(), p.userID, p.runID, "Reserve 会话失败: "+err.Error())
		return
	}
	defer func() {
		relCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = exec.Release(relCtx, p.sessionID, hostRunID)
	}()

	hostCopy := hostRunID
	startedAt := nowStr()
	_, _ = r.st.UpdateRun(ctx, p.userID, p.runID, botcontract.RunPatch{HostRunID: &hostCopy, StartedAt: &startedAt})

	// 若 run 在等待槽位期间被外部取消（cancelled）或置失败，则不继续跑。
	if cur, err := r.st.GetRun(ctx, p.userID, p.runID); err == nil && cur != nil {
		if cur.State == botcontract.RunStateCancelled || cur.State == botcontract.RunStateFailed {
			return
		}
		_, _ = r.st.UpdateRunState(ctx, p.userID, p.runID, cur.State, botcontract.RunStateRunning, "", "")
	}

	// bunny 同事会话同样不占本地 L2 admission 租约（本地 L2 默认 MaxActive=2，会锁死多任务并发）。
	if !bunnySess {
		lease, err := r.adm.Request(ctx, admission.Request{Kind: "turn", SessionID: p.sessionID, WorkerID: p.runID})
		if err != nil {
			r.failRunFromCurrent(context.Background(), p.userID, p.runID, "admission 槽位申请失败: "+err.Error())
			return
		}
		r.activeLeases.Add(1)
		defer func() {
			lease.Release()
			r.activeLeases.Add(-1)
		}()
	}

	// 原子设置 lease_until 并启动周期续期（默认 2min）：TouchRunLease 只 UPDATE running 行的 lease_until/updated_at，
	// 不会覆盖桥接工具并发写入的 ResultCard / Reply；turn 结束或 Runtime.Stop 时自动停止。
	r.touchRunLease(p.userID, p.runID)
	stopRenew := r.startLeaseRenewal(p.userID, p.runID)
	defer stopRenew()

	promptText := r.composePromptWithInputs(ctx, p.userID, p.sessionID, p.prompt)

	col := &turnCollector{userID: p.userID, runID: p.runID, subjectKey: p.subjectKey}
	// bunny 并发下同一会话可有多条 turn 并行，不能共用 sessionID 键互相覆盖收集器（ctx 已携带 col）。
	if !bunnySess {
		r.toolCollectors.Store(p.sessionID, col)
		defer r.toolCollectors.Delete(p.sessionID)
	}

	// 用 WithCancelCause 承载主动取消原因（requestCancelRun），用 WithTimeoutCause 承载墙钟超时原因。
	// 绝不能在 classifyRunErrorWithReason 之前调用 turnCancel()/cancelCause，否则 ctx 被取消会污染归因。
	baseCtx, cancelCause := context.WithCancelCause(ctx)
	unregisterCancel := r.registerRunCancel(p.runID, p.userID, p.sessionID, cancelCause)
	defer func() {
		unregisterCancel()
		cancelCause(context.Canceled)
	}()

	var turnCtx context.Context
	var timeoutCancel context.CancelFunc
	if turnTimeout > 0 {
		budgetSrc := p.budgetSource
		if budgetSrc == "" {
			budgetSrc = "botruntime"
		}
		turnCtx, timeoutCancel = context.WithTimeoutCause(baseCtx, turnTimeout, &budget.TimeoutCause{
			Kind:     budget.TimeoutKindTurn,
			LimitSec: turnTimeout.Seconds(),
			Source:   budgetSrc,
		})
	} else {
		// 显式 unlimited 或未配置超时时，仅跟随父 ctx / 主动取消 cause。
		turnCtx = baseCtx
	}
	defer func() {
		if timeoutCancel != nil {
			timeoutCancel()
		}
	}()
	turnCtx = context.WithValue(turnCtx, collectorCtxKey{}, col)
	turnRunCtx := turnCtx
	if p.turnBudget != nil || p.turnSource != "" {
		turnRunCtx = sessionapi.WithTurnRunOverrides(turnRunCtx, sessionapi.TurnRunOverrides{
			Source: p.turnSource,
			Budget: p.turnBudget,
		})
	}
	procRec := newRunProcessRecorder(p.turnSource)
	procRec.add("回合开始执行")
	var reply string
	var runErr error
	defer func() {
		r.writeScheduledProcessReceipt(p, procRec, reply, runErr)
	}()
	reply, runErr = safeExecRunWithObserver(turnRunCtx, exec, hostRunID, p.sessionID, promptText, procRec)
	procRec.add("执行器返回")

	dbCtx, dbCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer dbCancel()

	if usage, terr := exec.Tokens(dbCtx, hostRunID); terr == nil && usage != nil {
		_, _ = r.st.UpdateRun(dbCtx, p.userID, p.runID, botcontract.RunPatch{InputTokens: &usage.In, OutputTokens: &usage.Out})
	}

	cur, gerr := r.st.GetRun(dbCtx, p.userID, p.runID)
	curState := botcontract.RunStateRunning
	if gerr == nil && cur != nil {
		curState = cur.State
	}

	// bot_request_decision 已挂起：保持 waiting_human，只存 reply，绝不改成 completed！
	// defer 会正常释放 L2 lease、exec.Release 与 L1 业务槽。
	if curState == botcontract.RunStateWaitingHuman {
		r.writeReplyKeepState(dbCtx, p.userID, p.runID, botcontract.RunStateWaitingHuman, reply)
		return
	}
	if curState == botcontract.RunStateCancelled {
		r.writeReplyKeepState(dbCtx, p.userID, p.runID, botcontract.RunStateCancelled, reply)
		return
	}
	// 外部已将 run 置终态（非 running）时尊重已有终态，不覆盖。
	if curState != botcontract.RunStateRunning && curState != botcontract.RunStateQueued {
		return
	}

	if runErr != nil {
		state, lookedUpReply, errText, reason, reasonSrc := classifyRunErrorWithReason(turnCtx, runErr, exec, p.sessionID, hostRunID)
		if lookedUpReply != "" {
			reply = lookedUpReply
		}
		if state == botcontract.RunStateFailed && (reason == "" || reason == string(termreason.MaxTurns)) {
			errText = withIncompletePrefix(errText)
		}
		r.finishRunWithReason(dbCtx, p.userID, p.runID, curState, state, reply, errText, reason, reasonSrc)
		return
	}
	r.finishRun(dbCtx, p.userID, p.runID, curState, botcontract.RunStateCompleted, reply, "")
}

// injectBunnyNudge 把补充消息经 WebappExecutor.Inject (/inject) 投递到该会话活跃的 bunny worker。
// runID 反查键在 WebappExecutor 里由 Reserve 登记；并发回合下优先用最新占位 runID，其次 activeRunID。
func (r *Runtime) injectBunnyNudge(ctx context.Context, exec sessionapi.SessionExecutor, sessionID, reservedRunID, activeRunID, text string) (bool, error) {
	_ = sessionID
	targets := make([]string, 0, 2)
	if reservedRunID != "" {
		targets = append(targets, reservedRunID)
	}
	if activeRunID != "" {
		targets = append(targets, activeRunID)
	}
	for _, rid := range targets {
		ok, err := exec.Inject(ctx, rid, text)
		if ok && err == nil {
			return true, nil
		}
	}
	// 所有已知 runID 都已被 Release 时，用 WebappExecutor 直接按 sessionID 投递（若执行器支持）。
	type sessionInjector interface {
		InjectToSession(ctx context.Context, sessionID, text string) (bool, error)
	}
	if si, ok := exec.(sessionInjector); ok {
		return si.InjectToSession(ctx, sessionID, text)
	}
	return false, nil
}

func (r *Runtime) composePromptWithInputs(ctx context.Context, userID, sessionID, basePrompt string) string {
	inputs, err := r.st.ConsumeRunInputs(ctx, userID, sessionID)
	if err != nil || len(inputs) == 0 {
		return basePrompt
	}
	var sections []string
	for _, in := range inputs {
		t := strings.TrimSpace(in.Text)
		if t == "" || strings.Contains(basePrompt, t) {
			continue
		}
		header := "【补充要求】"
		switch in.Kind {
		case "resume":
			header = "【人工拍板结果补充】"
		case "steer":
			header = "【插话要求】"
		}
		sections = append(sections, header+t)
	}
	if len(sections) == 0 {
		return basePrompt
	}
	return basePrompt + "\n\n" + strings.Join(sections, "\n")
}

func (r *Runtime) runInputStillQueued(ctx context.Context, userID, sessionID, inputID string) bool {
	rows, err := r.st.ListRunInputs(ctx, userID, sessionID, "queued")
	if err != nil {
		return true // 读失败时保守起见照常执行（gate 仍保证不并发）
	}
	for _, in := range rows {
		if in.ID == inputID {
			return true
		}
	}
	return false
}

func (r *Runtime) reserveWithRetry(ctx context.Context, sessionID string) (string, error) {
	return r.reserveWithRetryOn(ctx, r.exec, sessionID)
}

func (r *Runtime) reserveWithRetryOn(ctx context.Context, exec sessionapi.SessionExecutor, sessionID string) (string, error) {
	var lastErr error
	backoff := 120 * time.Millisecond
	for attempt := 0; attempt < 6; attempt++ {
		hostRunID, err := exec.Reserve(ctx, sessionID)
		if err == nil && hostRunID != "" {
			return hostRunID, nil
		}
		if err == nil {
			err = errors.New("Reserve 返回空 runID")
		}
		lastErr = err
		if !errors.Is(err, sessionapi.ErrBusy) && !strings.Contains(strings.ToLower(err.Error()), "busy") {
			// 非占用类错误也允许前两次重试一次（部分远端实现瞬时拒绝）。
			if attempt >= 1 {
				return "", err
			}
		}
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return "", ctx.Err()
		}
		backoff *= 2
		if backoff > 1500*time.Millisecond {
			backoff = 1500 * time.Millisecond
		}
	}
	return "", lastErr
}

func safeExecRun(ctx context.Context, exec sessionapi.SessionExecutor, hostRunID, sessionID, prompt string) (reply string, err error) {
	return safeExecRunWithObserver(ctx, exec, hostRunID, sessionID, prompt, nil)
}

func safeExecRunWithObserver(ctx context.Context, exec sessionapi.SessionExecutor, hostRunID, sessionID, prompt string, obs sessionapi.RunObserver) (reply string, err error) {
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("exec.Run panic: %v", rec)
		}
	}()
	return exec.Run(ctx, hostRunID, sessionID, prompt, obs)
}

// safeExecRunWithBlocks 执行带多模态内容块的一轮运行。blocks 为空时行为与 safeExecRun 完全一致。
func safeExecRunWithBlocks(ctx context.Context, exec sessionapi.SessionExecutor, hostRunID, sessionID, prompt string, blocks []types.ContentBlock) (reply string, err error) {
	if len(blocks) == 0 {
		return safeExecRun(ctx, exec, hostRunID, sessionID, prompt)
	}
	defer func() {
		if rec := recover(); rec != nil {
			err = fmt.Errorf("exec.RunWithBlocks panic: %v", rec)
		}
	}()
	be, ok := exec.(sessionapi.RunBlocksExecutor)
	if !ok {
		return "", fmt.Errorf("botruntime: 当前执行器不支持多模态附件输入")
	}
	return be.RunWithBlocks(ctx, hostRunID, sessionID, prompt, blocks, nil)
}

func (r *Runtime) finishRun(ctx context.Context, userID, runID, fromState, toState, reply, errText string) {
	r.finishRunWithReason(ctx, userID, runID, fromState, toState, reply, errText, "", "")
}

// finishRunWithReason 携带 cancel_reason / cancel_source 做终态 CAS；reason 为空时沿用 UpdateRunState
// （保留外部已写入的非 completed 原因；completed 一律清空原因）。绝不覆盖 waiting_human 或已有终态。
func (r *Runtime) finishRunWithReason(ctx context.Context, userID, runID, fromState, toState, reply, errText, reason, source string) {
	var ok bool
	var err error
	if reason != "" {
		ok, err = r.st.TransitionRunTerminal(ctx, userID, runID, fromState, toState, reply, errText, reason, source)
	} else {
		ok, err = r.st.UpdateRunState(ctx, userID, runID, fromState, toState, reply, errText)
	}
	if err == nil && ok {
		return
	}
	cur, gerr := r.st.GetRun(ctx, userID, runID)
	if gerr != nil || cur == nil {
		return
	}
	// 绝不覆盖 waiting_human（求助挂起优先）或已终态。
	if cur.State == botcontract.RunStateWaitingHuman {
		r.writeReplyKeepState(ctx, userID, runID, cur.State, reply)
		return
	}
	switch cur.State {
	case botcontract.RunStateCompleted, botcontract.RunStateFailed, botcontract.RunStateCancelled, botcontract.RunStateAmbiguous:
		return
	}
	if reason != "" {
		_, _ = r.st.TransitionRunTerminal(ctx, userID, runID, cur.State, toState, reply, errText, reason, source)
	} else {
		_, _ = r.st.UpdateRunState(ctx, userID, runID, cur.State, toState, reply, errText)
	}
}

func (r *Runtime) writeReplyKeepState(ctx context.Context, userID, runID, state, reply string) {
	cur0, _ := r.st.GetRun(ctx, userID, runID)
	errText := ""
	if cur0 != nil {
		errText = cur0.Error
	}
	// UpdateRunState(state, state, ...) 原子改写 reply 并保留 state。
	ok, err := r.st.UpdateRunState(ctx, userID, runID, state, state, reply, errText)
	if err == nil && ok {
		return
	}
	// 兜底：若 store 限制同状态 CAS，则先在外层读好再 Upsert 改 reply 而不动 state。
	cur, gerr := r.st.GetRun(ctx, userID, runID)
	if gerr != nil || cur == nil || cur.State != state {
		return
	}
	cur.Reply = reply
	cur.UpdatedAt = nowStr()
	_ = r.st.MutateTx(ctx, userID, func(tx *botstore.Tx) error {
		return tx.UpsertRun(cur)
	})
}

func (r *Runtime) failRunFromCurrent(ctx context.Context, userID, runID, errText string) {
	if ctx == nil {
		ctx = context.Background()
	}
	cur, err := r.st.GetRun(ctx, userID, runID)
	if err != nil || cur == nil {
		return
	}
	switch cur.State {
	case botcontract.RunStateCompleted, botcontract.RunStateFailed, botcontract.RunStateCancelled, botcontract.RunStateAmbiguous:
		return
	}
	if ok, _ := r.st.UpdateRunState(ctx, userID, runID, cur.State, botcontract.RunStateFailed, cur.Reply, errText); ok {
		rctx, rcancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer rcancel()
		r.ensureAutoResultReceipt(rctx, userID, runID)
	}
}

func (r *Runtime) currentRun(ctx context.Context, userID, runID string, fallback *botcontract.Run) *botcontract.Run {
	if cur, err := r.st.GetRun(ctx, userID, runID); err == nil && cur != nil {
		return cur
	}
	if fallback != nil {
		cp := *fallback
		return &cp
	}
	return nil
}

func (r *Runtime) latestSubject(ctx context.Context, userID, key string, fallback botcontract.Subject) botcontract.Subject {
	if subs, err := r.st.ListSubjects(ctx, userID); err == nil {
		for _, s := range subs {
			if s.Key == key {
				return s
			}
		}
	}
	return fallback
}

func (r *Runtime) findSubject(ctx context.Context, userID, key string) (botcontract.Subject, bool, error) {
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return botcontract.Subject{}, false, err
	}
	for _, s := range subs {
		if s.Key == key {
			return s, true, nil
		}
	}
	// 兼容按 sessionID 查找。
	for _, s := range subs {
		if s.SessionID != "" && s.SessionID == key {
			return s, true, nil
		}
	}
	return botcontract.Subject{}, false, nil
}

func (r *Runtime) findSubjectBySession(ctx context.Context, userID, sessionID string) (botcontract.Subject, bool, error) {
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return botcontract.Subject{}, false, err
	}
	for _, s := range subs {
		if s.SessionID == sessionID {
			return s, true, nil
		}
	}
	return botcontract.Subject{}, false, nil
}

func truncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

func withIncompletePrefix(errText string) string {
	errText = strings.TrimSpace(errText)
	if errText == "" {
		errText = "执行错误"
	}
	if strings.HasPrefix(errText, "未完成（最大轮数耗尽或执行错误）") {
		return errText
	}
	return "未完成（最大轮数耗尽或执行错误）：" + errText
}
