package remotecontrol

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// detached.go — serve 端 detached Runner 代理（detachedProxy）与 ingest 路由 handler。

// detachedProcStat 读 /proc/<pid>/stat：返回第 22 字段 starttime ticks（fields[19]），僵尸/退出态返回 error。
func detachedProcStat(pid int) (int64, error) {
	if pid <= 0 {
		return 0, errors.New("invalid pid")
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	s := string(b)
	closeIdx := strings.LastIndexByte(s, ')')
	if closeIdx < 0 || closeIdx+1 >= len(s) {
		return 0, errors.New("malformed /proc stat")
	}
	rest := strings.TrimSpace(s[closeIdx+1:])
	fields := strings.Fields(rest)
	if len(fields) < 20 {
		return 0, errors.New("short /proc stat")
	}
	if fields[0] == "Z" || fields[0] == "X" {
		return 0, errors.New("process zombie or dead")
	}
	startTicks, err := strconv.ParseInt(fields[19], 10, 64)
	if err != nil {
		return 0, err
	}
	return startTicks, nil
}

func detachedProcAlive(pid int, expectedStart int64) bool {
	if pid <= 0 {
		return false
	}
	start, err := detachedProcStat(pid)
	if err != nil {
		return false
	}
	if expectedStart > 0 && start != expectedStart {
		return false
	}
	return true
}

type detachedResultDelivery struct {
	turnID string
	itemID string
	res    TurnRunResult
}

// detachedEarlyStore 包级“已到达结果缓存”：(sid, turnId/itemId) -> TurnRunResult，TTL 30min / 上限 128 条。
type detachedEarlyStore struct {
	mu    sync.Mutex
	items map[string]detachedEarlyItem
	order []string
}

type detachedEarlyItem struct {
	res TurnRunResult
	exp time.Time
}

var detachedGlobalEarly = &detachedEarlyStore{items: make(map[string]detachedEarlyItem)}

func (s *detachedEarlyStore) put(sid string, keys []string, res TurnRunResult) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for k := range s.items {
		if now.After(s.items[k].exp) {
			delete(s.items, k)
		}
	}
	for _, k := range keys {
		if k == "" {
			continue
		}
		full := sid + "\x00" + k
		if _, exists := s.items[full]; !exists {
			s.order = append(s.order, full)
		}
		s.items[full] = detachedEarlyItem{res: res, exp: now.Add(30 * time.Minute)}
	}
	for len(s.order) > 256 {
		oldest := s.order[0]
		s.order = s.order[1:]
		delete(s.items, oldest)
	}
	// 限制有效条目数 <=128（按近似 key 数/2 计算，两个 key 指同一结果）。
	count := len(s.items)
	for count > 256 {
		victim := s.order[0]
		s.order = s.order[1:]
		delete(s.items, victim)
		count = len(s.items)
	}
}

func (s *detachedEarlyStore) pop(sid string, keys []string) (TurnRunResult, bool) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, k := range keys {
		if k == "" {
			continue
		}
		full := sid + "\x00" + k
		if it, ok := s.items[full]; ok {
			if now.After(it.exp) {
				delete(s.items, full)
				continue
			}
			return it.res, true
		}
	}
	return TurnRunResult{}, false
}

type detachedTurnWaiter struct {
	ch   chan TurnRunResult
	once sync.Once
}

func (w *detachedTurnWaiter) deliver(res TurnRunResult) {
	w.once.Do(func() {
		select {
		case w.ch <- res:
		default:
		}
	})
}

// ingest 路由表（RWMutex 保护，按 (sessionID, runnerID) 隔离代际）。
var (
	detachedRegistryMu       sync.RWMutex
	detachedRegistryBySess   = make(map[string]map[string]*detachedProxy)
	detachedRegistryStoreDir = make(map[string]string)
)

type detachedEmitItem struct {
	msgType string
	fields  map[string]any
}

type detachedProxy struct {
	deps RunnerDeps
	kind string

	mu         sync.Mutex
	cfg        SessionConfig
	runnerID   string
	pid        int
	procStart  int64
	stdinFile  *os.File
	alive      bool
	killed     bool
	killDone   bool
	waiters    map[string]*detachedTurnWaiter
	early      map[string]TurnRunResult
	earlyOrder []string
	resumeTurn *OutboxItem
	resumeDone bool

	stdinWriteMu        sync.Mutex
	ingestMu            sync.Mutex
	lastCommittedOffset uint64 // 仅 ingestMu 保护
	disposeMu           sync.Mutex

	stdinPath string
}

