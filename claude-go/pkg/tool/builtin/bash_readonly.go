package builtin

// bash_readonly.go —— Bash 命令的只读判定 (并发安全与 EDG 图内节点资格共用)。
//
// # 为什么需要一层 shell 词法分析
//
// 旧判据直接对整条字符串做 strings.Contains("|"/";"/">"/"$(")。这在数据分析
// 场景里误杀极多: `grep "a|b" f`、`awk '{print $1; $2}'`、`python3 -c "print(x > 0)"`
// 的元字符都在引号内, 根本不会触发 shell 操作符, 却被判成写命令。EDG 的中间节点
// 因此拒收, 模型看到的是"我明明只是统计一下" —— 它不会去改命令, 只会放弃交图。
//
// 所以这里先做一次只处理 shell 语法的小词法分析: 识别单/双引号与反斜杠转义,
// 只在**引号外**把 ; && || | & 当命令分隔符、把 > 重定向 / $( ) 与反引号命令
// 替换当写盘或任意执行。引号内的内容原样保留, 交给各命令自己的判定。
//
// # 判据边界 (重要)
//
//  1. 顶层写重定向 (>, >>, <>, &>)、命令替换 ($( ) / 反引号)、后台 &、heredoc
//     一律非只读。2>&1 / 1>&2 这类 fd 复制不算写盘。
//  2. 管道/连接符拆成简单命令后, 每一段都必须命中只读白名单或专用判定。
//  3. awk/sed/python3 -c/node -e 这类"能执行任意代码"的命令做**静态**检查:
//     拒绝写文件、起子进程、发网络请求的常见写法。它不是沙箱 —— 真正的权限
//     边界仍是工具权限检查与 EDG 的写节点约束; 这里的目标是把"明显在做数据
//     处理"与"明显在写盘"分开, 让分析型命令能进图。
//  4. 解释器脚本文件 (python3 foo.py、node foo.js) 内容不可见, 保守判非只读;
//     只有 -c/-e 的内联脚本才做静态检查。

import (
	"path/filepath"
	"regexp"
	"strings"
)

// readOnlyCommands 是可以按 basename 直接判定只读的命令。
//
// 只收"无论参数都不会改盘"的命令; 带输出参数就可能写文件的 (sort -o、uniq 的
// 输出位置参数、tree -o、shuf -o、xxd 的第二个位置参数) 在 isReadOnlyArgv 里
// 单独判。解释器/awk/sed 同理。
var readOnlyCommands = map[string]struct{}{
	"ls": {}, "cat": {}, "echo": {}, "printf": {}, "pwd": {},
	"grep": {}, "head": {}, "tail": {}, "wc": {}, "which": {},
	"env": {}, "printenv": {},
	// 探针/元信息 (EDG 决策图最常见的中间节点)
	"stat": {}, "file": {}, "du": {}, "df": {}, "date": {},
	"whoami": {}, "id": {}, "hostname": {}, "uname": {}, "tree": {},
	"md5sum": {}, "sha1sum": {}, "sha256sum": {}, "sha512sum": {}, "b2sum": {},
	"cksum": {}, "sum": {},
	"realpath": {}, "readlink": {}, "basename": {}, "dirname": {},
	"diff": {}, "cmp": {}, "comm": {}, "jq": {},
	// 文本/数据加工 (只写 stdout)
	"sort": {}, "uniq": {}, "cut": {}, "tr": {}, "nl": {}, "tac": {}, "rev": {},
	"paste": {}, "join": {}, "fold": {}, "fmt": {}, "column": {}, "seq": {},
	"shuf": {}, "numfmt": {}, "base64": {}, "od": {}, "hexdump": {}, "xxd": {},
	"strings": {}, "look": {}, "expand": {}, "unexpand": {},
	"zcat": {}, "bzcat": {}, "xzcat": {}, "zstdcat": {},
	// 系统探针
	"ps": {}, "free": {}, "uptime": {}, "nproc": {}, "lscpu": {}, "lsblk": {},
	"ss": {}, "netstat": {}, "vmstat": {}, "iostat": {}, "mpstat": {},
	"lsof": {}, "who": {}, "w": {}, "groups": {}, "getent": {},
	"readelf": {}, "objdump": {}, "nm": {}, "size": {},
	// shell 内建/查询
	"true": {}, "false": {}, "test": {}, "[": {}, "type": {},
	// cd 只改变当前 shell 的工作目录, 不触碰磁盘。数据分析命令经常写成
	// `cd /data && pdftotext ...`; 旧白名单没有它, 整条链被判非只读。
	"cd": {},
	// pdfinfo 只把元数据写到 stdout, 没有输出文件参数。
	"pdfinfo": {},
}

// shellScan 是一次 shell 词法分析的结果。
type shellScan struct {
	commands      [][]string // 按顶层 ; && || | & 拆出的简单命令 (已去引号)
	writeRedirect bool       // 顶层输出重定向, 且目标不是 /dev/null
	execSubst     bool       // 命令替换 $(...) 或反引号
	background    bool       // 后台执行 &
	heredoc       bool       // heredoc/herestring: 正文不解析, 保守拒收
	redirects     []string   // 顶层输出重定向的目标 (用于识别 > /dev/null)
}

