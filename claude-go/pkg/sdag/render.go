package sdag

import (
	"bytes"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

const (
	renderMaxInjectBytes  = 24 * 1024
	renderMaxPromptTail   = 8 * 1024
	renderMaxDigestOutput = 4096
)

func renderTruncateBytes(s string, limit int, note string) string {
	if len(s) <= limit {
		return s
	}
	cut := s[:limit]
	// trim partial UTF-8 rune at boundary cleanly
	for len(cut) > 0 && (cut[len(cut)-1]&0xC0) == 0x80 {
		cut = cut[:len(cut)-1]
	}
	return cut + note
}

func renderTruncateValue(s string) string {
	if len(s) <= renderMaxInjectBytes {
		return s
	}
	// cut back to UTF-8 rune boundary
	cut := s[:renderMaxInjectBytes]
	for len(cut) > 0 && (cut[len(cut)-1]&0xC0) == 0x80 {
		cut = cut[:len(cut)-1]
	}
	return fmt.Sprintf("%s\n... [truncated: original %d bytes; use dag_inspect or upstream artifacts for full output]", cut, len(s))
}

func renderValueString(v any) string {
	if v == nil {
		return ""
	}
	if s, ok := v.(string); ok {
		return renderTruncateValue(s)
	}
	b, err := renderMarshalNoHTML(v)
	if err != nil {
		return renderTruncateValue(fmt.Sprint(v))
	}
	return renderTruncateValue(string(b))
}

func renderMarshalNoHTML(v any) ([]byte, error) {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return nil, err
	}
	out := buf.Bytes()
	if len(out) > 0 && out[len(out)-1] == '\n' {
		out = out[:len(out)-1]
	}
	return append([]byte(nil), out...), nil
}

// renderNodeEntryMap converts a NodeState into a plain map for expression/template lookup.
func renderNodeEntryMap(ns *NodeState) map[string]any {
	if ns == nil {
		return map[string]any{}
	}
	gateLogs := map[string]any{}
	for _, gr := range ns.GateResults {
		tail := gr.StdoutTail
		if !gr.Passed && gr.StderrTail != "" {
			tail = gr.StderrTail
		}
		gateLogs[gr.GateID] = map[string]any{
			"tail":     tail,
			"stdout":   gr.StdoutTail,
			"stderr":   gr.StderrTail,
			"passed":   gr.Passed,
			"exitCode": gr.ExitCode,
		}
	}
	return map[string]any{
		"status":         string(ns.Status),
		"verdict":        ns.Verdict,
		"outputs":        ns.Outputs,
		"lastOutput":     ns.LastOutput,
		"iteration":      ns.Iteration,
		"attempt":        ns.Attempt,
		"model":          ns.Model,
		"executionTrack": ns.ExecutionTrack,
		"sessionId":      ns.SessionID,
		"workerId":       ns.WorkerID,
		"lastError":      ns.LastError,
		"error":          ns.LastError,
		"gateResults":    ns.GateResults,
		"gateLogs":       gateLogs,
	}
}

func renderExprEnv(state *DagRunState, all map[string]*NodeState) map[string]any {
	nodes := map[string]any{}
	if state != nil {
		for id, ns := range state.Nodes {
			nodes[id] = renderNodeEntryMap(ns)
		}
	}
	for id, ns := range all {
		if _, ok := nodes[id]; !ok {
			nodes[id] = renderNodeEntryMap(ns)
		}
	}
	var params any
	if state != nil {
		params = state.Params
	}
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"nodes": nodes, "params": params}
}

func renderEdgeConditionEnv(state *DagRunState, upstream *NodeState) map[string]any {
	outputs := map[string]any{}
	if upstream != nil {
		for k, v := range upstream.Outputs {
			outputs[k] = v
		}
	}
	verdict := ""
	if upstream != nil {
		verdict = upstream.Verdict
	}
	outputs["verdict"] = verdict
	env := renderExprEnv(state, nil)
	env["outputs"] = outputs
	env["verdict"] = verdict
	env["node"] = renderNodeEntryMap(upstream)
	return env
}

