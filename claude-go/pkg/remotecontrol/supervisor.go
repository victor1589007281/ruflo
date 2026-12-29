package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// supervisor.go — detached supervisor 子进程主循环（--session/--kind/--state-dir/...）。
// 本文件所有代码严禁调用 os.Exit，stdout 保持干净（日志写 stderr 或 <sid>.stderr.log）。

// supervisorSpawnHookForTest 测试注入钩子（默认 nil 走真实 exec.Command）。参数与真实 spawn 完全一致。
var supervisorSpawnHookForTest func(args []string, stdout, stderr *os.File) (*exec.Cmd, error)

type supervisorOpts struct {
	sessionID       string
	kind            string
	stateDir        string
	bridgeURL       string
	runnerID        string
	tokenFile       string
	bridgeDiscovery string
	configPath      string
	// 测试注入点（RunSupervisorCLI 默认不填）：
	claudeBinPath    string
	claudeExtraArgs  []string
	nativeClient     *api.Client
	nativeClientFact func(baseURL, apiKey, model string) *api.Client
}

type supervisorCursor struct {
	SessionID     string `json:"sessionId"`
	RunnerID      string `json:"runnerId"`
	StdinOffset   uint64 `json:"stdinOffset"`
	LastBatchSeq  uint64 `json:"lastBatchSeq"`
	AckedBatchSeq uint64 `json:"ackedBatchSeq"`
}

type supervisorLastResultFile struct {
	TurnID string        `json:"turnId"`
	ItemID string        `json:"itemId"`
	Result TurnRunResult `json:"result"`
	At     time.Time     `json:"at"`
}

type supervisorCommand struct {
	Cmd        string         `json:"cmd"`
	Item       *OutboxItem    `json:"item,omitempty"`
	Config     *SessionConfig `json:"config,omitempty"`
	OwnerApp   string         `json:"ownerApp,omitempty"`
	OwnerKey   string         `json:"ownerKey,omitempty"`
	BridgeURL  string         `json:"bridgeUrl,omitempty"`
	Mode       string         `json:"mode,omitempty"`
	MessageID  string         `json:"messageId,omitempty"`
	Text       string         `json:"text,omitempty"`
	AllowRules []AllowRule    `json:"allowRules,omitempty"`
	Reason     string         `json:"reason,omitempty"`
	Source     string         `json:"source,omitempty"`
	TimeoutSec int            `json:"timeoutSec,omitempty"`
}

type supervisorTurnJob struct {
	item       OutboxItem
	cfg        SessionConfig
	ownerApp   string
	ownerKey   string
	bridgeURL  string
	allowRules []AllowRule
}

type supervisorRecentResult struct {
	frame map[string]any
}

type supervisorRuntime struct {
	opts   supervisorOpts
	ctx    context.Context
	cancel context.CancelFunc

	mu            sync.Mutex
	bridgeURL     string
	permMode      string
	stdinOffset   uint64
	lastBatchSeq  uint64
	ackedBatchSeq uint64
	queuedOrRun   map[string]bool
	recent        map[string]supervisorRecentResult
	recentOrder   []string
	activeCancel  context.CancelCauseFunc
	activeItemID  string
	activeTurnID  string
	nextTurnSeq   uint64

	cursorPath string
	queuePath  string
	tokenPath  string

	stdinFile *os.File
	auditFile *os.File
	auditMu   sync.Mutex

	queueMu        sync.Mutex
	pendingBatches []BridgeIngestReq

	frameMu    sync.Mutex
	frameBuf   []map[string]any
	wakeIngest chan struct{}

	turnMu    sync.Mutex
	turnQueue []supervisorTurnJob
	turnWake  chan struct{}

	shutdownCh chan struct{}
	shutOnce   sync.Once

	client *http.Client
	cs     *cliSession
	nh     *detachedNativeHost

	lastErrLogMu  sync.Mutex
	lastErrLogAt  time.Time
	lastErrLogMsg string
}

