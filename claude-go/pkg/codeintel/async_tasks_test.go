package codeintel

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func doAsyncHTTP(t *testing.T, client *http.Client, method, url string, body interface{}) (int, http.Header, []byte) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal body: %v", err)
		}
		rdr = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s failed: %v", method, url, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, resp.Header, raw
}

func decodeMap(t *testing.T, raw []byte) map[string]interface{} {
	t.Helper()
	var m map[string]interface{}
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("response is not valid JSON (%q): %v", string(raw), err)
	}
	return m
}

func pollAsyncState(t *testing.T, client *http.Client, base, taskID string, wantStates ...string) map[string]interface{} {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		code, _, raw := doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks/"+taskID, nil)
		if code != http.StatusOK {
			t.Fatalf("GET task %s status=%d body=%s", taskID, code, string(raw))
		}
		m := decodeMap(t, raw)
		st, _ := m["state"].(string)
		for _, w := range wantStates {
			if st == w {
				return m
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	_, _, raw := doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks/"+taskID, nil)
	t.Fatalf("task %s did not reach states %v in time; last=%s", taskID, wantStates, string(raw))
	return nil
}

func TestAsyncTasksWhitelistIdempotencyAndLifecycle(t *testing.T) {
	srv := NewMCPServerV2("")
	srv.IndexBaseDir = t.TempDir()

	var execCount atomic.Int32
	release := make(chan struct{})
	srv.AsyncExecutor = func(ctx context.Context, name string, args map[string]any) (string, bool, error) {
		execCount.Add(1)
		select {
		case <-release:
			return "indexed:" + name, false, nil
		case <-ctx.Done():
			return "", true, ctx.Err()
		}
	}
	t.Cleanup(func() { _ = srv.Close() })

	ts := httptest.NewServer(srv.buildHTTPMux())
	defer ts.Close()
	client := ts.Client()
	base := ts.URL

	// 非白名单工具 -> 400 JSON
	code, hdr, raw := doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_query", "idempotencyKey": "q1", "arguments": map[string]interface{}{},
	})
	if code != http.StatusBadRequest || hdr.Get("Content-Type") == "" {
		t.Fatalf("non-whitelist tool expected 400, got %d %s", code, string(raw))
	}
	if decodeMap(t, raw)["error"] == nil {
		t.Fatalf("400 body must carry JSON error: %s", string(raw))
	}

	// 缺 idempotencyKey -> 400 JSON
	code, _, raw = doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_init",
	})
	if code != http.StatusBadRequest {
		t.Fatalf("missing idempotencyKey expected 400, got %d %s", code, string(raw))
	}

	// 并发同 key 提交 -> 全部返回同一 taskId，底层只执行一次
	const N = 12
	taskIDs := make([]string, N)
	var wg sync.WaitGroup
	for i := 0; i < N; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			c, _, b := doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
				"name": "code_intel_init", "idempotencyKey": "build-1",
				"arguments": map[string]interface{}{"repo_path": "/tmp/repo"},
			})
			if c != http.StatusAccepted {
				t.Errorf("POST async expected 202, got %d body=%s", c, string(b))
				return
			}
			m := decodeMap(t, b)
			taskIDs[idx], _ = m["taskId"].(string)
			if m["state"] != "running" || m["tool"] != "code_intel_init" || m["startedAt"] == nil {
				t.Errorf("202 payload mismatch: %#v", m)
			}
		}(i)
	}
	wg.Wait()
	for i := 1; i < N; i++ {
		if taskIDs[i] == "" || taskIDs[i] != taskIDs[0] {
			t.Fatalf("idempotent concurrent submissions returned different taskIds: %v", taskIDs)
		}
	}
	taskID := taskIDs[0]

	// running 期间同 key 再提交也不新建
	code, _, raw = doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_init", "idempotencyKey": "build-1",
	})
	if code != http.StatusAccepted || decodeMap(t, raw)["taskId"] != taskID {
		t.Fatalf("running idempotency hit expected same taskId 202, got %d %s", code, string(raw))
	}
	// running 时 resultText 可为空但字段在，isError=false
	_, _, raw = doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks/"+taskID, nil)
	runningView := decodeMap(t, raw)
	if _, ok := runningView["resultText"]; !ok {
		t.Fatalf("GET running view missing resultText field: %#v", runningView)
	}
	if runningView["isError"] != false || runningView["finishedAt"] != nil {
		t.Fatalf("running view isError/finishedAt wrong: %#v", runningView)
	}

	close(release)
	doneView := pollAsyncState(t, client, base, taskID, "done")
	if doneView["isError"] != false || doneView["resultText"] != "indexed:code_intel_init" || doneView["finishedAt"] == nil {
		t.Fatalf("done view wrong: %#v", doneView)
	}

	// done 后同 key 幂等返回原任务，不重复执行
	code, _, raw = doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_init", "idempotencyKey": "build-1",
	})
	if code != http.StatusAccepted || decodeMap(t, raw)["taskId"] != taskID {
		t.Fatalf("done idempotency hit expected same taskId, got %d %s", code, string(raw))
	}
	if execCount.Load() != 1 {
		t.Fatalf("idempotency must execute underlying tool once, got %d executions", execCount.Load())
	}

	// 按 idempotencyKey 反查成功
	code, _, raw = doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks?idempotencyKey=build-1", nil)
	if code != http.StatusOK || decodeMap(t, raw)["taskId"] != taskID {
		t.Fatalf("GET by idempotencyKey failed: %d %s", code, string(raw))
	}

	// code_intel_update 白名单放行
	srv.AsyncExecutor = func(ctx context.Context, name string, args map[string]any) (string, bool, error) {
		return "updated", false, nil
	}
	code, _, raw = doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_update", "idempotencyKey": "upd-1",
	})
	if code != http.StatusAccepted {
		t.Fatalf("code_intel_update expected 202, got %d %s", code, string(raw))
	}
	updID := decodeMap(t, raw)["taskId"].(string)
	pollAsyncState(t, client, base, updID, "done")
}

