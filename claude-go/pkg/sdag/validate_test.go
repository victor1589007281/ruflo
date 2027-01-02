package sdag

import (
	"encoding/json"
	"strings"
	"testing"
)

var (
	_ ValidateSpecFunc = ValidateSpec
	_ StepFunc         = Step
	_ RenderWakeFunc   = RenderWake
)

const validMinimalSpecJSON = `{
  "name": "minimal",
  "coordinator": {"model": "kimi-k2"},
  "nodes": [
    {"id": "dev", "kind": "work", "model": "sonnet", "prompt": "do work"}
  ],
  "edges": []
}`

func mustValidSpec(t *testing.T, raw string) *SessionDagSpec {
	t.Helper()
	spec, errs := ValidateSpec([]byte(raw), ValidateOptions{})
	if len(errs) != 0 {
		t.Fatalf("expected valid spec, got errs: %+v", errs)
	}
	if spec == nil {
		t.Fatal("expected non-nil spec")
	}
	return spec
}

func TestValidateSpecValidCases(t *testing.T) {
	cases := map[string]string{
		"minimal": validMinimalSpecJSON,
		"minimal with edges empty array and optional fields": `{
			"name": "ok", "description": "desc",
			"workspace": {"cwd": "/tmp/ws"},
			"defaults": {"executionTrack": "bunny", "cwd": "/tmp/ws", "permMode": "auto", "timeoutMs": 1000, "maxRunTokens": 0},
			"budget": {"maxTotalTokens": 1000, "maxWallClockMs": 60000, "maxConcurrentNodes": 4, "maxCoordinatorWakes": 10},
			"coordinator": {"model": "gpt-x", "executionTrack": "rc", "permMode": "dontAsk", "maxInboxBatch": 5, "charter": "be careful"},
			"nodes": [
				{"id": "A_1", "kind": "work", "model": "m1", "prompt": "p", "driver": "goal", "goalCondition": "done", "autoDispatch": true,
				 "acceptance": {"gates": [{"id":"build", "command":"go build ./...", "timeoutMs": 2000, "mustPass": true}], "requireVerdict": true, "successWhen": "all_gates_pass_and_verdict_pass"},
				 "retry": {"maxAttempts": 3, "backoffMs": 0}, "onFailure": "ask_human", "timeoutMs": 2000, "maxRunTokens": 100}
			],
			"edges": []
		}`,
		"reuseSessionId keepSessionModel without model": `{
			"name": "reuse", "coordinator": {"model": "cm"},
			"nodes": [{"id": "dev", "kind": "review", "reuseSessionId": "sess-1", "keepSessionModel": true, "prompt": "review"}],
			"edges": []
		}`,
		"gate kind with gate object and joinPolicy": `{
			"name": "g", "coordinator": {"model": "cm"},
			"nodes": [
				{"id": "build", "kind": "gate", "gate": {"command": "make test", "cwd": "/tmp", "timeoutMs": 1000}},
				{"id": "approve", "kind": "approval"}
			],
			"edges": [{"from": "build", "to": "approve", "condition": "verdict == 'PASS'", "inputMapping": {"sum": "nodes.build.outputs.summary"}}]
		}`,
		"feedbackEdges maxIterations bounds 1 and 20 with back edge": `{
			"name": "fb", "coordinator": {"model": "cm"},
			"nodes": [
				{"id": "dev", "kind": "work", "model": "m", "prompt": "w"},
				{"id": "rev", "kind": "review", "model": "m", "prompt": "r"}
			],
			"edges": [{"from": "dev", "to": "rev"}],
			"feedbackEdges": [
				{"id": "f1", "from": "rev", "to": "dev", "when": "verdict == 'FAIL'", "maxIterations": 1, "onExhausted": "fail"},
				{"id": "f2", "from": "rev", "to": "dev", "maxIterations": 20, "onExhausted": "ask_human"}
			]
		}`,
		"joinPolicy any and permissive perm modes": `{
			"name": "j", "coordinator": {"model": "cm"},
			"nodes": [
				{"id": "a", "kind": "work", "model": "m", "prompt": "w", "permMode": "acceptEdits"},
				{"id": "b", "kind": "work", "model": "m", "prompt": "w", "permMode": "bypass"},
				{"id": "c", "kind": "work", "model": "m", "prompt": "w", "joinPolicy": {"type": "any"}}
			],
			"edges": [{"from": "a", "to": "c"}, {"from": "b", "to": "c"}]
		}`,
		"verdict_only and gates_only successWhen": `{
			"name": "sw", "coordinator": {"model": "cm"},
			"nodes": [
				{"id": "a", "kind": "review", "model": "m", "prompt": "w", "acceptance": {"requireVerdict": true, "successWhen": "verdict_only"}},
				{"id": "b", "kind": "work", "model": "m", "prompt": "w", "acceptance": {"successWhen": "gates_only"}}
			],
			"edges": [{"from": "a", "to": "b"}]
		}`,
	}

	for name, raw := range cases {
		t.Run("valid/"+name, func(t *testing.T) {
			mustValidSpec(t, raw)
		})
	}
}

