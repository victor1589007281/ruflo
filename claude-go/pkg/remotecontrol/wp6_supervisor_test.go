package remotecontrol

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/types"
)

// wp6_supervisor_test.go — RunSupervisorCLI 参数校验、游标/队列持久化、bridge 重发现、token 轮换、结果恢复与跨进程 E2E。

func wp6WriteSSEText(w http.ResponseWriter, chunks []string, stopReason string) {
	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	write := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = w.Write(append([]byte("data: "), append(b, '\n')...))
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
	}
	write(types.StreamDelta{Type: "message_start",
		Message: &types.APIResponse{ID: "msg_wp6", Model: "wp6-sse-model",
			Usage: &types.Usage{InputTokens: 5, OutputTokens: 1}}})
	for i, c := range chunks {
		write(types.StreamDelta{Type: "content_block_start", Index: i,
			ContentBlock: &types.ContentBlock{Type: types.ContentBlockText}})
		write(types.StreamDelta{Type: "content_block_delta", Index: i,
			Delta: &types.DeltaContent{Type: "text_delta", Text: c}})
		write(types.StreamDelta{Type: "content_block_stop", Index: i})
	}
	write(types.StreamDelta{Type: "message_delta",
		Usage: &types.Usage{OutputTokens: 3},
		Delta: &types.DeltaContent{StopReason: stopReason}})
	write(types.StreamDelta{Type: "message_stop"})
}

func wp6NewSSEClient(baseURL string) *api.Client {
	c := api.NewClient(baseURL, "wp6-test-key", "wp6-sse-model")
	c.Protocol = api.ProtocolAnthropic
	c.Tag = "wp6-test"
	return c
}

func wp6WriteJSONFile0600(t *testing.T, path string, v any) {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	if err := cliWriteAtomic0600(path, b); err != nil {
		t.Fatal(err)
	}
}

func TestWP6SupervisorCLIFlagsAndExitCodes(t *testing.T) {
	dir := t.TempDir()
	cases := [][]string{
		nil,
		{},
		{"run"},
		{"run", "--session", "s1"},
		{"--session", "s1", "--state-dir", dir},
		{"--session", "s1", "--runner-id", "r1"},
		{"--session", "s1", "--state-dir", dir, "--runner-id", "r1", "--kind", "bogus"},
		{"--unknown-flag", "x"},
	}
	for _, args := range cases[:7] {
		if code := RunSupervisorCLI(args); code != 2 {
			t.Fatalf("RunSupervisorCLI(%v) = %d, want 2", args, code)
		}
	}
	if code := RunSupervisorCLI([]string{"--unknown-flag", "x"}); code != 2 {
		t.Fatalf("unknown flag exit code = %d, want 2", code)
	}
	if code := supervisorRun(context.Background(), supervisorOpts{sessionID: "", stateDir: ""}); code != 2 {
		t.Fatalf("supervisorRun missing fields exit code = %d, want 2", code)
	}
}