func RunSupervisorCLI(args []string) int {
	// 兼容 ["run", "--session", ...]、["--session", ...]、["rc-supervisor", "run", ...]。
	for len(args) > 0 && (args[0] == "run" || args[0] == "rc-supervisor") {
		args = args[1:]
	}
	fs := flag.NewFlagSet("rc-supervisor", flag.ContinueOnError)
	fs.SetOutput(io.Discard)

	var (
		sessionID  = fs.String("session", "", "session id")
		kind       = fs.String("kind", "native", "native or claude-cli")
		stateDir   = fs.String("state-dir", "", "state store dir")
		bridgeURL  = fs.String("bridge-url", "", "initial bridge base url")
		runnerID   = fs.String("runner-id", "", "runner generation id")
		tokenFile  = fs.String("token-file", "", "bridge token file path")
		discovery  = fs.String("bridge-discovery", "", "bridge.url discovery file")
		configPath = fs.String("config", os.Getenv("CLAUDE_GO_CONFIG"), "claude-go json config path")
	)
	if err := fs.Parse(args); err != nil {
		fmt.Fprintln(os.Stderr, "rc-supervisor: flag parse error")
		return 2
	}
	if strings.TrimSpace(*sessionID) == "" || strings.TrimSpace(*stateDir) == "" || strings.TrimSpace(*runnerID) == "" {
		fmt.Fprintln(os.Stderr, "rc-supervisor: --session, --state-dir and --runner-id are required")
		return 2
	}
	k := strings.TrimSpace(*kind)
	if k == "" {
		k = "native"
	}
	if k != "native" && k != "claude-cli" {
		fmt.Fprintln(os.Stderr, "rc-supervisor: invalid --kind (must be native or claude-cli)")
		return 2
	}
	stDir := filepath.Clean(*stateDir)
	sid := strings.TrimSpace(*sessionID)
	tf := strings.TrimSpace(*tokenFile)
	if tf == "" {
		tf = filepath.Join(stDir, sid+".bridge.token")
	}
	bd := strings.TrimSpace(*discovery)
	if bd == "" {
		bd = filepath.Join(stDir, "bridge.url")
	}
	opts := supervisorOpts{
		sessionID:       sid,
		kind:            k,
		stateDir:        stDir,
		bridgeURL:       detachedNormURL(*bridgeURL),
		runnerID:        strings.TrimSpace(*runnerID),
		tokenFile:       tf,
		bridgeDiscovery: bd,
		configPath:      strings.TrimSpace(*configPath),
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return supervisorRun(ctx, opts)
}

func supervisorLogf(format string, args ...any) {
	msg := fmt.Sprintf(format, args...)
	msg = cliSanitizeLogLine(msg)
	fmt.Fprintln(os.Stderr, msg)
}

func (r *supervisorRuntime) logErrRateLimited(errKey, msg string) {
	r.lastErrLogMu.Lock()
	defer r.lastErrLogMu.Unlock()
	now := time.Now()
	if now.Sub(r.lastErrLogAt) < 5*time.Second || (errKey != "" && errKey == r.lastErrLogMsg && now.Sub(r.lastErrLogAt) < 30*time.Second) {
		if now.Sub(r.lastErrLogAt) < 5*time.Second {
			return
		}
	}
	r.lastErrLogAt = now
	r.lastErrLogMsg = errKey
	supervisorLogf("rc-supervisor(%s): %s", r.opts.sessionID, msg)
}

func supervisorRun(parentCtx context.Context, opts supervisorOpts) int {
	if strings.TrimSpace(opts.sessionID) == "" || strings.TrimSpace(opts.stateDir) == "" {
		supervisorLogf("rc-supervisor: session and state-dir required")
		return 2
	}
	if opts.runnerID == "" {
		opts.runnerID = cliNewUUID()
	}
	if opts.kind == "" {
		opts.kind = "native"
	}
	opts.bridgeURL = detachedNormURL(opts.bridgeURL)
	if opts.tokenFile == "" {
		opts.tokenFile = filepath.Join(opts.stateDir, opts.sessionID+".bridge.token")
	}
	if opts.bridgeDiscovery == "" {
		opts.bridgeDiscovery = filepath.Join(opts.stateDir, "bridge.url")
	}
	if err := os.MkdirAll(opts.stateDir, 0700); err != nil {
		supervisorLogf("rc-supervisor: mkdir state dir failed: %v", err)
		return 1
	}

	ctx, cancel := context.WithCancel(parentCtx)
	defer cancel()
	rt := &supervisorRuntime{
		opts:        opts,
		ctx:         ctx,
		cancel:      cancel,
		bridgeURL:   opts.bridgeURL,
		queuedOrRun: make(map[string]bool),
		recent:      make(map[string]supervisorRecentResult),
		cursorPath:  filepath.Join(opts.stateDir, opts.sessionID+".supervisor.json"),
		queuePath:   filepath.Join(opts.stateDir, opts.sessionID+".ingest-queue.json"),
		tokenPath:   opts.tokenFile,
		wakeIngest:  make(chan struct{}, 1),
		turnWake:    make(chan struct{}, 1),
		shutdownCh:  make(chan struct{}, 1),
		client:      &http.Client{Timeout: 10 * time.Second},
	}
	if opts.configPath != "" {
		// 透传给 native host
	}
	// 初始化游标/队列/turn worker 共享状态。
	if code := rt.loadInitialState(); code != 0 {
		return code
	}

	// 打开 .stdin.log（不截断），seek 到持久化 stdinOffset。
	stdinPath := filepath.Join(opts.stateDir, opts.sessionID+".stdin.log")
	f, err := os.OpenFile(stdinPath, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		supervisorLogf("rc-supervisor: open stdin.log failed: %v", err)
		return 1
	}
	rt.stdinFile = f
	if _, err := f.Seek(int64(rt.stdinOffset), io.SeekStart); err != nil {
		_ = f.Close()
		supervisorLogf("rc-supervisor: seek stdin.log failed: %v", err)
		return 1
	}

	// 审计 stdout 日志（0600 O_APPEND）：只落原始子进程行，绝不写 token。
	auditPath := filepath.Join(opts.stateDir, opts.sessionID+".stdout.log")
	af, aerr := os.OpenFile(auditPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if aerr == nil {
		rt.auditFile = af
	}

	if opts.kind == "claude-cli" {
		permMode := "default"
		if st, err := detachedLoadSessionStateFile(opts.stateDir, opts.sessionID); err == nil && st != nil {
			if st.Config.PermMode != "" {
				permMode = st.Config.PermMode
			}
		}
		rt.mu.Lock()
		rt.permMode = permMode
		rt.mu.Unlock()
		cs := cliNewSession(cliSessionOpts{
			sessionID: opts.sessionID,
			storeDir:  opts.stateDir,
			cfg: SessionConfig{
				PermMode: permMode,
			},
			binPath:    opts.claudeBinPath,
			mcpBinPath: "",
			tokenFile:  opts.tokenFile,
			bridgeURL:  opts.bridgeURL,
			extraArgs:  opts.claudeExtraArgs,
			rawLine:    rt.auditRawLine,
			stderrOut:  io.Discard, // 进程 stderr 已由 OS fd 重定向到 <sid>.stderr.log
			emit:       rt.emitFrame,
			logf:       func(format string, args ...any) { supervisorLogf(format, args...) },
		})
		rt.cs = cs
	} else {
		nh := detachedNewNativeHost(detachedNativeHostOpts{
			sessionID:     opts.sessionID,
			stateDir:      opts.stateDir,
			configPath:    opts.configPath,
			client:        opts.nativeClient,
			clientFactory: opts.nativeClientFact,
			logf:          func(format string, args ...any) { supervisorLogf(format, args...) },
		})
		rt.nh = nh
	}

	rt.recoverLastResult()

	var wg sync.WaitGroup
	wg.Add(4)
	go func() { defer wg.Done(); rt.stdinTailLoop() }()
	go func() { defer wg.Done(); rt.turnWorkerLoop() }()
	go func() { defer wg.Done(); rt.ingestLoop() }()
	go func() { defer wg.Done(); rt.frameTickerLoop() }()

	// 首次发一个 __rc_ready（proxy/ingest handler 吞掉，不污染 Bus）。
	rt.enqueueControlBatch(map[string]any{
		"type":      "__rc_ready",
		"sessionId": opts.sessionID,
		"runnerId":  opts.runnerID,
		"pid":       os.Getpid(),
	})

	select {
	case <-ctx.Done():
	case <-rt.shutdownCh:
	}
	cancel()

	// 停掉所有循环后做引擎清理，最后 flush 剩余 ingest 队列（<=3s）。
	cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 6*time.Second)
	if rt.cs != nil {
		_ = rt.cs.Dispose(cleanupCtx, true)
	}
	if rt.nh != nil {
		rt.nh.Dispose(cleanupCtx)
	}
	cleanupCancel()

	wg.Wait()

	rt.flushRemainingIngest(3 * time.Second)
	rt.mu.Lock()
	rt.persistCursorLocked()
	rt.mu.Unlock()
	rt.persistQueue()

	if rt.stdinFile != nil {
		_ = rt.stdinFile.Close()
	}
	if rt.auditFile != nil {
		_ = rt.auditFile.Close()
	}
	return 0
}

func (r *supervisorRuntime) loadInitialState() int {
	var cur supervisorCursor
	if b, err := os.ReadFile(r.cursorPath); err == nil {
		_ = json.Unmarshal(b, &cur)
	}
	var stateRunnerOffset uint64
	if st, err := detachedLoadSessionStateFile(r.opts.stateDir, r.opts.sessionID); err == nil && st != nil {
		stateRunnerOffset = st.RunnerOffset
	}

	var batches []BridgeIngestReq
	if b, err := os.ReadFile(r.queuePath); err == nil {
		_ = json.Unmarshal(b, &batches)
	}
	maxPending := uint64(0)
	for _, b := range batches {
		if b.Offset > maxPending {
			maxPending = b.Offset
		}
	}
	lastSeq := cur.LastBatchSeq
	if stateRunnerOffset > lastSeq {
		lastSeq = stateRunnerOffset
	}
	if maxPending > lastSeq {
		lastSeq = maxPending
	}
	if cur.AckedBatchSeq > lastSeq {
		lastSeq = cur.AckedBatchSeq
	}
	acked := cur.AckedBatchSeq
	if stateRunnerOffset > acked && stateRunnerOffset <= lastSeq {
		// serve 已确认过的水位（恢复重启后不用把已提交水位当未确认，但队列里保留的未 ack 批次会重发）。
	}

	r.mu.Lock()
	r.stdinOffset = cur.StdinOffset
	r.lastBatchSeq = lastSeq
	r.ackedBatchSeq = acked
	r.mu.Unlock()
	// 重启后的新代 supervisor 重发上一代遗留的未 ack 批次时，Stamp 当前 runnerID/pid/kind，
	// 否则 serve 端按 runnerID 路由会把它们当旧代帧丢弃，导致队首永久阻塞。
	// Offset（batchSeq）保持原值不变，serve 端仍按 RunnerOffset 幂等去重。
	for i := range batches {
		batches[i].RunnerID = r.opts.runnerID
		batches[i].SessionID = r.opts.sessionID
		batches[i].Kind = r.opts.kind
		batches[i].Pid = os.Getpid()
	}
	r.pendingBatches = batches
	return 0
}

func (r *supervisorRuntime) persistCursorLocked() {
	cur := supervisorCursor{
		SessionID:     r.opts.sessionID,
		RunnerID:      r.opts.runnerID,
		StdinOffset:   r.stdinOffset,
		LastBatchSeq:  r.lastBatchSeq,
		AckedBatchSeq: r.ackedBatchSeq,
	}
	if b, err := json.Marshal(cur); err == nil {
		_ = cliWriteAtomic0600(r.cursorPath, b)
	}
}

func (r *supervisorRuntime) persistQueue() {
	r.queueMu.Lock()
	defer r.queueMu.Unlock()
	r.persistQueueLocked()
}

func (r *supervisorRuntime) persistQueueLocked() {
	list := r.pendingBatches
	if list == nil {
		list = []BridgeIngestReq{}
	}
	if b, err := json.Marshal(list); err == nil {
		_ = cliWriteAtomic0600(r.queuePath, b)
	}
}

func (r *supervisorRuntime) auditRawLine(line []byte) {
	r.auditMu.Lock()
	defer r.auditMu.Unlock()
	if r.auditFile == nil {
		return
	}
	b := append(append([]byte(nil), line...), '\n')
	_, _ = r.auditFile.Write(b)
}

func (r *supervisorRuntime) currentBridgeURL() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bridgeURL
}