func renderResolveInputMappingRef(ref string, state *DagRunState, upstream *NodeState) any {
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return nil
	}
	env := renderExprEnv(state, nil)
	if upstream != nil {
		up := renderNodeEntryMap(upstream)
		up["gateLogs"] = renderNodeEntryMap(upstream)["gateLogs"]
		env["upstream"] = up
	}
	if strings.HasPrefix(ref, "nodes.") || strings.HasPrefix(ref, "params.") || strings.HasPrefix(ref, "upstream.") {
		return exprLookupPath(ref, env)
	}
	// Relative to upstream node (verdict, outputs.summary, lastOutput, gateLogs.x.tail)
	if upstream != nil {
		return exprLookupPath(ref, renderNodeEntryMap(upstream))
	}
	return exprLookupPath(ref, env)
}

// RenderNodePrompt renders the node's prompt template plus upstream handoff digest and extra instructions.
func RenderNodePrompt(spec *SessionDagSpec, node *NodeState, all map[string]*NodeState, extra string) string {
	if node == nil {
		return ""
	}
	var ns *NodeSpec
	if spec != nil {
		ns = graphSpecNodeByID(spec, node.NodeID)
	}
	base := ""
	if ns != nil {
		base = ns.Prompt
		if base == "" && ns.Title != "" {
			base = ns.Title
		}
	}
	if base == "" {
		base = fmt.Sprintf("Execute DAG node %s.", node.NodeID)
	}

	ic := node.InputContext
	var paramsVal any = map[string]any{}
	if ic != nil {
		if p, ok := ic["params"]; ok && p != nil {
			paramsVal = p
		}
	}
	feedbackIter := node.Iteration
	feedbackEnv := map[string]any{
		"block":     node.FeedbackContext,
		"findings":  node.FeedbackContext,
		"iteration": feedbackIter,
	}

	// lookup in `inputs.` space
	lookupInputs := func(rest string) any {
		parts := strings.Split(rest, ".")
		if len(parts) == 0 || parts[0] == "" {
			return nil
		}
		head := parts[0]
		if ic != nil {
			if v, ok := ic[head]; ok && v != nil {
				if len(parts) == 1 {
					return v
				}
				// walk remainder inside mapped value
				subEnv := map[string]any{"v": v}
				return exprLookupPath("v."+strings.Join(parts[1:], "."), subEnv)
			}
		}
		if up, ok := all[head]; ok && up != nil {
			subEnv := renderNodeEntryMap(up)
			subEnv["status"] = string(up.Status)
			if len(parts) == 1 {
				return subEnv
			}
			return exprLookupPath(strings.Join(parts[1:], "."), subEnv)
		}
		return nil
	}

	// Replace {{ ... }} placeholders deterministically.
	var out strings.Builder
	rest := base
	usedFeedbackVar := false
	usedInputKeys := map[string]bool{}
	for {
		start := strings.Index(rest, "{{")
		if start < 0 {
			out.WriteString(rest)
			break
		}
		endRel := strings.Index(rest[start+2:], "}}")
		if endRel < 0 {
			out.WriteString(rest)
			break
		}
		end := start + 2 + endRel
		out.WriteString(rest[:start])
		exprStr := strings.TrimSpace(rest[start+2 : end])
		if strings.HasPrefix(exprStr, "feedback.") {
			usedFeedbackVar = true
		}
		if strings.HasPrefix(exprStr, "inputs.") {
			parts := strings.SplitN(exprStr, ".", 3)
			if len(parts) >= 2 && parts[1] != "" {
				usedInputKeys[parts[1]] = true
			}
		}
		val := renderResolveTemplatePath(exprStr, paramsVal, node, lookupInputs, feedbackEnv)
		out.WriteString(renderValueString(val))
		rest = rest[end+2:]
	}
	prompt := out.String()

	// Upstream digest section
	upstreamIDs := renderUpstreamIDs(spec, node.NodeID, all)
	if len(ic) > 0 || len(upstreamIDs) > 0 {
		type nodeDigest struct {
			Status   string         `json:"status"`
			Verdict  string         `json:"verdict,omitempty"`
			Outputs  map[string]any `json:"outputs,omitempty"`
			LastText string         `json:"lastOutput,omitempty"`
			GateInfo string         `json:"gates,omitempty"`
		}
		digests := map[string]nodeDigest{}
		for _, id := range upstreamIDs {
			up := all[id]
			if up == nil {
				continue
			}
			d := nodeDigest{
				Status:   string(up.Status),
				Verdict:  up.Verdict,
				Outputs:  up.Outputs,
				LastText: renderTruncateBytes(up.LastOutput, renderMaxDigestOutput, "\n...[truncated]"),
			}
			if len(up.GateResults) > 0 {
				passed := 0
				for _, gr := range up.GateResults {
					if gr.Passed {
						passed++
					}
				}
				d.GateInfo = fmt.Sprintf("%d/%d passed", passed, len(up.GateResults))
			}
			digests[id] = d
		}
		mappedOnly := map[string]any{}
		for k, v := range ic {
			if k == "params" || usedInputKeys[k] {
				continue
			}
			mappedOnly[k] = renderTruncateValue(renderValueString(v))
		}
		payload := map[string]any{"upstreamNodes": digests}
		if len(mappedOnly) > 0 {
			payload["mappedInputs"] = mappedOnly
		}
		if b, err := renderMarshalNoHTML(payload); err == nil {
			digestStr := renderTruncateBytes(string(b), 32*1024, "\n...[digest truncated]")
			prompt += "\n\n## Upstream handoff context (structured)\n```json\n" + digestStr + "\n```\n"
		}
	}

	if node.FeedbackContext != "" && !usedFeedbackVar {
		prompt += "\n\n## Feedback / review findings\n" + renderTruncateBytes(node.FeedbackContext, renderMaxPromptTail, "\n...[truncated]") + "\n"
	}
	if strings.TrimSpace(extra) != "" {
		prompt += "\n\n## Additional instructions\n" + extra
	}
	return prompt
}

