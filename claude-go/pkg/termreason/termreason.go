// Package termreason 定义 §3.3 取消/终止原因码（cancel_reason）与 context.Cause 归因逻辑。
//
// 依赖方向（§3.2.7/G2、任务 DAG）：仅依赖标准库、pkg/budget 与 pkg/api（只引用既有哨兵），
// 绝不 import pkg/types、pkg/engine、pkg/remotecontrol、pkg/sessionapi，保证
// budget -> termreason -> engine 单向依赖、无 import 环。
package termreason

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"strconv"
	"strings"

	"github.com/anthropic/claude-go/pkg/api"
	"github.com/anthropic/claude-go/pkg/budget"
)

// Code 10 个机器可读取消/终止原因码（§3.3.1，与 cancelReason / cancel_reason 三处完全一致）。
type Code string

const (
	UserCancel       Code = "user_cancel"
	ShutdownDrain    Code = "shutdown_drain"
	TurnTimeout      Code = "turn_timeout"
	WallTimeout      Code = "wall_timeout"
	MaxTurns         Code = "max_turns"
	MaxTokens        Code = "max_tokens"
	FirstByteTimeout Code = "first_byte_timeout"
	UpstreamError    Code = "upstream_error"
	ServiceRestart   Code = "service_restart"
	ParentCancel     Code = "parent_cancel"
)

// CodeXxx 别名：兼容设计文档 §3.4.4 中出现的 CodeFirstByteTimeout 等写法。
const (
	CodeUserCancel       = UserCancel
	CodeShutdownDrain    = ShutdownDrain
	CodeTurnTimeout      = TurnTimeout
	CodeWallTimeout      = WallTimeout
	CodeMaxTurns         = MaxTurns
	CodeMaxTokens        = MaxTokens
	CodeFirstByteTimeout = FirstByteTimeout
	CodeUpstreamError    = UpstreamError
	CodeServiceRestart   = ServiceRestart
	CodeParentCancel     = ParentCancel
)

// 本地哨兵（§3.3.3）：避免 termreason 反向依赖 sessionapi 形成 import 环。
// sessionapi 保留原 ErrRunCancelled 并通过薄包装 Is() 命中它（或由本包 Is 命中标准库错误）。
var (
	ErrCancelled  = errors.New("run cancelled")
	ErrTimeout    = errors.New("run timeout")
	ErrRunTimeout = ErrTimeout // §3.3.3 注释别名，与 ErrTimeout 指向同一值
)

// Cause 放入 context.WithCancelCause / context.WithTimeoutCause，供 context.Cause(ctx) 提取。
type Cause struct {
	Code   Code   `json:"code"`
	Source string `json:"source,omitempty"` // 发起组件：botruntime/schedule/user/api_request/engine/llm_client...
	Limit  string `json:"limit,omitempty"`  // 例如 "1800s"、"40turns"、"60000ms"
	Detail string `json:"detail,omitempty"` // 简短脱敏说明，禁止含 token/密钥
	Err    error  `json:"-"`                // 原始底层错误（不参与 JSON 序列化，保证 round-trip 不炸）
}

// Error 输出形如 "turn_timeout:1800s(source=schedule)" 的标准机器可解析前缀（§3.3.3 骨架）。
func (c *Cause) Error() string {
	if c == nil {
		return ""
	}
	if c.Limit != "" && (c.Code == TurnTimeout || c.Code == WallTimeout) {
		s := string(c.Code) + ":" + c.Limit
		if c.Source != "" {
			s += "(source=" + c.Source + ")"
		}
		return s
	}
	if c.Detail != "" {
		return string(c.Code) + ": " + c.Detail
	}
	return string(c.Code)
}

func (c *Cause) Unwrap() error {
	if c == nil {
		return nil
	}
	return c.Err
}

// ReasonCode 让 *Cause 满足通用 reasonCoder 接口，供通用接口断言识别。
func (c *Cause) ReasonCode() Code {
	if c == nil {
		return ""
	}
	return c.Code
}

