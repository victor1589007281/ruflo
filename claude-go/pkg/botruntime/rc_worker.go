package botruntime

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/anthropic/claude-go/pkg/botcontract"
	"github.com/anthropic/claude-go/pkg/sessionapi"
)

// isLegacyBotSessionID 判断是否是历史工位本地 bot_sess_ 会话 ID。
func isLegacyBotSessionID(sid string) bool {
	return strings.HasPrefix(strings.TrimSpace(sid), "bot_sess_")
}

// deterministicRcSessionID 为同事的 RC 会话生成稳定 UUID（同一用户同一 subjectKey 固定同一 sessionID）。
// 该 ID 同时作为 bot.db subjects.session_id、webapp sessions.id、RC sessionID 与 claude-cli --session-id。
func deterministicRcSessionID(userID, subjectKey string) string {
	sum := sha256.Sum256([]byte("desk-bot-rc:" + userID + ":" + subjectKey))
	b := sum[:16]
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	h := hex.EncodeToString(b)
	return h[0:8] + "-" + h[8:12] + "-" + h[12:16] + "-" + h[16:20] + "-" + h[20:32]
}

func (r *Runtime) markRCSession(sessionID string) {
	if strings.TrimSpace(sessionID) != "" {
		r.rcSessions.Store(sessionID, struct{}{})
	}
}

// bunnyWorkerCapable 仅当同事执行器为真实 WebappExecutor 且轨道为 bunny 时为真。
// 测试里的内存/本地 mock 执行器不会误入多 worker 并发分支，保持原有串行语义。
func (r *Runtime) bunnyWorkerCapable() bool {
	if r.colleagueTrack != "bunny" || r.botWorkerExec == nil {
		return false
	}
	_, ok := r.botWorkerExec.(*sessionapi.WebappExecutor)
	return ok
}

func (r *Runtime) isBunnyBotSession(sessionID string) bool {
	sid := strings.TrimSpace(sessionID)
	if sid == "" || sid == botcontract.SuperBotSessionID || !r.bunnyWorkerCapable() {
		return false
	}
	if _, ok := r.nonBunnySessions.Load(sid); ok {
		return false
	}
	if r.isNativeSession(sid) {
		return false
	}
	return r.isRCSession(sid)
}

func (r *Runtime) bunnyMaxInflightPerSession() int {
	if r.cfg.BunnyMaxConcurrentPerSession > 0 {
		return r.cfg.BunnyMaxConcurrentPerSession
	}
	return 6
}

// isFixedRoleExecutorType 判断角色执行器是否属于固定角色（必须钉死 executionTrack=rc，绝不参与 bunny 批绑定）。
func isFixedRoleExecutorType(execType string) bool {
	switch strings.ToLower(strings.TrimSpace(execType)) {
	case "claude_native", "native", "oneshot_agent", "webapp_claude":
		return true
	default:
		return false
	}
}

// withColleagueTrackFor 给发往 webapp 的同事会话 Spec 附上指定执行轨道与权限档。
// bunny worker 没有交互式审批桥，默认 bypass 避免 Bash/写文件卡在权限确认。
func (r *Runtime) withColleagueTrackFor(spec sessionapi.Spec, track string) sessionapi.Spec {
	if spec.Template == BotRcTemplate || spec.Backend == "webapp-claude-go-rc" {
		track = strings.TrimSpace(track)
		if track == "" {
			track = "bunny"
		}
		spec.ExecutionTrack = track
		if spec.PermissionMode == "" {
			pm := strings.TrimSpace(r.cfg.PermissionMode)
			if pm == "" && track == "bunny" {
				pm = "bypass"
			}
			spec.PermissionMode = pm
		}
	}
	return spec
}

// withColleagueTrack 给发往 webapp 的同事会话 Spec 附上默认执行轨道与权限档。
func (r *Runtime) withColleagueTrack(spec sessionapi.Spec) sessionapi.Spec {
	return r.withColleagueTrackFor(spec, r.colleagueTrack)
}

func (r *Runtime) isRCSession(sessionID string) bool {
	if strings.TrimSpace(sessionID) == "" {
		return false
	}
	_, ok := r.rcSessions.Load(sessionID)
	return ok
}

