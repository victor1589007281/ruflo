package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// cli.go — Claude CLI 持久多轮 stream-json 子进程会话驱动（inprocess claude-cli 与
// detached supervisor --kind claude-cli 共用同一个 cliSession）。

const (
	cliDefaultModel   = "kimi:k3.2-flash"
	cliDefaultGateway = "http://127.0.0.1:18989"
	cliDefaultCwd     = "/home/victor/base/gateway/opencode"
	cliPermTool       = "mcp__rc__permission_prompt"
	cliToolCap        = 64 * 1024
)

var (
	cliEscapeCwdRe  = regexp.MustCompile(`[^A-Za-z0-9]`)
	cliSensitiveRes = []*regexp.Regexp{
		regexp.MustCompile(`Bearer\s+\S+`),
		regexp.MustCompile(`token=[^\s]+`),
		regexp.MustCompile(`sk-\S+`),
	}
	cliDropEnvKeys = map[string]bool{
		"CLAUDECODE":                   true,
		"CLAUDE_PID":                   true,
		"CLAUDE_CODE_SESSION_ID":       true,
		"CLAUDE_CODE_CHILD_SESSION":    true,
		"CLAUDE_CODE_ENTRYPOINT":       true,
		"CLAUDE_CODE_EXECPATH":         true,
		"CLAUDE_CODE_MESSAGING_SOCKET": true,
		"CLAUDE_CODE_MESSAGING_TOKEN":  true,
		"CLAUDE_CODE_SESSION_ATTENDED": true,
		"ANTHROPIC_MODEL":              true,
		"CLAUDE_CODE_MAX_TURNS":        true,
	}
)

func cliSanitizeLogLine(s string) string {
	for _, re := range cliSensitiveRes {
		s = re.ReplaceAllString(s, "***")
	}
	if len(s) > 2048 {
		s = s[:2048] + "…"
	}
	return s
}

func cliNewUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		n := time.Now().UnixNano()
		for i := 0; i < 8; i++ {
			b[i] = byte(n >> (i * 8))
		}
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

func cliIsValidUUID(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != 36 {
		return false
	}
	for i, c := range s {
		if i == 8 || i == 13 || i == 18 || i == 23 {
			if c != '-' {
				return false
			}
			continue
		}
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')) {
			return false
		}
	}
	return true
}

func cliEscapeCwd(cwd string) string {
	return cliEscapeCwdRe.ReplaceAllString(cwd, "-")
}

func cliWriteAtomic0600(path string, data []byte) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if err := tmp.Chmod(0600); err != nil {
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		return err
	}
	_ = os.Chmod(path, 0600)
	return nil
}

func cliResolveClaudeBin() (string, error) {
	if b := strings.TrimSpace(os.Getenv("CLAUDE_BIN")); b != "" {
		return b, nil
	}
	const defaultClaude = "/home/victor/base/node/bin/claude"
	if fi, err := os.Stat(defaultClaude); err == nil && !fi.IsDir() {
		return defaultClaude, nil
	}
	p, err := exec.LookPath("claude")
	if err != nil {
		return "", errors.New("remotecontrol: claude binary not found (set CLAUDE_BIN)")
	}
	return p, nil
}

func cliResolveMCPBinPath(binPath string) string {
	p := strings.TrimSpace(binPath)
	if p == "" {
		if exe, err := os.Executable(); err == nil {
			p = exe
		} else {
			p = os.Args[0]
		}
	}
	if real, err := filepath.EvalSymlinks(p); err == nil && real != "" {
		return real
	}
	return p
}

func cliChildEnv() []string {
	src := os.Environ()
	out := make([]string, 0, len(src))
	hasNodePath := false
	for _, kv := range src {
		eq := strings.IndexByte(kv, '=')
		if eq <= 0 {
			continue
		}
		key := kv[:eq]
		if cliDropEnvKeys[key] {
			continue
		}
		if key == "PATH" {
			if strings.Contains(kv, "/home/victor/base/node/bin") {
				hasNodePath = true
			} else {
				kv = "PATH=/home/victor/base/node/bin:" + kv[len("PATH="):]
				hasNodePath = true
			}
		}
		out = append(out, kv)
	}
	if !hasNodePath {
		out = append(out, "PATH=/home/victor/base/node/bin:/usr/local/bin:/usr/bin:/bin")
	}
	return out
}

func cliModelSettingsJSON(model string) string {
	gw := strings.TrimRight(strings.TrimSpace(os.Getenv("CLAUDE_GO_LLM_GATEWAY")), "/")
	if gw == "" {
		gw = cliDefaultGateway
	}
	payload := map[string]any{
		"env": map[string]string{
			"ANTHROPIC_BASE_URL":             gw,
			"ANTHROPIC_MODEL":                model,
			"ANTHROPIC_DEFAULT_OPUS_MODEL":   model,
			"ANTHROPIC_DEFAULT_SONNET_MODEL": model,
			"ANTHROPIC_DEFAULT_HAIKU_MODEL":  model,
			"ANTHROPIC_DEFAULT_FABLE_MODEL":  model,
			"ANTHROPIC_SMALL_FAST_MODEL":     model,
			"CLAUDE_CODE_SUBAGENT_MODEL":     model,
		},
	}
	b, _ := json.Marshal(payload)
	return string(b)
}

func cliSessionUUID(storeDir, sessionID string) string {
	p := filepath.Join(storeDir, sessionID+".claude-uuid")
	if b, err := os.ReadFile(p); err == nil {
		if u := strings.TrimSpace(string(b)); cliIsValidUUID(u) {
			return u
		}
	}
	u := ""
	if cliIsValidUUID(sessionID) {
		u = strings.TrimSpace(sessionID)
	} else {
		u = cliNewUUID()
	}
	_ = cliWriteAtomic0600(p, []byte(u+"\n"))
	return u
}

