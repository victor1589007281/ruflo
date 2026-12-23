package sessionapi

import "testing"

func TestMapCwdWithRule(t *testing.T) {
	rules := "/workspace=/mnt/data/claude-go/workspace; /workspace/special=/data/special/"
	cases := []struct{ in, want string }{
		{"/workspace", "/mnt/data/claude-go/workspace"},
		{"/workspace/a/b", "/mnt/data/claude-go/workspace/a/b"},
		{"/workspace/special/x", "/data/special/x"},
		{"/workspace-other", "/workspace-other"},
		{"/", "/"}, // 不能误伤非目录边界的同前缀字符串
		{"/home/victor/code", "/home/victor/code"},
		{"", ""},
	}
	for _, c := range cases {
		if got := mapCwdWithRule(c.in, rules); got != c.want {
			t.Errorf("mapCwdWithRule(%q) = %q, want %q", c.in, got, c.want)
		}
	}
	if got := mapCwdWithRule("/workspace/x", "garbage-entry"); got != "/workspace/x" {
		t.Errorf("invalid rules must be ignored, got %q", got)
	}
	if got := mapCwdWithRule("/workspace/x", ""); got != "/workspace/x" {
		t.Errorf("empty rules must keep cwd unchanged, got %q", got)
	}
}