// ReasonError 是跨 HTTP / 跨模块边界返回给调用方的终态错误（§3.3.3）。
// Is() 保证旧调用方 errors.Is 判断不断裂：
//   - user_cancel/shutdown_drain/parent_cancel：Is(ErrCancelled)==true，Is(context.Canceled)==true
//   - turn_timeout/wall_timeout：Is(context.DeadlineExceeded)==true，Is(ErrTimeout)==true
type ReasonError struct {
	Code   Code
	Source string
	Msg    string // 已按 §3.3.1 格式化好的标准文本（或直接用 cause.Error()）
	cause  error
}

// NewReasonError 构造带完整字段与底层 cause 的 ReasonError。
func NewReasonError(code Code, source, msg string, cause error) *ReasonError {
	if source == "" {
		source = DefaultSource(code)
	}
	if msg == "" {
		msg = defaultMsg(code, source, "")
	}
	return &ReasonError{Code: code, Source: source, Msg: msg, cause: cause}
}

// New 用默认 source 与标准文本包装底层错误。
func New(code Code, cause error) *ReasonError {
	msg := defaultMsg(code, DefaultSource(code), "")
	if cause != nil {
		if code == TurnTimeout || code == WallTimeout || code == MaxTurns || code == MaxTokens {
			msg = (&Cause{Code: code, Source: DefaultSource(code), Detail: cause.Error()}).Error()
		} else {
			msg = string(code) + ": " + cause.Error()
		}
	}
	return NewReasonError(code, DefaultSource(code), msg, cause)
}

// Wrap 以指定原因码包装错误（供 feishu/session.go 转换 api 哨兵错误使用）。
func Wrap(code Code, err error) *ReasonError { return New(code, err) }

// WithCause 附加底层错误并返回自身（方便链式构造）。
func (e *ReasonError) WithCause(cause error) *ReasonError {
	if e != nil {
		e.cause = cause
	}
	return e
}

func (e *ReasonError) Error() string {
	if e == nil {
		return ""
	}
	if e.Msg != "" {
		return e.Msg
	}
	return defaultMsg(e.Code, e.Source, "")
}

func (e *ReasonError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.cause
}

// Is 实现自定义哨兵匹配；底层 cause 由标准库 errors.Is 经 Unwrap() 继续匹配。
func (e *ReasonError) Is(target error) bool {
	if e == nil {
		return false
	}
	switch e.Code {
	case UserCancel, ShutdownDrain, ParentCancel:
		return target == ErrCancelled || target == context.Canceled
	case TurnTimeout, WallTimeout:
		return target == ErrTimeout || target == ErrRunTimeout || target == context.DeadlineExceeded
	}
	return false
}

// ReasonCode 供通用接口断言（sessionapi.RunCancelledError 也可实现同名方法暴露原因码）。
func (e *ReasonError) ReasonCode() Code {
	if e == nil {
		return ""
	}
	return e.Code
}

// IsValidCode 判断字符串是否属于冻结的 10 码之一。
func IsValidCode(s string) bool {
	switch Code(s) {
	case UserCancel, ShutdownDrain, TurnTimeout, WallTimeout, MaxTurns, MaxTokens,
		FirstByteTimeout, UpstreamError, ServiceRestart, ParentCancel:
		return true
	}
	return false
}

// Valid 判断 Code 是否合法（IsValidCode 的类型别名版）。
func Valid(c Code) bool { return IsValidCode(string(c)) }

// ParseCode 解析并校验原因码；空串按 §3.4.5 默认规则归一为 user_cancel（调用方可传显式默认值后自行处理）。
func ParseCode(s string) (Code, error) {
	if s == "" {
		return UserCancel, nil
	}
	if IsValidCode(s) {
		return Code(s), nil
	}
	return "", fmt.Errorf("termreason: 非法 cancel reason %q", s)
}

// AllCodes 返回全部 10 个冻结原因码。
func AllCodes() []Code {
	return []Code{
		UserCancel, ShutdownDrain, TurnTimeout, WallTimeout, MaxTurns, MaxTokens,
		FirstByteTimeout, UpstreamError, ServiceRestart, ParentCancel,
	}
}

