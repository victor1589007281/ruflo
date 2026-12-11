package builtin

import "testing"

// TestIsReadOnlyCommand 锁定只读判据。它同时是并发安全和 EDG 图内节点资格的
// 依据：错判一个写命令为只读，会让决策图在链条中途改盘。
func TestIsReadOnlyCommand(t *testing.T) {
	cases := []struct {
		cmd  string
		want bool
	}{
		// 白名单内
		{"ls -la", true},
		{"cat README.md", true},
		{"grep -rn TODO .", true},
		{"git status --short", true},
		{"git log --oneline -5", true},
		{"git diff HEAD~1", true},
		{"git show HEAD:main.go", true},
		{"git branch -a", true},
		{"stat -c %s f", true},
		{"jq '.a' x.json", true},
		{"uname -r", true},
		{"cat a | grep b | wc -l", true},
		{"find . -name '*.go'", true},
		{"env", true},
		{"env FOO=1", true},

		// 写盘 / 任意执行
		{"echo hi > /tmp/x", false},
		{"echo hi >> /tmp/x", false},
		{"echo $(rm -rf /tmp/x)", false},
		{"echo `id`", false},
		{"sleep 1 &", false},
		{"find . -delete", false},
		{"find . -exec rm {} ;", false},
		{"env rm -rf /tmp/x", false},
		{"date -s '2020-01-01'", false},
		{"git branch new-branch", false},
		{"go version", false}, // 未在白名单: 保守判非只读
		{"go build ./...", false},
		{"npm install", false},
		{"rm -rf /tmp/x", false},
		{"ls && rm x", false},
		{"ls; rm x", false},
		{"ls | xargs rm", false},
		{"", false},
	}
	for _, c := range cases {
		if got := isReadOnlyCommand(c.cmd); got != c.want {
			t.Errorf("isReadOnlyCommand(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}
}