func cliClaudeSessionIDPath(storeDir, sessionID string) string {
	return filepath.Join(storeDir, sessionID+".claude-session")
}

func cliResumeUUID(storeDir, sessionID string) string {
	if b, err := os.ReadFile(cliClaudeSessionIDPath(storeDir, sessionID)); err == nil {
		if s := strings.TrimSpace(string(b)); s != "" {
			return s
		}
	}
	return cliSessionUUID(storeDir, sessionID)
}

func cliTranscriptExists(homeDir, cwd, resumeUUID string) bool {
	if homeDir == "" || cwd == "" || resumeUUID == "" {
		return false
	}
	bucket := filepath.Join(homeDir, ".claude", "projects", cliEscapeCwd(cwd))
	_, err := os.Stat(filepath.Join(bucket, resumeUUID+".jsonl"))
	return err == nil
}

func cliCwdFor(cfg SessionConfig) string {
	cwd := strings.TrimSpace(cfg.Cwd)
	if cwd != "" {
		if err := os.MkdirAll(cwd, 0755); err == nil {
			return cwd
		}
	}
	if st, err := os.Stat(cliDefaultCwd); err == nil && st.IsDir() {
		return cliDefaultCwd
	}
	if wd, werr := os.Getwd(); werr == nil {
		return wd
	}
	return cwd
}

// cliDesiredMaxTurns 按当前配置解析 Claude CLI 进程级 --max-turns：
// BUDGET_CONTRACT_V1 开启时走预算契约（bounded 才传上限，unlimited/inherit 省略参数且剥离继承 env）；
// 关闭时兼容旧平铺 cfg.MaxTurns。<=0 表示不传 --max-turns。
func cliDesiredMaxTurns(cfg SessionConfig, itemBudget *budget.Contract) int {
	if budget.Enabled() {
		b, err := resolveTurnBudget(itemBudget, cfg)
		if err != nil || b == nil {
			return 0
		}
		if b.MaxTurns.Mode == budget.ModeBounded && b.MaxTurns.Value != nil && *b.MaxTurns.Value > 0 {
			return *b.MaxTurns.Value
		}
		return 0
	}
	if cfg.MaxTurns > 0 {
		return cfg.MaxTurns
	}
	return 0
}

// cliBuildArgs 构造 Claude CLI stream-json 持久会话命令行参数（对齐 webapp 配方）。
func cliBuildArgs(cfg SessionConfig, cwd, sessionID, storeDir, mcpCfgPath string) ([]string, error) {
	return cliBuildArgsWithMaxTurns(cfg, cwd, sessionID, storeDir, mcpCfgPath, cliDesiredMaxTurns(cfg, nil))
}

func cliBuildArgsWithMaxTurns(cfg SessionConfig, cwd, sessionID, storeDir, mcpCfgPath string, maxTurns int) ([]string, error) {
	cwd = cliCwdFor(SessionConfig{Cwd: cwd})
	// --setting-sources ""：不加载 user/project/local settings 文件，防止宿主 ~/.claude/settings.json
	// 里的 permissions.allow（如 Bash）或 defaultMode=dontAsk 合并后绕过 RC 自己的权限档与 permission-prompt 工具。
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--include-partial-messages", "--verbose", "--setting-sources", ""}
	model := strings.TrimSpace(cfg.Model)
	if model == "" {
		model = strings.TrimSpace(os.Getenv("RC_CLAUDE_DEFAULT_MODEL"))
	}
	if model == "" {
		model = cliDefaultModel
	}
	if model != "" {
		args = append(args, "--model", model, "--settings", cliModelSettingsJSON(model))
	}
	switch cfg.PermMode {
	case "bypass":
		args = append(args, "--dangerously-skip-permissions", "--mcp-config", mcpCfgPath)
	case "dontAsk":
		args = append(args, "--permission-mode", "dontAsk", "--mcp-config", mcpCfgPath)
	default:
		args = append(args, "--permission-mode", "default", "--mcp-config", mcpCfgPath, "--strict-mcp-config", "--permission-prompt-tool", cliPermTool)
	}
	args = append(args, "--disallowedTools", "AskUserQuestion")
	if maxTurns > 0 {
		// Claude CLI 的 --max-turns 只接受正整数；unlimited/inherit 省略参数即不设上限。
		args = append(args, "--max-turns", fmt.Sprintf("%d", maxTurns))
	}

	uuid := cliSessionUUID(storeDir, sessionID)
	resumeUUID := cliResumeUUID(storeDir, sessionID)
	homeDir, _ := os.UserHomeDir()
	if cliTranscriptExists(homeDir, cwd, resumeUUID) {
		args = append(args, "--resume", resumeUUID)
	} else {
		args = append(args, "--session-id", uuid)
	}
	return args, nil
}

// cliWriteMCPConfig 写 <storeDir>/<sid>.mcp.json（0600）；token 绝不写入文件（只写 token 文件路径）。
func cliWriteMCPConfig(storeDir, sessionID, mcpBinPath, bridgeURL, tokenFilePath string) (string, error) {
	if mcpBinPath == "" {
		mcpBinPath = cliResolveMCPBinPath("")
	}
	if tokenFilePath == "" {
		tokenFilePath = filepath.Join(storeDir, sessionID+".bridge.token")
	}
	bridgeURL = strings.TrimRight(strings.TrimSpace(bridgeURL), "/")
	mcpCfgPath := filepath.Join(storeDir, sessionID+".mcp.json")
	payload := map[string]any{
		"mcpServers": map[string]any{
			"rc": map[string]any{
				"command": mcpBinPath,
				"args":    []string{"rc-mcp-server", "--session", sessionID, "--bridge-url", bridgeURL, "--token-file", tokenFilePath},
				"env": map[string]string{
					"RC_SESSION_ID":        sessionID,
					"RC_BRIDGE_URL":        bridgeURL,
					"RC_BRIDGE_TOKEN_FILE": tokenFilePath,
					"RC_MCP_LOG":           filepath.Join(storeDir, sessionID+".mcp.log"),
				},
			},
		},
	}
	b, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	if err := cliWriteAtomic0600(mcpCfgPath, b); err != nil {
		return "", err
	}
	return mcpCfgPath, nil
}