// StatusFor 按 §3.3.1 映射终态 status：user_cancel/shutdown_drain/parent_cancel → cancelled；
// 超时/预算/轮数/token/首字节/上游/重启 → failed（纠正超时落 cancelled 的假取消）；非法码返回 ""。
func StatusFor(code Code) string {
	switch code {
	case UserCancel, ShutdownDrain, ParentCancel:
		return "cancelled"
	case TurnTimeout, WallTimeout, MaxTurns, MaxTokens, FirstByteTimeout, UpstreamError, ServiceRestart:
		return "failed"
	}
	return ""
}

// DefaultSource 返回 §3.3.1 表中的默认 cancel_source（发起组件）。
func DefaultSource(code Code) string {
	switch code {
	case UserCancel:
		return "user"
	case ShutdownDrain:
		return "drain_handler"
	case TurnTimeout:
		return "botruntime"
	case WallTimeout:
		return "review_budget"
	case MaxTurns, MaxTokens:
		return "engine"
	case FirstByteTimeout, UpstreamError:
		return "llm_client"
	case ServiceRestart:
		return "rc_turn_controller"
	case ParentCancel:
		return "parent"
	}
	return ""
}

// WithCancelCause 标准库 context.WithCancelCause 封装（G2）。
func WithCancelCause(parent context.Context) (context.Context, context.CancelCauseFunc) {
	return context.WithCancelCause(parent)
}

// CancelWithCause 以指定 code/source 构造 *Cause 并调用 CancelCauseFunc（nil 安全）。
func CancelWithCause(cancel context.CancelCauseFunc, code Code, source string) {
	if cancel == nil {
		return
	}
	if code == "" {
		code = UserCancel
	}
	if source == "" {
		source = DefaultSource(code)
	}
	cancel(&Cause{Code: code, Source: source})
}

// CauseFromContext 从 context.Cause(ctx) 提取 *Cause；若 ctx 已取消但 cause 不是 *Cause，
// 按 TimeoutCause / DeadlineExceeded / 裸取消归一为一个新 *Cause；ctx 未取消且无可识别 cause 时返回 nil。
func CauseFromContext(ctx context.Context) *Cause {
	if ctx == nil || ctx.Err() == nil {
		return nil
	}
	raw := context.Cause(ctx)
	var c *Cause
	if errors.As(raw, &c) && c != nil {
		return c
	}
	if re := ctxReasonError(ctx); re != nil {
		return &Cause{Code: re.Code, Source: re.Source, Detail: re.Msg, Err: raw}
	}
	return &Cause{Code: FromContext(ctx), Source: DefaultSource(FromContext(ctx)), Err: raw}
}

func ctxReasonError(ctx context.Context) *ReasonError {
	raw := context.Cause(ctx)
	var tc *budget.TimeoutCause
	if errors.As(raw, &tc) && tc != nil {
		code := TurnTimeout
		if tc.Kind == budget.TimeoutKindWall || tc.Kind == string(WallTimeout) {
			code = WallTimeout
		}
		src := tc.Source
		if src == "" {
			src = DefaultSource(code)
		}
		limit := formatSecLimit(tc.LimitSec)
		return &ReasonError{Code: code, Source: src, Msg: (&Cause{Code: code, Source: src, Limit: limit}).Error(), cause: raw}
	}
	var rc *Cause
	if errors.As(raw, &rc) && rc != nil && Valid(rc.Code) {
		src := rc.Source
		if src == "" {
			src = DefaultSource(rc.Code)
		}
		return &ReasonError{Code: rc.Code, Source: src, Msg: rc.Error(), cause: raw}
	}
	var re *ReasonError
	if errors.As(raw, &re) && re != nil {
		src := re.Source
		if src == "" {
			src = DefaultSource(re.Code)
		}
		return &ReasonError{Code: re.Code, Source: src, Msg: re.Error(), cause: raw}
	}
	return nil
}