// consumeArith 从 i 处的 '$' 吞掉 $((...)) 算术展开, 返回结束下标 (含)。
// 算术表达式里的 > 不是重定向; 但其中若嵌套 $(...) / 反引号仍算命令替换。
func consumeArith(rs []rune, i int) (int, bool) {
	depth := 0
	for j := i + 1; j < len(rs); j++ {
		switch rs[j] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				inner := string(rs[i+3 : j]) // 跳过 "$((" 前缀
				return j, strings.Contains(inner, "$(") || strings.Contains(inner, "`")
			}
		}
	}
	return len(rs) - 1, true // 未闭合: 保守按命令替换处理
}

// scanShellCommand 对一行 shell 命令做引号感知的拆分。
func scanShellCommand(line string) shellScan {
	var sc shellScan
	var argv []string
	var tok strings.Builder
	tokStarted := false
	inSingle, inDouble, escaped := false, false, false
	redirectPending, procSubstWrite := false, false
	rs := []rune(line)

	endToken := func() {
		if redirectPending {
			// 重定向操作符与目标之间的空白不该结束等待; 只有真正读到目标
			// token 才收下 (endCommand 会对缺失目标补空串)。
			if tokStarted {
				sc.redirects = append(sc.redirects, tok.String())
				redirectPending = false
				tok.Reset()
				tokStarted = false
			}
			return
		}
		if tokStarted {
			argv = append(argv, tok.String())
			tok.Reset()
			tokStarted = false
		}
	}
	endCommand := func() {
		endToken()
		if redirectPending {
			sc.redirects = append(sc.redirects, "")
			redirectPending = false
		}
		if len(argv) > 0 {
			sc.commands = append(sc.commands, argv)
			argv = nil
		}
	}
	// startRedirect 处理输出重定向操作符前的 token: 纯数字是 fd 说明 (2>err 的
	// "2"), 不是参数; 其他 token 正常结束。若上一个重定向还在等目标, 当前 token
	// 就是那个目标 (即使它是数字, 如 `> 2`), 先收下。
	startRedirect := func() {
		switch {
		case redirectPending:
			endToken()
		case tokStarted && isAllDigits(tok.String()):
			tok.Reset()
			tokStarted = false
		default:
			endToken()
		}
		redirectPending = true
	}

	for i := 0; i < len(rs); i++ {
		r := rs[i]
		var next rune
		if i+1 < len(rs) {
			next = rs[i+1]
		}
		if escaped {
			if r != '\n' { // 续行符不进入参数
				tok.WriteRune(r)
				tokStarted = true
			}
			escaped = false
			continue
		}
		if inSingle {
			if r == '\'' {
				inSingle = false
			} else {
				tok.WriteRune(r)
				tokStarted = true
			}
			continue
		}
		if inDouble {
			switch {
			case r == '"':
				inDouble = false
			case r == '\\':
				escaped = true
			case r == '`':
				sc.execSubst = true
				tok.WriteRune(r)
				tokStarted = true
			case r == '$' && next == '(' && i+2 < len(rs) && rs[i+2] == '(':
				end, exec := consumeArith(rs, i)
				if exec {
					sc.execSubst = true
				}
				tok.WriteString(string(rs[i : end+1]))
				tokStarted = true
				i = end
			case r == '$' && next == '(':
				sc.execSubst = true
				tok.WriteRune(r)
				tokStarted = true
			default:
				tok.WriteRune(r)
				tokStarted = true
			}
			continue
		}
		switch {
		case r == '\'':
			inSingle = true
			tokStarted = true
		case r == '"':
			inDouble = true
			tokStarted = true
		case r == '\\':
			escaped = true
		case r == '`':
			sc.execSubst = true
			tok.WriteRune(r)
			tokStarted = true
		case r == '$' && next == '(' && i+2 < len(rs) && rs[i+2] == '(':
			// $(( )) 是算术展开, 只读; 其中的 > 不是重定向。
			end, exec := consumeArith(rs, i)
			if exec {
				sc.execSubst = true
			}
			tok.WriteString(string(rs[i : end+1]))
			tokStarted = true
			i = end
		case r == '$' && next == '(':
			sc.execSubst = true
			tok.WriteRune(r)
			tokStarted = true
		case r == '#' && !tokStarted:
			// 词首 # 开始注释, 直到行尾; 注释也结束当前命令。
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
			endCommand()
		case r == ';' || r == '\n':
			endCommand()
		case r == '&':
			switch {
			case next == '&':
				i++
				endCommand()
			case next == '>':
				startRedirect()
				i++
				if i+1 < len(rs) && rs[i+1] == '>' {
					i++
				}
			default:
				sc.background = true
				endCommand()
			}
		case r == '|':
			if next == '|' || next == '&' {
				i++
			}
			endCommand()
		case r == '>':
			switch {
			case next == '&':
				// 2>&1 / 1>&2: fd 复制, 不写盘。紧邻的纯数字 token 是 fd 说明, 不是参数。
				switch {
				case redirectPending:
					endToken()
				case tokStarted && isAllDigits(tok.String()):
					tok.Reset()
					tokStarted = false
				default:
					endToken()
				}
				i++
				for i+1 < len(rs) && (rs[i+1] >= '0' && rs[i+1] <= '9' || rs[i+1] == '-') {
					i++
				}
			case next == '(':
				// >(cmd) 进程替换: 写端, 按写盘处理。
				procSubstWrite = true
			default:
				startRedirect()
				if next == '>' || next == '|' {
					i++
				}
			}
		case r == '<':
			switch {
			case next == '<':
				sc.heredoc = true
				i++
				if i+1 < len(rs) && rs[i+1] == '<' {
					i++
				}
			case next == '(':
				sc.execSubst = true
				i++
			case next == '>':
				startRedirect()
				i++
			default:
				// 普通输入重定向 (< file) 只读; 目标作为独立参数保留。
				endToken()
			}
		case r == '(' || r == ')':
			// 子 shell / 命令分组: `(a || b) | c`、`{ a; b; }`。分组本身不改变
			// 只读性, 拆开逐段判定即可。$() / <() / >() 已在上面单独处理,
			// 引号内的括号在引号分支里原样保留。
			endCommand()
		case r == ' ' || r == '\t' || r == '\r':
			endToken()
		default:
			tok.WriteRune(r)
			tokStarted = true
		}
	}
	endCommand()

	sc.writeRedirect = procSubstWrite
	for _, target := range sc.redirects {
		// 写 /dev/null 与 NUL 不改盘, 是探针抑制输出的常见写法。
		if target != "/dev/null" && target != "NUL" {
			sc.writeRedirect = true
		}
	}
	return sc
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for _, r := range s {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isReadOnlyCommand 将命令归为只读 (用于并发/只读分类与 EDG 图内节点资格)。
func isReadOnlyCommand(cmd string) bool {
	cmd = strings.TrimSpace(cmd)
	if cmd == "" {
		return false
	}
	sc := scanShellCommand(cmd)
	if sc.writeRedirect || sc.execSubst || sc.background || sc.heredoc {
		return false
	}
	if len(sc.commands) == 0 {
		return false
	}
	for _, argv := range sc.commands {
		if !isReadOnlyArgv(argv) {
			return false
		}
	}
	return true
}

// isReadOnlyArgv 判断一条简单命令 (已去引号) 是否只读。
func isReadOnlyArgv(argv []string) bool {
	i := 0
	for i < len(argv) && isEnvAssignment(argv[i]) {
		i++
	}
	if i >= len(argv) {
		// 纯赋值 (FOO=1) 只影响当前 shell 变量, 不写盘。
		return i > 0
	}
	argv = argv[i:]
	base := filepath.Base(argv[0])
	args := argv[1:]

	if base == "python" || strings.HasPrefix(base, "python3") {
		return pythonReadOnly(args)
	}
	if base == "node" || base == "nodejs" {
		return nodeReadOnly(args)
	}

	switch base {
	case "env":
		return envReadOnly(args)
	case "find":
		return findReadOnly(args)
	case "date":
		return dateReadOnly(args)
	case "file":
		return fileReadOnly(args)
	case "tree":
		return treeReadOnly(args)
	case "ss":
		return ssReadOnly(args)
	case "git":
		return gitReadOnly(args)
	case "sort":
		return sortReadOnly(args)
	case "uniq":
		return uniqReadOnly(args)
	case "shuf":
		return shufReadOnly(args)
	case "xxd":
		return xxdReadOnly(args)
	case "base64":
		return base64ReadOnly(args)
	case "awk", "gawk", "mawk":
		return awkReadOnly(args)
	case "sed":
		return sedReadOnly(args)
	case "pdftotext":
		return pdftotextReadOnly(args)
	case "rg":
		return rgReadOnly(args)
	case "command":
		return commandReadOnly(args)
	}
	if _, ok := readOnlyCommands[base]; ok {
		return true
	}
	return false
}

// isEnvAssignment 判断 token 是否形如 NAME=value (NAME 是合法 shell 变量名)。
func isEnvAssignment(s string) bool {
	eq := strings.IndexByte(s, '=')
	if eq <= 0 {
		return false
	}
	for i, r := range s[:eq] {
		switch {
		case r == '_', r >= 'A' && r <= 'Z', r >= 'a' && r <= 'z':
		case r >= '0' && r <= '9' && i > 0:
		default:
			return false
		}
	}
	return true
}

// envReadOnly: `env FOO=1 cmd` 只读与否取决于被执行的 cmd。
func envReadOnly(args []string) bool {
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "-u" || a == "--unset":
			i += 2
		case strings.HasPrefix(a, "--unset="):
			i++
		case a == "--":
			i++
			goto rest
		case strings.HasPrefix(a, "-") && a != "-":
			i++
		default:
			goto rest
		}
	}
rest:
	if i > len(args) {
		return false
	}
	for i < len(args) && isEnvAssignment(args[i]) {
		i++
	}
	if i >= len(args) {
		return true
	}
	return isReadOnlyArgv(args[i:])
}

