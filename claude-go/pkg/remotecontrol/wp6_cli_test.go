package remotecontrol

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
	"github.com/anthropic/claude-go/pkg/feishu"
	"github.com/anthropic/claude-go/pkg/termreason"
)

// wp6_cli_test.go — Claude CLI stream-json 解析、argv/.mcp.json/resume 规则与离线假进程测试。

func wp6TestSID(prefix string) string {
	return prefix + strings.ReplaceAll(cliNewUUID()[:13], "-", "")
}

func TestWP6HelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	sep := -1
	for i, a := range os.Args {
		if a == "--" {
			sep = i
			break
		}
	}
	if sep < 0 || sep+1 >= len(os.Args) {
		fmt.Fprintln(os.Stderr, "wp6 helper: missing -- <mode>")
		os.Exit(2)
	}
	mode := os.Args[sep+1]
	rest := os.Args[sep+2:]
	switch mode {
	case "fake-claude":
		os.Exit(wp6FakeClaudeMain(rest))
	case "supervisor":
		os.Exit(RunSupervisorCLI(rest))
	default:
		fmt.Fprintln(os.Stderr, "wp6 helper: unknown mode "+mode)
		os.Exit(2)
	}
}

// wp6FakeClaudeMain 模拟 Claude CLI stream-json stdio 协议（纯本地内存，绝不触网）。
func wp6FakeClaudeMain(args []string) int {
	sessionID := "11111111-2222-4333-8444-555555555555"
	for i, a := range args {
		if a == "--session-id" && i+1 < len(args) {
			sessionID = args[i+1]
		}
	}
	writeMeta := func() {
		if out := os.Getenv("WP6_FAKE_CLAUDE_META"); out != "" {
			meta := map[string]any{
				"args": args,
				"envFlags": map[string]bool{
					"hasCLAUDECODE":            wp6EnvHas("CLAUDECODE"),
					"hasCLAUDE_PID":            wp6EnvHas("CLAUDE_PID"),
					"hasCLAUDE_SESSION_ID":     wp6EnvHas("CLAUDE_CODE_SESSION_ID"),
					"hasCLAUDE_CODE_MAX_TURNS": wp6EnvHas("CLAUDE_CODE_MAX_TURNS"),
				},
			}
			if b, err := json.Marshal(meta); err == nil {
				_ = os.WriteFile(out, b, 0600)
			}
		}
	}
	writeMeta()

	exitMark := os.Getenv("WP6_FAKE_CLAUDE_EXIT_MARK")
	defer func() {
		if exitMark != "" {
			if f, err := os.OpenFile(exitMark, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600); err == nil {
				_, _ = f.WriteString("exit\n")
				_ = f.Close()
			}
		}
	}()

	enc := json.NewEncoder(os.Stdout)
	writeObj := func(m map[string]any) {
		_ = enc.Encode(m)
	}
	writeObj(map[string]any{
		"type":       "system",
		"subtype":    "init",
		"session_id": sessionID,
		"model":      "wp6-fake-model",
	})

	extractUserText := func(o map[string]any) string {
		msg, _ := o["message"].(map[string]any)
		content, _ := msg["content"].([]any)
		for _, c := range content {
			if m, ok := c.(map[string]any); ok {
				if t, _ := m["type"].(string); t == "text" {
					s, _ := m["text"].(string)
					return s
				}
			}
		}
		return ""
	}

	sc := bufio.NewScanner(os.Stdin)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	hangActive := false
	for sc.Scan() {
		line := bytes.TrimSpace(sc.Bytes())
		if len(line) == 0 {
			continue
		}
		var o map[string]any
		if err := json.Unmarshal(line, &o); err != nil {
			continue
		}
		typ, _ := o["type"].(string)
		switch typ {
		case "control_request":
			req, _ := o["request"].(map[string]any)
			sub, _ := req["subtype"].(string)
			rid, _ := o["request_id"].(string)
			writeObj(map[string]any{
				"type": "control_response",
				"response": map[string]any{
					"request_id": rid,
					"subtype":    "success",
					"mode":       req["mode"],
				},
			})
			if sub == "interrupt" && hangActive {
				hangActive = false
				writeObj(map[string]any{
					"type":      "result",
					"is_error":  true,
					"subtype":   "error_during_execution",
					"num_turns": 1,
					"result":    "Interrupted by user",
				})
			}
		case "user":
			text := extractUserText(o)
			if hangActive {
				// HANG 期间收到的 steer 只回显 delta，不结束当前回合。
				writeObj(map[string]any{
					"type":  "stream_event",
					"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "steer-ack:" + text}},
				})
				continue
			}
			switch {
			case strings.HasPrefix(text, "MAXTURNS"):
				writeObj(map[string]any{
					"type":      "result",
					"is_error":  true,
					"subtype":   "error_max_turns",
					"num_turns": 1,
					"result":    "",
					"errors":    []any{"Reached maximum number of turns (1)"},
				})
			case strings.HasPrefix(text, "HANG"):
				hangActive = true
				writeObj(map[string]any{
					"type":  "stream_event",
					"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "hang-started"}},
				})
			case strings.HasPrefix(text, "TOOL"):
				writeObj(map[string]any{
					"type":    "assistant",
					"message": map[string]any{"role": "assistant", "content": []any{map[string]any{"type": "tool_use", "id": "tu_wp6_1", "name": "Bash", "input": map[string]any{"command": "echo wp6"}}}},
				})
				writeObj(map[string]any{
					"type":    "user",
					"message": map[string]any{"role": "user", "content": []any{map[string]any{"type": "tool_result", "tool_use_id": "tu_wp6_1", "content": []any{map[string]any{"type": "text", "text": "wp6\n"}}, "is_error": false}}},
				})
				writeObj(map[string]any{"type": "result", "is_error": false, "num_turns": 2, "result": "reply:" + text})
			default:
				writeObj(map[string]any{
					"type":  "stream_event",
					"event": map[string]any{"type": "content_block_delta", "delta": map[string]any{"type": "text_delta", "text": "delta:" + text}},
				})
				writeObj(map[string]any{"type": "result", "is_error": false, "num_turns": 1, "result": "reply:" + text})
			}
		}
	}
	return 0
}