func (r *supervisorRuntime) getToken() string {
	b, err := os.ReadFile(r.tokenPath)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func (r *supervisorRuntime) updateBridgeURL(url string) {
	url = detachedNormURL(url)
	if url == "" {
		return
	}
	r.mu.Lock()
	changed := r.bridgeURL != url
	r.bridgeURL = url
	r.mu.Unlock()
	if changed {
		if r.cs != nil {
			r.cs.setBridgeURL(url)
		}
		supervisorLogf("rc-supervisor(%s): bridge url updated to %s", r.opts.sessionID, url)
	}
}

// rediscoverBridgeURL 读取 --bridge-discovery 文件（纯 URL 文本；兼容误写 JSON 字符串的情况）。
func (r *supervisorRuntime) rediscoverBridgeURL() {
	b, err := os.ReadFile(r.opts.bridgeDiscovery)
	if err != nil {
		return
	}
	s := strings.TrimSpace(string(b))
	if strings.HasPrefix(s, "{") {
		var obj map[string]any
		if json.Unmarshal([]byte(s), &obj) == nil {
			for _, k := range []string{"bridgeUrl", "url", "bridge_url"} {
				if v, ok := obj[k].(string); ok && strings.TrimSpace(v) != "" {
					s = v
					break
				}
			}
		}
	}
	s = strings.Trim(s, `"'`)
	if s != "" {
		r.updateBridgeURL(s)
	}
}

func (r *supervisorRuntime) nextBatchSeq() uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.lastBatchSeq++
	return r.lastBatchSeq
}