func cliBuildUserLine(text string, atts []Attachment) ([]byte, error) {
	content := []any{map[string]any{"type": "text", "text": text}} // text block 必须排第一
	for _, att := range atts {
		isImage := strings.EqualFold(att.Type, "image") || strings.HasPrefix(strings.ToLower(att.MimeType), "image/")
		if isImage {
			mt := att.MimeType
			if mt == "" {
				mt = "image/png"
			}
			if att.Path != "" {
				if raw, err := os.ReadFile(att.Path); err == nil && len(raw) > 0 && len(raw) < 20<<20 {
					content = append(content, map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": mt,
							"data":       base64.StdEncoding.EncodeToString(raw),
						},
					})
					continue
				}
			}
			label := att.Name
			if label == "" {
				label = att.Path
			}
			if label == "" {
				label = att.URL
			}
			content = append(content, map[string]any{"type": "text", "text": "\n[图片附件: " + label + "]"})
			continue
		}
		switch {
		case strings.TrimSpace(att.Text) != "":
			label := att.Name
			if label == "" {
				label = "attachment"
			}
			content = append(content, map[string]any{"type": "text", "text": "\n\n[附件 " + label + "]\n" + att.Text})
		case att.Path != "" || att.URL != "" || att.Name != "":
			ref := att.Path
			if ref == "" {
				ref = att.URL
			}
			if ref == "" {
				ref = att.Name
			}
			content = append(content, map[string]any{"type": "text", "text": "\n\n[附件引用: " + ref + "]"})
		}
	}
	payload := map[string]any{
		"type": "user",
		"message": map[string]any{
			"role":    "user",
			"content": content,
		},
	}
	return json.Marshal(payload)
}

type cliActiveTurn struct {
	item        OutboxItem
	ctx         context.Context
	deltaText   strings.Builder
	replyParts  []string
	doneCh      chan struct{}
	result      TurnRunResult
	sawResult   bool
	interrupted bool
	maxTurns    int
	toolCalls   int
	toolDigest  hash.Hash
}

// finish 必须在 curMu 持锁状态下调用（通过 sawResult 保证只 close 一次 doneCh）。
func (t *cliActiveTurn) finish(res TurnRunResult) {
	if t.sawResult {
		return
	}
	t.sawResult = true
	t.result = res
	close(t.doneCh)
}

type cliSessionOpts struct {
	sessionID          string
	storeDir           string
	cfg                SessionConfig
	binPath            string
	mcpBinPath         string
	tokenFile          string
	bridgeURL          string
	extraArgs          []string
	rawLine            func([]byte)
	stderrOut          io.Writer
	onInterruptPending func()
	emit               func(msgType string, fields map[string]any)
	logf               func(string, ...any)
}

type cliSession struct {
	opts cliSessionOpts

	mu               sync.Mutex // 锁顺序：stdinMu -> mu
	stdinMu          sync.Mutex
	cmd              *exec.Cmd
	stdin            io.WriteCloser
	stdinBuf         *bufio.Writer
	pid              int
	alive            bool
	procGen          uint64
	procDone         chan struct{}
	mcpCfgPath       string
	permMode         string
	appliedPermMode  string
	spawnMaxTurns    int
	appliedMaxTurns  int
	bridgeURL        string
	spawnedBridgeURL string
	model            string
	observedModel    string
	claudeSessionID  string
	stderrTail       []string

	curMu sync.Mutex
	cur   *cliActiveTurn

	ctrlMu      sync.Mutex
	ctrlWaiters map[string]chan map[string]any

	turnSerial sync.Mutex

	disposeOnce sync.Once
	disposed    bool
	started     bool
}

func cliNewSession(opts cliSessionOpts) *cliSession {
	if opts.logf == nil {
		opts.logf = func(string, ...any) {}
	}
	pm := strings.TrimSpace(opts.cfg.PermMode)
	if pm == "" {
		pm = "default"
	}
	opts.cfg.PermMode = pm
	return &cliSession{
		opts:          opts,
		permMode:      pm,
		bridgeURL:     strings.TrimRight(strings.TrimSpace(opts.bridgeURL), "/"),
		spawnMaxTurns: cliDesiredMaxTurns(opts.cfg, nil),
		ctrlWaiters:   make(map[string]chan map[string]any),
	}
}

func (s *cliSession) emitFrame(msgType string, fields map[string]any) {
	if s.opts.emit != nil {
		s.opts.emit(msgType, fields)
	}
}

func (s *cliSession) currentTurnID() string {
	s.curMu.Lock()
	defer s.curMu.Unlock()
	if s.cur != nil {
		return s.cur.item.TurnID
	}
	return ""
}

func (s *cliSession) Start(ctx context.Context) error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("claude session already disposed")
	}
	s.started = true
	bu := s.bridgeURL
	if bu == "" {
		bu = strings.TrimRight(strings.TrimSpace(s.opts.bridgeURL), "/")
		s.bridgeURL = bu
	}
	s.mu.Unlock()

	if err := s.prepareMCPConfig(bu); err != nil {
		return err
	}
	return s.ensureProcess()
}

func (s *cliSession) currentBridgeURL() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.bridgeURL != "" {
		return s.bridgeURL
	}
	return strings.TrimRight(strings.TrimSpace(s.opts.bridgeURL), "/")
}

func (s *cliSession) ensureTokenFile() {
	tf := s.opts.tokenFile
	if tf == "" {
		if s.opts.storeDir == "" || s.opts.sessionID == "" {
			return
		}
		tf = filepath.Join(s.opts.storeDir, s.opts.sessionID+".bridge.token")
	}
	if _, err := os.Stat(tf); err == nil {
		return
	}
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	hexStr := hex.EncodeToString(b)
	if f, err := os.OpenFile(tf, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600); err == nil {
		_, _ = f.WriteString(hexStr)
		_ = f.Close()
	}
}