func findReadOnly(args []string) bool {
	for _, a := range args {
		switch a {
		case "-delete", "-exec", "-execdir", "-ok", "-okdir",
			"-fprint", "-fprint0", "-fprintf", "-fls":
			return false
		}
	}
	return true
}

func dateReadOnly(args []string) bool {
	for _, a := range args {
		if a == "-s" || strings.HasPrefix(a, "--set") {
			return false
		}
	}
	return true
}

func fileReadOnly(args []string) bool {
	for _, a := range args {
		if a == "-C" || a == "--compile" {
			return false
		}
	}
	return true
}

func treeReadOnly(args []string) bool {
	for _, a := range args {
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "o") {
			return false
		}
	}
	return true
}

func ssReadOnly(args []string) bool {
	for _, a := range args {
		if a == "--kill" || (strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "K")) {
			return false
		}
	}
	return true
}

// gitReadOnly 只放行读取仓库状态的子命令。写子命令 (add/commit/checkout/...)
// 与带 --output 的读子命令一律非只读。
func gitReadOnly(args []string) bool {
	i := 0
	for i < len(args) {
		a := args[i]
		switch {
		case a == "-C" || a == "-c" || a == "--git-dir" || a == "--work-tree" || a == "--namespace":
			i += 2
		case strings.HasPrefix(a, "--git-dir=") || strings.HasPrefix(a, "--work-tree=") ||
			strings.HasPrefix(a, "--namespace=") || strings.HasPrefix(a, "-c"):
			i++
		case a == "--version" || a == "version" || a == "--help" || a == "help":
			return true
		case a == "--no-pager" || a == "--paginate" || a == "-P" || a == "--bare" ||
			a == "--no-replace-objects" || a == "--literal-pathspecs" || a == "--glob-pathspecs" ||
			a == "--noglob-pathspecs" || a == "--icase-pathspecs" || a == "--no-optional-locks":
			i++
		default:
			goto subcommand
		}
	}
	return false

subcommand:
	if i >= len(args) {
		return false
	}
	sub := args[i]
	rest := args[i+1:]
	for _, a := range rest {
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return false
		}
	}
	switch sub {
	case "status", "log", "diff", "show", "rev-parse", "blame", "ls-files",
		"describe", "shortlog", "cat-file", "for-each-ref", "show-ref", "rev-list",
		"merge-base", "diff-tree", "diff-index", "diff-files", "ls-tree", "name-rev",
		"grep", "whatchanged", "count-objects", "var", "verify-commit", "verify-tag",
		"show-index", "check-ignore", "check-attr", "check-ref-format", "column",
		"help", "version":
		if sub == "fsck" {
			for _, a := range rest {
				if a == "--lost-found" {
					return false
				}
			}
		}
		return true
	case "fsck":
		for _, a := range rest {
			if a == "--lost-found" {
				return false
			}
		}
		return true
	case "branch":
		return gitBranchReadOnly(rest)
	case "tag":
		return gitTagReadOnly(rest)
	case "reflog":
		return len(rest) == 0 || rest[0] == "show" || rest[0] == "list"
	case "remote":
		if len(rest) == 0 {
			return true
		}
		switch rest[0] {
		case "-v", "--verbose", "show", "get-url":
			return true
		}
		return false
	case "config":
		return gitConfigReadOnly(rest)
	case "stash":
		return len(rest) == 0 || rest[0] == "list" || rest[0] == "show"
	case "worktree":
		return len(rest) == 0 || rest[0] == "list"
	case "submodule":
		return len(rest) == 0 || rest[0] == "status" || rest[0] == "summary"
	case "notes":
		return len(rest) == 0 || rest[0] == "list" || rest[0] == "show"
	}
	return false
}

