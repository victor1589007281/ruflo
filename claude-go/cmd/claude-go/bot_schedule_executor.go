package main

import (
	"context"
	"errors"

	"github.com/anthropic/claude-go/pkg/botapi"
	"github.com/anthropic/claude-go/pkg/botruntime"
	"github.com/anthropic/claude-go/pkg/schedule"
)

// scheduleBotExecutor 把 pkg/schedule 的 Executor 调用桥接到进程内 botruntime.Runtime，
// 不经过 HTTP 回环 BFF；botapi.Server 参数保留用于后续如需直连 botapi 能力的扩展。
type scheduleBotExecutor struct {
	getRuntime func() (*botruntime.Runtime, *botapi.Server, error)
}

func newScheduleBotExecutor(getRuntime func() (*botruntime.Runtime, *botapi.Server, error)) schedule.Executor {
	return &scheduleBotExecutor{getRuntime: getRuntime}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func (e *scheduleBotExecutor) Execute(ctx context.Context, task schedule.Task, run schedule.TaskRun) (schedule.RunOutcome, error) {
	rt, _, err := e.getRuntime()
	if err != nil {
		return schedule.RunOutcome{Accepted: false}, err
	}
	if rt == nil {
		return schedule.RunOutcome{Accepted: false}, errors.New("botruntime 尚未初始化")
	}
	roleName := firstNonEmpty(task.Target.RoleName, task.Name, run.TaskName)
	res, execErr := rt.ExecuteScheduledTask(ctx, botruntime.ScheduledTaskInput{
		TargetKind:    task.Target.Kind,
		SubjectKey:    task.Target.SubjectKey,
		RoleName:      roleName,
		Prompt:        task.Target.Prompt,
		ExecutorType:  task.Policy.ExecutorType,
		AgentName:     task.Policy.AgentName,
		ModelAlias:    task.Policy.ModelAlias,
		MaxTurns:      task.Policy.MaxTurns,
		MaxTokens:     task.Policy.MaxTokens,
		TimeoutSec:    task.Policy.TimeoutSec,
		Budget:        task.Policy.Budget,
		SessionPolicy: task.Policy.SessionPolicy,
		ToolProfile:   task.Policy.ToolProfile,
		AllowedTools:  task.Policy.AllowedTools,
		ReportMode:    task.Target.ReportMode,
		ExternalID:    firstNonEmpty(task.ExternalID, task.ID),
		RunKey:        run.RunKey,
		OneShot:       task.Policy.OneShot || task.Once,
	})
	return schedule.RunOutcome{
		Accepted:       res.Accepted,
		ExternalRunID:  res.ExternalRunID,
		SubjectKey:     res.SubjectKey,
		SessionID:      res.SessionID,
		Verdict:        res.Verdict,
		Summary:        res.Summary,
		ReportMarkdown: res.ReportMarkdown,
		InputTokens:    res.InputTokens,
		OutputTokens:   res.OutputTokens,
		ErrorText:      res.ErrorText,
	}, execErr
}
