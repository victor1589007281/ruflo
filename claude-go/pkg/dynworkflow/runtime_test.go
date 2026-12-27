package dynworkflow

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func echoAgent(calls *[]string, mu *sync.Mutex) AgentFunc {
	return func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
		if mu != nil {
			mu.Lock()
			*calls = append(*calls, prompt)
			mu.Unlock()
		}
		if opts.OnEvent != nil {
			opts.OnEvent(AgentEvent{Kind: "tool_start", ToolName: "Bash", ToolSummary: "echo hi", Tokens: 2, ToolUses: 1})
		}
		return AgentResult{Text: "r:" + prompt, Tokens: 10, ToolUses: 1}, nil
	}
}

func TestRunParallelPipelineAndArtifacts(t *testing.T) {
	dir := t.TempDir()
	script := `export const meta = {
  name: 'demo',
  description: 'demo workflow',
  whenToUse: 'tests',
  phases: [{ title: 'Plan', detail: 'think' }, { title: 'Exec' }],
}
phase('Plan')
log('starting')
const a = await agent('task a', { label: 'A' })
const items = [1, 2, 3]
const out = await pipeline(items,
  async (x) => await agent('stage1 ' + x, { phase: 'Exec' }),
  async (prev, orig) => prev + ':' + orig,
)
const par = await parallel([
  () => agent('p1'),
  () => { throw new Error('boom') },
  () => agent('p2'),
])
return { a, out, par, args }
`
	var calls []string
	var mu sync.Mutex
	var snaps []Snapshot
	res, err := Run(context.Background(), Options{
		Script:        script,
		Args:          map[string]any{"k": "v"},
		ArgsSet:       true,
		TranscriptDir: dir,
		RunAgent:      echoAgent(&calls, &mu),
		OnProgress: func(s Snapshot) {
			snaps = append(snaps, s)
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if res.Status != "completed" {
		t.Fatalf("status = %q", res.Status)
	}
	m, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("value type = %T", res.Value)
	}
	if m["a"] != "r:task a" {
		t.Errorf("a = %#v", m["a"])
	}
	out, _ := m["out"].([]any)
	if len(out) != 3 || out[0] != "r:stage1 1:1" || out[2] != "r:stage1 3:3" {
		t.Errorf("out = %#v", out)
	}
	par, _ := m["par"].([]any)
	if len(par) != 3 || par[0] != "r:p1" || par[1] != nil || par[2] != "r:p2" {
		t.Errorf("par = %#v", par)
	}
	args, _ := m["args"].(map[string]any)
	if args["k"] != "v" {
		t.Errorf("args = %#v", m["args"])
	}
	if res.AgentCount != 6 {
		t.Errorf("AgentCount = %d, want 6", res.AgentCount)
	}
	// Phases: Plan + Exec + dynamic (none) = 2.
	if len(res.Snapshot.Phases) != 2 {
		t.Errorf("phases = %#v", res.Snapshot.Phases)
	}
	// All agents done with tool info from events.
	for _, a := range res.Snapshot.Agents {
		if a.State != "done" {
			t.Errorf("agent %s state = %s", a.ID, a.State)
		}
		if a.LastToolName != "Bash" || a.LastToolSummary != "echo hi" {
			t.Errorf("agent %s tool = %q/%q", a.ID, a.LastToolName, a.LastToolSummary)
		}
		if a.Tokens != 10 || a.ToolCalls != 1 {
			t.Errorf("agent %s totals = %d/%d", a.ID, a.Tokens, a.ToolCalls)
		}
	}
	if res.TotalTokens != 60 || res.ToolUses != 6 {
		t.Errorf("totals = %d/%d", res.TotalTokens, res.ToolUses)
	}
	// Progress snapshots should include intermediate states.
	sawProgress := false
	for _, s := range snaps {
		for _, a := range s.Agents {
			if a.State == "progress" {
				sawProgress = true
			}
		}
	}
	if !sawProgress {
		t.Errorf("expected a progress snapshot")
	}
	// Artifacts.
	for _, f := range []string{"script.js", "journal.jsonl", "agent-a1.jsonl", "agent-a2.jsonl"} {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("missing artifact %s: %v", f, err)
		}
	}
	journal, err := os.ReadFile(filepath.Join(dir, "journal.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	j := string(journal)
	if !strings.Contains(j, `"type":"launched"`) || !strings.Contains(j, `"type":"started"`) || !strings.Contains(j, `"type":"result"`) {
		t.Errorf("journal missing records:\n%s", j)
	}
	agentFile, err := os.ReadFile(filepath.Join(dir, "agent-a1.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(agentFile), `"role":"user"`) || !strings.Contains(string(agentFile), `"role":"assistant"`) {
		t.Errorf("agent transcript unexpected:\n%s", agentFile)
	}
}

func TestStructuredOutputRetry(t *testing.T) {
	attempts := 0
	schema := map[string]any{
		"type":       "object",
		"properties": map[string]any{"answer": map[string]any{"type": "string"}},
		"required":   []string{"answer"},
	}
	script := `export const meta = { name: 'schema', description: 'schema test' }
const r = await agent('give json', { schema: {
  type: 'object',
  properties: { answer: { type: 'string' } },
  required: ['answer'],
} })
return r
`
	res, err := Run(context.Background(), Options{
		Script: script,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			attempts++
			if len(opts.Schema) == 0 {
				t.Errorf("expected schema in AgentOptions")
			}
			_ = schema
			if attempts == 1 {
				return AgentResult{Text: "sorry, not json", Tokens: 7, ToolUses: 1}, nil
			}
			if !strings.Contains(prompt, "previous response was rejected") {
				t.Errorf("retry prompt missing validation feedback: %s", prompt)
			}
			return AgentResult{Text: "```json\n{\"answer\":\"ok\"}\n```", Tokens: 5, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
	m, _ := res.Value.(map[string]any)
	if m["answer"] != "ok" {
		t.Errorf("result = %#v", res.Value)
	}
	if res.TotalTokens != 12 || res.ToolUses != 2 {
		t.Errorf("totals = %d/%d, want 12/2", res.TotalTokens, res.ToolUses)
	}
	if len(res.Snapshot.Agents) != 1 || res.Snapshot.Agents[0].Attempt != 2 {
		t.Errorf("agent snapshot = %#v", res.Snapshot.Agents)
	}
}

func TestInvalidSchemaRejects(t *testing.T) {
	script := `export const meta = { name: 'badschema', description: 'bad' }
try {
  await agent('x', { schema: { type: 'string' } })
  return 'no-error'
} catch (e) {
  return 'caught:' + String(e.message)
}
`
	res, err := Run(context.Background(), Options{Script: script})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if s, _ := res.Value.(string); !strings.HasPrefix(s, "caught:") || !strings.Contains(s, "schema") {
		t.Errorf("value = %#v", res.Value)
	}
}

func TestAgentErrorResolvesNull(t *testing.T) {
	script := `export const meta = { name: 'err', description: 'err' }
const v = await agent('fail')
return { isNull: v === null }
`
	res, err := Run(context.Background(), Options{
		Script: script,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			return AgentResult{}, errors.New("kaboom")
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	m, _ := res.Value.(map[string]any)
	if m["isNull"] != true {
		t.Errorf("value = %#v", res.Value)
	}
	a := res.Snapshot.Agents[0]
	if a.State != "error" || !strings.Contains(a.Error, "kaboom") {
		t.Errorf("agent state = %#v", a)
	}
}

func TestWorkflowError(t *testing.T) {
	script := `export const meta = { name: 'throw', description: 'throw' }
throw new Error('boom-top')
`
	res, err := Run(context.Background(), Options{Script: script})
	if err == nil || !strings.Contains(err.Error(), "boom-top") {
		t.Fatalf("err = %v", err)
	}
	if res == nil || res.Status != "failed" || !strings.Contains(res.Error, "boom-top") {
		t.Fatalf("res = %#v", res)
	}
	if !res.Snapshot.Done || res.Snapshot.Status != "failed" {
		t.Errorf("snapshot = %#v", res.Snapshot)
	}
}

func TestBudgetAndAgentCapAndMaxItems(t *testing.T) {
	budgetScript := `export const meta = { name: 'budget', description: 'budget' }
let ok = 0
for (let i = 0; i < 3; i++) {
  try {
    await agent('p' + i)
    ok++
  } catch (e) {
    return { ok, err: String(e.message), spent: budget.spent() }
  }
}
return { ok, err: '' }
`
	res, err := Run(context.Background(), Options{
		Script:      budgetScript,
		BudgetTotal: 20,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			return AgentResult{Text: "ok", Tokens: 15, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	m, _ := res.Value.(map[string]any)
	if m["ok"] != float64(2) || !strings.Contains(m["err"].(string), "budget") || m["spent"] != float64(30) {
		t.Errorf("budget value = %#v", res.Value)
	}

	capScript := `export const meta = { name: 'cap', description: 'cap' }
let ok = 0
let lastErr = ''
for (let i = 0; i < 3; i++) {
  try { await agent('c' + i); ok++ } catch (e) { lastErr = String(e.message) }
}
return { ok, lastErr }
`
	res, err = Run(context.Background(), Options{
		Script:    capScript,
		MaxAgents: 2,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			return AgentResult{Text: "ok", Tokens: 1, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	m, _ = res.Value.(map[string]any)
	if m["ok"] != float64(2) || !strings.Contains(m["lastErr"].(string), "limit") {
		t.Errorf("cap value = %#v", res.Value)
	}

	itemsScript := `export const meta = { name: 'items', description: 'items' }
try {
  await parallel([() => 1, () => 2, () => 3])
  return 'no-error'
} catch (e) {
  return 'caught:' + String(e.message)
}
`
	res, err = Run(context.Background(), Options{Script: itemsScript, MaxItems: 2})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if s, _ := res.Value.(string); !strings.HasPrefix(s, "caught:") || !strings.Contains(s, "at most 2") {
		t.Errorf("items value = %#v", res.Value)
	}
}

func TestDeterminismGuards(t *testing.T) {
	script := `export const meta = { name: 'det', description: 'det' }
const out = {}
try { Date.now(); out.now = 'allowed' } catch (e) { out.now = 'threw' }
try { Math.random(); out.random = 'allowed' } catch (e) { out.random = 'threw' }
try { new Date(); out.date = 'allowed' } catch (e) { out.date = 'threw' }
try { out.ctor = new Date(0).getTime() } catch (e) { out.ctor = 'threw' }
try { out.parse = Date.parse('1970-01-01T00:00:00Z') } catch (e) { out.parse = 'threw' }
out.undef = typeof undefinedGlobal
return out
`
	res, err := Run(context.Background(), Options{Script: script})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	m, _ := res.Value.(map[string]any)
	if m["now"] != "threw" || m["random"] != "threw" || m["date"] != "threw" {
		t.Errorf("guards = %#v", m)
	}
	if m["ctor"] != float64(0) {
		t.Errorf("new Date(0) = %#v", m["ctor"])
	}
	if m["parse"] != float64(0) {
		t.Errorf("Date.parse = %#v", m["parse"])
	}
	if m["undef"] != "undefined" {
		t.Errorf("undef = %#v", m["undef"])
	}
}

func TestNestedWorkflow(t *testing.T) {
	dir := t.TempDir()
	childPath := filepath.Join(dir, "child.js")
	child := `export const meta = { name: 'child', description: 'child wf', phases: [{ title: 'ChildPhase' }] }
phase('ChildPhase')
const v = await agent('child task', { label: 'C' })
return { v, args }
`
	if err := os.WriteFile(childPath, []byte(child), 0o644); err != nil {
		t.Fatal(err)
	}
	nestedPath := filepath.Join(dir, "nested.js")
	if err := os.WriteFile(nestedPath, []byte(`export const meta = { name: 'nested', description: 'nested child' }
return await workflow({ scriptPath: `+quoteJS(nestedPath)+` })
`), 0o644); err != nil {
		t.Fatal(err)
	}
	parent := `export const meta = { name: 'parent', description: 'parent wf' }
const a = await agent('parent task')
const c = await workflow({ scriptPath: ` + quoteJS(childPath) + ` }, { x: 7 })
let nestedErr = ''
try { await workflow({ scriptPath: ` + quoteJS(nestedPath) + ` }) } catch (e) { nestedErr = String(e.message) }
return { a, c, nestedErr }
`
	var live atomic.Int32
	res, err := Run(context.Background(), Options{
		Script:        parent,
		TranscriptDir: dir + "/wf",
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			live.Add(1)
			return AgentResult{Text: "done:" + prompt, Tokens: 11, ToolUses: 2}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	m, _ := res.Value.(map[string]any)
	if m["a"] != "done:parent task" {
		t.Errorf("a = %#v", m["a"])
	}
	c, _ := m["c"].(map[string]any)
	if c["v"] != "done:child task" {
		t.Errorf("child = %#v", c)
	}
	if ca, _ := c["args"].(map[string]any); ca["x"] != float64(7) {
		t.Errorf("child args = %#v", c["args"])
	}
	if s, _ := m["nestedErr"].(string); !strings.Contains(s, "more than one level") {
		t.Errorf("nestedErr = %q", s)
	}
	if live.Load() != 2 {
		t.Errorf("live agents = %d, want 2", live.Load())
	}
	if res.TotalTokens != 22 {
		t.Errorf("total tokens = %d, want 22", res.TotalTokens)
	}
	if len(res.Snapshot.Agents) != 1 {
		t.Errorf("parent snapshot agents = %d, want 1", len(res.Snapshot.Agents))
	}
}

func quoteJS(s string) string {
	return `'` + strings.ReplaceAll(strings.ReplaceAll(s, `\`, `\\`), `'`, `\'`) + `'`
}

func TestResumePrefixCache(t *testing.T) {
	dir := t.TempDir()
	scriptA := `export const meta = { name: 'resume', description: 'resume' }
const a = await agent('one')
const b = await agent('two')
const c = await agent('three')
return { a, b, c }
`
	var mu sync.Mutex
	var calls []string
	_, err := Run(context.Background(), Options{
		Script:        scriptA,
		TranscriptDir: dir,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			mu.Lock()
			calls = append(calls, prompt)
			mu.Unlock()
			if prompt == "three" {
				return AgentResult{}, errors.New("fail on three")
			}
			return AgentResult{Text: "R:" + prompt, Tokens: 4, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("first run err = %v", err)
	}
	// first run: three fails -> agent resolves null -> workflow completes with c=null.
	if len(calls) != 3 {
		t.Fatalf("first calls = %v", calls)
	}

	// Second run resumes from journal: one/two cached, three and four live.
	scriptB := `export const meta = { name: 'resume', description: 'resume' }
const a = await agent('one')
const b = await agent('two')
const c = await agent('three-again')
const d = await agent('four')
return { a, b, c, d }
`
	calls = nil
	res2, err := Run(context.Background(), Options{
		Script:        scriptB,
		TranscriptDir: dir + "/run2",
		ResumeDir:     dir,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			mu.Lock()
			calls = append(calls, prompt)
			mu.Unlock()
			return AgentResult{Text: "L:" + prompt, Tokens: 6, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("resume err = %v", err)
	}
	if res2.CachedAgents != 2 {
		t.Errorf("cached = %d, want 2", res2.CachedAgents)
	}
	if len(calls) != 2 || calls[0] != "three-again" || calls[1] != "four" {
		t.Errorf("resume live calls = %v", calls)
	}
	m2, _ := res2.Value.(map[string]any)
	if m2["a"] != "R:one" || m2["b"] != "R:two" || m2["c"] != "L:three-again" || m2["d"] != "L:four" {
		t.Errorf("resume value = %#v", res2.Value)
	}
	if res2.TotalTokens != 4+4+6+6 {
		t.Errorf("resume tokens = %d", res2.TotalTokens)
	}
}

func TestConcurrencyCap(t *testing.T) {
	script := `export const meta = { name: 'conc', description: 'conc' }
const items = [1, 2, 3, 4, 5]
const out = await parallel(items.map((x) => async () => await agent('c' + x)))
return out
`
	var active, maxActive atomic.Int32
	res, err := Run(context.Background(), Options{
		Script:         script,
		MaxConcurrency: 2,
		RunAgent: func(ctx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			n := active.Add(1)
			for {
				m := maxActive.Load()
				if n <= m || maxActive.CompareAndSwap(m, n) {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
			active.Add(-1)
			return AgentResult{Text: prompt, Tokens: 1, ToolUses: 1}, nil
		},
	})
	if err != nil {
		t.Fatalf("Run error: %v", err)
	}
	if maxActive.Load() > 2 {
		t.Errorf("max active = %d, want <= 2", maxActive.Load())
	}
	out, _ := res.Value.([]any)
	if len(out) != 5 {
		t.Errorf("out = %#v", res.Value)
	}
}

func TestCancellationStopsSpinningScript(t *testing.T) {
	script := `export const meta = { name: 'spin', description: 'spin' }
while (true) {}
`
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	done := make(chan struct{})
	var res *Result
	var err error
	go func() {
		res, err = Run(ctx, Options{Script: script})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("Run did not return after cancellation")
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("err = %v", err)
	}
	if res == nil || res.Status != "stopped" {
		t.Errorf("res = %#v", res)
	}
}

func TestCancellationStopsActiveAgents(t *testing.T) {
	script := `export const meta = { name: 'cancel', description: 'cancel' }
await agent('slow')
return 'done'
`
	ctx, cancel := context.WithCancel(context.Background())
	started := make(chan struct{})
	go func() {
		time.Sleep(80 * time.Millisecond)
		cancel()
	}()
	_, err := Run(ctx, Options{
		Script: script,
		RunAgent: func(runCtx context.Context, prompt string, opts AgentOptions) (AgentResult, error) {
			close(started)
			<-runCtx.Done()
			return AgentResult{}, runCtx.Err()
		},
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v, want canceled", err)
	}
	select {
	case <-started:
	default:
		t.Error("agent never started")
	}
}

func TestParseMetaErrors(t *testing.T) {
	cases := []struct {
		name   string
		script string
		want   string
	}{
		{"missing", `const x = 1`, "meta"},
		{"no name", `export const meta = { description: 'x' }`, "name"},
		{"no desc", `export const meta = { name: 'x' }`, "description"},
		{"call", `export const meta = { name: 'x', description: String(1) }`, "literal"},
		{"spread", `export const meta = { name: 'x', description: 'd', phases: [] }`, ""},
		{"spreadArr", `export const meta = { name: 'x', description: 'd', ...{} }`, "literal"},
		{"templateExpr", "export const meta = { name: 'x', description: `d${1}` }", "literal"},
		{"phase title", `export const meta = { name: 'x', description: 'd', phases: [{title: ''}] }`, "title"},
		{"template ok", "export const meta = { name: 'x', description: `hello` }", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ParseMeta(tc.script)
			if tc.want == "" {
				if err != nil {
					t.Errorf("unexpected error: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(strings.ToLower(err.Error()), tc.want) {
				t.Errorf("err = %v, want contains %q", err, tc.want)
			}
		})
	}
}
