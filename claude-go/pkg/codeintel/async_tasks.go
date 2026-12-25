// async_tasks.go — CoreIntel 异步工具任务 API（/mcp/v1/async/tasks）。
//
// 设计契约（§4.5.1 A）：
//   - 仅允许白名单构建工具 code_intel_init / code_intel_update，其他工具 400。
//   - 必须携带 idempotencyKey：已有 running/done 任务时幂等返回原任务（不重复执行）；
//     上一任务为 error/cancelled/interrupted 终态时允许同 key 新建 taskId。
//   - 任务摘要持久化到 <IndexBaseDir>/async-tool-tasks/<taskId>.json（tmp→rename 原子写，0600）。
//     启动（首次使用）加载时把遗留 running 标为 interrupted 并回写磁盘。
//   - 404 铁律：仅已注册的 /mcp/v1/async/tasks 与 /mcp/v1/async/tasks/ 前缀内部返回 JSON 404
//     （带 "code":"task_not_found"）；绝不注册 catch-all，未注册路径仍由 ServeMux 返回纯文本
//     "404 page not found\n"，供 webapp 精确区分「旧版 CoreIntel 不支持 async」与「任务不存在」。
package codeintel

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// AsyncToolTask 状态常量。
const (
	AsyncTaskStateRunning     = "running"
	AsyncTaskStateDone        = "done"
	AsyncTaskStateError       = "error"
	AsyncTaskStateCancelled   = "cancelled"
	AsyncTaskStateInterrupted = "interrupted"
)

const asyncTasksDirName = "async-tool-tasks"

// asyncAllowedTools 允许异步执行的索引构建工具白名单。
var asyncAllowedTools = map[string]bool{
	"code_intel_init":   true,
	"code_intel_update": true,
}

// AsyncToolTask 一个异步工具任务句柄及其可持久化摘要。
type AsyncToolTask struct {
	TaskID         string     `json:"taskId"`
	IdempotencyKey string     `json:"idempotencyKey,omitempty"`
	Tool           string     `json:"tool"`
	State          string     `json:"state"`
	IsError        bool       `json:"isError"`
	ResultText     string     `json:"resultText,omitempty"`
	StartedAt      time.Time  `json:"startedAt"`
	FinishedAt     *time.Time `json:"finishedAt,omitempty"`

	cancelFunc context.CancelFunc
}

// defaultCodeIntelStateDir 返回未配置 IndexBaseDir 时的默认状态目录（仓外）。
func defaultCodeIntelStateDir() string {
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		return filepath.Join(home, ".claude-go", "codeintel")
	}
	return filepath.Join(os.TempDir(), "claude-go-codeintel")
}

func (s *MCPServerV2) asyncStateDir() string {
	base := strings.TrimSpace(s.IndexBaseDir)
	if base == "" {
		base = defaultCodeIntelStateDir()
	}
	return filepath.Join(base, asyncTasksDirName)
}

// registerAsyncTaskRoutes 把异步任务路由挂到给定 ServeMux（http / sse 两个 mux 共用）。
func (s *MCPServerV2) registerAsyncTaskRoutes(mux *http.ServeMux) {
	s.initAsyncTasks()
	mux.HandleFunc("/mcp/v1/async/tasks", s.handleAsyncTasksRoot)
	mux.HandleFunc("/mcp/v1/async/tasks/", s.handleAsyncTasksSub)
}

// initAsyncTasks 首次调用时从磁盘加载历史任务（只加载一次；重启场景由新建实例触发）。
func (s *MCPServerV2) initAsyncTasks() {
	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	s.initAsyncLocked()
}