func TestAsyncTasksCancelErrorRetryAndJSON404(t *testing.T) {
	srv := NewMCPServerV2("")
	srv.IndexBaseDir = t.TempDir()
	ts := httptest.NewServer(srv.buildHTTPMux())
	defer ts.Close()
	client := ts.Client()
	base := ts.URL

	var attempts atomic.Int32
	srv.AsyncExecutor = func(ctx context.Context, name string, args map[string]any) (string, bool, error) {
		switch attempts.Add(1) {
		case 1:
			<-ctx.Done()
			return "", true, ctx.Err()
		case 2:
			return "gitnexus boom", true, nil
		case 3:
			return "", true, errors.New("hard framework error")
		default:
			return "recovered", false, nil
		}
	}
	defer func() { _ = srv.Close() }()

	submit := func(key string) string {
		c, _, b := doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks", map[string]interface{}{
			"name": "code_intel_update", "idempotencyKey": key,
		})
		if c != http.StatusAccepted {
			t.Fatalf("submit %s status %d body %s", key, c, string(b))
		}
		return decodeMap(t, b)["taskId"].(string)
	}

	// 1) cancel -> cancelled
	id1 := submit("retry-key")
	c, _, _ := doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks/"+id1+"/cancel", nil)
	if c != http.StatusOK {
		t.Fatalf("cancel status = %d, want 200", c)
	}
	m := pollAsyncState(t, client, base, id1, "cancelled")
	if m["isError"] != true {
		t.Fatalf("cancelled task isError should be true: %#v", m)
	}

	// 2) cancelled 同 key 新建新 taskId -> isError=true 工具失败 -> error
	id2 := submit("retry-key")
	if id2 == id1 {
		t.Fatalf("cancelled idempotencyKey should allow new taskId, got same %s", id2)
	}
	m2 := pollAsyncState(t, client, base, id2, "error")
	if m2["resultText"] != "gitnexus boom" || m2["isError"] != true {
		t.Fatalf("error state resultText wrong: %#v", m2)
	}

	// 3) error 同 key 再新建 -> 执行器返回非 nil err -> error
	id3 := submit("retry-key")
	if id3 == id2 || id3 == id1 {
		t.Fatalf("expected fresh taskId after error, got %s", id3)
	}
	m3 := pollAsyncState(t, client, base, id3, "error")
	if m3["resultText"] != "hard framework error" {
		t.Fatalf("err.Error() expected in resultText: %#v", m3)
	}

	// 4) 再新建 -> done
	id4 := submit("retry-key")
	m4 := pollAsyncState(t, client, base, id4, "done")
	if m4["resultText"] != "recovered" {
		t.Fatalf("done resultText wrong: %#v", m4)
	}

	// cancel 不存在的任务 -> JSON 404
	code, hdr, raw := doAsyncHTTP(t, client, http.MethodPost, base+"/mcp/v1/async/tasks/nonexistent-task/cancel", nil)
	if code != http.StatusNotFound {
		t.Fatalf("cancel nonexistent expected 404, got %d", code)
	}
	assertJSONNotFound(t, hdr, raw)
}

