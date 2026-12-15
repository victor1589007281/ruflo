# 会话节点状态机契约订正（复核轮补丁）

本文件是对会话节点状态机代码逐行复核后的订正，与 R3、R5 的验收口径一致。

## 订正一：busy 耗尽不能用「引擎把 suspended 转 failed」来表达

- 事实：引擎在唤醒额度用尽时是刻意不转失败的，节点留在 `suspended`，以免 fail 条件边误触发。
- 落地：`busy_exhausted` 由 **runner 自己** 返回 `NodeResult{Status: failed, Err: 含 busy_exhausted, ReviveAfter: 0}`。runner 读 `NodeInput.Revive.Count`（本次运行内已唤醒次数）与 `SessionBinding.MaxBusyRetries`（0 → `NodeSpec.Suspend.maxRevives()`，缺省 `DefaultMaxRevives=3`）比较；达到上限的那次执行直接返回 failed，不再返回 suspended。
- 防呆：`pkg/graph/validate.go` 的 `validateSessionBinding` 拒绝 `MaxBusyRetries > NodeSpec.Suspend.MaxRevives`（错误信息含 `max_busy_retries`），避免引擎先耗尽额度而节点又停在终局 suspended。
- 回归断言分为两层，不把 runner 直调冒充图引擎证据：
  1. `TestSessionNode_BusyFailFastAndRetryExhausted` 直接调用 runner，覆盖 fail-fast、重试次数、`ReviveAfter>0` 与最终 `busy_exhausted`，并确认 busy 路径不调用 `Run`。
  2. `TestSessionNode_BusyGraphEngine` 用 fake executor 驱动真实 `graph.Engine` + `MemoryJournal`：分别覆盖前两次 `ErrBusy` 后成功、持续 `ErrBusy` 耗尽；断言 `node.suspended(final=false)`、`node.revived` 的次数与等待时长、最终 `completed` 或 `failed(busy_exhausted)`，并断言全程没有 `final=true` 的 `node.suspended`。成功分支实测 2s→4s 退避，耗尽分支以 `MaxWaitSec=1` 验证单次等待夹紧。
  3. `TestSessionNode_BusyBackoffCap` 直接核对未夹紧序列 2s、4s、8s、16s、30s、30s，证明 30s 上限；这项是纯函数证据，不冒称引擎等待实测。

## 订正二：跨 run 决策轮次与截止时间需要 Replay 能读到的字段

- 事实：仅有事件 `data` 中的 `pending_kind/pending_round/deadline_at` 无法在 resume 时从 Replay 读回；必须由结构体字段承载并合并。
- 落地：
  1. `SuspendState` 增 `Pending *PendingState{Kind, Round, DeadlineAt, RequestID}`（`pkg/graph/journal.go`）。
  2. `Replay` 的 `EvNodeSuspended` 与 `EvHumanRequested` 两支从 `ev.Data` 合并 pending 字段，不依赖事件先后；兼容数字类型容差。
  3. `Revival` 增 `Pending *PendingState`，由 `reviveInput` 从 `rc.replay.Suspended[evID]` 带出。
  4. `PendingHuman` 只列出 `ss.Human` 且尚无 `HumanResponses` 的节点；答复后保留 `Suspended/Pending` 供 resume 恢复决策上下文，但不再把该节点列为待答（见订正三）。
- 回归测试：`pkg/graph/pending_bridge_test.go` 的 `TestPendingWaitBridgeRespondAndReplay`、`TestReplayPendingNilForPlainHuman`、`TestReplayPendingNumericTolerance`；决策轮次上限/过期由 `TestSessionNode_DecisionSuspendResumeRoundsAndExpiry` 覆盖。

## 订正三：已答复节点不能继续出现在 PendingHuman

- 事实：`human.responded` 写入 `HumanResponses` 后，节点尚未 resume，仍需要 `Suspended` 中的 `Reason/Pending`；直接删除整条挂起记录会丢决策轮次和截止时间。但原 `PendingHuman` 只看 `ss.Human`，导致已答复节点仍被平台反复列为待答。
- 落地：`PendingHuman` 在 `ss.Human` 之外再排除 `HumanResponses` 中已有答复的节点；`Replay` 保留挂起元数据与最新答复，由 `reviveInput` 在 resume 时一并交给 runner。该判断也覆盖答复先于 `human.requested` 落盘的时序。
- 回归测试：`TestPendingWaitBridgeRespondAndReplay` 现已覆盖「挂起后列出 → 首次答复后不再列出 → 重复答复仍不列出且最新值生效 → 直接 Replay 模拟崩溃重建 → 新 Engine resume 后收到最新 Response 与完整 Pending」。

