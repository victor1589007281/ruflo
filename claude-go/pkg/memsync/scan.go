package memsync

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// DefaultPattern 是设计稿 §10.1 / 附录 A 的记忆目录。
const DefaultPattern = "~/.claude/projects/*/memory/*.md"

// MemoryFile 是一条从磁盘加载的记忆。
type MemoryFile struct {
	Path        string
	Raw         string
	Body        string
	FrontMatter FrontMatter
	Name        string
	Description string
	Type        string
}

// ID 是稳定的记忆 id：mem_ + sha256(绝对路径) 前 16 位。
func (m *MemoryFile) ID() string {
	return StableID(m.Path)
}

// WriteID 是幂等写入键：路径 + 文件内容共同决定。
func (m *MemoryFile) WriteID() string {
	return DeriveWriteID(m.Path, m.Raw)
}

// StableID 由路径派生稳定 id。路径先转绝对路径，保证同一文件跨进程一致。
func StableID(path string) string {
	abs := canonicalPath(path)
	sum := sha256.Sum256([]byte(abs))
	return "mem_" + hex.EncodeToString(sum[:])[:16]
}

// DeriveWriteID 由路径 + 内容派生幂等键。
func DeriveWriteID(path, content string) string {
	abs := canonicalPath(path)
	h := sha256.New()
	h.Write([]byte(abs))
	h.Write([]byte{0})
	h.Write([]byte(content))
	return "wm_" + hex.EncodeToString(h.Sum(nil))[:32]
}

func canonicalPath(path string) string {
	p := path
	if strings.HasPrefix(p, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			p = filepath.Join(home, strings.TrimPrefix(p, "~/"))
		}
	}
	abs, err := filepath.Abs(p)
	if err != nil {
		return filepath.Clean(p)
	}
	return filepath.Clean(abs)
}

// ExpandPattern 展开 ~ 前缀（filepath.Glob 不处理 ~）。
func ExpandPattern(pattern string) string {
	if pattern == "~" {
		if home, err := os.UserHomeDir(); err == nil {
			return home
		}
		return pattern
	}
	if strings.HasPrefix(pattern, "~/") {
		if home, err := os.UserHomeDir(); err == nil {
			return filepath.Join(home, strings.TrimPrefix(pattern, "~/"))
		}
	}
	return pattern
}

// Discover 展开一个或多个 glob（逗号分隔由调用方拆好），去重排序。
// MEMORY.md 是索引文件而非记忆，显式排除。
func Discover(patterns []string) ([]string, error) {
	if len(patterns) == 0 {
		patterns = []string{DefaultPattern}
	}
	seen := map[string]bool{}
	var out []string
	for _, pattern := range patterns {
		pattern = strings.TrimSpace(pattern)
		if pattern == "" {
			continue
		}
		expanded := ExpandPattern(pattern)
		matches, err := filepath.Glob(expanded)
		if err != nil {
			return nil, fmt.Errorf("glob %q: %w", pattern, err)
		}
		for _, m := range matches {
			info, err := os.Stat(m)
			if err != nil || info.IsDir() {
				continue
			}
			if strings.EqualFold(filepath.Base(m), "MEMORY.md") {
				continue
			}
			abs := canonicalPath(m)
			if seen[abs] {
				continue
			}
			seen[abs] = true
			out = append(out, abs)
		}
	}
	sort.Strings(out)
	return out, nil
}

// Load 读取并解析一个记忆文件。
func Load(path string) (*MemoryFile, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	mf, err := newMemoryFile(path, string(raw))
	if err != nil {
		return nil, fmt.Errorf("parse %s: %w", path, err)
	}
	return mf, nil
}

// ParseMemory 解析内存中的内容（测试与导入复用）。
func ParseMemory(path, content string) (*MemoryFile, error) {
	return newMemoryFile(path, content)
}

// newMemoryFile 把文件内容解析成 MemoryFile。
//
// 没有 frontmatter 的纯 Markdown 是合法的记忆文件（历史文件里不少这样），
// 按整篇正文导入、name 回退到文件名。目录索引 MEMORY.md 在 Discover 阶段
// 就已排除，不会走到这里。只有"以 --- 开头却没有闭合行"才是坏文件：它的
// 正文会被文件头污染，不能静默当作正文收下。YAML 语法错误同样报错。
func newMemoryFile(path, content string) (*MemoryFile, error) {
	fm, body, err := Parse(content)
	if err != nil {
		if errors.Is(err, ErrUnterminatedFrontMatter) || !errors.Is(err, ErrNoFrontMatter) {
			return nil, err
		}
		fm, body = FrontMatter{}, content
	}
	mf := &MemoryFile{
		Path:        canonicalPath(path),
		Raw:         content,
		Body:        strings.TrimSpace(body),
		FrontMatter: fm,
		Name:        fm.String("name"),
		Description: fm.String("description"),
		Type:        fm.NestedString("metadata", "type"),
	}
	if mf.Type == "" {
		mf.Type = fm.String("type")
	}
	if mf.Name == "" {
		mf.Name = strings.TrimSuffix(filepath.Base(path), filepath.Ext(path))
	}
	return mf, nil
}