func detachedNewProxy(deps RunnerDeps, cfg SessionConfig, kind string) *detachedProxy {
	if kind == "" {
		if cfg.Executor == ExecutorClaudeCLI {
			kind = ExecutorClaudeCLI
		} else {
			kind = ExecutorNative
		}
	}
	storeDir := ""
	if deps.Store != nil {
		storeDir = deps.Store.Dir()
	}
	p := &detachedProxy{
		deps:       deps,
		kind:       kind,
		cfg:        cfg,
		waiters:    make(map[string]*detachedTurnWaiter),
		early:      make(map[string]TurnRunResult),
		stdinPath:  filepath.Join(storeDir, deps.SessionID+".stdin.log"),
		resumeTurn: deps.ResumeTurn,
	}
	return p
}

func (p *detachedProxy) emitFrame(msgType string, fields map[string]any) {
	if p.deps.Emit != nil {
		p.deps.Emit(msgType, fields)
		return
	}
	if p.deps.Bus != nil {
		_, _ = p.deps.Bus.Publish(msgType, fields)
	}
}

func (p *detachedProxy) registerRoute() {
	sid := p.deps.SessionID
	rid := p.currentRunnerID()
	detachedRegistryMu.Lock()
	defer detachedRegistryMu.Unlock()
	m := detachedRegistryBySess[sid]
	if m == nil {
		m = make(map[string]*detachedProxy)
		detachedRegistryBySess[sid] = m
	}
	m[rid] = p
	if p.deps.Store != nil {
		detachedRegistryStoreDir[sid] = p.deps.Store.Dir()
	} else {
		detachedRegistryStoreDir[sid] = filepath.Dir(p.stdinPath)
	}
}

func (p *detachedProxy) unregisterRoute() {
	sid := p.deps.SessionID
	rid := p.currentRunnerID()
	detachedRegistryMu.Lock()
	defer detachedRegistryMu.Unlock()
	m := detachedRegistryBySess[sid]
	if m == nil {
		return
	}
	// 仅当表里当前指向自己的指针才删除（防旧代 Dispose 误删新代注册项）。
	if cur, ok := m[rid]; ok && cur == p {
		delete(m, rid)
	}
}

func (p *detachedProxy) currentRunnerID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.runnerID
}

func (p *detachedProxy) currentBridgeURL() string {
	bu := strings.TrimRight(strings.TrimSpace(p.deps.BridgeURL), "/")
	if bu == "" {
		storeDir := filepath.Dir(p.stdinPath)
		if b, err := os.ReadFile(filepath.Join(storeDir, "bridge.url")); err == nil {
			bu = detachedNormURL(string(b))
		}
	}
	return bu
}

func (p *detachedProxy) initCommittedFloor() {
	p.lastCommittedOffset = 0
	if p.deps.Store != nil {
		if st, err := p.deps.Store.Load(); err == nil && st != nil {
			p.lastCommittedOffset = st.RunnerOffset
		}
	}
}

func (p *detachedProxy) Start(ctx context.Context) error {
	if p.deps.AttachMeta != nil {
		return p.startAttach(ctx)
	}
	return p.startSpawn(ctx)
}