// FromContext 从 ctx 提取原因码（G12/§3.3.3）：
// 自定义 cause 的 Code 优先；TimeoutCause 按 Kind 映射 turn_timeout/wall_timeout；
// context.DeadlineExceeded → turn_timeout；裸取消 → parent_cancel。ctx 未取消返回 ""。
func FromContext(ctx context.Context) Code {
	if ctx == nil || ctx.Err() == nil {
		return ""
	}
	if re := ctxReasonError(ctx); re != nil && re.Code != "" {
		return re.Code
	}
	if ctx.Err() == context.DeadlineExceeded || errors.Is(context.Cause(ctx), context.DeadlineExceeded) {
		return TurnTimeout
	}
	return ParentCancel
}

// SourceOf 按 §3.4.4 计算 cancelSource：优先取上下文 cause 中显式记录的 Source，否则回落 DefaultSource(code)。
func SourceOf(budgetCtx, runCtx context.Context, code Code) string {
	if code == "" {
		return ""
	}
	// 超时类优先查 budgetCtx 的 TimeoutCause，用户/打断类优先查 runCtx 的 Cause。
	var first, second context.Context
	if code == TurnTimeout || code == WallTimeout {
		first, second = budgetCtx, runCtx
	} else {
		first, second = runCtx, budgetCtx
	}
	for _, c := range []context.Context{first, second} {
		if c == nil {
			continue
		}
		raw := context.Cause(c)
		if raw == nil {
			continue
		}
		var tc *budget.TimeoutCause
		if errors.As(raw, &tc) && tc != nil && tc.Source != "" && (code == TurnTimeout || code == WallTimeout) {
			return tc.Source
		}
		var rc *Cause
		if errors.As(raw, &rc) && rc != nil && rc.Source != "" && rc.Code == code {
			return rc.Source
		}
		var re *ReasonError
		if errors.As(raw, &re) && re != nil && re.Source != "" && re.Code == code {
			return re.Source
		}
	}
	return DefaultSource(code)
}

func formatSecLimit(sec float64) string {
	if sec <= 0 {
		return ""
	}
	if sec == float64(int64(sec)) {
		return strconv.FormatInt(int64(sec), 10) + "s"
	}
	return fmt.Sprintf("%gs", sec)
}

func defaultMsg(code Code, source, detail string) string {
	if code == "" {
		return detail
	}
	return (&Cause{Code: code, Source: source, Detail: detail}).Error()
}

// TerminalInfo 是无需 import pkg/types 也能传入的终态视图。
// ClassifyTurnEnd/Classify 同时接受 types.Terminal、*types.Terminal、TurnRunResult 等结构体（按字段名反射读取）。
type TerminalInfo struct {
	Reason        string
	CancelReason  string
	Status        string
	ErrText       string
	MaxTurnsLimit int
}

func strField(v reflect.Value, name string) string {
	f := v.FieldByName(name)
	if f.IsValid() && f.Kind() == reflect.String {
		return f.String()
	}
	return ""
}