func gitBranchReadOnly(args []string) bool {
	listing := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--list" || a == "-l":
			listing = true
		case a == "-a" || a == "-r" || a == "-v" || a == "-vv" || a == "--all" ||
			a == "--remotes" || a == "--verbose" || a == "--show-current" ||
			a == "--color" || a == "--no-color" || a == "--column" || a == "--no-column":
			// 列表/展示旗标
		case a == "--contains" || a == "--no-contains" || a == "--merged" || a == "--no-merged" ||
			a == "--points-at" || a == "--sort" || a == "--format":
			i++ // 带值
		case strings.HasPrefix(a, "--contains=") || strings.HasPrefix(a, "--no-contains=") ||
			strings.HasPrefix(a, "--merged=") || strings.HasPrefix(a, "--no-merged=") ||
			strings.HasPrefix(a, "--points-at=") || strings.HasPrefix(a, "--sort=") ||
			strings.HasPrefix(a, "--format=") || strings.HasPrefix(a, "--color=") || strings.HasPrefix(a, "--column="):
			// 带值 (--opt=value)
		case strings.HasPrefix(a, "-"):
			return false // -d/-D/-m/-M/-c/-C/-f/-u/--set-upstream-to 等写操作
		default:
			if !listing {
				return false // 位置参数在无 --list 时是分支名 (创建)
			}
		}
	}
	return true
}

