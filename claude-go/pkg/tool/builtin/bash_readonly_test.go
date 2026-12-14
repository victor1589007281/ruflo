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

		// 引号内的 shell 元字符不是操作符: 数据分析脚本大量使用。
		{"grep \"a|b\" f", true},
		{"grep 'a;b' f", true},
		{"grep -E \"a&&b\" f", true},
		{"awk '{print $1; $2}' f", true},
		{"awk '$3 > 100 {print $1}' f", true},
		{"sed -E 's/a|b/c/g' f", true},
		{"python3 -c \"print(1 > 0)\"", true},

		// 数据加工命令 (只写 stdout)。
		{"sort -n data.txt", true},
		{"sort -n f | uniq -c | sort -rn", true},
		{"uniq -c f", true},
		{"cut -d, -f1-3 data.csv", true},
		{"tr -d '\\r' < data.txt", true},
		{"awk -F, '{print $2}' f", true},
		{"awk '{print $1}' f", true},
		{"sed -n '1,5p' f", true},
		{"sed 's/foo/bar/g' f", true},
		{"sed '/foo/,/bar/d' f", true},
		{"sed -e 's/a/b/' -e '2d' f", true},
		{"xxd -l 16 f", true},
		{"base64 -d f", true},
		{"wc -l < f", true},
		{"ps aux | grep python", true},
		{"ls -la 2>/dev/null | wc -l", true},
		{"ls -la # 只看目录", true},
		{"ls -la && cat f", true}, // 两条只读命令的顺序组合仍只读
		{"ls; cat f", true},
		{"cd /tmp && cat f", true},
		{"cd /tmp", true},
		{"(ls || cat f) | head -5", true},
		{"pdftotext -layout a.pdf -", true},
		{"pdftotext a.pdf", true},
		{"pdftotext -f 1 -l 2 a.pdf -", true},
		{"pdftotext a.pdf out.txt", false}, // 第二个位置参数是输出文件
		{"cd /repo && (pdftotext -layout a.pdf - 2>/dev/null || python3 -c \"import sys;print('no-pdftotext')\") | head -400", true},
		{"pdfinfo a.pdf", true},
		{"rg -n TODO .", true},
		{"rg --pre 'cat' pattern .", false},

		// 重定向到 /dev/null 不改盘; 算术展开里的 > 不是重定向。
		{"ls 2>&1", true},
		{"ls > /dev/null 2>&1", true},
		{"ls >/dev/null", true},
		{"echo hi >/dev/null 2>&1", true},
		{"echo $((1 > 0))", true},
		{"echo \"$(( (1+2) > 2 ))\"", true},

		// 内联解释器脚本: 只读数据检查放行, 写盘/起子进程拒绝。
		{"python3 -c \"import json;print(json.load(open('f')))\"", true},
		{"python3 -c \"open('f','r').read()\"", true},
		{"python3 -c \"import re;print(re.compile('a'))\"", true},
		{"python3 -c \"import pandas as pd;print(pd.read_csv('f').rename(columns={'a':'b'}).head())\"", true},
		{"node -e \"console.log(1)\"", true},
		{"node -e \"console.log(require('fs').readFileSync('f','utf8').length)\"", true},
		{"command -v jq", true},
		{"command ls", true},
		{"env -u FOO ls", true},
		{"FOO=1 ls", true},
		{"FOO=1", true},

		// git 读子命令与读选项。
		{"git -C /repo status", true},
		{"git --no-pager log --oneline -5", true},
		{"git config --get user.name", true},
		{"git config user.name", true},
		{"git tag -l 'v*'", true},
		{"git branch --list 'feat/*'", true},
		{"git branch --show-current", true},
		{"git stash list", true},
		{"git remote -v", true},
		{"git reflog show", true},
		{"git worktree list", true},
		{"git submodule status", true},
		{"git fsck", true},

		// 写盘 / 任意执行 (新增判据)。
		{"echo hi 2>err", false},
		{"ls &> out", false},
		{"ls &>>out", false},
		{"echo hi > /dev/null 2>err", false},
		{"echo \"$(rm x)\"", false},
		{"echo $(( $(rm x) ))", false},
		{"cat <<EOF > /tmp/x", false},
		{"cat <<< \"hi\"", false},
		{"awk '{print $1 > \"out\"}' f", false},
		{"awk '{print $1 | \"sort\"}' f", false},
		{"awk 'BEGIN{system(\"id\")}' f", false},
		{"awk 'BEGIN{getline; print}' f", false},
		{"awk -f prog.awk f", false},
		{"sed -i 's/a/b/' f", false},
		{"sed 's/a/b/w out' f", false},
		{"sed 's/a/b/e' f", false},
		{"sed -n '1p' f > out", false},
		{"sort -o out f", false},
		{"sort --output=out f", false},
		{"uniq f out", false},
		{"shuf -o out f", false},
		{"xxd f out", false},
		{"base64 -o out f", false},
		{"tree -o out.txt", false},
		{"ss -K dst 1.2.3.4", false},
		{"file -C", false},
		{"find . -fprint out", false},
		{"python3 -c \"open('f','w')\"", false},
		{"python3 -c \"open('f', mode='a')\"", false},
		{"python3 -c \"import os;os.system('rm x')\"", false},
		{"python3 -c \"import subprocess;subprocess.run(['ls'])\"", false},
		{"python3 -c \"eval('1+1')\"", false},
		{"python3 -c \"import json;json.dump({}, open('f','w'))\"", false},
		{"python3 script.py", false},
		{"python3 -m json.tool f", false},
		{"node -e \"require('fs').writeFileSync('f','x')\"", false},
		{"node -e \"require('child_process').execSync('rm x')\"", false},
		{"node script.js", false},
		{"git config user.name value", false},
		{"git config --unset user.name", false},
		{"git tag v1", false},
		{"git branch -d old", false},
		{"git branch new-branch", false},
		{"git stash pop", false},
		{"git remote add origin url", false},
		{"git reflog expire --all", false},
		{"git log --output=log.txt", false},
		{"git worktree add /tmp/wt", false},
		{"env rm -rf /tmp/x", false},
		{"command rm -rf /tmp/x", false},
	}
	for _, c := range cases {
		if got := isReadOnlyCommand(c.cmd); got != c.want {
			t.Errorf("isReadOnlyCommand(%q) = %v, want %v", c.cmd, got, c.want)
		}
	}
}
