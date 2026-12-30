package api

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"time"
)

// P1-5 超时与重试预算契约 (见 ai-quality 深度审计 P1-5)。
//
// 背景: 原实现里 FirstTokenTimeout 只是存储字段 (从未在 StreamMessage / SendMessage
// 里真正执行), 流式 HTTP 客户端又把总超时归零, 于是一次首字节挂起只能等 600s
// CallTimeout (甚至父 ctx 有 deadline 时连 CallTimeout 都不加), 叠加多次独立退避后
// 单个 llm_call span 被放大到 874.9s。这里把两件事分开:
//
//  1. 首字节超时 (FirstTokenTimeout): 每次尝试「发出请求 → 收到上游首块有效内容」
//     的最大等待时间。默认 60s (报告建议 45–60s), 模型级 firstTokenTimeoutSec 显式
//     覆盖优先; 本地慢模型 NewOllamaClient 显式设的 300s 保留。负数 = 显式关闭。
//     拿到 200 响应头但正文迟迟不出首字节同样受这道闸约束。
//
//  2. 共享重试预算 (RetryBudget): 同一次逻辑 LLM 请求内部所有尝试 + 退避共同分享的
//     「首字节等待累计墙钟」, 默认 max(120s, 剩余预算×0.15) (剩余预算取父 ctx 剩余
//     时间, 父 ctx 无 deadline 时取 CallTimeout)。一旦某次尝试在预算内拿到首字节,
//     共享预算立即失效 —— 健康的长报告流绝不会因为输出耗时超过共享预算而被掐断。
//     显式 RetryBudget > 0 覆盖默认值; < 0 显式关闭共享预算 (首字节超时仍生效)。
const (
	// DefaultFirstTokenTimeout 默认首字节超时 (P1-5 建议 45–60s 取上限 60s)。
	DefaultFirstTokenTimeout = 60 * time.Second
	// DefaultStreamIdleTimeout 默认流式分块间静默超时：拿到首字节后若连续 90s 没有任何字节
	// （含 SSE 心跳帧）到达，则主动断开并按流式错误上抛（SSE keepalive 会不断重置该计时器，
	// 不会误杀正常的长思考流）。原实现首字节后所有超时预算即失效，半死流可挂住数百秒。
	DefaultStreamIdleTimeout = 90 * time.Second
	// DefaultMinRetryBudget 共享重试预算下限 (P1-5: max(120s, ...))。
	DefaultMinRetryBudget = 120 * time.Second
	// DefaultRetryBudgetRatio 剩余会话预算的提取比例 (P1-5: 0.15)。
	DefaultRetryBudgetRatio = 0.15
	// DefaultRetryBudgetCap 自动公式算出的共享预算上限, 防止超大父预算把单次调用拉回十几分钟。
	DefaultRetryBudgetCap = 15 * time.Minute
)

// ErrFirstTokenTimeout 标识一次上游首字节等待超时 (含响应头等待与 200 后首行等待)。
var ErrFirstTokenTimeout = errors.New("upstream_first_byte_timeout")

// ErrStreamIdleTimeout 标识流式响应在首字节之后发生分块间静默超时。
var ErrStreamIdleTimeout = errors.New("upstream_stream_idle_timeout")

func (c *Client) effectiveStreamIdleTimeout() time.Duration {
	if c == nil || c.StreamIdleTimeout < 0 {
		return 0
	}
	if c.StreamIdleTimeout == 0 {
		return DefaultStreamIdleTimeout
	}
	return c.StreamIdleTimeout
}

// ErrRetryBudgetExhausted 标识一次逻辑 LLM 调用的共享重试预算已耗尽。
var ErrRetryBudgetExhausted = errors.New("llm_retry_budget_exhausted")

// effectiveFirstTokenTimeout 返回单次尝试的首字节超时预算; <=0 表示显式关闭首字节超时。
func (c *Client) effectiveFirstTokenTimeout() time.Duration {
	if c == nil || c.FirstTokenTimeout < 0 {
		return 0
	}
	if c.FirstTokenTimeout == 0 {
		// 裸 &Client{...} 字面量构造未设置时同样落到 60s 收紧默认, 不留裸构造漏网路径。
		return DefaultFirstTokenTimeout
	}
	return c.FirstTokenTimeout
}