func (s *cliSession) prepareMCPConfig(bridgeURL string) error {
	s.ensureTokenFile()
	p, err := cliWriteMCPConfig(s.opts.storeDir, s.opts.sessionID, s.opts.mcpBinPath, bridgeURL, s.opts.tokenFile)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.mcpCfgPath = p
	s.mu.Unlock()
	return nil
}

func (s *cliSession) setBridgeURL(url string) {
	url = strings.TrimRight(strings.TrimSpace(url), "/")
	if url == "" {
		return
	}
	s.mu.Lock()
	if s.bridgeURL == url {
		s.mu.Unlock()
		return
	}
	s.bridgeURL = url
	s.mu.Unlock()
	if err := s.prepareMCPConfig(url); err != nil {
		s.opts.logf("remotecontrol: rewrite .mcp.json failed: %s", cliSanitizeLogLine(err.Error()))
	}
}

func (s *cliSession) spawnArgs() ([]string, string, error) {
	s.mu.Lock()
	pm := s.permMode
	bu := s.bridgeURL
	mcpPath := s.mcpCfgPath
	cfg := s.opts.cfg
	maxTurns := s.spawnMaxTurns
	s.mu.Unlock()
	if mcpPath == "" {
		mcpPath = filepath.Join(s.opts.storeDir, s.opts.sessionID+".mcp.json")
	}
	cfg.PermMode = pm
	cwd := cliCwdFor(cfg)
	if err := s.prepareMCPConfig(bu); err != nil {
		return nil, cwd, err
	}
	args, err := cliBuildArgsWithMaxTurns(cfg, cwd, s.opts.sessionID, s.opts.storeDir, mcpPath, maxTurns)
	return args, cwd, err
}

func (s *cliSession) ensureProcess() error {
	s.mu.Lock()
	alive := s.alive && s.cmd != nil
	bu := s.bridgeURL
	spawnedBU := s.spawnedBridgeURL
	needsBridgeRestart := alive && bu != "" && spawnedBU != bu
	needsBudgetRestart := alive && s.spawnMaxTurns != s.appliedMaxTurns
	s.mu.Unlock()
	if alive && !needsBridgeRestart && !needsBudgetRestart {
		return nil
	}
	if alive && (needsBridgeRestart || needsBudgetRestart) {
		// 无论因 bridge 还是 --max-turns 预算签名变化，都只在空闲回合边界重启（带 --resume）。
		s.stopProcess(2 * time.Second)
	}
	return s.spawnProcess()
}

func (s *cliSession) spawnProcess() error {
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return errors.New("claude session disposed")
	}
	if s.alive && s.cmd != nil {
		s.mu.Unlock()
		return nil
	}
	s.mu.Unlock()

	binPath := s.opts.binPath
	if binPath == "" {
		b, err := cliResolveClaudeBin()
		if err != nil {
			return err
		}
		binPath = b
	}
	cliArgs, cwd, err := s.spawnArgs()
	if err != nil {
		return err
	}
	fullArgs := append(append([]string{}, s.opts.extraArgs...), cliArgs...)
	cmd := exec.Command(binPath, fullArgs...)
	cmd.Dir = cwd
	cmd.Env = cliChildEnv()
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	stdinPipe, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdoutPipe, err := cmd.StdoutPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	stderrPipe, err := cmd.StderrPipe()
	if err != nil {
		_ = stdinPipe.Close()
		return err
	}
	if err := cmd.Start(); err != nil {
		_ = stdinPipe.Close()
		return err
	}
	bw := bufio.NewWriterSize(stdinPipe, 64*1024)
	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		_ = stdinPipe.Close()
		_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		_ = cmd.Wait()
		return errors.New("claude session disposed during spawn")
	}
	s.procGen++
	gen := s.procGen
	s.cmd = cmd
	s.stdin = stdinPipe
	s.stdinBuf = bw
	s.pid = cmd.Process.Pid
	s.alive = true
	s.procDone = make(chan struct{})
	s.spawnedBridgeURL = s.bridgeURL
	s.appliedPermMode = s.permMode
	s.appliedMaxTurns = s.spawnMaxTurns
	s.mu.Unlock()

	go s.drainStderr(stderrPipe, gen)
	go s.readStdout(stdoutPipe, cmd, gen)
	return nil
}

func (s *cliSession) drainStderr(r io.Reader, gen uint64) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64*1024), 4<<20)
	var out io.Writer
	var f *os.File
	if s.opts.stderrOut != nil {
		out = s.opts.stderrOut
	} else if s.opts.storeDir != "" && s.opts.sessionID != "" {
		p := filepath.Join(s.opts.storeDir, s.opts.sessionID+".cli.stderr.log")
		if fh, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
			f = fh
			defer f.Close()
			out = f
		}
	}
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		san := cliSanitizeLogLine(line)
		s.mu.Lock()
		if s.procGen == gen {
			s.stderrTail = append(s.stderrTail, san)
			if len(s.stderrTail) > 10 {
				s.stderrTail = s.stderrTail[len(s.stderrTail)-10:]
			}
		}
		s.mu.Unlock()
		if out != nil {
			_, _ = io.WriteString(out, san+"\n")
		}
	}
}

func (s *cliSession) readStdout(r io.Reader, cmd *exec.Cmd, gen uint64) {
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 256*1024), 16<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		s.handleLine(line)
	}
	_ = cmd.Wait()
	s.handleProcessExit(cmd, gen)
}

