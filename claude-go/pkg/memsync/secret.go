package memsync

import (
	"regexp"
	"strings"
)

// 密钥/凭证模式。设计稿 §10.1、§11：先脱敏再导入，命中即隔离。
// 只报告命中的模式名与文件路径，绝不回显命中的内容。
var secretPatterns = []struct {
	name string
	re   *regexp.Regexp
}{
	{"openai-key", regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`)},
	{"github-token", regexp.MustCompile(`\bghp_[A-Za-z0-9]{20,}\b`)},
	{"aws-access-key", regexp.MustCompile(`\bAKIA[0-9A-Z]{16}\b`)},
	{"private-key", regexp.MustCompile(`-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----`)},
}

// assignedSecretRe 匹配 “key = value” 形态的凭证赋值，value 至少 20 字符。
var assignedSecretRe = regexp.MustCompile(`(?i)(api[_-]?key|access[_-]?token|auth[_-]?token|secret|password|passwd|credential)\s*[:=]\s*["']?([A-Za-z0-9_\-\.\/+=]{20,})`)

// secretPlaceholders 是文档里常见的示例值，不应把整条记忆隔离掉。
var secretPlaceholders = []string{
	"change", "example", "placeholder", "redacted", "your_", "your-",
	"xxx", "****", "<", ">", "todo", "dummy", "sample", "${", "$(", "{{",
	"process.env", "os.environ", "getenv", "env[",
}

// isIdentifierValue 判断赋值右侧是否只是变量名/占位标识（如 storyloom-xxx-secret），
// 而不是真实凭证。真实 token 几乎不会同时满足“无数字 + 含连字符 + 以 secret 类词结尾”。
func isIdentifierValue(val string) bool {
	if strings.ContainsAny(val, "0123456789") {
		return false
	}
	if !strings.Contains(val, "-") {
		return false
	}
	for _, suffix := range []string{"secret", "token", "password", "passwd", "key", "name", "var", "id"} {
		if strings.HasSuffix(val, suffix) {
			return true
		}
	}
	return false
}

// ScanSecrets 返回命中的模式名（可能重复），不返回密钥内容。
func ScanSecrets(text string) []string {
	if text == "" {
		return nil
	}
	var hits []string
	for _, p := range secretPatterns {
		if p.re.MatchString(text) {
			hits = append(hits, p.name)
		}
	}
	if hasAssignedSecret(text) {
		hits = append(hits, "assigned-secret")
	}
	if hasLongToken(text) {
		hits = append(hits, "long-token")
	}
	return hits
}

func hasAssignedSecret(text string) bool {
	for _, m := range assignedSecretRe.FindAllStringSubmatch(text, -1) {
		if len(m) < 3 {
			continue
		}
		val := strings.ToLower(m[2])
		placeholder := false
		for _, p := range secretPlaceholders {
			if strings.Contains(val, p) {
				placeholder = true
				break
			}
		}
		if !placeholder && !isIdentifierValue(val) {
			return true
		}
	}
	return false
}

// HasSecret 是 ScanSecrets 的布尔封装。
func HasSecret(text string) bool {
	return len(ScanSecrets(text)) > 0
}

// hasLongToken 识别 40+ 字符、字母数字混合且含数字的不透明 token。
// 排除普通单词与明显路径，降低误报。
func isHexOnly(s string) bool {
	for _, r := range s {
		switch {
		case r >= '0' && r <= '9':
		case r >= 'a' && r <= 'f':
		case r >= 'A' && r <= 'F':
		default:
			return false
		}
	}
	return true
}

func hasLongToken(text string) bool {
	for _, field := range strings.Fields(text) {
		tok := strings.Trim(field, " \t\r\n\"'`()[]{}<>,;:，。；：、")
		if len(tok) < 40 {
			continue
		}
		if strings.ContainsAny(tok, "/\\") {
			continue
		}
		// 连字符/下划线很多通常是 slug、文件名或环境变量名；内部 '=' 是赋值而非 token。
		if strings.Count(tok, "-") > 1 {
			continue
		}
		if eq := strings.IndexByte(tok, '='); eq >= 0 && eq != len(tok)-1 {
			continue
		}
		var letters, digits, other int
		for _, r := range tok {
			switch {
			case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z':
				letters++
			case r >= '0' && r <= '9':
				digits++
			case r == '_' || r == '-' || r == '+' || r == '=':
			default:
				other++
			}
		}
		// 纯十六进制通常是 commit/blob 哈希，不当作凭证，避免误伤锚点。
		if other == 0 && letters >= 8 && digits >= 4 && !isHexOnly(tok) {
			return true
		}
	}
	return false
}
