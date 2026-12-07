package session

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/types"
)

// SessionStore 管理 JSONL 会话持久化和加载。
type SessionStore struct {
	mu         sync.Mutex
	baseDir    string // ~/.claude-go/projects/
	projectKey string // 项目目录 hash
	sessionID  string
	file       *os.File
	version    string
}

// NewSessionStore 创建新的会话存储。projectDir 是当前工作目录的绝对路径。
func NewSessionStore(projectDir string) (*SessionStore, error) {
	homeDir, err := os.UserHomeDir()
	if err != nil {
		return nil, fmt.Errorf("session: cannot get home dir: %w", err)
	}
	baseDir := filepath.Join(homeDir, ".claude-go", "projects")
	projectKey := hashDir(projectDir)
	storePath := filepath.Join(baseDir, projectKey)
	if err := os.MkdirAll(storePath, 0755); err != nil {
		return nil, fmt.Errorf("session: mkdir %s: %w", storePath, err)
	}

	sid := generateSessionID()
	return &SessionStore{
		baseDir:    baseDir,
		projectKey: projectKey,
		sessionID:  sid,
		version:    "claude-go/1.0",
	}, nil
}

// NewSessionStoreAt 在指定目录落盘 (不再按 projectDir 哈希分桶)。
//
// 团队成员的 transcript 必须跟着团队目录走: 部署里只有 teams 目录被挂回宿主,
// HOME/.claude-go/projects 留在容器内 —— 诊断侧按 team.json 的链接读不到。
// dir 为空返回错误, 由调用方决定"没有 transcript 就退回无链接", 而不是写进
// 当前目录制造一份散落文件。
func NewSessionStoreAt(dir string) (*SessionStore, error) {
	return NewSessionStoreAtID(dir, generateSessionID())
}

// NewSessionStoreAtID 与 NewSessionStoreAt 相同, 但使用调用方给定的会话 id。
//
// 为什么需要显式传 id: 团队执行层用**放置感知工厂** (worker.RuntimeFactory) 包了
// 一层 runtimeRunner, 它把任务交给内层 runtime 执行, 外层拿不到内层 runner 的
// SessionID()。团队必须先确定 id、经 ctx 下发, 才能保证 team.json 里的
// sessionId 与 members/<sid>.jsonl 的文件名是同一个值。
//
// id 会被拼进文件名, 因此只接受 [A-Za-z0-9_-] 且长度 8..128 —— ctx 里的值可能
// 来自上层调用方, 不做校验就是一个路径穿越面。
func NewSessionStoreAtID(dir, sessionID string) (*SessionStore, error) {
	dir = strings.TrimSpace(dir)
	sessionID = strings.TrimSpace(sessionID)
	if dir == "" {
		return nil, fmt.Errorf("session: transcript dir is empty")
	}
	if !validSessionID(sessionID) {
		return nil, fmt.Errorf("session: invalid transcript session id %q", sessionID)
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, fmt.Errorf("session: mkdir %s: %w", dir, err)
	}
	return &SessionStore{
		baseDir:   dir,
		sessionID: sessionID,
		version:   "claude-go/1.0",
	}, nil
}

// GenerateSessionID 返回一个新的会话 id (供团队层在创建 runner 之前发号)。
func GenerateSessionID() string { return generateSessionID() }

// validSessionID 限制会话 id 的字符集: 它最终是文件名的一部分。
func validSessionID(id string) bool {
	if n := len(id); n < 8 || n > 128 {
		return false
	}
	for _, r := range id {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9', r == '-', r == '_':
		default:
			return false
		}
	}
	return true
}

// SessionID 返回本次会话的 ID。
func (s *SessionStore) SessionID() string { return s.sessionID }

// AppendEntry 追加一条记录到 JSONL 文件。
func (s *SessionStore) AppendEntry(entry TranscriptEntry) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.file == nil {
		path := s.sessionPath(s.sessionID)
		f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0644)
		if err != nil {
			return fmt.Errorf("session: open %s: %w", path, err)
		}
		s.file = f
	}

	entry.SessionID = s.sessionID
	entry.Version = s.version
	// 每条新写入都带 schema 版本: 诊断侧靠「有没有这个字段」区分旧版 transcript
	// 与「新版但这一维确实没有事件」。
	entry.Schema = transcriptSchema
	if entry.Timestamp == "" {
		entry.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}

	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(s.file, "%s\n", data)
	return err
}

// AppendUserMessage 便捷方法: 记录用户消息。
func (s *SessionStore) AppendUserMessage(msg types.Message, cwd, model string) {
	_ = s.AppendEntry(TranscriptEntry{
		Type:    "user",
		UUID:    msg.UUID,
		Message: &msg,
		Cwd:     cwd,
		Model:   model,
	})
}

// AppendAssistantMessage 便捷方法: 记录助手消息。
func (s *SessionStore) AppendAssistantMessage(msg types.Message) {
	_ = s.AppendEntry(TranscriptEntry{
		Type:    "assistant",
		UUID:    msg.UUID,
		Message: &msg,
		Model:   msg.Model,
	})
}