func assertJSONNotFound(t *testing.T, hdr http.Header, raw []byte) {
	t.Helper()
	ct := hdr.Get("Content-Type")
	if len(ct) < 16 || ct[:16] != "application/json" {
		t.Fatalf("expected application/json 404, got Content-Type %q body %q", ct, string(raw))
	}
	m := decodeMap(t, raw)
	if m["code"] != "task_not_found" || m["error"] == nil {
		t.Fatalf("404 JSON missing task_not_found code: %#v", m)
	}
}

func TestAsyncTasks404DistinctionAndHealthAndSSE(t *testing.T) {
	srv := NewMCPServerV2("")
	srv.IndexBaseDir = t.TempDir()
	ts := httptest.NewServer(srv.buildHTTPMux())
	defer ts.Close()
	client := ts.Client()
	base := ts.URL

	// 已注册前缀下找不到 task -> JSON 404
	code, hdr, raw := doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks/no-such-id", nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", code)
	}
	assertJSONNotFound(t, hdr, raw)

	// 按 idempotencyKey 查不到 -> JSON 404
	code, hdr, raw = doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks?idempotencyKey=absent", nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 for unknown idempotencyKey, got %d", code)
	}
	assertJSONNotFound(t, hdr, raw)

	// 前缀下未知子路由 -> JSON 404
	code, hdr, raw = doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/async/tasks/abc/unknown-action", nil)
	if code != http.StatusNotFound {
		t.Fatalf("expected 404 for sub route, got %d", code)
	}
	assertJSONNotFound(t, hdr, raw)

	// 未注册路由 -> 标准库纯文本 "404 page not found\n"
	for _, path := range []string{"/mcp/v1/async/tasksXYZ", "/mcp/v1/async/unknown", "/mcp/v1/not-a-route"} {
		code, hdr, raw = doAsyncHTTP(t, client, http.MethodGet, base+path, nil)
		if code != http.StatusNotFound {
			t.Fatalf("%s expected 404, got %d", path, code)
		}
		if hdr.Get("Content-Type") != "text/plain; charset=utf-8" || string(raw) != "404 page not found\n" {
			t.Fatalf("%s expected plain-text 404 page not found, got ct=%q body=%q", path, hdr.Get("Content-Type"), string(raw))
		}
	}

	// health: asyncTasks:true 且原有字段不变
	code, _, raw = doAsyncHTTP(t, client, http.MethodGet, base+"/mcp/v1/health", nil)
	if code != http.StatusOK {
		t.Fatalf("health status %d", code)
	}
	hm := decodeMap(t, raw)
	if hm["asyncTasks"] != true || hm["ok"] != true || hm["version"] != "2026-07-28" || hm["time"] == nil {
		t.Fatalf("health contract broken: %#v", hm)
	}

	// SSE transport 也挂载 async 路由（使用临时 127.0.0.1:0 端口，Run 后立即 Stop）
	sseTr := NewSSETransport("127.0.0.1:0").(*sseTransport)
	sseDone := make(chan error, 1)
	go func() { sseDone <- sseTr.Run(srv) }()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if sseTr.Addr() != "127.0.0.1:0" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	code, _, raw = doAsyncHTTP(t, http.DefaultClient, http.MethodGet, "http://"+sseTr.Addr()+"/mcp/v1/health", nil)
	if code != http.StatusOK || decodeMap(t, raw)["asyncTasks"] != true {
		t.Fatalf("SSE health missing asyncTasks: %d %s", code, string(raw))
	}
	code, hdr, raw = doAsyncHTTP(t, http.DefaultClient, http.MethodGet, "http://"+sseTr.Addr()+"/mcp/v1/async/tasks/missing", nil)
	if code != http.StatusNotFound {
		t.Fatalf("SSE async task route not mounted: %d %s", code, string(raw))
	}
	assertJSONNotFound(t, hdr, raw)
	_ = sseTr.Stop(t.Context())
	<-sseDone
}