// execForSession 按会话归属选择执行器：RC 会话用 botWorkerExec，其余沿用本地 r.exec。
func (r *Runtime) execForSession(sessionID string) sessionapi.SessionExecutor {
	if r.botWorkerExec != nil && r.isRCSession(sessionID) {
		return r.botWorkerExec
	}
	return r.exec
}

// explicitDispatchModel 只在调用方明确选了模型时返回模型别名；
// 忽略 botapi/默认值兜底填进来的 BOT_DEFAULT_MODEL / k3.2-flash。
func (r *Runtime) explicitDispatchModel(req botcontract.DispatchRequest) string {
	m := strings.TrimSpace(req.ModelAlias)
	if m == "" {
		return ""
	}
	if req.ModelExplicit {
		return m
	}
	if m == r.cfg.ModelAlias || m == botcontract.DefaultModelAlias {
		return ""
	}
	return m
}

func (r *Runtime) resolveRcBotSessionID(userID, subjectKey, candidate string) string {
	candidate = strings.TrimSpace(candidate)
	if candidate != "" && !isLegacyBotSessionID(candidate) && candidate != botcontract.SuperBotSessionID {
		r.markRCSession(candidate)
		return candidate
	}
	sid := deterministicRcSessionID(userID, subjectKey)
	r.markRCSession(sid)
	return sid
}

// BindBotRcSession 为桌面同事 bot（KindBot）绑定真实 Remote Control 会话 ID 并确保 webapp 侧会话/绑定存在。
// 若尚未启用 WorkerExecutor 则原样返回 sub.SessionID。
func (r *Runtime) BindBotRcSession(ctx context.Context, userID string, sub botcontract.Subject) (string, error) {
	if r.botWorkerExec == nil || strings.TrimSpace(userID) == "" {
		return sub.SessionID, nil
	}
	if sub.Key == botcontract.SuperBotSubjectKey || sub.SessionID == botcontract.SuperBotSessionID {
		return sub.SessionID, nil
	}
	if sub.Kind != "" && sub.Kind != botcontract.KindBot {
		return sub.SessionID, nil
	}
	roleMeta, _ := r.loadRoleMeta(ctx, userID, sub.Key)
	fixedRole := roleMeta != nil && isFixedRoleExecutorType(roleMeta.ExecutorType)
	candidate := sub.SessionID
	if fixedRole && strings.TrimSpace(roleMeta.SessionID) != "" {
		candidate = roleMeta.SessionID
	}
	sessionID := r.resolveRcBotSessionID(userID, sub.Key, candidate)
	cacheKey := userID + "\x00" + sub.Key + "\x00" + sessionID
	if sub.SessionID == sessionID {
		if _, ok := r.boundRcBots.Load(cacheKey); ok {
			return sessionID, nil
		}
	}
	if fixedRole {
		// 固定角色（claude_native / oneshot_agent / webapp_claude）：轨道与 Spec 由角色派发
		// buildRoleWorkerSpec 维护；批绑定只登记 sessionID/缓存，绝不把执行轨道改写为 bunny，
		// 也不覆盖既有 WebappExecutor 绑定。
		r.markRCSession(sessionID)
		r.markNonBunnySession(sessionID)
		if sub.SessionID != sessionID {
			cur := sub
			if latest, ok, err := r.findSubject(ctx, userID, sub.Key); err == nil && ok {
				cur = latest
			}
			cur.SessionID = sessionID
			if err := r.st.UpsertSubjectSpec(ctx, userID, cur); err != nil {
				return sub.SessionID, err
			}
			_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{cur})
		}
		r.boundRcBots.Store(cacheKey, struct{}{})
		return sessionID, nil
	}
	existingSpec, gerr := r.botWorkerExec.Get(ctx, sessionID)
	if gerr != nil && !errors.Is(gerr, sessionapi.ErrNotFound) {
		return sub.SessionID, gerr
	}
	spec := buildRcWorkerSpec(sessionID, botcontract.DispatchRequest{
		Species: sub.Species, Name: sub.Name, Role: sub.Role,
	}, sub.Key, "", r.cfg.Cwd)
	if gerr == nil && strings.TrimSpace(existingSpec.ExecutionTrack) != "" {
		// 已有会话保留原执行轨道，避免桌面批绑定把用户/角色选定的轨道悄悄改写。
		spec = r.withColleagueTrackFor(spec, existingSpec.ExecutionTrack)
	} else {
		spec = r.withColleagueTrack(spec)
	}
	if err := ensureSessionSpecWith(ctx, r.botWorkerExec, spec); err != nil {
		return sub.SessionID, err
	}
	if sub.SessionID != sessionID {
		cur := sub
		if latest, ok, err := r.findSubject(ctx, userID, sub.Key); err == nil && ok {
			cur = latest
		}
		cur.SessionID = sessionID
		if err := r.st.UpsertSubjectSpec(ctx, userID, cur); err != nil {
			return sub.SessionID, err
		}
		_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{cur})
	}
	r.boundRcBots.Store(cacheKey, struct{}{})
	return sessionID, nil
}