// effectiveRetryBudget 计算共享重试预算 (不含父 ctx deadline 截断); enabled=false 表示关闭。
func (c *Client) effectiveRetryBudget(ctx context.Context) (time.Duration, bool) {
	if c != nil && c.RetryBudget < 0 {
		return 0, false
	}
	if c != nil && c.RetryBudget > 0 {
		return c.RetryBudget, true
	}
	// 自动公式: max(120s, 剩余预算×0.15), 再封顶 DefaultRetryBudgetCap。
	rem := 600 * time.Second
	if dl, ok := ctx.Deadline(); ok {
		if left := time.Until(dl); left > 0 {
			rem = left
		} else {
			return DefaultMinRetryBudget, true
		}
	} else if c != nil && c.CallTimeout > 0 {
		rem = c.CallTimeout
	}
	budget := time.Duration(float64(rem) * DefaultRetryBudgetRatio)
	if budget < DefaultMinRetryBudget {
		budget = DefaultMinRetryBudget
	}
	if budget > DefaultRetryBudgetCap {
		budget = DefaultRetryBudgetCap
	}
	return budget, true
}

// sharedRetryDeadlineTime 把预算换算成绝对截止时间, 并与父 ctx deadline 取更早者。
func sharedRetryDeadlineTime(ctx context.Context, budget time.Duration, enabled bool) time.Time {
	if !enabled || budget <= 0 {
		return time.Time{}
	}
	d := time.Now().Add(budget)
	if pdl, ok := ctx.Deadline(); ok && pdl.Before(d) {
		d = pdl
	}
	return d
}

// sharedBudgetExpired 判断共享预算是否已到期 (父 ctx 取消单独由 ctx.Err() 判)。
func sharedBudgetExpired(sharedDeadline time.Time) bool {
	return !sharedDeadline.IsZero() && !time.Now().Before(sharedDeadline)
}

// clampFirstByteBudget 把单次尝试首字节预算钳制到共享预算剩余时间内。
func clampFirstByteBudget(fbBudget time.Duration, sharedDeadline time.Time) time.Duration {
	if sharedDeadline.IsZero() {
		return fbBudget
	}
	rem := time.Until(sharedDeadline)
	if rem <= 0 {
		return 0
	}
	if fbBudget <= 0 || rem < fbBudget {
		return rem
	}
	return fbBudget
}

// waitRetryBackoff 退避指定时长, 同时满足两条契约:
//   - 父 ctx 取消立即返回 ctx.Err(), 绝不睡满退避;
//   - 退避不得越过共享首字节预算 deadline: 若退避时长已达/超出剩余预算, 不睡
//     也不发起下一次注定超时的请求, 直接返回 ErrRetryBudgetExhausted。
func (c *Client) waitRetryBackoff(ctx context.Context, sharedDeadline time.Time, delay time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if sharedBudgetExpired(sharedDeadline) {
		return ErrRetryBudgetExhausted
	}
	if !sharedDeadline.IsZero() {
		rem := time.Until(sharedDeadline)
		if delay >= rem {
			return ErrRetryBudgetExhausted
		}
	}
	if delay <= 0 {
		return nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-timer.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// wrapSharedBudgetErr 把共享预算耗尽与最后一次上游错误拼在一起, 方便错误归因。
func wrapSharedBudgetErr(cause error) error {
	if cause == nil {
		return ErrRetryBudgetExhausted
	}
	return fmt.Errorf("%w (last error: %w)", ErrRetryBudgetExhausted, cause)
}

// firstLineResult 一次首行预读的结果。
type firstLineResult struct {
	line string
	err  error
}

// readFirstLineBudget 在 budget 内从 br 读第一行 SSE 文本 (含换行符)。
// 超时回调 onTimeout 负责取消 attempt ctx 并关闭 resp.Body, 使阻塞的 ReadString 立即退出;
// 结果 channel 带缓冲, 超时返回后读 goroutine 也能安全投递退出, 不泄漏。
// 调用方在成功后必须用 io.MultiReader(strings.NewReader(line), br) 继续读流, 保证字节零丢失。
func readFirstLineBudget(br *bufio.Reader, budget time.Duration, onTimeout func()) (string, error) {
	ch := make(chan firstLineResult, 1)
	go func() {
		s, err := br.ReadString('\n')
		ch <- firstLineResult{line: s, err: err}
	}()
	if budget <= 0 {
		r := <-ch
		return r.line, r.err
	}
	timer := time.NewTimer(budget)
	defer timer.Stop()
	select {
	case r := <-ch:
		return r.line, r.err
	case <-timer.C:
		onTimeout()
		return "", fmt.Errorf("%w: 等待响应正文首字节超过 %s", ErrFirstTokenTimeout, budget.Round(time.Millisecond))
	}
}

// isFirstTokenTimeout 判断错误是否来自首字节超时。
func isFirstTokenTimeout(err error) bool {
	return errors.Is(err, ErrFirstTokenTimeout)
}
