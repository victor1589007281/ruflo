# M0 契约验证与落地顺序

> 2026-12-15 实施记录。结论均来自当前仓库代码与可重复测试，不把 fake Host 的行为当成真实 `SessionManager` 的证据。

## 顺序与依赖

S1 身份 → S2 拓扑 → S3 占位释放 → S4 busy 唤醒 → S5 决策桥接 → S6 真实 Host 幂等。S3 的结论是 S4 的前提。

---

## S1 身份映射：webapp 会话与 sessionapi 会话

- **问题**：webapp 页面里的 claude 会话是否是 `pkg/sessionapi` 的 Spec-backed 会话。
- **方法**：读 `cmd/claude-go/main.go` 的 serve 装配、`pkg/sessionapi/api.go` 路由注册，以及 webapp 的 `backend/src/lib/claudeGoClient.ts` / 会话路由。
- **观察**：
  - webapp 自己的会话实体存于 webapp 的 `sessions` 表，经 RC 链路驱动；claude-go `POST /api/sessions` 是另一套由 `SessionManager`（`specs` + 内存会话）提供的 Spec-backed 会话。
  - 两者**不是同一存储、同一 id 集合**。
  - 但 `pkg/feishu` 的 `SessionHost()` 是 `/api/sessions` 的 Host 实现，且 `serve` 进程内注入的 `LocalExecutor` 也包装同一个 Host；webapp 侧核对员通过 HTTP 创建/读取同一 `verify-reviewer-<hash>` 会话，与图节点 `SessionBinding` 走同一个 SessionManager 身份和 Spec CAS。
- **判定**：S1 对「直接复用已有 webapp 页面会话」为**否**；对「场景 A 用固定核对员 sessionapi 会话（可由 webapp 审核页发起）与场景 B 图节点共享同一份 sessionapi 会话」为**是**。
- **回退/落地**：固定核对员不冒充 webapp 页面会话，而是独立创建 `verify-reviewer-<sha256(changeKey)[:12]>` Spec-backed 会话；webapp 通过 `POST /api/sessions`（`template=verify.reviewer`, `mode=create_only`, `cwd=repo_path`）进入同一个 CAS 身份。图节点和 webapp 的创建参数必须一致，否则 SpecHash 不同会 fail-closed `template_mismatch`。

## S2 拓扑：图 runner 与 SessionManager 的进程关系

- **问题**：`sessionNodeRunner` 能否拿到进程内 `sessionapi.Host`；多副本时单飞与 run 档案归谁。
- **方法**：读 `deploy/k8s/distributed.yaml`、`cmd/claude-go/main.go`。
- **观察**：
  - `deploy/k8s/distributed.yaml`：control-plane `replicas: 1`，worker `replicas: 2`。
  - `serve`（control-plane）进程内创建 `SessionManager`，并在 `feishu.NewBot` 之后装配 `agent.SetDefaultSessionExecutor(sessionapi.NewLocalExecutor(bot.Sessions().SessionHost()))`；图引擎的 session runner 运行在 control 进程，因此可以拿到本地 Host。
  - worker 是独立二进制，不装配本地 executor；跨 worker 的任务执行走 remote runtime，不会拿到 control 进程内单飞。
- **判定**：同进程成立（当前部署 control-plane 单副本）；多副本 worker 不改变「会话单飞只在 control 进程/SessionManager 内成立」这一事实。P0 交付 local executor。
- **回退/限制**：**单飞仅在单副本（control-plane replicas=1）内成立**。若 control-plane 扩到多副本，必须先实现 remote `SessionExecutor`（HTTP + runId 轮询/对账）再启用固定核对员；接口已保留 `SessionExecutor`，当前没有 remote 实现。若图任务被派到没有 executor 的进程，runner 返回明确失败 `session_executor_unavailable`，不会静默降级。

## S3 占位释放：Reserve → Run 后的释放

- **问题**：`SessionHost.Run` 是否释放占位；executor 的 defer 是否正确收口。
- **方法**：新增真实 `SessionManager` 集成测试 `pkg/feishu/session_host_cas_test.go`：
  - `TestSessionHostCreateIfAbsentAndReservationRelease`：CAS 创建/复用、hash 漂移与空 hash 返回 `ErrTemplateMismatch`、错误 runID 释放返回 `ErrReservationLeak`、正确释放幂等。
  - `TestLocalExecutorRealHostReservationReleased`：`NewLocalExecutor(host)` → `CreateIfAbsent` → `Reserve` → `Run` → `Release`，随后 1s 内再次 `Reserve` 同一 id 成功并得到新的 runID。