func wp6EnvHas(key string) bool {
	prefix := key + "="
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, prefix) {
			return true
		}
	}
	return false
}

func wp6FindArgValue(args []string, flagName string) (string, bool) {
	for i, a := range args {
		if a == flagName && i+1 < len(args) {
			return args[i+1], true
		}
	}
	return "", false
}

func wp6HasArg(args []string, flagName string) bool {
	for _, a := range args {
		if a == flagName {
			return true
		}
	}
	return false
}

func TestWP6ClaudeCLIStreamParsing(t *testing.T) {
	storeDir := t.TempDir()
	sid := wp6TestSID("wp6parse")
	type emitted struct {
		mt string
		f  map[string]any
	}
	var mu sync.Mutex
	var got []emitted
	cs := cliNewSession(cliSessionOpts{
		sessionID: sid,
		storeDir:  storeDir,
		emit: func(mt string, f map[string]any) {
			mu.Lock()
			got = append(got, emitted{mt: mt, f: f})
			mu.Unlock()
		},
	})

	newTurn := func(id string) *cliActiveTurn {
		tr := &cliActiveTurn{
			item:   OutboxItem{TurnID: id, ItemID: "item-" + id},
			ctx:    context.Background(),
			doneCh: make(chan struct{}),
		}
		cs.curMu.Lock()
		cs.cur = tr
		cs.curMu.Unlock()
		return tr
	}

	// init session_id 持久化到 <sid>.claude-session（0600）。
	cs.handleLine([]byte(`{"type":"system","subtype":"init","session_id":"aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee","model":"wp6-model-obs"}`))
	rawSID, err := os.ReadFile(cliClaudeSessionIDPath(storeDir, sid))
	if err != nil || strings.TrimSpace(string(rawSID)) != "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee" {
		t.Fatalf("claude session id not persisted: %v", err)
	}
	csF, err := os.Stat(cliClaudeSessionIDPath(storeDir, sid))
	if err != nil || csF.Mode().Perm() != 0600 {
		t.Fatalf(".claude-session mode != 0600: %v %v", csF, err)
	}

	tr := newTurn("turn-parse-1")
	cs.handleLine([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hello "}}}`))
	cs.handleLine([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"ponder"}}}`))
	cs.handleLine([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{\"a\":"}}}`))
	cs.handleLine([]byte(`{"type":"assistant","message":{"model":"wp6-model-obs","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":"{\"command\":\"ls -la\"}"},{"type":"text","text":"Hello block"}]}}`))
	cs.handleLine([]byte(`{"type":"user","message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"toolu_1","is_error":true,"content":[{"type":"text","text":"partA"},{"type":"text","text":"partB"}]}]}}`))

	// 伪 result（num_turns=0 空 result）必须忽略，不触发回合结束。
	cs.handleLine([]byte(`{"type":"result","is_error":false,"num_turns":0,"result":""}`))
	select {
	case <-tr.doneCh:
		t.Fatal("pseudo result closed turn doneCh")
	case <-time.After(20 * time.Millisecond):
	}

	// local_command 的 num_turns=0 不被伪 result 过滤吞掉。
	// control_response 分发到 request_id 对应 waiter。
	ctrlCh := make(chan map[string]any, 1)
	cs.ctrlMu.Lock()
	cs.ctrlWaiters["req-wp6-1"] = ctrlCh
	cs.ctrlMu.Unlock()
	cs.handleLine([]byte(`{"type":"control_response","response":{"request_id":"req-wp6-1","subtype":"success","mode":"bypass"}}`))
	select {
	case m := <-ctrlCh:
		if m["subtype"] != "success" || m["mode"] != "bypass" {
			t.Fatalf("control_response payload mismatch: %v", m)
		}
	case <-time.After(time.Second):
		t.Fatal("control_response not delivered to waiter")
	}

	cs.handleLine([]byte(`{"type":"result","is_error":false,"num_turns":2,"result":"  final answer  "}`))
	select {
	case <-tr.doneCh:
	case <-time.After(time.Second):
		t.Fatal("real result did not close doneCh")
	}
	if tr.result.Status != "completed" || tr.result.NumTurns != 2 || tr.result.Reply != "final answer" {
		t.Fatalf("unexpected turn result: %+v", tr.result)
	}

	mu.Lock()
	frames1 := append([]emitted(nil), got...)
	mu.Unlock()
	byType := map[string][]map[string]any{}
	for _, e := range frames1 {
		byType[e.mt] = append(byType[e.mt], e.f)
	}
	if len(byType[MsgTextDelta]) != 1 || byType[MsgTextDelta][0]["text"] != "Hello " || byType[MsgTextDelta][0]["turnId"] != "turn-parse-1" {
		t.Fatalf("text_delta frames = %+v", byType[MsgTextDelta])
	}
	if len(byType[MsgThinkingDelta]) != 1 || byType[MsgThinkingDelta][0]["text"] != "ponder" {
		t.Fatalf("thinking_delta frames = %+v", byType[MsgThinkingDelta])
	}
	if len(byType[MsgToolStart]) != 1 {
		t.Fatalf("tool_start count = %d, want 1 (input_json_delta must be ignored)", len(byType[MsgToolStart]))
	}
	tsFields := byType[MsgToolStart][0]
	if tsFields["toolUseId"] != "toolu_1" || tsFields["name"] != "Bash" || tsFields["turnId"] != "turn-parse-1" {
		t.Fatalf("tool_start fields = %+v", tsFields)
	}
	if m, ok := tsFields["input"].(map[string]any); !ok || m["command"] != "ls -la" {
		t.Fatalf("tool_start input not parsed from JSON string: %#v", tsFields["input"])
	}
	if len(byType[MsgToolDone]) != 1 {
		t.Fatalf("tool_done count = %d", len(byType[MsgToolDone]))
	}
	tdFields := byType[MsgToolDone][0]
	if tdFields["toolUseId"] != "toolu_1" || tdFields["isError"] != true || tdFields["content"] != "partApartB" || tdFields["turnId"] != "turn-parse-1" {
		t.Fatalf("tool_done fields = %+v", tdFields)
	}
	rawMarshal, _ := json.Marshal(frames1)
	for _, bad := range []string{`"tool_use_id"`, `"is_error"`, `"turn_id"`} {
		if bytes.Contains(rawMarshal, []byte(bad)) {
			t.Fatalf("frame contains non-camelCase key %s: %s", bad, string(rawMarshal))
		}
	}
}

