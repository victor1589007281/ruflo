package dynworkflow

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/dop251/goja/ast"
	"github.com/dop251/goja/parser"
	"github.com/dop251/goja/token"
)

// MaxScriptBytes mirrors Claude's Workflow tool limit.
const MaxScriptBytes = 512 * 1024

// MaxPhases caps the progress phase list (the webapp renderer accepts <=100).
const MaxPhases = 100

var (
	exportLineRe = regexp.MustCompile(`(?m)^(\s*)export\s+`)
	metaNameRe   = regexp.MustCompile(`^\s*meta\s*$`)
)

// stripExports blanks leading `export` keywords on each line while preserving
// byte offsets (so AST node positions stay usable against the original).
func stripExports(script string) string {
	return exportLineRe.ReplaceAllStringFunc(script, func(m string) string {
		// keep leading whitespace + newline layout; replace "export" with spaces
		idx := strings.Index(m, "export")
		if idx < 0 {
			return m
		}
		return m[:idx] + strings.Repeat(" ", len("export")) + m[idx+len("export"):]
	})
}

// ParseMeta extracts and validates the pure-literal `export const meta = {...}`
// declaration from a workflow script.
func ParseMeta(script string) (*Meta, error) {
	if len(script) > MaxScriptBytes {
		return nil, fmt.Errorf("workflow script too large: %d bytes (max %d)", len(script), MaxScriptBytes)
	}
	if strings.TrimSpace(script) == "" {
		return nil, fmt.Errorf("workflow script is empty")
	}
	parseSrc := stripExports(script)
	// Parse inside an async function so script-level `await` and `return`
	// (valid in workflow bodies) do not fail meta extraction.
	wrapped := "async function __wfMetaParse() {\n" + parseSrc + "\n}\n"
	prog, err := parser.ParseFile(nil, "workflow.js", wrapped, 0)
	if err != nil {
		return nil, fmt.Errorf("workflow script syntax error: %w", err)
	}
	if prog == nil {
		return nil, fmt.Errorf("workflow script parse produced no program")
	}
	var body []ast.Statement
	for _, stmt := range prog.Body {
		if fd, ok := stmt.(*ast.FunctionDeclaration); ok && fd.Function != nil && fd.Function.Body != nil {
			body = fd.Function.Body.List
			break
		}
	}
	if body == nil {
		return nil, fmt.Errorf("workflow script parse produced no body")
	}
	var metaExpr ast.Expression
	found := 0
	for _, stmt := range body {
		switch s := stmt.(type) {
		case *ast.LexicalDeclaration:
			for _, b := range s.List {
				if id, ok := b.Target.(*ast.Identifier); ok && metaNameRe.MatchString(id.Name.String()) {
					if b.Initializer == nil {
						return nil, fmt.Errorf("workflow meta must be initialized with a pure object literal")
					}
					metaExpr = b.Initializer
					found++
				}
			}
		case *ast.VariableStatement:
			for _, b := range s.List {
				if id, ok := b.Target.(*ast.Identifier); ok && metaNameRe.MatchString(id.Name.String()) {
					if b.Initializer == nil {
						return nil, fmt.Errorf("workflow meta must be initialized with a pure object literal")
					}
					metaExpr = b.Initializer
					found++
				}
			}
		}
	}
	if found == 0 {
		return nil, fmt.Errorf("workflow script must start with `export const meta = { name, description, ... }`")
	}
	if found > 1 {
		return nil, fmt.Errorf("workflow script declares meta more than once")
	}
	val, err := literalValue(metaExpr)
	if err != nil {
		return nil, fmt.Errorf("workflow meta must be a pure literal: %w", err)
	}
	obj, ok := val.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("workflow meta must be an object literal")
	}
	// Marshal/unmarshal gives strict field type checks against Meta.
	raw, err := json.Marshal(obj)
	if err != nil {
		return nil, fmt.Errorf("workflow meta is not JSON-serializable: %w", err)
	}
	var meta Meta
	if err := json.Unmarshal(raw, &meta); err != nil {
		return nil, fmt.Errorf("invalid workflow meta: %w", err)
	}
	if strings.TrimSpace(meta.Name) == "" {
		return nil, fmt.Errorf("workflow meta.name is required and must be a non-empty string")
	}
	if strings.TrimSpace(meta.Description) == "" {
		return nil, fmt.Errorf("workflow meta.description is required and must be a non-empty string")
	}
	if len(meta.Phases) > MaxPhases {
		return nil, fmt.Errorf("workflow meta.phases has %d entries (max %d)", len(meta.Phases), MaxPhases)
	}
	for i := range meta.Phases {
		if strings.TrimSpace(meta.Phases[i].Title) == "" {
			return nil, fmt.Errorf("workflow meta.phases[%d].title is required and must be a non-empty string", i)
		}
	}
	return &meta, nil
}