func gitTagReadOnly(args []string) bool {
	if len(args) == 0 {
		return true
	}
	listing := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-l" || a == "--list":
			listing = true
		case a == "-n" || strings.HasPrefix(a, "-n"):
			// -n / -n5: 带可选行数
			if a == "-n" && i+1 < len(args) && isAllDigits(args[i+1]) {
				i++
			}
		case a == "--contains" || a == "--no-contains" || a == "--merged" || a == "--no-merged" ||
			a == "--points-at" || a == "--sort" || a == "--format":
			i++
		case strings.HasPrefix(a, "--contains=") || strings.HasPrefix(a, "--no-contains=") ||
			strings.HasPrefix(a, "--merged=") || strings.HasPrefix(a, "--no-merged=") ||
			strings.HasPrefix(a, "--points-at=") || strings.HasPrefix(a, "--sort=") ||
			strings.HasPrefix(a, "--format="):
		case a == "--color" || a == "--no-color" || a == "--column" || a == "--no-column" ||
			a == "--ignore-case" || a == "--omit-empty":
		case strings.HasPrefix(a, "-"):
			return false // -a/-s/-d/-f/-m/-F/-u/--delete 等写操作
		default:
			if !listing {
				return false // `git tag v1` 会创建标签
			}
		}
	}
	return true
}

func gitConfigReadOnly(args []string) bool {
	read := false
	positional := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--get" || a == "--get-all" || a == "--get-regexp" || a == "--list" || a == "-l":
			read = true
		case strings.HasPrefix(a, "--get=") || strings.HasPrefix(a, "--get-all=") ||
			strings.HasPrefix(a, "--get-regexp="):
			read = true
		case a == "--file" || a == "-f" || a == "--blob" || a == "--type" || a == "--default":
			i++ // 作用域/类型参数带值
		case strings.HasPrefix(a, "--file=") || strings.HasPrefix(a, "--blob=") ||
			strings.HasPrefix(a, "--type=") || strings.HasPrefix(a, "--default="):
		case a == "--add" || a == "--replace-all" || a == "--unset" || a == "--unset-all" ||
			a == "--rename-section" || a == "--remove-section" || a == "-e" || a == "--edit":
			return false
		case strings.HasPrefix(a, "-"):
			// --global/--local/--system/--worktree/--includes/--show-origin 等
			// 只是作用域或输出修饰, 不单独构成读。
		default:
			positional++
		}
	}
	if read {
		return true
	}
	// 一个位置参数是查询 (git config user.name); 两个及以上是写入。
	return positional <= 1
}

func sortReadOnly(args []string) bool {
	for _, a := range args {
		if a == "--output" || strings.HasPrefix(a, "--output=") ||
			a == "--compress-program" || strings.HasPrefix(a, "--compress-program=") {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "o") {
			return false // -o / -oFILE / -ro FILE
		}
	}
	return true
}

func uniqReadOnly(args []string) bool {
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-f" || a == "--skip-fields" || a == "-s" || a == "--skip-chars" ||
			a == "-w" || a == "--check-chars":
			i++ // 带值
		case strings.HasPrefix(a, "--skip-fields=") || strings.HasPrefix(a, "--skip-chars=") ||
			strings.HasPrefix(a, "--check-chars="):
		case strings.HasPrefix(a, "-") && a != "-":
			// 其余旗标不带值
		default:
			pos++
		}
	}
	return pos <= 1 // 第二个位置参数是输出文件
}

func shufReadOnly(args []string) bool {
	for _, a := range args {
		if a == "--output" || strings.HasPrefix(a, "--output=") {
			return false
		}
		if strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "o") {
			return false
		}
	}
	return true
}

// pdftotextReadOnly: pdftotext 的第二个位置参数是输出文件; 省略或写 "-" 时
// 输出到 stdout。只读场景几乎都是 `pdftotext -layout in.pdf -`, 这是 PDF
// 数据分析的入口命令, 旧白名单没有它, 整条 `pdftotext | head` 被判非只读。
func pdftotextReadOnly(args []string) bool {
	// 带值选项; 值本身可能是 "-" (如 -f -), 不能把它当成位置参数。
	withValue := map[string]bool{
		"-f": true, "-l": true, "-r": true, "-x": true, "-y": true,
		"-W": true, "-H": true, "-enc": true, "-cfg": true,
	}
	// 无值选项。未识别选项保守拒绝: 避免未来 poppler 新增输出选项时误放行。
	flags := map[string]bool{
		"-cropbox": true, "-bbox": true, "-bbox-layout": true, "-tsv": true,
		"-htmlmeta": true, "-raw": true, "-layout": true, "-simple": true,
		"-simplelayout": true, "-table": true, "-lineprinter": true,
		"-nopgbrk": true, "-q": true, "-v": true, "-h": true, "-help": true,
		"-listenc": true,
	}
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			positional = append(positional, args[i+1:]...)
			break
		}
		if withValue[a] {
			i++ // 跳过选项值
			continue
		}
		if strings.HasPrefix(a, "-") && a != "-" {
			if !flags[a] {
				return false
			}
			continue
		}
		positional = append(positional, a)
	}
	// positional[0] = 输入 PDF (省略或 "-" = stdin), positional[1] = 输出文本
	// (省略或 "-" = stdout)。第三个位置参数不存在, 出现即视为异常。
	if len(positional) > 2 {
		return false
	}
	if len(positional) == 2 && positional[1] != "-" {
		return false
	}
	return true
}

