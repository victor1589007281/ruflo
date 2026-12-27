package compact

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// checkpointPrompt 是八段式压缩检查点 (借鉴 MiniMax Code 的提交式摘要)：
// 摘要不是"随便说说发生了什么"，而是后续 worker/续跑能直接接着做的状态快照。
// 八个段落各自回答一个续跑必需的问题；缺任何一段，压缩后都可能重读文件、
// 重试失败命令或丢掉用户硬约束。
const checkpointPrompt = `Produce a checkpoint summary of the conversation above so another agent can continue the task without re-reading the full history.
Use exactly these eight sections:
## 1. Goal & user intent
- What the user asked for and what "done" means.
## 2. Hard constraints & verified facts
- User prohibitions/requirements VERBATIM, plus facts already verified (numbers, paths, versions).
## 3. Decisions & rationale
- Choices made and why; alternatives already rejected.
## 4. Files & code locations
- Files read/created/modified with path:line when known.
## 5. Commands & tool outcomes
- Commands that succeeded (verified results) and failed/dead-end attempts to avoid repeating.
## 6. Current state & completed work
- What is finished, what is in progress, and where execution stopped.
## 7. Open TODOs & next steps
- Remaining work in order, including blockers.
## 8. Earlier files & evidence to re-read
- Earlier files/artifacts worth re-reading, and how they were used.
Be specific about file paths, function names, line numbers, commands and technical details. Do not invent facts that are not in the conversation.`

// earlierFileRef is one file path referenced by a tool_use in the compacted history.
type earlierFileRef struct {
	Path string
	Tool string
}

// commandEntry is one shell command from the compacted history and its outcome.
type commandEntry struct {
	Command  string
	CallID   string
	IsError  bool
	Known    bool
	Artifact string
	Bytes    int
}

// checkpointReadback is the deterministic evidence block appended after the LLM
// summary. The LLM can drop details; this block is computed from the actual
// message history so earlier files, verified/failed commands and large tool
// results remain recoverable after summarization.
type checkpointReadback struct {
	Files    []earlierFileRef
	Commands []commandEntry
	Refs     []string
	Text     string
}

const (
	checkpointMaxFiles    = 40
	checkpointMaxCommands = 30
	checkpointMaxRefs     = 30
	checkpointRefMinBytes = 512
)

// extractEarlierFiles scans tool_use inputs for file paths. Only path-bearing
// tools are considered; the first occurrence (with its tool name) wins, output
// order is deterministic (first seen).
func extractEarlierFiles(messages []types.Message) []earlierFileRef {
	seen := make(map[string]struct{})
	out := make([]earlierFileRef, 0, 8)
	for _, msg := range messages {
		for _, block := range msg.Content {
			if block.Type != types.ContentBlockToolUse {
				continue
			}
			p := toolUsePath(block.Input)
			if p == "" {
				continue
			}
			if _, ok := seen[p]; ok {
				continue
			}
			seen[p] = struct{}{}
			out = append(out, earlierFileRef{Path: p, Tool: block.Name})
			if len(out) >= checkpointMaxFiles {
				return out
			}
		}
	}
	return out
}

// toolUsePath extracts a file path from a tool_use input object. It accepts the
// common naming conventions used by Read/Write/Edit/StrReplace so a single
// scanner covers all of them without tool-name coupling.
func toolUsePath(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil {
		return ""
	}
	for _, key := range []string{"file_path", "filePath", "path", "notebook_path", "notebookPath"} {
		if v, ok := obj[key].(string); ok {
			v = strings.TrimSpace(v)
			if v != "" {
				return v
			}
		}
	}
	return ""
}

// toolUseCommand extracts the command string from a Bash-like tool input.
func toolUseCommand(input json.RawMessage) string {
	if len(input) == 0 {
		return ""
	}
	var obj map[string]any
	if err := json.Unmarshal(input, &obj); err != nil {
		return ""
	}
	if v, ok := obj["command"].(string); ok {
		return strings.TrimSpace(v)
	}
	return ""
}

