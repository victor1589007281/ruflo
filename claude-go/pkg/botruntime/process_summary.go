package botruntime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/anthropic/claude-go/pkg/botcontract"
)

// runProcessRecorder 以有界内存记录一轮 worker run 可观测到的过程信息（状态变化、注入补充、提交与终态）。
// 实现 sessionapi.RunObserver（OnInject），并通过可选 OnTurnProgress 接收 WebappExecutor 的轮询阶段通知；
// 不修改 RunObserver 接口本身。条目数与单条长度均有上限，绝不无限增长。
type runProcessRecorder struct {
	mu      sync.Mutex
	started time.Time
	source  string
	entries []string
	last    string
}

const (
	maxProcessRecordEntries = 30
	maxProcessEntryRunes    = 160
	maxProcessSummaryRunes  = 3000
)

func newRunProcessRecorder(source string) *runProcessRecorder {
	return &runProcessRecorder{started: time.Now(), source: strings.TrimSpace(source)}
}

func (p *runProcessRecorder) add(line string) {
	if p == nil {
		return
	}
	line = strings.TrimSpace(line)
	if line == "" {
		return
	}
	line = truncateRunes(line, maxProcessEntryRunes)
	p.mu.Lock()
	defer p.mu.Unlock()
	if line == p.last {
		return
	}
	if len(p.entries) >= maxProcessRecordEntries {
		// 保留最早 2 条上下文与最新一条轨迹，丢弃中间最旧过程点并标记省略数量。
		dropped := len(p.entries) - 3
		kept := append([]string{}, p.entries[:2]...)
		kept = append(kept, fmt.Sprintf("…（中间省略 %d 条过程点）", dropped))
		kept = append(kept, p.entries[len(p.entries)-1])
		p.entries = append(kept, line)
	} else {
		p.entries = append(p.entries, line)
	}
	p.last = line
}

func (p *runProcessRecorder) OnInject(text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	p.add("注入补充: " + strings.TrimSpace(text))
}

func (p *runProcessRecorder) OnTurnProgress(stage, detail string) {
	stage = strings.TrimSpace(stage)
	if detail = strings.TrimSpace(detail); detail != "" {
		p.add(stage + " · " + detail)
	} else if stage != "" {
		p.add(stage)
	}
}

func (p *runProcessRecorder) snapshot() (int64, []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	elapsed := time.Since(p.started).Milliseconds()
	out := append([]string(nil), p.entries...)
	return elapsed, out
}

// writeScheduledProcessReceipt 为定时任务 run 追加一条紧凑的过程摘要回执（每 run 最多一条）。
// 最终结果卡与最终回复仍由 ensureAutoResultReceipt 负责，二者互不覆盖；chat 回执不触发新模型回合。
func (r *Runtime) writeScheduledProcessReceipt(p workerTurnParams, rec *runProcessRecorder, reply string, runErr error) {
	if p.turnSource != "schedule" || rec == nil {
		return
	}
	defer func() { _ = recover() }()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	state := "unknown"
	errText := ""
	inTok, outTok := 0, 0
	if cur, err := r.st.GetRun(ctx, p.userID, p.runID); err == nil && cur != nil {
		state = string(cur.State)
		errText = strings.TrimSpace(cur.Error)
		inTok, outTok = cur.InputTokens, cur.OutputTokens
		if state == string(botcontract.RunStateCompleted) {
			state = "completed"
		}
	}
	if runErr != nil && errText == "" {
		errText = runErr.Error()
	}
	elapsed, entries := rec.snapshot()
	var b strings.Builder
	b.WriteString("🛠️ 定时任务执行过程摘要\n")
	fmt.Fprintf(&b, "会话：%s · 终态：%s · 耗时：%dms · tokens：in=%d out=%d\n", p.sessionID, state, elapsed, inTok, outTok)
	b.WriteString("过程轨迹：\n")
	if len(entries) == 0 {
		b.WriteString("- （本回合无可观测中间状态，已等待执行器返回）\n")
	}
	for _, e := range entries {
		b.WriteString("- ")
		b.WriteString(e)
		b.WriteByte('\n')
	}
	if strings.TrimSpace(reply) != "" {
		b.WriteString("最终回复节选：")
		b.WriteString(truncateRunes(strings.TrimSpace(reply), 240))
		b.WriteByte('\n')
	}
	if errText != "" {
		b.WriteString("错误/终止原因：")
		b.WriteString(truncateRunes(errText, 240))
		b.WriteByte('\n')
	}

	text := truncateRunes(b.String(), maxProcessSummaryRunes)
	subjectName := ""
	if sub, ok, ferr := r.findSubject(ctx, p.userID, p.subjectKey); ferr == nil && ok {
		subjectName = sub.Name
	}
	_, _ = r.st.AppendChat(ctx, p.userID, &botcontract.ChatMessage{
		Role:       "assistant",
		Kind:       "receipt",
		Text:       text,
		Title:      "定时任务过程摘要",
		SubjectKey: p.subjectKey,
		SourceName: subjectName,
	})
}
