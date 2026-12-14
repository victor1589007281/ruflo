package edg

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// protectedSegments 是不允许作为终止写目标的路径片段。
//
// 写节点的目标由模型在提交计划时决定, 执行前只做路径校验; 虽然有 pre-image
// 回滚兜底, 但恢复失败仍可能留下半成品。所以宁可拒得宽一点: 版本库元数据、
// 凭据目录、系统目录一律不碰。
var protectedSegments = []string{
	".git",
	".ssh",
	".aws",
	".gnupg",
	".kube",
	"/etc",
	"/proc",
	"/sys",
	"/dev",
}

// CheckWritePath 校验终止写目标：词法路径与解析 symlink 后的真实路径都必须
// 落在工作区内。否则工作区里的 out -> /etc/passwd 会绕过纯 filepath.Rel。
func CheckWritePath(abs, cwd string) error {
	if err := checkWritePathLexical(abs, cwd); err != nil {
		return err
	}
	realCwd, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return fmt.Errorf("终止写工作区真实路径解析失败: %w", err)
	}
	// Write/StrReplace 的父目录必须已经存在；这也是解析最终文件之前可依赖的锚点。
	realParent, err := filepath.EvalSymlinks(filepath.Dir(abs))
	if err != nil {
		return fmt.Errorf("终止写父目录真实路径解析失败: %w", err)
	}
	resolved := filepath.Join(realParent, filepath.Base(abs))
	if _, err := os.Lstat(abs); err == nil {
		resolved, err = filepath.EvalSymlinks(abs)
		if err != nil {
			return fmt.Errorf("终止写目标真实路径解析失败: %w", err)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("终止写目标检查失败: %w", err)
	}
	if err := checkWritePathLexical(resolved, realCwd); err != nil {
		return fmt.Errorf("终止写 symlink 目标越界: %w", err)
	}
	return nil
}

func checkWritePathLexical(abs, cwd string) error {
	abs = filepath.Clean(abs)
	cwd = filepath.Clean(cwd)
	if !filepath.IsAbs(abs) {
		return fmt.Errorf("终止写路径必须是绝对路径或相对工作区解析后的路径: %s", abs)
	}
	rel, err := filepath.Rel(cwd, abs)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("终止写路径 %s 不在工作区 %s 内", abs, cwd)
	}
	if rel == "." {
		return fmt.Errorf("终止写目标不能是工作区目录本身")
	}
	lower := strings.ToLower(filepath.ToSlash(abs))
	for _, seg := range protectedSegments {
		if strings.HasPrefix(seg, "/") {
			if strings.HasPrefix(lower, seg+"/") || lower == seg {
				return fmt.Errorf("终止写路径 %s 命中受保护目录 %s", abs, seg)
			}
			continue
		}
		for _, part := range strings.Split(lower, "/") {
			if part == seg {
				return fmt.Errorf("终止写路径 %s 命中受保护目录 %s", abs, seg)
			}
		}
	}
	return nil
}

// WritePathFromArgs 从结构化写工具的参数里取目标路径 (Write: path, StrReplace: path)。
func WritePathFromArgs(raw []byte, cwd string) (string, error) {
	var args struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal(raw, &args); err != nil {
		return "", fmt.Errorf("终止写参数解析失败: %w", err)
	}
	p := strings.TrimSpace(args.Path)
	if p == "" {
		p = strings.TrimSpace(args.FilePath)
	}
	if p == "" {
		return "", fmt.Errorf("终止写缺少 path")
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(cwd, p)
	}
	p = filepath.Clean(p)
	if err := CheckWritePath(p, cwd); err != nil {
		return "", err
	}
	// 返回解析 symlink 后的真实路径: pre-image 与回滚都必须作用在实际被写的
	// 文件上。否则目标是 symlink 时, 备份记的是链接内容, 回滚却会把链接本身
	// 替换成普通文件。
	real, err := resolveRealPath(p)
	if err != nil {
		return "", fmt.Errorf("终止写真实路径解析失败: %w", err)
	}
	return real, nil
}

// resolveRealPath 解析文件的真实路径; 文件尚不存在时解析父目录再拼回文件名。
func resolveRealPath(p string) (string, error) {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	parent, err := filepath.EvalSymlinks(filepath.Dir(p))
	if err != nil {
		return "", err
	}
	return filepath.Join(parent, filepath.Base(p)), nil
}