func (r *supervisorRuntime) emitFrame(msgType string, fields map[string]any) {
	m := make(map[string]any, len(fields)+1)
	for k, v := range fields {
		m[k] = v
	}
	m["type"] = msgType
	if t, ok := m["type"]; !ok || t == "" {
		return
	}
	// 严格只上报过程帧（TurnController 独占其它帧）。
	switch msgType {
	case MsgTextDelta, MsgThinkingDelta, MsgToolStart, MsgToolDone, MsgActivity,
		MsgTaskStarted, MsgTaskProgress, MsgTaskNotification:
	default:
		return
	}
	r.frameMu.Lock()
	r.frameBuf = append(r.frameBuf, m)
	n := len(r.frameBuf)
	r.frameMu.Unlock()
	if n >= 32 {
		select {
		case r.wakeIngest <- struct{}{}:
		default:
		}
	}
}

func (r *supervisorRuntime) flushFrameBuf() {
	r.frameMu.Lock()
	if len(r.frameBuf) == 0 {
		r.frameMu.Unlock()
		return
	}
	frames := r.frameBuf
	r.frameBuf = nil
	r.frameMu.Unlock()

	for start := 0; start < len(frames); start += 32 {
		end := start + 32
		if end > len(frames) {
			end = len(frames)
		}
		r.enqueueRawFrames(frames[start:end])
	}
}

func (r *supervisorRuntime) enqueueRawFrames(frames []map[string]any) {
	if len(frames) == 0 {
		return
	}
	raws := make([]json.RawMessage, 0, len(frames))
	for _, f := range frames {
		b, err := json.Marshal(f)
		if err != nil {
			continue
		}
		raws = append(raws, json.RawMessage(b))
	}
	if len(raws) == 0 {
		return
	}
	offset := r.nextBatchSeq()
	r.mu.Lock()
	stdinOff := r.stdinOffset
	r.mu.Unlock()

	batch := BridgeIngestReq{
		SessionID:   r.opts.sessionID,
		RunnerID:    r.opts.runnerID,
		Kind:        r.opts.kind,
		Frames:      raws,
		Offset:      offset,
		StdinOffset: stdinOff,
		Pid:         os.Getpid(),
		Alive:       true,
	}
	r.queueMu.Lock()
	r.pendingBatches = append(r.pendingBatches, batch)
	r.persistQueueLocked()
	r.queueMu.Unlock()
}

func (r *supervisorRuntime) enqueueControlBatch(frame map[string]any) {
	if frame == nil {
		return
	}
	r.enqueueRawFrames([]map[string]any{frame})
	select {
	case r.wakeIngest <- struct{}{}:
	default:
	}
}

func (r *supervisorRuntime) frameTickerLoop() {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
			r.flushFrameBuf()
		}
	}
}