// BindBotRcSessionsForUser 批量为某用户的同事 bot 预绑定 RC sessionID（失败仅跳过该行，不阻塞桌面加载）。
func (r *Runtime) BindBotRcSessionsForUser(ctx context.Context, userID string) {
	if r.botWorkerExec == nil || strings.TrimSpace(userID) == "" {
		return
	}
	subs, err := r.st.ListSubjects(ctx, userID)
	if err != nil {
		return
	}
	for _, s := range subs {
		if s.Kind != "" && s.Kind != botcontract.KindBot {
			continue
		}
		if s.Key == botcontract.SuperBotSubjectKey || s.SessionID == botcontract.SuperBotSessionID {
			continue
		}
		_, _ = r.BindBotRcSession(ctx, userID, s)
	}
}

// createWebappSessionArgs 是 webapp_session_create 的内部参数结构。
type createWebappSessionArgs struct {
	Title          string `json:"title"`
	Prompt         string `json:"prompt"`
	Model          string `json:"model"`
	ModelAlias     string `json:"modelAlias"`
	Cwd            string `json:"cwd"`
	RemoteBackend  string `json:"remoteBackend"`
	PermMode       string `json:"permMode"`
	ExecutionTrack string `json:"executionTrack"`
}

func (a *createWebappSessionArgs) normalizeAndValidate() (string, error) {
	title := strings.TrimSpace(a.Title)
	prompt := strings.TrimSpace(a.Prompt)
	if title == "" {
		return "", fmt.Errorf("%w: webapp_session_create 的 title 必填", botcontract.ErrInvalidInput)
	}
	if utf8.RuneCountInString(title) > 200 {
		return "", fmt.Errorf("%w: title 不能超过 200 字", botcontract.ErrInvalidInput)
	}
	if prompt == "" {
		return "", fmt.Errorf("%w: webapp_session_create 的 prompt 必填", botcontract.ErrInvalidInput)
	}
	if utf8.RuneCountInString(prompt) > 10000 {
		return "", fmt.Errorf("%w: prompt 不能超过 10000 字", botcontract.ErrInvalidInput)
	}
	rb := strings.TrimSpace(a.RemoteBackend)
	if rb == "" {
		rb = "local"
	}
	if rb != "local" && rb != "claude-go" {
		return "", fmt.Errorf("%w: remoteBackend 仅支持 local 或 claude-go", botcontract.ErrInvalidInput)
	}
	a.RemoteBackend = rb
	pm := strings.TrimSpace(a.PermMode)
	if pm != "" && pm != "default" && pm != "dontAsk" && pm != "bypass" {
		return "", fmt.Errorf("%w: permMode 仅支持 default / dontAsk / bypass", botcontract.ErrInvalidInput)
	}
	a.PermMode = pm
	et := strings.ToLower(strings.TrimSpace(a.ExecutionTrack))
	if et != "" && et != "bunny" && et != "rc" {
		return "", fmt.Errorf("%w: executionTrack 仅支持 bunny 或 rc", botcontract.ErrInvalidInput)
	}
	a.ExecutionTrack = et
	cwd := strings.TrimSpace(a.Cwd)
	if cwd != "" {
		st, err := os.Stat(cwd)
		if err != nil || !st.IsDir() {
			return "", fmt.Errorf("%w: cwd 不存在或不是目录: %s", botcontract.ErrInvalidInput, cwd)
		}
	}
	a.Cwd = cwd
	model := strings.TrimSpace(a.Model)
	if model == "" {
		model = strings.TrimSpace(a.ModelAlias)
	}
	a.Model = model
	a.Title = title
	a.Prompt = prompt
	return rb, nil
}