func (p *detachedProxy) openStdinAppend() error {
	f, err := os.OpenFile(p.stdinPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	_ = f.Chmod(0600)
	p.mu.Lock()
	p.stdinFile = f
	p.mu.Unlock()
	return nil
}

func (p *detachedProxy) startSpawn(ctx context.Context) error {
	if p.deps.Store != nil {
		_ = p.deps.Store.DeleteRunnerMeta()
		_, _ = p.deps.Store.BridgeToken()
	}
	runnerID := cliNewUUID()
	storeDir := ""
	if p.deps.Store != nil {
		storeDir = p.deps.Store.Dir()
	}
	if storeDir == "" {
		return errors.New("detached proxy: store dir required")
	}
	if err := p.openStdinAppend(); err != nil {
		return fmt.Errorf("open stdin.log failed: %w", err)
	}

	tokenFile := ""
	if p.deps.Store != nil {
		tokenFile = p.deps.Store.BridgeTokenPath()
	}
	if tokenFile == "" {
		tokenFile = filepath.Join(storeDir, p.deps.SessionID+".bridge.token")
	}
	bridgeURL := strings.TrimRight(strings.TrimSpace(p.deps.BridgeURL), "/")
	args := []string{
		"rc-supervisor", "run",
		"--session", p.deps.SessionID,
		"--kind", p.kind,
		"--state-dir", storeDir,
		"--bridge-url", bridgeURL,
		"--runner-id", runnerID,
		"--token-file", tokenFile,
		"--bridge-discovery", filepath.Join(storeDir, "bridge.url"),
	}
	if cfgPath := strings.TrimSpace(os.Getenv("CLAUDE_GO_CONFIG")); cfgPath != "" {
		args = append(args, "--config", cfgPath)
	}

	outPath := filepath.Join(storeDir, p.deps.SessionID+".stdout.log")
	errPath := filepath.Join(storeDir, p.deps.SessionID+".stderr.log")
	outF, err := os.OpenFile(outPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer outF.Close()
	errF, err := os.OpenFile(errPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	defer errF.Close()
	_ = outF.Chmod(0600)
	_ = errF.Chmod(0600)

	var cmd *exec.Cmd
	if hook := supervisorSpawnHookForTest; hook != nil {
		cmd, err = hook(args, outF, errF)
	} else {
		binPath := strings.TrimSpace(p.deps.BinaryPath)
		if binPath == "" {
			binPath, err = os.Executable()
			if err != nil {
				return err
			}
		}
		if real, rerr := filepath.EvalSymlinks(binPath); rerr == nil && real != "" {
			binPath = real
		}
		cmd = exec.Command(binPath, args...)
	}
	if err != nil {
		return err
	}
	if cmd == nil {
		return errors.New("supervisor spawn returned nil cmd")
	}
	if cmd.SysProcAttr == nil {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	}
	if cmd.Stdin == nil {
		cmd.Stdin = nil
	}
	if cmd.Stdout == nil {
		cmd.Stdout = outF
	}
	if cmd.Stderr == nil {
		cmd.Stderr = errF
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start detached supervisor failed: %w", err)
	}
	// 父进程立即关闭日志句柄（子进程已持有 dup 后的 fd），防反复 spawn 累积 fd。
	_ = outF.Close()
	_ = errF.Close()
	go func(c *exec.Cmd) { _ = c.Wait() }(cmd)

	pid := cmd.Process.Pid
	startTicks := int64(0)
	for i := 0; i < 20; i++ {
		st, serr := detachedProcStat(pid)
		if serr == nil {
			startTicks = st
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	now := time.Now()
	meta := &RunnerMeta{
		Pid:              pid,
		RunnerID:         runnerID,
		Kind:             p.kind,
		StartedAt:        now,
		ProcessStartTime: startTicks,
		HeartbeatAt:      now,
		Config:           p.cfg,
	}
	if p.deps.Store != nil {
		if err := p.deps.Store.SaveRunnerMeta(meta); err != nil {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			return err
		}
	}

	p.mu.Lock()
	p.runnerID = runnerID
	p.pid = pid
	p.procStart = startTicks
	p.alive = true
	p.killed = false
	p.killDone = false
	p.mu.Unlock()

	p.initCommittedFloor()
	if p.deps.Store != nil {
		_, _ = p.deps.Store.Update(func(s *PersistedState) {
			s.RunnerID = runnerID
			s.Runner = RunnerInfo{
				Kind:     p.kind,
				Mode:     RunnerModeDetached,
				Alive:    true,
				Pid:      pid,
				RunnerID: runnerID,
			}
		})
	}
	p.registerRoute()
	return nil
}

func (p *detachedProxy) startAttach(ctx context.Context) error {
	meta := p.deps.AttachMeta
	if meta.Pid <= 0 {
		return errors.New("detach attach: invalid pid in runner meta")
	}
	startTicks, err := detachedProcStat(meta.Pid)
	if err != nil {
		return fmt.Errorf("detach attach: pid %d not alive: %w", meta.Pid, err)
	}
	if meta.ProcessStartTime > 0 && startTicks != meta.ProcessStartTime {
		return fmt.Errorf("detach attach: pid %d starttime mismatch (possible pid reuse)", meta.Pid)
	}
	runnerID := meta.RunnerID
	if runnerID == "" && p.deps.Store != nil {
		if st, lerr := p.deps.Store.Load(); lerr == nil && st != nil {
			runnerID = st.RunnerID
		}
	}
	if err := p.openStdinAppend(); err != nil {
		return err
	}
	p.mu.Lock()
	p.runnerID = runnerID
	p.pid = meta.Pid
	p.procStart = startTicks
	p.alive = true
	p.killed = false
	p.killDone = false
	p.mu.Unlock()

	p.initCommittedFloor()
	if p.deps.Store != nil {
		_, _ = p.deps.Store.Update(func(s *PersistedState) {
			s.Runner.Alive = true
			s.Runner.Pid = meta.Pid
			s.Runner.Mode = RunnerModeDetached
			s.Runner.Kind = p.kind
			if s.RunnerID == "" {
				s.RunnerID = runnerID
			}
			if s.Runner.RunnerID == "" {
				s.Runner.RunnerID = s.RunnerID
			}
		})
	}
	p.registerRoute()
	return nil
}

func detachedResultKeys(turnID, itemID string) []string {
	out := []string{}
	if strings.TrimSpace(turnID) != "" {
		out = append(out, "t:"+turnID)
	}
	if strings.TrimSpace(itemID) != "" {
		out = append(out, "i:"+itemID)
	}
	return out
}

func (p *detachedProxy) deliverResult(d detachedResultDelivery) {
	res := d.res
	switch res.Status {
	case "completed", "failed", "cancelled":
	case "interrupted":
		res.Status = "cancelled"
	default:
		if res.Status == "" {
			res.Status = "completed"
		} else {
			res.Status = "failed"
		}
	}
	if res.Status == "completed" && res.NumTurns < 1 {
		res.NumTurns = 1
	}
	keys := detachedResultKeys(d.turnID, d.itemID)
	if len(keys) == 0 {
		return
	}

	p.mu.Lock()
	var w *detachedTurnWaiter
	for _, k := range keys {
		if cand, ok := p.waiters[k]; ok {
			w = cand
			break
		}
	}
	if w != nil {
		// 清理所有指向该 waiter 的键，防重复投递。
		for k, cand := range p.waiters {
			if cand == w {
				delete(p.waiters, k)
			}
		}
		p.mu.Unlock()
		w.deliver(res)
		return
	}
	// 尚无 RunTurn waiter：存入 early（FIFO 上限 64）与包级早到结果缓存。
	primary := keys[0]
	if _, exists := p.early[primary]; !exists {
		p.earlyOrder = append(p.earlyOrder, primary)
	}
	p.early[primary] = res
	for len(p.earlyOrder) > 64 {
		victim := p.earlyOrder[0]
		p.earlyOrder = p.earlyOrder[1:]
		delete(p.early, victim)
	}
	p.mu.Unlock()

	detachedGlobalEarly.put(p.deps.SessionID, keys, res)
}

func (p *detachedProxy) popEarlyLocked(turnID, itemID string) (TurnRunResult, bool) {
	for _, k := range detachedResultKeys(turnID, itemID) {
		if r, ok := p.early[k]; ok {
			// 同一 turn 的 turnId/itemId 两个键都清掉，避免重复返回。
			for k2, v2 := range p.early {
				if v2 == r {
					delete(p.early, k2)
				}
			}
			return r, true
		}
	}
	return TurnRunResult{}, false
}

func (p *detachedProxy) writeCommandLine(m map[string]any) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	p.stdinWriteMu.Lock()
	defer p.stdinWriteMu.Unlock()
	p.mu.Lock()
	f := p.stdinFile
	p.mu.Unlock()
	if f == nil {
		return errors.New("stdin.log file closed")
	}
	// O_APPEND 单 fd 单次 Write 原子追加整行。
	n, err := f.Write(b)
	if err != nil {
		return err
	}
	if n != len(b) {
		return errors.New("short write to stdin.log")
	}
	return nil
}

func (p *detachedProxy) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}

	p.mu.Lock()
	// 1) 结果已先到达（本代 early 或包级全局缓存）→ 直接消费返回，不写 .stdin.log 也不调 hook。
	if res, ok := p.popEarlyLocked(item.TurnID, item.ItemID); ok {
		p.mu.Unlock()
		return res, nil
	}
	p.mu.Unlock()
	keys := detachedResultKeys(item.TurnID, item.ItemID)
	if res, ok := detachedGlobalEarly.pop(p.deps.SessionID, keys); ok {
		return res, nil
	}

	// 2) 判断是否匹配 attach 收养回合（一次性消费标记）。
	p.mu.Lock()
	isAdopt := false
	if !p.resumeDone && p.resumeTurn != nil {
		rt := p.resumeTurn
		if (rt.TurnID != "" && item.TurnID == rt.TurnID) || (rt.ItemID != "" && item.ItemID == rt.ItemID) {
			p.resumeDone = true
			isAdopt = true
		}
	}
	if p.killed {
		p.mu.Unlock()
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "detached supervisor killed"}, nil
	}

	w := &detachedTurnWaiter{ch: make(chan TurnRunResult, 1)}
	for _, k := range keys {
		p.waiters[k] = w
	}
	p.mu.Unlock()

	cleanupWaiter := func() {
		if w == nil {
			return
		}
		p.mu.Lock()
		for k, cand := range p.waiters {
			if cand == w {
				delete(p.waiters, k)
			}
		}
		p.mu.Unlock()
	}
	defer cleanupWaiter()

	if !isAdopt {
		// turn_start 契约：往 .stdin.log 写 turn 命令之前调 reserve hook（runId = "rc-run-"+item.ItemID）。
		if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
			fn("rc-run-" + item.ItemID)
		}
		cmd := map[string]any{
			"cmd":       "turn",
			"item":      item,
			"config":    p.currentConfig(),
			"bridgeUrl": p.currentBridgeURL(),
		}
		if p.deps.Store != nil {
			if st, err := p.deps.Store.Load(); err == nil && st != nil {
				cmd["ownerApp"] = st.OwnerApp
				cmd["ownerKey"] = st.OwnerKey
				if len(st.AllowRules) > 0 {
					cmd["allowRules"] = st.AllowRules
				}
			}
		}
		if err := p.writeCommandLine(cmd); err != nil {
			return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: cliSanitizeLogLine("write stdin.log failed: " + err.Error())}, nil
		}
	}

	ticker := time.NewTicker(3 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case res := <-w.ch:
			return res, nil
		case <-ctx.Done():
			if cancelReasonV1Enabled() {
				st, code, src, msg := termreason.ClassifyTurnEnd(ctx, ctx.Err(), nil)
				out := TurnRunResult{Status: st, NumTurns: 0}
				if out.Status == "" {
					out.Status = "cancelled"
				}
				if code != "" {
					out.CancelReason = string(code)
				}
				if src != "" {
					out.CancelSource = src
				}
				out.ErrText = msg
				if out.ErrText == "" {
					out.ErrText = ctx.Err().Error()
				}
				out.TimedOut = code == termreason.TurnTimeout || code == termreason.WallTimeout
				return out, nil
			}
			return TurnRunResult{Status: "cancelled", NumTurns: 0, ErrText: ctx.Err().Error()}, nil
		case <-ticker.C:
			p.mu.Lock()
			pid, pstart := p.pid, p.procStart
			p.mu.Unlock()
			if !detachedProcAlive(pid, pstart) {
				return TurnRunResult{Status: "failed", ErrText: "detached supervisor exited", NumTurns: 0}, nil
			}
		}
	}
}