func (s *MCPServerV2) initAsyncLocked() {
	if s.asyncLoaded {
		return
	}
	s.asyncLoaded = true
	if s.asyncTasks == nil {
		s.asyncTasks = make(map[string]*AsyncToolTask)
	}
	if s.asyncByKey == nil {
		s.asyncByKey = make(map[string]string)
	}
	dir := s.asyncStateDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if !os.IsNotExist(err) {
			log.Printf("[codeintel] async tasks: read dir %s failed: %v", dir, err)
		}
		return
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		raw, rerr := os.ReadFile(filepath.Join(dir, e.Name()))
		if rerr != nil {
			log.Printf("[codeintel] async tasks: read %s failed: %v", e.Name(), rerr)
			continue
		}
		var t AsyncToolTask
		if json.Unmarshal(raw, &t) != nil || t.TaskID == "" || filepath.Base(t.TaskID) != t.TaskID {
			continue
		}
		if t.State == AsyncTaskStateRunning {
			now := time.Now()
			t.State = AsyncTaskStateInterrupted
			t.IsError = true
			if t.ResultText == "" {
				t.ResultText = "task interrupted: CoreIntel restarted while task was running"
			}
			if t.FinishedAt == nil {
				t.FinishedAt = &now
			}
			s.persistTaskLocked(&t)
		}
		cp := t
		s.asyncTasks[t.TaskID] = &cp
		s.indexAsyncKeyLocked(&cp)
	}
}

// indexAsyncKeyLocked 维护 key -> taskId 索引：优先指向 running/done 或最新创建的任务。
func (s *MCPServerV2) indexAsyncKeyLocked(t *AsyncToolTask) {
	if t.IdempotencyKey == "" {
		return
	}
	existingID, ok := s.asyncByKey[t.IdempotencyKey]
	if !ok {
		s.asyncByKey[t.IdempotencyKey] = t.TaskID
		return
	}
	cur := s.asyncTasks[existingID]
	if cur == nil {
		s.asyncByKey[t.IdempotencyKey] = t.TaskID
		return
	}
	curGood := cur.State == AsyncTaskStateRunning || cur.State == AsyncTaskStateDone
	newGood := t.State == AsyncTaskStateRunning || t.State == AsyncTaskStateDone
	if newGood != curGood {
		if newGood {
			s.asyncByKey[t.IdempotencyKey] = t.TaskID
		}
		return
	}
	if !t.StartedAt.Before(cur.StartedAt) {
		s.asyncByKey[t.IdempotencyKey] = t.TaskID
	}
}

// persistTaskLocked 原子写入单个任务文件（0600）；调用方须持有 s.asyncMu。
func (s *MCPServerV2) persistTaskLocked(t *AsyncToolTask) {
	dir := s.asyncStateDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		log.Printf("[codeintel] async tasks: mkdir %s failed: %v", dir, err)
		return
	}
	raw, err := json.MarshalIndent(t, "", "  ")
	if err != nil {
		return
	}
	f, err := os.CreateTemp(dir, ".task-*.tmp")
	if err != nil {
		log.Printf("[codeintel] async tasks: create temp failed: %v", err)
		return
	}
	tmpName := f.Name()
	defer os.Remove(tmpName)
	if _, err := f.Write(raw); err != nil {
		_ = f.Close()
		return
	}
	if err := f.Chmod(0o600); err != nil {
		_ = f.Close()
		return
	}
	if err := f.Close(); err != nil {
		return
	}
	if err := os.Rename(tmpName, filepath.Join(dir, t.TaskID+".json")); err != nil {
		log.Printf("[codeintel] async tasks: rename %s failed: %v", t.TaskID, err)
	}
}

func newAsyncTaskID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err == nil {
		return "at_" + hex.EncodeToString(b[:])
	}
	return fmt.Sprintf("at_%d", time.Now().UnixNano())
}

// asyncTaskJSON 生成对外 JSON 视图（GET 字段契约：taskId/state/isError/resultText/startedAt/finishedAt）。
func asyncTaskJSON(t *AsyncToolTask) map[string]interface{} {
	var finished interface{}
	if t.FinishedAt != nil {
		finished = *t.FinishedAt
	}
	return map[string]interface{}{
		"taskId":         t.TaskID,
		"idempotencyKey": t.IdempotencyKey,
		"tool":           t.Tool,
		"state":          t.State,
		"isError":        t.IsError,
		"resultText":     t.ResultText,
		"startedAt":      t.StartedAt,
		"finishedAt":     finished,
	}
}

func writeAsyncNotFound(w http.ResponseWriter, msg string) {
	writeJSON(w, http.StatusNotFound, map[string]interface{}{
		"error": msg,
		"code":  "task_not_found",
	})
}