// createWebappSessionCore 调 webapp /internal/webapp-sessions 建会话、登记 Desk subjects 卡片，不跑本地 worker。
func (r *Runtime) createWebappSessionCore(ctx context.Context, userID string, in createWebappSessionArgs, subKey, species, role string) (map[string]any, *botcontract.Subject, error) {
	if strings.TrimSpace(userID) == "" {
		return nil, nil, fmt.Errorf("%w: userID 不能为空", botcontract.ErrInvalidInput)
	}
	if strings.TrimSpace(in.ExecutionTrack) == "" {
		in.ExecutionTrack = r.colleagueTrack
	}
	if strings.EqualFold(in.ExecutionTrack, "bunny") {
		if strings.TrimSpace(in.RemoteBackend) == "" {
			in.RemoteBackend = "claude-go"
		}
		if strings.TrimSpace(in.PermMode) == "" {
			in.PermMode = "bypass"
		}
	}
	if _, err := in.normalizeAndValidate(); err != nil {
		return nil, nil, err
	}
	if r.webappSessions == nil {
		r.webappSessions = sessionapi.NewWebappSessionClient()
	}
	res, err := r.webappSessions.CreateSession(ctx, sessionapi.CreateWebappSessionInput{
		Title:          in.Title,
		Prompt:         in.Prompt,
		Model:          in.Model, // 留空即不传，由 webapp 用默认模型，绝不强塞 BOT_DEFAULT_MODEL
		Cwd:            in.Cwd,
		RemoteBackend:  in.RemoteBackend,
		PermMode:       in.PermMode,
		ExecutionTrack: in.ExecutionTrack,
		OwnerID:        userID,
	})
	if err != nil {
		return nil, nil, err
	}

	now := nowStr()
	if strings.TrimSpace(subKey) == "" {
		subKey = "subj_wsc_" + sanitizeIDPart(res.SessionID)
	}
	if species == "" {
		species = botcontract.SpeciesOtter
	}
	sub := botcontract.Subject{
		Key:        subKey,
		Kind:       botcontract.KindClaudeSession,
		Species:    species,
		Name:       in.Title,
		Role:       firstNonEmptyStr(strings.TrimSpace(role), "webapp 会话"),
		Host:       "webapp",
		Color:      speciesColor(species),
		State:      botcontract.SubjectIdle,
		Bubble:     truncateRunes(in.Prompt, 50),
		Steer:      true,
		Supplement: true,
		SessionID:  res.SessionID,
	}
	if err := r.st.UpsertSubjectSpec(ctx, userID, sub); err != nil {
		return nil, nil, fmt.Errorf("webapp 会话已创建（%s），但登记桌面卡片失败: %w", res.SessionID, err)
	}
	_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{sub})

	out := map[string]any{
		"ok":             true,
		"sessionId":      res.SessionID,
		"openUrl":        res.OpenURL,
		"title":          firstNonEmptyStr(res.Title, in.Title),
		"model":          res.Model,
		"executionTrack": in.ExecutionTrack,
		"subjectKey":     sub.Key,
		"message":        fmt.Sprintf("已创建新的 webapp 会话，首条任务指令已提交。打开链接：%s", res.OpenURL),
	}
	_ = now
	return out, &sub, nil
}

// CreateWebappSessionTool 供 bot_* 桥接工具与 botapi MCP 共用的实现。
func (r *Runtime) CreateWebappSessionTool(ctx context.Context, userID string, args json.RawMessage) (map[string]any, error) {
	var in createWebappSessionArgs
	if len(args) > 0 {
		if err := json.Unmarshal(args, &in); err != nil {
			return nil, fmt.Errorf("%w: 解析 webapp_session_create 参数失败: %v", botcontract.ErrInvalidInput, err)
		}
	}
	out, _, err := r.createWebappSessionCore(ctx, userID, in, "", botcontract.SpeciesOtter, "")
	return out, err
}

