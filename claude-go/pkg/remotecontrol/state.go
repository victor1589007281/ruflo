package remotecontrol

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
)

const (
	wp2NDJSONScanChunk = 64 * 1024
)

var _ Store = (*StateStore)(nil)

// StateStore 是单会话持久化实现：state.json / runner.json 原子替换，NDJSON 追加落盘。
type StateStore struct {
	mu sync.Mutex

	dir        string
	sessionID  string
	statePath  string
	ndjsonPath string
	tokenPath  string
	runnerPath string
	lockPath   string
}

// NewStateStore 创建（必要时建立目录与修复 NDJSON 半行尾部）单会话持久化 Store。
func NewStateStore(dir, sessionID string) (*StateStore, error) {
	if strings.TrimSpace(dir) == "" {
		return nil, fmt.Errorf("remotecontrol: state dir must not be empty")
	}
	if err := wp2StateValidateSessionID(sessionID); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("remotecontrol: mkdir state dir: %w", err)
	}
	// 尽力收紧目录权限，极端文件系统不支持 chmod 时不致命。
	_ = os.Chmod(dir, 0o700)

	prefix := filepath.Join(dir, sessionID)
	s := &StateStore{
		dir:        dir,
		sessionID:  sessionID,
		statePath:  prefix + ".state.json",
		ndjsonPath: prefix + ".ndjson",
		tokenPath:  prefix + ".bridge.token",
		runnerPath: prefix + ".runner.json",
		lockPath:   prefix + ".lock",
	}
	if err := s.repairNDJSONTail(); err != nil {
		return nil, err
	}
	return s, nil
}

func wp2StateValidateSessionID(sessionID string) error {
	if sessionID == "" || strings.TrimSpace(sessionID) == "" {
		return fmt.Errorf("remotecontrol: sessionID must not be empty")
	}
	if strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") || strings.ContainsRune(sessionID, 0) {
		return fmt.Errorf("remotecontrol: invalid sessionID %q", sessionID)
	}
	return nil
}

func (s *StateStore) Dir() string       { return s.dir }
func (s *StateStore) SessionID() string { return s.sessionID }
func (s *StateStore) LockPath() string  { return s.lockPath }
func (s *StateStore) BridgeTokenPath() string {
	return s.tokenPath
}
func (s *StateStore) StatePath() string      { return s.statePath }
func (s *StateStore) RunnerMetaPath() string { return s.runnerPath }

// Load 读取 state.json；不存在返回 (nil, nil)。
func (s *StateStore) Load() (*PersistedState, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loadLocked()
}

