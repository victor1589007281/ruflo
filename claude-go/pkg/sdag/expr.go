package sdag

import (
	"fmt"
	"math"
	"reflect"
	"strconv"
	"strings"
	"unicode"
)

// Safe recursive-descent expression parser/evaluator for edge conditions and
// feedback `when` expressions. Never panics; unknown paths evaluate to nil.

type exprTokenKind int

const (
	exprTokEOF exprTokenKind = iota
	exprTokIdent
	exprTokNumber
	exprTokString
	exprTokOp
)

type exprToken struct {
	kind exprTokenKind
	text string
}

type exprNode struct {
	op    string // "", "&&", "||", "==", "!=", ">", ">=", "<", "<=", "+", "-", "*", "/", "!", "neg"
	value any    // literal value or ident path
	left  *exprNode
	right *exprNode
}

type exprParser struct {
	toks []exprToken
	pos  int
}

func exprLex(s string) ([]exprToken, error) {
	var toks []exprToken
	runes := []rune(s)
	for i := 0; i < len(runes); {
		r := runes[i]
		if unicode.IsSpace(r) {
			i++
			continue
		}
		// two-char operators
		if i+1 < len(runes) {
			two := string(runes[i : i+2])
			if two == "==" || two == "!=" || two == ">=" || two == "<=" || two == "&&" || two == "||" {
				toks = append(toks, exprToken{kind: exprTokOp, text: two})
				i += 2
				continue
			}
		}
		switch {
		case r == '(' || r == ')' || r == '+' || r == '*' || r == '/' || r == '!' || r == '<' || r == '>' || r == '-':
			toks = append(toks, exprToken{kind: exprTokOp, text: string(r)})
			i++
		case r == '\'' || r == '"':
			quote := r
			i++
			var b strings.Builder
			closed := false
			for i < len(runes) {
				c := runes[i]
				if c == '\\' && i+1 < len(runes) {
					n := runes[i+1]
					switch n {
					case 'n':
						b.WriteRune('\n')
					case 't':
						b.WriteRune('\t')
					case 'r':
						b.WriteRune('\r')
					default:
						b.WriteRune(n)
					}
					i += 2
					continue
				}
				if c == quote {
					closed = true
					i++
					break
				}
				b.WriteRune(c)
				i++
			}
			if !closed {
				return nil, fmt.Errorf("unterminated string literal")
			}
			toks = append(toks, exprToken{kind: exprTokString, text: b.String()})
		case unicode.IsDigit(r) || (r == '.' && i+1 < len(runes) && unicode.IsDigit(runes[i+1])):
			start := i
			for i < len(runes) && (unicode.IsDigit(runes[i]) || runes[i] == '.' || runes[i] == 'e' || runes[i] == 'E' || ((runes[i] == '+' || runes[i] == '-') && (runes[i-1] == 'e' || runes[i-1] == 'E'))) {
				i++
			}
			toks = append(toks, exprToken{kind: exprTokNumber, text: string(runes[start:i])})
		case unicode.IsLetter(r) || r == '_':
			start := i
			for i < len(runes) {
				c := runes[i]
				if unicode.IsLetter(c) || unicode.IsDigit(c) || c == '_' || c == '.' {
					i++
					continue
				}
				if c == '-' && strings.Contains(string(runes[start:i]), ".") && i+1 < len(runes) && (unicode.IsLetter(runes[i+1]) || unicode.IsDigit(runes[i+1]) || runes[i+1] == '_') {
					i++
					continue
				}
				break
			}
			toks = append(toks, exprToken{kind: exprTokIdent, text: string(runes[start:i])})
		default:
			return nil, fmt.Errorf("unexpected character %q", r)
		}
	}
	toks = append(toks, exprToken{kind: exprTokEOF})
	return toks, nil
}

func (p *exprParser) peek() exprToken { return p.toks[p.pos] }

func (p *exprParser) next() exprToken {
	t := p.toks[p.pos]
	if t.kind != exprTokEOF {
		p.pos++
	}
	return t
}