func TestWP6ClaudeCLIResultFallbackAndError(t *testing.T) {
	cs := cliNewSession(cliSessionOpts{sessionID: wp6TestSID("wp6res"), storeDir: t.TempDir()})
	newTurn := func(id string) *cliActiveTurn {
		tr := &cliActiveTurn{item: OutboxItem{TurnID: id}, ctx: context.Background(), doneCh: make(chan struct{})}
		cs.curMu.Lock()
		cs.cur = tr
		cs.curMu.Unlock()
		return tr
	}
	// 非 0 num_turns 空 result → 回退 deltaText，NumTurns >= 1。
	tr := newTurn("t-fallback")
	cs.handleLine([]byte(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"from delta"}}}`))
	cs.handleLine([]byte(`{"type":"result","is_error":false,"num_turns":1,"result":"   "}`))
	<-tr.doneCh
	if tr.result.Status != "completed" || tr.result.Reply != "from delta" || tr.result.NumTurns < 1 {
		t.Fatalf("fallback result mismatch: %+v", tr.result)
	}

	// replyParts 回退（无 delta 时取 assistant text block，不重复 emit text_delta）。
	tr2 := newTurn("t-parts")
	cs.handleLine([]byte(`{"type":"assistant","message":{"content":[{"type":"text","text":"part one"},{"type":"text","text":"part two"}]}}`))
	cs.handleLine([]byte(`{"type":"result","is_error":false,"num_turns":1,"result":""}`))
	<-tr2.doneCh
	if tr2.result.Reply != "part one\npart two" {
		t.Fatalf("replyParts fallback = %q", tr2.result.Reply)
	}

	// 失败 result（敏感 token 脱敏）。
	trFail := newTurn("t-fail")
	cs.handleLine([]byte(`{"type":"result","is_error":true,"num_turns":1,"result":"boom token=secretValue123"}`))
	<-trFail.doneCh
	if trFail.result.Status != "failed" || strings.Contains(trFail.result.ErrText, "secretValue123") {
		t.Fatalf("failed result mismatch or token leaked: %+v", trFail.result)
	}

	// interrupted 标记 → cancelled（而非 interrupted，防 turn.go 映射 failed）。
	trCancel := newTurn("t-cancel")
	trCancel.interrupted = true
	cs.handleLine([]byte(`{"type":"result","is_error":true,"subtype":"error_during_execution","num_turns":1,"result":"interrupted"}`))
	<-trCancel.doneCh
	if trCancel.result.Status != "cancelled" {
		t.Fatalf("interrupted result status = %q, want cancelled", trCancel.result.Status)
	}

	// ctx 取消时 result 也映射 cancelled。
	ctxCancel, cancelNow := context.WithCancel(context.Background())
	trCtx := newTurn("t-ctx")
	trCtx.ctx = ctxCancel
	cancelNow()
	cs.handleLine([]byte(`{"type":"result","is_error":true,"num_turns":1,"result":"aborted"}`))
	<-trCtx.doneCh
	if trCtx.result.Status != "cancelled" {
		t.Fatalf("ctx cancelled status = %q, want cancelled", trCtx.result.Status)
	}
}

func TestWP6ClaudeCLIArgsMcpAndResume(t *testing.T) {
	storeDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("CLAUDE_GO_LLM_GATEWAY", "")

	const fakeToken = "wp6-test-token-supersecret-9f8e7d6c"
	sid := wp6TestSID("wp6mcp")
	tokenFile := filepath.Join(storeDir, sid+".bridge.token")
	if err := os.WriteFile(tokenFile, []byte(fakeToken), 0600); err != nil {
		t.Fatal(err)
	}

	mcpPath, err := cliWriteMCPConfig(storeDir, sid, "/tmp/wp6-fake-bin/claude-go", "http://127.0.0.1:34567/", tokenFile)
	if err != nil {
		t.Fatalf("cliWriteMCPConfig: %v", err)
	}
	fi, err := os.Stat(mcpPath)
	if err != nil || fi.Mode().Perm() != 0600 {
		t.Fatalf(".mcp.json mode = %v, err=%v (want 0600)", fi.Mode().Perm(), err)
	}
	mcpBytes, err := os.ReadFile(mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(mcpBytes, []byte(fakeToken)) || bytes.Contains(mcpBytes, []byte("supersecret")) {
		t.Fatal(".mcp.json leaked bridge token value")
	}
	var mcpObj map[string]any
	if err := json.Unmarshal(mcpBytes, &mcpObj); err != nil {
		t.Fatalf(".mcp.json not valid JSON: %v", err)
	}
	servers, _ := mcpObj["mcpServers"].(map[string]any)
	rcSrv, _ := servers["rc"].(map[string]any)
	if rcSrv == nil || rcSrv["command"] != "/tmp/wp6-fake-bin/claude-go" {
		t.Fatalf(".mcp.json missing rc server command: %v", mcpObj)
	}
	argsList, _ := rcSrv["args"].([]any)
	argsStr := fmt.Sprint(argsList)
	for _, want := range []string{"rc-mcp-server", "--session", sid, "--bridge-url", "http://127.0.0.1:34567", "--token-file", tokenFile} {
		if !strings.Contains(argsStr, want) {
			t.Fatalf(".mcp.json args missing %q: %s", want, argsStr)
		}
	}

	if got := cliEscapeCwd("/a/b_c"); got != "-a-b-c" {
		t.Fatalf("cliEscapeCwd(/a/b_c) = %q, want -a-b-c", got)
	}

	cwd := filepath.Join(t.TempDir(), "proj_a")
	if err := os.MkdirAll(cwd, 0755); err != nil {
		t.Fatal(err)
	}

	cfgDefault := SessionConfig{PermMode: "default", Model: "wp6-model-x"}
	argsDef, err := cliBuildArgs(cfgDefault, cwd, sid, storeDir, mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, must := range []string{"--permission-prompt-tool", cliPermTool, "--strict-mcp-config", "--model", "--disallowedTools", "AskUserQuestion", "--mcp-config"} {
		if !wp6HasArg(argsDef, must) {
			t.Fatalf("default args missing %q: %v", must, argsDef)
		}
	}
	if v, ok := wp6FindArgValue(argsDef, "--permission-prompt-tool"); !ok || v != "mcp__rc__permission_prompt" {
		t.Fatalf("permission-prompt-tool value wrong: %v", argsDef)
	}
	if strings.Contains(strings.Join(argsDef, " "), fakeToken) {
		t.Fatal("argv leaked token")
	}
	sidUUID, ok := wp6FindArgValue(argsDef, "--session-id")
	if !ok || !cliIsValidUUID(sidUUID) {
		t.Fatalf("expected --session-id <uuid>, got %v", argsDef)
	}
	if wp6HasArg(argsDef, "--resume") {
		t.Fatal("unexpected --resume without transcript")
	}
	uuidFi, err := os.Stat(filepath.Join(storeDir, sid+".claude-uuid"))
	if err != nil || uuidFi.Mode().Perm() != 0600 {
		t.Fatalf(".claude-uuid mode wrong: %v %v", uuidFi, err)
	}

	argsByp, err := cliBuildArgs(SessionConfig{PermMode: "bypass"}, cwd, sid, storeDir, mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if !wp6HasArg(argsByp, "--dangerously-skip-permissions") || wp6HasArg(argsByp, "--permission-prompt-tool") {
		t.Fatalf("bypass args wrong: %v", argsByp)
	}
	if !wp6HasArg(argsByp, "--disallowedTools") || !wp6HasArg(argsByp, "AskUserQuestion") {
		t.Fatalf("bypass missing disallowedTools AskUserQuestion: %v", argsByp)
	}

	argsDont, err := cliBuildArgs(SessionConfig{PermMode: "dontAsk"}, cwd, sid, storeDir, mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := wp6FindArgValue(argsDont, "--permission-mode"); !ok || v != "dontAsk" {
		t.Fatalf("dontAsk mode flag missing: %v", argsDont)
	}
	if !wp6HasArg(argsDont, "--disallowedTools") {
		t.Fatal("dontAsk missing --disallowedTools")
	}

	// 创建 transcript → --resume 在参数末尾且优先使用 .claude-session 的 session_id。
	claudeSID := "12345678-9abc-4def-8abc-def012345678"
	if err := cliWriteAtomic0600(cliClaudeSessionIDPath(storeDir, sid), []byte(claudeSID+"\n")); err != nil {
		t.Fatal(err)
	}
	bucketDir := filepath.Join(homeDir, ".claude", "projects", cliEscapeCwd(cwd))
	if err := os.MkdirAll(bucketDir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucketDir, claudeSID+".jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	argsRes, err := cliBuildArgs(cfgDefault, cwd, sid, storeDir, mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if len(argsRes) < 2 || argsRes[len(argsRes)-2] != "--resume" || argsRes[len(argsRes)-1] != claudeSID {
		t.Fatalf("resume args tail wrong: %v", argsRes)
	}

	sid2 := wp6TestSID("wp6res2")
	u2 := cliSessionUUID(storeDir, sid2)
	if err := os.WriteFile(filepath.Join(bucketDir, u2+".jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	argsRes2, err := cliBuildArgs(cfgDefault, cwd, sid2, storeDir, mcpPath)
	if err != nil {
		t.Fatal(err)
	}
	if argsRes2[len(argsRes2)-2] != "--resume" || argsRes2[len(argsRes2)-1] != u2 {
		t.Fatalf("initial uuid resume mismatch: %v", argsRes2)
	}

	// 子进程 env 清理嵌套 Claude Code 标记。
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_PID", "12345")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "nested-session-id")
	t.Setenv("ANTHROPIC_MODEL", "outer-model-should-be-dropped")
	env := cliChildEnv()
	for _, kv := range env {
		for _, banned := range []string{"CLAUDECODE=", "CLAUDE_PID=", "CLAUDE_CODE_SESSION_ID=", "ANTHROPIC_MODEL="} {
			if strings.HasPrefix(kv, banned) {
				t.Fatalf("child env contains banned key %q", kv)
			}
		}
	}

	imgPath := filepath.Join(t.TempDir(), "pic.png")
	_ = os.WriteFile(imgPath, []byte{0x89, 0x50, 0x4e, 0x47}, 0600)
	line, err := cliBuildUserLine("hello prompt", []Attachment{
		{Type: "image", MimeType: "image/png", Path: imgPath},
		{Type: "file", Name: "note.txt", Text: "note body"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var userObj map[string]any
	_ = json.Unmarshal(line, &userObj)
	msg := userObj["message"].(map[string]any)
	blocks := msg["content"].([]any)
	if len(blocks) != 3 {
		t.Fatalf("user content blocks = %d, want 3", len(blocks))
	}
	if blocks[0].(map[string]any)["type"] != "text" || blocks[1].(map[string]any)["type"] != "image" {
		t.Fatalf("user block order wrong: %v", blocks)
	}
}

func wp6ReadMetaArgs(path string) ([]string, map[string]bool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	var m struct {
		Args     []string        `json:"args"`
		EnvFlags map[string]bool `json:"envFlags"`
	}
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, nil, err
	}
	return m.Args, m.EnvFlags, nil
}

func wp6WaitFor(t *testing.T, timeout time.Duration, cond func() bool, msg string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !cond() {
		t.Fatal("timeout waiting for: " + msg)
	}
}

func TestWP6ClaudeCLISessionLiveHelper(t *testing.T) {
	storeDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_PID", "9999")
	t.Setenv("CLAUDE_CODE_SESSION_ID", "outer-session-should-strip")
	metaPath := filepath.Join(storeDir, "child-meta.json")
	exitMark := filepath.Join(storeDir, "child-exit.log")
	t.Setenv("WP6_FAKE_CLAUDE_META", metaPath)
	t.Setenv("WP6_FAKE_CLAUDE_EXIT_MARK", exitMark)

	sid := wp6TestSID("wp6live")
	cwd := t.TempDir()
	bu := "http://127.0.0.1:34567"
	tokenFile := filepath.Join(storeDir, sid+".bridge.token")
	const tok = "wp6-test-token-livetoken-001"
	if err := os.WriteFile(tokenFile, []byte(tok), 0600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var frames []map[string]any
	frameNotify := make(chan struct{}, 16)
	cs := cliNewSession(cliSessionOpts{
		sessionID:  sid,
		storeDir:   storeDir,
		cfg:        SessionConfig{PermMode: "default", Model: "wp6-live-model", Cwd: cwd},
		binPath:    os.Args[0],
		extraArgs:  []string{"-test.run=TestWP6HelperProcess", "--", "fake-claude"},
		tokenFile:  tokenFile,
		bridgeURL:  bu,
		mcpBinPath: "/tmp/wp6-fake-bin/claude-go",
		emit: func(mt string, f map[string]any) {
			mu.Lock()
			c := map[string]any{"type": mt}
			for k, v := range f {
				c[k] = v
			}
			frames = append(frames, c)
			mu.Unlock()
			select {
			case frameNotify <- struct{}{}:
			default:
			}
		},
	})
	defer func() { _ = cs.Dispose(context.Background(), true) }()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := cs.Start(ctx); err != nil {
		t.Fatalf("cliSession.Start: %v", err)
	}
	pid1, alive := cs.HealthPid()
	if !alive || pid1 <= 0 {
		t.Fatalf("HealthPid after Start = %d, %v", pid1, alive)
	}

	wp6WaitFor(t, 3*time.Second, func() bool {
		_, _, err := wp6ReadMetaArgs(metaPath)
		return err == nil
	}, "child meta file written")

	mcpData, _ := os.ReadFile(filepath.Join(storeDir, sid+".mcp.json"))
	if bytes.Contains(mcpData, []byte(tok)) || !bytes.Contains(mcpData, []byte(bu)) {
		t.Fatalf(".mcp.json bridge url or token invariant broken: %s", mcpData)
	}

	hookRunIDs := []string{}
	ctxHook := feishu.WithRCReserveHook(ctx, func(runID string) {
		mu.Lock()
		hookRunIDs = append(hookRunIDs, runID)
		mu.Unlock()
	})
	res1, err := cs.RunTurn(ctxHook, OutboxItem{TurnID: "t-live-1", ItemID: "item-live-1", Text: "hello cli"})
	if err != nil || res1.Status != "completed" || res1.Reply != "reply:hello cli" || res1.NumTurns != 1 {
		t.Fatalf("turn1 result = %+v err=%v", res1, err)
	}
	if len(hookRunIDs) != 1 || hookRunIDs[0] != "rc-run-item-live-1" {
		t.Fatalf("reserve hook runIDs = %v", hookRunIDs)
	}
	pidAfter1, _ := cs.HealthPid()
	if pidAfter1 != pid1 {
		t.Fatalf("process respawned unexpectedly on normal turn: %d -> %d", pid1, pidAfter1)
	}

	res2, err := cs.RunTurn(ctx, OutboxItem{TurnID: "t-live-2", ItemID: "item-live-2", Text: "TOOL please"})
	if err != nil || res2.Status != "completed" || res2.NumTurns != 2 {
		t.Fatalf("tool turn result = %+v err=%v", res2, err)
	}
	mu.Lock()
	var sawToolStart, sawToolDone bool
	for _, f := range frames {
		if f["type"] == MsgToolStart && f["toolUseId"] == "tu_wp6_1" {
			sawToolStart = true
		}
		if f["type"] == MsgToolDone && f["toolUseId"] == "tu_wp6_1" {
			sawToolDone = true
		}
	}
	mu.Unlock()
	if !sawToolStart || !sawToolDone {
		t.Fatalf("missing tool frames from live helper: start=%v done=%v", sawToolStart, sawToolDone)
	}

	// 权限模式热切换（control_request/control_response 往返）。
	t0 := time.Now()
	if err := cs.SetPermissionMode("bypass"); err != nil {
		t.Fatalf("SetPermissionMode: %v", err)
	}
	if time.Since(t0) > 1900*time.Millisecond {
		t.Fatalf("SetPermissionMode took too long (%v) — control_response not matched", time.Since(t0))
	}

	// 空闲 Inject 返回 false。
	if cs.Inject("m-idle", "steer when idle") {
		t.Fatal("Inject when idle must return false")
	}

	// HANG 回合：Inject 生效，Interrupt 取消回合。
	turnResCh := make(chan TurnRunResult, 1)
	go func() {
		r, _ := cs.RunTurn(ctx, OutboxItem{TurnID: "t-live-hang", ItemID: "item-hang", Text: "HANG until interrupted"})
		turnResCh <- r
	}()
	wp6WaitFor(t, 3*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		for _, f := range frames {
			if f["text"] == "hang-started" {
				return true
			}
		}
		return false
	}, "hang-started delta from helper")

	if !cs.Inject("m-steer-1", "steer while running") {
		t.Fatal("Inject during active turn should return true")
	}
	if err := cs.Interrupt(ctx, "interrupt"); err != nil {
		t.Fatalf("Interrupt: %v", err)
	}
	select {
	case hr := <-turnResCh:
		if hr.Status != "cancelled" {
			t.Fatalf("interrupted turn status = %q, want cancelled (%+v)", hr.Status, hr)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("RunTurn did not return after Interrupt")
	}

	// bridgeURL 变化：立即重写 .mcp.json，下一回合边界重启子进程并带 --resume。
	uuidForResume := cliResumeUUID(storeDir, sid)
	bucketDir := filepath.Join(homeDir, ".claude", "projects", cliEscapeCwd(cwd))
	if err := os.MkdirAll(bucketDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucketDir, uuidForResume+".jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	bu2 := "http://127.0.0.1:34999"
	cs.setBridgeURL(bu2)
	mcpAfterSwitch, _ := os.ReadFile(filepath.Join(storeDir, sid+".mcp.json"))
	if !bytes.Contains(mcpAfterSwitch, []byte(bu2)) {
		t.Fatalf(".mcp.json not rewritten on setBridgeURL: %s", mcpAfterSwitch)
	}
	pidBeforeRespawn, _ := cs.HealthPid()
	_ = os.Remove(metaPath)

	res3, err := cs.RunTurn(ctx, OutboxItem{TurnID: "t-live-3", ItemID: "item-live-3", Text: "after bridge switch"})
	if err != nil || res3.Status != "completed" {
		t.Fatalf("turn after bridge switch failed: %+v err=%v", res3, err)
	}
	pidAfterSwitch, aliveAfter := cs.HealthPid()
	if !aliveAfter || pidAfterSwitch == pidBeforeRespawn {
		t.Fatalf("expected respawn on bridge url change: before=%d after=%d", pidBeforeRespawn, pidAfterSwitch)
	}
	args3, envFlags3, err := wp6ReadMetaArgs(metaPath)
	if err != nil {
		t.Fatalf("read respawned child meta: %v", err)
	}
	if len(args3) < 2 || args3[len(args3)-2] != "--resume" || args3[len(args3)-1] != uuidForResume {
		t.Fatalf("respawn args missing trailing --resume %s: %v", uuidForResume, args3)
	}
	if envFlags3["hasCLAUDECODE"] || envFlags3["hasCLAUDE_PID"] || envFlags3["hasCLAUDE_SESSION_ID"] {
		t.Fatalf("child env leaked nesting vars: %v", envFlags3)
	}
	if strings.Contains(fmt.Sprint(args3), tok) {
		t.Fatal("child argv contains bridge token")
	}

	// Dispose 幂等且杀掉子进程。
	if err := cs.Dispose(ctx, false); err != nil {
		t.Fatalf("Dispose: %v", err)
	}
	if _, alive := cs.HealthPid(); alive {
		t.Fatal("cliSession still alive after Dispose")
	}
	if err := cs.Dispose(ctx, true); err != nil {
		t.Fatalf("second Dispose must be nil: %v", err)
	}
}

func TestWP6ClaudeCLIBudgetContractArgsEnvAndResult(t *testing.T) {
	r3SetFlags(t, true, true, false)
	storeDir := t.TempDir()
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")
	t.Setenv("CLAUDECODE", "1")
	t.Setenv("CLAUDE_CODE_MAX_TURNS", "99")
	metaPath := filepath.Join(storeDir, "child-meta.json")
	t.Setenv("WP6_FAKE_CLAUDE_META", metaPath)

	sid := wp6TestSID("wp6bud")
	cwd := t.TempDir()
	tokenFile := filepath.Join(storeDir, sid+".bridge.token")
	bu := "http://127.0.0.1:34567"
	// 纯参数/环境判定：bounded 才传 --max-turns，unlimited/inherit 省略参数。
	bounded := r3BoundedBudget(budget.SourceAPIRequest, 7, -1, -1)
	unlim := r3BoundedBudget(budget.SourceAPIRequest, 0, -1, -1)
	if got := cliDesiredMaxTurns(SessionConfig{}, bounded); got != 7 {
		t.Fatalf("bounded desired max turns = %d want 7", got)
	}
	if got := cliDesiredMaxTurns(SessionConfig{}, unlim); got != 0 {
		t.Fatalf("unlimited desired max turns = %d want 0", got)
	}
	if got := cliDesiredMaxTurns(SessionConfig{}, budget.New(budget.SourceAPIRequest)); got != 0 {
		t.Fatalf("inherit desired max turns = %d want 0", got)
	}
	argsB, err := cliBuildArgsWithMaxTurns(SessionConfig{PermMode: "default", Model: "m"}, cwd, sid, storeDir, "/tmp/mcp.json", 7)
	if err != nil {
		t.Fatal(err)
	}
	if v, ok := wp6FindArgValue(argsB, "--max-turns"); !ok || v != "7" {
		t.Fatalf("bounded args missing --max-turns 7: %v", argsB)
	}
	argsU, _ := cliBuildArgsWithMaxTurns(SessionConfig{PermMode: "default", Model: "m"}, cwd, sid, storeDir, "/tmp/mcp.json", 0)
	if wp6HasArg(argsU, "--max-turns") {
		t.Fatalf("unlimited args must omit --max-turns: %v", argsU)
	}
	env := cliChildEnv()
	for _, kv := range env {
		if strings.HasPrefix(kv, "CLAUDE_CODE_MAX_TURNS=") {
			t.Fatalf("child env must strip inherited CLAUDE_CODE_MAX_TURNS: %q", kv)
		}
	}

	cs := cliNewSession(cliSessionOpts{
		sessionID:  sid,
		storeDir:   storeDir,
		cfg:        SessionConfig{PermMode: "default", Model: "wp6-budget-model", Cwd: cwd, Budget: bounded},
		binPath:    os.Args[0],
		extraArgs:  []string{"-test.run=TestWP6HelperProcess", "--", "fake-claude"},
		tokenFile:  tokenFile,
		bridgeURL:  bu,
		mcpBinPath: "/tmp/wp6-fake-bin/claude-go",
	})
	defer func() { _ = cs.Dispose(context.Background(), true) }()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	if err := cs.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	wp6WaitFor(t, 3*time.Second, func() bool { _, _, err := wp6ReadMetaArgs(metaPath); return err == nil }, "initial meta")
	args1, envFlags1, err := wp6ReadMetaArgs(metaPath)
	if err != nil || wp6FindArgValueValue(args1, "--max-turns") != "7" {
		t.Fatalf("initial spawn args missing --max-turns 7: %v err=%v", args1, err)
	}
	if envFlags1["hasCLAUDE_CODE_MAX_TURNS"] {
		t.Fatalf("initial spawn leaked CLAUDE_CODE_MAX_TURNS env: %v", envFlags1)
	}
	res1, err := cs.RunTurn(ctx, OutboxItem{TurnID: "tb-1", ItemID: "ib-1", Text: "hello bounded"})
	if err != nil || res1.Status != "completed" {
		t.Fatalf("bounded turn = %+v err=%v", res1, err)
	}
	pid1, _ := cs.HealthPid()

	// 下一回合显式 unlimited：回合边界重启子进程，参数省略 --max-turns（并带 --resume）。
	uuidForResume := cliResumeUUID(storeDir, sid)
	bucketDir := filepath.Join(homeDir, ".claude", "projects", cliEscapeCwd(cwd))
	if err := os.MkdirAll(bucketDir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(bucketDir, uuidForResume+".jsonl"), []byte("{}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(metaPath)
	resU, err := cs.RunTurn(ctx, OutboxItem{TurnID: "tb-2", ItemID: "ib-2", Text: "hello unlimited", Budget: unlim})
	if err != nil || resU.Status != "completed" {
		t.Fatalf("unlimited turn = %+v err=%v", resU, err)
	}
	pid2, alive := cs.HealthPid()
	if !alive || pid2 == pid1 {
		t.Fatalf("expected respawn on budget change: pid1=%d pid2=%d", pid1, pid2)
	}
	args2, _, err := wp6ReadMetaArgs(metaPath)
	if err != nil {
		t.Fatalf("meta after budget respawn: %v", err)
	}
	if wp6HasArg(args2, "--max-turns") {
		t.Fatalf("unlimited respawn must omit --max-turns: %v", args2)
	}
	if len(args2) < 2 || args2[len(args2)-2] != "--resume" || args2[len(args2)-1] != uuidForResume {
		t.Fatalf("respawn args tail wrong: %v", args2)
	}

	// CLI result subtype error_max_turns → failed + max_turns 归因。
	oneTurn := r3BoundedBudget(budget.SourceAPIRequest, 1, -1, -1)
	_ = os.Remove(metaPath)
	resMax, err := cs.RunTurn(ctx, OutboxItem{TurnID: "tb-3", ItemID: "ib-3", Text: "MAXTURNS now", Budget: oneTurn})
	if err != nil {
		t.Fatalf("maxturns turn err: %v", err)
	}
	if resMax.Status != "failed" || resMax.CancelReason != string(termreason.MaxTurns) {
		t.Fatalf("max_turns result = %+v want failed/max_turns", resMax)
	}
	if !strings.Contains(resMax.ErrText, "max_turns_exhausted:1") {
		t.Fatalf("max_turns ErrText = %q", resMax.ErrText)
	}
	args3, _, _ := wp6ReadMetaArgs(metaPath)
	if v, ok := wp6FindArgValue(args3, "--max-turns"); !ok || v != "1" {
		t.Fatalf("bounded=1 respawn missing --max-turns 1: %v", args3)
	}

	// 回合 context 超时 → failed + turn_timeout + TimedOut，且停止仍运行的子进程。
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer shortCancel()
	resTO, err := cs.RunTurn(shortCtx, OutboxItem{TurnID: "tb-4", ItemID: "ib-4", Text: "HANG timeout", Budget: unlim})
	if err != nil {
		t.Fatalf("timeout turn err: %v", err)
	}
	if resTO.Status != "failed" || resTO.CancelReason != string(termreason.TurnTimeout) || !resTO.TimedOut {
		t.Fatalf("timeout result = %+v want failed/turn_timeout/timedOut", resTO)
	}
	if _, alive := cs.HealthPid(); alive {
		t.Fatal("timeout turn should stop still-running claude process")
	}
}

func wp6FindArgValueValue(args []string, flagName string) string {
	v, _ := wp6FindArgValue(args, flagName)
	return v
}