func (s *cliSession) handleProcessExit(cmd *exec.Cmd, gen uint64) {
	s.mu.Lock()
	if s.cmd != cmd || s.procGen != gen {
		s.mu.Unlock()
		return
	}
	s.alive = false
	if s.procDone != nil {
		close(s.procDone)
		s.procDone = nil
	}
	errSum := s.stderrSummaryLocked()
	s.mu.Unlock()

	s.stdinMu.Lock()
	s.mu.Lock()
	if s.cmd == cmd && s.stdin != nil {
		_ = s.stdin.Close()
		s.stdin = nil
		s.stdinBuf = nil
	}
	s.mu.Unlock()
	s.stdinMu.Unlock()

	s.curMu.Lock()
	t := s.cur
	if t != nil {
		s.cur = nil
		st := "failed"
		if t.interrupted || (t.ctx != nil && t.ctx.Err() != nil) {
			st = "cancelled"
		}
		errText := "claude process exited"
		if st == "cancelled" {
			errText = "interrupted by user"
		} else if errSum != "" {
			errText += ": " + cliSanitizeLogLine(errSum)
		}
		t.finish(TurnRunResult{Status: st, ErrText: errText, NumTurns: 0})
	}
	s.curMu.Unlock()
}

func (s *cliSession) stderrSummaryLocked() string {
	if len(s.stderrTail) == 0 {
		return ""
	}
	return strings.Join(s.stderrTail, " | ")
}

func (s *cliSession) writeLine(payload any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	return s.writeRawLine(b)
}

func (s *cliSession) writeRawLine(b []byte) error {
	s.stdinMu.Lock()
	defer s.stdinMu.Unlock()
	s.mu.Lock()
	bw := s.stdinBuf
	alive := s.alive
	s.mu.Unlock()
	if bw == nil || !alive {
		return errors.New("claude stdin not available (process not running)")
	}
	if _, err := bw.Write(append(append([]byte(nil), b...), '\n')); err != nil {
		return err
	}
	return bw.Flush()
}

func (s *cliSession) handleLine(line []byte) {
	if s.opts.rawLine != nil {
		s.opts.rawLine(line)
	}
	var o map[string]any
	if err := json.Unmarshal(line, &o); err != nil {
		return
	}
	typ, _ := o["type"].(string)
	switch typ {
	case "system":
		sub, _ := o["subtype"].(string)
		switch sub {
		case "init":
			sid, _ := o["session_id"].(string)
			model, _ := o["model"].(string)
			if sid != "" {
				s.mu.Lock()
				s.claudeSessionID = sid
				s.mu.Unlock()
				if s.opts.storeDir != "" {
					_ = cliWriteAtomic0600(cliClaudeSessionIDPath(s.opts.storeDir, s.opts.sessionID), []byte(sid+"\n"))
				}
			}
			if model != "" {
				s.mu.Lock()
				s.observedModel = model
				s.mu.Unlock()
			}
			fields := map[string]any{
				"status":  "init",
				"summary": "claude init model=" + model,
			}
			if tid := s.currentTurnID(); tid != "" {
				fields["turnId"] = tid
			}
			s.emitFrame(MsgActivity, fields)
		case "status":
			st, _ := o["status"].(string)
			if st == "" {
				st = "status"
			}
			summary := st
			for _, k := range []string{"summary", "message", "description"} {
				if v, ok := o[k].(string); ok && strings.TrimSpace(v) != "" {
					summary = v
					break
				}
			}
			if len(summary) > 200 {
				summary = summary[:200]
			}
			fields := map[string]any{"status": st, "summary": summary}
			if tid := s.currentTurnID(); tid != "" {
				fields["turnId"] = tid
			}
			s.emitFrame(MsgActivity, fields)
		}
	case "stream_event":
		ev, _ := o["event"].(map[string]any)
		if ev == nil {
			return
		}
		if et, _ := ev["type"].(string); et != "content_block_delta" {
			return
		}
		delta, _ := ev["delta"].(map[string]any)
		if delta == nil {
			return
		}
		dt, _ := delta["type"].(string)
		turnID := s.currentTurnID()
		switch dt {
		case "text_delta":
			txt, _ := delta["text"].(string)
			if txt == "" {
				return
			}
			s.curMu.Lock()
			if s.cur != nil {
				s.cur.deltaText.WriteString(txt)
			}
			s.curMu.Unlock()
			s.emitFrame(MsgTextDelta, map[string]any{"turnId": turnID, "text": txt})
		case "thinking_delta":
			th, _ := delta["thinking"].(string)
			if th == "" {
				return
			}
			s.emitFrame(MsgThinkingDelta, map[string]any{"turnId": turnID, "text": th})
		}
	case "assistant":
		msg, _ := o["message"].(map[string]any)
		if msg == nil {
			return
		}
		if m, ok := msg["model"].(string); ok && m != "" {
			s.mu.Lock()
			s.observedModel = m
			s.mu.Unlock()
		}
		content, _ := msg["content"].([]any)
		turnID := s.currentTurnID()
		for _, item := range content {
			blk, ok := item.(map[string]any)
			if !ok {
				continue
			}
			bt, _ := blk["type"].(string)
			switch bt {
			case "tool_use":
				id, _ := blk["id"].(string)
				name, _ := blk["name"].(string)
				input := blk["input"]
				if input == nil {
					input = map[string]any{}
				} else if rawStr, isStr := input.(string); isStr {
					var parsed any
					if err := json.Unmarshal([]byte(rawStr), &parsed); err == nil {
						input = parsed
					}
				}
				s.emitFrame(MsgToolStart, map[string]any{
					"turnId": turnID, "toolUseId": id, "name": name, "input": input,
				})
				s.curMu.Lock()
				if s.cur != nil && s.cur.toolDigest != nil {
					s.cur.toolCalls++
					if b, err := json.Marshal(input); err == nil {
						_, _ = fmt.Fprintf(s.cur.toolDigest, "use|%s|%s|%s\n", id, name, string(b))
					} else {
						_, _ = fmt.Fprintf(s.cur.toolDigest, "use|%s|%s\n", id, name)
					}
				}
				s.curMu.Unlock()
			case "text":
				txt, _ := blk["text"].(string)
				if txt != "" {
					s.curMu.Lock()
					if s.cur != nil {
						s.cur.replyParts = append(s.cur.replyParts, txt)
					}
					s.curMu.Unlock()
				}
			}
		}
	case "user":
		msg, _ := o["message"].(map[string]any)
		if msg == nil {
			return
		}
		content, _ := msg["content"].([]any)
		turnID := s.currentTurnID()
		for _, item := range content {
			blk, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if bt, _ := blk["type"].(string); bt != "tool_result" {
				continue
			}
			tuid, _ := blk["tool_use_id"].(string)
			isErr, _ := blk["is_error"].(bool)
			contentStr := cliToolResultContent(blk["content"])
			if len(contentStr) > cliToolCap {
				contentStr = contentStr[:cliToolCap] + "\n…[截断]"
			}
			s.emitFrame(MsgToolDone, map[string]any{
				"turnId": turnID, "toolUseId": tuid, "isError": isErr, "content": contentStr,
			})
			s.curMu.Lock()
			if s.cur != nil && s.cur.toolDigest != nil {
				_, _ = fmt.Fprintf(s.cur.toolDigest, "res|%s|%v|%s\n", tuid, isErr, contentStr)
			}
			s.curMu.Unlock()
		}
	case "result":
		s.handleResult(o)
	case "control_response":
		var resp map[string]any
		if r, ok := o["response"].(map[string]any); ok {
			resp = r
		} else {
			resp = o
		}
		rid, _ := resp["request_id"].(string)
		if rid == "" {
			rid, _ = o["request_id"].(string)
		}
		if rid == "" {
			return
		}
		s.ctrlMu.Lock()
		ch := s.ctrlWaiters[rid]
		delete(s.ctrlWaiters, rid)
		s.ctrlMu.Unlock()
		if ch != nil {
			cp := make(map[string]any, len(resp))
			for k, v := range resp {
				cp[k] = v
			}
			select {
			case ch <- cp:
			default:
			}
		}
	}
}