func TestAsyncTasksRestartMarksInterruptedAndPersists0600(t *testing.T) {
	baseDir := t.TempDir()
	srv1 := NewMCPServerV2("")
	srv1.IndexBaseDir = baseDir

	block := make(chan struct{})
	started := make(chan struct{})
	srv1.AsyncExecutor = func(ctx context.Context, name string, args map[string]any) (string, bool, error) {
		close(started)
		select {
		case <-block:
			return "done", false, nil
		case <-ctx.Done():
			return "", true, ctx.Err()
		}
	}
	ts1 := httptest.NewServer(srv1.buildHTTPMux())
	defer ts1.Close()

	_, _, raw := doAsyncHTTP(t, ts1.Client(), http.MethodPost, ts1.URL+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_init", "idempotencyKey": "boot-1",
	})
	taskID := decodeMap(t, raw)["taskId"].(string)
	<-started

	// 直接模拟进程被杀（不 cancel 任务），新建同 IndexBaseDir 的实例重启加载
	srv2 := NewMCPServerV2("")
	srv2.IndexBaseDir = baseDir
	ts2 := httptest.NewServer(srv2.buildHTTPMux())
	defer ts2.Close()
	defer func() {
		close(block)
		_ = srv1.Close()
		_ = srv2.Close()
	}()

	code, _, raw := doAsyncHTTP(t, ts2.Client(), http.MethodGet, ts2.URL+"/mcp/v1/async/tasks/"+taskID, nil)
	if code != http.StatusOK {
		t.Fatalf("restarted server GET status %d body %s", code, string(raw))
	}
	m := decodeMap(t, raw)
	if m["state"] != "interrupted" || m["isError"] != true {
		t.Fatalf("expected interrupted after restart, got %#v", m)
	}

	// 磁盘文件同步标为 interrupted，且权限 0600
	p := filepath.Join(baseDir, "async-tool-tasks", taskID+".json")
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatalf("task file missing: %v", err)
	}
	if fi.Mode().Perm() != 0o600 {
		t.Fatalf("task file perm = %o, want 600", fi.Mode().Perm())
	}
	fm := decodeMap(t, mustReadFile(t, p))
	if fm["state"] != "interrupted" {
		t.Fatalf("persisted state after restart = %v, want interrupted", fm["state"])
	}

	// 同 idempotencyKey 查询也能拿到（指向 interrupted，进而允许重跑）
	code, _, raw = doAsyncHTTP(t, ts2.Client(), http.MethodGet, ts2.URL+"/mcp/v1/async/tasks?idempotencyKey=boot-1", nil)
	if code != http.StatusOK || decodeMap(t, raw)["taskId"] != taskID {
		t.Fatalf("idempotency lookup after restart failed: %d %s", code, string(raw))
	}
	srv2.AsyncExecutor = func(ctx context.Context, name string, args map[string]any) (string, bool, error) {
		return "rebuilt", false, nil
	}
	code, _, raw = doAsyncHTTP(t, ts2.Client(), http.MethodPost, ts2.URL+"/mcp/v1/async/tasks", map[string]interface{}{
		"name": "code_intel_init", "idempotencyKey": "boot-1",
	})
	newID, _ := decodeMap(t, raw)["taskId"].(string)
	if code != http.StatusAccepted || newID == "" || newID == taskID {
		t.Fatalf("interrupted key should allow retry with new taskId: %d %s", code, string(raw))
	}
	pollAsyncState(t, ts2.Client(), ts2.URL, newID, "done")
}

func mustReadFile(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