// deliverToWebappSession 把用户 nudge 投递到 Host == "webapp" 的真实 webapp 会话（不走 LocalExecutor）。
func (r *Runtime) deliverToWebappSession(ctx context.Context, userID string, sub botcontract.Subject, text string) (botcontract.ChatReceipt, error) {
	sessionID := strings.TrimSpace(sub.SessionID)
	if sessionID == "" {
		return botcontract.ChatReceipt{}, fmt.Errorf("%w: subject %s 未绑定 session_id", botcontract.ErrInvalidState, sub.Key)
	}
	if r.webappSessions == nil {
		r.webappSessions = sessionapi.NewWebappSessionClient()
	}
	if err := r.webappSessions.PostSessionMessage(ctx, sessionID, text); err != nil {
		return botcontract.ChatReceipt{}, err
	}

	runID := newID("run")
	now := nowStr()
	run := &botcontract.Run{
		ID:         runID,
		UserID:     userID,
		SubjectKey: sub.Key,
		SessionID:  sessionID,
		State:      botcontract.RunStateCompleted,
		Prompt:     text,
		Reply:      "已投递到 webapp 会话（在会话页面继续跟进执行详情）：/session/" + sessionID,
		CreatedAt:  now,
		UpdatedAt:  now,
		FinishedAt: now,
	}
	if err := r.st.CreateRun(ctx, userID, run); err != nil {
		return botcontract.ChatReceipt{}, err
	}
	latest := sub
	if cur, ok, err := r.findSubject(ctx, userID, sub.Key); err == nil && ok {
		latest = cur
	}
	latest.SessionID = sessionID
	latest.RunID = runID
	latest.Bubble = truncateRunes("已投递："+text, 50)
	_ = r.st.UpsertSubjectSpec(ctx, userID, latest)
	_, _ = r.st.UpsertSubjects(ctx, userID, []botcontract.Subject{latest})
	r.noteUser(userID)

	return botcontract.ChatReceipt{
		ID:          newID("rc"),
		Action:      "nudge",
		Disposition: botcontract.DispStartedNewTurn,
		Message:     "已投递到该 webapp 会话，请在会话页面查看执行进展",
		SubjectKey:  sub.Key,
		RunID:       runID,
	}, nil
}

// isWebappHostedSubject 判断 subject 是否绑定在 webapp 真实会话上（而非本地工位会话）。
func isWebappHostedSubject(sub botcontract.Subject) bool {
	return strings.EqualFold(strings.TrimSpace(sub.Host), "webapp")
}