func TestValidateSpecInvalidCases(t *testing.T) {
	hasCode := func(errs []FieldError, code string) bool {
		for _, e := range errs {
			if e.Code == code {
				return true
			}
		}
		return false
	}

	cases := []struct {
		name     string
		raw      string
		opts     ValidateOptions
		wantCode string // if set, at least one error must carry this code
	}{
		{"missing coordinator model", `{"name":"x","coordinator":{},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"empty coordinator model", `{"name":"x","coordinator":{"model":""},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"missing node model", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"review node missing model", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"r","kind":"review","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"reuseSessionId alone without keepSessionModel fails", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","reuseSessionId":"s1","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"keepSessionModel alone without reuseSessionId fails", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","keepSessionModel":true,"prompt":"p"}],"edges":[]}`, ValidateOptions{}, "model_required"},
		{"defaults with model rejected", `{"name":"x","defaults":{"model":"m"},"coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"defaults unknown key rejected", `{"name":"x","defaults":{"foo":"bar"},"coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"unknown node model alias", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"nope","prompt":"p"}],"edges":[]}`, ValidateOptions{ModelExists: func(alias string) bool { return alias == "cm" }}, "model_unknown"},
		{"unknown coordinator model alias", `{"name":"x","coordinator":{"model":"nope-c"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{ModelExists: func(alias string) bool { return alias == "m" }}, "model_unknown"},
		{"known models pass ModelExists", `validMinimalSpecJSON`, ValidateOptions{ModelExists: func(alias string) bool { return alias == "kimi-k2" || alias == "sonnet" }}, ""},
		{"2-node cycle in edges", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"},{"id":"b","kind":"work","model":"m","prompt":"p"}],"edges":[{"from":"a","to":"b"},{"from":"b","to":"a"}]}`, ValidateOptions{}, "cycle_detected"},
		{"self-loop edge cycle", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[{"from":"a","to":"a"}]}`, ValidateOptions{}, "cycle_detected"},
		{"edge from unknown node", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[{"from":"ghost","to":"a"}]}`, ValidateOptions{}, "invalid_edge"},
		{"edge to unknown node", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[{"from":"a","to":"ghost"}]}`, ValidateOptions{}, "invalid_edge"},
		{"feedbackEdge unknown from", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"ghost","to":"a","maxIterations":3,"onExhausted":"fail"}]}`, ValidateOptions{}, "invalid_feedback_edge"},
		{"feedbackEdge unknown to", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"a","to":"ghost","maxIterations":3,"onExhausted":"fail"}]}`, ValidateOptions{}, "invalid_feedback_edge"},
		{"duplicate node ids", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"},{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "duplicate_node"},
		{"bad kind", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"worker","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"gate missing gate spec", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"g","kind":"gate"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"work missing prompt", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"feedback maxIterations 0", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"a","to":"a","maxIterations":0,"onExhausted":"fail"}]}`, ValidateOptions{}, "schema_validation_failed"},
		{"feedback maxIterations 21", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"a","to":"a","maxIterations":21,"onExhausted":"fail"}]}`, ValidateOptions{}, "schema_validation_failed"},
		{"feedback maxIterations missing", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"a","to":"a","onExhausted":"fail"}]}`, ValidateOptions{}, "schema_validation_failed"},
		{"feedback bad onExhausted", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[],"feedbackEdges":[{"id":"f","from":"a","to":"a","maxIterations":2,"onExhausted":"retry"}]}`, ValidateOptions{}, "schema_validation_failed"},
		{"retry maxAttempts 0", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","retry":{"maxAttempts":0}}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"retry maxAttempts 11", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","retry":{"maxAttempts":11}}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"empty nodes array", `{"name":"x","coordinator":{"model":"cm"},"nodes":[],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad node id starts with digit", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"1a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad node id with space", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a b","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad executionTrack", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","executionTrack":"local"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad permMode", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","permMode":"yolo"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad onFailure", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","onFailure":"explode"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"bad successWhen", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","acceptance":{"successWhen":"whatever"}}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"name too long", `{"name":"` + strings.Repeat("a", 121) + `","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"empty name", `{"name":"","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"missing root name", `{"coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"missing edges key", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}]}`, ValidateOptions{}, "schema_validation_failed"},
		{"root additional property", `{"name":"x","extra":1,"coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"node additional property", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","bogus":true}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"acceptance additional property", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","acceptance":{"foo":1}}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"timeoutMs below minimum", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p","timeoutMs":500}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"maxConcurrentNodes 33", `{"name":"x","budget":{"maxConcurrentNodes":33},"coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":"m","prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"malformed JSON", `{"name":`, ValidateOptions{}, "invalid_spec"},
		{"non-object root array", `[1,2,3]`, ValidateOptions{}, "invalid_spec"},
		{"non-object root string", `"hello"`, ValidateOptions{}, "invalid_spec"},
		{"null root", `null`, ValidateOptions{}, "invalid_spec"},
		{"nodes wrong type string", `{"name":"x","coordinator":{"model":"cm"},"nodes":"nope","edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
		{"model wrong type number", `{"name":"x","coordinator":{"model":"cm"},"nodes":[{"id":"a","kind":"work","model":123,"prompt":"p"}],"edges":[]}`, ValidateOptions{}, "schema_validation_failed"},
	}

	// Expand validMinimalSpecJSON constant token
	for i := range cases {
		if cases[i].raw == `validMinimalSpecJSON` {
			cases[i].raw = validMinimalSpecJSON
		}
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, errs := ValidateSpec([]byte(tc.raw), tc.opts)
			if spec == nil && strings.HasPrefix(strings.TrimSpace(tc.raw), "{") && json.Valid([]byte(tc.raw)) {
				t.Fatal("expected non-nil normalizedPreview spec for valid JSON object")
			}
			if tc.wantCode == "" {
				if len(errs) != 0 {
					t.Fatalf("expected valid, got %+v", errs)
				}
				return
			}
			if len(errs) == 0 {
				t.Fatalf("expected errors with code %s, got none", tc.wantCode)
			}
			if !hasCode(errs, tc.wantCode) {
				t.Fatalf("expected error code %q, got %+v", tc.wantCode, errs)
			}
		})
	}
}