func TestWP6SupervisorStdinPartialQueueAndRediscovery(t *testing.T) {
	sid := wp6TestSID("wp6sup")
	stateDir := t.TempDir()
	cwd := t.TempDir()

	const tokenB = "wp6-test-token-bridgeB-77889900"
	tokenFile := filepath.Join(stateDir, sid+".bridge.token")
	if err := os.WriteFile(tokenFile, []byte(tokenB), 0600); err != nil {
		t.Fatal(err)
	}

	// SSE 假上游：记录收到的用户消息文本（粗略从请求体字符串匹配）。
	var sseMu sync.Mutex
	var sseBodies []string
	sseSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf, _ := io.ReadAll(r.Body)
		sseMu.Lock()
		sseBodies = append(sseBodies, string(buf))
		sseMu.Unlock()
		wp6WriteSSEText(w, []string{"native reply ", "ok"}, "end_turn")
	}))
	defer sseSrv.Close()

	// bridge A 始终 503（模拟 serve 重启下线）。
	bridgeA := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer bridgeA.Close()

	// bridge B 正常接收并记录批次。
	var bMu sync.Mutex
	var bBatches []BridgeIngestReq
	bridgeB := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("x-rc-token") != tokenB {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req BridgeIngestReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bMu.Lock()
		bBatches = append(bBatches, req)
		bMu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(BridgeIngestResp{OK: true, CommittedOffset: req.Offset})
	}))
	defer bridgeB.Close()

	// 预先写入一个“已消费”前缀 turn 命令（itemId = item-already-consumed）并将 stdinOffset 指向其后。
	prefixCmd, _ := json.Marshal(map[string]any{
		"cmd":  "turn",
		"item": map[string]any{"itemId": "item-already-consumed", "turnId": "t-already-consumed", "text": "PREFIX_MUST_NOT_RUN"},
	})
	prefixBytes := append(prefixCmd, '\n')
	stdinPath := filepath.Join(stateDir, sid+".stdin.log")
	if err := os.WriteFile(stdinPath, prefixBytes, 0600); err != nil {
		t.Fatal(err)
	}

	// 预写 supervisor.json（lastBatchSeq=2）与 state.json（RunnerOffset=5）→ 恢复后 lastBatchSeq >= 5。
	wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".supervisor.json"), supervisorCursor{
		SessionID:     sid,
		RunnerID:      "old-runner-id",
		StdinOffset:   uint64(len(prefixBytes)),
		LastBatchSeq:  2,
		AckedBatchSeq: 0,
	})
	stInit := DefaultPersistedState(sid)
	stInit.RunnerOffset = 5
	stInit.Config = SessionConfig{Model: "wp6-sse-model", Cwd: cwd, PermMode: "default"}
	wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".state.json"), stInit)

	// 预写两个未 ack 的旧批次（RunnerID 是上一代 old-runner-id）到 .ingest-queue.json。
	queueInit := []BridgeIngestReq{
		{
			SessionID: sid, RunnerID: "old-runner-id", Kind: "native", Offset: 1,
			Frames: []json.RawMessage{json.RawMessage(`{"type":"text_delta","turnId":"t-old","text":"unacked-1"}`)},
			Alive:  true,
		},
		{
			SessionID: sid, RunnerID: "old-runner-id", Kind: "native", Offset: 2,
			Frames: []json.RawMessage{json.RawMessage(`{"type":"text_delta","turnId":"t-old","text":"unacked-2"}`)},
			Alive:  true,
		},
	}
	wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".ingest-queue.json"), queueInit)

	bridgeURLFile := filepath.Join(stateDir, "bridge.url")
	if err := os.WriteFile(bridgeURLFile, []byte(bridgeA.URL+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	runDone := make(chan int, 1)
	go func() {
		runDone <- supervisorRun(ctx, supervisorOpts{
			sessionID:       sid,
			kind:            "native",
			stateDir:        stateDir,
			bridgeURL:       bridgeA.URL,
			runnerID:        "new-runner-id",
			tokenFile:       tokenFile,
			bridgeDiscovery: bridgeURLFile,
			nativeClient:    wp6NewSSEClient(sseSrv.URL),
		})
	}()
	t.Cleanup(func() {
		cancel()
		select {
		case <-runDone:
		case <-time.After(5 * time.Second):
		}
	})

	// 等 supervisor 确认 bridgeA 失败（queue 文件仍未弹出旧批次）。
	time.Sleep(350 * time.Millisecond)
	qb, err := os.ReadFile(filepath.Join(stateDir, sid+".ingest-queue.json"))
	if err != nil {
		t.Fatalf("read ingest-queue.json: %v", err)
	}
	if !bytes.Contains(qb, []byte("unacked-1")) {
		t.Fatalf("unacked batches were dropped while bridge A returned 503: %s", qb)
	}
	if bytes.Contains(qb, []byte(tokenB)) {
		t.Fatal("token leaked into .ingest-queue.json")
	}

	// 切换 bridge.url 到新端口 bridgeB → 触发 bridge 重发现与队列重发。
	if err := os.WriteFile(bridgeURLFile, []byte(bridgeB.URL), 0600); err != nil {
		t.Fatal(err)
	}

	wp6WaitFor(t, 5*time.Second, func() bool {
		bMu.Lock()
		defer bMu.Unlock()
		return len(bBatches) >= 3
	}, "bridgeB receives replayed + new batches")

	bMu.Lock()
	firstOffsets := []uint64{bBatches[0].Offset, bBatches[1].Offset}
	bMu.Unlock()
	if firstOffsets[0] != 1 || firstOffsets[1] != 2 {
		t.Fatalf("replayed queue offsets order = %v, want [1 2]", firstOffsets)
	}
	bMu.Lock()
	for i, b := range bBatches {
		if b.RunnerID != "new-runner-id" {
			t.Fatalf("batch %d RunnerID not stamped to current generation: %q", i, b.RunnerID)
		}
		if i > 0 && b.Offset <= bBatches[i-1].Offset {
			t.Fatalf("batch Offset not strictly increasing at index %d: %d after %d", i, b.Offset, bBatches[i-1].Offset)
		}
	}
	bMu.Unlock()
	// 恢复的 lastBatchSeq 受 state.json RunnerOffset=5 兜底 → 新批次 Offset 必须 >= 6。
	wp6WaitFor(t, 3*time.Second, func() bool {
		bMu.Lock()
		defer bMu.Unlock()
		for _, b := range bBatches {
			if b.Offset >= 6 {
				return true
			}
		}
		return false
	}, "new batch Offset >= state.RunnerOffset(5)+1")

	// 文件权限 0600。
	for _, p := range []string{filepath.Join(stateDir, sid+".supervisor.json"), filepath.Join(stateDir, sid+".ingest-queue.json")} {
		fi, err := os.Stat(p)
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("file %s mode != 0600: %v %v", p, fi, err)
		}
	}

	// .stdin.log 残行测试：先写半行，不消费不推进 stdinOffset；补齐后再推进精确字节数。
	turnLine, _ := json.Marshal(map[string]any{
		"cmd":    "turn",
		"item":   map[string]any{"itemId": "item-partial-1", "turnId": "t-partial-1", "text": "run partial turn"},
		"config": map[string]any{"model": "wp6-sse-model", "cwd": cwd, "permMode": "default"},
	})
	permLine := []byte(`{"cmd":"permMode","mode":"bypass"}`)
	trailingPartial := []byte(`{"cmd":"in`)

	f, err := os.OpenFile(stdinPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	half := len(turnLine) / 2
	if _, err := f.Write(turnLine[:half]); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	time.Sleep(250 * time.Millisecond)
	wp6ReadCursor := func() supervisorCursor {
		b, rerr := os.ReadFile(filepath.Join(stateDir, sid+".supervisor.json"))
		if rerr != nil {
			return supervisorCursor{}
		}
		var c supervisorCursor
		_ = json.Unmarshal(b, &c)
		return c
	}
	if c := wp6ReadCursor(); c.StdinOffset != uint64(len(prefixBytes)) {
		t.Fatalf("stdinOffset advanced on partial line: got %d want %d", c.StdinOffset, len(prefixBytes))
	}
	sseMu.Lock()
	for _, body := range sseBodies {
		if strings.Contains(body, "run partial turn") || strings.Contains(body, "PREFIX_MUST_NOT_RUN") {
			t.Fatalf("partial or already-consumed turn reached LLM: %s", body)
		}
	}
	sseMu.Unlock()

	// 写剩余半行 + 完整 permMode 行 + 未闭合残行。
	f, err = os.OpenFile(stdinPath, os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		t.Fatal(err)
	}
	rest := append(append(append([]byte{}, turnLine[half:]...), '\n'), permLine...)
	rest = append(rest, '\n')
	rest = append(rest, trailingPartial...)
	if _, err := f.Write(rest); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	wantOffset := uint64(len(prefixBytes) + len(turnLine) + 1 + len(permLine) + 1)
	wp6WaitFor(t, 3*time.Second, func() bool {
		return wp6ReadCursor().StdinOffset == wantOffset
	}, "stdinOffset exact byte progress including newline")

	// 等 __rc_turn_result 批次到达 bridgeB（独立单元素批次）。
	wp6WaitFor(t, 8*time.Second, func() bool {
		bMu.Lock()
		defer bMu.Unlock()
		for _, b := range bBatches {
			for _, raw := range b.Frames {
				if strings.Contains(string(raw), `"type":"__rc_turn_result"`) && strings.Contains(string(raw), `"t-partial-1"`) {
					return len(b.Frames) == 1
				}
			}
		}
		return false
	}, "__rc_turn_result single-element batch for t-partial-1")

	bMu.Lock()
	var resultOffset uint64
	var textDeltaOffset uint64
	sawTextDelta := false
	for _, b := range bBatches {
		for _, raw := range b.Frames {
			s := string(raw)
			if strings.Contains(s, `"type":"__rc_turn_result"`) && strings.Contains(s, `"t-partial-1"`) {
				resultOffset = b.Offset
				var frame map[string]any
				_ = json.Unmarshal(raw, &frame)
				if frame["status"] != "completed" || frame["reply"] != "native reply ok" || cliNumTurns(frame["numTurns"]) < 1 {
					t.Errorf("__rc_turn_result fields wrong: %s", s)
				}
				if frame["itemId"] != "item-partial-1" {
					t.Errorf("__rc_turn_result itemId wrong: %v", frame["itemId"])
				}
			}
			if strings.Contains(s, `"type":"text_delta"`) && strings.Contains(s, `"t-partial-1"`) {
				textDeltaOffset = b.Offset
				sawTextDelta = true
			}
		}
	}
	bMu.Unlock()
	if !sawTextDelta || resultOffset == 0 || textDeltaOffset >= resultOffset {
		t.Fatalf("frame ordering violation: textDeltaOffset=%d resultOffset=%d", textDeltaOffset, resultOffset)
	}

	// .last_result.json 已写且权限 0600、内容匹配。
	lrPath := filepath.Join(stateDir, sid+".last_result.json")
	lrFi, err := os.Stat(lrPath)
	if err != nil || lrFi.Mode().Perm() != 0600 {
		t.Fatalf(".last_result.json stat/mode: %v %v", lrFi, err)
	}
	lrB, _ := os.ReadFile(lrPath)
	if !strings.Contains(string(lrB), `"t-partial-1"`) || strings.Contains(string(lrB), tokenB) {
		t.Fatalf(".last_result.json content wrong: %s", lrB)
	}
	// .supervisor.json ackedBatchSeq 跟进。
	wp6WaitFor(t, 3*time.Second, func() bool {
		return wp6ReadCursor().AckedBatchSeq >= resultOffset
	}, "ackedBatchSeq updated after 200 OK")

	// 已完成 turn 重复投递同一 turnId/itemId → 直接重发缓存结果，不重复跑 LLM。
	sseMu.Lock()
	hitsBeforeDup := 0
	for _, body := range sseBodies {
		if strings.Contains(body, "run partial turn") {
			hitsBeforeDup++
		}
	}
	sseMu.Unlock()
	f, _ = os.OpenFile(stdinPath, os.O_WRONLY|os.O_APPEND, 0600)
	_, _ = f.Write(append([]byte("\n"), append(turnLine, '\n')...))
	_ = f.Close()

	wp6WaitFor(t, 3*time.Second, func() bool {
		bMu.Lock()
		defer bMu.Unlock()
		cnt := 0
		for _, b := range bBatches {
			for _, raw := range b.Frames {
				if strings.Contains(string(raw), `"type":"__rc_turn_result"`) && strings.Contains(string(raw), `"t-partial-1"`) {
					cnt++
				}
			}
		}
		return cnt >= 2
	}, "cached __rc_turn_result re-sent on duplicate turn command")
	sseMu.Lock()
	hitsAfterDup := 0
	for _, body := range sseBodies {
		if strings.Contains(body, "run partial turn") {
			hitsAfterDup++
		}
	}
	sseMu.Unlock()
	if hitsAfterDup != hitsBeforeDup {
		t.Fatalf("duplicate turn command executed engine again: before=%d after=%d", hitsBeforeDup, hitsAfterDup)
	}

	cancel()
	select {
	case code := <-runDone:
		if code != 0 {
			t.Fatalf("supervisorRun exit code on cancel = %d, want 0", code)
		}
	case <-time.After(8 * time.Second):
		t.Fatal("supervisorRun did not exit after cancel")
	}
}

func TestWP6SupervisorLastResultRecovery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		stateTID string
		busy     bool
		wantSend bool
	}{
		{"matching busy turn recovers", "t-rec-1", true, true},
		{"different turn id not recovered", "t-other", true, false},
		{"not busy not recovered", "t-rec-1", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid := wp6TestSID("wp6lr")
			stateDir := t.TempDir()
			tokenFile := filepath.Join(stateDir, sid+".bridge.token")
			_ = os.WriteFile(tokenFile, []byte("wp6-test-token-recovery-01"), 0600)

			var mu sync.Mutex
			var batches []BridgeIngestReq
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req BridgeIngestReq
				if err := json.NewDecoder(r.Body).Decode(&req); err == nil {
					mu.Lock()
					batches = append(batches, req)
					mu.Unlock()
				}
				_ = json.NewEncoder(w).Encode(BridgeIngestResp{OK: true, CommittedOffset: req.Offset})
			}))
			defer srv.Close()

			st := DefaultPersistedState(sid)
			st.Busy = tc.busy
			if tc.stateTID != "" {
				st.Turn = &TurnInfo{ID: tc.stateTID}
			}
			wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".state.json"), st)
			wp6WriteJSONFile0600(t, filepath.Join(stateDir, sid+".last_result.json"), supervisorLastResultFile{
				TurnID: "t-rec-1",
				ItemID: "it-rec-1",
				Result: TurnRunResult{Reply: "recovered final answer", NumTurns: 2, Status: "completed"},
				At:     time.Now(),
			})

			ctx, cancel := context.WithCancel(context.Background())
			doneCh := make(chan int, 1)
			go func() {
				doneCh <- supervisorRun(ctx, supervisorOpts{
					sessionID:    sid,
					kind:         "native",
					stateDir:     stateDir,
					bridgeURL:    srv.URL,
					runnerID:     "rid-rec",
					tokenFile:    tokenFile,
					nativeClient: wp6NewSSEClient("http://127.0.0.1:1"), // 恢复路径绝不调用 LLM
				})
			}()
			defer func() {
				cancel()
				<-doneCh
			}()

			check := func() bool {
				mu.Lock()
				defer mu.Unlock()
				for _, b := range batches {
					for _, raw := range b.Frames {
						if strings.Contains(string(raw), `"type":"__rc_turn_result"`) && strings.Contains(string(raw), `"t-rec-1"`) {
							return len(b.Frames) == 1
						}
					}
				}
				return false
			}
			if tc.wantSend {
				wp6WaitFor(t, 4*time.Second, check, "__rc_turn_result recovered from .last_result.json")
			} else {
				time.Sleep(500 * time.Millisecond)
				if check() {
					t.Fatal("unexpected __rc_turn_result recovery for non-matching state")
				}
			}
		})
	}
}

