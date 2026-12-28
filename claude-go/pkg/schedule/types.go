// Package schedule implements the unified scheduling kernel (C2).
// It owns task/run persistence in SQLite, pure-stdlib 5-field cron computation
// in task timezones, lease/overlap/idempotency discipline, and the REST API.
package schedule

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/anthropic/claude-go/pkg/budget"
)

const (
	StatusActive   = "active"
	StatusPaused   = "paused"
	StatusArchived = "archived"

	RunStatusRunning   = "running"
	RunStatusCompleted = "completed"
	RunStatusFailed    = "failed"
	RunStatusSkipped   = "skipped"

	TargetBotDispatch = "bot_dispatch"
	TargetSuperBot    = "super_bot"
	TargetBuiltinSync = "builtin_sync"
	TargetCommand     = "command"

	OverlapSkip  = "skip"
	OverlapAllow = "allow"
)

// ErrNotFound is returned when a task or run ID does not exist.
var ErrNotFound = errors.New("not found")

// ValidationError indicates a client input error (mapped to HTTP 400).
type ValidationError struct {
	Message string
}

func (e *ValidationError) Error() string { return e.Message }

func badRequestf(format string, args ...any) error {
	return &ValidationError{Message: fmt.Sprintf(format, args...)}
}

// Executor runs business dispatches (bot_dispatch / super_bot, and optionally
// builtin_sync if BuiltinSyncRunner is not set). Execute blocks until the
// triggered run reaches a terminal state; ctx carries policy.timeoutSec.
// Only Accepted=true (or err==nil, or a non-empty ExternalRunID from an started
// execution) advances last_run_key. Accepted=false with err!=nil is treated as
// a dispatch/acceptance failure and does not advance last_run_key.
type Executor interface {
	Execute(ctx context.Context, task Task, run TaskRun) (RunOutcome, error)
}

// BuiltinSyncRunner executes built-in sync sources. Source values are "ima"
// (IMA notes) and "weread" (WeChat Reading / 微信读书).
type BuiltinSyncRunner func(ctx context.Context, source string) (string, error)

// Config configures a schedule Service.
type Config struct {
	DBPath            string            // SQLite file path; empty -> ":memory:"
	DefaultTimezone   string            // default "Asia/Shanghai"
	LegacyCronPath    string            // legacy cron_jobs.json path
	Executor          Executor          // business executor; may be set later via SetExecutor
	BuiltinSyncRunner BuiltinSyncRunner // built-in IMA/weread sync function
	CommandWhitelist  []string          // allowed executable abs paths or name prefixes
	TickInterval      time.Duration     // default 15s
	LeaseDuration     time.Duration     // default 2m

	// TimezoneDefault is an optional alias for DefaultTimezone (contract §2.1 prose).
	TimezoneDefault string
}

// Target is the JSON "target" object of TaskDTO (contract §2.3).
type Target struct {
	Kind        string   `json:"kind"`
	SubjectKey  string   `json:"subjectKey"`
	RoleName    string   `json:"roleName"`
	Prompt      string   `json:"prompt"`
	SyncSource  string   `json:"syncSource"`
	Command     string   `json:"command"`
	DigestGroup []string `json:"digestGroup"`
	ReportMode  string   `json:"reportMode"`
}

// Policy is the JSON "policy" object of TaskDTO (contract §2.3).
type Policy struct {
	ExecutorType  string `json:"executorType"`
	AgentName     string `json:"agentName"`
	ModelAlias    string `json:"modelAlias"`
	MaxTurns      int    `json:"maxTurns"`
	MaxTokens     int    `json:"maxTokens"`
	TimeoutSec    int    `json:"timeoutSec"`
	SessionPolicy string `json:"sessionPolicy"`
	OneShot       bool   `json:"oneShot"`
	// ToolProfile/AllowedTools 透传到 DispatchRequest，用于钉住角色的工具档位与白名单
	// （例如行研官 research 档内置 WebSearch/WebFetch）。空表示沿用角色持久配置。
	ToolProfile  string           `json:"toolProfile,omitempty"`
	AllowedTools []string         `json:"allowedTools,omitempty"`
	Budget       *budget.Contract `json:"budget,omitempty"`
}

// Task is both the domain model passed to Executor and the TaskDTO JSON payload.
type Task struct {
	ID             string  `json:"id"`
	ExternalID     string  `json:"externalId"`
	Name           string  `json:"name"`
	Enabled        bool    `json:"enabled"`
	Status         string  `json:"status"`
	Cron           string  `json:"cron"`
	Timezone       string  `json:"timezone"`
	Once           bool    `json:"once"`
	RunAt          *string `json:"runAt"`
	NextRunAt      string  `json:"nextRunAt"`
	NextRunAtLocal string  `json:"nextRunAtLocal"`
	LastRunKey     string  `json:"lastRunKey"`
	LastRunID      string  `json:"lastRunId,omitempty"`
	LastRunAt      string  `json:"lastRunAt"`
	LastStatus     string  `json:"lastStatus"`
	LastError      string  `json:"lastError"`
	Target         Target  `json:"target"`
	Policy         Policy  `json:"policy"`
	OverlapPolicy  string  `json:"overlapPolicy,omitempty"`
	CatchUp        bool    `json:"catchUp,omitempty"`
	CreatedAt      string  `json:"createdAt"`
	UpdatedAt      string  `json:"updatedAt"`
}

