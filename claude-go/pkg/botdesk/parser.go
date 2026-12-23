package botdesk

// parser.go：桌面聊天 0-token 快捷指令解析（纯函数、纯标准库、不访问存储/运行时）。
// 只导出契约符号 Command 与 ParseFastPath；内部 helper 一律以 parse / cmd 为前缀。

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
)

// Command 是一条被识别出的快捷指令；未命中时 ParseFastPath 返回 (cmd, false)。
type Command struct {
	Kind        string // approve_all | dispatch | nudge | approve_option | snooze | focus | supersede | chat_fallback（空/未命中返回 Ok=false）
	Species     string
	SubjectName string
	Text        string // 任务文本 / nudge 内容 / 自由回复
	OptionIndex int    // 0-based（"选1"→0）；无显式序号时为 -1
	Minutes     int
	FocusActive bool
	ContextKeys []string
	ItemID      string // 内部上下文裁决可回填的目标 item（解析器纯函数本身不填）
}

const cmdDefaultDispatchPrompt = "请执行你职责内的任务并汇报结果"
const cmdDefaultNudgeText = "请汇报当前进度并继续推进"

var (
	cmdReApproveAll   = regexp.MustCompile(`^(?:请|帮我|麻烦)?(?:一键)?(?:批准全部|全部批准|通过全部|全部通过|全部同意|同意全部|全批|全通过)(?:一下|吧)?$`)
	cmdReDispatch     = regexp.MustCompile(`^(?:请|帮我|麻烦)?\s*派\s*(?:一只|一条|个|只|条|头|匹)?\s*(猫头鹰|蜜蜂|赤狐|狐狸|松鼠|水獭|章鱼|边牧|牧羊犬|蜂|狐)(.*)$`)
	cmdReApproveOpt   = regexp.MustCompile(`^选(?:第)?([0-9]+|[一二三四五六七八九十])(?:个|项|条|选项)?$`)
	cmdReSnooze       = regexp.MustCompile(`^(?:请|帮我|麻烦)?(?:延后|推迟|延迟|稍后|等)?(半小时|一个小时|一小时|[0-9]+(?:个)?(?:小时|钟头)|[0-9]+(?:分钟|分|min)?)(?:后)?(?:再说|再提醒我|再处理|提醒我|再看)?$`)
	cmdReSnoozeBare   = regexp.MustCompile(`^(?:请|帮我)?(?:延后|推迟|延迟|稍后)(?:一下|点)?$`)
	cmdReFocusMinutes = regexp.MustCompile(`^专注([0-9]+)(?:分钟|分)$`)
)

// 动物别名表：顺序敏感，长词优先，避免「猫头鹰」被截成「猫」等误配。
var cmdAnimalAliases = []struct {
	alias   string
	species string
}{
	{"猫头鹰", "owl"},
	{"猫头", "owl"},
	{"边牧", "dog"},
	{"牧羊犬", "dog"},
	{"蜜蜂", "bee"},
	{"赤狐", "fox"},
	{"狐狸", "fox"},
	{"松鼠", "squirrel"},
	{"水獭", "otter"},
	{"章鱼", "octopus"},
	{"蜂", "bee"},
	{"狐", "fox"},
}

// ParseFastPath 尝试把用户输入解析成确定性快捷指令（0-token）。
// 第二个返回值表示是否命中；未命中时 Kind 为 "chat_fallback"，调用方应交给 LLM 或上下文裁决。
func ParseFastPath(text string, contextKeys []string) (Command, bool) {
	raw := strings.TrimSpace(text)
	keys := append([]string(nil), contextKeys...)
	base := Command{OptionIndex: -1, ContextKeys: keys}

	if raw == "" {
		return Command{Kind: "chat_fallback", Text: "", OptionIndex: -1, ContextKeys: keys}, false
	}
	compact := parseCompact(raw)

	// 1. 专注模式
	if cmdMatchFocus(compact, &base) {
		return base, true
	}

	// 2. 忽略 / 跳过（supersede）
	switch compact {
	case "这条不用管", "忽略这条", "跳过这项", "跳过这条", "忽略这项", "这条忽略", "不用管这条", "这条跳过":
		base.Kind = "supersede"
		return base, true
	}

	// 3. 批量批准
	if cmdReApproveAll.MatchString(compact) {
		base.Kind = "approve_all"
		return base, true
	}

	// 4. 派活：派只蜜蜂压测50k / 派个赤狐诊断一下支付 / 派猫头鹰审一下
	if m := cmdReDispatch.FindStringSubmatch(raw); m != nil {
		sp := parseSpeciesForAnimal(m[1])
		rest := strings.TrimSpace(m[2])
		rest = strings.TrimLeft(rest, "，,：:、 ")
		// 「去压测」类口语去掉起始的「去」，让 prompt 更自然。
		if strings.HasPrefix(rest, "去") && len([]rune(rest)) > 2 {
			trimmedAfterQu := strings.TrimSpace(strings.TrimPrefix(rest, "去"))
			if trimmedAfterQu != "" {
				rest = trimmedAfterQu
			}
		}
		if rest == "" {
			rest = cmdDefaultDispatchPrompt
		}
		base.Kind = "dispatch"
		base.Species = sp
		base.Text = rest
		return base, true
	}

	// 5. 催办：催一下水獭 / 催水獭 / 催一下 边牧
	if cmdMatchNudge(raw, &base) {
		return base, true
	}

	// 6. 延后 / snooze
	if cmdReSnoozeBare.MatchString(compact) {
		base.Kind = "snooze"
		base.Minutes = 30
		return base, true
	}
	if m := cmdReSnooze.FindStringSubmatch(compact); m != nil {
		mins := parseSnoozeMinutes(m[1])
		if mins <= 0 {
			mins = 30
		}
		base.Kind = "snooze"
		base.Minutes = mins
		return base, true
	}

	// 7. 单选拍板 / approve_option
	if m := cmdReApproveOpt.FindStringSubmatch(compact); m != nil {
		idx := parseCnOrDigit(m[1])
		if idx >= 1 {
			base.Kind = "approve_option"
			base.OptionIndex = idx - 1
			return base, true
		}
	}
	trimmedApprove := strings.TrimRight(compact, "。！!~～呀啊吧了")
	switch trimmedApprove {
	case "批准", "同意", "通过", "批准一下", "同意一下", "通过一下", "我同意", "我批准":
		base.Kind = "approve_option"
		base.OptionIndex = -1
		return base, true
	}

	return Command{Kind: "chat_fallback", Text: raw, OptionIndex: -1, ContextKeys: keys}, false
}