func (p *exprParser) parseOr() (*exprNode, error) {
	left, err := p.parseAnd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp && p.peek().text == "||" {
		p.next()
		right, err := p.parseAnd()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: "||", left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseAnd() (*exprNode, error) {
	left, err := p.parseEq()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp && p.peek().text == "&&" {
		p.next()
		right, err := p.parseEq()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: "&&", left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseEq() (*exprNode, error) {
	left, err := p.parseCmp()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp && (p.peek().text == "==" || p.peek().text == "!=") {
		op := p.next().text
		right, err := p.parseCmp()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseCmp() (*exprNode, error) {
	left, err := p.parseAdd()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp {
		t := p.peek().text
		if t != ">" && t != ">=" && t != "<" && t != "<=" {
			break
		}
		p.next()
		right, err := p.parseAdd()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: t, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseAdd() (*exprNode, error) {
	left, err := p.parseMul()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp && (p.peek().text == "+" || p.peek().text == "-") {
		op := p.next().text
		right, err := p.parseMul()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseMul() (*exprNode, error) {
	left, err := p.parseUnary()
	if err != nil {
		return nil, err
	}
	for p.peek().kind == exprTokOp && (p.peek().text == "*" || p.peek().text == "/") {
		op := p.next().text
		right, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		left = &exprNode{op: op, left: left, right: right}
	}
	return left, nil
}

func (p *exprParser) parseUnary() (*exprNode, error) {
	if p.peek().kind == exprTokOp && (p.peek().text == "!" || p.peek().text == "-" || p.peek().text == "+") {
		op := p.next().text
		child, err := p.parseUnary()
		if err != nil {
			return nil, err
		}
		switch op {
		case "!":
			return &exprNode{op: "!", left: child}, nil
		case "-":
			return &exprNode{op: "neg", left: child}, nil
		default:
			return child, nil
		}
	}
	return p.parsePrimary()
}

func (p *exprParser) parsePrimary() (*exprNode, error) {
	t := p.next()
	switch t.kind {
	case exprTokNumber:
		f, err := strconv.ParseFloat(t.text, 64)
		if err != nil {
			return nil, fmt.Errorf("bad number %q", t.text)
		}
		return &exprNode{op: "lit", value: f}, nil
	case exprTokString:
		return &exprNode{op: "lit", value: t.text}, nil
	case exprTokIdent:
		switch t.text {
		case "true":
			return &exprNode{op: "lit", value: true}, nil
		case "false":
			return &exprNode{op: "lit", value: false}, nil
		case "null":
			return &exprNode{op: "lit", value: nil}, nil
		default:
			return &exprNode{value: t.text}, nil
		}
	case exprTokOp:
		if t.text == "(" {
			e, err := p.parseOr()
			if err != nil {
				return nil, err
			}
			if p.peek().kind != exprTokOp || p.peek().text != ")" {
				return nil, fmt.Errorf("expected ')'")
			}
			p.next()
			return e, nil
		}
	}
	return nil, fmt.Errorf("unexpected token %q", t.text)
}

func exprLookupPath(path string, env map[string]any) any {
	parts := strings.Split(path, ".")
	var cur any = env
	for _, part := range parts {
		if cur == nil || part == "" {
			return nil
		}
		switch v := cur.(type) {
		case map[string]any:
			cur, _ = v[part]
		case []any:
			idx, err := strconv.Atoi(part)
			if err != nil || idx < 0 || idx >= len(v) {
				return nil
			}
			cur = v[idx]
		default:
			return nil
		}
	}
	return cur
}

func exprNum(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case float32:
		return float64(n), true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	case int32:
		return float64(n), true
	case uint64:
		return float64(n), true
	default:
		return 0, false
	}
}

func exprTruthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	default:
		if f, ok := exprNum(v); ok {
			return f != 0 && !math.IsNaN(f)
		}
		return true
	}
}

func exprEqual(a, b any) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	fa, oka := exprNum(a)
	fb, okb := exprNum(b)
	if oka && okb {
		return fa == fb
	}
	if oka != okb {
		// numeric vs string-number
		s := ""
		f := 0.0
		if oka {
			f = fa
			s, _ = b.(string)
		} else {
			f = fb
			s, _ = a.(string)
		}
		if s != "" {
			if sf, err := strconv.ParseFloat(strings.TrimSpace(s), 64); err == nil {
				return sf == f
			}
		}
		return false
	}
	return reflect.DeepEqual(a, b)
}

func exprCompare(a, b any, op string) bool {
	if fa, ok := exprNum(a); ok {
		if fb, ok2 := exprNum(b); ok2 {
			switch op {
			case ">":
				return fa > fb
			case ">=":
				return fa >= fb
			case "<":
				return fa < fb
			case "<=":
				return fa <= fb
			}
		}
	}
	sa, oka := a.(string)
	sb, okb := b.(string)
	if oka && okb {
		switch op {
		case ">":
			return sa > sb
		case ">=":
			return sa >= sb
		case "<":
			return sa < sb
		case "<=":
			return sa <= sb
		}
	}
	return false
}

func exprEvalNode(n *exprNode, env map[string]any) any {
	if n == nil {
		return nil
	}
	if n.op == "lit" {
		return n.value
	}
	if n.op == "" {
		if path, ok := n.value.(string); ok {
			return exprLookupPath(path, env)
		}
		return n.value
	}
	switch n.op {
	case "&&":
		return exprTruthy(exprEvalNode(n.left, env)) && exprTruthy(exprEvalNode(n.right, env))
	case "||":
		return exprTruthy(exprEvalNode(n.left, env)) || exprTruthy(exprEvalNode(n.right, env))
	case "!":
		return !exprTruthy(exprEvalNode(n.left, env))
	case "neg":
		f, _ := exprNum(exprEvalNode(n.left, env))
		return -f
	}
	l := exprEvalNode(n.left, env)
	r := exprEvalNode(n.right, env)
	switch n.op {
	case "==":
		return exprEqual(l, r)
	case "!=":
		return !exprEqual(l, r)
	case ">", ">=", "<", "<=":
		return exprCompare(l, r, n.op)
	case "+":
		if ls, ok := l.(string); ok {
			return ls + fmt.Sprint(r)
		}
		lf, lok := exprNum(l)
		rf, rok := exprNum(r)
		if lok && rok {
			return lf + rf
		}
		return nil
	case "-":
		lf, lok := exprNum(l)
		rf, rok := exprNum(r)
		if lok && rok {
			return lf - rf
		}
		return nil
	case "*":
		lf, lok := exprNum(l)
		rf, rok := exprNum(r)
		if lok && rok {
			return lf * rf
		}
		return nil
	case "/":
		lf, lok := exprNum(l)
		rf, rok := exprNum(r)
		if lok && rok && rf != 0 {
			return lf / rf
		}
		return nil
	}
	return nil
}

// EvalExpr evaluates a restricted expression against env. Safe against panics and malformed input.
func EvalExpr(expr string, env map[string]any) (val any, err error) {
	defer func() {
		if r := recover(); r != nil {
			val = nil
			err = fmt.Errorf("expression panic recovered: %v", r)
		}
	}()
	if strings.TrimSpace(expr) == "" {
		return nil, fmt.Errorf("empty expression")
	}
	if env == nil {
		env = map[string]any{}
	}
	toks, err := exprLex(expr)
	if err != nil {
		return nil, err
	}
	p := &exprParser{toks: toks}
	ast, err := p.parseOr()
	if err != nil {
		return nil, err
	}
	if p.peek().kind != exprTokEOF {
		return nil, fmt.Errorf("trailing tokens at %q", p.peek().text)
	}
	return exprEvalNode(ast, env), nil
}

// EvalBoolExpr evaluates expr and coerces result to bool (false on parse/eval error).
func EvalBoolExpr(expr string, env map[string]any) bool {
	v, err := EvalExpr(expr, env)
	if err != nil {
		return false
	}
	return exprTruthy(v)
}
