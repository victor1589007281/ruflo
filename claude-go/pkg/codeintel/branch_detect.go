// branch_detect.go — 直接读取 .git/HEAD 检测当前分支（不 fork git 子进程）。
//
// 支持三种形态：
//   - 普通仓库：<repo>/.git/HEAD
//   - worktree / submodule：<repo>/.git 是文本文件（"gitdir: <路径>"，相对路径相对 repo 根解析），
//     再到解析出的真实 gitdir 下读 HEAD（必要时回退 commondir）
//   - detached HEAD：HEAD 文件直接是 commit sha，取前 7 位短 sha
//
// 读取失败或格式异常一律回退 "main"。
package codeintel

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

func resolveGitHeadPath(repoPath string) (string, error) {
	gitPath := filepath.Join(repoPath, ".git")
	fi, err := os.Stat(gitPath)
	if err != nil {
		return "", err
	}
	if fi.IsDir() {
		return filepath.Join(gitPath, "HEAD"), nil
	}
	raw, err := os.ReadFile(gitPath)
	if err != nil {
		return "", err
	}
	gitdir := ""
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if len(line) >= len("gitdir:") && strings.EqualFold(line[:len("gitdir:")], "gitdir:") {
			gitdir = strings.TrimSpace(line[len("gitdir:"):])
			break
		}
	}
	if gitdir == "" {
		return "", fmt.Errorf(".git file missing gitdir pointer")
	}
	if !filepath.IsAbs(gitdir) {
		gitdir = filepath.Join(repoPath, gitdir)
	}
	headPath := filepath.Join(gitdir, "HEAD")
	if _, err := os.Stat(headPath); err == nil {
		return headPath, nil
	}
	// 兼容回退：gitdir 下无 HEAD 时尝试 commondir 指向的公共 gitdir
	if cdRaw, cdErr := os.ReadFile(filepath.Join(gitdir, "commondir")); cdErr == nil {
		commonDir := strings.TrimSpace(string(cdRaw))
		if !filepath.IsAbs(commonDir) {
			commonDir = filepath.Join(gitdir, commonDir)
		}
		if _, err2 := os.Stat(filepath.Join(commonDir, "HEAD")); err2 == nil {
			return filepath.Join(commonDir, "HEAD"), nil
		}
	}
	return "", fmt.Errorf("HEAD not found under gitdir %s", gitdir)
}

// detectSemanticBranch 返回语义索引用于 collection / pointID / payload 的分支名。
func detectSemanticBranch(repoPath string) string {
	headPath, err := resolveGitHeadPath(repoPath)
	if err != nil {
		return agentDBDefaultBranch
	}
	raw, err := os.ReadFile(headPath)
	if err != nil {
		return agentDBDefaultBranch
	}
	content := strings.TrimSpace(string(raw))
	if content == "" {
		return agentDBDefaultBranch
	}
	if strings.HasPrefix(content, "ref:") {
		ref := strings.TrimSpace(strings.TrimPrefix(content, "ref:"))
		if strings.HasPrefix(ref, "refs/heads/") {
			b := strings.TrimPrefix(ref, "refs/heads/")
			if b != "" {
				return b
			}
			return agentDBDefaultBranch
		}
		ref = strings.TrimPrefix(ref, "refs/")
		if ref != "" {
			return ref
		}
		return agentDBDefaultBranch
	}
	// detached HEAD：短 sha（git rev-parse --short 默认 7 位）
	if len(content) > 7 {
		return content[:7]
	}
	return content
}
