package memsync

import (
	"errors"
	"strings"
	"testing"
)

const sampleMemory = `---
name: webapp-pty
description: "PTY 输入丢失的修复要点：必须等回显"
metadata:
  node_type: memory
  type: feedback
  originSessionId: abc
tags:
  - ui
  - pty
---

正文第一段。

- 这是正文里的列表，不应被当成 frontmatter。
`

func TestParseFrontMatter(t *testing.T) {
	fm, body, err := Parse(sampleMemory)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if got := fm.String("name"); got != "webapp-pty" {
		t.Errorf("name = %q", got)
	}
	if got := fm.String("description"); got != "PTY 输入丢失的修复要点：必须等回显" {
		t.Errorf("description = %q", got)
	}
	if got := fm.NestedString("metadata", "type"); got != "feedback" {
		t.Errorf("metadata.type = %q", got)
	}
	if got := fm.NestedString("metadata", "originSessionId"); got != "abc" {
		t.Errorf("metadata.originSessionId = %q", got)
	}
	tags := fm.Strings("tags")
	if len(tags) != 2 || tags[0] != "ui" || tags[1] != "pty" {
		t.Errorf("tags = %#v", tags)
	}
	if !strings.HasPrefix(body, "正文") {
		t.Errorf("body not parsed: %q", body)
	}
	if containsAny(body, "name: webapp-pty") {
		t.Errorf("frontmatter leaked into body: %q", body)
	}
}

func TestParseNoFrontMatter(t *testing.T) {
	_, _, err := Parse("# MEMORY.md\n- [a](a.md)\n")
	if !errors.Is(err, ErrNoFrontMatter) {
		t.Fatalf("err = %v, want ErrNoFrontMatter", err)
	}

	// 未闭合的 frontmatter 也必须报错，不能把文件头当正文吞掉。
	_, _, err = Parse("---\nname: x\n正文\n")
	if !errors.Is(err, ErrNoFrontMatter) {
		t.Fatalf("unterminated err = %v", err)
	}
}

func TestParseYAMLSubsetScalarsAndInlineList(t *testing.T) {
	fm, err := ParseYAMLSubset("a: 1\nb: true\nc: null\nd: [x, \"y\"]\ne: 'it''s'\n")
	if err != nil {
		t.Fatalf("ParseYAMLSubset: %v", err)
	}
	if v, _ := fm["a"].(int64); v != 1 {
		t.Errorf("a = %#v", fm["a"])
	}
	if v, _ := fm["b"].(bool); !v {
		t.Errorf("b = %#v", fm["b"])
	}
	if fm["c"] != nil {
		t.Errorf("c = %#v", fm["c"])
	}
	d := fm.Strings("d")
	if len(d) != 2 || d[0] != "x" || d[1] != "y" {
		t.Errorf("d = %#v", d)
	}
	if got := fm.String("e"); got != "it's" {
		t.Errorf("e = %q", got)
	}
}

func TestClassifyKind(t *testing.T) {
	cases := []struct {
		mtype, body, want string
	}{
		{"feedback", "这是一个必须遵守的偏好", "preference"},
		{"feedback", "不要这样做", "preference"},
		{"feedback", "普通的反馈结论", "fact"},
		{"project", "偏好无关内容", "fact"},
		{"reference", "必须", "fact"},
		{"user", "随便", "fact"},
		{"", "随便", "fact"},
	}
	for _, c := range cases {
		if got := ClassifyKind(c.mtype, c.body); got != c.want {
			t.Errorf("ClassifyKind(%q,%q) = %q, want %q", c.mtype, c.body, got, c.want)
		}
	}
}

func TestLayerForKind(t *testing.T) {
	if got := LayerForKind("preference"); got != "L0" {
		t.Errorf("preference layer = %q", got)
	}
	if got := LayerForKind("fact"); got != "L3" {
		t.Errorf("fact layer = %q", got)
	}
}

func TestInferScope(t *testing.T) {
	scopes, conf, unknown := InferScope("logdb-wal-replay", "LogDB 的 WAL 重放约束")
	if unknown || len(scopes) != 1 || scopes[0] != (Scope{Kind: "system", ID: "LogDB"}) {
		t.Fatalf("scopes=%#v unknown=%v conf=%v", scopes, unknown, conf)
	}
	if conf < 0.85 {
		t.Errorf("confidence = %v, want >= 0.85", conf)
	}

	// 词边界：logs 不应命中 gcs。
	scopes, _, unknown = InferScope("logs-rotation", "nginx access logs")
	if !unknown || len(scopes) != 1 || scopes[0] != UnknownScope {
		t.Errorf("false positive scope: %#v unknown=%v", scopes, unknown)
	}

	scopes, conf, unknown = InferScope("misc", "没有任何系统名")
	if !unknown || conf != 0.2 || scopes[0] != UnknownScope {
		t.Errorf("unknown: scopes=%#v conf=%v unknown=%v", scopes, conf, unknown)
	}
}

func TestInferScopeBestScoreConsidersAllHits(t *testing.T) {
	// 注册表顺序下前 3 个命中都只是 description 命中（0.65），第 4 个
	// claude-go 才是 name+description（0.9）。输出截断到 3 个 scope 时，
	// 置信度必须仍是全局最高分，而不是前 3 个里的最高分。
	scopes, conf, unknown := InferScope("claude-go", "LogDB InnoDB agentDB claude-go")
	if unknown {
		t.Fatal("unexpected unknown scope")
	}
	if conf != 0.9 {
		t.Errorf("confidence = %v, want 0.9", conf)
	}
	if len(scopes) != 3 {
		t.Errorf("scopes = %#v, want 3", scopes)
	}
}

func TestNormalizeScope(t *testing.T) {
	cases := []struct {
		in    any
		want  Scope
		known bool
	}{
		{"LogDB", Scope{"system", "LogDB"}, true},
		{"repo:LogDBStorage", Scope{"repo", "LogDBStorage"}, true},
		{map[string]any{"kind": "system", "id": "agentDB"}, Scope{"system", "agentDB"}, true},
		{[]any{map[string]any{"kind": "system", "id": "x"}}, Scope{"system", "x"}, true},
	}
	for _, c := range cases {
		scopes, known, err := NormalizeScope(c.in)
		if err != nil {
			t.Fatalf("NormalizeScope(%#v): %v", c.in, err)
		}
		if known != c.known || len(scopes) != 1 || scopes[0] != c.want {
			t.Errorf("NormalizeScope(%#v) = %#v known=%v", c.in, scopes, known)
		}
	}
	if _, known, _ := NormalizeScope(nil); known {
		t.Error("nil scope must be unknown")
	}
}