func (p *detachedProxy) currentConfig() SessionConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.cfg
}

func (p *detachedProxy) wakeAllWaiters(res TurnRunResult) {
	p.mu.Lock()
	list := make([]*detachedTurnWaiter, 0, len(p.waiters))
	seen := make(map[*detachedTurnWaiter]bool, len(p.waiters))
	for _, w := range p.waiters {
		if !seen[w] {
			seen[w] = true
			list = append(list, w)
		}
	}
	p.waiters = make(map[string]*detachedTurnWaiter)
	p.mu.Unlock()
	for _, w := range list {
		w.deliver(res)
	}
}

func (p *detachedProxy) Interrupt(ctx context.Context, mode string) error {
	if mode == "" {
		mode = "interrupt"
	}
	if p.deps.Broker != nil {
		p.deps.Broker.CancelAll("interrupted", true)
	}
	return p.writeCommandLine(map[string]any{"cmd": "interrupt", "mode": mode})
}

// InterruptWithCause 实现 InterruptCauseRunner：把结构化取消原因经 stdin.log 透传给 detached supervisor。
func (p *detachedProxy) InterruptWithCause(ctx context.Context, cause *termreason.Cause) error {
	if !cancelReasonV1Enabled() || cause == nil {
		mode := "interrupt"
		return p.Interrupt(ctx, mode)
	}
	userInt := cause.Code == termreason.UserCancel
	msg := map[string]any{
		"cmd":    "interrupt",
		"mode":   "stop",
		"reason": string(cause.Code),
		"source": orDefaultStr(cause.Source, termreason.DefaultSource(cause.Code)),
	}
	if cause.Limit != "" {
		if sec, err := strconv.Atoi(strings.TrimSuffix(cause.Limit, "s")); err == nil && sec > 0 {
			msg["timeoutSec"] = sec
		}
	}
	if p.deps.Broker != nil {
		p.deps.Broker.CancelAll("interrupted", userInt)
	}
	return p.writeCommandLine(msg)
}