// stdinTailLoop 每 50ms tail <sid>.stdin.log，按字节精确推进 stdinOffset，残行留到下次。
func (r *supervisorRuntime) stdinTailLoop() {
	var residual []byte
	buf := make([]byte, 64*1024)
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-t.C:
		}
		for {
			n, err := r.stdinFile.Read(buf)
			if n > 0 {
				residual = append(residual, buf[:n]...)
			}
			if err != nil {
				break
			}
			if n < len(buf) {
				break
			}
		}
		changed := false
		for {
			idx := bytes.IndexByte(residual, '\n')
			if idx < 0 {
				break
			}
			lineBytes := residual[:idx+1]
			consumed := len(lineBytes)
			trimmed := bytes.TrimSpace(lineBytes)
			residual = residual[consumed:]
			if len(trimmed) > 0 {
				var cmd supervisorCommand
				if jerr := json.Unmarshal(trimmed, &cmd); jerr == nil {
					r.dispatchCommand(cmd)
				} else {
					supervisorLogf("rc-supervisor(%s): skip invalid stdin.log line", r.opts.sessionID)
				}
			}
			r.mu.Lock()
			r.stdinOffset += uint64(consumed)
			r.mu.Unlock()
			changed = true
		}
		if changed {
			r.mu.Lock()
			r.persistCursorLocked()
			r.mu.Unlock()
		}
	}
}

func (r *supervisorRuntime) dispatchCommand(cmd supervisorCommand) {
	switch cmd.Cmd {
	case "turn":
		if cmd.Item == nil {
			return
		}
		r.handleTurnCommand(cmd)
	case "interrupt":
		rawReason := strings.TrimSpace(cmd.Reason)
		if rawReason == "" {
			rawReason = string(termreason.UserCancel)
		}
		code := termreason.UserCancel
		if termreason.IsValidCode(rawReason) {
			code = termreason.Code(rawReason)
		}
		source := strings.TrimSpace(cmd.Source)
		if source == "" {
			source = termreason.DefaultSource(code)
		}
		limit := ""
		if cmd.TimeoutSec > 0 && (code == termreason.TurnTimeout || code == termreason.WallTimeout) {
			limit = fmt.Sprintf("%ds", cmd.TimeoutSec)
		}
		cause := &termreason.Cause{Code: code, Source: source, Limit: limit}
		r.mu.Lock()
		cancel := r.activeCancel
		r.mu.Unlock()
		if cancel != nil {
			cancel(cause)
		}
		mode := cmd.Mode
		if mode == "" {
			mode = "stop"
		}
		if r.cs != nil {
			go func(m string) { _ = r.cs.Interrupt(context.Background(), m) }(mode)
		}
		if r.nh != nil {
			_ = r.nh.InterruptWithCause(context.Background(), cause)
		}
	case "inject":
		if r.cs != nil {
			r.cs.Inject(cmd.MessageID, cmd.Text)
		}
		if r.nh != nil {
			r.nh.Inject(cmd.MessageID, cmd.Text)
		}
	case "permMode":
		mode := strings.TrimSpace(cmd.Mode)
		if mode == "" {
			return
		}
		r.mu.Lock()
		r.permMode = mode
		r.mu.Unlock()
		if r.cs != nil {
			go func(m string) { _ = r.cs.SetPermissionMode(m) }(mode)
		}
	case "shutdown":
		r.shutOnce.Do(func() {
			close(r.shutdownCh)
		})
	}
}

func supervisorTurnKeys(item OutboxItem) (string, string) {
	tk := ""
	ik := ""
	if strings.TrimSpace(item.TurnID) != "" {
		tk = "t:" + item.TurnID
	}
	if strings.TrimSpace(item.ItemID) != "" {
		ik = "i:" + item.ItemID
	}
	return tk, ik
}

func (r *supervisorRuntime) handleTurnCommand(cmd supervisorCommand) {
	item := *cmd.Item
	if cmd.BridgeURL != "" {
		r.updateBridgeURL(cmd.BridgeURL)
	}
	cfg := SessionConfig{}
	r.mu.Lock()
	if r.permMode != "" {
		cfg.PermMode = r.permMode
	}
	r.mu.Unlock()
	if cmd.Config != nil {
		cfg = *cmd.Config
	}
	if cfg.PermMode == "" {
		r.mu.Lock()
		cfg.PermMode = r.permMode
		r.mu.Unlock()
	}
	tk, ik := supervisorTurnKeys(item)

	r.mu.Lock()
	alreadyQueued := (tk != "" && r.queuedOrRun[tk]) || (ik != "" && r.queuedOrRun[ik])
	if alreadyQueued {
		r.mu.Unlock()
		return
	}
	var cached map[string]any
	for _, k := range []string{tk, ik} {
		if k == "" {
			continue
		}
		if rec, ok := r.recent[k]; ok {
			cached = rec.frame
			break
		}
	}
	if cached != nil {
		r.mu.Unlock()
		// 该 turnId 已完成：直接把缓存的 __rc_turn_result 再排入 ingest 队列（serve 重发安全）。
		r.enqueueControlBatch(cached)
		return
	}
	if tk != "" {
		r.queuedOrRun[tk] = true
	}
	if ik != "" {
		r.queuedOrRun[ik] = true
	}
	allowRules := cmd.AllowRules
	if allowRules == nil {
		if st, err := detachedLoadSessionStateFile(r.opts.stateDir, r.opts.sessionID); err == nil && st != nil {
			allowRules = st.AllowRules
		}
	}
	job := supervisorTurnJob{
		item:       item,
		cfg:        cfg,
		ownerApp:   cmd.OwnerApp,
		ownerKey:   cmd.OwnerKey,
		bridgeURL:  cmd.BridgeURL,
		allowRules: allowRules,
	}
	r.mu.Unlock()

	r.turnMu.Lock()
	r.turnQueue = append(r.turnQueue, job)
	r.turnMu.Unlock()
	select {
	case r.turnWake <- struct{}{}:
	default:
	}
}