func renderResolveTemplatePath(p string, paramsVal any, node *NodeState, lookupInputs func(string) any, feedbackEnv map[string]any) any {
	p = strings.TrimSpace(p)
	if p == "" {
		return nil
	}
	switch {
	case strings.HasPrefix(p, "params."):
		return exprLookupPath("p."+strings.TrimPrefix(p, "params."), map[string]any{"p": paramsVal})
	case p == "params":
		return paramsVal
	case strings.HasPrefix(p, "inputs."):
		return lookupInputs(strings.TrimPrefix(p, "inputs."))
	case strings.HasPrefix(p, "feedback."):
		return exprLookupPath(p, map[string]any{"feedback": feedbackEnv})
	case strings.HasPrefix(p, "outputs."):
		return exprLookupPath("o."+strings.TrimPrefix(p, "outputs."), map[string]any{"o": node.Outputs})
	case p == "outputs":
		return node.Outputs
	case p == "verdict":
		return node.Verdict
	case p == "node.lastOutput":
		return node.LastOutput
	default:
		// best-effort lookup against upstream map / params (e.g. {{dev.verdict}})
		return nil
	}
}

func renderUpstreamIDs(spec *SessionDagSpec, nodeID string, all map[string]*NodeState) []string {
	seen := map[string]bool{}
	var out []string
	if spec != nil {
		for _, e := range spec.Edges {
			if e.To == nodeID && !seen[e.From] {
				seen[e.From] = true
				out = append(out, e.From)
			}
		}
	}
	var extra []string
	for id := range all {
		if !seen[id] {
			// only include nodes that have produced outputs/verdict when spec edges absent
			if spec == nil || len(spec.Edges) == 0 {
				extra = append(extra, id)
			}
		}
	}
	sort.Strings(extra)
	return append(out, extra...)
}

func renderCell(s string, maxLen int) string {
	s = strings.ReplaceAll(s, "|", "/")
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.TrimSpace(s)
	if maxLen > 0 && len(s) > maxLen {
		s = s[:maxLen]
	}
	return s
}