// handleAsyncTasksRoot 处理精确路径 /mcp/v1/async/tasks（POST 创建 / GET ?idempotencyKey= 反查）。
func (s *MCPServerV2) handleAsyncTasksRoot(w http.ResponseWriter, r *http.Request) {
	s.initAsyncTasks()
	switch r.Method {
	case http.MethodPost:
		s.handleAsyncTasksCreate(w, r)
	case http.MethodGet:
		key := strings.TrimSpace(r.URL.Query().Get("idempotencyKey"))
		if key == "" {
			writeJSON(w, http.StatusBadRequest, map[string]interface{}{
				"error": "idempotencyKey query parameter is required",
				"code":  "invalid_request",
			})
			return
		}
		s.asyncMu.Lock()
		id := s.asyncByKey[key]
		t := s.asyncTasks[id]
		var resp map[string]interface{}
		if t != nil {
			resp = asyncTaskJSON(t)
		}
		s.asyncMu.Unlock()
		if resp == nil {
			writeAsyncNotFound(w, "task not found for idempotencyKey: "+key)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
	}
}

// handleAsyncTasksSub 处理 /mcp/v1/async/tasks/{taskId} 与 .../cancel。
// 该前缀下的任何未匹配子路径一律返回 JSON 404，保证已注册路由内绝不漏出纯文本 404。
func (s *MCPServerV2) handleAsyncTasksSub(w http.ResponseWriter, r *http.Request) {
	s.initAsyncTasks()
	rest := strings.TrimPrefix(r.URL.Path, "/mcp/v1/async/tasks/")
	if rest == "" {
		s.handleAsyncTasksRoot(w, r)
		return
	}
	parts := strings.Split(rest, "/")
	taskID := parts[0]
	if taskID == "" || taskID == "." || taskID == ".." {
		writeAsyncNotFound(w, "invalid task id")
		return
	}
	switch {
	case len(parts) == 1:
		if r.Method != http.MethodGet {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.asyncMu.Lock()
		t := s.asyncTasks[taskID]
		var resp map[string]interface{}
		if t != nil {
			resp = asyncTaskJSON(t)
		}
		s.asyncMu.Unlock()
		if resp == nil {
			writeAsyncNotFound(w, "task not found: "+taskID)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	case len(parts) == 2 && parts[1] == "cancel":
		if r.Method != http.MethodPost {
			writeJSON(w, http.StatusMethodNotAllowed, map[string]string{"error": "method not allowed"})
			return
		}
		s.asyncMu.Lock()
		t := s.asyncTasks[taskID]
		var resp map[string]interface{}
		if t != nil {
			if t.State == AsyncTaskStateRunning && t.cancelFunc != nil {
				t.cancelFunc()
			}
			resp = asyncTaskJSON(t)
		}
		s.asyncMu.Unlock()
		if resp == nil {
			writeAsyncNotFound(w, "task not found: "+taskID)
			return
		}
		writeJSON(w, http.StatusOK, resp)
	default:
		writeAsyncNotFound(w, "task route not found")
	}
}

func (s *MCPServerV2) handleAsyncTasksCreate(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Name           string         `json:"name"`
		Arguments      map[string]any `json:"arguments"`
		IdempotencyKey string         `json:"idempotencyKey"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8<<20))
	if err := dec.Decode(&req); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error": "invalid JSON body: " + err.Error(),
			"code":  "invalid_json",
		})
		return
	}
	if !asyncAllowedTools[req.Name] {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error": "tool not allowed for async tasks: " + req.Name + " (allowed: code_intel_init, code_intel_update)",
			"code":  "tool_not_allowed",
		})
		return
	}
	key := strings.TrimSpace(req.IdempotencyKey)
	if key == "" {
		writeJSON(w, http.StatusBadRequest, map[string]interface{}{
			"error": "idempotencyKey is required",
			"code":  "idempotency_key_required",
		})
		return
	}

	// 锁内完成幂等判定与任务登记，杜绝并发同 key 请求双跑。
	s.asyncMu.Lock()
	s.initAsyncLocked()
	if existingID, ok := s.asyncByKey[key]; ok {
		if cur := s.asyncTasks[existingID]; cur != nil &&
			(cur.State == AsyncTaskStateRunning || cur.State == AsyncTaskStateDone) {
			resp := map[string]interface{}{
				"taskId":    cur.TaskID,
				"state":     cur.State,
				"tool":      cur.Tool,
				"startedAt": cur.StartedAt,
			}
			s.asyncMu.Unlock()
			writeJSON(w, http.StatusAccepted, resp)
			return
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now()
	t := &AsyncToolTask{
		TaskID:         newAsyncTaskID(),
		IdempotencyKey: key,
		Tool:           req.Name,
		State:          AsyncTaskStateRunning,
		IsError:        false,
		StartedAt:      now,
		cancelFunc:     cancel,
	}
	s.asyncTasks[t.TaskID] = t
	s.asyncByKey[key] = t.TaskID
	s.persistTaskLocked(t)
	taskID, tool := t.TaskID, t.Tool
	s.asyncMu.Unlock()

	go s.runAsyncToolTask(ctx, cancel, taskID, tool, req.Arguments)

	writeJSON(w, http.StatusAccepted, map[string]interface{}{
		"taskId":    taskID,
		"state":     AsyncTaskStateRunning,
		"tool":      tool,
		"startedAt": now,
	})
}

func (s *MCPServerV2) runAsyncToolTask(ctx context.Context, cancel context.CancelFunc, taskID, tool string, args map[string]any) {
	defer cancel()
	execFn := s.AsyncExecutor
	if execFn == nil {
		execFn = s.executeToolWithContext
	}
	resultText, isError, err := execFn(ctx, tool, args)

	state := AsyncTaskStateDone
	finalErrText := ""
	switch {
	case ctx.Err() == context.Canceled || errors.Is(err, context.Canceled):
		state = AsyncTaskStateCancelled
		isError = true
		if resultText == "" {
			finalErrText = "task cancelled"
			if err != nil {
				finalErrText = err.Error()
			}
		}
	case err != nil:
		state = AsyncTaskStateError
		isError = true
		if resultText == "" {
			finalErrText = err.Error()
		}
	case isError:
		state = AsyncTaskStateError
	default:
		state = AsyncTaskStateDone
		isError = false
	}
	if finalErrText != "" {
		resultText = finalErrText
	}

	s.asyncMu.Lock()
	defer s.asyncMu.Unlock()
	if t := s.asyncTasks[taskID]; t != nil && t.State == AsyncTaskStateRunning {
		now := time.Now()
		t.State = state
		t.IsError = isError
		t.ResultText = resultText
		t.FinishedAt = &now
		t.cancelFunc = nil
		s.persistTaskLocked(t)
	}
}

// executeToolWithContext 执行工具并把 ctx 透传到索引构建路径（供 async task 与同步 HTTP 共用）。
// 返回 err 表示上下文取消或执行框架级错误；普通工具失败通过 isError=true + resultText 表达。
func (s *MCPServerV2) executeToolWithContext(ctx context.Context, name string, args map[string]any) (string, bool, error) {
	var raw json.RawMessage = json.RawMessage("{}")
	if args != nil {
		b, err := json.Marshal(args)
		if err != nil {
			return fmt.Sprintf("marshal arguments failed: %v", err), true, err
		}
		raw = b
	}
	return s.executeToolContextRaw(ctx, name, raw)
}

func (s *MCPServerV2) executeToolContextRaw(ctx context.Context, name string, raw json.RawMessage) (string, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err.Error(), true, err
	}
	switch name {
	case "code_intel_init":
		text, isErr := s.toolInitContext(ctx, raw)
		return text, isErr, ctx.Err()
	case "code_intel_update":
		text, isErr := s.toolUpdateContext(ctx, raw)
		return text, isErr, ctx.Err()
	default:
		text, isErr := s.executeTool(name, raw)
		return text, isErr, ctx.Err()
	}
}

// Close 取消本实例仍在运行的异步任务与语义后台构建，供优雅停机调用（不阻塞等待外部子进程收尾）。
func (s *MCPServerV2) Close() error {
	s.asyncMu.Lock()
	for _, t := range s.asyncTasks {
		if t.State == AsyncTaskStateRunning && t.cancelFunc != nil {
			t.cancelFunc()
		}
	}
	s.asyncMu.Unlock()
	closeAllSemanticBackgroundBuilds()
	return nil
}