func (r *supervisorRuntime) turnWorkerLoop() {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.turnWake:
		case <-t.C:
		}
		for {
			r.turnMu.Lock()
			if len(r.turnQueue) == 0 {
				r.turnMu.Unlock()
				break
			}
			job := r.turnQueue[0]
			r.turnQueue[0] = supervisorTurnJob{}
			r.turnQueue = r.turnQueue[1:]
			r.turnMu.Unlock()

			r.executeTurn(job)
			if r.ctx.Err() != nil {
				return
			}
		}
	}
}

func (r *supervisorRuntime) executeTurn(job supervisorTurnJob) {
	turnCtx, turnCancel := context.WithCancelCause(r.ctx)
	r.mu.Lock()
	r.activeCancel = turnCancel
	r.activeItemID = job.item.ItemID
	r.activeTurnID = job.item.TurnID
	r.mu.Unlock()

	// BUDGET_CONTRACT_V1 开启时在回合边界解析并冻结本回合生效预算（claude-cli 同样遵守：
	// bounded maxTurns→--max-turns，unlimited/inherit 省略参数；bounded wallTimeoutSec→WithTimeoutCause）。
	var turnBudget *budget.Contract
	var budgetErr error
	if budget.Enabled() {
		tb, berr := resolveTurnBudget(job.item.Budget, job.cfg)
		if berr != nil {
			budgetErr = berr
		} else {
			turnBudget = tb
			job.item.Budget = tb
		}
	}
	var res TurnRunResult
	classifyCtx := turnCtx
	cancelWall := func() {}
	if budgetErr != nil {
		res = TurnRunResult{Status: "failed", NumTurns: 1, ErrText: cliSanitizeLogLine(budgetErr.Error())}
	} else if r.opts.kind == "claude-cli" && r.cs != nil {
		cs := r.cs
		cs.mu.Lock()
		cs.opts.cfg = job.cfg
		if job.cfg.PermMode != "" {
			cs.permMode = job.cfg.PermMode
		}
		cs.mu.Unlock()
		// bridgeURL 若变化，cs 在 RunTurn 的 ensureProcess 回合边界重启并带 --resume。
		r.mu.Lock()
		bu := r.bridgeURL
		if job.cfg.PermMode != "" {
			r.permMode = job.cfg.PermMode
		}
		r.mu.Unlock()
		cs.setBridgeURL(bu)
		// 确保 rc-mcp-server 的 token 文件已存在。
		cs.ensureTokenFile()
		runCtx := turnCtx
		if dur, tc := nativeTurnWallTimeout(turnBudget, job.item.ExplicitBudget); dur > 0 {
			runCtx, cancelWall = context.WithTimeoutCause(turnCtx, dur, tc)
		}
		var err error
		res, err = cs.RunTurn(runCtx, job.item)
		if runCtx.Err() != nil {
			// 墙钟/预算超时已触发：保留带 cause 的 runCtx 供归类，释放推迟到归类之后。
			classifyCtx = runCtx
		} else {
			cancelWall()
		}
		if err != nil && res.Status == "" {
			res = TurnRunResult{Status: "failed", NumTurns: 0, ErrText: cliSanitizeLogLine(err.Error())}
		}
		if (cancelReasonV1Enabled() || job.item.ExplicitBudget != nil) && res.Status != "completed" {
			// claude-cli 轨道同样走统一归因（itemCtx/turnCtx cause 优先于文本猜测）。
			prevSource := res.CancelSource
			st, code, src, msg := termreason.ClassifyTurnEnd(classifyCtx, err, termreason.TerminalInfo{
				Status: res.Status, CancelReason: res.CancelReason, ErrText: res.ErrText,
			})
			if st != "" {
				res.Status = st
			}
			if code != "" {
				res.CancelReason = string(code)
			}
			if src != "" {
				res.CancelSource = src
			}
			if msg != "" {
				res.ErrText = cliSanitizeLogLine(msg)
			}
			// 保留 runner 已确定的具体预算来源与标准格式化文本（如 budget source=api_request）。
			if prevSource != "" && res.CancelReason != "" && (turnCtx.Err() == nil || classifyCtx.Err() != nil) {
				res.CancelSource = prevSource
			}
			res.TimedOut = code == termreason.TurnTimeout || code == termreason.WallTimeout
		}
	} else if r.nh != nil {
		getURL := func() string { return r.currentBridgeURL() }
		getTok := func() string { return r.getToken() }
		// 确保 native host 初始 cfg 与当前命令 cfg 一致（在 SM 初始化前写入 botCfg）。
		res = r.nh.RunTurn(turnCtx, job.item, job.cfg, job.ownerApp, job.ownerKey, job.allowRules, getURL, getTok, r.emitFrame)
	} else {
		res = TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "supervisor engine unavailable"}
	}
	cancelWall()

	turnCancel(context.Canceled)
	r.mu.Lock()
	r.activeCancel = nil
	r.activeItemID = ""
	r.activeTurnID = ""
	r.mu.Unlock()

	// 收尾时把残留过程帧先 flush（保证 Offset 顺序：text_delta 批在 __rc_turn_result 批之前）。
	r.flushFrameBuf()

	switch res.Status {
	case "completed", "failed", "cancelled":
	default:
		if res.Status == "interrupted" {
			res.Status = "cancelled"
		} else {
			res.Status = "failed"
		}
	}
	if res.Status == "completed" && res.NumTurns < 1 {
		res.NumTurns = 1
	}

	frame := map[string]any{
		"type":     "__rc_turn_result",
		"turnId":   job.item.TurnID,
		"itemId":   job.item.ItemID,
		"reply":    res.Reply,
		"numTurns": res.NumTurns,
		"status":   res.Status,
		"error":    res.ErrText,
	}
	supervisorAttachAttributionFields(frame, res, cancelReasonV1Enabled() || job.item.ExplicitBudget != nil)
	tk, ik := supervisorTurnKeys(job.item)
	r.mu.Lock()
	for _, k := range []string{tk, ik} {
		if k == "" {
			continue
		}
		delete(r.queuedOrRun, k)
		r.recent[k] = supervisorRecentResult{frame: frame}
		r.recentOrder = append(r.recentOrder, k)
	}
	// FIFO 去重清理（按 key 首次插入顺序 eviction）。
	if len(r.recentOrder) > 64 {
		seen := make(map[string]bool, len(r.recentOrder))
		uniq := make([]string, 0, len(r.recentOrder))
		for _, k := range r.recentOrder {
			if !seen[k] {
				seen[k] = true
				uniq = append(uniq, k)
			}
		}
		for len(uniq) > 32 {
			victim := uniq[0]
			uniq = uniq[1:]
			// 仅当没有其它 key 仍引用同一 frame 时安全删除（简化：超限按 key 删，上限 32 条结果等价 64 keys）。
			delete(r.recent, victim)
		}
		r.recentOrder = uniq
	}
	r.mu.Unlock()

	lr := supervisorLastResultFile{
		TurnID: job.item.TurnID,
		ItemID: job.item.ItemID,
		Result: res,
		At:     time.Now(),
	}
	if b, err := json.Marshal(lr); err == nil {
		_ = cliWriteAtomic0600(filepath.Join(r.opts.stateDir, r.opts.sessionID+".last_result.json"), b)
	}

	r.enqueueControlBatch(frame)
}

