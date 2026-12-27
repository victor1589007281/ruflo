package dynworkflow

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/anthropic/claude-go/pkg/types"
)

// artifactWriter writes the Claude-compatible transcript directory layout:
//
//	<dir>/script.js
//	<dir>/journal.jsonl
//	<dir>/agent-<id>.jsonl
type artifactWriter struct {
	dir     string
	mu      sync.Mutex
	journal *os.File
}

func newArtifactWriter(dir, script, runID, taskID string) (*artifactWriter, error) {
	w := &artifactWriter{}
	if strings.TrimSpace(dir) == "" {
		return w, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("create workflow transcript dir: %w", err)
	}
	if err := os.WriteFile(filepath.Join(dir, "script.js"), []byte(script), 0o644); err != nil {
		return nil, fmt.Errorf("write workflow script artifact: %w", err)
	}
	f, err := os.OpenFile(filepath.Join(dir, "journal.jsonl"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return nil, fmt.Errorf("open workflow journal: %w", err)
	}
	w.dir = dir
	w.journal = f
	w.writeJournal(map[string]any{
		"type":   "launched",
		"runId":  runID,
		"taskId": taskID,
	})
	return w, nil
}

func (w *artifactWriter) enabled() bool { return w != nil && w.dir != "" }

func (w *artifactWriter) writeJournal(v map[string]any) {
	if !w.enabled() || w.journal == nil {
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	w.mu.Lock()
	_, _ = w.journal.Write(raw)
	w.mu.Unlock()
}

func (w *artifactWriter) writeAgentLine(agentID string, v any) {
	if !w.enabled() {
		return
	}
	raw, err := json.Marshal(v)
	if err != nil {
		return
	}
	raw = append(raw, '\n')
	path := filepath.Join(w.dir, "agent-"+agentID+".jsonl")
	w.mu.Lock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err == nil {
		_, _ = f.Write(raw)
		_ = f.Close()
	}
	w.mu.Unlock()
}

func (w *artifactWriter) writeAgentUserPrompt(agentID, prompt string) {
	w.writeAgentLine(agentID, map[string]any{
		"type": "user",
		"message": map[string]any{
			"role": "user",
			"content": []any{
				map[string]any{"type": "text", "text": prompt},
			},
		},
	})
}

func (w *artifactWriter) writeAgentAssistantText(agentID, text string) {
	w.writeAgentLine(agentID, map[string]any{
		"type": "assistant",
		"message": map[string]any{
			"role": "assistant",
			"content": []any{
				map[string]any{"type": "text", "text": text},
			},
		},
	})
}

func (w *artifactWriter) writeAgentRawLines(agentID string, lines [][]byte) {
	if !w.enabled() || len(lines) == 0 {
		return
	}
	path := filepath.Join(w.dir, "agent-"+agentID+".jsonl")
	w.mu.Lock()
	defer w.mu.Unlock()
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return
	}
	defer f.Close()
	for _, line := range lines {
		if len(line) == 0 {
			continue
		}
		_, _ = f.Write(line)
		if line[len(line)-1] != '\n' {
			_, _ = f.Write([]byte{'\n'})
		}
	}
}

func (w *artifactWriter) close() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.journal != nil {
		_ = w.journal.Close()
		w.journal = nil
	}
}

// resumeEntry is one completed agent() call loaded from a previous journal.
type resumeEntry struct {
	Key             string
	ResultRaw       json.RawMessage // always valid JSON, "null" when missing
	Tokens          int
	ToolUses        int
	ToolResultBytes int
	Usage           types.UsageStats
	Label           string
	Phase           string
}

type journalRecord struct {
	Type            string            `json:"type"`
	Key             string            `json:"key"`
	AgentID         string            `json:"agentId"`
	Label           string            `json:"label"`
	Phase           string            `json:"phase"`
	Result          json.RawMessage   `json:"result"`
	Error           string            `json:"error"`
	Tokens          int               `json:"tokens"`
	ToolUses        int               `json:"toolUses"`
	ToolResultBytes int               `json:"toolResultBytes,omitempty"`
	Usage           *types.UsageStats `json:"usage,omitempty"`
}

// loadResumeJournal parses <dir>/journal.jsonl into call-ordered completed
// entries (stopping at the first started agent that has no result).
func loadResumeJournal(dir string) ([]resumeEntry, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, nil
	}
	// Guard path traversal: resume dir is supplied by the tool with a validated run id.
	clean := filepath.Clean(dir)
	path := filepath.Join(clean, "journal.jsonl")
	raw, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("resume journal not found: %s", path)
		}
		return nil, fmt.Errorf("read resume journal: %w", err)
	}
	startedOrder := []string{}
	startedByID := map[string]journalRecord{}
	resultsByID := map[string]journalRecord{}
	failedByID := map[string]bool{}
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var rec journalRecord
		if err := json.Unmarshal([]byte(line), &rec); err != nil {
			continue
		}
		switch rec.Type {
		case "started":
			id := rec.AgentID
			if id == "" {
				id = rec.Key
			}
			if _, seen := startedByID[id]; !seen {
				startedOrder = append(startedOrder, id)
			}
			startedByID[id] = rec
		case "result":
			id := rec.AgentID
			if id == "" {
				id = rec.Key
			}
			resultsByID[id] = rec
		case "error":
			id := rec.AgentID
			if id == "" {
				id = rec.Key
			}
			failedByID[id] = true
		}
	}
	out := make([]resumeEntry, 0, len(startedOrder))
	for _, id := range startedOrder {
		st := startedByID[id]
		if failedByID[id] {
			break // prefix stops at the first failed call (it re-runs live)
		}
		res, ok := resultsByID[id]
		if !ok {
			break // prefix stops at the first non-completed call
		}
		rawResult := res.Result
		if len(rawResult) == 0 || strings.TrimSpace(string(rawResult)) == "" {
			rawResult = json.RawMessage("null")
		}
		// Ensure the stored result is valid JSON.
		if !json.Valid(rawResult) {
			rawResult = json.RawMessage("null")
		}
		label := st.Label
		if label == "" {
			label = res.Label
		}
		phase := st.Phase
		if phase == "" {
			phase = res.Phase
		}
		tokens := res.Tokens
		if tokens == 0 && res.Usage != nil {
			tokens = res.Usage.TotalTokens
		}
		if tokens == 0 {
			tokens = st.Tokens
		}
		toolUses := res.ToolUses
		if toolUses == 0 {
			toolUses = st.ToolUses
		}
		toolResultBytes := res.ToolResultBytes
		if toolResultBytes == 0 {
			toolResultBytes = st.ToolResultBytes
		}
		var usage types.UsageStats
		switch {
		case res.Usage != nil:
			usage = *res.Usage
		case st.Usage != nil:
			usage = *st.Usage
		}
		usage = types.NormalizeUsageStats(tokens, usage)
		if usage.TotalTokens > 0 {
			tokens = usage.TotalTokens
		}
		out = append(out, resumeEntry{
			Key:             st.Key,
			ResultRaw:       rawResult,
			Tokens:          tokens,
			ToolUses:        toolUses,
			ToolResultBytes: toolResultBytes,
			Usage:           usage,
			Label:           label,
			Phase:           phase,
		})
	}
	return out, nil
}
