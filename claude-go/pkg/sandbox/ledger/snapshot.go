package ledger

import (
	"strings"

	"github.com/anthropic/claude-go/pkg/sandbox"
)

type retireRequest struct {
	rec    sandbox.LedgerRecord
	detail string
}

type ledgerSnapshot struct {
	all       []sandbox.LedgerRecord
	byPod     map[string]int // ns + "\x00" + podName -> all 下标
	bySandbox map[string]int // sandboxID -> all 下标
}

func buildLedgerSnapshot(recs []sandbox.LedgerRecord) ledgerSnapshot {
	s := ledgerSnapshot{
		all:       make([]sandbox.LedgerRecord, len(recs)),
		byPod:     make(map[string]int, len(recs)),
		bySandbox: make(map[string]int, len(recs)),
	}
	copy(s.all, recs)
	for i := range s.all {
		r := &s.all[i]
		if r.PodName != "" {
			key := r.Namespace + "\x00" + r.PodName
			if prev, ok := s.byPod[key]; !ok || preferRecord(r, &s.all[prev]) {
				s.byPod[key] = i
			}
		}
		if r.SandboxID != "" {
			if prev, ok := s.bySandbox[r.SandboxID]; !ok || preferRecord(r, &s.all[prev]) {
				s.bySandbox[r.SandboxID] = i
			}
		}
	}
	return s
}

// preferRecord 决定同 pod/sandbox 多条记录中哪条更有代表性：优先非终态（保护 active），再看更大 epoch 与更晚创建时间。
func preferRecord(a, b *sandbox.LedgerRecord) bool {
	at := a.State == StateRetired || a.State == StateFailed
	bt := b.State == StateRetired || b.State == StateFailed
	if at != bt {
		return !at // 非终态优先
	}
	if a.Epoch != b.Epoch {
		return a.Epoch > b.Epoch
	}
	return a.CreatedAt.After(b.CreatedAt)
}

func (s ledgerSnapshot) matchK8s(ns, name, sandboxID string) *sandbox.LedgerRecord {
	if sandboxID != "" {
		if i, ok := s.bySandbox[sandboxID]; ok {
			return &s.all[i]
		}
	}
	if name != "" {
		if i, ok := s.byPod[ns+"\x00"+name]; ok {
			return &s.all[i]
		}
		if i, ok := s.byPod["\x00"+name]; ok {
			return &s.all[i]
		}
	}
	return nil
}

func (s ledgerSnapshot) matchDocker(c DockerContainer, labelKey string) *sandbox.LedgerRecord {
	if sid := c.Labels[labelKey+sandboxIDLabelSub]; sid != "" {
		if i, ok := s.bySandbox[sid]; ok {
			return &s.all[i]
		}
	}
	for _, name := range c.Names {
		name = strings.TrimPrefix(name, "/")
		if name == "" {
			continue
		}
		if i, ok := s.byPod["\x00"+name]; ok {
			return &s.all[i]
		}
	}
	return nil
}