## 复核后确认的既有结论

- `human.requested` 原先只在 human 节点写；桥接后在普通节点 `Pending != nil` 时也在 `onNodeSuspended` 写 `human=true` 与 `human.requested`，因此 `PendingHuman` 能列出它；答复到达后再由 `HumanResponses` 将其排除。
- `NodeInput.Revive.Response` 来自 `HumanResponses`，对任意 Kind 生效，答复续跑通道已存在。
- `Host.Run` 在 `pkg/feishu` 中明确不释放占位，释放的唯一出口是 `runSessionMessage` 收尾 defer 经 `beginSessionRun` 返回的 `endRun`；executor 因此在 defer 中显式 `Release`（并实现 panic/cancel 收敛），真实 Host 集成测试验证 Run 返回后 1 秒内可再次 Reserve 同一 id。

## 实现偏差记录

- `dev-flow` 的图校验拒绝环，故不能把 `verify` 直接连回 `develop`。当前实现使用显式条件边：`verify ok → commit`、`verify fail → rework`；`rework` 记录返工分支但不自动重新进入 `develop`。返工后的再开发由调用方以返工结论作为新目标重跑，或待引擎具备带条件 loop 重入后再替换为真正的回环。该偏差已在 `pkg/agent/workflow_dev_flow.go` 注释中说明。
- CommitExecutor 仅在 verify 产出最后一个独立判定词为 `PASS` 时允许提交；为 `FAIL` 时返回 `commit_verify_failed`，缺少 `PASS`/`FAIL` 时返回 `commit_verify_verdict_missing`，即使 verify 节点状态为 completed 也不放行。内置 dev-flow 默认 `RequireApproval=true`，且必须通过 `commit_paths` 或 override 显式声明 repo 相对路径白名单；同时校验 worktree 身份、无未解决 `ambiguous_send`、commitKey 幂等记录身份与并发锁。

## 边界收口（复核轮补丁二）

- **图侧 run 归档接入列表/SSE/取消**：`RunArchive` 除单 run `Lookup` 外提供 `List/Events/AppendEvent/SetCancel/Cancel`；`LocalExecutor` 写 running/终态档案时建立事件缓冲、登记可取消 ctx，并在 Host 支持 `StreamHost` 时把流式事件写入归档；终态记录幂等补 `run_done`。HTTP `GET .../runs` 合并 HTTP 表（同 runID HTTP 优先）与归档，`GET .../events` 在 HTTP 表未命中时回放/订阅归档事件，`POST .../cancel` 在 HTTP 表未命中时取消归档 run（终态幂等 `cancelled:false`）。回归：`TestGraphRunArchiveListEventsCancel`（真实 LocalExecutor + fake StreamHost + HTTP 服务）。
- **ambiguous_send 有界对账**：条目携带 `session_id/run_id/graph_run_id/node_id/attempt/marked_at`。重入时若 executor 实现可选 `RunStateReader` 且归档给出明确终态：completed 清理条目并返回归档结果且不重发；failed/cancelled 清理后可发新 attempt；缺失/仍 running 保持禁止重发。`globalAmbiguousSessionSends` 超过 `maxGlobalAmbiguousSessionSends` 后不再扩表而设置 overflow，全部会话发送与 commit 均 fail-closed，清理回落后解除。回归：`TestSessionNode_AmbiguousReconcileFromRunArchive`、`TestSessionNode_AmbiguousReconcileFailedAllowsNewAttempt`、`TestSessionNode_AmbiguousReconcileRunningStaysBlocked`、`TestSessionNode_AmbiguousRegistryOverflowFailsClosed`。
- **测试隔离**：`evolution_triad_test.go` 通过 `isolatedTriadEngine` 在测试进程关闭 `CLAUDE_GO_EXPERIENCE_STORE`，避免宿主配置 `agentdb` 时把共享库 191 条历史经验合并进空库断言；这是测试环境隔离修复，不改变生产共享经验库行为。
