package botcontract

import "github.com/anthropic/claude-go/pkg/budget"

// RoleDTO 是 GET /api/bot/roles 返回的角色条目（严格 camelCase）。
// RoleConfigPatch 角色持久执行配置的局部更新（只改非 nil 字段；PermMode 传空串恢复默认）。
// RoleConfigPatch 是 PATCH /api/bot/roles/{subjectKey} 的增量修改参数：
// 所有字段均为指针，nil 表示保持原值不变；permMode 支持 default/dontAsk/bypass/acceptEdits/plan，
// 无人值守定时/同事协作角色推荐 bypass（避免 dontAsk 自动拒绝 Bash 造成自锁）。
type RoleConfigPatch struct {
	PermMode          *string          `json:"permMode"`
	MaxTurns          *int             `json:"maxTurns"`
	MaxTokens         *int             `json:"maxTokens"`
	TimeoutSec        *int             `json:"timeoutSec"`
	ModelAlias        *string          `json:"modelAlias"`
	Cwd               *string          `json:"cwd"`
	Budget            *budget.Contract `json:"budget,omitempty"`
	MaxTurnsUnlimited *bool            `json:"maxTurnsUnlimited,omitempty"`
}

type RoleDTO struct {
	SubjectKey        string           `json:"subjectKey"`
	Name              string           `json:"name"`
	ExecutorType      string           `json:"executorType"`
	AgentName         string           `json:"agentName"`
	ModelAlias        string           `json:"modelAlias"`
	MaxTurns          int              `json:"maxTurns"`
	MaxTokens         int              `json:"maxTokens"`
	TimeoutSec        int              `json:"timeoutSec"`
	SessionPolicy     string           `json:"sessionPolicy"`
	PermMode          string           `json:"permMode"`
	SessionID         string           `json:"sessionId"`
	Cwd               string           `json:"cwd"`
	LegacySessionIDs  []string         `json:"legacySessionIds"`
	LegacySubjectKeys []string         `json:"legacySubjectKeys"`
	MergedInto        string           `json:"mergedInto,omitempty"`
	IsScheduleDerived bool             `json:"isScheduleDerived"`
	Archived          bool             `json:"archived"`
	Budget            *budget.Contract `json:"budget,omitempty"`
	MaxTurnsUnlimited bool             `json:"maxTurnsUnlimited,omitempty"`
}

// RoleBindNativeRequest 把指定主体（含原 KindClaudeSession 常设会话投影）固定为 native 角色，
// 并把旧派生/临时角色并入它（merged_into + archived）。纯配置落库，绝不触发模型回合。
type RoleBindNativeRequest struct {
	SubjectKey       string   `json:"subjectKey"`
	Name             string   `json:"name"`
	Role             string   `json:"role"`
	SessionID        string   `json:"sessionId"`
	Cwd              string   `json:"cwd"`
	ModelAlias       string   `json:"modelAlias"`
	PermMode         string   `json:"permMode"`
	TimeoutSec       int      `json:"timeoutSec"`
	MaxTurns         int      `json:"maxTurns"`
	MaxTokens        int      `json:"maxTokens"`
	MergeSubjectKeys []string `json:"mergeSubjectKeys"`
}

type RoleBindNativeResponse struct {
	OK         bool     `json:"ok"`
	Target     RoleDTO  `json:"target"`
	MergedKeys []string `json:"mergedKeys"`
	BackupPath string   `json:"backupPath"`
}

// RoleMigrationItem 是 migration-preview 的一条角色迁移建议。
type RoleMigrationItem struct {
	SubjectKey       string   `json:"subjectKey"`
	Name             string   `json:"name"`
	FromExecutor     string   `json:"fromExecutor"`
	FromSessionID    string   `json:"fromSessionId"`
	ToExecutor       string   `json:"toExecutor"`
	ToAgentName      string   `json:"toAgentName"`
	Action           string   `json:"action"`
	TargetSubjectKey string   `json:"targetSubjectKey"`
	Warnings         []string `json:"warnings"`
}

// RoleMergePlanItem 描述派生主体合并进主角色。
type RoleMergePlanItem struct {
	FromSubjectKey string `json:"fromSubjectKey"`
	IntoSubjectKey string `json:"intoSubjectKey"`
	Name           string `json:"name"`
}

// RoleMigrationPreview 是 POST /api/bot/roles/migration-preview 的响应。
type RoleMigrationPreview struct {
	OK        bool                `json:"ok"`
	Items     []RoleMigrationItem `json:"items"`
	MergePlan []RoleMergePlanItem `json:"mergePlan"`
}

// RoleMigrateRequest 是 POST /api/bot/roles/migrate 的请求体。
type RoleMigrateRequest struct {
	SubjectKeys []string `json:"subjectKeys"`
	Mode        string   `json:"mode"` // recommended | selected
	ApplyMerge  *bool    `json:"applyMerge"`
}

// ShouldApplyMerge 报告是否执行派生主体合并（默认 true）。
func (r RoleMigrateRequest) ShouldApplyMerge() bool {
	return r.ApplyMerge == nil || *r.ApplyMerge
}

// RoleMigratedItem 是一条成功迁移结果。
type RoleMigratedItem struct {
	SubjectKey        string   `json:"subjectKey"`
	SessionID         string   `json:"sessionId"`
	PreviousSessionID string   `json:"previousSessionId"`
	ExecutorType      string   `json:"executorType"`
	MergedSubjects    []string `json:"mergedSubjects"`
}

// RoleMigrateError 是一条迁移失败记录。
type RoleMigrateError struct {
	SubjectKey string `json:"subjectKey"`
	Error      string `json:"error"`
}

// RoleMigrateResponse 是 POST /api/bot/roles/migrate 的响应。
type RoleMigrateResponse struct {
	OK         bool               `json:"ok"`
	Migrated   []RoleMigratedItem `json:"migrated"`
	Errors     []RoleMigrateError `json:"errors"`
	BackupPath string             `json:"backupPath"`
}