func extractTerminal(term any) (TerminalInfo, error) {
	var t TerminalInfo
	if term == nil {
		return t, nil
	}
	switch tv := term.(type) {
	case TerminalInfo:
		return tv, nil
	case *TerminalInfo:
		if tv != nil {
			return *tv, nil
		}
		return t, nil
	}
	v := reflect.ValueOf(term)
	for v.Kind() == reflect.Pointer || v.Kind() == reflect.Interface {
		if v.IsNil() {
			return t, nil
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return t, nil
	}
	t.Reason = strField(v, "Reason")
	t.CancelReason = strField(v, "CancelReason")
	t.Status = strField(v, "Status")
	t.ErrText = strField(v, "ErrText")
	if f := v.FieldByName("MaxTurnsLimit"); f.IsValid() && (f.Kind() == reflect.Int || f.Kind() == reflect.Int64) {
		t.MaxTurnsLimit = int(f.Int())
	}
	if f := v.FieldByName("Error"); f.IsValid() {
		if f.Kind() == reflect.String {
			if t.ErrText == "" {
				t.ErrText = f.String()
			}
		} else if (f.Kind() != reflect.Interface && f.Kind() != reflect.Pointer) || !f.IsNil() {
			if err, ok := f.Interface().(error); ok && err != nil {
				return t, err
			}
		}
	}
	return t, nil
}

// ClassifyContext 按 §3.3.2 优先级对 ctx 与 err 归因，返回原因码（无取消/超时/预算原因时返回 ""）。
func ClassifyContext(ctx context.Context, err error) Code {
	_, code, _, _ := ClassifyTurnEnd(ctx, err, nil)
	return code
}

// Classify 供 NativeRunner 使用（§3.2.7 G16）：返回 (status, cancelReason Code, errText)。
func Classify(ctx context.Context, err error, res any) (status string, code Code, errText string) {
	status, code, _, errText = ClassifyTurnEnd(ctx, err, res)
	return status, code, errText
}

// ClassifyTurnEnd 是 §3.3.2 七级归因优先级的 Go 唯一收口函数（WP-B1/CS-03）。
// 参数 term 接受 nil、TerminalInfo、types.Terminal（指针或值）以及带 Reason/Status/CancelReason/
// MaxTurnsLimit/ErrText/Error 字段的远端结果结构体。
// 返回 (status, code, cancelSource, errText)：status ∈ completed/failed/cancelled；
// code == "" 表示 cancel_reason 为 NULL 边界（普通业务失败或正常完成）。
func ClassifyTurnEnd(ctx context.Context, err error, term any) (status string, code Code, cancelSource string, errText string) {
	t, termErr := extractTerminal(term)
	errs := make([]error, 0, 2)
	if err != nil {
		errs = append(errs, err)
	}
	if termErr != nil {
		errs = append(errs, termErr)
	}

	// 优先级 1：终态先行保护（§3.3.2-1）。已正常 completed/succeeded 的回合不被后到的 cancel/timeout 翻转。
	if (t.Status == "completed" || t.Status == "succeeded") && t.CancelReason == "" && err == nil {
		return "completed", "", "", ""
	}
	if t.CancelReason == "" && isNormalTerminalReason(t.Reason) && len(errs) == 0 {
		return "completed", "", "", ""
	}

	// 优先级 2/3：执行预算 ctx / 外层请求 ctx 的 context.Cause 与 DeadlineExceeded/Canceled。
	if ctx != nil && ctx.Err() != nil {
		if re := ctxReasonError(ctx); re != nil && re.Code != "" {
			return StatusFor(re.Code), re.Code, orStr(re.Source, DefaultSource(re.Code)), re.Error()
		}
		if FromContext(ctx) == TurnTimeout {
			src := DefaultSource(TurnTimeout)
			msg := defaultMsg(TurnTimeout, src, "context deadline exceeded")
			return StatusFor(TurnTimeout), TurnTimeout, src, msg
		}
		// 裸 cancel()（无自定义 cause）→ parent_cancel（§3.3.2-3 / CS-03e），绝不无差别写 user_cancel。
		return StatusFor(ParentCancel), ParentCancel, DefaultSource(ParentCancel), string(ParentCancel)
	}

	// 错误链已携带结构化 typed reason（如 sessionapi 返回的 *ReasonError / *Cause / *TimeoutCause）：
	// 属于高信号显式归因，优先于本地文本猜测。
	for _, e := range errs {
		var re *ReasonError
		if errors.As(e, &re) && re != nil {
			if re.Code == "" {
				// 显式无 cancel_reason 的业务 ReasonError → 守住 NULL 边界。
				return "failed", "", re.Source, re.Error()
			}
			if Valid(re.Code) {
				src := orStr(re.Source, DefaultSource(re.Code))
				return StatusFor(re.Code), re.Code, src, re.Error()
			}
		}
		var rc *Cause
		if errors.As(e, &rc) && rc != nil && Valid(rc.Code) {
			src := orStr(rc.Source, DefaultSource(rc.Code))
			return StatusFor(rc.Code), rc.Code, src, rc.Error()
		}
		var tc *budget.TimeoutCause
		if errors.As(e, &tc) && tc != nil {
			kindCode := TurnTimeout
			if tc.Kind == budget.TimeoutKindWall || tc.Kind == string(WallTimeout) {
				kindCode = WallTimeout
			}
			src := orStr(tc.Source, DefaultSource(kindCode))
			msg := (&Cause{Code: kindCode, Source: src, Limit: formatSecLimit(tc.LimitSec)}).Error()
			return StatusFor(kindCode), kindCode, src, msg
		}
		// 支持实现 ReasonCode() 接口的外部包装错误（如 sessionapi.RunCancelledError）。
		var coder interface{ ReasonCode() Code }
		if errors.As(e, &coder) && coder != nil && Valid(coder.ReasonCode()) {
			rcCode := coder.ReasonCode()
			src := DefaultSource(rcCode)
			msg := e.Error()
			return StatusFor(rcCode), rcCode, src, msg
		}
	}

	// 优先级 4：引擎终态结构 types.Terminal（此时 runCtx.Err() == nil）。
	if t.CancelReason != "" && IsValidCode(t.CancelReason) {
		rc := Code(t.CancelReason)
		src := DefaultSource(rc)
		msg := messageForCode(rc, src, t.MaxTurnsLimit, firstErrText(errs, t.ErrText))
		return StatusFor(rc), rc, src, msg
	}
	switch t.Reason {
	case "max_turns":
		msg := formatMaxTurnsMsg(t.MaxTurnsLimit, firstErrText(errs, t.ErrText))
		return StatusFor(MaxTurns), MaxTurns, DefaultSource(MaxTurns), msg
	case "max_tokens", "max_tokens_exhausted", "budget_exhausted":
		msg := "max_tokens_exhausted"
		if et := firstErrText(errs, t.ErrText); et != "" {
			msg += ": " + et
		}
		return StatusFor(MaxTokens), MaxTokens, DefaultSource(MaxTokens), msg
	}

	// 优先级 5：错误链哨兵分类。首字节超时（含 %v 文本形态）必须先于共享重试预算耗尽判定！
	// 原因见 §3.3.2-5 / RISK-13：原版 wrapSharedBudgetErr 只用 %v 拼接内部 ErrFirstTokenTimeout，
	// errors.Is(err, ErrFirstTokenTimeout) 为 false，只有文本包含 "upstream_first_byte_timeout"。
	for _, e := range errs {
		if errors.Is(e, api.ErrFirstTokenTimeout) || strings.Contains(e.Error(), api.ErrFirstTokenTimeout.Error()) {
			msg := "first_byte_timeout"
			if s := strings.TrimSpace(e.Error()); s != "" {
				msg += ": " + s // 保留 upstream_first_byte_timeout 原串供 grep（§3.3.1）
			}
			return StatusFor(FirstByteTimeout), FirstByteTimeout, DefaultSource(FirstByteTimeout), msg
		}
	}
	for _, e := range errs {
		if errors.Is(e, api.ErrRetryBudgetExhausted) || strings.Contains(e.Error(), api.ErrRetryBudgetExhausted.Error()) {
			msg := "upstream_error:llm_retry_budget_exhausted:" + sanitizeBrief(e.Error())
			return StatusFor(UpstreamError), UpstreamError, DefaultSource(UpstreamError), msg
		}
	}
	for _, e := range errs {
		if errors.Is(e, context.DeadlineExceeded) {
			msg := defaultMsg(TurnTimeout, DefaultSource(TurnTimeout), e.Error())
			return StatusFor(TurnTimeout), TurnTimeout, DefaultSource(TurnTimeout), msg
		}
		if errors.Is(e, context.Canceled) {
			return StatusFor(ParentCancel), ParentCancel, DefaultSource(ParentCancel), string(ParentCancel)
		}
	}

	// 优先级 6：远端未升级时的文本兼容映射（§3.3.2-6：识别 max_turns、context deadline exceeded 等）。
	rawText := firstErrText(errs, t.ErrText)
	lower := strings.ToLower(rawText)
	if strings.Contains(lower, "max_turns_exhausted") || strings.Contains(lower, "max_turns") {
		limit := t.MaxTurnsLimit
		if limit <= 0 {
			limit = extractTurnLimit(rawText)
		}
		return StatusFor(MaxTurns), MaxTurns, DefaultSource(MaxTurns), formatMaxTurnsMsg(limit, rawText)
	}
	if strings.Contains(lower, "context deadline exceeded") {
		return StatusFor(TurnTimeout), TurnTimeout, DefaultSource(TurnTimeout), defaultMsg(TurnTimeout, DefaultSource(TurnTimeout), rawText)
	}
	if strings.Contains(lower, "max_tokens_exhausted") {
		return StatusFor(MaxTokens), MaxTokens, DefaultSource(MaxTokens), rawText
	}

	// 优先级 7：兜底（§3.3.2-7 与 NULL 边界）。
	if rawText != "" {
		// 普通业务/参数/代码校验错误保持 cancel_reason 为空（NULL），不污染「非业务失败中断率」（CS-03e）。
		if looksLikeUpstreamError(lower) {
			msg := rawText
			if !strings.HasPrefix(msg, "upstream_error:") {
				msg = "upstream_error:" + msg
			}
			return StatusFor(UpstreamError), UpstreamError, DefaultSource(UpstreamError), msg
		}
		return "failed", "", "", rawText
	}
	switch t.Reason {
	case "aborted", "aborted_streaming":
		// 理论上 ctx.Err() != nil 已在优先级 2 命中；此处兜底非用户显式原因的取消为 parent_cancel。
		return StatusFor(ParentCancel), ParentCancel, DefaultSource(ParentCancel), string(ParentCancel)
	case "model_error":
		return StatusFor(UpstreamError), UpstreamError, DefaultSource(UpstreamError), "upstream_error:model_error"
	case "":
		// 未提供终态也未发生错误：视为正常完成。
		return "completed", "", "", ""
	default:
		// circuit_breaker / degenerate_output / context_critical / hook_failed 等其他失败，cancel_reason=NULL。
		return "failed", "", "", t.Reason
	}
}

var turnLimitRe = regexp.MustCompile(`(?:max_turns_exhausted|max_turns|maxTurns)\D{0,12}(\d+)`)

func extractTurnLimit(s string) int {
	m := turnLimitRe.FindStringSubmatch(s)
	if len(m) >= 2 {
		if n, err := strconv.Atoi(m[1]); err == nil {
			return n
		}
	}
	return 0
}

func formatMaxTurnsMsg(limit int, fallback string) string {
	if limit <= 0 && fallback != "" {
		limit = extractTurnLimit(fallback)
	}
	if limit > 0 {
		return fmt.Sprintf("max_turns_exhausted:%d(limit=%d)", limit, limit)
	}
	if fallback != "" {
		return "max_turns_exhausted: " + fallback
	}
	return "max_turns_exhausted"
}

func messageForCode(code Code, source string, maxTurnsLimit int, errText string) string {
	switch code {
	case MaxTurns:
		return formatMaxTurnsMsg(maxTurnsLimit, errText)
	case UserCancel, ShutdownDrain, ParentCancel:
		return string(code)
	case TurnTimeout, WallTimeout:
		if errText != "" && strings.HasPrefix(errText, string(code)+":") {
			return errText
		}
		return defaultMsg(code, source, errText)
	default:
		if errText != "" {
			return string(code) + ": " + errText
		}
		return string(code)
	}
}

func isNormalTerminalReason(r string) bool {
	switch r {
	case "completed", "end_turn", "stop", "success":
		return true
	}
	return false
}

func looksLikeUpstreamError(lower string) bool {
	for _, kw := range []string{
		"upstream", "status 5", "http 5", "502", "503", "504", "429",
		"connection reset", "broken pipe", "dial tcp", "tls ", "i/o timeout",
		"transport", "stream", "eof", "rate limit", "overloaded", "gateway", "llm_retry",
	} {
		if strings.Contains(lower, kw) {
			return true
		}
	}
	return false
}

func sanitizeBrief(s string) string {
	s = strings.TrimSpace(s)
	const maxLen = 300
	if len(s) > maxLen {
		return s[:maxLen]
	}
	return s
}

func firstErrText(errs []error, fallback string) string {
	for _, e := range errs {
		if e != nil && e.Error() != "" {
			return e.Error()
		}
	}
	return fallback
}

func orStr(v, fallback string) string {
	if v != "" {
		return v
	}
	return fallback
}