// rgReadOnly: ripgrep 默认只写 stdout。`--pre` 会为每个文件执行任意命令,
// `--hostname-bin` 也会执行外部程序, 两者必须拒绝; 其余选项不影响只读性。
func rgReadOnly(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--pre" || a == "--hostname-bin":
			return false
		case strings.HasPrefix(a, "--pre=") || strings.HasPrefix(a, "--hostname-bin="):
			return false
		}
	}
	return true
}

func xxdReadOnly(args []string) bool {
	pos := 0
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-" {
			pos++
			continue
		}
		if strings.HasPrefix(a, "-") {
			if a == "-o" || a == "-c" || a == "-g" || a == "-l" || a == "-s" {
				i++ // 带值
			}
			continue
		}
		pos++
	}
	return pos <= 1 // 第二个位置参数是输出文件
}

func base64ReadOnly(args []string) bool {
	for _, a := range args {
		if a == "--output" || strings.HasPrefix(a, "--output=") || a == "-o" ||
			(strings.HasPrefix(a, "-") && !strings.HasPrefix(a, "--") && strings.Contains(a, "o")) {
			return false
		}
	}
	return true
}

func commandReadOnly(args []string) bool {
	i := 0
	for i < len(args) && args[i] == "-p" {
		i++
	}
	if i >= len(args) {
		return false
	}
	if args[i] == "-v" || args[i] == "-V" {
		return true
	}
	// `command ls` 只是跳过函数查找, 只读性取决于被执行的命令。
	return isReadOnlyArgv(args[i:])
}

// ---------------------------------------------------------------------------
// awk
// ---------------------------------------------------------------------------

var awkPrintWriteRe = regexp.MustCompile(`(?i)\b(print|printf)\b[^;}\n]*[>|]`)

func awkReadOnly(args []string) bool {
	program := ""
	hasProgram := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			if !hasProgram && i+1 < len(args) {
				program = args[i+1]
				hasProgram = true
				i++
			}
		case a == "--file" || strings.HasPrefix(a, "--file=") ||
			a == "--include" || strings.HasPrefix(a, "--include=") ||
			a == "--load" || strings.HasPrefix(a, "--load=") ||
			a == "--exec" || strings.HasPrefix(a, "--exec=") ||
			a == "--profile" || strings.HasPrefix(a, "--profile=") ||
			a == "--pretty-print" || strings.HasPrefix(a, "--pretty-print=") ||
			a == "--dump-variables" || strings.HasPrefix(a, "--dump-variables="):
			return false // 读程序文件/加载扩展/写 profile
		case a == "--assign" || a == "--field-separator":
			i++ // 带值
		case strings.HasPrefix(a, "--assign=") || strings.HasPrefix(a, "--field-separator="):
		case a == "--source":
			if i+1 >= len(args) {
				return false
			}
			program = args[i+1]
			hasProgram = true
			i++
		case strings.HasPrefix(a, "--source="):
			program = strings.TrimPrefix(a, "--source=")
			hasProgram = true
		case strings.HasPrefix(a, "--"):
			// 其余长选项 (--posix/--traditional/--re-interval 等) 不写盘
		case strings.HasPrefix(a, "-") && len(a) > 1:
			switch a[1] {
			case 'f', 'i', 'E', 'l':
				return false // 程序文件/加载扩展/执行文件
			case 'v', 'F':
				if len(a) == 2 {
					i++ // 带值
				}
			case 'e':
				if len(a) > 2 {
					program = a[2:]
					hasProgram = true
				} else if i+1 < len(args) {
					program = args[i+1]
					hasProgram = true
					i++
				} else {
					return false
				}
			}
		default:
			if !hasProgram {
				program = a
				hasProgram = true
			}
			// 其余位置参数是输入文件
		}
	}
	if !hasProgram {
		return false
	}
	return awkProgramReadOnly(program)
}

func awkProgramReadOnly(p string) bool {
	for _, bad := range []string{"system(", "getline", "close(", "fflush(", "@include", "@load"} {
		if strings.Contains(p, bad) {
			return false
		}
	}
	// print/printf 后出现 > 或 | 视为写文件/管道执行; 比较表达式 (x > 1) 在
	// print 参数里会被保守误判, 模型改用 if 即可。
	return !awkPrintWriteRe.MatchString(p)
}

// ---------------------------------------------------------------------------
// sed
// ---------------------------------------------------------------------------