func cliToolResultContent(v any) string {
	switch c := v.(type) {
	case nil:
		return ""
	case string:
		return c
	case []any:
		var sb strings.Builder
		for _, elem := range c {
			switch e := elem.(type) {
			case map[string]any:
				if t, _ := e["type"].(string); t == "text" {
					if txt, ok := e["text"].(string); ok {
						sb.WriteString(txt)
						continue
					}
				}
				if b, err := json.Marshal(e); err == nil {
					sb.Write(b)
				}
			case string:
				sb.WriteString(e)
			default:
				if b, err := json.Marshal(e); err == nil {
					sb.Write(b)
				}
			}
		}
		return sb.String()
	default:
		if b, err := json.Marshal(c); err == nil {
			return string(b)
		}
		return ""
	}
}

func cliTruthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	default:
		return true
	}
}

func cliNumTurns(v any) int {
	switch n := v.(type) {
	case float64:
		return int(n)
	case int:
		return n
	case int64:
		return int(n)
	case json.Number:
		i, _ := n.Int64()
		return int(i)
	}
	return 0
}

func cliErrorsList(v any) []string {
	raw, ok := v.([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, e := range raw {
		if s, ok := e.(string); ok && strings.TrimSpace(s) != "" {
			out = append(out, strings.TrimSpace(s))
		}
	}
	return out
}

var cliMaxTurnsLimitRe = regexp.MustCompile(`(?i)(?:reached\s+maximum\s+number\s+of\s+turns|max[_-]?turns)\D{0,12}(\d+)`)

func cliMaxTurnsResult(subtype, resultText string, errs []string) (bool, int) {
	joined := strings.ToLower(subtype + " " + resultText + " " + strings.Join(errs, " "))
	if subtype != "error_max_turns" &&
		!strings.Contains(joined, "max_turns") &&
		!strings.Contains(joined, "maximum number of turns") {
		return false, 0
	}
	for _, txt := range append([]string{resultText}, errs...) {
		if m := cliMaxTurnsLimitRe.FindStringSubmatch(txt); len(m) >= 2 {
			if n, err := strconv.Atoi(m[1]); err == nil && n > 0 {
				return true, n
			}
		}
	}
	return true, 0
}

func (s *cliSession) handleResult(o map[string]any) {
	isErr, _ := o["is_error"].(bool)
	numTurns := cliNumTurns(o["num_turns"])
	resultText, _ := o["result"].(string)
	subtype, _ := o["subtype"].(string)
	errs := cliErrorsList(o["errors"])
	localCmd := cliTruthy(o["local_command"]) || cliTruthy(o["localCommand"])

	if !isErr && numTurns == 0 && !localCmd && strings.TrimSpace(resultText) == "" {
		s.opts.logf("remotecontrol: ignoring replay pseudo result (num_turns=0, empty)")
		return
	}

	s.curMu.Lock()
	t := s.cur
	if t == nil || t.sawResult {
		s.curMu.Unlock()
		return
	}
	ctxTimedOut := t.ctx != nil && errors.Is(t.ctx.Err(), context.DeadlineExceeded)
	interrupted := t.interrupted || (t.ctx != nil && t.ctx.Err() != nil)
	res := TurnRunResult{}
	if isErr {
		if interrupted && ctxTimedOut && (cancelReasonV1Enabled() || budget.Enabled()) {
			st, code, src, msg := termreason.ClassifyTurnEnd(t.ctx, t.ctx.Err(), termreason.TerminalInfo{Status: "failed", ErrText: resultText})
			if st == "" {
				st = "failed"
			}
			res.Status = st
			res.CancelReason = string(code)
			res.CancelSource = src
			res.ErrText = msg
			res.TimedOut = code == termreason.TurnTimeout || code == termreason.WallTimeout
		} else if interrupted {
			res.Status = "cancelled"
			res.ErrText = "interrupted by user"
		} else {
			res.Status = "failed"
			et := strings.TrimSpace(resultText)
			if et == "" && len(errs) > 0 {
				et = strings.Join(errs, "; ")
			}
			if et == "" {
				et = subtype
			}
			if et == "" {
				et = "claude turn failed"
			}
			if isMax, limit := cliMaxTurnsResult(subtype, resultText, errs); isMax {
				if limit <= 0 {
					limit = t.maxTurns
				}
				res.CancelReason = string(termreason.MaxTurns)
				res.CancelSource = termreason.DefaultSource(termreason.MaxTurns)
				if limit > 0 {
					res.ErrText = fmt.Sprintf("max_turns_exhausted:%d(limit=%d)", limit, limit)
				} else {
					res.ErrText = cliSanitizeLogLine(et)
				}
			} else {
				res.ErrText = cliSanitizeLogLine(et)
			}
		}
	} else {
		res.Status = "completed"
	}
	reply := strings.TrimSpace(resultText)
	if reply == "" && res.Status != "failed" {
		reply = strings.TrimSpace(t.deltaText.String())
		if reply == "" && len(t.replyParts) > 0 {
			reply = strings.Join(t.replyParts, "\n")
		}
	}
	if usage, ok := o["usage"].(map[string]any); ok {
		// Unified budget metric: non-cached input + output (cache_read excluded).
		res.InputTokens = cliNumTurns(usage["input_tokens"])
		res.OutputTokens = cliNumTurns(usage["output_tokens"])
	}
	res.Reply = reply
	res.NumTurns = numTurns
	if t.toolDigest != nil && t.toolCalls > 0 {
		res.ToolCalls = t.toolCalls
		res.ToolDigest = hex.EncodeToString(t.toolDigest.Sum(nil))
	}
	if res.Status == "completed" && res.NumTurns < 1 {
		res.NumTurns = 1
	}
	t.finish(res)
	s.cur = nil
	s.curMu.Unlock()
}

func (s *cliSession) sendControlAndWait(timeout time.Duration, subtype string, extra map[string]any) (map[string]any, bool) {
	reqID := cliNewUUID()
	ch := make(chan map[string]any, 1)
	s.ctrlMu.Lock()
	s.ctrlWaiters[reqID] = ch
	s.ctrlMu.Unlock()
	defer func() {
		s.ctrlMu.Lock()
		delete(s.ctrlWaiters, reqID)
		s.ctrlMu.Unlock()
	}()

	reqPayload := map[string]any{"subtype": subtype}
	for k, v := range extra {
		reqPayload[k] = v
	}
	err := s.writeLine(map[string]any{
		"type":       "control_request",
		"request_id": reqID,
		"request":    reqPayload,
	})
	if err != nil {
		return nil, false
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case m := <-ch:
		return m, true
	case <-timer.C:
		return nil, false
	}
}

func (s *cliSession) RunTurn(ctx context.Context, item OutboxItem) (TurnRunResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	s.turnSerial.Lock()
	defer s.turnSerial.Unlock()

	s.mu.Lock()
	if s.disposed {
		s.mu.Unlock()
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "claude session disposed"}, nil
	}
	cfgNow := s.opts.cfg
	s.mu.Unlock()

	turnBudget, berr := resolveTurnBudget(item.Budget, cfgNow)
	if berr != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: cliSanitizeLogLine(berr.Error())}, nil
	}
	desiredMaxTurns := cliDesiredMaxTurns(cfgNow, item.Budget)
	eb := item.ExplicitBudget
	if err := validateExplicitTurnBudget(eb); err != nil {
		return TurnRunResult{Status: "failed", NumTurns: 1, ErrText: cliSanitizeLogLine(err.Error())}, nil
	}
	if eb != nil {
		// ExplicitBudget 独立于 BUDGET_CONTRACT_V1 决定 --max-turns（unlimited→0 省略参数；MaxTurns>0→正整数）。
		switch {
		case eb.MaxTurnsUnlimited:
			desiredMaxTurns = 0
		case eb.MaxTurns > 0:
			desiredMaxTurns = eb.MaxTurns
		}
	}
	s.mu.Lock()
	s.spawnMaxTurns = desiredMaxTurns
	s.mu.Unlock()

	if err := s.ensureProcess(); err != nil {
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: cliSanitizeLogLine("start claude: " + err.Error())}, nil
	}

	budgetCtx := ctx
	cancelBudgetTimeout := func() {}
	if dur, tc := nativeTurnWallTimeout(turnBudget, eb); dur > 0 {
		budgetCtx, cancelBudgetTimeout = context.WithTimeoutCause(ctx, dur, tc)
	}
	defer cancelBudgetTimeout()
	ctx = budgetCtx

	t := &cliActiveTurn{
		item:       item,
		ctx:        ctx,
		doneCh:     make(chan struct{}),
		maxTurns:   desiredMaxTurns,
		toolDigest: sha256.New(),
	}
	s.curMu.Lock()
	if s.cur != nil {
		s.curMu.Unlock()
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "claude turn already active"}, nil
	}
	s.cur = t
	s.curMu.Unlock()

	clearCur := func() {
		s.curMu.Lock()
		if s.cur == t {
			s.cur = nil
		}
		s.curMu.Unlock()
	}

	rawLine, err := cliBuildUserLine(item.Text, item.Attachments)
	if err != nil {
		clearCur()
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "encode user message failed"}, nil
	}

	if fn := feishu.RCReserveHookFromContext(ctx); fn != nil {
		fn("rc-run-" + item.ItemID)
	}

	if err := s.writeRawLine(rawLine); err != nil {
		clearCur()
		s.stopProcess(1 * time.Second)
		return TurnRunResult{Status: "failed", NumTurns: 0, ErrText: "claude stdin write failed"}, nil
	}

	select {
	case <-t.doneCh:
		return t.result, nil
	case <-ctx.Done():
		s.curMu.Lock()
		t.interrupted = true
		if s.cur == t {
			s.cur = nil
		}
		s.curMu.Unlock()
		timeout := errors.Is(ctx.Err(), context.DeadlineExceeded)
		if cancelReasonV1Enabled() || timeout {
			st, code, src, msg := termreason.ClassifyTurnEnd(ctx, ctx.Err(), termreason.TerminalInfo{Status: "cancelled"})
			if st == "" {
				st = "cancelled"
			}
			out := TurnRunResult{Status: st, NumTurns: 1, CancelReason: string(code), CancelSource: src, ErrText: msg}
			if out.ErrText == "" {
				out.ErrText = "interrupted by user"
			}
			out.TimedOut = code == termreason.TurnTimeout || code == termreason.WallTimeout
			// 墙钟超时或非优雅取消（抢占/parent_cancel）都必须停掉仍在跑的 CLI 子进程，避免下一回合复用被旧回合污染的 stdio。
			s.stopProcess(1500 * time.Millisecond)
			return out, nil
		}
		s.stopProcess(1500 * time.Millisecond)
		return TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "interrupted by user"}, nil
	}
}

