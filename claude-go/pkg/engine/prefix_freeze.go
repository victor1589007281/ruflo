package engine

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"strings"

	"github.com/anthropic/claude-go/pkg/types"
)

// prefixFreezeState is the session-level frozen system prompt + tool schema
// snapshot. Freeze guarantees that reused turns send the exact same frozen
// slices, and that every actual prefix change is accounted as an epoch bump
// with an explicit reason (observation only; never changes permissions).
type prefixFreezeState struct {
	valid          bool
	epoch          int
	system         []string
	tools          []types.APITool
	systemHash     [32]byte
	toolsHash      [32]byte
	model          string
	turn           int
	explicitReason string
}

func hashSystemPrompt(system []string) ([32]byte, int) {
	h := sha256.New()
	var lenBuf [8]byte
	total := 0
	for _, line := range system {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(line)))
		h.Write(lenBuf[:])
		h.Write([]byte(line))
		total += len(line)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out, total
}

func hashAPITools(tools []types.APITool) [32]byte {
	h := sha256.New()
	var lenBuf [8]byte
	for _, t := range tools {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(t.Name)))
		h.Write(lenBuf[:])
		h.Write([]byte(t.Name))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(t.Description)))
		h.Write(lenBuf[:])
		h.Write([]byte(t.Description))
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(t.InputSchema)))
		h.Write(lenBuf[:])
		h.Write(t.InputSchema)
	}
	var out [32]byte
	copy(out[:], h.Sum(nil))
	return out
}

func cloneAPITools(tools []types.APITool) []types.APITool {
	if len(tools) == 0 {
		return nil
	}
	out := make([]types.APITool, len(tools))
	for i, t := range tools {
		out[i] = t
		if len(t.InputSchema) > 0 {
			out[i].InputSchema = append([]byte(nil), t.InputSchema...)
		}
	}
	return out
}

func combinedPrefixHash(model string, systemHash, toolsHash [32]byte) string {
	h := sha256.New()
	h.Write([]byte(model))
	h.Write([]byte{0})
	h.Write(systemHash[:])
	h.Write(toolsHash[:])
	return hex.EncodeToString(h.Sum(nil))[:12]
}

// InvalidatePrefix marks the frozen prefix dirty with an explicit reason. The
// next model request bumps the epoch with that reason and captures a fresh
// snapshot. Reason is trimmed; empty defaults to "explicit_refresh".
func (e *QueryEngine) InvalidatePrefix(reason string) {
	if e == nil {
		return
	}
	reason = strings.TrimSpace(reason)
	if reason == "" {
		reason = "explicit_refresh"
	}
	e.obsMu.Lock()
	e.prefix.explicitReason = reason
	e.obsMu.Unlock()
}

// RefreshPrefix is an alias of InvalidatePrefix for callers that phrase the
// intent as forcing a refresh (e.g. memory edited / skill catalog changed).
func (e *QueryEngine) RefreshPrefix(reason string) {
	e.InvalidatePrefix(reason)
}

// PrefixFreezeStats returns a snapshot of the prefix freeze observation.
func (e *QueryEngine) PrefixFreezeStats() types.PrefixFreezeStats {
	if e == nil {
		return types.PrefixFreezeStats{}
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	st := e.prefixStats
	if e.Config != nil {
		st.Enabled = e.Config.FreezePrefix
	}
	if len(e.prefixStats.Reasons) > 0 {
		st.Reasons = make(map[string]int, len(e.prefixStats.Reasons))
		for k, v := range e.prefixStats.Reasons {
			st.Reasons[k] = v
		}
	}
	return st
}

// applyPrefixFreeze is called right before a model request with the freshly
// assembled system prompt and full tool list (before final-turn tool strip).
// When FreezePrefix is disabled it returns inputs unchanged. When enabled it
// freezes the first request's exact system/tool slices, reuses them on every
// matching turn, and bumps the epoch with an explicit reason whenever the
// model, system prompt, tool schema or an explicit invalidation changes the
// prefix. stripTools keeps the frozen snapshot intact while sending an empty
// tool list for the final turn.
func (e *QueryEngine) applyPrefixFreeze(systemPrompt []string, apiTools []types.APITool, model string, turn int, stripTools bool) ([]string, []types.APITool) {
	if e == nil || e.Config == nil || !e.Config.FreezePrefix {
		if stripTools {
			return systemPrompt, nil
		}
		return systemPrompt, apiTools
	}
	e.obsMu.Lock()
	defer e.obsMu.Unlock()
	if e.prefixStats.Reasons == nil {
		e.prefixStats.Reasons = make(map[string]int)
	}
	s := &e.prefix
	sysHash, sysBytes := hashSystemPrompt(systemPrompt)
	toolsHash := hashAPITools(apiTools)

	reason := ""
	switch {
	case !s.valid:
		reason = "first_turn"
	case s.explicitReason != "":
		reason = s.explicitReason
	case model != s.model:
		reason = "model_changed"
	case sysHash != s.systemHash && toolsHash != s.toolsHash:
		reason = "system_prompt_changed+tools_changed"
	case sysHash != s.systemHash:
		reason = "system_prompt_changed"
	case toolsHash != s.toolsHash:
		reason = "tools_changed"
	}
	if reason != "" {
		if !s.valid {
			s.epoch = 1
		} else {
			s.epoch++
			e.prefixStats.Refreshes++
		}
		s.valid = true
		s.system = append([]string(nil), systemPrompt...)
		s.tools = cloneAPITools(apiTools)
		s.systemHash = sysHash
		s.toolsHash = toolsHash
		s.model = model
		s.turn = turn
		s.explicitReason = ""
		e.prefixStats.Epoch = s.epoch
		e.prefixStats.LastRefreshReason = reason
		e.prefixStats.LastRefreshTurn = turn
		e.prefixStats.Reasons[reason]++
		e.prefixStats.FrozenModel = model
		e.prefixStats.FrozenSystemBytes = sysBytes
		e.prefixStats.FrozenTools = len(s.tools)
		e.prefixStats.PrefixHash = combinedPrefixHash(model, sysHash, toolsHash)
	} else {
		e.prefixStats.ReusedTurns++
	}

	outSystem := s.system
	if stripTools {
		e.prefixStats.StrippedTurns++
		return outSystem, nil
	}
	return outSystem, s.tools
}

// prefixDebugString is a small helper used by tests/logs to describe the
// frozen snapshot without exposing full prompt text.
func (s prefixFreezeState) debugString() string {
	if !s.valid {
		return "unfrozen"
	}
	return fmt.Sprintf("epoch=%d model=%s tools=%d systemLines=%d", s.epoch, s.model, len(s.tools), len(s.system))
}