func TestWP6SupervisorTokenRotation401AndBridgeURLSwitch(t *testing.T) {
	sid := wp6TestSID("wp6tk")
	stateDir := t.TempDir()
	const tokOld = "wp6-test-token-old-aaaa1111"
	const tokNew = "wp6-test-token-new-bbbb2222"
	tokenFile := filepath.Join(stateDir, sid+".bridge.token")
	if err := os.WriteFile(tokenFile, []byte(tokOld), 0600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	var seenTokens []string
	var okOffsets []uint64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotTok := r.Header.Get("x-rc-token")
		mu.Lock()
		seenTokens = append(seenTokens, gotTok)
		mu.Unlock()
		if gotTok != tokNew {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req BridgeIngestReq
		_ = json.NewDecoder(r.Body).Decode(&req)
		mu.Lock()
		okOffsets = append(okOffsets, req.Offset)
		mu.Unlock()
		_ = json.NewEncoder(w).Encode(BridgeIngestResp{OK: true, CommittedOffset: req.Offset})
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	doneCh := make(chan int, 1)
	go func() {
		doneCh <- supervisorRun(ctx, supervisorOpts{
			sessionID:    sid,
			kind:         "native",
			stateDir:     stateDir,
			bridgeURL:    srv.URL,
			runnerID:     "rid-tok",
			tokenFile:    tokenFile,
			nativeClient: wp6NewSSEClient("http://127.0.0.1:1"),
		})
	}()
	defer func() { cancel(); <-doneCh }()

	// 先让旧 token 被拒至少 2 次（首次 401 立即重试仍 401），再轮换 token 文件。
	wp6WaitFor(t, 4*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(seenTokens) >= 2
	}, "401s with old token")
	if err := os.WriteFile(tokenFile, []byte(tokNew), 0600); err != nil {
		t.Fatal(err)
	}
	wp6WaitFor(t, 4*time.Second, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(okOffsets) >= 1
	}, "ingest accepted after token rotation (401 retry path)")

	mu.Lock()
	firstTwoOld := len(seenTokens) >= 2 && seenTokens[0] == tokOld && seenTokens[1] == tokOld
	mu.Unlock()
	if !firstTwoOld {
		t.Fatal("expected first 401 attempt and immediate retry with old token")
	}
}