// supervisorAttachAttributionFields 把归因字段写入 __rc_turn_result 帧（空值不写字段保持紧凑）。
func supervisorAttachAttributionFields(frame map[string]any, res TurnRunResult, flagOn bool) {
	if frame == nil {
		return
	}
	if res.CancelReason != "" && (flagOn || res.CancelReason != CancelReasonUserInterrupt) {
		frame["cancelReason"] = res.CancelReason
	}
	if res.CancelSource != "" {
		frame["cancelSource"] = res.CancelSource
	}
	if res.TimedOut {
		frame["timedOut"] = true
	}
}

func (r *supervisorRuntime) recoverLastResult() {
	p := filepath.Join(r.opts.stateDir, r.opts.sessionID+".last_result.json")
	b, err := os.ReadFile(p)
	if err != nil {
		return
	}
	var lr supervisorLastResultFile
	if json.Unmarshal(b, &lr) != nil {
		return
	}
	st, err := detachedLoadSessionStateFile(r.opts.stateDir, r.opts.sessionID)
	if err != nil || st == nil || !st.Busy || st.Turn == nil {
		return
	}
	if lr.TurnID == "" || st.Turn.ID != lr.TurnID {
		return
	}
	frame := map[string]any{
		"type":     "__rc_turn_result",
		"turnId":   lr.TurnID,
		"itemId":   lr.ItemID,
		"reply":    lr.Result.Reply,
		"numTurns": lr.Result.NumTurns,
		"status":   lr.Result.Status,
		"error":    lr.Result.ErrText,
	}
	supervisorAttachAttributionFields(frame, lr.Result, cancelReasonV1Enabled())
	tk, ik := supervisorTurnKeys(OutboxItem{TurnID: lr.TurnID, ItemID: lr.ItemID})
	r.mu.Lock()
	if tk != "" {
		r.recent[tk] = supervisorRecentResult{frame: frame}
	}
	if ik != "" {
		r.recent[ik] = supervisorRecentResult{frame: frame}
	}
	r.mu.Unlock()
	r.enqueueControlBatch(frame)
}

// ingestLoop 是唯一的 ingest 发送 goroutine：严格单 POST 串行发送，等响应后再发下一批。
func (r *supervisorRuntime) ingestLoop() {
	t := time.NewTicker(50 * time.Millisecond)
	defer t.Stop()
	nextAttempt := time.Time{}
	backoff := 100 * time.Millisecond
	for {
		select {
		case <-r.ctx.Done():
			return
		case <-r.wakeIngest:
		case <-t.C:
		}
		r.flushFrameBuf()
		now := time.Now()
		if now.Before(nextAttempt) {
			continue
		}
		sentAny, err := r.sendAvailableBatches()
		if err == nil {
			nextAttempt = time.Time{}
			backoff = 100 * time.Millisecond
			continue
		}
		r.logErrRateLimited("ingest", "ingest send pending: "+cliSanitizeLogLine(err.Error()))
		_ = sentAny
		nextAttempt = time.Now().Add(backoff)
		backoff *= 2
		if backoff > 2*time.Second {
			backoff = 2 * time.Second
		}
	}
}