- **观察**：`SessionHost.Run` 自身不释放占位；本地执行器的 `defer Release`（含 panic/cancel 路径）在运行退出后释放；再次 Reserve 立即成功。
- **判定**：**通过**（无占位泄漏）。`Host` 实现 `sessionapi.ReservationHost`（`ReservedRunID`/`ReleaseReservation`），executor 对不匹配释放上报 `ErrReservationLeak` 并写 `node.session.reservation_leak` 观测，不破坏活动运行的单出口释放。

## S4 busy 唤醒闭环

- **问题**：`ErrBusy` → `ReviveAfter>0` → 引擎 run 内重派发与耗尽失败是否按预期工作。
- **方法**：`pkg/agent/session_node_test.go` 分为 runner 直调与真实图引擎两层，证据不混用：
  - `TestSessionNode_BusyFailFastAndRetryExhausted` 直接调用 runner，覆盖 `Wait=fail_fast` 直接 failed、`Wait=retry_or_fail` 的挂起次数、`ReviveAfter>0` 与耗尽时 runner 返回 failed `busy_exhausted`、`ReviveAfter=0`。
  - `TestSessionNode_BusyGraphEngine` 以 fake executor 驱动真实 `graph.Engine` + `MemoryJournal`：前两次 `ErrBusy` 后成功时实测 2s→4s 退避；持续 `ErrBusy` 时以 `MaxWaitSec=1` 夹紧等待并耗尽。两者都断言 `node.suspended(final=false)`、`node.revived` 次数/等待、最终 `completed` 或 `failed(busy_exhausted)`，以及无 `final=true` 的终局挂起。
  - `TestSessionNode_BusyBackoffCap` 以纯函数测试核对退避序列在 30s 封顶；`MaxBusyRetries=0` 默认取 `Suspend.MaxRevives`（缺省 `DefaultMaxRevives=3`），Validate 拒绝 `MaxBusyRetries > Suspend.MaxRevives`。
- **判定**：**通过**（证据层级为 fake executor + 真实图状态机）。真实 Host 的「正常完成 → 释放 → 可再次 Reserve」由 S3 集成测试覆盖；真实 `SessionManager` 在占用时返回 `ErrBusy` 再经图唤醒的端到端组合没有直接测试，不借 S3 释放测试冒称已覆盖。

## S5 决策桥接最小写入

- **问题**：普通节点挂起能否经 `PendingHuman` 列出、`RespondHuman` 响应，并进入 `NodeInput.Revive.Response`。
- **方法**：`pkg/graph/pending_bridge_test.go`：
  - `TestPendingWaitBridgeRespondAndReplay`：节点返回 `NodeResult.Pending` → suspend 写 `node.suspended`（含 pending/human 信息）与 `human.requested` → Replay 合并 Pending → `PendingHuman` 返回节点 → 首次 `RespondHuman` 后不再列出 → 重复答复仍不列出且最新答复生效 → 直接 Replay 模拟崩溃重建 → 新 Engine resume 后 runner 收到最新 `in.Revive.Response` 与完整 Pending；覆盖 Round/DeadlineAt 持久化与回放。
  - `TestReplayPendingNilForPlainHuman`、`TestReplayPendingNumericTolerance`：旧事件/数字字段兼容。
- **判定**：**通过**。`SuspendState.Pending`、`Revival.Pending`、Replay 合并两支已落地；`PendingHuman` 仍要求 `SuspendState.Human`，并排除已有 `HumanResponses` 的节点，同时保留 `Suspended/Pending` 供 resume 使用。`MaxDecisionRounds` 耗尽返回 `decision_exhausted`，过期返回 `decision_expired`。

## S6 真实 Host 幂等与对账

