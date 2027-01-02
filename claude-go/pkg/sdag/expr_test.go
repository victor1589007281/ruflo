package sdag

import "testing"

func TestExprEval(t *testing.T) {
	env := map[string]any{
		"verdict": "FAIL",
		"outputs": map[string]any{
			"score":  8.5,
			"status": "ok",
			"flag":   true,
			"tags":   []any{"a", "b"},
		},
		"params": map[string]any{
			"threshold": 5,
			"env":       "prod",
		},
		"nodes": map[string]any{
			"my-node": map[string]any{
				"verdict": "PASS",
				"outputs": map[string]any{"summary": "hello"},
			},
		},
	}
	cases := []struct {
		name string
		expr string
		want any
	}{
		{"eq pass", `verdict == 'PASS'`, false},
		{"eq fail double quotes", `verdict == "FAIL"`, true},
		{"ne", `verdict != "PASS"`, true},
		{"nested outputs", `outputs.score > 5`, true},
		{"gte", `outputs.score >= 8.5`, true},
		{"lt", `outputs.score < 8`, false},
		{"lte", `outputs.score <= 8.5`, true},
		{"and", `verdict == 'FAIL' && outputs.status == 'ok'`, true},
		{"or", `verdict == 'PASS' || outputs.status == 'ok'`, true},
		{"not", `!(verdict == 'PASS')`, true},
		{"unary minus", `-params.threshold < 0`, true},
		{"unary minus literal", `outputs.score > -3`, true},
		{"parens", `(verdict == 'PASS' || verdict == 'FAIL') && outputs.flag`, true},
		{"bool literal", `outputs.flag == true`, true},
		{"null eq", `outputs.missing == null`, true},
		{"null ne", `verdict != null`, true},
		{"dotted node path hyphen id", `nodes.my-node.outputs.summary == 'hello'`, true},
		{"dotted node verdict", `nodes.my-node.verdict == 'PASS'`, true},
		{"unknown path nil", `foo.bar.baz == null`, true},
		{"unknown path eq string", `foo.bar == 'x'`, false},
		{"numeric string coercion eq", `outputs.score == "8.5"`, true},
		{"numeric int/float", `params.threshold == 5.0`, true},
		{"arith plus", `params.threshold + 2 == 7`, true},
		{"arith minus", `params.threshold - 2 == 3`, true},
		{"escaped single quote", `outputs.status == 'o\'k'`, false},
		{"bool literal true", `true`, true},
		{"bool literal false", `false`, false},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := EvalExpr(tc.expr, env)
			if err != nil {
				t.Fatalf("EvalExpr(%q) error: %v", tc.expr, err)
			}
			if !exprEqual(got, tc.want) {
				t.Fatalf("EvalExpr(%q) = %#v (%T), want %#v (%T)", tc.expr, got, got, tc.want, tc.want)
			}
		})
	}
}

func TestExprMalformedNeverPanics(t *testing.T) {
	bad := []string{
		"", "   ", "((", "))", `verdict == `, `verdict == "unterminated`, "a + * b",
		`!`, `&& true`, `verdict === 'PASS'`, `1 / 0`, `nil.x`, "\x00\x01", `a ? b : c`,
		`[1,2]`, `{"x":1}`, `true &&`, `== 'x'`, `verdict ! 'PASS'`,
	}
	for _, e := range bad {
		t.Run(e, func(t *testing.T) {
			defer func() {
				if r := recover(); r != nil {
					t.Fatalf("EvalExpr(%q) panicked: %v", e, r)
				}
			}()
			v, err := EvalExpr(e, nil)
			if err == nil {
				// Only `1 / 0` etc. may return nil value with nil err — ensure EvalBoolExpr is false or bool.
				_ = EvalBoolExpr(e, nil)
			}
			_ = v
		})
	}
	// Division by zero yields nil -> false
	if EvalBoolExpr(`1 / 0`, nil) {
		t.Fatal("expected division by zero to be falsy")
	}
	if EvalBoolExpr(`verdict == 'FAIL'`, map[string]any{"verdict": 123.4}) {
		t.Fatal("numeric vs non-numeric string should be false")
	}
}