func (r *supervisorRuntime) sendAvailableBatches() (bool, error) {
	sentAny := false
	for {
		if r.ctx.Err() != nil {
			return sentAny, r.ctx.Err()
		}
		r.queueMu.Lock()
		if len(r.pendingBatches) == 0 {
			r.queueMu.Unlock()
			return sentAny, nil
		}
		head := r.pendingBatches[0]
		r.queueMu.Unlock()

		committed, ok, err := r.postIngestBatch(r.ctx, head, 10*time.Second)
		if err != nil {
			return sentAny, err
		}
		if !ok {
			return sentAny, errors.New("ingest response not OK")
		}
		r.ackBatchesUpTo(committed, head.Offset)
		sentAny = true
	}
}

func (r *supervisorRuntime) ackBatchesUpTo(committed uint64, headOffset uint64) {
	r.queueMu.Lock()
	popped := 0
	maxAck := uint64(0)
	newList := make([]BridgeIngestReq, 0, len(r.pendingBatches))
	for i, b := range r.pendingBatches {
		if i == 0 || b.Offset <= committed {
			popped++
			if b.Offset > maxAck {
				maxAck = b.Offset
			}
			continue
		}
		newList = append(newList, b)
	}
	// 兜底：committedOffset 不足以覆盖队首但 OK:true 时，上面至少弹了 i==0 的队首，防卡死。
	r.pendingBatches = newList
	r.persistQueueLocked()
	r.queueMu.Unlock()

	r.mu.Lock()
	if maxAck > r.ackedBatchSeq {
		r.ackedBatchSeq = maxAck
	}
	r.persistCursorLocked()
	r.mu.Unlock()
	_ = headOffset
}

// postIngestBatch 返回 (committedOffset, ok, err)；401 时重读 token 立即重试一次。
func (r *supervisorRuntime) postIngestBatch(ctx context.Context, batch BridgeIngestReq, timeout time.Duration) (uint64, bool, error) {
	batch.RunnerID = r.opts.runnerID
	batch.SessionID = r.opts.sessionID
	batch.Kind = r.opts.kind
	batch.Pid = os.Getpid()
	body, err := json.Marshal(batch)
	if err != nil {
		return 0, false, err
	}
	for attempt := 0; attempt < 2; attempt++ {
		if err := ctx.Err(); err != nil {
			return 0, false, err
		}
		tok := r.getToken()
		reqCtx, cancel := context.WithTimeout(ctx, timeout)
		req, err := http.NewRequestWithContext(reqCtx, http.MethodPost, r.currentBridgeURL()+"/internal/rc/ingest", bytes.NewReader(body))
		if err != nil {
			cancel()
			return 0, false, err
		}
		req.Header.Set("Content-Type", "application/json")
		if tok != "" {
			req.Header.Set("x-rc-token", tok)
		}
		resp, err := r.client.Do(req)
		if err != nil {
			cancel()
			// 网络/超时错误：触发 bridge.url 重发现（下次循环用新 URL 重试）。
			r.rediscoverBridgeURL()
			return 0, false, errors.New("ingest post failed (network/timeout)")
		}
		respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		_ = resp.Body.Close()
		cancel()

		if resp.StatusCode == http.StatusUnauthorized {
			if attempt == 0 {
				// token 可能已轮换：重读 token 后立即重试一次。
				continue
			}
			return 0, false, errors.New("ingest unauthorized (401)")
		}
		if resp.StatusCode >= 500 {
			r.rediscoverBridgeURL()
			return 0, false, fmt.Errorf("ingest http %d", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			return 0, false, fmt.Errorf("ingest http %d", resp.StatusCode)
		}
		var out BridgeIngestResp
		if err := json.Unmarshal(respBody, &out); err != nil {
			return 0, false, errors.New("ingest response decode failed")
		}
		return out.CommittedOffset, out.OK, nil
	}
	return 0, false, errors.New("ingest retry exhausted")
}

func (r *supervisorRuntime) flushRemainingIngest(budget time.Duration) {
	// 不再 flush 新过程帧？最后把剩余 frameBuf 也打包进去一起尝试发出。
	r.flushFrameBuf()
	deadline := time.Now().Add(budget)
	for time.Now().Before(deadline) {
		r.queueMu.Lock()
		if len(r.pendingBatches) == 0 {
			r.queueMu.Unlock()
			return
		}
		head := r.pendingBatches[0]
		r.queueMu.Unlock()

		remaining := time.Until(deadline)
		perReq := 2 * time.Second
		if remaining < perReq {
			perReq = remaining
		}
		if perReq <= 0 {
			return
		}
		committed, ok, err := r.postIngestBatch(context.Background(), head, perReq)
		if err == nil && ok {
			r.ackBatchesUpTo(committed, head.Offset)
			continue
		}
		t := time.NewTimer(100 * time.Millisecond)
		<-t.C
	}
}