func sedReadOnly(args []string) bool {
	var scripts []string
	var positional []string
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "--":
			positional = append(positional, args[i+1:]...)
			i = len(args)
		case a == "-e" || a == "--expression":
			if i+1 >= len(args) {
				return false
			}
			scripts = append(scripts, args[i+1])
			i++
		case strings.HasPrefix(a, "--expression="):
			scripts = append(scripts, strings.TrimPrefix(a, "--expression="))
		case strings.HasPrefix(a, "-e") && len(a) > 2:
			scripts = append(scripts, a[2:])
		case a == "-f" || a == "--file" || strings.HasPrefix(a, "--file=") ||
			(strings.HasPrefix(a, "-f") && len(a) > 2):
			return false // 脚本文件内容不可见
		case a == "-i" || strings.HasPrefix(a, "-i") || a == "--in-place" || strings.HasPrefix(a, "--in-place="):
			return false // 原地改写
		case a == "-l" || a == "--line-length":
			i++ // 带值
		case strings.HasPrefix(a, "--line-length="):
		case a == "-n" || a == "--quiet" || a == "--silent" || a == "-E" || a == "-r" ||
			a == "--regexp-extended" || a == "-s" || a == "--separate" || a == "-u" ||
			a == "--unbuffered" || a == "-z" || a == "--null-data" || a == "--posix" ||
			a == "--debug" || a == "--sandbox":
			// 无值旗标
		case strings.HasPrefix(a, "--"):
			return false // 未识别长选项, 保守拒绝
		case strings.HasPrefix(a, "-") && len(a) > 1:
			for _, c := range a[1:] {
				switch c {
				case 'n', 'E', 'r', 's', 'u', 'z':
				default:
					return false
				}
			}
		default:
			positional = append(positional, a)
		}
	}
	if len(scripts) == 0 {
		if len(positional) == 0 {
			return false
		}
		scripts = append(scripts, positional[0])
	}
	for _, s := range scripts {
		if !sedScriptReadOnly(s) {
			return false
		}
	}
	return true
}

// sedScriptReadOnly 只放行读取/打印/替换类 sed 命令; w/W/e/E (写文件/执行)
// 一律非只读。地址与 s/y 的分隔符按 sed 语法跳过, 避免把替换文本里的字符
// 误当成命令。
func sedScriptReadOnly(script string) bool {
	rs := []rune(script)
	i := 0
	for {
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t' || rs[i] == '\n' || rs[i] == '\r' || rs[i] == ';') {
			i++
		}
		if i >= len(rs) {
			return true
		}
		if !skipSedAddress(rs, &i) {
			return false
		}
		for i < len(rs) && (rs[i] == ' ' || rs[i] == '\t') {
			i++
		}
		if i >= len(rs) {
			return true
		}
		c := rs[i]
		i++
		switch c {
		case '{', '}':
			continue
		case 's', 'y':
			if i >= len(rs) {
				return false
			}
			delim := rs[i]
			i++
			if !skipSedDelimited(rs, &i, delim) {
				return false
			}
			if !skipSedDelimited(rs, &i, delim) {
				return false
			}
			if c == 's' {
				start := i
				for i < len(rs) && rs[i] != ';' && rs[i] != '\n' && rs[i] != '}' && rs[i] != '\r' {
					i++
				}
				if strings.ContainsAny(string(rs[start:i]), "wWeE") {
					return false // s///w file 或 s///e
				}
			}
		case 'p', 'P', 'd', 'D', 'n', 'N', 'g', 'G', 'h', 'H', 'x', 'l', '=', 'q', 'Q':
			for i < len(rs) && rs[i] != ';' && rs[i] != '\n' && rs[i] != '}' && rs[i] != '\r' {
				i++
			}
		case 'b', 't', 'T', ':':
			for i < len(rs) && rs[i] != ';' && rs[i] != '\n' && rs[i] != '\r' {
				i++
			}
		case 'a', 'i', 'c', 'r', 'R':
			// 文本/文件名一直取到行尾; ';' 也是文本的一部分。
			for i < len(rs) && rs[i] != '\n' {
				i++
			}
		default:
			return false
		}
	}
}

func skipSedAddress(rs []rune, i *int) bool {
	for *i < len(rs) {
		c := rs[*i]
		switch {
		case c == ' ' || c == '\t':
			*i++
		case c >= '0' && c <= '9':
			for *i < len(rs) && rs[*i] >= '0' && rs[*i] <= '9' {
				*i++
			}
		case c == '$' || c == '~' || c == '+' || c == ',' || c == '!':
			*i++
		case c == '/':
			*i++
			if !skipSedDelimited(rs, i, '/') {
				return false
			}
		case c == '\\':
			*i++
			if *i >= len(rs) {
				return false
			}
			delim := rs[*i]
			*i++
			if !skipSedDelimited(rs, i, delim) {
				return false
			}
		default:
			return true
		}
	}
	return true
}