func parseCompact(s string) string {
	var b strings.Builder
	for _, r := range s {
		if !unicode.IsSpace(r) {
			b.WriteRune(r)
		}
	}
	return strings.TrimRight(b.String(), "。！!~～")
}

func parseSpeciesForAnimal(word string) string {
	for _, a := range cmdAnimalAliases {
		if a.alias == word {
			return a.species
		}
	}
	return ""
}

func cmdMatchFocus(compact string, out *Command) bool {
	c := strings.TrimSuffix(compact, "模式")
	switch c {
	case "开始专注", "进入专注", "专注一下", "开启专注", "打开专注":
		out.Kind = "focus"
		out.FocusActive = true
		out.Minutes = 25
		return true
	case "结束专注", "关闭专注", "退出专注", "停止专注", "取消专注", "关掉专注":
		out.Kind = "focus"
		out.FocusActive = false
		out.Minutes = 0
		return true
	case "专注":
		// 裸「专注」表示 toggle：约定 Minutes=-1，由 action 端按当前状态取反。
		out.Kind = "focus"
		out.FocusActive = true
		out.Minutes = -1
		return true
	}
	if m := cmdReFocusMinutes.FindStringSubmatch(compact); m != nil {
		n, err := strconv.Atoi(m[1])
		if err == nil && n > 0 {
			out.Kind = "focus"
			out.FocusActive = true
			out.Minutes = n
			return true
		}
	}
	return false
}

func cmdMatchNudge(raw string, out *Command) bool {
	s := strings.TrimSpace(raw)
	for _, p := range []string{"请帮我", "帮我", "麻烦", "请"} {
		if strings.HasPrefix(s, p) {
			s = strings.TrimSpace(strings.TrimPrefix(s, p))
			break
		}
	}
	if !strings.HasPrefix(s, "催") {
		return false
	}
	rest := strings.TrimPrefix(s, "催")
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "一下"))
	rest = strings.TrimSpace(strings.TrimPrefix(rest, "一催"))
	rest = strings.TrimLeft(rest, "，,：:、 ")

	nudgeText := cmdDefaultNudgeText
	// 支持「催一下水獭，把报告发了」中带逗号附加指令。
	if idx := strings.IndexAny(rest, "，,"); idx >= 0 {
		tail := strings.TrimLeft(strings.TrimSpace(rest[idx:]), "，, ")
		rest = strings.TrimSpace(rest[:idx])
		if tail != "" {
			nudgeText = tail
		}
	}

	subjectName := ""
	species := ""
	// 优先从 remainder 中提取明确的动物别名，避免「水獭的进度」之类尾巴污染 SubjectName。
	for _, a := range cmdAnimalAliases {
		if strings.Contains(rest, a.alias) {
			subjectName = a.alias
			species = a.species
			break
		}
	}
	if subjectName == "" {
		clean := strings.TrimSpace(rest)
		clean = strings.TrimSuffix(clean, "的进度")
		clean = strings.TrimSuffix(clean, "进度")
		clean = strings.TrimRight(clean, "吧啊呀。！! ")
		subjectName = clean
	}

	out.Kind = "nudge"
	out.SubjectName = subjectName
	out.Species = species
	out.Text = nudgeText
	return true
}

func parseSnoozeMinutes(token string) int {
	switch token {
	case "半小时":
		return 30
	case "一小时", "一个小时":
		return 60
	}
	if strings.HasSuffix(token, "小时") || strings.HasSuffix(token, "钟头") {
		numPart := strings.TrimSuffix(strings.TrimSuffix(token, "小时"), "钟头")
		numPart = strings.TrimSuffix(numPart, "个")
		if n, err := strconv.Atoi(numPart); err == nil && n > 0 {
			return n * 60
		}
		return 0
	}
	for _, suf := range []string{"分钟", "分", "min"} {
		token = strings.TrimSuffix(token, suf)
	}
	n, err := strconv.Atoi(token)
	if err != nil || n <= 0 {
		return 0
	}
	return n
}

func parseCnOrDigit(s string) int {
	if n, err := strconv.Atoi(s); err == nil {
		return n
	}
	m := map[string]int{
		"一": 1, "二": 2, "三": 3, "四": 4, "五": 5,
		"六": 6, "七": 7, "八": 8, "九": 9, "十": 10,
	}
	return m[s]
}