// literalValue validates that e is a pure JSON-compatible literal (no
// identifiers, calls, spreads, computed keys, template interpolation, etc.)
// and returns its Go value.
func literalValue(e ast.Expression) (any, error) {
	switch n := e.(type) {
	case *ast.StringLiteral:
		return n.Value.String(), nil
	case *ast.NumberLiteral:
		return numberValue(n.Value), nil
	case *ast.BooleanLiteral:
		return n.Value, nil
	case *ast.NullLiteral:
		return nil, nil
	case *ast.UnaryExpression:
		if n.Postfix {
			return nil, fmt.Errorf("postfix operator is not allowed")
		}
		if n.Operator != token.MINUS {
			return nil, fmt.Errorf("unary operator is not allowed in meta")
		}
		num, ok := n.Operand.(*ast.NumberLiteral)
		if !ok {
			return nil, fmt.Errorf("unary minus is only allowed on a numeric literal")
		}
		switch v := numberValue(num.Value).(type) {
		case int64:
			return -v, nil
		case float64:
			return -v, nil
		default:
			return nil, fmt.Errorf("invalid numeric literal")
		}
	case *ast.ArrayLiteral:
		out := make([]any, 0, len(n.Value))
		for i, el := range n.Value {
			if _, bad := el.(*ast.SpreadElement); bad {
				return nil, fmt.Errorf("array spread is not allowed (element %d)", i)
			}
			v, err := literalValue(el)
			if err != nil {
				return nil, fmt.Errorf("array element %d: %w", i, err)
			}
			out = append(out, v)
		}
		return out, nil
	case *ast.ObjectLiteral:
		out := make(map[string]any, len(n.Value))
		for _, prop := range n.Value {
			switch p := prop.(type) {
			case *ast.PropertyShort:
				return nil, fmt.Errorf("shorthand property %q is not a pure literal", p.Name.Name.String())
			case *ast.PropertyKeyed:
				if p.Computed {
					return nil, fmt.Errorf("computed property keys are not allowed")
				}
				if p.Kind != ast.PropertyKindValue && p.Kind != "" {
					return nil, fmt.Errorf("method/getter/setter properties are not allowed")
				}
				key, err := literalKey(p.Key)
				if err != nil {
					return nil, err
				}
				v, err := literalValue(p.Value)
				if err != nil {
					return nil, fmt.Errorf("property %q: %w", key, err)
				}
				if _, dup := out[key]; dup {
					return nil, fmt.Errorf("duplicate property %q", key)
				}
				out[key] = v
			default:
				return nil, fmt.Errorf("unsupported property syntax %T", prop)
			}
		}
		return out, nil
	case *ast.TemplateLiteral:
		if n.Tag != nil {
			return nil, fmt.Errorf("tagged templates are not allowed in meta")
		}
		if len(n.Expressions) > 0 {
			return nil, fmt.Errorf("template interpolation is not allowed in meta")
		}
		return templateLiteralString(n), nil
	default:
		return nil, fmt.Errorf("unsupported expression %T (only literals, arrays and objects are allowed)", e)
	}
}

func literalKey(e ast.Expression) (string, error) {
	switch k := e.(type) {
	case *ast.StringLiteral:
		return k.Value.String(), nil
	case *ast.NumberLiteral:
		return k.Literal, nil
	case *ast.Identifier:
		return k.Name.String(), nil
	default:
		return "", fmt.Errorf("unsupported meta key expression %T", e)
	}
}

func numberValue(v any) any {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case int:
		return int64(x)
	case float64:
		return x
	case float32:
		return float64(x)
	default:
		return v
	}
}

func templateLiteralString(n *ast.TemplateLiteral) string {
	var sb strings.Builder
	for _, el := range n.Elements {
		if el == nil {
			continue
		}
		if el.Valid {
			sb.WriteString(el.Parsed.String())
		} else {
			sb.WriteString(el.Literal)
		}
	}
	return sb.String()
}