func TestWP6DetachedSupervisorCrossProcessE2E(t *testing.T) {
	sid := wp6TestSID("wp6e2e")
	dir := t.TempDir()
	store, err := NewStateStore(dir, sid)
	if err != nil {
		t.Fatal(err)
	}
	tok, err := store.BridgeToken()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.Update(func(s *PersistedState) {
		s.OwnerApp = "wp6-e2e-app"
		s.OwnerKey = "wp6-e2e-owner"
	}); err != nil {
		t.Fatal(err)
	}

	// 假 claude 脚本：转调测试二进制的 fake-claude 模式（绝不访问真实 claude / LLM）。
	testBin, err := filepath.Abs(os.Args[0])
	if err != nil {
		testBin = os.Args[0]
	}
	scriptPath := filepath.Join(dir, "fake-claude.sh")
	script := fmt.Sprintf("#!/bin/sh\nexport GO_WANT_HELPER_PROCESS=1\nexec %q -test.run=TestWP6HelperProcess -- fake-claude \"$@\"\n", testBin)
	if err := os.WriteFile(scriptPath, []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_BIN", scriptPath)
	t.Setenv("GO_WANT_HELPER_PROCESS", "1")

	// 真实 httptest 内部桥：把 ingest 交给 WP6 注册的路由 handler（dispatchDetachedIngest）。
	var bridgeMu sync.Mutex
	var reqsSeen []BridgeIngestReq
	var sawUnhandledNormal int32
	bridgeSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/internal/rc/ingest" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if r.Header.Get("x-rc-token") != tok {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var req BridgeIngestReq
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		bridgeMu.Lock()
		reqsSeen = append(reqsSeen, req)
		bridgeMu.Unlock()
		resp, handled := dispatchDetachedIngest(r.Context(), sid, req)
		if !handled {
			atomic.AddInt32(&sawUnhandledNormal, 1)
			resp = BridgeIngestResp{OK: true, CommittedOffset: req.Offset}
		}
		_ = json.NewEncoder(w).Encode(resp)
	}))
	defer bridgeSrv.Close()
	if err := os.WriteFile(filepath.Join(dir, "bridge.url"), []byte(bridgeSrv.URL+"\n"), 0600); err != nil {
		t.Fatal(err)
	}

	// spawn hook：用测试二进制运行真实 RunSupervisorCLI（剥离 rc-supervisor/run 兼容性一并覆盖）。
	supervisorSpawnHookForTest = func(args []string, stdout, stderr *os.File) (*exec.Cmd, error) {
		full := append([]string{"-test.run=TestWP6HelperProcess", "--", "supervisor"}, args...)
		cmd := exec.Command(os.Args[0], full...)
		cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "CLAUDE_BIN="+scriptPath)
		return cmd, nil
	}
	t.Cleanup(func() { supervisorSpawnHookForTest = nil })

	emits := &wp6EmitRec{}
	cfg := SessionConfig{Executor: ExecutorClaudeCLI, RunnerMode: RunnerModeDetached, PermMode: "default", Model: "wp6-e2e-model", Cwd: t.TempDir()}
	deps := RunnerDeps{
		SessionID:  sid,
		Store:      store,
		BridgeURL:  bridgeSrv.URL,
		BinaryPath: testBin,
		Emit:       emits.emit(),
		Logf:       func(string, ...any) {},
	}
	p := detachedNewProxy(deps, cfg, "claude-cli")
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	if err := p.Start(ctx); err != nil {
		t.Fatalf("proxy.Start cross-process spawn: %v", err)
	}
	supPid := p.pid
	t.Cleanup(func() {
		_ = syscall.Kill(-supPid, syscall.SIGKILL)
		_ = syscall.Kill(supPid, syscall.SIGKILL)
	})

	res, err := p.RunTurn(ctx, OutboxItem{TurnID: "t-e2e-1", ItemID: "it-e2e-1", Text: "hello cross process"})
	if err != nil || res.Status != "completed" || res.Reply != "reply:hello cross process" || res.NumTurns < 1 {
		t.Fatalf("cross-process RunTurn result = %+v err=%v", res, err)
	}

	// 过程帧已 emit，且不含 __rc_ 或 turn_start/turn_done；不含 token。
	emitted := emits.snapshot()
	sawDelta := false
	for _, e := range emitted {
		if e.Type == "__rc_turn_result" || e.Type == "__rc_ready" || e.Type == MsgTurnStart || e.Type == MsgTurnDone {
			t.Fatalf("forbidden frame emitted to deps.Emit: %+v", e)
		}
		if e.Type == MsgTextDelta && e.Fields["text"] == "delta:hello cross process" && e.Fields["turnId"] == "t-e2e-1" {
			sawDelta = true
		}
	}
	if !sawDelta {
		t.Fatalf("expected text_delta emitted from cross-process turn: %+v", emitted)
	}

	wp6WaitFor(t, 3*time.Second, func() bool {
		st, _ := store.Load()
		return st != nil && st.RunnerOffset > 0
	}, "state.json RunnerOffset advanced via ingest")

	// Offset 严格递增批次序号。
	bridgeMu.Lock()
	var offsets []uint64
	for _, r := range reqsSeen {
		offsets = append(offsets, r.Offset)
	}
	bridgeMu.Unlock()
	for i := 1; i < len(offsets); i++ {
		if offsets[i] <= offsets[i-1] {
			t.Fatalf("ingest Offset not monotonically increasing: %v", offsets)
		}
	}

	// stdout.log 只包含 claude 子进程原始 JSON 行（supervisor 绝未往 stdout 打日志/横幅）。
	outB, _ := os.ReadFile(filepath.Join(dir, sid+".stdout.log"))
	for _, line := range strings.Split(strings.TrimSpace(string(outB)), "\n") {
		if strings.TrimSpace(line) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(line), &m); err != nil || m["type"] == nil {
			t.Fatalf("non-JSON / non-protocol line found in .stdout.log: %q", line)
		}
	}

	// 权限与 token 红线：.mcp.json / runner.json 0600，token 不出现在任何落盘日志/json 中。
	for _, fn := range []string{sid + ".mcp.json", sid + ".runner.json", sid + ".supervisor.json"} {
		fi, err := os.Stat(filepath.Join(dir, fn))
		if err != nil || fi.Mode().Perm() != 0600 {
			t.Fatalf("file %s mode check failed: %v %v", fn, fi, err)
		}
	}
	for _, fn := range []string{sid + ".stdout.log", sid + ".stderr.log", sid + ".mcp.json", sid + ".supervisor.json"} {
		b, _ := os.ReadFile(filepath.Join(dir, fn))
		if bytes.Contains(b, []byte(tok)) {
			t.Fatalf("bridge token leaked into %s", fn)
		}
	}

	// Dispose(true) → 写 shutdown → supervisor 自行清理 claude 子进程并退出 0 → runner.json 删除。
	if err := p.Dispose(ctx, true); err != nil {
		t.Fatalf("Dispose(true): %v", err)
	}
	wp6WaitFor(t, 5*time.Second, func() bool {
		return !detachedProcAlive(supPid, p.procStart)
	}, "real supervisor subprocess exited after shutdown command")
	if m, _ := store.RunnerMeta(); m != nil {
		t.Fatal("runner.json still exists after cross-process Dispose(true)")
	}
	// 干净退出校验：supervisor stderr 无 panic/fatal 日志（cmd.Wait 由 startSpawn 后台回收，不并发读 ProcessState）。
	errB, _ := os.ReadFile(filepath.Join(dir, sid+".stderr.log"))
	if bytes.Contains(errB, []byte("panic:")) || bytes.Contains(errB, []byte("SIGABRT")) {
		t.Fatalf("supervisor crashed on shutdown: %s", string(errB))
	}
}