func firstNonEmptyStr(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (r *Runtime) markNonBunnySession(sessionID string) {
	sid := strings.TrimSpace(sessionID)
	if sid != "" {
		r.nonBunnySessions.Store(sid, struct{}{})
	}
}

// ensureAutoResultReceipt 在 worker run 到达 completed/failed 且尚无 ResultCard 时：
//  1. 用 ParseReportMarkdown 清洗契约 JSON 包装，写完整 report_markdown + run_id 结果卡（先 GetRun 复查防覆盖手动卡）；
//  2. AppendChat 写一条 kind='text' 回执，正文为完整清洗 Markdown（超 20000 runes 分段并附提示，绝不截成 300 字），
//     不触发头狼 LLM 新回合、不 CreateWakeup。
func (r *Runtime) ensureAutoResultReceipt(ctx context.Context, userID, runID string) {
	// 脱离外层可能已取消/超时的 turn ctx，确保失败/超时 run 也能落结果卡与聊天回执。
	base := context.Background()
	if ctx != nil {
		base = context.WithoutCancel(ctx)
	}
	dbCtx, dbCancel := context.WithTimeout(base, 20*time.Second)
	defer dbCancel()
	ctx = dbCtx

	cur, err := r.st.GetRun(ctx, userID, runID)
	if err != nil || cur == nil {
		return
	}
	if cur.State != botcontract.RunStateCompleted && cur.State != botcontract.RunStateFailed {
		return // 跳过 waiting_human / cancelled / ambiguous
	}
	if cur.ResultCard != nil {
		return
	}

	subjectName := ""
	roleName := ""
	if sub, ok, ferr := r.findSubject(ctx, userID, cur.SubjectKey); ferr == nil && ok {
		subjectName = sub.Name
		roleName = firstNonEmptyStr(sub.Name, sub.Role)
	}

	clean := botcontract.ParseReportMarkdown(cur.Reply)
	cleanMD := strings.TrimSpace(clean.Markdown)
	name := firstNonEmptyStr(nonBoilerplateTitle(roleName), reportHeadingTitle(cleanMD), nonBoilerplateTitle(subjectName), "任务报告")
	title := name + " · " + reportDateLabel(cur)

	replyTrim := strings.TrimSpace(cur.Reply)
	isEmptyReply := replyTrim == "" || replyTrim == "(无回复内容)"

	var card botcontract.ResultCard
	var chatText string
	if cur.State == botcontract.RunStateCompleted {
		if isEmptyReply {
			return
		}
		summarySrc := firstNonEmptyStr(clean.Summary, cleanMD, cur.Reply)
		card = botcontract.ResultCard{
			Title:          title,
			Summary:        truncateRunes(summarySrc, 4000),
			Verdict:        "info",
			ReportMarkdown: cleanMD,
			RunID:          runID,
		}
		chatText = capReportBodyRunes(cleanMD, 20000, reportSegmentSuffix)
		if chatText == "" {
			chatText = capReportBodyRunes(summarySrc, 20000, reportSegmentSuffix)
		}
	} else {
		errText := strings.TrimSpace(cur.Error)
		if errText == "" {
			errText = "执行失败"
		}
		sumParts := []string{errText}
		if !isEmptyReply {
			sumParts = append(sumParts, firstNonEmptyStr(clean.Summary, cleanMD))
		}
		summarySrc := strings.TrimSpace(strings.Join(sumParts, "\n\n"))
		card = botcontract.ResultCard{
			Title:          name + " · 未完成：" + reportDateLabel(cur),
			Summary:        truncateRunes(summarySrc, 4000),
			Verdict:        "fail",
			ReportMarkdown: cleanMD,
			RunID:          runID,
		}
		// 失败/中断同样把部分输出完整给出（带警示说明，不伪装完整结论）。
		if !isEmptyReply {
			partialBody := capReportBodyRunes(firstNonEmptyStr(cleanMD, cur.Reply), 20000, reportSegmentSuffix)
			chatText = "⚠️ 本轮执行未完成（" + truncateRunes(errText, 200) + "），以下仅为已产出的部分内容：\n\n" + partialBody
		} else {
			chatText = "⚠️ 本轮执行未完成：" + errText
		}
	}

	// 写卡前再读一次，缩小并发覆盖窗口。
	again, err := r.st.GetRun(ctx, userID, runID)
	if err != nil || again == nil || again.ResultCard != nil {
		return
	}
	if _, err := r.st.UpdateRun(ctx, userID, runID, botcontract.RunPatch{ResultCard: &card}); err != nil {
		return
	}

	_, _ = r.st.AppendChat(ctx, userID, &botcontract.ChatMessage{
		Role:       "assistant",
		Kind:       "text",
		Text:       chatText,
		Title:      card.Title,
		SubjectKey: cur.SubjectKey,
		SourceName: subjectName,
		ResultCard: &card,
	})
}

const reportSegmentSuffix = "\n\n[正文过长已分段，完整报告点下方报告卡查看]"

func capReportBodyRunes(s string, max int, suffix string) string {
	s = strings.TrimSpace(s)
	if max <= 0 {
		return ""
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max]) + suffix
}

func nonBoilerplateTitle(s string) string {
	s = strings.TrimSpace(s)
	s = strings.TrimLeft(s, "#")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	for _, bp := range []string{"角色与职责说明", "角色与职责", "本次任务目标", "任务目标", "角色说明", "职责说明", "工作职责", "输出要求"} {
		if strings.HasPrefix(s, bp) {
			return ""
		}
	}
	return truncateRunes(s, 60)
}

func reportHeadingTitle(md string) string {
	for _, line := range strings.Split(md, "\n") {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "#") {
			if title := nonBoilerplateTitle(t); title != "" {
				return title
			}
		}
	}
	return ""
}

func reportDateLabel(cur *botcontract.Run) string {
	loc, err := time.LoadLocation("Asia/Shanghai")
	if err != nil || loc == nil {
		loc = time.Local
	}
	for _, s := range []string{cur.FinishedAt, cur.CreatedAt} {
		if t, ok := parseRunTime(s); ok {
			return t.In(loc).Format("2006-01-02")
		}
	}
	return time.Now().In(loc).Format("2006-01-02")
}

func firstLineRunes(s string, n int) string {
	s = strings.TrimSpace(s)
	if idx := strings.IndexByte(s, '\n'); idx >= 0 {
		s = strings.TrimSpace(s[:idx])
	}
	return truncateRunes(s, n)
}