// loadLocked 不加锁读取 state.json；调用方须持有 s.mu（或无并发访问）。
func (s *StateStore) loadLocked() (*PersistedState, error) {
	b, err := os.ReadFile(s.statePath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var st PersistedState
	if err := json.Unmarshal(b, &st); err != nil {
		return nil, fmt.Errorf("remotecontrol: parse state.json: %w", err)
	}
	sanitizePersistedBudgets(&st)
	return &st, nil
}

// sanitizeBudgetForPersisted 归一历史落盘预算（旧平铺越界值→unlimited、schema/source 补齐），
// 绝不用于 HTTP/API 显式入参的严格校验路径。
func sanitizeBudgetForPersisted(c *budget.Contract) *budget.Contract {
	if c == nil {
		return nil
	}
	s := budget.SanitizeLegacyContract(c)
	if nb, err := budget.NormalizeAndValidate(s); err == nil {
		return nb
	}
	return s
}

// sanitizePersistedBudgets 对 state.json 内所有历史预算字段做兼容归一。
func sanitizePersistedBudgets(st *PersistedState) {
	if st == nil {
		return
	}
	st.Config.Budget = sanitizeBudgetForPersisted(st.Config.Budget)
	if st.PendingConfig != nil {
		st.PendingConfig.Budget = sanitizeBudgetForPersisted(st.PendingConfig.Budget)
	}
	for i := range st.Outbox {
		st.Outbox[i].Budget = sanitizeBudgetForPersisted(st.Outbox[i].Budget)
	}
	if st.Turn != nil {
		st.Turn.Budget = sanitizeBudgetForPersisted(st.Turn.Budget)
	}
	if st.LastTermination != nil {
		st.LastTermination.Budget = sanitizeBudgetForPersisted(st.LastTermination.Budget)
	}
}

// Save 原子写入 state.json。
func (s *StateStore) Save(st *PersistedState) error {
	if st == nil {
		return fmt.Errorf("remotecontrol: cannot save nil state")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.saveLocked(st)
}

func (s *StateStore) saveLocked(st *PersistedState) error {
	b, err := json.Marshal(st)
	if err != nil {
		return err
	}
	return wp2StateWriteFileAtomic(s.statePath, b)
}

func wp2StateNormalizePersisted(st *PersistedState, sessionID string) {
	sanitizePersistedBudgets(st)
	if st.Version == 0 {
		st.Version = StateVersion
	}
	if st.RCContractVersion < RCContractVersion {
		st.RCContractVersion = RCContractVersion
	}
	if st.SessionID == "" {
		st.SessionID = sessionID
	}
	if st.Pending == nil {
		st.Pending = []PendingItem{}
	}
	if st.PendingQuestions == nil {
		st.PendingQuestions = []PendingItem{}
	}
	if st.Outbox == nil {
		st.Outbox = []OutboxItem{}
	}
	if st.AllowRules == nil {
		st.AllowRules = []AllowRule{}
	}
	if st.TurnKeys == nil {
		st.TurnKeys = map[string]TurnKeyRecord{}
	}
	if st.Contract.Kinds == nil {
		st.Contract.Kinds = map[string]int{}
	}
}

// Update 在互斥锁内执行 Load→fn→Save，返回深拷贝。不可重入。
func (s *StateStore) Update(fn func(*PersistedState)) (*PersistedState, error) {
	if fn == nil {
		return nil, fmt.Errorf("remotecontrol: Store.Update fn must not be nil")
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	st, err := s.loadLocked()
	if err != nil {
		return nil, err
	}
	if st == nil {
		st = DefaultPersistedState(s.sessionID)
	}
	wp2StateNormalizePersisted(st, s.sessionID)
	fn(st)
	wp2StateNormalizePersisted(st, s.sessionID)
	if err := s.saveLocked(st); err != nil {
		return nil, err
	}
	return ClonePersistedState(st), nil
}

// AppendNDJSON 追加一条普通帧的 NDJSON 行；合成帧直接忽略。
func (s *StateStore) AppendNDJSON(f Frame) error {
	if f.IsSynthetic() || f.Seq == 0 {
		return nil
	}
	line, err := f.NDJSONLine()
	if err != nil {
		return err
	}
	if len(line) == 0 {
		return nil
	}
	if line[len(line)-1] != '\n' {
		line = append(line, '\n')
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	fh, err := os.OpenFile(s.ndjsonPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_ = fh.Chmod(0o600)
	werr := wp2StateWriteAll(fh, line)
	cerr := fh.Close()
	if werr != nil {
		return werr
	}
	return cerr
}

// ReadNDJSONTail 读取末尾最多 maxBytes 内的可解析帧，损坏行（含尾部半行）计入 discardedLines。
func (s *StateStore) ReadNDJSONTail(maxBytes int64) ([]Frame, int, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxDiskTailBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	out := make([]Frame, 0)
	fh, err := os.Open(s.ndjsonPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return out, 0, nil
		}
		return nil, 0, err
	}
	defer fh.Close()

	fi, err := fh.Stat()
	if err != nil {
		return nil, 0, err
	}
	size := fi.Size()
	if size == 0 {
		return out, 0, nil
	}
	start := int64(0)
	if size > maxBytes {
		start = size - maxBytes
	}
	if _, err := fh.Seek(start, io.SeekStart); err != nil {
		return nil, 0, err
	}
	raw, err := io.ReadAll(io.LimitReader(fh, size-start))
	if err != nil {
		return nil, 0, err
	}

	discarded := 0
	lines := bytes.Split(raw, []byte{'\n'})
	for i, line := range lines {
		if i == 0 && start > 0 {
			// 窗口起点落在行中间时跳过第一段不完整行（窗口裁剪不算损坏）。
			if len(lines) == 1 && len(bytes.TrimSpace(line)) > 0 {
				discarded++
			}
			continue
		}
		if i == len(lines)-1 && len(line) == 0 {
			continue
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			continue
		}
		f, perr := ParseNDJSONLine(trimmed)
		if perr != nil {
			discarded++
			continue
		}
		out = append(out, f)
	}
	return out, discarded, nil
}

// TruncateNDJSONIfNeeded 超过 maxBytes 时原子重写，仅保留 Seq >= keepSeq 的完整有效行。
func (s *StateStore) TruncateNDJSONIfNeeded(maxBytes int64, keepSeq uint64) (bool, error) {
	if maxBytes <= 0 {
		maxBytes = DefaultNDJSONRotateBytes
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	fh, err := os.Open(s.ndjsonPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	fi, err := fh.Stat()
	if err != nil {
		fh.Close()
		return false, err
	}
	if fi.Size() <= maxBytes {
		fh.Close()
		return false, nil
	}
	if _, err := fh.Seek(0, io.SeekStart); err != nil {
		fh.Close()
		return false, err
	}
	raw, err := io.ReadAll(io.LimitReader(fh, fi.Size()))
	fh.Close()
	if err != nil {
		return false, err
	}

	completeLines := len(bytes.Split(raw, []byte{'\n'}))
	if len(raw) == 0 || raw[len(raw)-1] != '\n' {
		completeLines--
	}
	lines := bytes.Split(raw, []byte{'\n'})
	var kept bytes.Buffer
	for i := 0; i < completeLines && i < len(lines); i++ {
		trimmed := bytes.TrimSpace(lines[i])
		if len(trimmed) == 0 {
			continue
		}
		f, perr := ParseNDJSONLine(trimmed)
		if perr != nil || f.Seq < keepSeq {
			continue
		}
		kept.Write(trimmed)
		kept.WriteByte('\n')
	}
	if err := wp2StateWriteFileAtomic(s.ndjsonPath, kept.Bytes()); err != nil {
		return false, err
	}
	return true, nil
}

// repairNDJSONTail 启动半行/损坏尾修复（可重复调用，已修复文件为 no-op）。
func (s *StateStore) repairNDJSONTail() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	fh, err := os.OpenFile(s.ndjsonPath, os.O_RDWR, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer fh.Close()
	_ = fh.Chmod(0o600)

	fi, err := fh.Stat()
	if err != nil {
		return err
	}
	if fi.Size() == 0 {
		return nil
	}

	reader := bufio.NewReaderSize(fh, wp2NDJSONScanChunk)
	var offset, validEnd int64
	discarded := 0
	for {
		line, rerr := reader.ReadBytes('\n')
		if len(line) > 0 {
			offset += int64(len(line))
			complete := line[len(line)-1] == '\n'
			trimmed := bytes.TrimSpace(line)
			switch {
			case complete && len(trimmed) == 0:
				if discarded == 0 {
					validEnd = offset
				}
			case complete:
				if _, perr := ParseNDJSONLine(trimmed); perr == nil {
					validEnd = offset
					discarded = 0
				} else {
					discarded++
				}
			default:
				// 末尾未以换行结束：无论 JSON 是否恰好完整，都按半行残片截掉。
				discarded++
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) {
				break
			}
			return rerr
		}
	}

	if discarded == 0 || validEnd >= offset {
		return nil
	}
	if err := fh.Truncate(validEnd); err != nil {
		return err
	}
	if err := fh.Sync(); err != nil {
		return err
	}
	if discarded < 1 {
		discarded = 1
	}

	st, err := s.loadLocked()
	if err != nil {
		return err
	}
	if st == nil {
		st = DefaultPersistedState(s.sessionID)
	}
	wp2StateNormalizePersisted(st, s.sessionID)
	st.Contract.DiscardedTail += discarded
	return s.saveLocked(st)
}

// BridgeToken 读取或首次创建 32 字节随机 hex（64 字符）桥令牌，0600 持久保留。
func (s *StateStore) BridgeToken() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	if tok, ok := s.readTokenLocked(); ok {
		return tok, nil
	}
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	tok := hex.EncodeToString(raw[:])
	for attempt := 0; attempt < 20; attempt++ {
		fh, err := os.OpenFile(s.tokenPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				// 另一实例正在写入：等待已有文件出现非空内容后复用，绝不覆盖。
				time.Sleep(2 * time.Millisecond)
				if existing, ok := s.readTokenLocked(); ok {
					return existing, nil
				}
				continue
			}
			return "", err
		}
		werr := wp2StateWriteAll(fh, []byte(tok))
		cerr := fh.Close()
		if werr != nil {
			return "", werr
		}
		if cerr != nil {
			return "", cerr
		}
		_ = os.Chmod(s.tokenPath, 0o600)
		return tok, nil
	}
	if existing, ok := s.readTokenLocked(); ok {
		return existing, nil
	}
	return "", fmt.Errorf("remotecontrol: bridge token file unavailable")
}

func (s *StateStore) readTokenLocked() (string, bool) {
	b, err := os.ReadFile(s.tokenPath)
	if err != nil {
		return "", false
	}
	tok := strings.TrimSpace(string(b))
	if tok == "" {
		return "", false
	}
	_ = os.Chmod(s.tokenPath, 0o600)
	return tok, true
}

func (s *StateStore) RunnerMeta() (*RunnerMeta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()

	b, err := os.ReadFile(s.runnerPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	var m RunnerMeta
	if err := json.Unmarshal(b, &m); err != nil {
		return nil, fmt.Errorf("remotecontrol: parse runner.json: %w", err)
	}
	return &m, nil
}

func (s *StateStore) SaveRunnerMeta(m *RunnerMeta) error {
	if m == nil {
		return fmt.Errorf("remotecontrol: runner meta must not be nil")
	}
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return wp2StateWriteFileAtomic(s.runnerPath, b)
}

func (s *StateStore) DeleteRunnerMeta() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	err := os.Remove(s.runnerPath)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func wp2StateWriteAll(w io.Writer, data []byte) error {
	for len(data) > 0 {
		n, err := w.Write(data)
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
		data = data[n:]
	}
	return nil
}

func wp2StateWriteFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, fmt.Sprintf(".tmp-%d-", os.Getpid()))
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	abort := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpPath)
	}

	if err := tmp.Chmod(0o600); err != nil {
		abort()
		return err
	}
	if err := wp2StateWriteAll(tmp, data); err != nil {
		abort()
		return err
	}
	if err := tmp.Sync(); err != nil {
		abort()
		return err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		_ = os.Remove(tmpPath)
		return err
	}
	if d, err := os.Open(dir); err == nil {
		_ = d.Sync()
		_ = d.Close()
	}
	return nil
}
