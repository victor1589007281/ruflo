package remotecontrol

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxWorkflowJournalBytes = 4 << 20
	maxWorkflowAgentsResult = 200
	maxWorkflowTranscript   = 512 << 10
	minWorkflowTranscript   = 16 << 10
	defWorkflowTranscript   = 192 << 10
	maxTaskResultChars      = 64_000
)

// serveTaskResults implements GET /rc/results for claude-go sessions, mirroring
// webapp rcTaskResults() response shape so the webapp can proxy it directly.
func (m *Manager) httpServeTaskResults(w http.ResponseWriter, r *http.Request, entry *registryEntry) {
	if !httpRequireMethod(w, r, http.MethodGet) {
		return
	}
	snap := entry.te.Snapshot()
	if snap == nil {
		httpWriteJSON(w, http.StatusOK, map[string]any{"results": []any{}})
		return
	}
	results := make([]map[string]any, 0)
	for i := range snap.Activity.Tasks {
		t := &snap.Activity.Tasks[i]
		kind := taskKindOf(t)
		if kind == "" || !taskActivityHasResult(t) {
			continue
		}
		var workflowAgents any
		var workflowNote any
		if kind == "workflow" {
			if t.TranscriptDir != "" {
				agents, note := readWorkflowJournal(t.TranscriptDir)
				workflowAgents = agents
				if note != "" {
					workflowNote = note
				} else {
					workflowNote = nil
				}
			} else {
				workflowAgents = nil
				workflowNote = "尚未记录工作流逐 agent 结果（transcript 路径未捕获或已清理）"
			}
		}
		res := map[string]any{
			"task_id":         t.ID,
			"kind":            kind,
			"description":     t.Description,
			"subagent_type":   nullableString(t.SubagentType),
			"workflow_name":   nullableString(t.WorkflowName),
			"status":          t.Status,
			"duration_ms":     nullableInt64(t.DurationMs),
			"tool_uses":       nullableInt(t.ToolUses),
			"result":          nullableClipped(t.Result),
			"workflow_agents": workflowAgents,
			"workflow_note":   workflowNote,
		}
		results = append(results, res)
	}
	httpWriteJSON(w, http.StatusOK, map[string]any{"results": results})
}

func taskActivityHasResult(t *TaskActivity) bool {
	if t == nil || taskKindOf(t) == "" {
		return false
	}
	if t.TranscriptDir != "" {
		return true
	}
	if t.Result == "" {
		return false
	}
	return t.Status != "running"
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func nullableInt(n int) any {
	if n == 0 {
		return nil
	}
	return n
}

func nullableInt64(n int64) any {
	if n == 0 {
		return nil
	}
	return n
}

func nullableClipped(s string) any {
	if s == "" {
		return nil
	}
	return clipTaskResult(s)
}

// httpServeWorkflowTranscript implements GET /rc/workflows/<taskId>/agents/<agentId>/transcript.
// Error codes mirror webapp routes: task_not_found -> 404, others -> 400.
func (m *Manager) httpServeWorkflowTranscript(w http.ResponseWriter, r *http.Request, entry *registryEntry, sub []string) {
	if !httpRequireMethod(w, r, http.MethodGet) {
		return
	}
	// sub: ["workflows", taskId, "agents", agentId, "transcript"]
	if len(sub) != 5 || sub[0] != "workflows" || sub[2] != "agents" || sub[4] != "transcript" {
		httpWriteErr(w, http.StatusNotFound, "not found", "not_found")
		return
	}
	taskID, agentID := sub[1], sub[3]
	res, code, ok := readWorkflowAgentTranscript(entry, taskID, agentID, transcriptOpts{
		before: parseOptionalOffset(r.URL.Query().Get("before")),
		after:  parseOptionalOffset(r.URL.Query().Get("after")),
		limit:  parseOptionalOffset(r.URL.Query().Get("limit")),
	})
	if !ok {
		status := http.StatusBadRequest
		if code == "task_not_found" {
			status = http.StatusNotFound
		}
		httpWriteJSON(w, status, map[string]any{"error": code})
		return
	}
	httpWriteJSON(w, http.StatusOK, res)
}

type transcriptOpts struct {
	before *int64
	after  *int64
	limit  *int64
}

func parseOptionalOffset(raw string) *int64 {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	n, err := strconv.ParseInt(raw, 10, 64)
	if err != nil {
		return nil
	}
	return &n
}

func readWorkflowAgentTranscript(entry *registryEntry, taskID, agentID string, opts transcriptOpts) (map[string]any, string, bool) {
	snap := entry.te.Snapshot()
	if snap == nil {
		return nil, "task_not_found", false
	}
	var task *TaskActivity
	for i := range snap.Activity.Tasks {
		if snap.Activity.Tasks[i].ID == taskID {
			task = &snap.Activity.Tasks[i]
			break
		}
	}
	if task == nil {
		return nil, "task_not_found", false
	}
	if taskKindOf(task) != "workflow" {
		return nil, "not_workflow", false
	}
	if task.TranscriptDir == "" {
		return nil, "transcript_unavailable", false
	}
	if !workflowAgentIDRe.MatchString(agentID) {
		return nil, "bad_agent_id", false
	}
	dir, ok := safeWorkflowDir(task.TranscriptDir)
	if !ok {
		return nil, "transcript_unavailable", false
	}
	file := filepath.Join(dir, "agent-"+agentID+".jsonl")
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return nil, "transcript_unavailable", false
	}
	tr, err := readWorkflowAgentTranscriptFile(file, opts)
	if err != nil {
		return nil, "transcript_unavailable", false
	}
	tr["task_id"] = taskID
	tr["agent_id"] = agentID
	return tr, "", true
}

var workflowAgentIDRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,80}$`)

// safeWorkflowDir mirrors webapp safeWorkflowDir: resolve, require under claude
// projects dir and containing /subagents/workflows/, realpath under root.
func safeWorkflowDir(dir string) (string, bool) {
	if strings.TrimSpace(dir) == "" {
		return "", false
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", false
	}
	root := filepath.Join(home, ".claude", "projects")
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", false
	}
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
	if !strings.HasPrefix(abs, rootAbs+string(os.PathSeparator)) {
		return "", false
	}
	needle := string(os.PathSeparator) + "subagents" + string(os.PathSeparator) + "workflows" + string(os.PathSeparator)
	if !strings.Contains(abs, needle) {
		return "", false
	}
	real, err := filepath.EvalSymlinks(abs)
	if err != nil {
		return "", false
	}
	rootReal := rootAbs
	if rr, rerr := filepath.EvalSymlinks(rootAbs); rerr == nil {
		rootReal = rr
	}
	if !strings.HasPrefix(real, rootReal+string(os.PathSeparator)) {
		return "", false
	}
	return real, true
}

func readWorkflowJournal(dir string) ([]map[string]any, string) {
	safe, ok := safeWorkflowDir(dir)
	if !ok {
		return []map[string]any{}, "工作流记录路径无效或已不存在"
	}
	file := filepath.Join(safe, "journal.jsonl")
	raw, err := readBoundedTail(file, maxWorkflowJournalBytes)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return []map[string]any{}, "工作流没有逐 agent 结果记录"
		}
		return []map[string]any{}, "未找到工作流逐 agent 结果记录（transcript 可能已清理）"
	}
	if raw == nil {
		return []map[string]any{}, "工作流没有逐 agent 结果记录"
	}
	started := map[string]map[string]any{}
	var rawResults []map[string]any
	for _, line := range strings.Split(string(raw), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		var o map[string]any
		if json.Unmarshal([]byte(trimmed), &o) != nil || o == nil {
			continue
		}
		typ, _ := o["type"].(string)
		switch typ {
		case "started":
			if k := journalKey(o["key"]); k != "" {
				started[k] = o
			}
		case "result":
			rawResults = append(rawResults, o)
		}
	}
	if len(rawResults) > maxWorkflowAgentsResult {
		rawResults = rawResults[len(rawResults)-maxWorkflowAgentsResult:]
	}
	agents := make([]map[string]any, 0, len(rawResults))
	for _, o := range rawResults {
		st := started[journalKey(o["key"])]
		if st == nil {
			st = map[string]any{}
		}
		agents = append(agents, map[string]any{
			"agent_id": firstNonEmptyAny(o["agentId"], st["agentId"]),
			"label":    firstNonEmptyAny(st["label"], o["label"]),
			"phase":    firstNonEmptyAny(st["phase"], o["phase"]),
			"result":   sanitizeJournalResult(o["result"]),
		})
	}
	note := ""
	if len(agents) == 0 {
		note = "工作流尚无逐 agent 结果记录"
	}
	return agents, note
}

// readBoundedTail reads the last max bytes of a file, dropping the first
// partial line when truncated. Returns nil raw for non-regular files.
func readBoundedTail(file string, max int64) ([]byte, error) {
	st, err := os.Stat(file)
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if st.Size() > max {
		buf := make([]byte, max)
		if _, err := f.ReadAt(buf, st.Size()-max); err != nil && !errors.Is(err, io.EOF) {
			return nil, err
		}
		if idx := strings.IndexByte(string(buf), '\n'); idx >= 0 {
			buf = buf[idx+1:]
		}
		return buf, nil
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	return data, nil
}

func journalKey(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case float64:
		return strconv.FormatFloat(t, 'f', -1, 64)
	default:
		return fmt.Sprint(v)
	}
}

// firstNonEmptyAny mirrors `a || b` for string/truthy fields.
func firstNonEmptyAny(a, b any) any {
	if truthy(a) {
		return a
	}
	if truthy(b) {
		return b
	}
	return nil
}

func truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case string:
		return t != ""
	case bool:
		return t
	case float64:
		return t != 0
	case int:
		return t != 0
	case int64:
		return t != 0
	default:
		return true
	}
}

func sanitizeJournalResult(v any) any {
	switch t := v.(type) {
	case nil:
		return nil
	case string:
		return clipTaskResult(t)
	case map[string]any:
		raw, err := json.Marshal(t)
		if err != nil {
			return nil
		}
		if utf8.RuneCount(raw) <= maxTaskResultChars {
			return t
		}
		out := map[string]any{"_truncated": true}
		for k, val := range t {
			switch {
			case k == "summary":
				if s, ok := val.(string); ok {
					out[k] = clipTaskResult(s)
					continue
				}
				out[k] = clipJournalField(val)
			case k == "files":
				if arr, ok := val.([]any); ok {
					if len(arr) > 200 {
						arr = arr[:200]
					}
					out[k] = arr
					continue
				}
				out[k] = clipJournalField(val)
			default:
				out[k] = clipJournalField(val)
			}
		}
		return out
	default:
		raw, err := json.Marshal(t)
		if err != nil {
			return nil
		}
		if utf8.RuneCount(raw) <= maxTaskResultChars {
			return t
		}
		return map[string]any{"_truncated": true, "preview": clipRunesBytes(string(raw), 4000)}
	}
}

func clipJournalField(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	if utf8.RuneCount(raw) > 4000 {
		return map[string]any{"_truncated": true, "preview": clipRunesBytes(string(raw), 4000)}
	}
	return v
}

func clipRunesBytes(s string, max int) string {
	if max <= 0 {
		return s
	}
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// readWorkflowAgentTranscriptFile is a byte-offset paginated JSONL transcript
// reader aligned with webapp readWorkflowAgentTranscriptFile().
func readWorkflowAgentTranscriptFile(file string, opts transcriptOpts) (map[string]any, error) {
	st, err := os.Stat(file)
	if err != nil || !st.Mode().IsRegular() {
		return nil, errors.New("transcript_unavailable")
	}
	size := st.Size()
	maxBytes := int64(defWorkflowTranscript)
	if opts.limit != nil && *opts.limit > 0 {
		maxBytes = *opts.limit
	}
	if maxBytes < minWorkflowTranscript {
		maxBytes = minWorkflowTranscript
	}
	if maxBytes > maxWorkflowTranscript {
		maxBytes = maxWorkflowTranscript
	}
	start, end := int64(0), size
	mode := "tail"
	clamp0 := func(v int64) int64 {
		if v < 0 {
			return 0
		}
		return v
	}
	if opts.after != nil {
		mode = "after"
		start = *opts.after
		if start > size {
			start = size
		}
		start = clamp0(start)
		end = start + maxBytes
		if end > size {
			end = size
		}
	} else if opts.before != nil {
		mode = "before"
		end = *opts.before
		if end > size {
			end = size
		}
		end = clamp0(end)
		start = end - maxBytes
		if start < 0 {
			start = 0
		}
	} else {
		start = size - maxBytes
		if start < 0 {
			start = 0
		}
	}

	// Align start to the next newline when starting mid-line.
	alignedStart := start
	if start > 0 && start < size {
		f, oerr := os.Open(file)
		if oerr != nil {
			return nil, oerr
		}
		var one [1]byte
		_, rerr := f.ReadAt(one[:], start-1)
		_ = f.Close()
		if rerr != nil {
			return nil, rerr
		}
		if one[0] != '\n' {
			f2, oerr2 := os.Open(file)
			if oerr2 != nil {
				return nil, oerr2
			}
			scanLen := size - start
			if scanLen > 64*1024 {
				scanLen = 64 * 1024
			}
			scan := make([]byte, scanLen)
			_, _ = f2.ReadAt(scan, start)
			_ = f2.Close()
			if nl := indexByte(scan, '\n'); nl >= 0 {
				alignedStart = start + int64(nl) + 1
			} else {
				alignedStart = end
			}
		}
	}
	start = alignedStart
	if start >= end {
		return map[string]any{
			"size":            size,
			"start_offset":    start,
			"end_offset":      start,
			"has_more_before": start > 0,
			"has_more_after":  end < size,
			"events":          []map[string]any{},
		}, nil
	}
	f, err := os.Open(file)
	if err != nil {
		return nil, err
	}
	buf := make([]byte, end-start)
	_, rerr := f.ReadAt(buf, start)
	_ = f.Close()
	if rerr != nil && !errors.Is(rerr, io.EOF) {
		return nil, rerr
	}
	text := string(buf)
	consume := len(text)
	if !strings.HasSuffix(text, "\n") {
		if nl := strings.LastIndexByte(text, '\n'); nl >= 0 {
			consume = nl + 1
		} else if !json.Valid([]byte(text)) {
			consume = 0
		}
	}
	consumedText := text[:consume]
	endOffset := start + int64(len(consumedText))
	events := make([]map[string]any, 0)
	lineOffset := start
	evSeq := 0
	pushEv := func(ev map[string]any) {
		out := make(map[string]any, len(ev)+2)
		for k, v := range ev {
			out[k] = v
		}
		out["id"] = fmt.Sprintf("%d:%d", lineOffset, evSeq)
		out["offset"] = lineOffset
		evSeq++
		events = append(events, out)
	}
	for _, line := range strings.Split(consumedText, "\n") {
		rawLine := strings.TrimSpace(line)
		thisOffset := lineOffset
		lineOffset += int64(len(line)) + 1
		_ = thisOffset
		if rawLine == "" {
			continue
		}
		var o map[string]any
		if json.Unmarshal([]byte(rawLine), &o) != nil || o == nil {
			continue
		}
		msg, _ := o["message"].(map[string]any)
		if msg == nil {
			continue
		}
		typ, _ := o["type"].(string)
		switch typ {
		case "assistant":
			blocks, ok := msg["content"].([]any)
			if !ok {
				continue
			}
			for _, b0 := range blocks {
				b, ok := b0.(map[string]any)
				if !ok || b == nil {
					continue
				}
				bt, _ := b["type"].(string)
				switch bt {
				case "text":
					if txt, ok := b["text"].(string); ok && txt != "" {
						pushEv(map[string]any{"kind": "text", "role": "assistant", "text": transcriptClip(txt, 12000)})
					}
				case "thinking":
					if txt, ok := b["thinking"].(string); ok && txt != "" {
						pushEv(map[string]any{"kind": "thinking", "role": "assistant", "text": transcriptClip(txt, 6000)})
					}
				case "tool_use":
					input := b["input"]
					if rawIn, merr := json.Marshal(input); merr == nil && utf8.RuneCount(rawIn) > 8000 {
						input = map[string]any{"_truncated": true, "preview": clipRunesBytes(string(rawIn), 8000)}
					} else if merr != nil {
						input = nil
					}
					name, _ := b["name"].(string)
					if name == "" {
						name = "tool"
					}
					ev := map[string]any{
						"kind":        "tool_use",
						"role":        "assistant",
						"name":        name,
						"input":       input,
						"tool_use_id": nil,
					}
					if id, ok := b["id"].(string); ok && id != "" {
						ev["tool_use_id"] = id
					}
					pushEv(ev)
				}
			}
		case "user":
			switch content := msg["content"].(type) {
			case string:
				if content != "" {
					pushEv(map[string]any{"kind": "text", "role": "user", "text": transcriptClip(content, 12000)})
				}
			case []any:
				for _, b0 := range content {
					b, ok := b0.(map[string]any)
					if !ok || b == nil {
						continue
					}
					bt, _ := b["type"].(string)
					switch bt {
					case "text":
						if txt, ok := b["text"].(string); ok && txt != "" {
							pushEv(map[string]any{"kind": "text", "role": "user", "text": transcriptClip(txt, 12000)})
						}
					case "tool_result":
						out := ""
						switch c := b["content"].(type) {
						case string:
							out = c
						case []any:
							parts := make([]string, 0, len(c))
							for _, x := range c {
								if xm, ok := x.(map[string]any); ok {
									if s, ok := xm["text"].(string); ok {
										parts = append(parts, s)
									} else {
										parts = append(parts, "")
									}
								} else {
									parts = append(parts, "")
								}
							}
							out = strings.Join(parts, "\n")
						default:
							if c != nil {
								if raw, err := json.Marshal(c); err == nil {
									out = string(raw)
								} else {
									out = fmt.Sprint(c)
								}
							}
						}
						if out == "" {
							out = "（无输出）"
						}
						isErr, _ := b["is_error"].(bool)
						ev := map[string]any{
							"kind":        "tool_result",
							"role":        "tool",
							"text":        transcriptClip(out, 12000),
							"is_error":    isErr,
							"tool_use_id": nil,
						}
						if id, ok := b["tool_use_id"].(string); ok && id != "" {
							ev["tool_use_id"] = id
						}
						pushEv(ev)
					}
				}
			}
		}
	}
	return map[string]any{
		"size":            size,
		"mode":            mode,
		"start_offset":    start,
		"end_offset":      endOffset,
		"has_more_before": start > 0,
		"has_more_after":  endOffset < size,
		"events":          events,
	}, nil
}

func transcriptClip(s string, max int) string {
	r := []rune(s)
	if len(r) > max {
		return string(r[:max]) + "\n…(已截断)"
	}
	return s
}

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}