// RenderWake renders the coordinator wake markdown. It contains WakeTokenPlaceholder
// ONLY inside the tool auth templates so Manager can substitute plaintext runToken.
func RenderWake(state *DagRunState, toolsBaseURL string) string {
	if state == nil {
		return "# SDAG Coordinator Wake\n\n(no state)\n"
	}
	base := strings.TrimRight(toolsBaseURL, "/")
	if base == "" {
		base = strings.TrimRight(state.ToolsBaseURL, "/")
	}
	if base == "" {
		base = "http://127.0.0.1:18089/sdag-tools"
	}

	var b strings.Builder
	specName := state.Spec.Name
	fmt.Fprintf(&b, "# SDAG Coordinator Wake\n\n")
	fmt.Fprintf(&b, "- run_id: `%s` (name: %s)\n", state.RunID, renderCell(specName, 60))
	wakeSeq := state.WakeSeq
	if state.Coordinator.PendingOutbox != nil {
		fmt.Fprintf(&b, "- wake_seq: %d (turn_key `%s`)\n", wakeSeq, state.Coordinator.PendingOutbox.TurnKey)
	} else {
		fmt.Fprintf(&b, "- wake_seq: %d\n", wakeSeq)
	}
	fmt.Fprintf(&b, "- status: `%s` | spec_version: %d | coordinator model: `%s` | track: `%s`\n", state.Status, state.SpecVersion, state.Coordinator.Model, state.Coordinator.ExecutionTrack)
	fmt.Fprintf(&b, "- tools_base_url: `%s`\n\n", base)

	// Delta inbox items
	b.WriteString("## Inbox delta since last wake\n")
	var delta []InboxItem
	for _, it := range state.Inbox {
		if it.Seq > state.LastWokenInboxSeq {
			delta = append(delta, it)
		}
	}
	if len(delta) == 0 {
		start := 0
		if len(state.Inbox) > 20 {
			start = len(state.Inbox) - 20
		}
		delta = append(delta, state.Inbox[start:]...)
	}
	if len(delta) > 20 {
		delta = delta[len(delta)-20:]
	}
	fmt.Fprintf(&b, "inbox_seq=%d, last_woken_inbox_seq=%d\n", state.InboxSeq, state.LastWokenInboxSeq)
	if len(delta) == 0 {
		b.WriteString("- (no new inbox items; initial review / reconcile)\n")
	}
	for _, it := range delta {
		nodePart := ""
		if it.NodeID != "" {
			nodePart = " node=" + it.NodeID
		}
		fmt.Fprintf(&b, "- [#%d %s%s] %s\n", it.Seq, it.Type, nodePart, renderCell(it.Summary, 260))
	}
	b.WriteString("\n")

	// Node table
	b.WriteString("## Nodes\n\n| id | kind | status | iter/att | track | model | verdict | error |\n|---|---|---|---|---|---|---|---|\n")
	kindByID := map[string]string{}
	inSpec := map[string]bool{}
	for _, ns := range state.Spec.Nodes {
		kindByID[ns.ID] = ns.Kind
		inSpec[ns.ID] = true
	}
	writeRow := func(id string) {
		ns := state.Nodes[id]
		if ns == nil {
			return
		}
		fmt.Fprintf(&b, "| %s | %s | %s | %d/%d | %s | %s | %s | %s |\n",
			renderCell(id, 32), renderCell(kindByID[id], 10), string(ns.Status), ns.Iteration, ns.Attempt,
			renderCell(ns.ExecutionTrack, 10), renderCell(ns.Model, 32), renderCell(ns.Verdict, 8), renderCell(ns.LastError, 72))
	}
	count := 0
	for _, ns := range state.Spec.Nodes {
		if count >= 80 {
			break
		}
		writeRow(ns.ID)
		count++
	}
	var extraIDs []string
	for id := range state.Nodes {
		if !inSpec[id] {
			extraIDs = append(extraIDs, id)
		}
	}
	sort.Strings(extraIDs)
	for _, id := range extraIDs {
		if count >= 80 {
			break
		}
		writeRow(id)
		count++
	}
	b.WriteString("\n")

	// Open decisions
	openCount := 0
	for _, d := range state.OpenDecisions {
		if d.Status == "open" {
			openCount++
		}
	}
	fmt.Fprintf(&b, "## Open decisions (%d)\n", openCount)
	for _, d := range state.OpenDecisions {
		if d.Status != "open" {
			continue
		}
		var opts []string
		for _, o := range d.Options {
			opts = append(opts, o.Value+"("+o.Label+")")
		}
		fmt.Fprintf(&b, "- `%s` reason=%s node=%s: %s | options: %s\n", d.ID, d.Reason, d.NodeID, renderCell(d.Question, 180), strings.Join(opts, ", "))
	}
	b.WriteString("\n")

	// Budget & feedback
	b.WriteString("## Budget & progress\n")
	fmt.Fprintf(&b, "- tokens: %d / %d | nodeTurns: %d | coordinatorWakes: %d / %d\n",
		state.BudgetUsed.Tokens, state.Spec.Budget.MaxTotalTokens, state.BudgetUsed.NodeTurns, state.BudgetUsed.CoordinatorWakes, state.Spec.Budget.MaxCoordinatorWakes)
	if len(state.FeedbackIters) > 0 {
		keys := make([]string, 0, len(state.FeedbackIters))
		for k := range state.FeedbackIters {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		var parts []string
		for _, k := range keys {
			parts = append(parts, fmt.Sprintf("%s=%d", k, state.FeedbackIters[k]))
		}
		fmt.Fprintf(&b, "- feedbackIters: %s\n", strings.Join(parts, ", "))
	}
	fmt.Fprintf(&b, "- lastCheckpoint: %s\n", renderCell(state.Coordinator.LastCheckpoint, 800))
	fmt.Fprintf(&b, "- expectedNext: %s\n\n", renderCell(state.Coordinator.ExpectedNext, 800))

	// Coordinator instructions
	b.WriteString("## Your role & rules\n")
	b.WriteString("You are the DAG coordinator. Drive nodes to completion via tools below.\n")
	b.WriteString("- NEVER modify user-specified models: passing `model` in any tool args is rejected with `model_locked`.\n")
	b.WriteString("- NEVER sleep, busy-poll, or poll in a loop. Do one round of work, call `dag_checkpoint`, then END YOUR TURN. You will be woken automatically when nodes settle, gates finish, or decisions are answered.\n")
	b.WriteString("- Dispatch `ready` nodes with `dag_dispatch` (unless node autoDispatch already dispatched). Inspect node transcripts with `dag_inspect` when needed.\n")
	b.WriteString("- Handle node failures (`onFailure`), review FAIL verdicts, feedback loops and open decisions per charter. Never busy-wait on human decisions: checkpoint and end your turn.\n\n")

	// Tool curl examples (all 7)
	b.WriteString("## Tool call examples (curl)\n")
	b.WriteString("Every mutating tool accepts `clientCallId` for idempotent replay. Use fresh clientCallId per NEW logical call.\n\n")
	wakeForCID := state.WakeSeq
	if wakeForCID == 0 {
		wakeForCID = 1
	}
	cid := func(suffix string) string { return fmt.Sprintf("c-%s-%d-%s", state.RunID, wakeForCID, suffix) }
	firstNode := ""
	readyNode := ""
	for _, ns := range state.Spec.Nodes {
		if firstNode == "" {
			firstNode = ns.ID
		}
		if n, ok := state.Nodes[ns.ID]; ok && n.Status == NodeReady && readyNode == "" {
			readyNode = ns.ID
		}
	}
	if readyNode == "" {
		readyNode = firstNode
	}
	if firstNode == "" {
		firstNode = "<nodeId>"
		readyNode = "<nodeId>"
	}
	auth := map[string]any{"runId": state.RunID, "runToken": WakeTokenPlaceholder}
	mkBody := func(extra map[string]any, cidVal string) string {
		m := map[string]any{"_auth": auth}
		for k, v := range extra {
			m[k] = v
		}
		if cidVal != "" {
			m["clientCallId"] = cidVal
		}
		bs, _ := renderMarshalNoHTML(m)
		return string(bs)
	}
	type ex struct{ name, body string }
	examples := []ex{
		{ToolReadState, mkBody(map[string]any{}, cid("read"))},
		{ToolInspect, mkBody(map[string]any{"nodeId": firstNode}, cid("inspect"))},
		{ToolDispatch, mkBody(map[string]any{"nodeIds": []string{readyNode}}, cid("dispatch"))},
		{ToolProposePatch, mkBody(map[string]any{
			"patch":  []map[string]any{{"op": "replace", "path": "/coordinator/charter", "value": state.Spec.Coordinator.Charter}},
			"reason": "clarify charter",
		}, cid("patch"))},
		{ToolRunGate, mkBody(map[string]any{"nodeId": firstNode}, cid("gate"))},
		{ToolRequestDecision, mkBody(map[string]any{
			"question": "Need a decision on ...",
			"options":  []map[string]any{{"value": "approve", "label": "批准"}, {"value": "reject", "label": "拒绝"}},
		}, cid("decision"))},
		{ToolCheckpoint, mkBody(map[string]any{"summary": "<what was done>", "expectedNext": "<what to do on next wake>"}, cid("ckpt"))},
	}
	for _, e := range examples {
		fmt.Fprintf(&b, "- `%s`:\n  `curl -s -X POST %s/%s -H 'Content-Type: application/json' -d '%s'`\n", e.name, base, e.name, e.body)
	}
	return b.String()
}