func TestValidateSpecPreResolvedModels(t *testing.T) {
	raw := `{
		"name": "pre", "coordinator": {},
		"nodes": [{"id": "dev", "kind": "work", "prompt": "p"}, {"id": "rev", "kind": "review", "model": "old-alias", "prompt": "r"}],
		"edges": [{"from": "dev", "to": "rev"}]
	}`
	spec, errs := ValidateSpec([]byte(raw), ValidateOptions{
		PreResolvedModels: map[string]string{"coordinator": "pinned-coord", "dev": "pinned-dev", "rev": "pinned-rev"},
	})
	if len(errs) != 0 {
		t.Fatalf("expected PreResolvedModels to satisfy model requirements, got %+v", errs)
	}
	if spec.Coordinator.Model != "pinned-coord" || spec.Nodes[0].Model != "pinned-dev" || spec.Nodes[1].Model != "pinned-rev" {
		t.Fatalf("PreResolvedModels not reflected in normalized spec: %+v", spec)
	}

	// Without PreResolvedModels the same raw fails
	_, errs2 := ValidateSpec([]byte(raw), ValidateOptions{})
	if len(errs2) == 0 {
		t.Fatal("expected errors without PreResolvedModels")
	}

	// PreResolvedModels overrides model passed to ModelExists check
	_, errs3 := ValidateSpec([]byte(raw), ValidateOptions{
		PreResolvedModels: map[string]string{"coordinator": "pinned-coord", "dev": "pinned-dev", "rev": "pinned-rev"},
		ModelExists:       func(alias string) bool { return strings.HasPrefix(alias, "pinned-") },
	})
	if len(errs3) != 0 {
		t.Fatalf("expected pinned models to pass ModelExists, got %+v", errs3)
	}
}