// TaskInput is the create / patch / import payload, including shortcut sugar.
// For HTTP PATCH, omitted keys are detected from the raw JSON body so false/0
// can be explicitly applied while omitted fields remain unchanged.
type TaskInput struct {
	ExternalID    string `json:"externalId"`
	Name          string `json:"name"`
	Enabled       bool   `json:"enabled"`
	Status        string `json:"status"`
	Cron          string `json:"cron"`
	Timezone      string `json:"timezone"`
	Once          bool   `json:"once"`
	RunAt         string `json:"runAt"`
	LastRunKey    string `json:"lastRunKey"`
	Target        Target `json:"target"`
	Policy        Policy `json:"policy"`
	OverlapPolicy string `json:"overlapPolicy"`
	CatchUp       bool   `json:"catchUp"`

	// Shortcut sugar: preset daily|weekly|everyMinutes, time HH:MM,
	// dayOfWeek 0-7 (default 1), everyMinutes 1-60 (N>60 rejected with 400;
	// use an explicit hour-step cron for intervals >60m).
	Preset       string `json:"preset"`
	Time         string `json:"time"`
	DayOfWeek    int    `json:"dayOfWeek"`
	EveryMinutes int    `json:"everyMinutes"`
}

// TaskRun is both the domain run record and the RunDTO JSON payload (§2.4).
// Note: JSON "id" is the task_runs primary key (trun_...), while JSON "runId"
// carries ExternalRunID (the underlying business/super-bot run id, e.g. sbrun_...).
type TaskRun struct {
	ID             string `json:"id"`
	TaskID         string `json:"taskId"`
	TaskName       string `json:"taskName"`
	RunKey         string `json:"runKey"`
	ScheduledFor   string `json:"scheduledFor"`
	StartedAt      string `json:"startedAt"`
	FinishedAt     string `json:"finishedAt"`
	Status         string `json:"status"`
	ExternalRunID  string `json:"runId"`
	SubjectKey     string `json:"subjectKey"`
	SessionID      string `json:"sessionId"`
	Verdict        string `json:"verdict"`
	Summary        string `json:"summary"`
	ReportMarkdown string `json:"reportMarkdown"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	Error          string `json:"error"`
	CancelReason   string `json:"cancelReason,omitempty"`
	CancelSource   string `json:"cancelSource,omitempty"`
	BudgetJSON     string `json:"budgetJson,omitempty"`
}

// RunOutcome is returned by Executor.Execute (contract §2.5).
type RunOutcome struct {
	Accepted       bool   `json:"accepted"`
	ExternalRunID  string `json:"externalRunId"`
	SubjectKey     string `json:"subjectKey"`
	SessionID      string `json:"sessionId"`
	Verdict        string `json:"verdict"`
	Summary        string `json:"summary"`
	ReportMarkdown string `json:"reportMarkdown"`
	InputTokens    int64  `json:"inputTokens"`
	OutputTokens   int64  `json:"outputTokens"`
	ErrorText      string `json:"errorText"`
}

func newID(prefix string) string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("%s%d", prefix, time.Now().UnixNano())
	}
	return prefix + "_" + hex.EncodeToString(b[:])
}

func defaultTimeoutForKind(kind string) int {
	switch kind {
	case TargetBuiltinSync:
		return 600
	default:
		return 1800
	}
}

func normalizeTarget(t Target) (Target, error) {
	kind := strings.TrimSpace(t.Kind)
	if kind == "" {
		kind = TargetBotDispatch
	}
	switch kind {
	case TargetBotDispatch, TargetSuperBot, TargetBuiltinSync, TargetCommand:
	default:
		return t, badRequestf("invalid target.kind %q (allowed: bot_dispatch, super_bot, builtin_sync, command)", kind)
	}
	t.Kind = kind
	if t.DigestGroup == nil {
		t.DigestGroup = []string{}
	}
	if t.ReportMode == "" {
		t.ReportMode = "role_only"
	}
	return t, nil
}

func normalizePolicy(p Policy, kind string) Policy {
	out, err := normalizePolicyChecked(p, kind)
	if err != nil {
		if p.ExecutorType == "" {
			p.ExecutorType = "claude_native"
		}
		if p.TimeoutSec <= 0 {
			p.TimeoutSec = defaultTimeoutForKind(kind)
		}
		if p.SessionPolicy == "" {
			p.SessionPolicy = "reuse_role_session"
		}
		return p
	}
	return out
}