// collectCheckpointReadback builds the deterministic readback block. When store
// is non-nil, tool results larger than checkpointRefMinBytes are written to the
// content-addressed ref store so the summary can point at them via
// full_artifact: paths instead of losing them when history is folded.
func collectCheckpointReadback(messages []types.Message, store *ToolResultRefStore) checkpointReadback {
	rb := checkpointReadback{Files: extractEarlierFiles(messages)}

	// First pass: map tool_use call ids to commands and keep result ids.
	cmds := make([]commandEntry, 0, 8)
	cmdIdx := make(map[string]int)
	refs := make([]string, 0, 8)
	refSeen := make(map[string]struct{})

	for _, msg := range messages {
		for _, block := range msg.Content {
			if block.Type == types.ContentBlockToolUse && block.Name == "Bash" {
				cmd := toolUseCommand(block.Input)
				if cmd == "" {
					continue
				}
				entry := commandEntry{Command: truncateOneLine(cmd, 240), CallID: block.ID}
				cmdIdx[block.ID] = len(cmds)
				cmds = append(cmds, entry)
				continue
			}
			if block.Type != types.ContentBlockToolResult {
				continue
			}
			if idx, ok := cmdIdx[block.ToolUseID]; ok {
				cmds[idx].IsError = block.IsError
				cmds[idx].Known = true
			}
			// Preserve large tool outputs as content-addressed artifacts.
			if store == nil || len(block.Content) <= checkpointRefMinBytes {
				continue
			}
			name, err := store.Put(block.Content)
			if err != nil {
				continue
			}
			p := store.Path(name)
			if idx, ok := cmdIdx[block.ToolUseID]; ok {
				cmds[idx].Artifact = p
				cmds[idx].Bytes = len(block.Content)
			}
			if _, ok := refSeen[p]; ok {
				continue
			}
			refSeen[p] = struct{}{}
			if len(refs) < checkpointMaxRefs {
				refs = append(refs, fmt.Sprintf("- call_id=%s bytes=%d full_artifact: %s",
					block.ToolUseID, len(block.Content), p))
			}
		}
	}
	if len(cmds) > checkpointMaxCommands {
		cmds = cmds[:checkpointMaxCommands]
	}
	rb.Commands = cmds
	rb.Refs = refs

	var sb strings.Builder
	if len(rb.Files) > 0 {
		sb.WriteString("<earlier_files note=\"already referenced before compaction; re-read only if needed\">\n")
		for _, f := range rb.Files {
			fmt.Fprintf(&sb, "- %s (%s)\n", f.Path, f.Tool)
		}
		sb.WriteString("</earlier_files>\n")
	}
	if len(rb.Commands) > 0 {
		sb.WriteString("<command_ledger note=\"verified commands and failed dead-ends; do not repeat failed commands unless conditions changed\">\n")
		for _, c := range rb.Commands {
			status := "unknown"
			if c.Known && c.IsError {
				status = "failed"
			} else if c.Known {
				status = "verified"
			}
			fmt.Fprintf(&sb, "- %s: `%s`", status, c.Command)
			if c.CallID != "" {
				fmt.Fprintf(&sb, " (call_id=%s", c.CallID)
				if c.Artifact != "" {
					fmt.Fprintf(&sb, " bytes=%d full_artifact: %s", c.Bytes, c.Artifact)
				}
				sb.WriteString(")")
			}
			sb.WriteString("\n")
		}
		sb.WriteString("</command_ledger>\n")
	}
	if len(rb.Refs) > 0 {
		sb.WriteString("<earlier_artifacts note=\"tool results folded away with the old history; use Read on full_artifact path, do not rerun the command\">\n")
		for _, r := range rb.Refs {
			sb.WriteString(r)
			sb.WriteString("\n")
		}
		sb.WriteString("</earlier_artifacts>\n")
	}
	rb.Text = sb.String()
	return rb
}

func truncateOneLine(s string, max int) string {
	s = strings.Join(strings.Fields(s), " ")
	return truncate(s, max)
}

// sortedFilePaths returns the unique paths from refs, sorted for stable prompt
// construction. Only used for prompt hints, never for the summary's identity.
func sortedFilePaths(refs []earlierFileRef) []string {
	seen := make(map[string]struct{}, len(refs))
	out := make([]string, 0, len(refs))
	for _, r := range refs {
		if _, ok := seen[r.Path]; ok {
			continue
		}
		seen[r.Path] = struct{}{}
		out = append(out, r.Path)
	}
	sort.Strings(out)
	return out
}