- **问题**：真实 `SessionManager` 在超时/重启/占位下，`Run` 结果是否可判定；`ambiguous_send` 对账能否只靠 run 档案与 trace 桶完成。
- **方法**：
  - 真实 Host：`TestLocalExecutorRealHostReservationReleased`（S3）只证明真实 `SessionManager` 完成一次 Run 后占位释放、1 秒内可再次 Reserve；该测试没有读取 run 档案，不能用来证明档案可读。
  - run 档案 API：`pkg/sessionapi/api_test.go` 的 `TestMessageIsAsyncAndReachableByRunID` 通过 fake Host + 真实 HTTP Server 轮询 `GET /api/sessions/:id/runs/:rid`，覆盖 running → completed 与 reply 回读。这是 **HTTP 档案机制 + fake Host** 的证据，不是 `LocalExecutor` 图侧真实 Host 的档案证据。
  - 图侧档案回退：同文件的 `TestLocalExecutorRunArchiveHTTPFallback` 以 fake Host + 真实 `LocalExecutor` + 真实 HTTP Server 覆盖 completed/failed/cancelled；断言 Server 私有 HTTP run 表为空，按 runID 查询只能命中 Host 侧 `RunArchive`，并核对身份、起止时间、reply/error。它证明图侧执行器到 HTTP 回退的档案机制，但仍不是 `SessionManager` 真实 Host 集成证据。
  - Fake/状态机：`TestSessionNode_InjectAttributionTokensUnknownLeakAmbiguous` 覆盖 `send_intent` 写入、`Tokens=nil` 时 `tokens_unknown`、超时/未知结果时 `ambiguous_send`（不自动重发）与阻塞 commit 的对账前状态。
  - 代码路径核对：`SessionHost.RunArchive()` 已把档案挂在真实 `SessionManager` 上；`LocalExecutor.Run` 在同一次 Host.Run 前后写 running/终态档案，并（Host 支持 `StreamHost` 时）经 `RunStream` 把流式事件写入归档事件缓冲、登记/清除可取消 ctx，HTTP `GET /api/sessions/:id/runs` 合并归档、`GET .../events` 回放/订阅归档事件、`POST .../cancel` 取消图侧运行，单 run `GET` 同样回退归档；`SessionHost.Trace(runID)` 读 `traceStore.ReadRun`，`Tokens(runID)` 经 `TokensFromTrace` 只汇总 LLM 调用。档案为进程内、每会话最多 200 条，不是崩溃后的持久档案。当前 S3 真实 Host 测试没有读取该档案，因此「真实 SessionManager + 图执行链 → HTTP 档案回读/取消」仍只有代码接入与 fake Host 集成测试，没有真实 SessionManager 的直接测试断言；真实崩溃对账也不因此记为已证实。
- **观察与判定**：
  - 真实 Host 的「正常完成 → 释放 → 可再次占位」**已由可重复集成测试证实**。
  - **未覆盖的边界**：没有在测试里注入真实 Host 的「ctx 超时但会话侧稍后完成」崩溃/重启场景，因此不能声称已完成真实 Host 的超时对账闭环。P0 对此采取 **at-least-once + fail-closed**：`node.session.send_intent` 持久化 `client_key=runId:nodeID:attempt`；超时/未知结果写 `node.session.ambiguous_send` 并置节点 failed，**不自动重发**；有未解决 ambiguous_send 时 CommitExecutor 拒绝提交。对账路径现已补齐：ambiguous 条目携带 sessionID/runID/attempt 元数据，图节点重入时若 executor 实现可选 `RunStateReader` 且 Host 侧 `RunArchive` 给出明确终态，则清理条目并继续——completed 直接返回归档结果不重发，failed/cancelled 作为新的 attempt 重发；缺失/仍 running/无 reader 时继续 fail-closed。进程级条目达到上限后不再扩表而是置 overflow 全局禁止会话发送与提交，绝不静默淘汰旧条目；进程内档案仍不能承担崩溃后的持久恢复，跨进程对账仍需后续持久对账收口。
  - 因此 S6 的「正常路径幂等/占位」为**通过**，「真实崩溃超时自动对账」为**部分/后置**，与回退策略一致：宁可失败不冒险重复发送。

---

## M0 退出条件核对

1. 六项均有结论并写入 `design/`（本文件与 `design/session-node-contract-notes.md`）。
2. 需要新增的导出 API 已落在地：`SessionExecutor`、`ReservationHost`、`Host.CreateIfAbsent`、`SessionHost.ReservedRunID/ReleaseReservation`、`SetDefaultSessionExecutor`。
3. S1 为部分否、S2 为单副本条件成立：R2 的 local 限制与 R7 的 change scope 设计已按实际记录（独立 `verify-reviewer-<hash>` 会话，按 changeKey 复用；缺少 changeKey 回退 global 并写 `scope_fallback`）。
4. S3–S6 探针保留：`pkg/feishu/session_host_cas_test.go`、`pkg/agent/session_node_test.go`、`pkg/graph/pending_bridge_test.go`、`pkg/agent/commit_executor_test.go`、`pkg/sessionapi/api_test.go`、`pkg/sessionapi/template_test.go`/`template_http_test.go`。