func (s *cliSession) Interrupt(ctx context.Context, mode string) error {
	if s.opts.onInterruptPending != nil {
		s.opts.onInterruptPending()
	}
	s.curMu.Lock()
	t := s.cur
	if t != nil {
		t.interrupted = true
	}
	s.curMu.Unlock()
	if t == nil {
		return nil
	}

	go func() {
		_, _ = s.sendControlAndWait(2500*time.Millisecond, "interrupt", nil)
	}()

	timer := time.NewTimer(2500 * time.Millisecond)
	defer timer.Stop()
	if ctx == nil {
		ctx = context.Background()
	}
	select {
	case <-t.doneCh:
		return nil
	case <-timer.C:
	case <-ctx.Done():
	}
	s.mu.Lock()
	pid := s.pid
	alive := s.alive
	s.mu.Unlock()
	if alive && pid > 0 {
		_ = syscall.Kill(-pid, syscall.SIGTERM)
		_ = syscall.Kill(pid, syscall.SIGTERM)
	}
	waitTimer := time.NewTimer(3 * time.Second)
	defer waitTimer.Stop()
	select {
	case <-t.doneCh:
		return nil
	case <-waitTimer.C:
		s.mu.Lock()
		pid = s.pid
		alive = s.alive
		s.mu.Unlock()
		if alive && pid > 0 {
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	case <-ctx.Done():
	}
	return nil
}

func (s *cliSession) SetPermissionMode(mode string) error {
	mode = strings.TrimSpace(mode)
	if mode == "" {
		return nil
	}
	s.mu.Lock()
	changed := s.permMode != mode
	s.permMode = mode
	alive := s.alive && s.cmd != nil
	applied := s.appliedPermMode
	s.mu.Unlock()
	if !alive {
		return nil
	}
	if !changed && applied == mode {
		return nil
	}
	_, ok := s.sendControlAndWait(2*time.Second, "set_permission_mode", map[string]any{"mode": mode})
	if ok {
		s.mu.Lock()
		s.appliedPermMode = mode
		s.mu.Unlock()
		return nil
	}
	if !s.curMuBusy() {
		s.stopProcess(1500 * time.Millisecond)
		_ = s.ensureProcess()
	}
	return nil
}

func (s *cliSession) curMuBusy() bool {
	s.curMu.Lock()
	defer s.curMu.Unlock()
	return s.cur != nil
}

func (s *cliSession) Inject(messageID, text string) bool {
	s.mu.Lock()
	alive := s.alive && s.cmd != nil
	s.mu.Unlock()
	if !alive {
		return false
	}
	if !s.curMuBusy() {
		return false
	}
	b, err := cliBuildUserLine(text, nil)
	if err != nil {
		return false
	}
	return s.writeRawLine(b) == nil
}

func (s *cliSession) stopProcess(grace time.Duration) {
	s.stdinMu.Lock()
	s.mu.Lock()
	stdin := s.stdin
	cmd := s.cmd
	doneCh := s.procDone
	s.stdin = nil
	s.stdinBuf = nil
	s.mu.Unlock()
	if stdin != nil {
		_ = stdin.Close()
	}
	s.stdinMu.Unlock()

	if cmd == nil {
		s.mu.Lock()
		s.alive = false
		s.pid = 0
		s.mu.Unlock()
		return
	}
	pid := cmd.Process.Pid
	_ = syscall.Kill(-pid, syscall.SIGTERM)
	_ = syscall.Kill(pid, syscall.SIGTERM)
	if doneCh != nil {
		t := time.NewTimer(grace)
		select {
		case <-doneCh:
			t.Stop()
		case <-t.C:
			t.Stop()
			_ = syscall.Kill(-pid, syscall.SIGKILL)
			_ = syscall.Kill(pid, syscall.SIGKILL)
			wt := time.NewTimer(2 * time.Second)
			select {
			case <-doneCh:
				wt.Stop()
			case <-wt.C:
				wt.Stop()
			}
		}
	}
	s.mu.Lock()
	if s.cmd == cmd {
		s.alive = false
		s.cmd = nil
		s.pid = 0
	}
	s.mu.Unlock()

	s.curMu.Lock()
	t := s.cur
	if t != nil {
		s.cur = nil
		t.finish(TurnRunResult{Status: "cancelled", NumTurns: 1, ErrText: "claude process stopped"})
	}
	s.curMu.Unlock()
}

func (s *cliSession) Dispose(ctx context.Context, kill bool) error {
	s.disposeOnce.Do(func() {
		s.mu.Lock()
		s.disposed = true
		s.mu.Unlock()
		s.stopProcess(2 * time.Second)
	})
	return nil
}

func (s *cliSession) HealthPid() (int, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pid, s.alive && s.cmd != nil
}