func skipSedDelimited(rs []rune, i *int, delim rune) bool {
	for *i < len(rs) {
		c := rs[*i]
		if c == '\\' {
			*i += 2
			continue
		}
		*i++
		if c == delim {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// 解释器内联脚本
// ---------------------------------------------------------------------------

var (
	// pythonWriteTokens 命中即判非只读。只收"带限定名/独特拼写"的写操作;
	// eval/exec/compile 这类裸内建由 containsBareCall 判, 避免 model.eval()、
	// re.compile()、df.rename() 这些纯内存调用被误杀。
	pythonWriteTokens = []string{
		"os.system", "os.popen", "os.exec", "os.spawn", "os.fork", "os.posix_spawn",
		"os.remove", "os.unlink", "os.rename", "os.replace", "os.mkdir", "os.makedirs",
		"os.rmdir", "os.removedirs", "os.chmod", "os.chown", "os.truncate", "os.write",
		"os.open(", "os.close(",
		"shutil.", "subprocess.", "socket.", "requests.", "urllib.", "http.client",
		"ftplib.", "smtplib.", "sqlite3.", "tempfile.", "ctypes.", "mmap.",
		"pickle.dump(", "json.dump(", "csv.writer", "__import__", "importlib.",
		"write_text", "write_bytes", "mkdir(", "unlink(", "rmdir(",
		"touch(", "symlink_to(", "to_csv(", "to_excel(", "to_json(", "to_parquet(",
		"to_pickle(", "to_sql(", "to_hdf(", "savetxt(", "np.save", "torch.save(", "joblib.dump(",
	}
	// pythonOpenModeRe 抓 open(path, 'w') 这类写模式; 无模式/ 'r'/'rb' 都是只读。
	pythonOpenModeRe = regexp.MustCompile(`(?s)\bopen\s*\([^)]*,\s*(?:mode\s*=\s*)?['"]([^'"]*)['"]`)
	nodeWriteTokens  = []string{
		"writeFile", "appendFile", "createWriteStream", "mkdir", "rmSync", ".rm(",
		"unlink", "copyFile", "chmod", "chown", "truncate",
		"child_process", "execSync", "spawn", "fork(", "Function(",
		"require('net')", `require("net")`, "require('http')", `require("http")`,
		"require('https')", `require("https")`, "fetch(", "WebSocket",
		"fs.write(", "fs.writeSync", "fs.open(", "fs.openSync(",
	}
	nodeOpenModeRe = regexp.MustCompile(`(?s)\bopen\s*\([^)]*,\s*['"]([^'"]*)['"]`)
)

// containsBareCall 判断 s 中是否出现未被 "." 或标识符前缀修饰的 name( 调用。
// 用来区分内建 eval/exec/compile 与方法调用 model.eval()/re.compile()。
func containsBareCall(s, name string) bool {
	for off := 0; ; {
		idx := strings.Index(s[off:], name+"(")
		if idx < 0 {
			return false
		}
		idx += off
		if idx == 0 {
			return true
		}
		prev := s[idx-1]
		if prev != '.' && !(prev == '_' || prev >= 'a' && prev <= 'z' ||
			prev >= 'A' && prev <= 'Z' || prev >= '0' && prev <= '9') {
			return true
		}
		off = idx + 1
	}
}

// pythonReadOnly: 只认 `python3 -c '<内联脚本>'`; 脚本文件/模块/stdin 一律保守
// 判非只读 (内容不可见)。
func pythonReadOnly(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-c":
			if i+1 >= len(args) {
				return false
			}
			return pythonScriptReadOnly(args[i+1])
		case strings.HasPrefix(a, "-c") && len(a) > 2:
			return pythonScriptReadOnly(a[2:])
		case a == "-m" || strings.HasPrefix(a, "-m"):
			return false
		case a == "-":
			return false
		case a == "-W" || a == "-X" || a == "-Q":
			i++ // 带值
		case strings.HasPrefix(a, "-"):
			// -B/-u/-I/-S/-E/-s/-O/-OO/-d/-v/-q: 不影响写盘
		default:
			return false // 脚本文件或参数出现在 -c 之前
		}
	}
	return false
}

func pythonScriptReadOnly(s string) bool {
	for _, bad := range pythonWriteTokens {
		if strings.Contains(s, bad) {
			return false
		}
	}
	for _, bare := range []string{"eval", "exec", "compile"} {
		if containsBareCall(s, bare) {
			return false
		}
	}
	// open(...) 只有在模式字面量含 w/a/x/+ 时才判非只读; 无模式 (默认 r) 与
	// 'r'/'rb' 都是只读。f.write() 写在只读句柄上会在运行时失败, 不改变磁盘。
	for _, m := range pythonOpenModeRe.FindAllStringSubmatch(s, -1) {
		if strings.ContainsAny(m[1], "wax+") {
			return false
		}
	}
	return true
}

// nodeReadOnly: 只认 `node -e '<内联脚本>'`。
func nodeReadOnly(args []string) bool {
	for i := 0; i < len(args); i++ {
		a := args[i]
		switch {
		case a == "-e" || a == "--eval" || a == "-p" || a == "--print":
			if i+1 >= len(args) {
				return false
			}
			return nodeScriptReadOnly(args[i+1])
		case strings.HasPrefix(a, "--eval="):
			return nodeScriptReadOnly(strings.TrimPrefix(a, "--eval="))
		case a == "-m" || a == "--module" || a == "-":
			return false
		case strings.HasPrefix(a, "-"):
			// --input-type 等; 无写盘影响
		default:
			return false
		}
	}
	return false
}

func nodeScriptReadOnly(s string) bool {
	for _, bad := range nodeWriteTokens {
		if strings.Contains(s, bad) {
			return false
		}
	}
	for _, bare := range []string{"eval"} {
		if containsBareCall(s, bare) {
			return false
		}
	}
	for _, m := range nodeOpenModeRe.FindAllStringSubmatch(s, -1) {
		if strings.ContainsAny(m[1], "wax+") {
			return false
		}
	}
	return true
}