// SetBudgetLimits 热更新下发给 supervisor 的平铺预算上限。
func (p *detachedProxy) SetBudgetLimits(maxTurns, maxTokens int) {
	if maxTurns < 0 {
		maxTurns = 0
	}
	if maxTokens < 0 {
		maxTokens = 0
	}
	p.mu.Lock()
	p.cfg.MaxTurns = maxTurns
	p.cfg.MaxTokens = maxTokens
	p.mu.Unlock()
}

// SetBudgetContract 热更新下发给 supervisor 的默认预算契约。
func (p *detachedProxy) SetBudgetContract(b *budget.Contract) {
	p.mu.Lock()
	p.cfg.Budget = budget.SanitizeLegacyContract(b)
	p.mu.Unlock()
}

// SetToolConfig 热更新下发给 supervisor 的工具档位/白名单/角色名。
// 后续 turn 命令会携带 currentConfig，由 supervisor 侧 ensureSpec 同步到会话 Spec。
func (p *detachedProxy) SetToolConfig(toolProfile string, allowedTools *[]string, agentName string) {
	p.mu.Lock()
	p.cfg.ToolProfile = strings.TrimSpace(toolProfile)
	p.cfg.AllowedTools = cloneRCAllowedTools(allowedTools)
	p.cfg.AgentName = strings.TrimSpace(agentName)
	p.mu.Unlock()
}