// PreImage 是终止写执行前的现场快照。文件不存在时 Exists=false, 只有一个
// sha256 缺失的占位 —— 这不影响安全判定, 但审计里必须能区分"新建"与"覆盖"。
type PreImage struct {
	Path     string `json:"path"`
	Exists   bool   `json:"exists"`
	Size     int64  `json:"size,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
	Backup   string `json:"backup,omitempty"`
	Mode     uint32 `json:"mode,omitempty"`
	Captured string `json:"captured_at"`
}

const (
	defaultPreImageMaxBytes   int64 = 32 << 20  // 单文件 32 MiB
	defaultPreImageQuotaBytes int64 = 256 << 20 // 全部临时备份 256 MiB
	preImageTTL                     = 24 * time.Hour
)

func preImageLimit(env string, fallback int64) int64 {
	if raw := strings.TrimSpace(os.Getenv(env)); raw != "" {
		if n, err := strconv.ParseInt(raw, 10, 64); err == nil && n > 0 {
			return n
		}
	}
	return fallback
}

// cleanPreImageBackups 只碰本功能专有前缀的临时目录。返回仍保留备份的总大小。
func cleanPreImageBackups() int64 {
	entries, err := os.ReadDir(os.TempDir())
	if err != nil {
		return 0
	}
	var total int64
	now := time.Now()
	for _, ent := range entries {
		if !ent.IsDir() || !strings.HasPrefix(ent.Name(), "claude-go-edg-backup-") {
			continue
		}
		p := filepath.Join(os.TempDir(), ent.Name())
		info, err := ent.Info()
		if err != nil {
			continue
		}
		if now.Sub(info.ModTime()) > preImageTTL {
			_ = os.RemoveAll(p)
			continue
		}
		_ = filepath.Walk(p, func(_ string, fi os.FileInfo, err error) error {
			if err == nil && fi.Mode().IsRegular() {
				total += fi.Size()
			}
			return nil
		})
	}
	return total
}

// CapturePreImage 在写入前记录目标文件的哈希与备份。
//
// 备份目录刻意放在系统临时目录而不是工作区: 把备份写进工作区会改变被审计的
// 世界本身 (模型下次 Read 会看到多出来的文件), 也容易被误提交。
func CapturePreImage(path string) (*PreImage, error) {
	pi := &PreImage{Path: path, Captured: time.Now().UTC().Format(time.RFC3339Nano)}
	st, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return pi, nil
		}
		return nil, fmt.Errorf("终止写 pre-image stat 失败: %w", err)
	}
	if st.IsDir() {
		return nil, fmt.Errorf("终止写目标是目录: %s", path)
	}
	pi.Exists = true
	pi.Size = st.Size()
	pi.Mode = uint32(st.Mode().Perm())
	if max := preImageLimit("CLAUDE_GO_EDG_PREIMAGE_MAX_BYTES", defaultPreImageMaxBytes); st.Size() > max {
		return nil, fmt.Errorf("终止写 pre-image 超过单文件上限: %d > %d bytes", st.Size(), max)
	}
	if used := cleanPreImageBackups(); used+st.Size() > preImageLimit("CLAUDE_GO_EDG_PREIMAGE_QUOTA_BYTES", defaultPreImageQuotaBytes) {
		return nil, fmt.Errorf("终止写 pre-image 总配额不足: 已用 %d, 新增 %d bytes", used, st.Size())
	}

	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("终止写 pre-image 打开失败: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return nil, fmt.Errorf("终止写 pre-image 读取失败: %w", err)
	}
	pi.SHA256 = hex.EncodeToString(h.Sum(nil))

	dir, err := os.MkdirTemp("", "claude-go-edg-backup-")
	if err != nil {
		return nil, fmt.Errorf("终止写 pre-image 备份目录创建失败: %w", err)
	}
	backup := filepath.Join(dir, filepath.Base(path))
	if err := copyFile(path, backup, st.Mode().Perm()); err != nil {
		return nil, fmt.Errorf("终止写 pre-image 备份失败: %w", err)
	}
	pi.Backup = backup
	return pi, nil
}

// RestorePreImage 把目标恢复到写前状态。
//
// 覆盖写: 先校验备份完整性, 再写到同目录临时文件并 rename —— 半途失败不会留下
// 被截断的目标文件。新建写: 删除目标 (文件本来就不存在)。
func RestorePreImage(pi *PreImage) error {
	if pi == nil {
		return nil
	}
	if !pi.Exists {
		if err := os.Remove(pi.Path); err != nil {
			if os.IsNotExist(err) {
				return nil // 写根本没有落盘, 无需恢复
			}
			return fmt.Errorf("删除新建文件失败: %w", err)
		}
		return nil
	}
	if pi.Backup == "" {
		return fmt.Errorf("缺少写前备份, 无法恢复")
	}
	backupSum, err := fileSHA256(pi.Backup)
	if err != nil {
		return fmt.Errorf("读取写前备份失败: %w", err)
	}
	if pi.SHA256 != "" && backupSum != pi.SHA256 {
		return fmt.Errorf("写前备份校验失败: sha256=%s, 期望=%s", backupSum, pi.SHA256)
	}

	dir := filepath.Dir(pi.Path)
	tmp, err := os.CreateTemp(dir, ".edg-restore-*")
	if err != nil {
		return fmt.Errorf("恢复临时文件创建失败: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		tmp.Close()
		_ = os.Remove(tmpName)
	}
	in, err := os.Open(pi.Backup)
	if err != nil {
		cleanup()
		return fmt.Errorf("打开写前备份失败: %w", err)
	}
	if _, err := io.Copy(tmp, in); err != nil {
		in.Close()
		cleanup()
		return fmt.Errorf("写回备份内容失败: %w", err)
	}
	in.Close()
	if err := tmp.Chmod(os.FileMode(pi.Mode)); err != nil {
		cleanup()
		return fmt.Errorf("恢复文件权限失败: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("恢复文件落盘失败: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("恢复文件关闭失败: %w", err)
	}
	if sum, err := fileSHA256(tmpName); err != nil || sum != backupSum {
		_ = os.Remove(tmpName)
		if err != nil {
			return fmt.Errorf("恢复临时文件校验失败: %w", err)
		}
		return fmt.Errorf("恢复临时文件校验失败: sha256=%s, 期望=%s", sum, backupSum)
	}
	if err := os.Rename(tmpName, pi.Path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("恢复文件替换失败: %w", err)
	}
	return nil
}

func fileSHA256(path string) (string, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// cleanupPreImageBackup 在写入已提交或已恢复后释放临时备份。目录只在本功能
// 专有前缀下删除, 且 os.Remove 只在目录为空时成功 —— 不会误删其它内容。
func cleanupPreImageBackup(pi *PreImage) {
	if pi == nil || pi.Backup == "" {
		return
	}
	_ = os.Remove(pi.Backup)
	dir := filepath.Dir(pi.Backup)
	if strings.HasPrefix(filepath.Base(dir), "claude-go-edg-backup-") {
		_ = os.Remove(dir)
	}
}

func copyFile(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