// AppendHookTrace 记录一条「做了事」的内置 hook 事件。
//
// 调用方负责过滤: 被跳过 (Skipped) 与 no_op 不应传进来。这里不重复判——
// 「做了什么算 notable」属于 hook 语义, 存储层只负责落盘。
func (s *SessionStore) AppendHookTrace(e HookTraceEntry) {
	if e.Name == "" {
		return
	}
	entry := e
	_ = s.AppendEntry(TranscriptEntry{Type: "hook", Hook: &entry})
}

// AppendToolResultMeta 记录一条工具结果的度量 (大小/是否截断)。
//
// 空结果直接丢弃: 0 字节既不能说明压缩, 也不值得占一行。
func (s *SessionStore) AppendToolResultMeta(e ToolResultEntry) {
	if e.Bytes <= 0 && !e.IsError {
		return
	}
	entry := e
	_ = s.AppendEntry(TranscriptEntry{Type: "tool_result", Tool: &entry})
}

// LoadSession 从 JSONL 文件加载会话。
func (s *SessionStore) LoadSession(sessionID string) ([]TranscriptEntry, error) {
	path := s.sessionPath(sessionID)
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("session: load %s: %w", sessionID, err)
	}
	defer f.Close()

	var entries []TranscriptEntry
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 4*1024*1024), 4*1024*1024) // 4MB per line
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var entry TranscriptEntry
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			continue
		}
		entries = append(entries, entry)
	}
	return entries, scanner.Err()
}

// ResumeSession 加载并恢复一个已有会话。返回消息列表。
func (s *SessionStore) ResumeSession(sessionID string) ([]types.Message, error) {
	entries, err := s.LoadSession(sessionID)
	if err != nil {
		return nil, err
	}

	s.mu.Lock()
	s.sessionID = sessionID
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
	s.mu.Unlock()

	return BuildMessageChain(entries), nil
}

// BuildMessageChain 从 TranscriptEntry 列表构建消息链。
func BuildMessageChain(entries []TranscriptEntry) []types.Message {
	var msgs []types.Message
	for _, e := range entries {
		if (e.Type == "user" || e.Type == "assistant") && e.Message != nil {
			msgs = append(msgs, *e.Message)
		}
	}
	return msgs
}

// ListSessions 列出项目的所有会话。
func (s *SessionStore) ListSessions() ([]SessionMeta, error) {
	dir := filepath.Join(s.baseDir, s.projectKey)
	dirEntries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}

	var metas []SessionMeta
	for _, de := range dirEntries {
		if de.IsDir() || !strings.HasSuffix(de.Name(), ".jsonl") {
			continue
		}
		sid := strings.TrimSuffix(de.Name(), ".jsonl")
		info, _ := de.Info()
		meta := SessionMeta{SessionID: sid}
		if info != nil {
			meta.LastActive = info.ModTime()
		}

		entries, err := s.LoadSession(sid)
		if err != nil || len(entries) == 0 {
			continue
		}
		// 只数消息条目: hook/tool_result 是观测记录 (schema>=2), 不是对话消息,
		// 计进 MessageCount 会让会话列表的数字凭空变大。
		for _, e := range entries {
			if e.Type == "user" || e.Type == "assistant" {
				meta.MessageCount++
			}
		}
		meta.CreatedAt, _ = time.Parse(time.RFC3339, entries[0].Timestamp)
		for _, e := range entries {
			if e.Type == "user" && e.Message != nil {
				for _, cb := range e.Message.Content {
					if cb.Type == types.ContentBlockText && cb.Text != "" {
						meta.FirstPrompt = cb.Text
						if len(meta.FirstPrompt) > 100 {
							meta.FirstPrompt = meta.FirstPrompt[:100] + "..."
						}
						break
					}
				}
				break
			}
		}
		if len(entries) > 0 {
			meta.Model = entries[0].Model
		}
		metas = append(metas, meta)
	}

	sort.Slice(metas, func(i, j int) bool {
		return metas[i].LastActive.After(metas[j].LastActive)
	})
	return metas, nil
}

// MostRecentSessionID 返回最近活跃的 session ID。
func (s *SessionStore) MostRecentSessionID() (string, error) {
	metas, err := s.ListSessions()
	if err != nil || len(metas) == 0 {
		return "", fmt.Errorf("no sessions found")
	}
	return metas[0].SessionID, nil
}

// Close 关闭文件句柄。
func (s *SessionStore) Close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		s.file.Close()
		s.file = nil
	}
}

// sessionPath 拼出会话 JSONL 的落盘路径: <baseDir>/<projectKey>/<sid>.jsonl；
// NewSessionStoreAt 建的存储没有 projectKey，直接落在 baseDir 下。
func (s *SessionStore) sessionPath(sid string) string {
	if s.projectKey == "" {
		return filepath.Join(s.baseDir, sid+".jsonl")
	}
	return filepath.Join(s.baseDir, s.projectKey, sid+".jsonl")
}

// hashDir 把目录路径哈希成 16 位十六进制串, 用作会话目录的稳定短名 (避免路径分隔符/长度问题)。
func hashDir(dir string) string {
	h := sha256.Sum256([]byte(dir))
	return hex.EncodeToString(h[:8])
}