func (p *detachedProxy) Inject(messageID, text string) bool {
	err := p.writeCommandLine(map[string]any{
		"cmd":       "inject",
		"messageId": messageID,
		"text":      text,
	})
	return err == nil
}

func (p *detachedProxy) SetPermissionMode(mode string) error {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return nil
	}
	p.mu.Lock()
	p.cfg.PermMode = mode
	p.mu.Unlock()
	_ = p.writeCommandLine(map[string]any{"cmd": "permMode", "mode": mode})
	return nil
}

func (p *detachedProxy) Dispose(ctx context.Context, kill bool) error {
	p.disposeMu.Lock()
	defer p.disposeMu.Unlock()

	if kill {
		// 先写 shutdown 命令再关 fd（若还没写过）。
		p.mu.Lock()
		alreadyKilled := p.killDone
		p.mu.Unlock()
		if !alreadyKilled {
			_ = p.writeCommandLine(map[string]any{"cmd": "shutdown"})
		}
	}

	p.stdinWriteMu.Lock()
	p.mu.Lock()
	f := p.stdinFile
	p.stdinFile = nil
	p.mu.Unlock()
	if f != nil {
		_ = f.Close()
	}
	p.stdinWriteMu.Unlock()

	p.unregisterRoute()

	if !kill {
		// detached 核心：绝不发信号、绝不写 shutdown、绝不删 runner.json。
		return nil
	}

	p.mu.Lock()
	if p.killDone {
		p.mu.Unlock()
		return nil
	}
	pid, pstart := p.pid, p.procStart
	p.mu.Unlock()

	// 先给 supervisor 最多 3s 自行退出。
	waitGone := func(budget time.Duration) bool {
		deadline := time.Now().Add(budget)
		for time.Now().Before(deadline) {
			if !detachedProcAlive(pid, pstart) {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return !detachedProcAlive(pid, pstart)
	}
	if !waitGone(3 * time.Second) {
		// 重新校验 /proc starttime（防 PID 复用误杀无关进程）后才 SIGTERM 进程组。
		if detachedProcAlive(pid, pstart) {
			_ = syscall.Kill(-pid, syscall.SIGTERM)
			_ = syscall.Kill(pid, syscall.SIGTERM)
			if !waitGone(2 * time.Second) {
				if detachedProcAlive(pid, pstart) {
					_ = syscall.Kill(-pid, syscall.SIGKILL)
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
		}
	}

	p.mu.Lock()
	p.alive = false
	p.killed = true
	p.killDone = true
	p.mu.Unlock()
	p.wakeAllWaiters(TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "detached supervisor exited"})

	if p.deps.Store != nil {
		_ = p.deps.Store.DeleteRunnerMeta()
		_, _ = p.deps.Store.Update(func(s *PersistedState) {
			s.Runner.Alive = false
		})
	}
	return nil
}

func (p *detachedProxy) Health() RunnerInfo {
	p.mu.Lock()
	kind, pid, rid := p.kind, p.pid, p.runnerID
	aliveFlag := p.alive && !p.killed
	pstart := p.procStart
	p.mu.Unlock()
	alive := aliveFlag && pid > 0 && detachedProcAlive(pid, pstart)
	return RunnerInfo{
		Kind:     kind,
		Mode:     RunnerModeDetached,
		Alive:    alive,
		Pid:      pid,
		RunnerID: rid,
	}
}

// ---------------------------------------------------------------------------
// Ingest 路由 handler（注册到 WP4 InternalServer / WP5 Manager）
// ---------------------------------------------------------------------------

func detachedParseResultFrame(m map[string]any) (TurnRunResult, detachedResultDelivery) {
	turnID, _ := m["turnId"].(string)
	itemID, _ := m["itemId"].(string)
	reply, _ := m["reply"].(string)
	errText, _ := m["error"].(string)
	status, _ := m["status"].(string)
	cancelReason, _ := m["cancelReason"].(string)
	cancelSource, _ := m["cancelSource"].(string)
	timedOut, _ := m["timedOut"].(bool)
	toolDigest, _ := m["toolDigest"].(string)
	res := TurnRunResult{
		Reply:        reply,
		NumTurns:     cliNumTurns(m["numTurns"]),
		Status:       status,
		ErrText:      errText,
		CancelReason: cancelReason,
		CancelSource: cancelSource,
		TimedOut:     timedOut,
		ToolCalls:    cliNumTurns(m["toolCalls"]),
		ToolDigest:   toolDigest,
	}
	switch res.Status {
	case "completed", "failed", "cancelled":
	case "interrupted":
		res.Status = "cancelled"
	default:
		if res.Status == "" {
			res.Status = "completed"
		} else {
			res.Status = "failed"
		}
	}
	if res.Status == "completed" && res.NumTurns < 1 {
		res.NumTurns = 1
	}
	return res, detachedResultDelivery{turnID: turnID, itemID: itemID, res: res}
}

func detachedHandleIngest(ctx context.Context, sessionID string, req BridgeIngestReq) (BridgeIngestResp, bool) {
	sid := strings.TrimSpace(sessionID)
	if sid == "" {
		sid = strings.TrimSpace(req.SessionID)
	}

	detachedRegistryMu.RLock()
	genMap := detachedRegistryBySess[sid]
	var proxy *detachedProxy
	if genMap != nil {
		if req.RunnerID != "" {
			proxy = genMap[req.RunnerID]
		} else if len(genMap) == 1 {
			for _, p := range genMap {
				proxy = p
			}
		}
	}
	activeCount := len(genMap)
	storeDir := detachedRegistryStoreDir[sid]
	detachedRegistryMu.RUnlock()

	// 1) 精确匹配到当前活跃 proxy。
	if proxy != nil {
		return proxy.handleIngest(ctx, req)
	}

	// 2) 该 sid 有活跃 proxy 但 req.RunnerID 不匹配 → 旧代 runner 晚到帧，直接丢弃绝不漏给 WP5。
	if activeCount > 0 {
		return BridgeIngestResp{OK: false, Dropped: len(req.Frames), CommittedOffset: 0}, true
	}

	// 3) 该 sid 当前无注册 proxy（重启 attach 窗口 / Handoff / Dispose 后）：
	//    校验 req.RunnerID 与 state.json 的 runnerId；处理 __rc_ 控制帧，正常帧 handled=false 交 WP5 兜底。
	if storeDir != "" {
		if st, err := detachedLoadSessionStateFile(storeDir, sid); err == nil && st != nil {
			stateRID := st.RunnerID
			if stateRID == "" {
				stateRID = st.Runner.RunnerID
			}
			if req.RunnerID != "" && stateRID != "" && req.RunnerID != stateRID {
				return BridgeIngestResp{OK: true, Dropped: len(req.Frames), CommittedOffset: req.Offset}, true
			}
		}
	}

	hasNormal := false
	for _, raw := range req.Frames {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			continue
		}
		typ, _ := m["type"].(string)
		if strings.HasPrefix(typ, "__rc_") {
			if typ == "__rc_turn_result" {
				_, d := detachedParseResultFrame(m)
				detachedGlobalEarly.put(sid, detachedResultKeys(d.turnID, d.itemID), d.res)
			}
			continue
		}
		hasNormal = true
	}

	if hasNormal {
		// 纯正常批或混合批：__rc_turn_result 已在上面写入全局缓存；
		// 交 WP5 Manager 走自己的 RunnerID 校验、普通帧 Bus.Publish、__rc_*/生命周期帧过滤与 offset 去重。
		return BridgeIngestResp{OK: true, CommittedOffset: req.Offset}, false
	}
	// 纯控制帧批：__rc_turn_result 已缓存，无需交 Manager（其兜底不消费控制帧）。
	return BridgeIngestResp{OK: true, CommittedOffset: req.Offset}, true
}

// handleIngest 串行化整批处理：查重 → emit → Store.Update → 解锁。
func (p *detachedProxy) handleIngest(ctx context.Context, req BridgeIngestReq) (BridgeIngestResp, bool) {
	p.ingestMu.Lock()
	defer p.ingestMu.Unlock()

	floor := p.lastCommittedOffset

	if req.Exited {
		p.mu.Lock()
		p.alive = false
		pid := p.pid
		p.mu.Unlock()
		p.wakeAllWaiters(TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "supervisor exited"})
		if p.deps.Store != nil {
			_, _ = p.deps.Store.Update(func(s *PersistedState) {
				s.Runner.Alive = false
			})
		}
		_ = pid
		// Exited 批次若同时带有终帧，下面不重复处理。
		return BridgeIngestResp{OK: true, CommittedOffset: floor}, true
	}

	if req.Offset != 0 && req.Offset <= floor {
		// 重复批次：直接 ack，绝不重复 emit。
		return BridgeIngestResp{OK: true, CommittedOffset: floor}, true
	}

	var (
		emits      []detachedEmitItem
		results    []detachedResultDelivery
		taskFrames []detachedEmitItem
		dropped    int
	)
	for _, raw := range req.Frames {
		var m map[string]any
		if err := json.Unmarshal(raw, &m); err != nil {
			dropped++
			continue
		}
		typ, _ := m["type"].(string)
		switch {
		case typ == "__rc_turn_result":
			_, d := detachedParseResultFrame(m)
			results = append(results, d)
		case strings.HasPrefix(typ, "__rc_"):
			// __rc_ready 等内部控制帧吞掉，绝不 emit/Bus。
			continue
		case typ == MsgTurnStart || typ == MsgTurnQueued || typ == MsgAssistantMessage || typ == MsgTurnDone:
			dropped++
			continue
		case typ == "":
			dropped++
			continue
		default:
			fields := make(map[string]any, len(m))
			for k, v := range m {
				if k != "type" {
					fields[k] = v
				}
			}
			emits = append(emits, detachedEmitItem{msgType: typ, fields: fields})
			if isTaskFrameType(typ) {
				taskFrames = append(taskFrames, detachedEmitItem{msgType: typ, fields: fields})
			}
		}
	}

	// 不持 proxy.mu / 全局锁调 Emit（Emit 会走 Bus.Publish 落 NDJSON）。
	for _, e := range emits {
		p.emitFrame(e.msgType, e.fields)
	}
	for _, d := range results {
		p.deliverResult(d)
	}

	newFloor := floor
	if req.Offset > newFloor {
		newFloor = req.Offset
	}
	p.lastCommittedOffset = newFloor

	p.mu.Lock()
	aliveNow := p.alive && !p.killed
	p.mu.Unlock()
	if p.deps.Store != nil {
		nowMs := time.Now().UnixMilli()
		if _, err := p.deps.Store.Update(func(s *PersistedState) {
			if req.Offset > s.RunnerOffset {
				s.RunnerOffset = req.Offset
			}
			if req.StdinOffset > s.RunnerStdinOffset {
				s.RunnerStdinOffset = req.StdinOffset
			}
			s.Runner.Pid = p.pid
			s.Runner.Alive = aliveNow
			for _, tf := range taskFrames {
				ApplyTaskFrameToState(s, tf.msgType, tf.fields, nowMs)
			}
		}); err != nil {
			if p.deps.Logf != nil {
				p.deps.Logf("remotecontrol: detached ingest persist RunnerOffset failed: %v", err)
			}
		}
	}

	return BridgeIngestResp{OK: true, CommittedOffset: newFloor, Dropped: dropped}, true
}
