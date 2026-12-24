# claude-go Agent Runtime 目标状态与沙箱扩展规划

> 版本：v2.0（结合 Kubernetes v1.38 Dynamic Containers 与 claude-go HEAD 重新审视）
> 日期：2026-12-23（v1.0/v1.1 成稿于 2026-12-13）
> 状态：**目标态规划，尚未实施（本次仅更新规划与开发拆分，未改 Go 代码、未操作任何 K8s 集群）**
> 依据：知识库「agent runtime」、claude-go HEAD `5261fb549`（分支 `vdocs`，codeintel 索引同步）源码核查、Kubernetes v1.38（commit `5a0d3e2fd9a4`）Dynamic Containers 源码核验与 `kind-dbk8s-net-exp` 实测报告
> 规划方式：**按最终态定义分层目标与分 Tier 验收口径 → 按最终态功能域（F1–F11）拆分开发 → 用并行轨道与阶段波次映射交付**

## 1. 结论与目标边界

**v2.0 结论：需要调整，而且是方向性收敛，不是小修小补。** v1.1 把“自研 Firecracker microVM + 快照 + UFFD”写成了唯一的远端强隔离终态，并假定热路径完全不碰 K8s 控制面。结合 K8s v1.38 的可复用 Pod 壳（Dynamic Containers, KEP-5972）以及 claude-go 最新源码，这个目标态过于单一、投入顺序也不经济。

调整后的目标态是：**一个统一的会话沙箱契约（SandboxService/Instance），下面挂分层多后端 Driver；主力快速启动路径优先复用 K8s v1.38 Warm Pod 壳（`k8s-dynamic-shell`），普通 Pod 后端（`k8s-pod`）作为所有集群可用的纯按需基线与回退，microVM（`microvm`）收敛为强 guest-kernel 隔离与亚百毫秒恢复的独立轨道；在决定是否自研整套 Firecracker 平台之前，必须先过 RuntimeClass（gVisor/Kata）对照决策门。**

### 1.1 v1.1 → v2.0 关键调整一览

| 调整点 | v1.1 的口径 | v2.0 调整后 | 理由（源码 / 实测依据） |
|---|---|---|---|
| 后端终态 | microVM 几乎是唯一目标终态，K8s 只是兼容后端 | 三类分层后端并存：`k8s-pod`（纯按需基线）、`k8s-dynamic-shell`（可信/同信任域快速主力）、`microvm`（强隔离与极致恢复轨道） | 同信任域 coding/build/test 需要亚秒级容器启动，但跨不可信租户时 microVM 或 Kata 新 Pod 才合适；v1.1 的 10ms 指标不能直接套给 K8s |
| K8s 在热路径的位置 | “领取、恢复、执行、释放不访问 K8s API”被写成通用约束 | 对 **microVM** Driver 成立；对 **k8s-dynamic-shell** Driver：走 apiserver `pods/dynamic` + kubelet/CRI，但**绕过 Scheduler 重新调度、不重建 Pod sandbox/IP** | KEP-5972 本质是 PUT 更新已绑定 Pod 的 `spec.containers`；kind 实测 PUT median 9.8ms，大头在 kubelet/CRI 启停（Running median 525.5ms） |
| 壳的复用与隔离边界 | Ready 池实例“用后销毁、跨租户干净复用”的统一假设 | 明确“壳”与“内容”分离：microVM 池只放从未承载租户的干净实例、用后销毁；K8s 壳**绝不跨信任域复用**，热路径用“空闲干净壳加新容器”，异步等旧容器退出与卷清理后才回池 | 同 Pod 动态容器共享 netns/IP/IPC；原子替换实测 median 2362ms 且新旧容器同时存活，不能作为跨会话隔离切换手段 |
| 性能目标 | 一套 10ms/150ms/500ms/50ms SLO | 拆成 `k8s-dynamic-shell` SLO、`microvm` SLO 和无池纯按需对照基线三张表；`release_ack` 与 `slot_recyclable` 分开计量 | kind 实测 warm 新增到 Running median 525.5ms、移除到 Terminated median 2154.7ms；把 API PUT 10ms 当沙箱可执行时间属于口径造假 |
| K8s 客户端实现 | 未明确，容易沿用 `K8SRunner` 拼 `kubectl` | 新建独立 `k8sclient` 窄客户端（REST PUT + watch + 原始 `/log` + 可选 exec），热路径禁止 `kubectl` 子进程 | `go.mod` 当前**无 `k8s.io/client-go`**；已移除容器 `kubectl logs` 客户端直接拒绝而原始 API 返回 200；`resourceVersion` 409 冲突与单调命名需要代码级状态机 |
| 工作区与凭证 | 自建一套 workspace 基座/delta 叙事 | 优先复用 `pkg/worker` 已验证的 `WorkspacePolicy`（pvc 双向握手 / git 分支接力）、`WorkspaceReport`、`ModelAlias` 凭证边界；再补动态 emptyDir + agent 同步 | 复用现成且已测过的逻辑，避免再造一套跨机 cwd 一致性协议 |
| 功能开发安排 | 按 M0–M6 单一时间线串行推进（microVM 视角） | 按最终态拆成 **F1–F11 功能域**（明确包/文件落点、接口、依赖、并行关系、验收门禁），组织成 **A/B/C/D 四条并行轨道 + Wave 0–4 波次** | 用户要求按最终状态功能拆分安排开发；同时避免 microVM 轨道阻塞“修好现有隔离与 Bash 裸跑”这类立即收益 |
| 执行入口覆盖 | 只点名 Bash、team-verify、command hook | 新增 `pkg/coder/verify.go:50` 裸 `exec.CommandContext`，以及 `ToolContext` 在 `runner.go:1172` 与 `edg.go:931` **两处**构造的注入盲区 | 源码核查发现的真实漏口：只接 team-verification 或只改一处 `ToolContext` 都会留下绕过沙箱的执行路径 |

### 1.2 目标范围

最终态的 claude-go 沙箱体系由以下五个部分组成，前四个属于会话沙箱数据平面，`worker` 放置平面并列存在、按需复用组件：

1. **统一会话沙箱契约（`pkg/sandbox` 扩展）**：`SandboxService`（会话级 Acquire/Get/Release + 兼容一次性 Run）、`Instance`（同一租约内多次 Exec/Files）、`Driver` + 显式能力接口与 `Capabilities`（含 `IsolationClass`、`TrustDomain` 亲和、池类型、Exec 传输）。`Runner` 保留为一次性执行兼容接口，不硬加生命周期方法。
2. **`k8s-pod` Driver（普通 Pod/Job，纯按需基线）**：基于正式 K8s 窄客户端重构 `K8SRunner`。不依赖任何 v1.38 Alpha 门控，在当前 claude-go 可用的所有 K8s 集群上提供真实容器隔离、完整 Cwd/Env/网络/PIDs 语义、正确退出码与可恢复清理。它是无池冷启动的真实对照基线，也是 `k8s-dynamic-shell` 在隔离等级不降低前提下的首选回退。
3. **`k8s-dynamic-shell` Driver（K8s v1.38 Warm Pod 壳，主力快速容器路径）**：预热常驻含 `supervisor` 锚点容器的普通 Pod 壳；会话到来时通过 `pods/dynamic` 往壳里加入全新的动态主容器与临时卷。**复用的是 Pod 壳（sandbox、netns/IP、IPC、固定 QoS/资源包络、节点绑定和 supervisor），不是复用已跑过别的任务的容器 rootfs。** 默认面向可信内部或同一团队/信任域的 coding、build、test、依赖安装等场景；镜像预拉、按信任域分池、同壳串行承载单个外部租户会话。
4. **`microvm` Driver（Firecracker/KVM，强隔离与极快恢复轨道）**：保留独立 guest kernel、File/mmap 快照恢复、reflink CoW rootfs、本地干净实例池、远端 L2/L3 缓存，UFFD 仍放在最后按需引入。**启动前必须先过 RuntimeClass 对照门**：如果 gVisor/Kata RuntimeClass 的新 Pod（或专属新壳）已满足跨租户威胁模型与延迟目标，优先复用 K8s 原生 RuntimeClass，不重复造 VMM 控制面。
5. **兼容与 Agent 放置平面**：`LegacyRunnerDriver` 适配 `process`（native/unsafe）、`native-cgroupv2`、`docker` 旧 Runner；`pkg/worker` 的 `k8s-job`（一个图节点一个 `claude-go-worker` Job）与常驻 worker Deployment 继续作为 **Agent 节点放置平面**（`agent.AgentRuntime` / `RuntimeRegistry`），通过统一契约/共享工作区组件与沙箱协同，但不冒充命令级毫秒沙箱。

### 1.3 非目标

- **不 fork、不修改 kubelet / kube-apiserver 源码，也不靠改 CRD 绕过 `pods/dynamic`。** K8s 侧只用上游门控与 RuntimeClass 配置；池的期望副本/水位第一期由 claude-go 控制面直接管理 Pod，不急着引入自定义 CRD 控制器。
- **不把 K8s Warm Pod 壳包装成“每容器独立内核/独立网络命名空间”的强多租户边界。** 跨不可信租户的硬隔离需求交给 `microvm` 或独立 RuntimeClass 新 Pod（新 Pod 壳）。
- **不把 `worker.k8s-job` 改造成毫秒级命令沙箱，也不强行把常驻 worker 当成单任务隔离沙箱。** 常驻 worker 解决“Agent 进程热启动”，命令沙箱解决“这条命令在什么边界里跑”。
- **不在 v2.0 阶段重写自研 VMM，不在本地路径上为了炫技强推 UFFD。**
- **不对受保护集群做任何实验**：`kind-hakit`、`kind-dbk8s-e2e` 以及 claude-go、logdb、memd/AgentDB 所在 K8s 集群一律不碰。功能联调如需真实 v1.38 Alpha，只能使用明确授权的非生产实验环境；性能门禁必须在专用候选节点池完成，不能用本机 kind 单次小样本顶替。

## 2. 现状基线与真正的差距

### 2.1 已有能力与可复用资产（截至 HEAD `5261fb549`）

| 现有组件 | 源码锚点 | 已具备的能力 | 目标态中的位置 |
|---|---|---|---|
| 一次性执行契约 | `pkg/sandbox/types.go:36`（`CommandSpec`）、`:104`（`Runner`） | `CommandSpec`、`CommandResult`、`ResourceLimits`、7 种 `FailureKind`、统一 `Runner.Probe/Run` | 保留为 `Exec` 的参数/结果基础；`NetworkDisabled` 增加三态表达 |
| 统一分派与防降级 | `pkg/sandbox/manager.go:26`（`DefaultManager`）、`:59`（`Manager.Run`） | `auto` 选择、显式 runtime、`RequireIsolation` + `AllowUnsafeFallback` 单向防降级 | 演化为注册表 + capability 路由；`Runner` 旧入口包成兼容门面 |
| 输出保护 | `pkg/sandbox/output_limiter.go` | 流式复制，总量/预览/落盘三档限额，超限 `FailureOutputLimit` | 直接复用于宿主侧（K8s agent 流、microVM guest agent 流） |
| 本地进程/Native/Docker | `process_runner.go`、`native_cgroupv2.go`、`docker_runner.go` | 进程组超时/输出限制、cgroup v2 memory/CPU/PIDs、Docker 一次性容器/禁网/cap drop/OOM 分类 | 本地兼容后端；Docker/native 可作本地开发回退，process 仅限显式 unsafe |
| 旧 K8s Job Runner | `pkg/sandbox/k8s_runner.go:16`、`61`、`189` | 一次性 batch/v1 Job、requests=limits、PVC `subPath`、非 root + drop ALL、TTL 字段 | **不能原样进目标态**；修复多处语义与清理缺陷后作为 `k8s-pod` 蓝本或重构依据 |
| 配置与全局开关 | `pkg/sandbox/config.go:112`（`Configure`）、`pkg/sandbox/manager.go:218` | 启动前全局配置（默认禁网、`RequiredForTeam`）；`Configure` 整体重建并替换默认 Manager | 新 `SandboxService` 采用不可变配置快照 + 实例句柄绑定，避免运行中途替换全局池 |
| 远程 worker 工作区与凭证 | `pkg/worker/workspace.go:54`（`WorkspaceMode` local/pvc/git）、`:143`（`WorkspacePolicy`）、`pkg/worker/protocol.go:95`（`ModelAlias`）、`pkg/worker/gitws.go` | PVC 双向握手文件（`.ctl`/`.worker` 回执）、git 分支接力与 `WorkspaceReport`、模型只传别名不传 API key、队列能力标签路由 | 直接复用/抽取为 F7 工作区与凭证子系统，不重新发明跨机 cwd 一致性协议 |
| Agent 放置接口 | `pkg/agent/runtime.go:131`（`AgentRuntime`）、`:141`（`Placement`）、`:158`（`RuntimeRegistry`） | `Execute` 流式 `NodeEvent`、`Require/Prefer/Affinity(team)` 放置；当前默认 `memRuntimeRegistry` 是**进程内存**注册表（`:177`） | `worker.k8s-job`/常驻 worker 继续使用；沙箱池目录另建按持久租约管理，不混用这张内存表 |
| 会话与身份上下文 | `pkg/tool/tool.go:169`（`ToolContext` 含 `SessionID`/`OwnerID`/`Team`/`Role`） | 身份来自鉴权 ctx（`OwnerFromContext`），不由模型输入自报 | 注入 `SandboxService` 入口后，填进 `AcquireSpec.TenantID/SessionID/Team/TrustDomain` |
| 包依赖方向 | `go list -deps ./pkg/sandbox` | `pkg/sandbox` 只依赖 `types/api/metrics/logging/textutil/trace/degeneration`，**不依赖 `pkg/tool`/`pkg/agent`/`pkg/engine`** | `ToolContext` 可安全引用窄执行接口（放在 `pkg/tool` 用基本结构定义或引用 `sandbox`，不成环）；严禁 `sandbox` 反向 import `engine/tool` |
| K8s 客户端依赖现状 | `go.mod`（`go 1.26`） | **没有 `k8s.io/client-go`、`k8s.io/api`、`k8s.io/apimachinery`**；`K8SRunner` 与 `k8sjob.go` 均 shell out `kubectl` | F4 必须先做客户端选型 ADR；动态换壳热路径禁止每次 spawn `kubectl` |

### 2.2 真实调用链与隔离边界（最新行号复核）

静态调用链与 codeintel `find_refs` 核对发现：**claude-go 今天没有任何一条通用 LLM Bash 路径真正跑在隔离沙箱里**，且存在一个完全绕过 `pkg/sandbox` 的验证执行点。`go test ./pkg/sandbox` 虽通过（本次复核 `ok ... 0.017s`），但现有 K8s 测试主要测 manifest/临时文件，不等于真实集群隔离验收。

| 调用链 | 真实现状（精确锚点） | 对规划的影响 |
|---|---|---|
| 通用 Bash | `BashTool.Call` 在 `pkg/tool/builtin/bash.go:172` 固定调用 `sandbox.RunProcessGuarded`（定义于 `pkg/sandbox/manager.go:252`），直接创建 `ProcessRunner`，绕过 `DefaultManager()`；实际恒为 `process-unsafe` | **F2 最高优先级**：改为经 `ToolContext`/Engine 注入的 `SandboxService` 或窄执行接口；带身份、按 `TrustDomain` 选后端 |
| Team build/test/E2E | `runLimitedCommandWithNetwork`（`pkg/agent/workflow.go:2965`，`DefaultManager().Run` 在 `:2985`）用 `Purpose:"team-verification"` 与 `networkDisabled=true`；包内直接调用点在 `:2960`、`:3072`、`:3142`；`RequiredForTeam` 控制强制隔离 | 首个迁移到会话门面并接入 `k8s-dynamic-shell` 的生产场景；注意传入的 `cwd` 是**控制面本地路径**，K8s 后端必须映射 PVC/git 工作区，不能照搬字符串 |
| Command hook | `pkg/hooks/hooks.go:803` 调 `DefaultManager().Run`，但显式 `Runtime:"process"` 且 `AllowUnsafeFallback:true` | 属于显式本地钩子；若配置要求隔离必须拒绝或显式改写，保持“隔离只能加强不能削弱” |
| Coder 验证命令 | `pkg/coder/verify.go:50`：`exec.CommandContext(cctx, v.Cmd[0], ...)` + `os.Environ()`，**完全不走 `pkg/sandbox`**；类似本地直 exec 还有 `editguard.go:77`（py_compile）、`gitinspect.go:245`（只读 git 查询） | 新增进 F2 执行点清单：不可信/远程代码验证命令必须走沙箱策略；只读内省/语法检查分级分类，禁止默认继承全套宿主凭证环境 |
| `worker.k8s-job` | `pkg/worker/k8sjob.go:3-65`：入队 stage 任务后创建一个跑 `claude-go-worker --claim` 的完整 Job，冷启动十几秒到分钟级；靠 `ActiveDeadlineSeconds` + `TTL` + 主动删 + 连续两次坏状态判死 | 继续作为图节点 Agent 放置平面；其防多重重试（`backoffLimit:0`）、ActiveDeadline/TTL、PVC 握手与失败归因值得 F5/F6 借鉴 |
| 常驻 worker | 进程常驻、注册心跳后拉任务，毫秒级是任务分发延迟，不是隔离环境创建延迟 | 不作为命令沙箱池的替代指标 |

`K8SRunner` 本身在源码级复核中还暴露出 6 个必须在 F5 修复的具体问题（`pkg/sandbox/k8s_runner.go`）：

1. **清理命名空间错配 bug（`:102-104` vs `:195`）**：Job manifest 用 `firstNonEmpty(kcfg.Namespace, "claude-go-sandbox")`，而 defer 清理用裸 `CurrentConfig().K8S.Namespace`——未显式配置 namespace 时，创建落在 `claude-go-sandbox`，删除却落到 kubeconfig 当前 namespace（`kubectl -n ""` 视为当前上下文命名空间），**直接漏删 Job**。
2. **每次 Run 都跑未缓存 Probe（`:63`）**：直接调用 `r.Probe(ctx)` 而非 Manager 的 `m.probe`，每次都 fork `kubectl version --client=true`（`:34`），给每条命令白白加上百毫秒进程与 CLI 开销；Probe 结果本身无 TTL（Manager 层缓存是进程内永久缓存，运行时会话恢复后仍拿旧状态）。
3. **`Cwd`、`Env`、`NetworkDisabled` 未忠实映射（`:214-238`）**：`workingDir` 恒为 `WorkspaceMountPath`（忽略 `spec.Cwd`）；容器未写 `env`（忽略 `spec.Env`）；未配 NetworkPolicy（忽略 `NetworkDisabled`，默认配置里 `NetworkDisabled=true` 在这条链路上是假的）；未配 PIDs 限制，所以 `CanPids=false` 是诚实的，但 3.5 节的 PIDs 门禁在它上面不能通过。
4. **日志与退出码处理不严谨（`:129-163`）**：`kubectl logs` 故意用 `context.Background()` 且 `logs.StdoutPipe/StderrPipe` 后未对 `logs.Start()` 失败做告警；kubelet/容器真实退出码丢失，失败统一硬编码 `ExitCode = 1`。
5. **默认超时陷阱（`:107-110`）**：`CommandSpec.normalized()` 已把 `Timeout<=0` 补成 30s，因此 `Limits.Timeout` 永远 >0；一旦用户只想跑长任务而忘了传超时，30s 兜底会直接杀 Job，需在新契约里显式区分“继承默认”和“会话级默认”。
6. **manifest 依赖手写 `map[string]any`（`:188`）**：字段名/层级拼错只能到 `kubectl apply` 才暴露；换成 `k8s-dynamic-shell` 的 `pods/dynamic` 更新时，还需要处理 `resourceVersion`、`status` 剥离、卷名/挂载保留、五类动态卷与六条 422 约束，继续拼裸 map 风险高。

另有三项全局性结论保持不变：`RequiredForTeam=true` 只保护经过 team-verification 的命令，不等于所有工具已隔离；`NetworkDisabled` 在 `types.go:140-144` 是单向 bool（只能 false→true，调用方无法显式覆盖配置的 true），所以新契约需要三态 `NetworkMode`；`pkg/metrics/prom_registry.go:587` 的 `sandbox_setup_ms` 和 `:620` 的 `sandbox_cleanup_failed_count` 已注册，但 `pkg/sandbox` 目前没有发出对应观测点。

### 2.3 不能靠新增一个后端解决的缺口

| 缺口 | 当前约束 | 目标态必须补齐 | 归属功能域 |
|---|---|---|---|
| 会话生命周期 | `Runner` 只有 `Probe/Run`，无持久实例、无 pause/resume、无会话内多次 Exec | `SandboxService` + `Instance` + 分能力接口（`PauseResumer` 等）；`LegacyRunnerDriver` 兼容 | F1 |
| 入口旁路 | Bash 走 `RunProcessGuarded`、`coder/verify` 直接 `exec`、EDG/主循环两处构造 `ToolContext` | Engine 统一注入窄接口；两处 `ToolContext` 与 team/hook/verify 全部收口；防静默回退 | F2 |
| 所有权与崩溃恢复 | 单次 defer 清理（且 K8s namespace 还有 bug）+ 只清 Docker 的 `sandbox cleanup` | SQLite/事务型租约账本、lease epoch fencing、幂等键、启动/周期 reconcile、跨后端统一 reaper | F3 |
| K8s API 客户端与特性探测 | 无 client-go；全靠 `kubectl` 子进程；不知道节点是否开 Alpha 门控 | REST+watch 窄客户端、`pods/dynamic` 冲突重试、原始 `/log` 读取、节点 `status.declaredFeatures` 与 CRI 特性真实 canary 探测（带 TTL） | F4 |
| Warm 壳池与换壳状态机 | 不存在 supervisor、壳池、单调命名、状态回收与卷卸载确认 | 专用 supervisor agent（共用 Exec/Files/心跳协议）、按信任域分桶的空闲干净壳池、退出确认前不回池、10 状态上限前日志归档 | F6 |
| 工作区跨机一致性 | 本地 `cwd` 与远端容器内路径割裂；PVC 不能通过 `/dynamic` 动态加挂 | 复用/抽取 `pkg/worker` PVC 握手与 git 模式；壳创建时预挂 PVC 或动态 emptyDir + 基座缓存 + agent delta；generation 隔离 | F7 |
| 网络安全与准入覆盖 | `pods/dynamic` 通用 fail-closed 准入仍是上游 TODO；默认 admin/edit/view 不含 `pods/dynamic` RBAC | 三态 `NetworkMode` 落地矩阵、egress proxy/Secret Broker、显式覆盖 `pods/dynamic` 的 VAP/static admission + 最小 RBAC 拆分与真实拒绝 canary | F8 |
| 分布式控制面 | 单进程 Manager；`memRuntimeRegistry` 仅内存 | 第一阶段直接用 K8s Scheduler 放壳、claude-go 维护壳池账本与配额；规模证明需要后再上 Gateway/Redis 目录（microVM 独立轨道另行） | F9 |
| 强隔离威胁模型 | K8s 普通容器共享宿主内核；同壳共享 netns/IPC | RuntimeClass（gVisor/Kata）新 Pod/新壳对照门禁先行；不足时才启动 microVM 平台投入 | F10 |
| SLO 与观测口径 | `CommandResult.Duration` 混合一切；K8s 各阶段不可见 | 分层 SLO（K8s Shell / microVM / 无池对照）、分阶段直方图、Prom label 白名单、固定基准 manifest | F11 |

### 2.4 对原笔记与 v1.1 口径的修正

1. **“独立内核”不等于没有共享攻击面**（原口径保留）：microVM 有独立 guest kernel，但仍共享宿主 Linux/KVM、Node Agent 与 VMM 供应链，jailer/seccomp/cgroup/补丁治理不可省。
2. **“VMM 开销 <5MiB”不能写成整沙箱内存**（原口径保留）：不含 guest 私有脏页、共享 page cache、rootfs、网络与缓存。
3. **“池内 10ms”不能掩盖工作区同步，也不能掩盖后端差异**：10ms 只属于 microVM 干净实例池领取；K8s Warm 壳领取的合理量级是亚秒到约 1 秒（预拉镜像下目标 p99 <2.0s），因为 kubelet/CRI 真实创建并启动一个容器需要数百毫秒。
4. **“杀进程/PUT 删除即释放成功”不够严谨**：统一拆成 `release_ack`（fence 新请求 + 执行面停止接收新命令并确认终止指令已生效）与 `slot_recyclable` / `Collected`（K8s 侧旧容器确认 Terminated 且卷清理完成、壳可再派下一租约；microVM 侧 VMM 退出、磁盘/netns 清尾完成）。
5. **v1.1 “K8s 绝不进热路径”是 microVM 专属不变量，不是全平台公理**：K8s Driver 本就走 apiserver/kubelet/CRI，性能优化方向是消除重复的 Pod 调度、CNI/sandbox 建立与镜像拉取，并用 watch 驱动状态机，而不是假装 apiserver 不存在。
6. **v1.1 “Ready 池清洗后复用”对 K8s 壳必须收紧**：microVM 池仍是“从未承载租户的干净实例、用后销毁”；K8s Warm 壳因为 shell 本身跨会话存活且共享 netns/IPC，必须加“信任域绑定 + 旧容器退出与卷状态清零确认”两道锁。

## 3. 目标态验收口径

### 3.1 两套测量环境，分别出报告

`k8s-dynamic-shell` 与 `microvm` 的底层原语完全不同，必须分开定义参考环境、分开跑基准、分开发布数字，禁止拼一张“端到端最快榜”。所有基准落一份 `benchmark-env.json`（或 `.yaml` manifest），写明环境指纹、镜像 digest、门控状态、负载轨迹与样本量。

- **K8s 参考环境（K-R1 等级，建议目标）**：
  - 专用非生产节点池（≥3 个 worker 节点，单节点 ≥32 核 / 128GiB 起步，cgroup v2，NVMe 本地盘）；kube-apiserver、kube-controller-manager、kube-scheduler 与各 kubelet 显式开启 `DynamicContainers`（使用动态卷时再开 `DynamicNodeLocalEphemeralVolumes`），节点 `status.declaredFeatures` 实测包含对应特性。
  - 容器运行时 containerd（版本钉入 manifest），CRI 支持情况（`NetworkIsolatedPods` 需 CRI 支持 `pod_network_isolated`、`PerPodPIDLimit` 需 cgroup v2、`SecurityProfileOCI` 需 CRI `seccomp_profile_oci`）逐项探测并如实记录，未支持不谎报。
  - 集群准入：VAP/PodSecurity 与 Webhook 的 `pods/dynamic` 覆盖已用真实请求验证；`pods/dynamic` 专用 RBAC 生效；`automountServiceAccountToken: false` 的壳模板实测 token 卷不存在。
  - 基准负载期间节点非测试占用 <10%，保留 ≥20% 可分配 CPU/内存头部空间；**绝不在共享生产控制面上跑满并发压测，绝不碰受保护集群**。
  - 本机已有的 `kind-dbk8s-net-exp`（v1.38.0、containerd 2.3.1、两个门控开启，1 控制面 + 2 worker）只用于 Wave 2 早期功能联调与 smoke；它跑在 Docker 容器里、共享宿主机内核、网络与 IO，**不作为生产 SLO 签发环境**。
- **microVM 参考环境（R1 等级，沿用 v1.1）**：x86_64、32 物理核 / 128GiB、KVM、cgroup v2、本地 NVMe（4KiB 随机读 p99 ≤200µs、顺序读 ≥3GiB/s）、XFS/Btrfs reflink canary 真通过、到同 AZ L2 ≥10Gbps 且 RTT p99 ≤0.5ms；宿主内核、CPU model/模板、Firecracker digest、guest kernel、initrd 与 rootfs digest 全部钉死，同一宿主内核/CPU 池内恢复。ARM 或异构内核池另立等级。

### 3.2 分层最终 SLO（全部为目标，不是当前实测）

下面三张表互不等价。每个延迟目标都明确“起点事件 → 就绪条件”，端到端从 `SandboxService.Acquire` 入口计到就绪条件完成，不用内部片段冒充。`release_ack` 与 `slot_recyclable` 分开定义，使“快速释放反馈”与“壳真正可安全复用”互不污染。

#### 表 A：`k8s-dynamic-shell` Tier（K-R1 环境，标准负载 KS-T1 + S-K8S 镜像已预拉）

| 指标 | 起点 → 就绪定义与前提 | 目标（工程发布门禁） |
|---|---|---|
| `k8s_shell_acquire_warm`（核心） | 从已预热壳池选到**同信任域且无运行中用户容器**的空闲壳开始，到 `pods/dynamic` PUT 提交的新容器 `Running`、本次新增动态卷 `HostMounted`、且通过 supervisor/agent 的就绪 RPC（在目标容器或指定工作区完成一次轻量握手）并绑定新 lease epoch | **p50 < 800ms / p99 < 2.0s**（c=50 领取请求在途，池容量充足，镜像预拉，K8s 工作区为预挂 PVC 或动态 emptyDir） |
| `k8s_shell_put_stage`（子阶段观测） | 发出 PUT `/pods/{name}/dynamic`（含 409 GET 重试，单独标注重试次数）到收到 200 响应 | p99 < 60ms（不含 409 重试时 p99 < 40ms）；只作诊断，**绝不当沙箱启动 SLO** |
| `k8s_exec_in_session`（后续会话内 exec 控制开销） | 已 Active 的动态容器内，从调用 `Instance.Exec` 到 agent 回传进程启动帧（不含命令自身运行耗时），网络为普通 Pod 网络 + supervisor 主动外连长连 | **p99 < 30ms**（c=50）；若走 `pods/exec` 兜底通道，单列目标 p99 < 150ms，不混算 |
| `release_ack`（释放快响应） | `Release` 请求进入服务到旧 lease epoch 已失效（新 exec 一律拒绝）、supervisor/控制通道停止派发该会话任务、终止指令已下发 | **p99 < 100ms**（c=50） |
| `slot_recyclable`（壳可再派下一租约） | 从发起 Release 到旧动态容器确认 `Terminated` 且 CRI 侧已退出、本次会话动态卷完成卸载/清理确认、残留状态检查通过、壳重新进入 `IdleClean` 可领取表 | **p99 < 4s**（同池清理并发 ≤20；参照 kind 移除 median 2.15s、带卷场景约 2.89s 后的工程上限） |
| `shell_pool_hit_ratio`（干净壳命中率） | 第 3.4 节 K-Warm 到达轨迹（平均 1 acquire/s、租约均值 30s、固定信任域/工具镜像集合、min/max 配置固定，30min）下，走了 `acquire_warm` 路径且未新建壳 Pod 的请求比例 | **>90%**（低于 90% 说明补壳/退役节奏或分桶设计有问题；后续实测后再评估是否提到 95%） |
| 工作区附加口径 | `WS-D-K8S`：PVC 已预挂且命中仓库基座 + ≤4MiB delta 同步到可见；`WS-F-K8S`：1GiB 全量仓库同步/hydration | `WS-D-K8S` 并入 `k8s_shell_acquire_warm` 时必须单列“含基座同步”变体，目标 p99 < 3.0s；`WS-F-K8S` 单独目标 p99 < 10s（同 AZ ≥10Gbps 内网） |

#### 表 B：无池纯按需对照基线（每次基准必须同时报告，回答“不建池有多慢”）

| 指标 | 就绪定义与前提 | 目标 |
|---|---|---|
| `ondemand_k8s_pod_ready`（`k8s-pod` 不建池） | 从 `Acquire` 到新建普通 Pod/Job 被 Scheduler 绑定、`Running`、容器内 `cwd` 与工作区卷可用 | 预拉 S-K8S 镜像下 **p99 < 5s**（K-R1 环境；kind 小镜像未加压 median 1186.6ms 仅作下限参考）。镜像未预拉的冷拉场景另报 `ondemand_k8s_image_coldpull`，对压缩体积 ≤300MiB 的标准工具链镜像目标 p99 < 20s（≥10Gbps 节点到镜像仓库） |
| `ondemand_microvm_restore`（有模板快照但节点池不预热、无 Ready 实例） | 目标节点无 Ready 实例，现场做本地 File/mmap 恢复快照到 guest ready 且 `true` 成功（T1 全 L1 命中） | 即表 C 的 `restore_local`（p99 < 150ms, c=1）——microVM 的“不建池但仍用快照恢复”基线 |
| `ondemand_microvm_coldboot`（microVM 无快照冷 boot） | 从模板 rootfs 冷启动 microVM 到 guest agent ready（不走快照） | 工程目标 p99 < 3s（T1、L1 命中）；首版微 VM 实现若未达此值，在 ADR 中按实测基线修订，**绝不用 150ms 快照恢复数字冒充冷 boot** |

#### 表 C：`microvm` Tier（R1 环境，T1 模板，原 v1.1 SLO 完整保留且只对 microVM 生效）

| 指标 | 就绪定义与前提 | 最终目标 |
|---|---|---|
| `pool_acquire_empty` | 干净 microVM 已恢复；guest agent RPC 可用；空工作区；池有余量；同 AZ | p99 < 10ms，c=50 |
| `pool_acquire_workspace` | T1 + WS-D；节点已有 workspace 基座，增量 ≤4MiB，CoW 克隆和 guest 挂载均完成 | p99 < 50ms，c=50 |
| `restore_local` | L1 memfile/vmstate/rootfs 全命中；恢复钩子完成；执行 `true` 成功（c=1 本地恢复，也即不预热时的无池快照恢复基线） | p50 < 60ms / p99 < 150ms，c=1；p99 < 300ms，c=50 |
| `restore_remote_cold` | T1；节点无 L1，L2 在同 AZ，热工作集 ≤128MiB；走热页预取/UFFD，guest ready 且 `true` 成功 | p99 < 500ms，c=1 |
| `pool_replenish` | T1；补货请求到新的干净实例进入 Ready，L1 命中，最多 10 个并发补货 | p99 < 1s，且在线实例 SLO 不回归 |
| `release_fast`（microVM 两段释放的前段） | 新 exec 已被 fencing；VMM 退出已确认；容量记账已释放 | p99 < 50ms，c=50 |
| `template_build` | 冷启动、依赖安装、探针、快照、fsync、manifest 上传 | p95 ≤10min，不在在线关键路径 |
| `pool_hit_ratio` | 第 3.4 节固定到达轨迹、模板集合和容量配置 | >95%；空环境与 WS-D 分开报告 |
| 正确性 | 同模板批量克隆的身份、随机标识、网络与旧连接检查 | 10,000 次克隆无重复身份、无跨租约数据、无旧连接复用 |
| 长稳（两 Tier 通用） | 混合领取/执行/暂停或重放/释放、控制面与节点故障注入、缓存与壳池回收 | 7×24h 无无主 VMM、无孤儿壳 Pod/Job/容器、无残留动态卷挂载、无跨租约数据泄漏 |

### 3.3 容量口径

**microVM 节点容量**（按真实工作集测量，不按 VMM 进程数估算）：

```text
microVM 节点可用内存
  = 共享 memfile page cache 工作集
  + Σ(每实例私有脏页 + VMM/guest agent/网络开销)
  + rootfs/workspace 缓存
  + 节点代理与系统安全余量（≥20%）
```

每个 microVM 模板必须发布 `shared_working_set`、`private_dirty_p50/p99`、`restore_private_growth_5min` 和实测密度。

**K8s Warm 壳容量**（额外受 Pod 固定包络、QoS 与“退出中的旧容器重叠”约束）：

```text
壳节点可承载的活跃壳预算
  ≤ min(
      节点 allocatable × (1 - 20% 安全余量) - 系统/supervisor/其他负载预留,
      Σ 各空闲壳基础占用(supervisor + Pod 基础开销) + Σ 活跃壳目标容器包络峰值
    )
约束：
  - 壳模板在创建时固定 QoS（推荐 Guaranteed 或固定比例的 Burstable），运行期绝不尝试改 QoS（必 422）；
  - 若使用 Pod 级 spec.resources（KEP-2837，v1.38 GA），壳级预算必须 ≥ 同时存活动态容器请求之和；
  - “清理中但未 Terminated 的旧容器”仍占内存/CPU 配额与进程表，在 slot_recyclable 前一律算占用；
  - 禁用把原子替换默认化：替换同时存在新旧两套进程，容量按两份峰值预留，所以常规路径坚持“空闲壳加新容器 + 后台清旧”。
```

壳池规格在配置中显式声明：`pod_requests/limits`（壳级）、`dyn_container_requests/limits`（默认 1C/2GiB req、2C/4GiB limit 的 KS-T1 参考负载）、`min_idle_shells_per_trust_domain`、`max_shells_per_node`、`max_concurrent_cleanups_per_node`。任一池的水位和占用都按 `TrustDomain + toolchain_digest + network_mode + runtime_class` 维度统计。

### 3.4 性能目标的标准负载

只有时间数字不够验收，必须同时固定负载、镜像与工作区。**K8s 负载与 microVM 负载用不同代号，避免 T1 一词混用。**

**microVM 标准负载（沿用 T0/T1/T2 + WS-D/WS-F）**

| 负载 | Guest 规格 | rootfs | Ready 前热工作集 | 用途 |
|---|---|---|---|---|
| T0 | 1 vCPU / 512MiB | 512MiB | ≤32MiB | 轻量命令、密度上限 |
| **T1（microVM 默认）** | 2 vCPU / 2GiB | 2GiB | ≤128MiB | 默认 coding/test 模板，microVM 未另注 SLO 用它 |
| T2 | 4 vCPU / 8GiB | 8GiB | ≤512MiB | 大构建模板，单列性能目标，不与 T1 混算 |

- `WS-D`：节点已命中仓库基座 + ≤4MiB delta（进入 50ms 目标）；`WS-F`：1GiB 完整仓库 hydration（单列 p99 <5s，不计入空环境领取）。
- microVM 到达轨迹：单节点平均 1 acquire/s，租约均值 30s，最多 5 个 T0/T1 模板 revision，峰值并发 50，持续 30min；固定轨迹命中率要求 >95%。

**K8s 标准负载（KS-T1 + S-K8S + K-Warm 轨迹）**

| 项目 | 基准要求 |
|---|---|
| 工具镜像 `S-K8S` | 标准 coding 工具链镜像（如预装 git/go 或 python 的精简镜像），压缩后 **≤300MiB**、解压后 ≤1GiB，固定 `image@sha256:...`，节点已通过预拉 Job/DaemonSet 放入 containerd；基准同时保留一组“故意不预拉”的冷拉对照组 |
| `supervisor` 容器 | 极小静态 Go 二进制（<30MiB），RSS 稳态目标 ≤50MiB，负责探活、日志与执行通道、会话路由与清理回报；不是沙箱用户命令的执行容器（用户命令跑在动态加入的新容器里，或按明确模式在 supervisor 托管的子进程中运行——**默认模式：动态新容器内运行**） |
| KS-T1 动态容器规格 | `requests: {cpu: "1", memory: "2Gi"}`，`limits: {cpu: "2", memory: "4Gi"}`，`terminationGracePeriodSeconds: 5`（配合优雅 SIGTERM，避免硬拖满宽限期）；若要求 `slot_recyclable` p99 <4s，实测宽限期后调整并钉入 manifest |
| 工作区模式 | 三种分开报告：`WS-K8S-PVC`（壳预挂 RWX PVC，按会话子目录/握手隔离）、`WS-K8S-GIT`（动态 emptyDir 挂 `/workspace` + git/agent 注入基座）、`WS-K8S-DIRTY`（禁止跨信任域，仅记录压力边界）。前三种模式中“已命中仓库基座 + ≤4MiB delta”的就绪变体统称 `WS-D-K8S` 口径，用于 §3.2 表 A 的附加目标 |
| K-Warm 到达轨迹 | 壳池按 ≥3 个信任域桶配置（非均匀到达，最高桶占 50% 流量，专门暴露“池子总量够但单桶缺干净壳”的问题）；平均 1 acquire/s、租约均值 30s（含长尾 P95=120s）、稳态峰值并发 50、持续 30min；池 min_idle/max 按 KS-T1 固定 |
| 冷拉与门控对照 | 开启与关闭 `DynamicNodeLocalEphemeralVolumes`、开启与关闭 RuntimeClass=gVisor/Kata、预拉与冷拉分别成组报告 |

**通用统计纪律**：每个延迟门禁至少 1,000 个有效样本并给 p99 的 bootstrap 95% 置信区间（n 不足以支撑稳定 p99 时同时报样本数与 max，禁止只拿 n=20 的 p99 签发生产结论）；失败请求计入尾延迟（不能剔除超时/失败样本只算成功值）；禁止在共享节点上用 `echo 3 > drop_caches` 清全机 page cache，清缓存只针对测试目录/测试命名空间或 cgroup 粒度；基准过程中同步记录 apiserver、etcd、kube-controller-manager、kubelet 的 CPU 与请求速率。

### 3.5 可执行的性能发布门禁

下表与第 3.2 节共同构成性能验收。**任一正确性门禁（第 12 节）失败时，性能结果无效。** K8s Tier 与 microVM Tier 各自执行；跨 Tier 对比必须写明隔离级别（`IsolationClass`）和信任域模型。

| Tier / 类别 | 条件 | 发布目标 |
|---|---|---|
| K8s：warm 池领取 | 表 A `k8s_shell_acquire_warm`，K-Warm 轨迹与稳态 c=50 | p50 < 800ms / p99 < 2.0s；同时给出含 `WS-D-K8S` 变体 p99 < 3.0s |
| K8s：API PUT 与冲突 | `pods/dynamic` PUT，单写者每壳状态机 + 409 自动 GET 重试 | 非冲突 PUT p99 < 40ms；409 后 3 次内收敛 ≥99.9%；0 次静默覆盖他人更新 |
| K8s：释放与回收 | `release_ack`（c=50）/ `slot_recyclable`（同池清理并发 ≤20） | `release_ack` p99 < 100ms；`slot_recyclable` p99 < 4s |
| K8s：会话内 exec 控制面 | 已 Active 容器执行 `true`，走 supervisor 长连通道 | 控制面开销 p99 < 30ms（端到端命令耗时另列）；`pods/exec` 兜底 p99 < 150ms |
| K8s：池命中率与回退真实性 | K-Warm 固定轨迹 30min | 命中率 >90%；任何非 warm-pool 路径返回结果显式标 `acquire_path=shell-provision` 或 `new-pod`（回退时附 `fallback_from`），池 miss 不伪装命中 |
| K8s：无池对照 | `k8s-pod` 新建普通 Pod（预拉 S-K8S） | p99 < 5s；与 warm 池结果写在同一报告相邻行，呈现真实倍数而非孤立宣传 |
| K8s：冷拉对照 | 不预拉 S-K8S（≤300MiB 压缩），同 AZ ≥10Gbps 仓库 | 新建容器含拉镜像到 Running+readiness p99 < 20s（K-R1 目标，首测后可 ADR 修订） |
| K8s：控制面开销预算 | c=50 与 5 acquire/s + 5 release/s 突发持续 60s | 成功率 ≥99.9%（正确性拒绝除外，且必须明确报错）；无壳 Pod 被驱逐；单节点 kubelet 平均 CPU 增量 ≤2 核、apiserver CPU 增量与请求量记入报告，不允许打爆控制面 |
| K8s：Supervisor 与壳开销 | 空闲壳（无用户动态容器）稳定 10min | 每壳 supervisor RSS p99 ≤50MiB；空闲壳 Pod 稳态额外 CPU ≤50m |
| K8s：Ready 抖动与路由连续性 | warm 领取/释放过程中观察 Pod `Ready` 与活跃长连/控制通道 | 允许观测到预期的 `Ready=False` 窗口（实测约 0.3–0.5s），但 **supervisor 控制通道断开 = 0、进行中的 Exec 流因 Ready 抖动中断 = 0**（前提是不把用户流量挂在普通 Service selector 上） |
| microVM：T2 本地恢复 | L1 全命中，恢复钩子与 `true` 完成 | p50 <100ms / p99 <250ms，c=1 |
| microVM：T2 冷节点恢复 | 同 AZ L2 命中，热工作集 ≤512MiB | p99 <2s，c=1；不与 T1 的 500ms 混算 |
| microVM：rootfs reflink | T1，母版和 clone 都在本地 NVMe | p99 <10ms，c=1；p99 <25ms，c=50 |
| microVM：后续 Exec 开销 | 已领取 T1，`Exec("true")`，无大输出 | 端到端 p99 <5ms，c=50；另记录 guest 内真实 exec 时间 |
| microVM：文件 API | 同节点、已领取 T1 | 1MiB 读/写 p99 <50ms；64MiB 读/写 p99 <1s（K8s 侧同档目标定为 1MiB <150ms、64MiB <5s，经 agent 通道实测校准） |
| microVM：WS-F / Pause / Resume | WS-F 1GiB；pause ≤256MiB；L1 resume | WS-F p99 <5s；pause p99 <1s；resume p99 <500ms（c=1） |
| microVM：补货与突发 | 10 并发补货；10acq/s+10rel/s 持续 60s | 补货 p99 <1s；突发下对应路径 p99 达标、成功率 ≥99.9% |
| microVM：池命中率与资源 | 固定轨迹；VMM RSS / guest agent RSS / T1 私有脏页 | 命中率 >95%；VMM RSS 增量 p99 <5MiB；guest agent RSS p99 <10MiB；T1 私有脏页 p99 <128MiB |
| 通用：节点安全与零泄漏 | 全部性能运行期间 | 宿主/节点内存安全余量 ≥20%（K8s 节点看 allocatable 头部空间与 cgroup 水位）；宿主/节点 OOM 杀测试外进程 = 0；双重租约、跨租约数据、孤儿 VMM/孤儿壳容器/未归档即被淘汰的日志均为 0 |

### 3.6 延迟预算（用于实现拆账，不作口径缩水）

预算的用途是告诉各功能域“你这一段最多花多少钱”。任一段超支必须在 trace 与阶段指标中定位，不能靠挤占后续段的余量后仍宣称总目标达成。

**K8s Tier 预算（p99）**

| 路径 | 阶段预算（p99） | 合计与关键假设 |
|---|---|---|
| `k8s_shell_acquire_warm` → 2.0s | 信任域选壳 + 租约账本原子 claim 50ms；GET Pod + PUT `/dynamic`（含准入）60ms；kubelet 同步周期发现 + allocation 120ms；本地已有镜像建 rootfs/容器启动与卷挂载并行主段 1000ms；supervisor/agent 就绪 RPC + 租约绑定握手 300ms；余量 470ms | **2000ms**。假设 S-K8S 已预拉、壳已 Running 且非 terminating、PVC 已在壳 Pod spec 中静态声明（若用动态 emptyDir，卷创建与容器启动并行）；不含 WS-F 全量仓库传输 |
| `release_ack` → 100ms | 账本 epoch fencing 30ms；到 supervisor 控制消息写入与确认 30ms；壳状态置 Draining 20ms；余量 20ms | **100ms**。只承诺不再接新活、终止指令已发出；容器退出和卷卸载在 `slot_recyclable` 结算 |
| `slot_recyclable` → 4.0s | drain/fence 收尾 150ms；kubelet 观察 spec 变更 + SIGTERM/宽限期处理 1000ms；容器进程退出与 CRI 回收 1500ms；动态卷 Unmounting→消失与状态清理 1000ms；账本置 IdleClean 50ms；余量 300ms | **4000ms**。参照 kind `terminationGracePeriodSeconds=1` 时移除 median 2154.7ms，加余量与卷卸载；若业务容器不处理 SIGTERM 拖到满宽限期，壳会按规则转 Retiring 而非硬回池 |
| 会话内 `Exec` 启动控制开销 → 30ms | 本地路由与 epoch 校验 3ms；supervisor 长连发送帧 4ms；目标容器内 spawn/agent 分发 15ms；首帧返回 4ms；余量 4ms | **30ms**。仅统计命令启动控制面开销，命令本身运行时长（如 `go test` 30s）绝不计入这 30ms |

**microVM Tier 预算（p99，沿用 v1.1）**

| 路径 | 阶段预算（p99） | 合计与说明 |
|---|---|---|
| 空环境池领取 | Gateway 认证/幂等 1.5ms；调度与 RPC 2ms；Node 原子 claim 1.5ms；guest 绑租约/readiness 2ms；空 workspace 0.5ms；余量 2.5ms | **10ms**。不包含恢复快照、仓库同步和业务命令 |
| 本地恢复 | rootfs/netns 准备 25ms；VMM + vmstate 25ms；mmap/resume 15ms；guest 恢复钩子/readiness 55ms；首次 `true` 15ms；余量 15ms | **150ms**。rootfs clone 与 netns 可并行，不能把并行时间重复相加 |
| 冷节点远端恢复 | manifest/缓存计划 25ms；128MiB 热集传输 250ms；rootfs/VMM 50ms；resume/hooks 100ms；首次 `true` 25ms；余量 50ms | **500ms**。L2 同 AZ、≥10Gbps；L3 未命中另出报告，不暗用此目标 |
| 快速释放（microVM release_fast） | Gateway + lease fence 5ms；Node 停止新 exec 5ms；终止并等待 VMM 退出 25ms；容量释放与响应 5ms；余量 10ms | **50ms**。磁盘、审计、计费清尾异步，但必须最终完成 |

### 3.7 原理一：为什么有三条速度完全不同的路径

> **阅读引导**：下面第 3.7–3.9 节与图 1–3 解释的是 **microVM 快照链路**（独立 guest kernel 下的内存/磁盘 CoW 与 UFFD）的原理，它对应第 3.2 节表 C 的目标；而 K8s v1.38 可复用 Pod 壳为什么不走快照也有亚秒级潜力，其原理与真实耗时构成见第 3.10 节图 4。

<figure>

```mermaid
flowchart TB
  A["离线冷构建（分钟级目标）<br/>OCI → 冷 boot → 安装依赖 → quiesce"]:::learnP
  B["不可变模板制品<br/>vmstate · memfile · rootfs · manifest"]:::dataP
  C["冷节点缓存<br/>L2/L3 → 热页预取或 UFFD"]:::dataP
  D["恢复快照<br/>本地目标 p99 150ms · T1 冷节点目标 p99 500ms<br/>reflink + mmap + resume + 恢复钩子"]:::execP
  E["Ready 预热池<br/>已恢复、尚未承载租户的干净 microVM"]:::execP
  F["池内领取（空环境目标 p99 10ms）<br/>claim + epoch + 租约绑定"]:::entryP
  G["工作区就绪后 Exec<br/>WS-D 目标 p99 50ms"]:::entryP
  H["后台补货<br/>把恢复成本移到用户请求之外"]:::orchP

  A --> B
  B -- "L1 命中" --> D
  B -- "节点无 L1" --> C
  C --> D
  D --> E
  E --> F
  F --> G
  H -. "提前执行恢复" .-> D

  classDef entryP fill:#dbeafe,stroke:#2563eb,stroke-width:2px,color:#1e3a8a,stroke-dasharray:5 3
  classDef orchP fill:#ede9fe,stroke:#7c3aed,stroke-width:2px,color:#4c1d95,stroke-dasharray:5 3
  classDef execP fill:#d1fae5,stroke:#059669,stroke-width:2px,color:#064e3b,stroke-dasharray:5 3
  classDef dataP fill:#e0f2fe,stroke:#0284c7,stroke-width:2px,color:#075985,stroke-dasharray:5 3
  classDef learnP fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f,stroke-dasharray:5 3
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 1：毫秒级的本质不是“创建 VM 只要 10ms”，而是把分钟级模板构建放到离线，把百毫秒级恢复放到后台补货，用户请求只支付领取和工作区绑定成本。所有框与数字都是规划路径和目标，不是当前实测。</figcaption>
</figure>

可以把它理解为“提前做习题，考试时只发答题卡”：

1. **模板构建**完成最慢的冷 boot、依赖安装和运行时预热，并把暂停瞬间保存成可重复使用的模板。它只做一次，不应出现在在线请求里。
2. **快照恢复**仍需创建 VMM、准备 rootfs/网络、恢复 CPU/设备状态、映射内存并运行恢复钩子，所以目标是百毫秒，不是零成本。
3. **预热池**在请求到来前反复执行第 2 步。请求到来时，实例已经 Ready，只需原子领取、绑定新租约和工作区。
4. **池 miss** 时没有魔法：只能同步恢复、排队或明确失败，并在结果中标记真实路径。

因此三个数字不能互相替代：`10ms` 是空环境池内领取，`150ms` 是本地快照恢复，`50ms` 是命中基座后的工作区就绪。它们也都不包含业务测试命令本身的执行时间。

### 3.8 原理二：File mmap 与 reflink 为什么不用复制整份数据

快照实际包含四类对象：`vmstate` 保存 CPU/设备状态，`memfile` 保存暂停时的 guest RAM，`rootfs` 保存文件系统，`manifest` 描述它们的 digest 与兼容条件。恢复时不能只拿其中一个文件。

<figure>

```mermaid
flowchart TB
  M["内存：不可变 memfile 母版"]:::dataP
  MP["MAP_PRIVATE 映射<br/>实例 A/B 指向同一母版"]:::execP
  MR["读取未修改页<br/>共享宿主 page cache"]:::dataP
  MW["写入某一页<br/>只生成该实例的匿名私有页"]:::learnP
  F["磁盘：只读 rootfs 母版"]:::dataP
  FC["FICLONE / reflink<br/>实例 A/B 共享磁盘 extents"]:::execP
  FR["读取未修改块<br/>共享同一物理盘块"]:::dataP
  FW["写入某一块<br/>文件系统只分配变更块"]:::learnP

  M --> MP
  MP --> MR
  MP --> MW
  MW ~~~ F
  F --> FC
  FC --> FR
  FC --> FW

  classDef execP fill:#d1fae5,stroke:#059669,stroke-width:2px,color:#064e3b,stroke-dasharray:5 3
  classDef dataP fill:#e0f2fe,stroke:#0284c7,stroke-width:2px,color:#075985,stroke-dasharray:5 3
  classDef learnP fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f,stroke-dasharray:5 3
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 2：两种 CoW 的共同原则是“未修改就共享，写入才私有化”。上半部分是内存页，下半部分是磁盘块；mmap 不能代替 rootfs clone，reflink 也不能代替内存快照。图中均为目标接入路径。</figcaption>
</figure>

**内存这条链路**：

- `mmap` 建立的是地址映射，不等于立即把 2GiB memfile 全读进 RAM。guest 真正访问某页时，宿主内核再从文件/page cache 提供这页。
- 多个实例以 `MAP_PRIVATE` 映射同一不可变 memfile，未写页可以共享宿主 page cache。
- 某实例写入一页后，MMU/内核给它一张匿名私有页；其他实例仍读母版，所以既能克隆，又不会串数据。
- 节省的是启动时的完整读取和未修改页的重复占用；随着业务运行，私有脏页仍会增长，必须纳入容量目标。

**磁盘这条链路**：

- `FICLONE` 让新 rootfs 文件引用母版的磁盘 extents，初始主要增加元数据，而不是复制全部数据块。
- 后续写入由 XFS/Btrfs 做 CoW，新数据写到新块，母版保持不变。
- 如果文件系统不支持 reflink，就不能走这条快路径；禁止悄悄退回完整复制后仍报告同一个恢复 SLO。

一句话区分：**内存 CoW 省 RAM 和内存读取，rootfs CoW 省磁盘复制；两者都必须做，但解决的是不同问题。**

### 3.9 原理三：UFFD 如何把远端快照变成按需读取

本地 File 后端缺页时，宿主内核知道如何从本地 memfile 读页；节点没有 memfile 时，内核本身不知道如何去 L2/L3 拉取。UFFD（userfaultfd）把“这页缺失”的通知交给平台自己的用户态 handler，由 handler 决定从哪里拿数据。

<figure>

```mermaid
flowchart TB
  V["VMM / vCPU 访问尚未加载的页"]:::execP
  U["userfaultfd 发出缺页事件"]:::execP
  H["平台 page-fault handler<br/>合并请求 · 限流 · 记录耗时"]:::orchP
  C{"L1/L2 有对应 chunk？"}:::decP
  O["从 L3 拉取 chunk<br/>校验 digest · 解压 · 写缓存"]:::dataP
  P["UFFDIO_COPY / ZEROPAGE<br/>把页填入 VMM 映射"]:::execP
  R["vCPU 继续执行"]:::execP
  W["热页列表<br/>Ready 前优先预取关键页"]:::learnP
  K["看门狗销毁 VMM<br/>返回有界错误"]:::gateP

  V --> U --> H --> C
  C -- "命中" --> P
  C -- "未命中" --> O --> P
  P --> R
  W -. "减少关键缺页" .-> P
  H -. "崩溃 / 超时" .-> K

  classDef orchP fill:#ede9fe,stroke:#7c3aed,stroke-width:2px,color:#4c1d95,stroke-dasharray:5 3
  classDef execP fill:#d1fae5,stroke:#059669,stroke-width:2px,color:#064e3b,stroke-dasharray:5 3
  classDef dataP fill:#e0f2fe,stroke:#0284c7,stroke-width:2px,color:#075985,stroke-dasharray:5 3
  classDef learnP fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f,stroke-dasharray:5 3
  classDef gateP fill:#ffe4e6,stroke:#e11d48,stroke-width:2px,color:#881337,stroke-dasharray:5 3
  classDef decP fill:#fff7ed,stroke:#ea580c,stroke-width:2px,color:#7c2d12,stroke-dasharray:5 3
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 3：UFFD 的价值是让冷节点不必先下载完整 memfile，但代价是每次关键缺页都可能变成远端 I/O。热页预取降低关键路径缺页，看门狗处理 handler 故障；它不是本地 File 路径的必然加速器。</figcaption>
</figure>

逐步看一次远端恢复：

1. VMM 恢复 CPU/设备状态后，vCPU 访问一张尚未填入的内存页。
2. UFFD 把访问挡下并通知 handler；此时对应 vCPU 不能继续，直到页被填好。
3. handler 查 L1/L2 chunk cache，未命中才访问 L3，同时做完整性校验、解压和请求合并。
4. handler 用 `UFFDIO_COPY` 填入数据页，或对全零页使用 `UFFDIO_ZEROPAGE`，随后 vCPU 继续。
5. Ready 前必须优先解决启动探针所需热页；否则“VMM 已 resume”不代表“Agent 已可执行”。
6. handler 崩溃可能让 VMM 永久等页，因此看门狗必须超时销毁并返回错误，不能无限等待。

所以方案顺序是：**先验证本地 File/mmap，再做完整快照远端预取，最后才用 UFFD 优化冷节点**。如果 UFFD 的远端缺页、handler 和缓存成本高于直接预取热工作集，就不启用它。

### 3.10 原理四：K8s 可复用 Pod 壳快在哪里、为什么不是 10ms

理解 K8s 路线只需要抓住一句话：**它省掉的是“重新调度 + 建 Pod sandbox + 配 CNI/IP + 等 Pod 级 init”，不是“启动一个 Linux 容器”这件事本身。** 所以 API PUT 的毫秒数只是控制面把新 spec 写进 etcd 的耗时，真正可用还要等 kubelet 同步、allocation、CRI 建容器、拉/挂 rootfs（预拉则本地命中）、启动进程、挂载卷和 readiness。

下面这张图把本项目 K8s 升级实测报告（`k8s-v1.38-dynamic-containers-upgrade-report.html`）里的数字画成同一时间坐标上的对比，所有柱长都按比例绘制（非示意性等长条），方便直接看出哪一段是大头。

<figure>
<svg viewBox="0 0 1060 592" width="100%" role="img" aria-label="K8s Warm 可复用壳与普通 Pod 生命周期耗时对比图" style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','Noto Sans CJK SC','PingFang SC','Microsoft YaHei',sans-serif">
  <text x="22" y="28" font-size="16" font-weight="700" fill="#0f172a">K8s v1.38 沙箱路径耗时构成（kind 实测中位数参考，镜像已预拉、无并发压力）</text>
  <g font-size="11.5" fill="#334155">
    <rect x="22" y="40" width="18" height="12" rx="2" fill="#8b5cf6"/><text x="46" y="51">pods/dynamic API PUT</text>
    <rect x="196" y="40" width="18" height="12" rx="2" fill="#10b981"/><text x="220" y="51">Warm 新增主路径</text>
    <rect x="360" y="40" width="18" height="12" rx="2" fill="#f59e0b"/><text x="384" y="51">原子替换 / 终止清理等待</text>
    <rect x="566" y="40" width="18" height="12" rx="2" fill="#3b82f6"/><text x="590" y="51">普通 Pod 基线</text>
    <text x="900" y="51" font-weight="600" fill="#475569">单位：毫秒（ms）</text>
  </g>

  <rect x="20" y="64" width="1020" height="292" rx="10" fill="#f8fafc" stroke="#cbd5e1"/>
  <text x="36" y="90" font-size="13.5" font-weight="700" fill="#334155">A. Warm 可复用 Pod 壳路径 —— 横向线性刻度 0–2500ms（柱长按比例）</text>
  <g font-size="10.5" fill="#64748b" text-anchor="middle">
    <text x="230" y="120">0</text><text x="382" y="120">500</text><text x="534" y="120">1000</text>
    <text x="686" y="120">1500</text><text x="838" y="120">2000</text><text x="990" y="120">2500</text>
  </g>
  <g stroke="#e2e8f0" stroke-dasharray="3 3">
    <line x1="230" y1="124" x2="230" y2="292"/><line x1="382" y1="124" x2="382" y2="292"/>
    <line x1="534" y1="124" x2="534" y2="292"/><line x1="686" y1="124" x2="686" y2="292"/>
    <line x1="838" y1="124" x2="838" y2="292"/><line x1="990" y1="124" x2="990" y2="292"/>
  </g>

  <text x="36" y="146" font-size="12.5" font-weight="700" fill="#0f172a">Warm 新增 → Running</text>
  <text x="36" y="164" font-size="11" fill="#475569">热路径：干净壳加新容器</text>
  <rect x="230" y="132" width="160" height="28" rx="4" fill="#10b981"/>
  <rect x="230" y="132" width="8" height="28" fill="#8b5cf6"/>
  <text x="402" y="145" font-size="12" font-weight="700" fill="#065f46">中位数 525.5ms（左端紫色细条为 API PUT，median 9.8ms）</text>
  <text x="402" y="163" font-size="10.5" fill="#475569">序列：Unallocated(18ms) → ContainerCreating(129ms，Pod Ready 短暂 False) → Running</text>

  <text x="36" y="198" font-size="12.5" font-weight="700" fill="#0f172a">Warm 原子替换</text>
  <text x="36" y="216" font-size="11" fill="#475569">删旧+加新（非默认热路径）</text>
  <rect x="230" y="184" width="718" height="28" rx="4" fill="#f59e0b"/>
  <rect x="230" y="184" width="8" height="28" fill="#8b5cf6"/>
  <text x="248" y="203" font-size="12" font-weight="700" fill="#78350f">原子替换 → 新容器 Running 中位数 2362.3ms（n=5 全部落在 2328.6–2414.1ms）</text>
  <text x="248" y="228" font-size="10.5" fill="#78350f">同一 kubelet 同步周期内完成切换，新旧容器短暂共存——不能用来背靠背切换不同信任域</text>

  <text x="36" y="254" font-size="12.5" font-weight="700" fill="#0f172a">Warm 移除 → Terminated</text>
  <text x="36" y="272" font-size="11" fill="#475569">释放后的壳清尾段</text>
  <rect x="230" y="240" width="655" height="28" rx="4" fill="#f59e0b"/>
  <text x="248" y="259" font-size="12" font-weight="700" fill="#78350f">移除容器 → Terminated 中位数 2154.7ms</text>
  <text x="248" y="284" font-size="10.5" fill="#475569">terminationGracePeriodSeconds=1 下主要等 kubelet 同步与退出；Terminated 状态上限 10 个，淘汰前须已归档日志</text>

  <rect x="34" y="298" width="992" height="48" rx="6" fill="#fef3c7" stroke="#f59e0b"/>
  <text x="48" y="318" font-size="11.5" font-weight="600" fill="#78350f">① API PUT 只要 ~10ms，但到容器可执行还有 ~515ms 的 kubelet/CRI 启动段；绝不能用 PUT 耗时宣称“沙箱 10ms 启动”。</text>
  <text x="48" y="336" font-size="11.5" font-weight="600" fill="#78350f">② 会话热路径用 A1（干净壳加新容器），释放后异步走 A3 清尾；不把耗时 2.36s 且新旧重叠的原子替换当常规切换。</text>

  <rect x="20" y="370" width="1020" height="206" rx="10" fill="#f8fafc" stroke="#cbd5e1"/>
  <text x="36" y="396" font-size="13.5" font-weight="700" fill="#334155">B. 普通 Pod 基线对照 —— 横向线性刻度 0–6000ms（柱长按比例）</text>
  <g font-size="10.5" fill="#64748b" text-anchor="middle">
    <text x="230" y="418">0</text><text x="357" y="418">1000</text><text x="483" y="418">2000</text>
    <text x="610" y="418">3000</text><text x="737" y="418">4000</text><text x="863" y="418">5000</text><text x="990" y="418">6000</text>
  </g>
  <g stroke="#e2e8f0" stroke-dasharray="3 3">
    <line x1="230" y1="422" x2="230" y2="528"/><line x1="357" y1="422" x2="357" y2="528"/>
    <line x1="483" y1="422" x2="483" y2="528"/><line x1="610" y1="422" x2="610" y2="528"/>
    <line x1="737" y1="422" x2="737" y2="528"/><line x1="863" y1="422" x2="863" y2="528"/><line x1="990" y1="422" x2="990" y2="528"/>
  </g>

  <text x="36" y="448" font-size="12.5" font-weight="700" fill="#0f172a">普通 Pod 创建 → Running</text>
  <text x="36" y="466" font-size="11" fill="#475569">新 UID + 调度 + 新 sandbox</text>
  <rect x="230" y="434" width="150" height="28" rx="4" fill="#3b82f6"/>
  <text x="394" y="448" font-size="12" font-weight="700" fill="#1e3a8a">median 1186.6ms（约为 warm 新增 Running 的 2.26×）</text>
  <text x="394" y="466" font-size="10.5" fill="#475569">kind 小镜像预拉结果；换成未预拉业务大镜像，拉镜像会主导尾延迟</text>

  <text x="36" y="506" font-size="12.5" font-weight="700" fill="#0f172a">普通删除 + 新建一轮</text>
  <text x="36" y="524" font-size="11" fill="#475569">删除到 404 再重建</text>
  <rect x="230" y="492" width="758" height="28" rx="4" fill="#3b82f6"/>
  <text x="248" y="511" font-size="12" font-weight="700" fill="#ffffff">普通删除 + 新建一轮 median 5982.3ms（其中删除 → 404 median 4655.7ms）</text>

  <text x="36" y="562" font-size="11" fill="#64748b">测量边界：kind-dbk8s-net-exp 单节点、containerd 2.3.1、预拉 BusyBox/Alpine 极小镜像、n=5（API PUT n=15）、15ms 轮询 + watch、无并发压力。仅作量级参考，生产目标以表 A 门禁为准。</text>
</svg>
<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 4：K8s v1.38 Dynamic Containers 实测耗时路径拆解（非当前 claude-go 实现结果）。绿色是规划热路径“空闲干净壳加新容器”的 warm 新增，琥珀色是退出清理与原子替换的慢段，蓝色是无池普通 Pod 基线。读者应记住两件事：复用壳把普通新增快了约 2.26×（省的是调度+sandbox/IP+init），但仍有约 0.5s 量级的容器创建成本；释放确认快不代表壳马上能安全复用。</figcaption>
</figure>

由图 4 直接推出四条工程设计决策，它们会贯穿 F4–F6 的实现：

1. **干净空闲壳加新容器（fresh container on idle shell）优于原子替换**：新动态容器拿到的是全新容器 rootfs，天然不带上一任务的容器可写层残留；而原子替换（图 A2）既拖到 ~2.36s，又让新旧容器在同一个 netns/IPC 里并存。常规 Acquire 只在 `IdleClean` 壳上加容器；Release 时先 fence、返回 `release_ack`，再异步移除旧容器并等 `slot_recyclable`。
2. **supervisor 不是特殊 API 类型，而是一个固定的普通主容器锚点**：它的存在让 Pod 持续满足 Running + Initialized，并与工具链容器解耦。用户命令**默认在新动态容器里跑**（通过 supervisor 建立的执行通道或共享控制协议下发），而不是常年在 supervisor 里 `exec` 堆状态——只有 supervisor 通道自己保留少量会话管理状态，且必须按 epoch 清理。
3. **watch 驱动状态机，轮询只做兜底**：kind 实测里 API PUT 才 ~10ms，等待段全在 kubelet 侧推进。用 `watch`（带 `resourceVersion` 与重连补偿的 `GET` 对账）订阅目标 Pod 的 `containerStatuses`、`volumeStatuses` 和 `PodReady` 变化；15ms 高频轮询既浪费 apiserver 又增加尾延迟。每次 `PUT` 用单写者 actor/串行队列 per-shell 收敛并发更新，天然避免同壳两个会话同时 PUT 产生 409 风暴。
4. **把慢清理挡在领取池之外**：如果旧容器在 `terminationGracePeriodSeconds` 内没退出、卷一直停在 `Unmounting`、或 removed 状态堆积过快，壳不进入 `IdleClean`，直接标记 `Retiring` 整壳删除重建——宁可损失一个壳的复用率，也不冒跨租约污染的风险。

## 4. 目标架构

下图是 v2.0 修订后的最终目标架构。实线蓝框是 claude-go 当前源码已经存在的入口（并如实标注其当前隔离缺口），其余彩色虚线框为规划新建或重构模块；灰色区域是兼容执行路径和并列的 Agent 放置平面。右侧导轨列出七条不可破坏的架构不变量。

<figure>
<svg viewBox="0 0 1060 990" width="100%" role="img" aria-label="claude-go v2.0 分层多后端沙箱目标架构图" style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','Noto Sans CJK SC','PingFang SC','Microsoft YaHei',sans-serif">
  <defs>
    <marker id="v2archArrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#475569"/></marker>
    <linearGradient id="v2archEntry" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#eff6ff"/><stop offset="1" stop-color="#dbeafe"/></linearGradient>
    <linearGradient id="v2archControl" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#f5f3ff"/><stop offset="1" stop-color="#ede9fe"/></linearGradient>
    <linearGradient id="v2archExec" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#ecfdf5"/><stop offset="1" stop-color="#f0fdf4"/></linearGradient>
    <linearGradient id="v2archData" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#f0f9ff"/><stop offset="1" stop-color="#e0f2fe"/></linearGradient>
  </defs>

  <rect x="20" y="36" width="830" height="126" rx="12" fill="url(#v2archEntry)" stroke="#93c5fd"/>
  <text x="36" y="58" font-size="13" font-weight="700" fill="#1e3a8a">接入层 / Entry（蓝实线 = 当前源码已有，红字标注现状缺口）</text>
  <rect x="34" y="68" width="256" height="78" rx="8" fill="#ffffff" stroke="#2563eb" stroke-width="2"/>
  <text x="162" y="90" text-anchor="middle" font-size="12.5" font-weight="700" fill="#1e3a8a">BashTool（现有）</text>
  <text x="162" y="109" text-anchor="middle" font-size="10.5" fill="#334155">bash.go:172 → RunProcessGuarded</text>
  <text x="162" y="127" text-anchor="middle" font-size="10.5" font-weight="700" fill="#be123c">当前绕过 Manager，恒为裸进程</text>
  <rect x="304" y="68" width="256" height="78" rx="8" fill="#ffffff" stroke="#2563eb" stroke-width="2"/>
  <text x="432" y="90" text-anchor="middle" font-size="12.5" font-weight="700" fill="#1e3a8a">Team 构建/测试（现有）</text>
  <text x="432" y="109" text-anchor="middle" font-size="10.5" fill="#334155">workflow.go:2985 → DefaultManager</text>
  <text x="432" y="127" text-anchor="middle" font-size="10.5" fill="#334155">Purpose=team-verification · cwd 为本地路径</text>
  <rect x="574" y="68" width="262" height="78" rx="8" fill="#ffffff" stroke="#2563eb" stroke-width="2"/>
  <text x="705" y="90" text-anchor="middle" font-size="12.5" font-weight="700" fill="#1e3a8a">Hooks / Verify / Engine 工具调用</text>
  <text x="705" y="109" text-anchor="middle" font-size="10.5" fill="#334155">hooks.go:803 · verify.go:50 · ToolContext</text>
  <text x="705" y="127" text-anchor="middle" font-size="10.5" font-weight="700" fill="#be123c">hook 显式 process · verify 裸 exec</text>

  <g stroke="#475569" stroke-width="1.7" fill="none" marker-end="url(#v2archArrow)">
    <line x1="162" y1="162" x2="162" y2="190"/><line x1="432" y1="162" x2="432" y2="190"/><line x1="705" y1="162" x2="705" y2="190"/>
  </g>

  <rect x="20" y="192" width="830" height="152" rx="12" fill="url(#v2archControl)" stroke="#c4b5fd"/>
  <text x="36" y="214" font-size="13" font-weight="700" fill="#4c1d95">统一会话沙箱层（F1 契约 · F2 入口注入 · F3 账本 · F9a 配额）</text>
  <rect x="84" y="224" width="700" height="48" rx="8" fill="#ffffff" stroke="#7c3aed" stroke-width="2" stroke-dasharray="6 3"/>
  <text x="434" y="243" text-anchor="middle" font-size="13" font-weight="700" fill="#4c1d95">SandboxService / Instance（F1，附 Runner.Run 兼容门面）</text>
  <text x="434" y="261" text-anchor="middle" font-size="11" fill="#4c1d95">Acquire · Exec · Files · Release ｜ 承接 SessionID / OwnerID / Team / TrustDomain</text>
  <g stroke="#7c3aed" stroke-width="1.3" stroke-dasharray="3 3">
    <line x1="159" y1="272" x2="159" y2="282"/><line x1="425" y1="272" x2="425" y2="282"/><line x1="701" y1="272" x2="701" y2="282"/>
  </g>
  <rect x="34" y="282" width="250" height="50" rx="7" fill="#ffffff" stroke="#7c3aed" stroke-dasharray="5 3"/>
  <text x="159" y="301" text-anchor="middle" font-size="11.5" font-weight="700" fill="#4c1d95">Capabilities 与策略路由（F1）</text>
  <text x="159" y="320" text-anchor="middle" font-size="10.5" fill="#4c1d95">IsolationClass · TrustDomain · 三态网络</text>
  <rect x="300" y="282" width="250" height="50" rx="7" fill="#ffffff" stroke="#7c3aed" stroke-dasharray="5 3"/>
  <text x="425" y="301" text-anchor="middle" font-size="11.5" font-weight="700" fill="#4c1d95">租约账本与 Reaper（F3）</text>
  <text x="425" y="320" text-anchor="middle" font-size="10.5" fill="#4c1d95">epoch fencing · 幂等 · 跨后端回收</text>
  <rect x="566" y="282" width="270" height="50" rx="7" fill="#ffffff" stroke="#7c3aed" stroke-dasharray="5 3"/>
  <text x="701" y="301" text-anchor="middle" font-size="11.5" font-weight="700" fill="#4c1d95">壳池配额与分桶（F9a）</text>
  <text x="701" y="320" text-anchor="middle" font-size="10.5" fill="#4c1d95">按 TrustDomain / 工具镜像 / RuntimeClass</text>

  <g stroke="#475569" stroke-width="1.7" fill="none" marker-end="url(#v2archArrow)">
    <line x1="131" y1="344" x2="131" y2="372"/><line x1="341" y1="344" x2="341" y2="372"/>
    <line x1="551" y1="344" x2="551" y2="372"/><line x1="750" y1="344" x2="750" y2="372"/>
  </g>

  <rect x="20" y="374" width="830" height="128" rx="12" fill="url(#v2archExec)" stroke="#6ee7b7"/>
  <text x="36" y="396" font-size="13" font-weight="700" fill="#064e3b">Driver 层（硬过滤 IsolationClass + TrustDomain，再按池命中/延迟打分）</text>
  <rect x="34" y="406" width="194" height="84" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="2" stroke-dasharray="6 3"/>
  <text x="131" y="427" text-anchor="middle" font-size="12.5" font-weight="700" fill="#064e3b">k8s-dynamic-shell</text>
  <text x="131" y="445" text-anchor="middle" font-size="11" font-weight="600" fill="#065f46">F6 · Warm 壳快速主力</text>
  <text x="131" y="462" text-anchor="middle" font-size="10.5" fill="#065f46">信任域绑定壳池 · 亚秒级容器</text>
  <text x="131" y="479" text-anchor="middle" font-size="10.5" fill="#065f46">绕过 Scheduler 重调度</text>

  <rect x="244" y="406" width="194" height="84" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="1.8" stroke-dasharray="6 3"/>
  <text x="341" y="427" text-anchor="middle" font-size="12.5" font-weight="700" fill="#064e3b">k8s-pod</text>
  <text x="341" y="445" text-anchor="middle" font-size="11" font-weight="600" fill="#065f46">F5 · 普通 Pod/Job 基线</text>
  <text x="341" y="462" text-anchor="middle" font-size="10.5" fill="#065f46">所有 K8s 集群 · 纯按需</text>
  <text x="341" y="479" text-anchor="middle" font-size="10.5" fill="#065f46">独立 Pod 网络命名空间</text>

  <rect x="454" y="406" width="194" height="84" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="1.8" stroke-dasharray="6 3"/>
  <text x="551" y="427" text-anchor="middle" font-size="12.5" font-weight="700" fill="#064e3b">microvm</text>
  <text x="551" y="445" text-anchor="middle" font-size="11" font-weight="600" fill="#065f46">F10b · Firecracker/KVM</text>
  <text x="551" y="462" text-anchor="middle" font-size="10.5" fill="#065f46">强 guest 内核隔离轨道</text>
  <text x="551" y="479" text-anchor="middle" font-size="10.5" fill="#065f46">先过 F10a RuntimeClass 门</text>

  <rect x="662" y="406" width="176" height="84" rx="8" fill="#f3f4f6" stroke="#6b7280" stroke-width="1.5" stroke-dasharray="5 3"/>
  <text x="750" y="427" text-anchor="middle" font-size="12" font-weight="700" fill="#374151">Legacy / 放置面</text>
  <text x="750" y="445" text-anchor="middle" font-size="10.5" fill="#4b5563">LegacyRunnerDriver</text>
  <text x="750" y="462" text-anchor="middle" font-size="10.5" fill="#4b5563">process/native/docker</text>
  <text x="750" y="479" text-anchor="middle" font-size="10.5" fill="#4b5563">与 worker 放置并列</text>

  <g stroke="#475569" stroke-width="1.7" fill="none" marker-end="url(#v2archArrow)">
    <line x1="131" y1="490" x2="131" y2="530"/><line x1="341" y1="490" x2="341" y2="530"/>
    <line x1="551" y1="490" x2="551" y2="530"/><line x1="750" y1="490" x2="750" y2="530"/>
  </g>

  <rect x="20" y="532" width="830" height="348" rx="12" fill="#f0fdf4" stroke="#86efac"/>
  <text x="36" y="554" font-size="13" font-weight="700" fill="#064e3b">执行后端与控制面链路（四列并列，对应上方 Driver）</text>

  <rect x="34" y="566" width="194" height="52" rx="7" fill="#ede9fe" stroke="#7c3aed" stroke-dasharray="5 3"/>
  <text x="131" y="587" text-anchor="middle" font-size="11.5" font-weight="700" fill="#4c1d95">K8s 窄 REST/Watch 客户端</text>
  <text x="131" y="605" text-anchor="middle" font-size="10.5" fill="#4c1d95">F4 · 不在热路径调 kubectl</text>
  <line x1="131" y1="618" x2="131" y2="636" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="34" y="638" width="194" height="72" rx="7" fill="#ffe4e6" stroke="#e11d48" stroke-dasharray="5 3"/>
  <text x="131" y="658" text-anchor="middle" font-size="12" font-weight="700" fill="#881337">kube-apiserver</text>
  <text x="131" y="676" text-anchor="middle" font-size="10.5" fill="#881337">PUT pods/dynamic + watch</text>
  <text x="131" y="693" text-anchor="middle" font-size="10.5" fill="#881337">VAP / 静态准入显式覆盖</text>
  <line x1="131" y1="710" x2="131" y2="728" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="34" y="730" width="194" height="134" rx="7" fill="#d1fae5" stroke="#059669" stroke-width="2" stroke-dasharray="6 3"/>
  <text x="131" y="752" text-anchor="middle" font-size="12" font-weight="700" fill="#064e3b">kubelet / CRI → Warm 壳</text>
  <text x="131" y="771" text-anchor="middle" font-size="11" font-weight="700" fill="#065f46">固定 QoS / 资源包络</text>
  <text x="131" y="789" text-anchor="middle" font-size="10.5" fill="#065f46">常驻 supervisor 锚点</text>
  <text x="131" y="806" text-anchor="middle" font-size="10.5" fill="#065f46">+ 新 rootfs 动态容器</text>
  <text x="131" y="823" text-anchor="middle" font-size="10.5" fill="#065f46">共享 netns/IPC · 不跨信任域</text>
  <text x="131" y="841" text-anchor="middle" font-size="10.5" fill="#065f46">五类动态卷 · 可选 RuntimeClass</text>
  <text x="131" y="857" text-anchor="middle" font-size="10" fill="#065f46">SLO：warm 领取 p99 &lt;2.0s</text>

  <rect x="244" y="566" width="194" height="52" rx="7" fill="#ede9fe" stroke="#7c3aed" stroke-dasharray="5 3"/>
  <text x="341" y="587" text-anchor="middle" font-size="11.5" font-weight="700" fill="#4c1d95">同一 K8s 窄客户端（F4）</text>
  <text x="341" y="605" text-anchor="middle" font-size="10.5" fill="#4c1d95">连接池 · 鉴权 · watch 复用</text>
  <line x1="341" y1="618" x2="341" y2="636" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="244" y="638" width="194" height="72" rx="7" fill="#ffe4e6" stroke="#e11d48" stroke-dasharray="5 3"/>
  <text x="341" y="658" text-anchor="middle" font-size="11.5" font-weight="700" fill="#881337">kube-apiserver + Scheduler</text>
  <text x="341" y="676" text-anchor="middle" font-size="10.5" fill="#881337">创建普通 Pod / Job · 调度</text>
  <text x="341" y="693" text-anchor="middle" font-size="10.5" fill="#881337">NetworkPolicy / 准入全生效</text>
  <line x1="341" y1="710" x2="341" y2="728" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="244" y="730" width="194" height="134" rx="7" fill="#d1fae5" stroke="#059669" stroke-dasharray="6 3"/>
  <text x="341" y="752" text-anchor="middle" font-size="12" font-weight="700" fill="#064e3b">普通 Pod / Job 容器</text>
  <text x="341" y="772" text-anchor="middle" font-size="10.5" fill="#065f46">独立 netns / IP / sandbox</text>
  <text x="341" y="791" text-anchor="middle" font-size="10.5" fill="#065f46">每任务新建，不复用壳</text>
  <text x="341" y="810" text-anchor="middle" font-size="10.5" fill="#065f46">ActiveDeadline + TTL + 清理</text>
  <text x="341" y="829" text-anchor="middle" font-size="10.5" fill="#065f46">Cwd/Env/网络/PIDs 真映射</text>
  <text x="341" y="848" text-anchor="middle" font-size="10" fill="#065f46">对照：预拉镜像 ready p99 &lt;5s</text>

  <rect x="454" y="566" width="194" height="52" rx="7" fill="#d1fae5" stroke="#059669" stroke-dasharray="5 3"/>
  <text x="551" y="587" text-anchor="middle" font-size="11.5" font-weight="700" fill="#064e3b">Node Agent（节点本地）</text>
  <text x="551" y="605" text-anchor="middle" font-size="10.5" fill="#065f46">F10b · slot/lease 单写者</text>
  <line x1="551" y1="618" x2="551" y2="636" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="454" y="638" width="194" height="72" rx="7" fill="#d1fae5" stroke="#059669" stroke-dasharray="5 3"/>
  <text x="551" y="658" text-anchor="middle" font-size="12" font-weight="700" fill="#064e3b">模板 / 快照恢复引擎</text>
  <text x="551" y="676" text-anchor="middle" font-size="10.5" fill="#065f46">File mmap + reflink CoW</text>
  <text x="551" y="693" text-anchor="middle" font-size="10.5" fill="#065f46">L2/L3 缓存 · UFFD 后期可选</text>
  <line x1="551" y1="710" x2="551" y2="728" stroke="#475569" stroke-width="1.6" marker-end="url(#v2archArrow)"/>
  <rect x="454" y="730" width="194" height="134" rx="7" fill="#d1fae5" stroke="#059669" stroke-width="2" stroke-dasharray="6 3"/>
  <text x="551" y="752" text-anchor="middle" font-size="12" font-weight="700" fill="#064e3b">Jailed Firecracker + KVM</text>
  <text x="551" y="772" text-anchor="middle" font-size="10.5" fill="#065f46">独立 guest kernel</text>
  <text x="551" y="791" text-anchor="middle" font-size="10.5" fill="#065f46">guest agent（vsock）</text>
  <text x="551" y="810" text-anchor="middle" font-size="10.5" fill="#065f46">恢复目标 p99 &lt;150ms</text>
  <text x="551" y="829" text-anchor="middle" font-size="10.5" fill="#065f46">空环境池领取目标 p99 &lt;10ms</text>
  <text x="551" y="848" text-anchor="middle" font-size="10.5" font-weight="600" fill="#065f46">干净实例池 · 用后销毁</text>

  <rect x="656" y="562" width="188" height="306" rx="8" fill="#f9fafb" stroke="#d1d5db" stroke-dasharray="4 3"/>
  <rect x="664" y="570" width="172" height="92" rx="6" fill="#f3f4f6" stroke="#6b7280" stroke-dasharray="5 3"/>
  <text x="750" y="590" text-anchor="middle" font-size="11.5" font-weight="700" fill="#374151">Legacy 本地后端</text>
  <text x="750" y="607" text-anchor="middle" font-size="10.5" fill="#4b5563">process / native / docker</text>
  <text x="750" y="624" text-anchor="middle" font-size="10" fill="#4b5563">LegacyRunnerDriver 适配</text>
  <text x="750" y="641" text-anchor="middle" font-size="10" fill="#4b5563">Runner.Run 一次一执行</text>

  <rect x="664" y="674" width="172" height="104" rx="6" fill="#f3f4f6" stroke="#9ca3af" stroke-dasharray="5 3"/>
  <text x="750" y="693" text-anchor="middle" font-size="11.5" font-weight="700" fill="#374151">Agent 放置平面</text>
  <text x="750" y="711" text-anchor="middle" font-size="10.5" fill="#4b5563">worker.k8s-job（新 Job）</text>
  <text x="750" y="729" text-anchor="middle" font-size="10.5" fill="#4b5563">常驻 worker Deployment</text>
  <text x="750" y="747" text-anchor="middle" font-size="10" fill="#4b5563">AgentRuntime / 队列派发</text>
  <text x="750" y="765" text-anchor="middle" font-size="10.5" font-weight="600" fill="#b91c1c">≠ 命令级隔离沙箱</text>

  <rect x="664" y="790" width="172" height="70" rx="6" fill="#e0f2fe" stroke="#0284c7" stroke-dasharray="5 3"/>
  <text x="750" y="809" text-anchor="middle" font-size="11" font-weight="700" fill="#075985">复用 pkg/worker 资产</text>
  <text x="750" y="827" text-anchor="middle" font-size="10" fill="#075985">PVC 握手 / git 接力</text>
  <text x="750" y="845" text-anchor="middle" font-size="10" fill="#075985">ModelAlias 凭证边界</text>

  <g stroke="#0284c7" stroke-width="1.6" stroke-dasharray="5 3" fill="none" marker-end="url(#v2archArrow)">
    <line x1="236" y1="880" x2="236" y2="910"/><line x1="645" y1="880" x2="645" y2="910"/>
  </g>
  <rect x="20" y="912" width="830" height="72" rx="12" fill="url(#v2archData)" stroke="#7dd3fc"/>
  <rect x="34" y="924" width="404" height="50" rx="7" fill="#ffffff" stroke="#0284c7" stroke-dasharray="5 3"/>
  <text x="236" y="944" text-anchor="middle" font-size="12" font-weight="700" fill="#075985">F7 工作区与产物子系统</text>
  <text x="236" y="962" text-anchor="middle" font-size="10.5" fill="#075985">PVC 预挂握手 · git 接力 · emptyDir+agent · microVM CoW</text>
  <rect x="454" y="924" width="384" height="50" rx="7" fill="#ffe4e6" stroke="#e11d48" stroke-dasharray="5 3"/>
  <text x="646" y="944" text-anchor="middle" font-size="12" font-weight="700" fill="#881337">F8 网络安全、凭证与准入</text>
  <text x="646" y="962" text-anchor="middle" font-size="10.5" fill="#881337">三态网络 · Egress 代理 · Secret Broker · 最小 RBAC</text>

  <rect x="868" y="36" width="172" height="948" rx="12" fill="#f8fafc" stroke="#94a3b8"/>
  <text x="882" y="62" font-size="12.5" font-weight="700" fill="#334155">图例</text>
  <rect x="882" y="76" width="22" height="14" rx="3" fill="#fff" stroke="#2563eb" stroke-width="2"/>
  <text x="912" y="88" font-size="10.5" fill="#334155">现有源码已有</text>
  <text x="882" y="106" font-size="10" fill="#64748b">（红字=当前隔离缺口）</text>
  <rect x="882" y="118" width="22" height="14" rx="3" fill="#ede9fe" stroke="#7c3aed" stroke-dasharray="4 2"/>
  <text x="912" y="130" font-size="10.5" fill="#334155">规划控制/契约</text>
  <rect x="882" y="148" width="22" height="14" rx="3" fill="#d1fae5" stroke="#059669" stroke-dasharray="4 2"/>
  <text x="912" y="160" font-size="10.5" fill="#334155">规划执行后端</text>
  <rect x="882" y="178" width="22" height="14" rx="3" fill="#ffe4e6" stroke="#e11d48" stroke-dasharray="4 2"/>
  <text x="912" y="190" font-size="10.5" fill="#334155">准入 / 安全门禁</text>
  <rect x="882" y="208" width="22" height="14" rx="3" fill="#f3f4f6" stroke="#6b7280" stroke-dasharray="4 2"/>
  <text x="912" y="220" font-size="10.5" fill="#334155">兼容/并列平面</text>
  <line x1="880" y1="240" x2="1028" y2="240" stroke="#cbd5e1"/>

  <text x="882" y="264" font-size="12" font-weight="700" fill="#334155">七条架构不变量</text>
  <g font-size="10.5" fill="#475569">
    <text x="882" y="290" font-weight="700" fill="#1f2937">1. 壳不是租户边界</text>
    <text x="882" y="308">同壳共享 netns/IP/IPC</text>
    <text x="882" y="324">壳绝不跨信任域复用</text>

    <text x="882" y="358" font-weight="700" fill="#1f2937">2. 默认加新容器</text>
    <text x="882" y="376">空闲干净壳拿全新 rootfs</text>
    <text x="882" y="392">原子替换不作常规切换</text>

    <text x="882" y="426" font-weight="700" fill="#1f2937">3. 回收有硬门槛</text>
    <text x="882" y="444">旧容器退出且卷清理完</text>
    <text x="882" y="460">壳才回 IdleClean 池</text>

    <text x="882" y="494" font-weight="700" fill="#1f2937">4. PUT ≠ 沙箱就绪</text>
    <text x="882" y="512">就绪=容器 Running+</text>
    <text x="882" y="528">卷就绪+agent 握手</text>

    <text x="882" y="562" font-weight="700" fill="#1f2937">5. 绕过的是重调度</text>
    <text x="882" y="580">K8s 壳仍经 API/kubelet</text>
    <text x="882" y="596">microVM 不经 K8s 数据面</text>

    <text x="882" y="630" font-weight="700" fill="#1f2937">6. 隔离不许偷降级</text>
    <text x="882" y="648">壳池尽可退 k8s-pod</text>
    <text x="882" y="664">不可信任务禁落 process</text>

    <text x="882" y="698" font-weight="700" fill="#1f2937">7. 路由脱离 Ready</text>
    <text x="882" y="716">换壳时 Pod Ready 抖动</text>
    <text x="882" y="732">控制走 supervisor 长连</text>
  </g>
  <line x1="880" y1="758" x2="1028" y2="758" stroke="#cbd5e1"/>
  <g font-size="10" fill="#64748b">
    <text x="882" y="782">代码锚点基准：</text>
    <text x="882" y="798">claude-go 5261fb549</text>
    <text x="882" y="814">K8s v1.38 5a0d3e2f</text>
    <text x="882" y="840">柱长对比图（图 4）为</text>
    <text x="882" y="856">kind n=5 预拉小镜像</text>
    <text x="882" y="872">结果，非生产压测。</text>
  </g>
</svg>
<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 5：v2.0 目标态分层多后端架构。蓝色实线框是当前源码已有入口（红字标出今天的隔离缺口），彩色虚线框是规划新增/重构模块，灰色区域为本地兼容后端与并列的 Agent 放置平面。最重要的结构性变化：把 K8s Warm 壳链路（左一列，经窄客户端到 apiserver pods/dynamic、kubelet 到壳）提升为同信任域快速主力，同时把普通 Pod（左二列）保留为所有集群可用、不依赖 Alpha 的纯按需与回退基线；microVM（左三列）变成需先过 RuntimeClass 决策门的独立强隔离轨道。</figcaption>
</figure>

### 4.1 三条平面与 K8s 在其中的真实位置

| 平面 | 组成 | 一致性 / 状态权威 | 不在快路径做什么 |
|---|---|---|---|
| 会话 API 与入口面 | 注入后的 Bash/Team/Hook/Verify、Sandbox Service、（后期的）Runtime API Gateway | 同一幂等键映射同一租约；每次操作校验 `lease epoch`；配置快照不可变 | 不同步写大对象存储、不在每次 `Exec` 查全量节点或跑 `kubectl` |
| 沙箱执行面（按 Driver 分两类） | **K8s 类**：窄 K8s 客户端 + kube-apiserver(`pods/dynamic`)/kubelet/CRI + supervisor agent；**microVM 类**：Node Agent + Restore + Jailed VMM + guest agent | K8s 类：K8s API/etcd 是 Pod spec/status 权威，claude-go 账本维护“壳↔租约”映射与 epoch；microVM 类：Node Agent 是本地 slot/lease 单写者 | **K8s 类不触发 Scheduler 重新调度、不重建 sandbox/CNI**，但**必须允许经过 apiserver 和 kubelet**；**microVM 类不访问 K8s API、不等中心 MySQL 事务** |
| 元数据、审计与治理面 | SQLite（单控制面初期）→ 可选 MySQL/事务库、审计日志、模板/镜像目录、配额与 Dashboard | 异步可追平、可对账、启动时反向 reconcile；本地租约账本对“防止超派/重复 claim”必须同步一致 | 中心审计库或对象存储短暂不可用时，不阻塞已建立实例的 `Exec` 和 `release_ack`；账本本地事务除外 |

### 4.2 与 Kubernetes 的结合方式：改什么、不改什么、复用什么

1. **复用上游 `pods/dynamic` 子资源，不改 kubelet、不 fork K8s**：`pods/dynamic` 是 `PUT`（更新）已有 Pod 的子资源，不是新建对象。它必须 Pod 已 Running、init 全完成、已初始化、非 terminating，且不支持 static Pod / Windows。这些前置条件由壳池在派生前检查，不让请求打到 422 才发现。
2. **壳的放置交给 K8s Scheduler，claude-go 管“池水位”而不是重造调度器**：壳 Pod 创建时设置 `nodeSelector`/`nodeAffinity`（指向开启门控并打了 `claude-go.io/sandbox-pool` 标签的专用节点池）、固定 QoS、`spec.resources` 包络与 `RuntimeClass`（如选 Kata/gVisor）。claude-go 只需要维护“某信任域 + 工具镜像桶里当前有几个 `IdleClean` 壳、占了多少节点头部空间”，按水位增删壳 Pod。这样第一期不需要独立 Redis 调度目录，也不需要先写一个替代 K8s 的调度器（F9a 与 F9b 分离的原因）。
3. **不必第一期引入自定义 CRD**：`pods/dynamic` 本身不依赖 CRD。壳就是打了 `claude-go.io/sandbox-shell=true`、`claude-go.io/trust-domain=...` 标签的普通 Pod。第一期在 claude-go 进程内用控制器循环（reconciler）对标签选择器做 list-watch 即可。只有当多集群独立运维、跨团队声明式池模板成为硬需求时，再把池规格抽成 CRD + controller（归入 F9b，不作为 F6 的前置阻塞项）。
4. **RuntimeClass 的角色与边界**：壳模板或普通 Pod 可指定 `runtimeClassName: gvisor`（需集群已装 RuntimeClass handler）或 `kata`（需节点有 Kata runtime）。注意：**给壳 Pod 配 Kata，壳内所有动态容器仍共享同一个 Kata guest 内核和同一个 Pod 网络**。因此“Kata 壳内跨不可信租户复用”依然不成立；跨不可信租户要用 Kata，就必须用**独立新 Pod（k8s-pod + RuntimeClass）或 microVM**，这也是 F10a 对照实验要量化的核心对象。
5. **`worker.k8s-job` 与沙箱 Driver 的复用边界**：`worker.k8s-job` 跑的是整个 `claude-go` Agent（含 QueryEngine、skills、工具画像、MCP），它的 `StageTask` 自包含载荷、`ModelAlias`（只传别名不传 key）、`WorkspaceMode`（pvc/git/local）与 PVC 双向握手都在 `pkg/worker` 实现并被测过。F7 应把 `pkg/worker/workspace.go` 与 `gitws.go` 中通用的“PVC 握手 / git 检出与 push / 工作区回报”抽成 `pkg/sandbox/workspace` 或共享内部包供两侧调用（修改前先按项目规则做 codeintel impact）；而 `RuntimeRegistry` 仍是 Agent 节点放置接口，不拿它来派发 `Exec("go test ./...")` 这种毫秒级命令。
6. **集群与节点门控探测前置**：`k8s-dynamic-shell` 的 `Probe` 不能只查“kube-apiserver 是不是 v1.38”，必须确认：① namespace 目标可用；② 目标节点池 `status.declaredFeatures` 同时含 `DynamicContainers`（开动态卷时含 `DynamicNodeLocalEphemeralVolumes`）以及壳上需要的其他 Alpha 特性（如 `NetworkIsolatedPods`/`PerPodPIDLimit`）；③ `pods/dynamic` RBAC 已授权；④ 准入 canary（见 F8）真实验证拒绝 privileged。未满足时 `Probe.OK=false` 且 `Detail` 明确指出缺哪一项，绝不静默降级到普通 Pod 后仍报 `runtime=k8s-dynamic-shell`。

## 5. 统一会话沙箱契约与能力模型

### 5.1 接口与数据模型（新增，不破坏现有 `Runner`）

现有 `Runner` 只有 `Name/Probe/Run`（`types.go:104`），不适合直接塞七八个生命周期方法——那会让 process、docker、native、K8SRunner 全部被迫实现假方法。采用**小而稳定的核心接口 + Go 惯用的可选能力接口断言**（microVM、K8s 壳、K8s Pod、Legacy 各自只实现自己真正支持的能力）：

```go
package sandbox

// ── 1. 门面：面向 Engine、BashTool、Team 验证、CLI ─────────────────────
type SandboxService interface {
    // Acquire 返回一个绑定了新 lease epoch 的实例句柄；池命中与新建都由策略内部决定。
    Acquire(ctx context.Context, spec AcquireSpec) (Instance, error)
    // Get 凭实例 ID 与当前有效 lease 恢复本地句柄（不跨进程共享内存指针）。
    Get(ctx context.Context, id string, lease Lease) (Instance, error)
    // Run 是一次性命令兼容入口：等价于 Acquire + defer Release + Exec，供 hook/旧调用方迁移。
    Run(ctx context.Context, spec CommandSpec) (*CommandResult, error)
}

// ── 2. 会话实例：同一租约内可多次执行；资源所有权属于该租约 ─────────────
type Instance interface {
    ID() string
    Lease() Lease                        // 含 epoch、expires_at、sandbox ID、owner/trust domain
    Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error)
    ReadFile(ctx context.Context, path string, w io.Writer) error
    WriteFile(ctx context.Context, path string, r io.Reader) error
    // Release 幂等；返回语义为 release_ack（已 fence 新 exec 并下发停止），不承诺后台清尾已完成。
    Release(ctx context.Context) error
}

// 可选能力接口：调用方先判断 Capabilities 或做类型断言，不支持返回 ErrCapabilityMissing。
type PauseResumer interface {
    Pause(ctx context.Context) (CheckpointRef, error)
}
type LeaseResumer interface {
    Resume(ctx context.Context, ref CheckpointRef, policy ResumePolicy) (Instance, error)
}
type WorkspaceFinalizer interface {      // 收集 diff、测试报告与显式声明产物
    CollectArtifacts(ctx context.Context, into io.Writer) (ArtifactManifest, error)
}

// ── 3. Driver：每个后端只声明一个“获取实例”入口，避免 Create/Restore 被迫造假实现 ──
type Driver interface {
    Name() string                        // "k8s-dynamic-shell" | "k8s-pod" | "microvm" | "legacy:<runner>"
    Probe(ctx context.Context) ProbeResult // 由 registry 统一加 TTL 缓存与失败失效
    Capabilities(ctx context.Context) Capabilities
    Acquire(ctx context.Context, spec DriverAcquireSpec) (Instance, error)
    Inspect(ctx context.Context, id string) (InstanceStatus, error)
    Destroy(ctx context.Context, id string, reason string) error // 强制销毁/清尾（reaper 与异常路径用）
}
```

上面引用的普通数据结构（`Lease`、`DriverAcquireSpec`、`InstanceStatus`、`CheckpointRef`、`ResumePolicy`、`ArtifactManifest` 等）统一在 `pkg/sandbox/contract.go` 定义：`Lease` 必含 `ID / SandboxID / Epoch uint64 / ExpiresAt / TrustDomain`；`DriverAcquireSpec` 由 `AcquireSpec` 加上选定桶参数与内部 fence 回调组成，不暴露给外部调用方拼装。

`Acquire` 统一取代 v1.1 在 `Driver` 上并列的 `Create/Restore/Resume`：池内领取、按需新建、本地快照恢复对调用方来说都只是“拿到一个就绪实例”，至于内部走了哪种路径（`pool-hit`、`restore-local`、`shell-provision`、`new-pod` 等，与 §5.2 `AcquirePath` 枚举一致），由 `InstanceStatus.AcquirePath`、结果标签和 trace 如实回报。恢复持久 checkpoint 则是真正带外部制品参数的操作，放进可选接口 `LeaseResumer`，不强迫 K8s 普通 Job 实现它。

**`AcquireSpec` 关键字段**（解决源码里身份丢失与 bool 单向守卫问题）：

| 字段组 | 关键字段 | 来源 / 约束 |
|---|---|---|
| 身份与信任 | `TenantID`（= `ToolContext.OwnerID`）、`SessionID`、`Team`、`Role`、`TrustDomain`（`trusted-internal` / `team-trusted` / `untrusted`）、`Purpose` | 身份必须来自 Engine 从 ctx 解析的 `SessionID/OwnerID`（同 `runner.go:1180` 口径），绝不读模型生成的命令参数 |
| 隔离硬约束 | `MinIsolation`（`IsolationClass`：`process` / `cgroup` / `container` / `sandboxed-kernel` / `microvm`）、`AllowFallback`（bool，默认 false）、`PoolMode`（`auto` / `require-warm` / `on-demand-only`） | 硬约束不可被后端自行放宽；`TrustDomain=untrusted` 且 `MinIsolation>=sandboxed-kernel` 时，绝不派给普通容器共享内核后端 |
| 网络三态 | `NetworkMode`：`NetworkInherit`（0 值，继承 cfg）/ `NetworkDisabled` / `NetworkAllowed`（仍需过 egress 策略） | 解决 `types.go:142` `if !s.NetworkDisabled` 只能单向变 true、无法表达“本次显式允许”的缺陷；兼容字段 `NetworkDisabled` 映射为 `NetworkDisabled` 或 `NetworkInherit` |
| 镜像与资源 | `Image`（优先 `name@sha256:...` digest）、`TemplateRef`（microVM 模板或壳工具镜像桶 key）、`Resources`（CPU/mem/PIDs/磁盘/超时，区分 `0=继承会话默认` 与显式值） | `k8s-dynamic-shell` 要求镜像在池的允许清单内且尽量预拉 |
| 工作区 | `Workspace`：`Mode`（`WorkspacePVC` / `WorkspaceGit` / `WorkspaceEmptyDir` / `WorkspaceLocal`）、`PVCName`、`SubPath`（按 session/lease 隔离）、`Git`（`Remote/Branch/BaseRef`，沿用 `worker.GitWorkspace` 语义）、`QuotaBytes`、`Generation` | `cwd` 指沙箱内工作区路径，不是控制面本机路径；PVC 模式复用 `pkg/worker` 双向握手 |
| 生命周期与幂等 | `LeaseTTL`、`MaxIdleTTL`、`IdempotencyKey`、`Labels`（审计标签，不放敏感值） | `IdempotencyKey` 默认取 `owner + session + tool_call_id` 或请求显式传入 |

**`Capabilities` 至少声明以下字段**（使 `auto` 路由从“固定顺序探 3 个 runner”升级为能力过滤）：

```go
type IsolationClass string // "process" | "cgroup" | "container" | "sandboxed-kernel" | "microvm"

type Capabilities struct {
    IsolationClass   IsolationClass
    // CleanInstancePool=true 表示池内每个实例从未承载其他租约（microVM Ready 池）；
    // PooledShells=true 表示池内是跨会话常驻壳，必须另看 ShellTrustScope 与 ShellCleanGuarantee。
    CleanInstancePool   bool
    PooledShells        bool
    ShellTrustScope     string // "none" | "per-trust-domain" | "per-tenant"（k8s-dynamic-shell 绝不声明 cross-tenant）
    SessionReuse        bool   // 同一实例多次 Exec（K8s Job 一次性后端为 false，但 Exec 仍可通过一次实例一次 Run 实现）
    PersistentRootfsInSession bool // 同一租约多次 Exec 之间容器可写层是否保留（dynamic-shell 在租约内同一容器内为 true）
    Pause               bool
    FileAPI             bool
    ExecTransport       string // "local" | "agent-stream"（supervisor/agent 长连） | "k8s-exec"
    WorkspaceModes      []string
    NetworkModes        []string // "inherit" | "none" | "egress-proxy"
    // K8s 原语与门控实测能力（非 K8s 后端全 false）：
    K8SDynamicContainers    bool
    K8SDynamicVolumes       bool
    K8SNetworkIsolatedPods  bool // 节点 declaredFeatures + CRI 支持均已验证
    K8SPerPodPIDLimit       bool
    RuntimeClasses          []string
    // 资源限制能力（对齐 ProbeResult 的 CanMemory/CanCPU/CanPids）：
    CanMemory, CanCPU, CanPids bool
}
```

注意把 `SessionReuse` 和 `PersistentRootfsInSession` 分开：对 Bash 工具来说，“每次 Bash 调用新建动态容器但挂同一个会话工作区卷”和“同一会话复用同一个动态容器多次 exec”是两种不同粒度。**v2.0 建议默认粒度是“租约 = 会话或单个 Agent 任务”，一个租约内在同一个动态容器里做多次 `Exec`**（工作目录 `cwd`、进程启动的开销低、环境连续）；跨会话不复用该容器。如果上层希望每条命令都换新容器 rootfs，也能以 `PoolMode` + `SessionReuse=false` 运行，但领取延迟会回到表 A 的亚秒级，不作为默认隐藏行为——这一点在灰度配置里必须显式可配并写进指标 label（`instance_reuse=lease` vs `per_command`）。

### 5.2 旧后端与现有 Manager 的接入

- `LegacyRunnerDriver` 包装现有 `Manager` 与四个 `Runner`：声明对应 `Capabilities`（例如 `process` 的 `IsolationClass="process"`、`CleanInstancePool=false`、`SessionReuse=false`、`NetworkModes=[]string{"inherit"}`，不许声明 `none`）。`Acquire` 返回逻辑 `Instance`，`Exec` 内部调用原 `Runner.Run` 并用 session workspace 维持路径；`Pause` 返回 `ErrCapabilityMissing`。
- **不改变 `Manager.Run` 的防降级语义**（`manager.go:49-52` 的不变量继续有效）：`RequireIsolation=true && AllowUnsafeFallback=false` 时绝不落 `process`；任何降级必须产生显式 `sandbox_degraded` 事件并在结果 `RuntimeDetail` 标明。
- `DefaultManager()` / `Configure()` 的兼容边界：旧 `DefaultManager()` 保留给未迁移调用方并打 deprecation 注释；新服务通过 `NewSandboxService(cfg SandboxConfig, deps...)` 构造实例级对象并注入 Engine/Workflow，**禁止新代码继续往全局 `Configure` 里塞池配置**。`Configure` 当前是整体重建并 `resetDefaultManager`（`config.go:112`、`manager.go:218`），热替换会把在途池实例账本换掉，实例级句柄才能避免这个坑。
- `Probe` 缓存从“进程内永久缓存”改为带 TTL（建议 15–30s，失败时可手动 `InvalidateProbe`）的缓存；K8s 类探测另外 watch 节点 `declaredFeatures` 变化主动失效。
- `FailureKind` 在现有 7 个（`types.go:15-24`）基础上新增：
  `FailurePoolExhausted`（`sandbox_pool_exhausted`）、`FailureIsolationUnsupported`（`sandbox_isolation_unsupported`）、`FailureLeaseFenced`（`sandbox_lease_fenced`）、`FailureQuotaExceeded`（`sandbox_quota_exceeded`）、`FailureNodeCapacity`（`sandbox_node_capacity`）、`FailureAdmissionDenied`（`sandbox_admission_denied`）、`FailureVolumeNotReady`（`sandbox_volume_not_ready`）、`FailureVolumeCleanup`（`sandbox_volume_cleanup`）、`FailureShellRetired`（`sandbox_shell_retired`）、`FailureSnapshotIncompatible`（`sandbox_snapshot_incompatible`）、`FailureRestoreHook`（`sandbox_restore_hook_failed`）、`FailureInterruptedByRestart`（`sandbox_interrupted_by_restart`）。同时新增 `FailureRuntime` 下的细分 HTTP 状态映射：409 → 内部重试不直接外抛、403 `NodeCapacity` → `FailureNodeCapacity`、422 → `FailureAdmissionDenied` 或参数错误（不可盲重试）。
- `CommandResult` 增补 JSON 字段（向后兼容，旧字段不删）：`AcquirePath`（`pool-hit` / `restore-local` / `restore-remote` / `shell-provision` / `new-pod` / `legacy`）、`FallbackFrom`（非空表示发生了显式允许的降级来源 Driver）、`DriverName`、`TrustDomain`、`IsolationClass`、`ReleaseAckMs`（异步释放场景）与 `SetupDuration`（领取/准备阶段耗时，区别于 `Duration` 总耗时），便于下游与基准脚本统一拆账。

### 5.3 包结构与依赖方向（防 Go import 环）

按第 2.1 节核实过的依赖关系，最终代码组织建议如下（新包名作为 F 域落点，实施时可按仓内命名习惯微调，但**方向不能反**）：

```text
pkg/sandbox/                    ← 核心契约、账本、策略、OutputLimiter；禁止 import pkg/tool、pkg/agent、pkg/engine
  ├── service.go / contract.go / capability.go / policy.go
  ├── ledger.go / lease.go / reaper.go / metrics.go
  ├── k8sclient/                ← K8s 窄客户端（REST + watch + raw log + 可选 exec）；只依赖 k8s DTO/stdlib，不依赖业务包
  ├── k8spod/                   ← k8s-pod Driver（重构 K8SRunner 或在其上收敛）；K8SRunner 旧入口保留薄包装
  ├── k8sshell/                 ← k8s-dynamic-shell Driver、壳池 reconciler、per-shell 状态机
  └── workspace/                ← WorkspacePlan、PVC 握手、git 接力、agent delta；通用部分供 pkg/worker 反向复用或调用
pkg/sandbox/agentproto/         ← supervisor 与 microVM guest agent 共用的线协议帧（Exec/Stdin/Stdout/Exit/File/Ready）
cmd/sandbox-supervisor/         ← 独立编译的轻量 supervisor 二进制（静态链接，打进精简 supervisor 镜像）
pkg/sandbox/microvm/            ← F10b 独立轨道（Node Agent / Firecracker / 快照 / UFFD），没立项前不进主构建链
```

工具侧调用方式：`pkg/tool` 不 import `pkg/sandbox`（保持 `pkg/tool` 轻依赖现状），在 `pkg/tool/tool.go` 定义窄接口（只用自己的小 struct）：

```go
// 放在 pkg/tool，避免 tool 依赖 sandbox，同时保持 sandbox 也不依赖 tool。
type CommandSandbox struct {
    Cwd, Command string
    Timeout time.Duration
    MaxOutputBytes int
    NetworkDisabled bool
}
type ToolSandbox interface {
    // RunToolCommand 由 Engine 装配的适配器把 SessionID/OwnerID/Team/TrustDomain 补全后交给 SandboxService。
    RunToolCommand(ctx context.Context, req CommandSandbox) (exitCode int, output string, err error)
}
// ToolContext 增加： Sandbox ToolSandbox `json:"-"`
```

`pkg/engine`（同时 import `tool` 与 `sandbox`）在 `QueryEngine` 上新增 `Sandbox sandbox.SandboxService` 字段（或经 `Config.Sandbox` 注入），写一个小 adapter 把 `CommandSandbox` 展开成 `CommandSpec` + `AcquireSpec`（带 `e.sessionFrom(ctx)`、`e.ownerFrom(ctx)`、`e.Config.Team`、`e.Config.Role`），并在**两处**构造 `ToolContext` 的地方（`pkg/engine/runner.go:1172` 与 `pkg/engine/edg.go:931`）统一填 `Sandbox: t.sandboxFor(ctx)`。这样 `BashTool` 只需判断 `if tctx != nil && tctx.Sandbox != nil`，为 nil 时走配置决定的默认策略（不得无条件回退裸 `RunProcessGuarded`）。

### 5.4 对外 API 与幂等（在提供远程控制面时启用）

当 `SandboxService` 以本地库形态嵌入 claude-go 时，下表映射为 Go 方法语义；当拆成独立 `claude-go-sandbox` 控制面服务时，对外暴露同名 REST 契约：

| 操作 / REST | 语义 | 必须携带 / 校验 |
|---|---|---|
| `POST /v1/sandboxes`（Acquire） | 按 `AcquireSpec` 获取实例；返回 `sandbox_id`、`lease`、`capabilities`、`acquire_path`、`expires_at` | `Idempotency-Key`、鉴权得出的 tenant/owner（不信请求体自报 owner）、`TrustDomain`、`MinIsolation` |
| `POST /v1/sandboxes/{id}/exec` | 在租约绑定的实例上执行命令；SSE/分块流式回 stdout/stderr/exit；宿主侧用 `OutputLimiter` 限流 | `lease.epoch`、`request_id`（同租约去重）、超时与输出上限 |
| `GET/PUT /v1/sandboxes/{id}/files` | 受限根目录下的文件读写；大文件分块 | `lease.epoch`、规范化路径与 symlink 校验、大小/digest 上限 |
| `POST /v1/sandboxes/{id}/pause`、`/resume` | 仅 `PauseResumer`/`LeaseResumer` 能力后端开放；K8s 壳不支持虚拟机快照，返回明确能力缺失或走“工作区快照+新容器”应用级方案 | `lease.epoch`、checkpoint ref、幂等键；Pause 成功后旧 lease 立即失效 |
| `DELETE /v1/sandboxes/{id}` | 幂等释放；立即执行 fence 并返回 `release_ack`；后台完成旧容器退出与卷回收 | `lease.epoch`（或内部管理面强制销毁凭证）、释放原因 |

每次租约状态变更递增 `epoch`。Driver、supervisor、guest agent 和账本都校验 `epoch`：租约释放后迟到的 `Exec` 请求即使带着正确的 sandbox ID，也必须因 `epoch` 过旧被 supervisor 拒绝（不能只靠“调用方不再发”的自觉）。在 K8s supervisor 模式下，supervisor 需要维护“当前租约 epoch + 当前允许的动态容器名”两个值，收到移除指令或更高 epoch 的新租约绑定时，拒绝一切旧 epoch 帧。

## 6. 生命周期、所有权与池化规则

目标态有两类池，它们的“干净”含义完全不同，必须分开画状态机、分开计量池命中率：

| 对比维度 | microVM 干净实例池 | K8s Warm 壳池 |
|---|---|---|
| 池里预放的对象 | 已恢复快照、运行了恢复钩子、**从未承载过任何租户**的 microVM | 常驻 supervisor、沙箱/Pod IP/网络命名空间已就绪、**没有任何用户动态容器**的空闲 Pod 壳 |
| 领取时做什么 | 原子 claim slot、绑新 epoch、挂 CoW workspace、guest 会话屏障 | 原子 claim 壳、PUT `/dynamic` **新增**全新名字的主容器和卷、等 Running+卷+agent 就绪 |
| 用后怎么处理 | **实例本身用后销毁**（不清洗 VM 内部状态再给别人）；销毁后由后台补货恢复新实例补位 | 动态容器被移除；**壳 Pod 本身保留**，但必须等旧容器 Terminated、卷清理完成才回到 `IdleClean` |
| 跨信任域复用 | 允许（因为整个 guest 都销毁重开，且新实例来自不可变干净快照）——前提是没有跨租约持久卷残留 | **绝不允许**。壳绑定一个 `TrustDomain`（默认还可收紧到 `per-tenant`）；不同信任域在池里物理隔离为不同桶 |
| 池 miss 时 | 走 `restore_local` 或 `restore_remote_cold`，结果标 `acquire_path=restore-*` | 新建一个壳 Pod 等它 Ready 再换壳（标 `acquire_path=shell-provision`），或策略允许时直接新建普通 Pod（`k8s-pod`，标 `new-pod`） |

### 6.1 microVM 实例状态机（独立轨道）

以下状态机仅在 F10b 立项并进入 microVM 实现后启用。`Ready` 状态严格只放未承载租户的干净实例，`Running` 实例绝不会回流到 `Ready`。

<figure>

```mermaid
stateDiagram-v2
  direction TB
  [*] --> Restoring
  Restoring --> Ready: guest ready + 干净检查
  Restoring --> Failed: 恢复/钩子失败
  Ready --> Leased: 原子 claim + epoch
  Leased --> Running: 首次 exec
  Running --> Pausing: 同租约 pause
  Pausing --> Paused: checkpoint 完整落盘
  Paused --> Restoring: 新 epoch + 兼容恢复
  Ready --> Releasing: 池缩容/TTL
  Leased --> Releasing: release/取消
  Running --> Releasing: release/TTL/故障
  Paused --> Releasing: checkpoint 保留或过期
  Releasing --> Released: 旧 lease 失效 + VMM 退出
  Released --> Cleaning: 快路径返回后
  Cleaning --> Collected: 卷/网络/元数据清尾
  Failed --> Cleaning: 看门狗回收
  Collected --> [*]
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 6：microVM 会话实例状态机（仅 microvm Driver 轨道）。Ready 是未承载租户的干净池实例；Released 只表示执行面已停止，Collected 才表示清尾完成。Running 实例不会回到 Ready，从机制上阻断跨租户复用。</figcaption>
</figure>

microVM 池命中路径的本地不变量（Node Agent 单写者、`slot generation`、一次性 claim token、节点重启反向发现 VMM/jail/tap/cgroup/UFFD socket 并回收孤儿）与 v1.1 保持一致：中心 DB 不进本地 slot claim 快路径；节点重启后未确认状态的实例按 `sandbox_interrupted_by_restart` 回收，绝不猜测旧 VMM 仍健康。

### 6.2 K8s Warm 壳生命周期与十条硬规则

壳的生命周期不等于租约的生命周期：一个壳可以先后服务同一信任域的多个租约，但在任一时刻（默认串行策略下）最多绑定一个外部用户租约、跑一个活跃的动态用户容器（supervisor 锚点容器不计入用户容器）。下面状态机画的是**壳及其槽位**的状态流转。

<figure>

```mermaid
stateDiagram-v2
  direction TB
  [*] --> ShellPreparing: 建壳 Pod 放置一次
  ShellPreparing --> IdleClean: supervisor Ready 且无负载
  IdleClean --> Claiming: 同信任域 claim + 记 epoch
  Claiming --> Preparing: PUT 加新名容器与卷
  Claiming --> IdleClean: 409 收敛失败/未提交
  Preparing --> Active: 容器+卷+RPC 就绪
  Preparing --> Releasing: 就绪超时/异常退出
  Preparing --> Quarantine: 403 NodeCapacity
  Active --> Releasing: Release / TTL / 过期
  Releasing --> CleaningSlot: 已返回 ack(已 fence)
  CleaningSlot --> IdleClean: 退出且卷清理确认
  CleaningSlot --> Retiring: 超时/卷卡 Unmounting
  Active --> Retiring: 失联/安全事件
  IdleClean --> Retiring: 缩容/空闲/版本过期
  Quarantine --> Retiring: 检查后退役重建
  Retiring --> [*]: 删壳 Pod 异步清尾
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 7：K8s Warm 壳与槽位生命周期（k8s-dynamic-shell Driver，对应节点为内部状态名）。壳从 IdleClean 进入租约，但释放时不直接回 IdleClean，必须经过 CleaningSlot 确认旧容器 Terminated、原始日志已归档且动态卷清理完成；超时、403 容量异常（先经 Quarantine 隔离）或残留一律走 Retiring 整壳销毁，绝不带疑问复用。</figcaption>
</figure>

**K8s 壳十条硬规则**（每一条都对应源码或实测坑，进 F6 验收用例）：

1. **命名单调递增、绝不复用未淘汰名字**：动态容器名用 `dyn-<shell序号或随机短码>-<lease单调seq>`（DNS-1123 label ≤63 字符），动态卷名用 `vol-<短码>-<seq>`。已移除容器在 `status.containerStatuses` 保留 `Terminated` 期间同名添加必被 **422** 拒绝（实测确认），不要试图“删完立刻用原名”。
2. **壳模板固定，动态阶段不碰禁区**：壳创建时直接设 `automountServiceAccountToken: false`（避免默认挂载的 `kube-api-access-*` 投影卷在 `/dynamic` 更新时被误删触发 422；若集群强制挂载，PUT 前必须原样保留所有现有 `spec.volumes` 里非本次新增的卷）；壳不挂 init 依赖变更，不动 `initContainers`、不改 QoS、不加 static/Windows Pod 到池里；`shareProcessNamespace` 显式设 `false`（保持容器间 PID namespace 隔离，supervisor 看不到也不需要管理别的容器内进程树）。
3. **新容器安全上下文与资源字段白名单**：新动态容器一律 `allowPrivilegeEscalation: false`、`runAsNonRoot: true`、`capabilities.drop: ["ALL"]`、只读 rootfs 或受限可写层（按工具链需求）、seccomp `RuntimeDefault`（或 `SecurityProfileOCI` 探测通过后指定 digest），资源只写 `cpu`/`memory`（写 `ephemeral-storage` 实测 422）；禁 `privileged`、`hostPort`、`cgroupOptions`（这三项实测都返回 422，应在本地提交前拦截，省一轮 API 往返）。
4. **单壳串行化写状态机（per-shell actor / mutex）**：同一壳的所有 `pods/dynamic` PUT 由一个 goroutine 串行处理，每次先 GET（或用 watch cache 确认 `resourceVersion` 最新）→ 深拷贝 spec → 只改本次负责的 `containers`/`volumes` 项 → PUT `/dynamic`；**409 的“重新 GET 合并并重试”（最多 3 次带抖动退避）只封装在 F4 客户端 `UpdatePodDynamic` 这一层**，F6 状态机不叠第二层 409 重试循环，只处理 `UpdatePodDynamic` 最终仍失败后的阶段收敛，避免多层重试叠加放大尾延迟。遇到 **403 NodeCapacity** 绝不原地猛重试——它表示节点可分配资源不足且更新被原子拒绝（spec/generation 不变），应立即把该壳或该节点桶标记容量不足并走换壳/扩容/降级策略。
5. **“Running + 卷 HostMounted + agent 就绪”三条件缺一不可**：动态容器状态要经历 `Unallocated`（kubelet 尚未分配，实测约 18ms 可见）→ `ContainerCreating`（kubelet 拉镜像/建容器/挂卷，Pod `Ready` 在此变 `False`）→ `Running`。watch 里看到 `Running` 还不够：若本次 PUT 新增了动态卷，必须确认对应 `volumeStatuses` 的 `hostPhase` 到达 `HostMounted`（实测 `volumeStatuses` 的 Pending 字面量就是 `"Pending"`），并收到目标容器/执行通道的就绪握手。**缺 ConfigMap/Secret 时容器会一直卡在 `ContainerCreating`（卷 Pending）而不是立刻报 CreateContainerConfigError**，所以 Driver 在 PUT 前必须先确保 ConfigMap/Secret 已创建，并对超时做有界回收（返回 `FailureVolumeNotReady` 并把壳送 `CleaningSlot`/`Retiring`）。
6. **会话控制面绕开 Pod Ready 抖动**：实测新增/替换容器进入 `ContainerCreating` 后，即使 supervisor 一直 Running，Pod `Ready` 和 `ContainersReady` 也会短暂变 `False`（约 0.3–0.5s）——普通 Service 的 Endpoints 会随之短暂摘除这个 Pod。因此：① `SandboxService` 与 supervisor 的会话控制通道**不用选择该壳的普通 K8s Service ClusterIP**，而是由 supervisor 主动外连 claude-go 控制面建立持久双向流（Mode A 网络下），或直连 Pod IP 的会话级端口（不经 Service 就绪门控）+ 心跳；② supervisor 保持长连，会话内 exec 复用该通道，换壳期间外部路由层按 `shell_id`/`sandbox_id` 路由到对应通道，不依赖 K8s Service 自动摘流/恢复。
7. **日志在 10 个 removed 状态上限之前归档**：kubelet 移除容器后 CRI 中容器消失，但 `status.containerStatuses` 里最多保留 10 个 `Terminated` 条目，超出按完成时间淘汰最早的。被淘汰前：原始 API `GET /api/v1/namespaces/{ns}/pods/{name}/log?container=<name>` 返回 200（服务端 `LogLocation` 允许 `validateContainer(..., true)`），但 `kubectl logs` 客户端和 `pods/exec` 都会拒绝（`allowRemoved=false`）。因此 F4 客户端必须提供 `RawContainerLog(ctx, ns, pod, container, opts)` 直连原始 REST，F6 在状态确认移除后即拉取归档（或由 supervisor 实时转发日志流，不依赖事后拉取）；严禁用 `kubectl logs` 做归档链路。状态已被淘汰且日志未归档 = 记 SLO 严重事故计数（门禁要求为 0）。
8. **壳回池前必须“容器真退 + 卷真清 + 会话状态清零”**：`release_ack` 只返回“已 fence”；后台 `CleaningSlot` 必须同时满足：a) 目标容器在最新 GET Pod 中不再处于非终止运行状态（`status.containerStatuses` 中该名为 `Terminated` 且 `containerID` 对应实例已结束，必要时节点/ kubelet 状态确认 CRI 已退出）；b) 本次新增的非持久动态卷已从 `spec.volumes` 移除且不再挂 `HostMounted`/`Unmounting`（实测移除容器后 2.89s 时 `emptyDir` 仍 `HostMounted`，必须等它消失或确认回收完成）；c) supervisor 清理该租约的 exec 去重表、打开的文件句柄/流、环境变量、令牌与路由映射。若工作区在预挂 PVC 上，下一租约必须使用新的隔离子目录/generation（不能沿用上一个租约的私有 `.env`/token 文件），具体按 `WorkspaceMode` 执行。
9. **绝不跨信任域借壳，跨信任域借节点也要谨慎**：池的 key 至少包含 `(trust_domain_hash, tool_image_digest, runtime_class, network_mode)`。`trust_domain` 由服务端策略把 `OwnerID`/`Team` 映射得到（例如同一企业内可信构建团队映射为一个信任域，外部匿名贡献者代码每个 owner 或全局 `untrusted` 桶单独隔离）。`untrusted` 信任域下如果开共享壳池，壳仍只能复用于**同一个 owner**（`per-tenant` 壳池）——因为不同外部用户之间绝不能共享 netns/IPC。跨不可信 owner 的隔离只能选 `k8s-pod`（新 Pod）或强隔离后端。
10. **节点失联、驱逐或壳 NotReady 超限时，租约判死可重试而非静默继续**：壳 Pod 固定在原节点，节点故障/驱逐/关机不会触发重调度。watch 断连或节点 `Ready=False` 时，Driver 在宽限窗口内尝试重连 supervisor；超时仍未恢复则对该 lease 执行 fencing（递增 epoch、账本标 `interrupted_by_restart`），返回带明确 `FailureKind` 的错误让上层决定是否在新实例重放命令。**绝不把失去联系的租约假装成“仍在正常运行”**。壳长期运行后即使健康，也按最大存活时间（如 2–6h，可配）滚动退役重建，避免内存碎片、cgroup/IPC 累积和内核长周期暴露面。

### 6.3 过载、池耗尽与降级矩阵

降级只能发生在**满足同一 `MinIsolation` 与 `TrustDomain` 规则**的后端之间。下表是明确允许与明确禁止的行为：

| 场景 | 默认策略（可配） | 结果标注 | 严格禁止 |
|---|---|---|---|
| `k8s-dynamic-shell` 某信任域池耗尽（无空闲 `IdleClean` 壳） | 有界等待（如最多 300ms–1s，按 `Acquire` ctx 决定）等壳释放回池 → 超时后新建壳 Pod 或按策略回退 `k8s-pod` 新 Pod（若镜像/工作区支持且隔离级同为 `container` 且信任域策略允许独立新 Pod） | `acquire_path=shell-provision` 或 `acquire_path=new-pod`（回退时另附 `fallback_from=k8s-dynamic-shell`）；指标记 `pool_miss` 原因 | 借其他信任域的空闲壳；把不可信任务降级到 `process`/`native`；无上限排队不返回 |
| `pods/dynamic` 返回 403 NodeCapacity | 标记当前节点壳包络容量紧张（带冷却 TTL），换其他 `IdleClean` 壳；同节点普遍不足则新建壳走 Scheduler 找其他节点或退 `k8s-pod` | `FailureNodeCapacity`（若最终失败） | 修改原壳正在运行的其他容器去抢资源；把 privileged 塞进新容器绕过 |
| `k8s-dynamic-shell` 所需 Alpha 门控/准入未就绪 | 部署时 readiness 就不给池标 Ready；运行期 feature 被关时，新建请求切到 `k8s-pod`（若调用方隔离要求允许）或直接 `FailureRuntime` | `Probe.OK=false` + 明确 `Detail` | 报告“warm 池命中”但实际偷偷新建普通 Pod 且不标 `acquire_path` |
| `microvm` 干净池耗尽 | 有界队列或 `FailurePoolExhausted + Retry-After`，或显式同步 `restore_local` | `acquire_path=restore-local` | 跨租户复用用过的 VMM；不可信 microVM 任务回退裸 Docker/process |

## 7. 模板、镜像、快照与恢复

K8s 后端的“模板”是一个带 supervisor 锚点、固定资源包络与预拉策略的 **Pod 模板 + 工具链容器镜像集合**；microVM 后端的“模板”仍是 **vmstate + memfile + rootfs + manifest** 兼容制品。两者都在离线或后台准备，都不允许把构建过程塞进在线领取请求。

### 7.1 K8s 壳模板与工具镜像规范（k8s-dynamic-shell / k8s-pod）

壳模板（`ShellTemplate`）由配置与 F1 类型系统固化，所有壳 Pod 都按同一模板生成：

| 模板维度 | 规范 | 依据 / 违反后果 |
|---|---|---|
| 基础骨架 | 普通 Pod（非 static、Linux）；1 个常驻 `supervisor` 主容器；无 initContainers（避免动态更新触碰 init 约束与 Ready 检查复杂化）；`shareProcessNamespace: false`；`automountServiceAccountToken: false` | `pods/dynamic` 校验要求 Running、init 完成、非 terminating；关掉 token 投影卷可避免误删卷触发 422（若环境强制注入 token 卷，PUT 必须原样保留它） |
| 安全上下文 | Pod/容器级 `securityContext`：`runAsNonRoot: true`、`allowPrivilegeEscalation: false`、`capabilities.drop: ["ALL"]`、`seccompProfile: RuntimeDefault`；rootfs 只读（`readOnlyRootFilesystem: true`，为 `/tmp` 单独挂小 `emptyDir` 或内存卷） | `SecurityProfileOCI`（KEP-6061）需 CRI `seccomp_profile_oci` 支持，仅作为探测通过后的增强，不作基线硬依赖 |
| 资源与 QoS | 壳创建时固定 `spec.resources`（Pod 级预算，v1.38 GA）或显式容器 requests/limits，确定固定 QoS（推荐 Guaranteed 或受限 Burstable）；`max_concurrent_cleanups` 上限保护 | QoS 创建后不可改（动态变更 422）；动态容器只写 `cpu`/`memory`（写 `ephemeral-storage` 422） |
| 固定卷（持久工作区） | **PVC 必须在壳创建时静态写进 `spec.volumes`**，新动态容器用同名 `volumeMounts` 引用（挂载点/子路径由新容器声明） | 首版 Alpha **不允许通过 `/dynamic` 动态加挂 PVC**，也不允许改已有容器的 `volumeMounts`；新增动态卷只能用 `configMap/secret/projected/emptyDir`（`image` 卷禁入快路径，见 §8.2） |
| 生命周期与清理 | `terminationGracePeriodSeconds`（壳级 supervisor 与默认动态容器建议 3–5s 并配合优雅退出，测试阶段实测标定）、`activeDeadlineSeconds`（若限制壳最大生命可不用，改用控制面滚动退役）、明确 `labels`（`claude-go.io/sandbox-shell=true`、`claude-go.io/trust-domain=<hash>`、`claude-go.io/template-revision=...`）与 `nodeSelector`/`tolerations` 绑定专用 v1.38 节点池 | 壳固定在原节点不重新调度；标签必须能被 F3 reaper 与 F9a 池控制器同时识别，孤儿壳可由 reaper 按标签+账本对账回收 |
| 可用性策略 | 壳本身不用 `livenessProbe`/`readinessProbe` 的 HTTP 探针指向会被换壳影响的端口；存活判断由 supervisor 主动外连心跳 + 控制面 watch 双重判定 | `NetworkIsolatedPods` 下 HTTP/TCP 探针直接不允许；普通模式下 Pod Ready 在换容器期间会短暂 False（属正常现象） |
| 动态卷开关 | 不使用动态卷的模式（纯预挂 PVC 或工具镜像自带只读文件系统）不要求 `DynamicNodeLocalEphemeralVolumes`；使用动态 emptyDir/ConfigMap 卷的桶才要求节点 `declaredFeatures` 同时含 `DynamicNodeLocalEphemeralVolumes` | KEP-6395 与 KEP-5972 是两个独立 Alpha 门控，按需声明比全池强绑更少门控依赖 |

**工具链镜像与预拉策略**：

- 动态加入的用户容器镜像必须固定 digest（`registry/...@sha256:...`），禁止 `:latest`。镜像是“内容”的一部分，壳模板按 `(trust_domain, toolchain_digest, network_mode, runtime_class)` 分桶；若同一壳允许换工具镜像，桶 key 就不能写死镜像 digest，而应限定在该信任域允许的镜像白名单集合内（池桶 key 使用 `toolchain_pool_class`，如 `go-1.26` / `py-3.12` / `node-22`，具体 digest 仍在桶内唯一固定）。
- 预拉必须由显式机制保证：专用节点池 DaemonSet / 预拉 Job 在节点加入池前和镜像 revision 更新时把 S-K8S 与 supervisor 镜像拉进 containerd，并设置 `imagePullPolicy: IfNotPresent`（digest 不可变，安全）。预拉失败的节点不进池。
- 未预拉冷拉单独计 `ondemand` 冷拉指标，绝不在 warm 领取统计里把拉镜像时间藏进“后端慢”一笔带过。
- `supervisor` 镜像与工具链镜像解耦：supervisor 是精简静态二进制（CGO_ENABLED=0，无 shell 依赖也可跑，仅 <30MiB），自身镜像预拉到所有池节点。动态容器如何执行命令见 §8.3（不要求往每个用户工具镜像里预装 agent 二进制——supervisor 可以通过 `pods/exec` 或共享卷注入/远程通道辅助拉起，具体传输由 `ExecTransport` 如实声明）。

### 7.2 microVM 模板：不是三个文件，而是兼容制品（仅 F10b 轨道）

模板 DSL 至少描述：OCI 基础镜像、guest kernel、依赖安装、guest agent、环境预热、ready probe、资源建议、网络默认策略、checkpoint/restore hooks。

构建流水线：

```text
拉取并锁定 OCI digest
  → 生成 rootfs
  → 真实冷启动 microVM
  → 安装依赖、预热语言运行时和 guest agent
  → 清除凭证、随机种子文件、机器/任务身份和旧连接
  → 应用级 quiesce + ready probe
  → 暂停 vCPU/设备，处理块 I/O 屏障
  → full snapshot + fsync
  → 生成 manifest、签名、兼容性指纹和热页元数据
  → 上传不可变制品并执行一次干净恢复验收
```

制品 manifest 至少包含：

| 类别 | 字段 |
|---|---|
| 身份 | template_id、immutable revision、source OCI digest、构建来源、签名 |
| VMM | binary digest、snapshot format version、设备模型、jail/seccomp 版本 |
| Guest | kernel/initrd digest、guest agent protocol、hook bundle digest |
| 主机等级 | CPU arch/model 或 CPU template、宿主 kernel 等级、GIC/必要 feature |
| 内存 | memfile digest、稀疏布局、chunk index、压缩算法、dictionary、hot pages |
| 状态与磁盘 | vmstate digest、rootfs digest、只读磁盘列表、必要的块设备配置 |
| 运行策略 | 默认资源、网络策略、恢复屏障、允许的目标节点等级 |

恢复前必须逐项校验。Firecracker 官方要求快照在兼容的软件和硬件配置上恢复，因此宿主内核升级、VMM 升级、CPU 节点池变化都触发新 revision 或专项兼容验证，不能“先恢复试试”。


### 7.3 本地 File/mmap 是基线快路径（仅 F10b 轨道）

- memfile 不可变，以 `MAP_PRIVATE` 映射；未访问页由宿主按需读入。
- 同节点同 revision 的未修改页可共享 page cache；guest 写入进入私有匿名 CoW 页。
- 恢复期间不得改写共享 memfile；所有内容以 digest 寻址并只读打开。
- vmstate 恢复、rootfs clone、netns/tap 准备并行执行；`resume` 后必须经过 restore hook 和 guest readiness 才算 Ready。
- 热页列表用于补货时预取，不把完整 memfile 预读当成默认行为。

rootfs 采用 `FICLONE`/reflink。节点 probe 必须真实创建并校验 clone；不支持 reflink 的文件系统不能进入标准节点等级。禁止在快路径静默退化为全量复制。


### 7.4 UFFD 是远端缓存路径，不是本地性能装饰（仅 F10b 轨道）

UFFD 路径组成：

```text
VMM(Uffd/SharedMemfd backend)
  ↔ 每实例 page-fault handler
  ↔ L1 chunk cache / L2 AZ cache / L3 object store
```

设计要求：

1. 按页对齐的 chunk index，支持 `UFFDIO_COPY`、零页和去重；压缩格式与 dictionary 写入 manifest。
2. 关键热页在 resume/readiness 前预取；后台按访问记录预取下一批工作集。
3. 每实例 handler 有 CPU/内存/并发上限、请求合并、页级去重、超时和指标。
4. handler 崩溃、socket 异常、远端超时或 checksum 失败时，看门狗必须销毁对应 VMM 并返回 `sandbox_page_fault_failed`；Firecracker 官方明确指出 handler 退出可能使 VMM 永久等待。
5. handler 与 UDS 位于 jail 约定边界内，socket 只对 VMM/handler 可见；处理 `UFFD_EVENT_REMOVE` 等事件，不能只实现正常缺页。
6. UFFD 有独立功能开关。只有实验证明冷节点收益覆盖复杂度后才进入生产；本地 File 后端始终是默认可回退路径。


### 7.5 恢复正确性屏障（仅 F10b 轨道）

| 状态 | 快照前 | 恢复后、Ready 前 |
|---|---|---|
| 时钟 | 应用 quiesce，记录快照时间 | 校验 KVM clock/wall clock，刷新 guest 时间同步与定时器 |
| RNG | 删除随机种子文件，不在模板中生成长期密钥 | 验证 VMGenID 通知/重新播种；重新生成用户态 PRNG、密钥与 request ID |
| 身份 | 移除 tenant、machine、task、token | 新 sandbox ID、boot identity、hostname、短期租约身份 |
| 网络 | 关闭或隔离旧连接，清理 ARP/neighbor | 独立 netns/tap；按模板采用固定 guest IP + 宿主 NAT 或明确重配；新外部身份 |
| 连接与缓存 | 关闭 DB/HTTP/TLS 连接池，清 DNS 和会话缓存 | 禁止重放旧请求，重建连接池和运行时缓存 |
| 文件系统 | 应用写屏障、必要 sync、块 I/O drain | 校验 rootfs/workspace generation，禁止挂错旧租约卷 |
| guest agent | 完成 ready probe 后停在已知屏障 | 校验协议版本、epoch、nonce、exec 去重表，再开放 API |

Linux 较新版本可借 VMGenID 触发内核 CRNG reseed，但这不自动解决用户态缓存的随机数、token、密钥和唯一 ID；恢复钩子仍必须显式处理并做批量克隆测试。


## 8. 工作区、执行与文件语义

### 8.1 工作区模式映射：复用 `pkg/worker` 资产，补齐沙箱语义

`pkg/worker/workspace.go` 已经定义并验证了三种 `WorkspaceMode`（`local`/`pvc`/`git`，`:54-63`）、PVC 双向握手（控制面写 `.control`/`.ctl`、worker 读不到回执文件即拒绝执行，防陈旧目录被当成新工作区）、`GitWorkspace`/`WorkspaceReport`（`:102-127`）与分支模板 `claude-go/ws/{team}`（`:164`）。F7 直接复用这套语义，而不是另造协议：

| 沙箱工作区模式 | K8s 实现方式（k8s-dynamic-shell / k8s-pod） | microVM 实现（F10b） | 隔离与清理要点 |
|---|---|---|---|
| `WorkspacePVC`（推荐共享存储集群首选） | PVC 在壳创建时**预声明在 Pod spec**（RWX 或可并发挂载的卷）；新动态容器挂载该 PVC，会话根目录为 `<mount>/<tenant>/<session>/<generation>`，并在目录内放置 `.claude-go-ws` 双向握手文件 | 通过 virtiofs/NFS/预挂卷或 guest 内挂载点映射（显式 capability，不可信 guest 默认不开宿主目录直通） | `generation` 每次租约递增，下一租约用新子目录或经过清理校验的新 generation 目录；释放时清理临时 token/`.env`，不删用户未提交 diff（diff 先收集到 artifact） |
| `WorkspaceGit`（代码任务标准） | 动态 `emptyDir` 挂 `/workspace`（或通过 `configMap` 注入受限只读 token / 由 agent 通过 egress proxy 带凭证拉取），supervisor/Exec 初始化流程执行 `git fetch/checkout` 或应用基座 bundle；完成后产出 `WorkspaceReport`（分支 `claude-go/ws/...`、base/head commit、未提交文件清单） | 同语义的 git 模式 + CoW workspace 加速 | 远端 git 凭证**绝不写进 git config 明文落盘长期保留**；优先由宿主侧 Secret Broker 做一次性 fetch token 或凭证代理注入；壳回池前动态 `emptyDir` 随容器/卷移除而销毁 |
| `WorkspaceEmptyDir`（纯临时无状态任务） | 动态 `emptyDir` 挂 `/workspace`，基座缓存通过 supervisor 数据通道或预挂只读共享卷 + reflink/cp 注入 | 本地 NVMe CoW 目录挂入 guest | 会话结束不承诺持久；需要的结果必须通过 `CollectArtifacts` 或显式文件上传取出 |
| `WorkspaceLocal`（仅本地 Legacy 后端） | 不适用（返回 `sandbox_capability_missing`） | 不适用 | 保留给 `LegacyRunnerDriver` 在本机 cwd 执行 |

PVC 的容量、存储类、RWX 支持和 `volumeSnapshot` 能力属于集群属性，Probe 时检测并写进 `Capabilities.WorkspaceModes`：例如 `local`（`ReadWriteOnce`）PVC 不能被分散在不同节点的多个壳同时挂载，跨节点壳池要么限定单节点可用区/节点集，要么选 RWX 存储类（NFS/CephFS 等）。这一点必须在 F7 设计文档里写死，不能假设所有集群 PVC 都能同时挂给 10 个壳。

### 8.2 动态卷规则与反模式

1. **只用四种进热路径的动态卷类型**：`emptyDir`、`configMap`、`secret`、`projected`。`image` 卷（KEP-6395 支持类型之一）**不进默认热路径**：官方 E2E 对坏 image 卷移除有分钟级（注记达 2m3s 级）等待的 TODO，而 `slot_recyclable` 目标是 p99 <4s。确需按镜像分发只读工具层时，优先把工具打进主容器镜像或预挂载卷。
2. **动态卷生命周期跟着本次租约走**：本次 PUT 新加的卷命名为 `vol-<seq>`，只挂给本次新增的动态容器（首版 Alpha 不允许改已有容器的 `volumeMounts`）。移除容器时或确认 Terminated 后，在同一后续 PUT 里把不再被任何存活容器引用的 `vol-<seq>` 从 `spec.volumes` 删掉（注意：不要一次 PUT 删掉仍有存活容器挂载的卷，校验会拒绝）。
3. **等待卷状态收敛，不猜固定 sleep**：watch `status.volumeStatuses`。实测现象包括：正常新增约 925ms 到 `HostMounted`；移除容器 2.89s 后 `emptyDir` 仍 `HostMounted`（卸载滞后）；缺 ConfigMap 时 36ms 内进入 `Pending` 并卡住目标容器 `ContainerCreating`（补建 CM 后 485ms 启动）。因此规则是：
   - 先创建 ConfigMap/Secret（注意容量 ≤1MiB 限制与 RBAC），确认存在后再发 `pods/dynamic` PUT；
   - 壳回池要求所有本次会话卷从 `spec.volumes` 移除，且 `volumeStatuses` 中对应条目消失或不再是 `HostMounted`/`Unmounting`；
   - 超过 `volume_cleanup_timeout`（建议 3s，总 `slot_recyclable` 预算内）仍未收敛 → 壳直接进 `Retiring` 删整个 Pod，由 kubelet 在 Pod 删除流程里完成卷回收，同时把未释放卷写入 F3 reaper 的对账清单。
4. **动态卷不是持久化**：所有 node-local 临时卷在 Pod 删除、节点故障时丢失。产物与工作区结果必须在工作流完成节点或显式 checkpoint 时外置（对象存储/远端 git/PVC），不能假设壳还在数据就还在。

### 8.3 Exec 通道、文件与输出安全：supervisor 与 guest agent 共用协议

无论后端是 K8s 壳还是 microVM，会话实例都需要“在指定容器/guest 内启动进程、双向流式 stdin/stdout/stderr、退出码、取消信号、文件读写、就绪探测”。F6 supervisor 与 F10b guest agent **共用 `pkg/sandbox/agentproto` 线协议**，只是承载传输不同：

| 传输通道 | 适用场景 | 优缺点与定位 |
|---|---|---|
| **supervisor 主动外连长连**（gRPC 双向流或 WebSocket over TLS，推荐） | K8s 壳模式 A（普通 Pod 网络）；microVM guest agent 也可主动连宿主 vsock/代理端点 | 不依赖 apiserver/kubelet 转发 exec，不受 SPDY 超时与 Pod Ready 抖动影响；会话内 `Exec` 启动开销目标 p99 <30ms。身份靠一次性 bootstrap token + lease epoch 认证，绑定 `shell_uid` |
| **`pods/exec`**（Kubernetes exec 子资源） | `NetworkIsolatedPods`（仅 loopback、supervisor 无法主动外连出 Pod）模式 B；supervisor 长连尚未建立时的兜底 | 需 RBAC `pods/exec` `create`（v1.38 GA 门控 `PodsExecPermission` 锁定 create 权限校验）；走 apiserver→kubelet:10250→CRI，冷握手延迟更高（目标 p99 <150ms）；对**已移除**容器 exec 一律拒绝（源码 `allowRemoved=false`） |
| **CRI 不可达时的文件/命令注入** | 不支持：不在 supervisor 里替用户跑 `bash -c` 来模拟多容器执行 | 明确架构纪律：supervisor 容器本身只跑管理进程，用户命令必须在目标动态容器或目标 microVM 内执行，避免把工具链依赖塞进 supervisor 镜像 |

为了**不在每个用户工具镜像里预装 agent**，在目标动态容器内启动执行进程有两种具体做法（F6 在 PoC 中对比后固定其一为主实现，另一种为兼容回退）：

1. **supervisor 通过共享命名空间辅助启动**：壳模板设 `shareProcessNamespace: false`（保持 PID 隔离），supervisor 不跨容器 nsenter（那需要 `SYS_PTRACE` 特权，违反安全基线）；替代做法是 `pods/exec` 在目标动态容器里拉起一个短生命周期 `sh -c 'exec /path/to/relay'`（relay 二进制从**共享的 `emptyDir` 挂载目录**读取——supervisor 挂载同一 `emptyDir` 卷，启动时把静态 relay/agent 二进制写进去，目标动态容器也挂载同一卷到 `/run/claude-relay`）。这样目标工具镜像**不需要预装任何 agent**，而拉起后 relay 与 supervisor 之间走 Pod 内 loopback UDS/TCP 通信，后续 `Exec` 不再走 `pods/exec`。
2. **目标容器入口即最小入口包装**：若业务工具镜像允许以 `command: ["/run/claude-relay/bin/exec-entry"]` 启动（同样来自共享 `emptyDir` 注入的二进制），则连拉起那一下都不需要 `pods/exec`——`pods/dynamic` PUT 直接指定该容器 `command` 为 relay 启动器，它启动后立刻连 supervisor 报告 ready 并等待 `Exec` 帧。动态容器允许自定义 `command`（只有“改已有容器的 command”被禁，新容器创建时指定 `command` 完全合法）。

上面第 2 种方式最贴合 K8s 原语：**新增动态容器时指定 `command` = 共享卷里的静态 relay 二进制**，无需修改工具镜像、无需 `pods/exec` 权限、容器从创建那一刻就是受管执行代理，生命周期与动态容器完全重合（容器退出 = relay 退出 = kubelet 上报 Terminated），彻底避免“supervisor 里残留子进程但容器显示还在”的状态错位。F6 默认采用此设计，§8.3 的所有 `Exec` 帧都发给目标容器内的 relay，supervisor 只做路由/日志汇聚/卷管理。若某镜像无法覆盖 `command`（极少见），才回退 `pods/exec` 拉起 relay 并如实标 `ExecTransport=k8s-exec`。

通用执行与文件安全规则（对所有 Driver 生效）：

- **请求去重与 epoch**：所有 `Exec` 帧携带 `(sandbox_id, epoch, request_id)`。relay/agent 在同一 epoch 内缓存已完成 `request_id` 的结果或状态，重复请求直接回放状态而不二次执行；epoch 小于当前绑定 epoch 的帧一律拒绝并关闭连接。
- **真实退出码与取消**：进程退出码原样透传（修复 `K8SRunner` 硬编码 `ExitCode=1`）。取消/`ctx` 超时先向进程组发 SIGTERM，经过 `grace`（默认 2–5s）再 SIGKILL；远端取消帧也要发到 relay，不能只断本地 HTTP 连接把远端进程留着跑。
- **流式输出限制**：stdout/stderr 分通道流式回传，宿主复用 `OutputLimiter` 做总量/预览/落盘三档限制；supervisor 与 relay 侧也设单帧与未消费缓冲上限（背压），防恶意命令瞬间输出把控制面内存打爆。
- **文件路径与权限**：`ReadFile`/`WriteFile` 在目标容器内以 `workspaceRoot` 为 canonical root 解析（`filepath.EvalSymlinks` 或 `openat2` 风格逐级 `O_NOFOLLOW` 校验），拒绝 `../`、绝对根逃逸和跨根 symlink；写入带大小上限与原子 rename（临时文件 + rename），避免半写文件被后续测试读到。需要写出工作区外的系统配置（如 `/tmp/...`）必须走 `CommandSpec` 显式声明的允许路径。
- **环境变量**：容器 `env` 由 Driver 从 `spec.Env` 经 **allowlist 过滤**后构造（去除 `KUBECONFIG`、云密钥、模型 provider key、SSH agent socket 等）；敏感短期值优先通过 tmpfs Secret 卷挂载或 `stdin` 首帧注入，不进 `ps` 可见的命令行参数，也尽量不进可被同 Pod 其他进程通过 `/proc/<pid>/environ` 读取的环境（`shareProcessNamespace=false` 时跨容器 `/proc` 互不可见，提供额外保护，但仍以最小下发为准）。

## 9. 网络、凭证与隔离基线

### 9.1 K8s 网络两档模式（k8s-dynamic-shell / k8s-pod）

| 维度 | 模式 A：普通 Pod 网络 + NetworkPolicy + Egress Proxy（一期默认推荐） | 模式 B：`NetworkIsolatedPods`（仅 loopback，强断网实验档） |
|---|---|---|
| 门控与 CRI | 无 v1.38 Alpha 门控要求；CNI **必须支持并真实执行 NetworkPolicy**（canary 实测：同 namespace 另一个测试 Pod 直连被拒才通过） | 需 K8s 1.38 Alpha 门控 `NetworkIsolatedPods`（KEP-6313）在 apiserver 与 kubelet 开启、节点 `status.declaredFeatures` 含该特性，且 CRI 支持 `pod_network_isolated` |
| 网络命名空间与 IP | 壳有正常 Pod IP、完整 netns；新动态容器共享该 netns/IP | `spec.podNetwork: Isolated`（仅在**创建壳 Pod 时**设定，不能靠动态 PUT 把一个已有 IP 的壳改成 Isolated——所以模式 B 必须是独立的壳池模板）；无 Pod IP、仅 loopback、不进 Service、禁 `hostNetwork`/`hostPort` |
| 探针与生命周期限制 | 可配探针（但见 §7.1 理由不推荐把会话可用性绑在 HTTP Ready 探针上） | 禁 HTTP/TCP/gRPC 探针与生命周期 handler（API 校验拒绝）→ 壳的就绪完全靠 exec 或控制面主动探测 |
| 出网与 DNS | 默认 NetworkPolicy `policyTypes: [Ingress, Egress]` 且 `egress: []`（全拒绝）；按需放行 kube-dns 到指定 DNS + 到 egress proxy 的端口，**不放行直连公网/metadata/RFC1918** | 天然无外部网络可达性（内核网络栈无对外接口）；如需访问包管理缓存，只能在本地预置只读缓存卷或短期打开受控桥接（一旦改网络模式就要重建壳） |
| supervisor 控制通道 | supervisor **主动外连**控制面长连（出站目标白名单只放行控制面 Service IP:Port，且允许 Pod 内 loopback 通信） | supervisor **不能主动外连控制面** → 控制与 `Exec` 只能走 `pods/exec`（apiserver→kubelet→CRI）或本地共享卷/UDS 文件轮询信箱；relay 通过共享卷与 supervisor 交互 |
| 同壳共享风险 | **NetworkPolicy 管的是 Pod IP 之间流量，管不到 Pod 内部 loopback**：同壳两个容器可以通过 `127.0.0.1:<port>` 互连，也能通过共享 IPC 通信 | 同样存在同壳 loopback 互通，但外部网络面收敛到零 |
| 适用信任域 | 可信内部/同团队信任域（`TrustDomain` 绑定壳池），配合 per-tenant 或 per-team 桶 | 同团队强断网构建/测试；仍**不**因为 loopback-only 就变成跨不可信租户共享壳的理由 |

`NetworkMode` 三态在上述两档上的落值规则（F8 实现统一求值函数，输入 `cfg 默认策略` + `AcquireSpec.NetworkMode` + `Driver Capabilities`，输出确定的生效模式）：

| `cfg` 默认 | `AcquireSpec.NetworkMode`（或旧 `NetworkDisabled`） | 结果策略 | 后端不支持时的行为 |
|---|---|---|---|
| 禁网（默认安全姿态） | `NetworkInherit` 或旧 `NetworkDisabled=true` | `NetworkDisabled`（模式 A 下发默认拒绝 NetworkPolicy；模式 B 仅 loopback） | 若 CNI 不支持 NetworkPolicy 或后端无网络隔离能力 → **拒绝执行并返回 `sandbox_isolation_unsupported`**（若调用方显式允许降级且原 Runtime 支持则走对应 runtime），绝不嘴上禁网实际直连 |
| 禁网 | `NetworkAllowed`（调用方显式申请出网） | 需策略层二次授权（`AllowNetworkOverride` + 角色/Team 白名单）后才允许 `egress-proxy` 模式；未授权按 `NetworkDisabled` 处理并记录审计事件 | 同拒绝策略 |
| 允许受控出网 | `NetworkInherit` | `egress-proxy`（走 NetworkPolicy 限制只能到 proxy） | 无 proxy/策略支持则报错，不裸放全互联网 |

### 9.2 microVM VMM 与节点加固（仅 F10b 轨道）

- VMM 以独立 UID、jail、mount/pid/net namespace、cgroup、seccomp-bpf 运行，禁 new privileges，文件描述符最小化。
- Node Agent 的特权操作收敛到窄接口；API 解析、租户输入和调度逻辑不直接获得无约束 root shell。
- `/dev/kvm`、`/dev/userfaultfd`、TAP 和卷操作按最小权限授权；不向 guest 暴露宿主 socket。
- guest 内是否拥有 `NET_ADMIN` 只影响 guest 网络；宿主 tap、netns、NAT、防火墙始终由 Node Agent 控制。
- 所有运行时二进制、guest kernel、模板和 hook 都有签名、SBOM、版本和回滚记录。


以及 microVM 的网络与凭证默认规则（沿用 v1.1）：

- IPv4/IPv6 双栈默认拒绝，不仅靠“禁用 IPv6”堵漏。
- 默认阻断 metadata、link-local、宿主管理面、未授权 RFC1918/集群服务和直接 DNS。
- 需要出网时，流量只能到 per-tenant egress proxy；DNS 解析、CONNECT/SNI/HTTP 审计与目的策略保持一致。
- Secret Broker 按 tenant、task、domain、方法和时效签发/代用短期凭证；guest 最多持有无法直接访问上游的租约 token。
- 快照构建和 checkpoint 前不得包含真实凭证；恢复后由 broker 重新授权，旧租约 token 不可重放。
- 依赖下载与测试分阶段：dependency-sync 可访问包代理，build/test 默认无网并复用受控 cache。


### 9.3 K8s 准入覆盖、最小 RBAC 与凭证代理

K8s v1.38 源码里有一个不能假装看不见的事实：`DynamicREST.Update`（`pkg/registry/core/pod/storage/storage.go:495-497`）的**通用 fail-closed 准入强制覆盖仍是 TODO**（PR #142810 尚未合并进该基线）。默认聚合的 `admin`/`edit`/`view` ClusterRole 也**不包含** `pods/dynamic`（这既是保护也是陷阱：给运维角色补权限时必须显式加，而自定义粗放的 `pods/*` 通配又会意外放出这个权限）。因此 F8 必须把集群侧准入当成必检交付物，而不是“代码里我们只会传合法字段”。

**集群侧准入四层防线**（落地 YAML 放 `deploy/sandbox/policy/`，F8 提供启动/定时自检脚本）：

1. **RBAC 按角色精确拆**，绝不用 `resources: ["pods", "pods/dynamic"]` 之外再加 `verbs: ["*"]`：
   - **壳供给角色 `sandbox-shell-provisioner`**（给壳池控制器用的独立 ServiceAccount）：`pods` 的 `create, get, list, watch, delete`（限沙箱专用 namespace），**不给 `pods/dynamic`**。
   - **壳换容器角色 `sandbox-shell-dynamic-editor`**（给 Driver 的专用 ServiceAccount，与上面分开或合并时列清两条 rule）：`pods` 的 `get, list, watch`（不直接给普通 `pods` `update`/`patch`！普通 update 改不了运行中容器集合，给了反而扩大攻击面）+ `pods/dynamic` 的 `update`（PUT 子资源对应 verb `update`；读取 spec 走上面 `pods` 的 `get` 即可，`pods/dynamic` 的 `get` 若非必要可不授，上线前按真实 RBAC 鉴权响应核对最小集）。模式 A 默认**不给 `pods/exec`**；模式 B 或兜底通道单独角色按需授 `pods/exec` `create`。
   - **Pod 内身份**：壳 `automountServiceAccountToken: false`、动态容器不挂载 SA token——沙箱里跑的代码**没有任何 K8s API 权限**，无法自己去调 `pods/dynamic`。
   - 所有角色/Binding 限定在沙箱专用 namespace（如 `claude-go-sandbox`），不与 claude-go 主服务 namespace 混用。
2. **ValidatingAdmissionPolicy（VAP）/ 准入 Webhook 显式匹配子资源**：
   - VAP 的 `spec.matchConstraints.resourceRules` **显式写 `resources: ["pods/dynamic"]`**（`apiGroups: [""]`），不假设写 `"pods"` 一定覆盖子资源——规则写完后必须用真实 API PUT 验证“匹配且拒绝”确实生效（若所用 K8s 版本 CEL 无法校验子资源请求的 dry-run 行为，则改用外部 ValidatingAdmissionWebhook 并显式配置 `rules` 含 `pods/dynamic`、`failurePolicy: Fail`）。
   - 校验内容：容器镜像必须在允许仓库/digest 前缀白名单内（CEL `image` 字符串匹配或 Webhook 查清单）；禁 `privileged`、`hostPort`、`hostPath` 卷挂载、`hostNetwork`、`hostPID`、`hostIPC`；强制 `allowPrivilegeEscalation == false`、非 root、`capabilities.drop` 含 `ALL`；动态容器 `resources` 只有 `cpu`/`memory` 且不超过桶上限；禁挂载名字不在本壳允许列表的 Secret。
3. **PodSecurity Admission（PSA）**：沙箱 namespace 设 `pod-security.kubernetes.io/enforce: restricted`（或 baseline 起步快速评估后转 restricted），级别标签固定，不进灰度豁免。若需要 Kata/gVisor 特定注解，用 PSA exempt 精确按 RuntimeClass/命名空间最小放行并走评审。
4. **kube-apiserver 静态准入兜底（`--admission-control-config-file` 的 ValidatingAdmissionConfiguration / 静态 `ValidatingAdmissionPolicy` 不可被 namespace 内普通用户删改）**：防止沙箱管理员角色误删 VAP/Webhook 配置导致准入裸奔。上线前由 F8 自检脚本发起一个**直接打 apiserver 的恶意 PUT `/dynamic`**（绕过 claude-go Driver 代码，加 `privileged: true` 或白名单外镜像到测试壳上），断言返回 403/422 且 Pod `spec` 与 `generation` 完全不变——**只有集群侧拒绝才算准入验收通过，Driver 本地拦截不算**。

**凭证与模型密钥边界**：

- 模型调用遵循 `pkg/worker` 的 `ModelAlias` 设计（`protocol.go:95`）：沙箱里的进程只拿到模型别名（如 `coding-default`）和指向控制面模型网关的端点地址，**真实 provider API key 只存在于控制面**，由网关按 `ModelAlias` 解析转发并做配额计费。
- Secret Broker 按 `(tenant, trust_domain, purpose)` 签发短期、最小 scope 的下游 token（如只读代码仓库拉取 token、包仓库只读 token）；token 通过 tmpfs Secret 卷挂载或 `WriteFile` 写入会话私有目录（权限 `0400`、owner 为容器 uid），租约释放时立即吊销。禁止把 LLM key、飞书 token、K8s kubeconfig 通过 `EnvSecret` 或直接 `env` 明文注入不可信动态容器（`worker.k8sjob.go:175` 的 `EnvSecret` 是为受信 worker Job 设计的机制，不照搬到不可信命令沙箱）。
- 服务身份增强（可选，集群开启 1.37+ 相关 GA 特性时启用）：用 PodCertificateRequest / ClusterTrustBundle 为 supervisor 与 Egress Proxy 之间的 mTLS 提供工作负载身份；未开启时用一次性 bootstrap token（壳创建后由控制面通过受控通道下发，不写进 Pod spec 的明文 env）认证 supervisor 长连。

## 10. 可观测性与基准体系

### 10.1 指标、Trace 与低基数标签纪律

现有 Prometheus 注册表（`pkg/metrics/prom_registry.go:578-620`）已有 `sandbox_run_count`、`sandbox_active`、`sandbox_duration_ms`、`sandbox_setup_ms`（未发出）、`sandbox_probe_latency_ms`、`sandbox_cleanup_failed_count`（未发出）等。目标态保留这些指标名并补齐发出点，同时新增分阶段指标。**Prometheus label 白名单只允许低基维值**：`driver`、`acquire_path`、`isolation_class`、`trust_tier`（如 `internal`/`team`/`untrusted` 桶名，不用原始用户 ID）、`image_pool_class`、`failure_kind`、`code`（200/403/409/422 等 HTTP 分类码）。**`sandbox_id`、`session_id`、`pod_uid`、`container_id` 一律进 trace span 与结构化日志，绝不做 Prometheus label。**

| 阶段 / 子系统 | 必埋指标（示例名，均可落 `_ms` histogram + counter） | 说明与目标标签 |
|---|---|---|
| 通用门面 | `sandbox_acquire_duration_ms{driver,acquire_path,isolation_class}`、`sandbox_release_ack_duration_ms{driver}`、`sandbox_slot_recyclable_duration_ms{driver}` | 三段彻底分开；`sandbox_setup_ms` 在 Driver 准备阶段发出，`sandbox_cleanup_failed_count` 在后台清理失败时真实递增 |
| K8s API 调用 | `sandbox_k8s_dynamic_put_ms{result}`（result: `ok`/`conflict_409`/`node_capacity_403`/`invalid_422`/`other`）、`sandbox_k8s_dynamic_retries_total{code}`、`sandbox_k8s_watch_reconnects_total` | 非冲突 PUT p99 <40ms 与含冲突 p99 <60ms 直接从这里算；409 率突增说明 per-shell 串行化有漏洞或外部并发改同一壳 |
| kubelet / 容器推进 | `sandbox_k8s_container_stage_ms{stage}`（stage: `unallocated`、`container_creating`、`pulling`、`to_running`）、`sandbox_k8s_termination_ms`、`sandbox_k8s_ready_false_total` 与 `sandbox_k8s_ready_false_duration_ms` | 直接对上 §3.6 预算中的 120ms / 1000ms 段；`ready_false_duration` 用于观察换壳窗口 |
| 动态卷 | `sandbox_k8s_volume_stage_duration_ms{phase}`（phase: `pending`、`host_mounted`、`unmounting`）、`sandbox_k8s_volume_cleanup_timeout_total` | `unmounting` 长尾是 `slot_recyclable` 超预算与壳 Retiring 的主因之一，必须单独可见 |
| 壳池水位与回收 | `sandbox_shell_pool_shells{trust_tier,state}`（state: `idle_clean`/`preparing`/`active`/`cleaning_slot`/`retiring`，gauge）、`sandbox_shell_pool_hits_total` / `misses_total{reason}`、`sandbox_shell_retired_total{reason}`、`sandbox_shell_removed_evicted_unarchived_total`（**必须恒为 0**） | 池水位只看各桶数量，不把高基数 `trust_domain` 原值放进 label（归并为配置的桶 tier）；`removed` 未归档先淘汰是严重事故，触发告警 |
| 执行通道 | `sandbox_exec_dispatch_ms{transport}`（transport: `relay-stream`/`k8s-exec`/`vsock`/`local`）、`sandbox_exec_stream_bytes_total`、`sandbox_k8s_exec_fallback_total` | 区分“控制面开销 p99<30ms”和命令自身耗时；`pods/exec` 兜底次数升高说明 relay 拉起或长连有问题 |
| microVM 轨道 | 沿用 v1.1 拆账：恢复（VMM spawn / rootfs clone / vmstate load / resume / restore hook / guest ready）、池（Ready/Leased/hit/miss/补货并发）、内存与缓存（shared working set、private dirty、UFFD fault RTT/超时）、释放（fence/VMM exit/capacity release/async cleanup） | 只在 `microvm` Driver 上发出，避免和 K8s 指标混在一起算平均 |
| 账本与 reaper | `sandbox_ledger_stale_leases`、`sandbox_reaper_orphan_resources{kind}`（kind: `pod`/`job`/`volume`/`vmm`/`netns`/`cgroup`）、`sandbox_lease_epoch_rejected_total` | 对账差异与 epoch 拒绝突增通常指向脑裂或配置回滚中途重启 |

`trace_id` 从 `Engine`/`BashTool` 调用一路透传（仓内已有 `pkg/trace`，优先复用其 span/ctx 机制）到 `SandboxService.Acquire` → `k8sclient` HTTP span → `watch` 事件 span（把 PUT 时间与后续 container Running 时间关联到同一 trace，而不是靠时间戳硬凑）→ `relay` 就绪帧。`benchmark` 报告直接按 trace 汇总各阶段占比，验证 §3.6 的预算拆账。

### 10.2 性能矩阵与实验纪律

每个 Driver 按自己的参考环境跑矩阵（K-R1 跑 K8s，R1 跑 microVM，**不同 Driver 之间只作同条件对照、不合并排名**）：

| 维度 | K8s 矩阵（`k8s-dynamic-shell` vs `k8s-pod` 同集群同镜像对照） | microVM 矩阵 |
|---|---|---|
| 并发 | 1、10、25、50；预热补壳与领取同时进行 | 1、10、20、50；补货与领取同时 |
| 池 / 缓存状态 | warm 命中（`IdleClean` 充足）、池耗尽回退（`shell-provision` / `new-pod`）、`k8s-pod` 纯按需；工具镜像预拉 vs 故意冷拉（≤300MiB） | L1 热、L1 冷/L2 热、L3 冷；page cache 冷/热分开记录 |
| 桶与到达模式 | 均衡 3 桶 vs 倾斜桶（K-Warm 定义最大桶 50% 流量）；不同 `toolchain_pool_class` 混跑；突发 5 acquire/s + 5 release/s 60s | T0/T1/T2 多模板 revision 混跑；固定到达轨迹 |
| 工作区 | 空 workspace、`WS-K8S-PVC`（预挂 PVC 命中基座 + ≤4MiB delta）、`WS-K8S-GIT`（git fetch/checkout 基座加速）、`WS-F-K8S`（1GiB 冷 hydration） | 空、WS-D、WS-F |
| 网络 / RuntimeClass | 模式 A 禁网、模式 A egress proxy、模式 B `NetworkIsolatedPods`（若集群开 CRI 门控）；RuntimeClass 默认 runc vs gVisor vs Kata 新 Pod/新壳 A/B（为 F10a 决策门供数） | 默认 netns/tap；本地 File vs 远端预取 vs UFFD（只报实测启用的后端） |
| 故障与运维 | 节点 `cordon`+`drain`（壳不可重调度行为验证）、kubelet 重启、apiserver 短暂 503/超时、watch 断连重放、ConfigMap 缺失注入、旧容器不响应 SIGTERM（拖到宽限期） | 对象存储慢、UFFD handler 退出（若启用）、Node Agent 重启、VMM 异常退出、宿主内核/VMM 升级兼容拒绝 |
| 长稳与规模 | 7×24h 混合负载；壳规模阶梯（如 100 → 500 → 2000 壳，观察 apiserver/etcd/kubelet CPU 与 watch 事件速率，作为 F9b 是否立项的触发依据） | 7×24h 混合领取/pause/resume/释放；密度阶梯按内存水位封顶 |

报告统一包含 p50/p95/p99/max 与 p99 bootstrap 95% CI、样本数、失败率（失败样本计入延迟）、`acquire_path` 占比、环境指纹文件哈希与基准代码 git revision。任何对外引用必须同时给出同条件下的无池基线（`ondemand_k8s_pod_ready` 或 `ondemand_microvm_restore`/`coldboot`），不能只说“比传统方式快 X 倍”却不公布基线测法。

## 11. 按最终状态拆分的开发安排（F1–F11）

本章直接回答“最终态有哪些功能模块、代码放在哪里、谁和谁可以并行开发、每块做到什么程度算完”。原则：**按最终态子系统的职责边界切代码，不按时间顺序切临时补丁**。每个功能域在最终架构里都有稳定的名字、包路径、接口和验收门禁；Wave 0–4 只是给这些功能域排交付波次，不允许为了赶某个波次写出临时架构后再推倒重写。

### 11.1 拆分原则与功能域总览

1. **单一归属**：每块代码只有一个主责功能域，避免多个团队同时改 `manager.go` 打架。跨域共享的类型/协议先在 Wave 0 冻结在公共包里（F1 契约、`agentproto` 线协议），后续只向后兼容地加字段。
2. **先契约与 fake，后真实集成**：Driver 契约测试（Contract Test Suite）与 K8s fake HTTP server（`net/http/httptest`）在 Wave 0/1 就就绪。F6 supervisor、F5 manifest/策略映射、F8 规则编写都可以在真实集群联调前大量并行开发和单测。
3. **修改存量符号先查影响面**：改 `DefaultManager`、`K8SRunner`、`runLimitedCommandWithNetwork`、`pkg/worker/workspace.go` 导出函数前，必须按项目规则先用 codeintel `find_refs`/`impact` 核查全部调用方（若 codeintel `impact` 包装器报参数错，改用 `navigate`/`find_refs` 加精确文本检索兜底，绝不把工具报错当成“无调用方”）；重试/重连逻辑收敛到单层实现（仓内既有纪律），不在调用方层层叠重试。
4. **本期只动允许的环境**：开发与单元测试全部本地完成；真实集群联调只碰明确授权的非生产环境（功能联调可用已开门的 `kind-dbk8s-net-exp`），性能门禁只在专用 K-R1 候选节点池签发。受保护集群（`kind-hakit`、`kind-dbk8s-e2e`、claude-go/logdb/memd 所在集群）不部署、不压测、不改门控。

| 编号 | 功能域 | 最终态代码落点（新文件/目录为主） | 核心交付物与接口 | 主轨道 |
|---|---|---|---|---|
| **F1** | 会话沙箱契约、能力模型与策略路由 | `pkg/sandbox/contract.go`、`capability.go`、`policy.go`；改 `types.go`、`config.go`、`manager.go` | `SandboxService`、`Instance`、`Driver`、`Capabilities`、`AcquireSpec`、三态 `NetworkMode`、FailureKind 扩展、Contract Test 套件 | 共用基座（Wave 0） |
| **F2** | 调用入口统一接入与防裸跑 | `pkg/tool/tool.go`（窄接口）、`pkg/engine/engine.go`、`runner.go:1172`、`edg.go:931`；改 `bash.go:172`、`workflow.go:2965`、`hooks.go:803`、`coder/verify.go:50`；CLI `cmd/claude-go/main.go` | `ToolContext.Sandbox` 窄接口与 Engine 适配器；Bash/Team/Hook/Verify 收口；灰度开关与审计 | Track A |
| **F3** | 生命周期账本、租约 fencing 与统一回收 | `pkg/sandbox/ledger.go`、`lease.go`、`reaper.go`；扩展 `cmd/claude-go/main.go` `sandbox cleanup`（`:578` 起） | SQLite 事务账本（实例/租约/幂等键/epoch/壳槽位映射）、启动+周期 reconcile、跨后端 dry-run 默认清理器 | Track A |
| **F4** | K8s 原生窄客户端与集群/节点能力探测 | 新建 `pkg/sandbox/k8sclient/`（`client.go`、`watch.go`、`pod_dynamic.go`、`logs.go`、`features.go`、`exec.go` 可选） | 纯 REST+watch 客户端、`pods/dynamic` PUT 与 409 收敛、原始 `/log` 流、节点 `declaredFeatures` 与 CRI/NetworkPolicy canary 探测、客户端选型 ADR | Track B 基座（兼供 F5） |
| **F5** | `k8s-pod` 普通 Pod/Job 基线 Driver | 新建 `pkg/sandbox/k8spod/driver.go`；旧 `pkg/sandbox/k8s_runner.go` 改为薄适配或受开关控制的 Legacy | 修复 namespace/Cwd/Env/网络/退出码/超时/清理全部缺陷的普通 Pod/Job Driver；全 K8s 集群 smoke 与 `ondemand` 基线 | Track A 交付主力 |
| **F6** | Supervisor、`agentproto` 与 `k8s-dynamic-shell` Driver | 新建 `pkg/sandbox/agentproto/`、`cmd/sandbox-supervisor/main.go`、`pkg/sandbox/k8sshell/`（`driver.go`、`pool.go`、`shell_fsm.go`、`naming.go`、`archive.go`、`relay_inject.go`） | 静态 supervisor 二进制与镜像、共享卷注入 relay 的受管动态容器、图 7 壳状态机、单调命名、10 状态上限前归档、串行 PUT 与 watch 状态推进 | Track B 核心 |
| **F7** | 工作区、文件与产物子系统 | 新建 `pkg/sandbox/workspace/`（`plan.go`、`pvc.go`、`git.go`、`sync.go`、`artifact.go`）；抽取/薄封装 `pkg/worker/workspace.go`、`gitws.go` 通用逻辑 | PVC 预挂+双向握手+generation 隔离、git 接力与 `WorkspaceReport`、emptyDir 基座/delta 与 diff/artifact 收集；兼容 `pkg/worker` 现有行为 | Track A/B 共用 |
| **F8** | 网络安全、凭证代理与 K8s 准入护栏 | 新建 `pkg/sandbox/netpolicy.go`、`k8spolicy/`（自检）；配置清单放 `deploy/sandbox/policy/`（VAP、PSA、NetworkPolicy、RBAC、RuntimeClass 参考 YAML）；Secret Broker/Egress Proxy 集成 | 三态 `NetworkMode` 求值矩阵、覆盖 `pods/dynamic` 的 VAP/Webhook 清单与真实拒绝自检、最小 RBAC 拆分、egress proxy 与 Secret Broker | 横切安全底座 |
| **F9** | 壳池水位配额（F9a）与规模控制面（F9b） | F9a：`pkg/sandbox/k8sshell/pool.go` + 节点亲和配置；F9b（条件触发）：`cmd/sandbox-gateway/`（或内部包 `pkg/sandbox/gateway`）+ Redis 临时壳目录 + MySQL 异步元数据 | F9a：分桶 min_idle/max、节点标签隔离、跨节点分布、补壳与退役限速、池耗尽回退；F9b：仅当规模实测触发 ADR 阈值才立项 | F9a 属 Track B；F9b 属 Track D（后置） |
| **F10** | 强隔离轨道：F10a RuntimeClass 对照门 → F10b microVM | F10a：测试与 ADR 工具（`benchmarks/` 或 `pkg/sandbox/benchmark` 用例 + 文档 `docs/` ADR）；F10b：新建 `pkg/sandbox/microvm/`（Node Agent、Firecracker 适配、快照恢复、CoW、netns/vsock、池） | F10a：gVisor/Kata 新 Pod（及专属新壳对照）隔离穿透测试 + 延迟报告 + **立项 ADR**；F10b（仅 ADR 批准时）：本地 File/mmap + reflink 闭环 → 干净池 → L2/L3 → 可选 UFFD | Track C（独立节奏） |
| **F11** | 可观测性、基准平台与灰度治理 | `pkg/sandbox/metrics.go`、接线 `pkg/metrics`；新建 `pkg/sandbox/benchmark/`（或 `deploy/benchmark/` 放运行脚本与 manifest） | 第 10.1 节指标与 label 白名单、trace 串联、`benchmark` 负载发生器（K-Warm / microVM 轨迹）与 CI 报告生成器、灰度路由表与开关 | 横切贯穿（Wave 0 起步） |

### 11.2 功能域依赖关系图

依赖箭头表示“接口/实现上的前置依赖”；虚线表示横切复用或贯穿关系，不要求对方全部完成后才动工。除 F1 外，大多数域在接口冻结后即可并行进入开发。

<figure>

```mermaid
flowchart TB
  F1["F1 契约与能力模型<br/>Wave 0 · 全部轨道前置"]:::entryP
  F2["F2 入口收口<br/>Track A · Bash/Verify"]:::entryP
  F3["F3 账本与回收<br/>Track A · epoch/Reaper"]:::entryP
  F4["F4 K8s 窄客户端<br/>Track B 基座 · REST/watch"]:::orchP
  F5["F5 k8s-pod 基线<br/>Track A · 普通集群可用"]:::execP
  F6["F6 k8s-dynamic-shell<br/>Track B · 壳池与换壳"]:::execP
  F7["F7 工作区与产物<br/>PVC / git / delta"]:::dataP
  F8["F8 网络与准入护栏<br/>VAP/RBAC · 三态网络"]:::gateP
  F9["F9 池水位与路由<br/>F9a 一期 · F9b 后置"]:::orchP
  F10["F10 强隔离轨道<br/>Track C · F10a 门 → F10b"]:::learnP
  F11["F11 观测基准灰度<br/>横切 · 门禁与开关"]:::orchP

  F1 --> F2
  F1 --> F3
  F1 --> F4
  F2 --> F5
  F4 --> F5
  F4 --> F6
  F3 --> F6
  F5 --> F7
  F6 --> F7
  F4 --> F8
  F6 --> F9
  F5 -. "新 Pod 对照" .-> F10
  F6 -. "指标汇聚" .-> F11
  F10 -. "对照指标" .-> F11

  classDef entryP fill:#dbeafe,stroke:#2563eb,stroke-width:2px,color:#1e3a8a
  classDef orchP fill:#ede9fe,stroke:#7c3aed,stroke-width:2px,color:#4c1d95
  classDef execP fill:#d1fae5,stroke:#059669,stroke-width:2px,color:#064e3b
  classDef dataP fill:#e0f2fe,stroke:#0284c7,stroke-width:2px,color:#075985
  classDef learnP fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f
  classDef gateP fill:#ffe4e6,stroke:#e11d48,stroke-width:2px,color:#881337
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 8：F1–F11 功能域依赖与主轨道归属（实线 = 接口/实现前置依赖，虚线 = 对照输入或横切指标汇聚）。蓝色为 Track A（F2/F3/F5，在普通集群上就能交付价值），绿色执行框与紫色控制框构成 Track B 主线（F4→F6→F9，壳 Driver 全名为 k8s-dynamic-shell），琥珀色 F10 是带 F10a 决策门的 Track C（以 F5 新 Pod 作 RuntimeClass 对照），玫红 F8 是横切安全底座，F11 汇聚各域指标并输出发布门禁（所有域实际都向 F11 汇报，图中以代表边简化绘制）。</figcaption>
</figure>

### 11.3 各功能域详单（职责、落点、依赖、门禁）

#### F1 会话沙箱契约、能力模型与策略路由

- **职责与边界**：定义 `SandboxService`/`Instance`/`Driver`/可选能力接口、`AcquireSpec`/`Capabilities`/`CommandResult` 扩展字段、三态 `NetworkMode`、全部 `FailureKind`、统一 Contract Test Suite（`RunDriverContractTests(t, factory)`，供 F5/F6/F10b 及 Legacy 跑同一套用例）；实现按 `MinIsolation` + `TrustDomain` + `NetworkMode` + `PoolMode` 硬过滤 Driver 再按池命中/延迟打分的策略路由。不负责具体 K8s 请求和账本持久化实现（由 F3 提供接口实现注入）。
- **落点与改动点**：新增 `pkg/sandbox/contract.go`、`capability.go`、`policy.go`、`contracttest/suite.go`；改 `pkg/sandbox/types.go`（加 `NetworkMode` 字段并保留 `NetworkDisabled` 映射到 `normalized()` 新三态逻辑，保持旧测试通过）、`config.go`（新增 `SandboxService` 配置段，不动旧字段语义）、`manager.go`（`DefaultManager` 标记 Legacy 兼容门面；`probe` 缓存加 TTL；不动 `RequireIsolation` 防降级原则）。
- **依赖与并行**：无前置（Wave 0 第一件事）。完成后 F2/F3/F4/F5/F7/F8/F10/F11 全部解除契约阻塞。
- **验收门禁**：`go test ./pkg/sandbox/...` 全绿（含旧测试无回归）；Contract Test 在 fake/Local Legacy Driver 上跑通并验证：不支持的能力返回 `ErrCapabilityMissing` 而非 panic/假成功；`RequireIsolation` 下无匹配 Driver 必须报错绝不落 process；三态 `NetworkMode` 真值表（继承/显式禁网/显式申请出网）单测 100% 覆盖。

#### F2 调用入口统一接入与防裸跑

- **职责与边界**：把 `BashTool`、Team 验证、Command hook、Coder verify 收口到注入的 `SandboxService`（或窄 `ToolSandbox`），把会话身份、Team、cwd、网络策略正确映射到 `AcquireSpec`；管理一次性命令的自动 Acquire/Release 与按 session 缓存/复用实例（会话租约缓存：同 session 多次 Bash 调用复用同一 `Instance` 以减少重复领取，TTL/空闲到期释放）。**不负责**实现具体后端；Team 传入的本地 `cwd` 到远端工作区的转换交给 F7 `WorkspacePlan`。
- **落点与改动点**：
  - `pkg/tool/tool.go`：`ToolContext`（`:169`）加 `Sandbox ToolSandbox` 字段与本地请求 struct（定义见 §5.3，不 import `sandbox` 或只定义基本类型）。
  - `pkg/engine/engine.go`：`Config`（`:274`）与 `QueryEngine`（`:63`）加 `Sandbox sandbox.SandboxService`（`json:"-"`），写 adapter 把 `sessionFrom(ctx)`、`OwnerFromContext`、Team/Role、Engine `Cwd` 填进请求。
  - **两处** `ToolContext` 构造同步注入：`pkg/engine/runner.go:1172` 与 `pkg/engine/edg.go:931`（这是防 EDG 路径漏接的关键）。
  - `pkg/tool/builtin/bash.go:172`：替换裸 `RunProcessGuarded` 为“`tctx.Sandbox != nil` 优先 → 否则按显式配置决定 Legacy 路径（配置默认先保持现状兼容，开启 `sandbox.bash.via_service` 后禁止落 process-unsafe）”。
  - `pkg/agent/workflow.go:2965` `runLimitedCommandWithNetwork`：支持传入会话/任务级 `SandboxService`（保留旧签名包一层默认调用以兼容 `:2960/:3072/:3142`），把 `Purpose:"team-verification"` 路由到 `k8s-dynamic-shell`（或回退 `k8s-pod`）并用 `WorkspacePlan` 映射工作目录。
  - `pkg/hooks/hooks.go:803`：保持显式本地 `Runtime:"process"` 语义，但当全局 `RequireIsolation` 或策略禁止 hook 裸跑时拒绝并返回明确错误（不得带着 `AllowUnsafeFallback:true` 悄悄绕开）。
  - `pkg/coder/verify.go:50`：验证命令改走沙箱执行接口，补上 `NetworkDisabled` 默认禁网、env allowlist（去掉宿主全套 `os.Environ()`）与输出上限；本地语法/只读检查（`editguard.go:77` py_compile、`gitinspect.go:245` 只读 git、`grep.go:221` rg）归入低风险本地类，在配置开启强隔离模式下再收口，避免为了“一刀切”破坏编辑器秒级响应。
  - `cmd/claude-go/main.go`：`sandbox` 子命令族（`:578` 起）新增 `sandbox run/exec/ls/inspect` 调新门面。
- **依赖与并行**：依赖 F1 接口；与 F3/F4 完全可并行开发（先用 Legacy Driver 和 mock `SandboxService` 单测）。与 F5/F6 联调需要 F7 的 `WorkspacePlan` 处理 `cwd`。
- **验收门禁**：构造 4 条入口的调用测试（Bash 主循环 `runner.go`、EDG `edg.go`、Team `workflow.go`、Coder `verify.go`），在注入记录型 mock `SandboxService` 时断言四者都收到了带正确 `OwnerID/SessionID/TrustDomain` 的调用、零本地 `exec.Command` 旁路（可用测试钩子计数或静态扫描检查 `bash.go`/`verify.go` 不再出现绕过路径）；旧配置未开灰度时行为与 HEAD 一致；`pkg/sandbox` 未新增对 `tool`/`engine`/`agent` 的 import（`go list` 断言）。

#### F3 生命周期账本、租约 fencing 与统一回收器

- **职责与边界**：持久记录实例/壳/槽位/租约/幂等键/epoch 与状态；提供同步原子 claim/release（防止两个 goroutine/进程同时领同一壳或同一 slot）；启动时与周期性地执行 reconcile（把账本状态与真实 Docker 容器、K8s Pod/Job/PVC/NetworkPolicy、microVM jail/VMM 进程对账）；实现统一 reaper 与安全清理。**不负责** K8s 换壳细节决策（那是 F6 状态机），reaper 只按账本与标签兜底回收无主资源。
- **落点与改动点**：新建 `pkg/sandbox/ledger.go`（SQLite `database/sql` + 事务，先检查仓内是否已有可复用的 SQLite 依赖或 `modernc.org/sqlite`/`mattn/go-sqlite3` 惯例，遵循仓内既有存储选型，不随意新增第二套嵌入式 DB；单控制面阶段文件型 SQLite WAL 模式足够，多控制面阶段换服务端 DB）、`lease.go`（`epoch`、心跳续租 `Heartbeat`、TTL 到期回调）、`reaper.go`（worker pool 限并发清理，复用 `sandbox_cleanup_failed_count` 指标）。扩展 `cmd/claude-go/main.go` 的 `sandbox cleanup`：默认 `--dry-run` 打印跨后端（Docker 标签容器、K8s 带 `claude-go.io/sandbox=true` 标签的孤儿 Job/Pod、沙箱 NetworkPolicy、过期账本行），必须显式 `--force` 才真正删除，并打印每项删除依据（为何判定无主）。
- **依赖与并行**：依赖 F1 类型；与 F2/F4 并行开发，用 fake K8s/Docker 接口测对账逻辑。
- **验收门禁**：单测+集成测试覆盖：① 进程 `kill -9` 后重启 reconcile 能找回 Active 租约并识别已死 Pod/容器、清除孤儿；② 同一幂等键并发 50 次 Acquire 只产生 1 个底层实例；③ 旧 epoch 的 Release/Exec 被拒（`FailureLeaseFenced`）；④ 非 claude-go 标签（或无账本且未打沙箱标签）的 Pod/Job/Docker 容器**永不删除**；⑤ `sandbox cleanup` 无 `--force` 零写操作；`sandbox_cleanup_failed_count` 在注入删除失败时递增。

#### F4 K8s 原生窄客户端与集群/节点能力探测

- **职责与边界**：提供带 context 超时、连接池、TLS/CA 与 Bearer token 自动读取（in-cluster ServiceAccount 或外部 kubeconfig，支持 token 文件轮转重读）的 HTTP 客户端；封装 Pod GET/list/watch（`resourceVersion`、`allowWatchBookmarks=true`、断线后用最后 RV 续传、410 Gone 时重新 list 同步）、`pods/dynamic` GET/PUT、`pods/log` 原始流（含已移除容器参数）、Job 创建/删除（供 F5）、NetworkPolicy 创建/删除（供 F5/F8）、nodes 读取 `status.declaredFeatures`；提供带 TTL 的 `ProbeK8sFeatures`。可选封装 `pods/exec`（若 ADR 决定支持模式 B/兜底）。**ADR 选型先行**：方案一用标准库 `net/http` 手写窄 DTO（只依赖必要的 core/v1 JSON 子集，自研约 1500–2500 行，可配 `k8s.io/api`/`apimachinery` 单用 struct/json tag 而不引 client-go 全家桶）；方案二直接引入锁版本 `k8s.io/client-go` + `k8s.io/api` + `k8s.io/apimachinery`（v0.38.x 对应集群 v1.38，省去自维护 watch/SPDY 边缘行为成本，代价是二进制体积与依赖树变大）。ADR 必须给出体积增量实测与维护成本对比——**不自建客户端就绝不能为了“无依赖”去手写 SPDY exec 解析器**（模式 A supervisor 长连 + relay 方案已把热路径对 `pods/exec` 的依赖降到零，这是方案一可行的关键前提）。
- **落点与改动点**：新建 `pkg/sandbox/k8sclient/`；产出 ADR 文档 `docs/adr/`（或 `docs/` 下按仓内 ADR 目录习惯放置）`k8s-client-choice.md`。
- **依赖与并行**：仅依赖 F1 的 `ProbeResult`/`Capabilities` 结构（可先用本地 struct 再合入）。与 F2/F3 并行；是 F5 与 F6 共同客户端底座。
- **验收门禁**：① `httptest.Server` 假 apiserver 单测覆盖：带 `resourceVersion` PUT 成功、首次 409 → 自动 GET 合并重试成功、连续 409 返回可分类错误、watch 中途断流自动用最后 RV 续传且回调不丢事件、410 Gone 触发 relist、已移除容器 `/log` URL 构造不带 `kubectl` 且支持流式读取、TLS server name 校验与 token 不落日志（测试里故意搜 log 输出无 token 明文）；② 授权实验集群 smoke：`declaredFeatures` 返回 `DynamicContainers`/`DynamicNodeLocalEphemeralVolumes`，关闭门控模拟节点 Probe 返回 `OK=false` 且指出缺失项。

#### F5 `k8s-pod` 普通 Pod/Job 基线 Driver

- **职责与边界**：用 F4 客户端把“跑一条命令”做成**干净、隔离语义完整的普通 Pod/Job**（不依赖任何 1.38 Alpha 门控）；支持 PVC 预挂或临时 emptyDir、配置 `workingDir`（映射 `spec.Cwd` 相对工作区根的路径）、`Env`（经 F8 allowlist）、NetworkPolicy 真实禁网（按 Pod 标签选择器下发并等策略生效/验证）、PIDs 限制（仅 `PerPodPIDLimit` declaredFeature + cgroup v2 实测通过时声明 `CanPids=true`，否则 `Capabilities.CanPids=false` 并在请求硬要求 PIDs 时明确报能力缺失，不撒谎）；从 Pod `status.containerStatuses` 读真实 `terminated.exitCode`；stdout/stderr 经 F4 流式 API 读取并受 run context 约束；清理采用 `activeDeadlineSeconds`（绑定 run timeout）+ `ttlSecondsAfterFinished` + defer 删除 Job/Pod（**使用同一个解析后的 namespace**，修掉 `:104` bug）+ F3 reaper 标签兜底。`Resources` requests/limits 分开映射（继承 `ResourceLimits`，不再一刀切 requests=limits）。
- **落点与改动点**：新建 `pkg/sandbox/k8spod/driver.go`；`pkg/sandbox/k8s_runner.go` 保留旧 `K8SRunner` 名作为包装以兼容 `TestK8SProbeDisabledWithoutConfig` 等现有测试（修改前先 codeintel `find_refs` 查 `K8SRunner` 全部引用），或在其内部委托新 Driver；修复 `DefaultManager` 中的注册配置路径使 `K8S` runtime 配置项对应到新 Driver。
- **依赖与并行**：依赖 F1 与 F4（客户端接口先用 mock/接口编程，F4 未完成时可并行写 manifest、网络策略、退出码解析与单测）。与 F6 完全独立并行。
- **验收门禁**：① 在**不开 v1.38 Alpha 门控**的授权普通 K8s 集群跑 Contract Test 全过（网络 canary 验证 NetworkPolicy 真的生效、超时 Pod 在 `activeDeadlineSeconds` 内终止、退出码 42 返回 `ExitCode=42`、不配置 namespace 时 Job 创建与清理在同一个 namespace 且 Pod 最终清零、指定 `Cwd`/`Env` 在容器内生效）；② 测出表 B `ondemand_k8s_pod_ready`（预拉镜像目标 p99 <5s）与冷拉基线，作为 warm 壳的对照组。

#### F6 Supervisor、`agentproto` 与 `k8s-dynamic-shell` Driver

- **职责与边界**：K8s Warm 壳的全部领域逻辑：
  - **F6a `agentproto` + supervisor/relay 二进制**：`pkg/sandbox/agentproto`（长度前缀帧或 gRPC 消息定义：Hello(epoch, token)/Exec(request_id, argv, env, cwd, timeout)/Stdin/Stdout/Stderr/Exit(code, failure_kind)/Signal/FileWrite/FileRead/Heartbeat/Cancel）；`cmd/sandbox-supervisor`（纯 Go 静态编译，`<30MiB`，RSS ≤50MiB）：维护长连、管理共享卷里的 relay 二进制、接收控制面路由消息、把目标容器发来的帧桥接到对应会话流、清理死租约状态。relay 作为动态容器 `command` 启动（见 §8.3），拉起目标 argv、处理 SIGTERM 优雅转发、回传真实退出码与字节流。
  - **F6b `k8sshell` Driver 与状态机**：实现图 7 壳状态机与 per-shell 串行 actor；壳池桶 key = `(TrustDomain, toolchain_pool_class, network_mode, runtime_class, pvc_set_hash)`；PUT 前本地预校验六条 422 规则（privileged/hostPort/cgroupOptions/ephemeral-storage/QoS/init 变更）提前拦截；单调命名（seq 存于壳 annotation 与账本双写，防止 Driver 重启后 seq 回退撞旧名——启动时从当前 `spec.containers` 与 `status.containerStatuses` 的已有名字解析最大 seq 取 max+1，**这是兜底防重名的硬逻辑**）；watch 驱动等待 `Running` + 卷 `HostMounted` + relay Ready 帧；`Release` 先 fence epoch、发 relay 终止与移除请求，立即返回 `release_ack`；后台 `CleaningSlot` 确认 Terminated、日志经原始 `/log` 或流式通道归档完成、动态卷移除且无 `Unmounting` 残留、relay/supervisor 会话表清空后才置 `IdleClean`；超期或异常转 `Retiring` 删整个壳 Pod 并交给 F3 reaper 追踪删净。
- **落点与改动点**：`pkg/sandbox/agentproto/`、`cmd/sandbox-supervisor/main.go`、`pkg/sandbox/k8sshell/{driver.go,pool.go,shell_fsm.go,naming.go,archive.go,actor.go}`；supervisor 镜像构建脚本与 Dockerfile 放 `deploy/sandbox/supervisor/`（遵守仓库目录规范，不往根目录乱放）。
- **依赖与并行**：F6a 只依赖 F1 契约，Wave 1 就能写并用进程内 pipe / 本地 TCP 单测和 fuzz；F6b 依赖 F4 客户端（先用 mock K8s REST 接口开发状态机，再联调）、F3 账本接口（壳↔租约映射原子写）、F7 工作区计划与 F8 网络策略（接口联调）。与 F5 完全并行，不阻塞 Track A 发布。
- **验收门禁**（分两档，功能档可用 `kind-dbk8s-net-exp` 或其他明确授权的非生产集群，性能档必须 K-R1）：
  - **功能与混沌档（必须全过）**：① 单壳连续 20 次 Acquire/Exec/Release churn 后，removed 状态从未超 10 条导致未归档日志丢失（`removed_evicted_unarchived_total == 0`），第 15 次 churn 无一次 422 名字冲突；② 上一租约容器故意 sleep 忽略 SIGTERM 拖到宽限期时，新租约绝不会被派到这个壳（下一租约被分到另一个 `IdleClean` 壳或 `shell-provision`），且旧容器退出前它的 `Exec` 不会被错误路由；③ 换壳期间注入 10 并发 `pods/dynamic` 外部无关变更制造 409，per-shell 状态机保持幂等收敛、spec 里 supervisor 与其他合法卷不丢；④ Pod Ready 出现 `False` 窗口时 supervisor 长连与进行中的 Exec 流零中断；⑤ 缺 ConfigMap 测试 → `sandbox_volume_not_ready` 在预算内返回且壳被正确清理/退役；⑥ 不同 `TrustDomain` 请求永远不会拿到同一个壳（压力测试断言 `shell_id` 集合按 trust domain 不相交）；⑦ 注入节点失联/删壳 Pod → 租约在超时内标 `FailureInterruptedByRestart` 并被 fence。
  - **性能档（在 K-R1 签发）**：满足表 A `k8s_shell_acquire_warm`（p50<800ms/p99<2.0s）、`release_ack`（p99<100ms）、`slot_recyclable`（p99<4s）、`shell_pool_hit_ratio`（>90%）、`Exec` 控制开销（p99<30ms）以及 §3.5 控制面开销预算。

#### F7 工作区、文件与产物子系统

- **职责与边界**：把 `CommandSpec.Cwd`（可能是控制面本地路径或沙箱内相对路径）解析成目标后端可挂载/可定位的 `WorkspacePlan`（含卷声明、容器 mount、`workingDir`、握手步骤、后置收集步骤）；提供 PVC 双向握手与 generation 隔离、git clone/fetch/分支推送与 `WorkspaceReport` 生成、emptyDir 基座缓存/差量同步与 diff/artifact 打包上传；提供 microVM CoW workspace 抽象接口（具体挂载由 F10b 实现）。**边界**：不管理壳池水位，不决定网络准入。
- **落点与改动点**：新建 `pkg/sandbox/workspace/{plan.go,pvc.go,git.go,sync.go,artifact.go}`；对 `pkg/worker/workspace.go` 与 `gitws.go` 的复用**优先薄封装/委托**（调用其导出类型和函数），确需把私有函数导出或抽公共包时先做 codeintel impact 评估并保证 `go test ./pkg/worker/...` 原样通过。
- **依赖与并行**：`pvc.go`/`git.go`/`plan.go` 只依赖 F1（Wave 1 可与 F6a 并行开发）；`sync.go`（agent delta）依赖 F6a `agentproto` 的 File 帧，可先基于 fake transport 单测，联调在 Wave 2。
- **验收门禁**：① PVC 模式在 RWX（或限定单节点 RWO）测试卷上验证：并发两个会话各自 `.claude-go-ws` 握手文件互不覆盖、generation N 的 worker 读不到 generation N+1 的 `.ctl`（复用握手防陈旧语义）、release 后私有 token 文件被清除；② git 模式在本地 bare 测试仓库验证未提交改动/新文件/LFS/子模块策略的确定性打包与 `WorkspaceReport` 字段准确；③ 恶意 symlink / `../` 路径写文件测试 100% 被拒；④ 超过大小上限的 artifact/delta 明确报错且不截断后假报成功。

#### F8 网络安全、凭证代理与 K8s 准入护栏

- **职责与边界**：实现三态 `NetworkMode` 求值矩阵（§9.1 表）与 F5/F6 通用的 NetworkPolicy 生成器；提供/对接 Egress Proxy（域名/SNI/方法/路径白名单、CONNECT 审计、防直连绕过）与 Secret Broker（短期 token 签发、挂载注入与吊销）；产出沙箱专用 namespace 的 PSA/VAP（或 Webhook）/RBAC/NetworkPolicy/RuntimeClass 参考清单；提供可自动运行的“准入与网络隔离自检器”（既检查配置存在，又发真实拒绝探针）。不负责业务命令重试。
- **落点与改动点**：`pkg/sandbox/netpolicy.go`、`pkg/sandbox/k8spolicy/`（依赖 F4 客户端）；YAML 与部署说明放 `deploy/sandbox/policy/`；Egress Proxy 与 Secret Broker 的接入口定义在 `pkg/sandbox/broker.go`（若仓内已有模型网关/代理基础设施，先评估复用而非另起一套 HTTP 代理服务）。
- **依赖与并行**：策略模型依赖 F1（Wave 0/1 即可写求值器与 YAML）；自检器与 K8s 拒绝探针依赖 F4 客户端接口。规则编写与 F4/F6 并行，Wave 2 与 F6 联合跑准入矩阵。
- **验收门禁**：① 直接对 apiserver 发 `PUT pods/dynamic` 绕过 Driver 的恶意矩阵——privileged、hostPort、hostPath、非白名单 registry 镜像、capabilities 保留 `SYS_ADMIN`、超桶 CPU/内存上限——**全部被集群准入拒绝（403/422）且目标壳 spec/generation 不变**；② 未授权 SA 直接调 `pods/dynamic` 被拒（403）；带壳 SA token（应为不存在）无法访问 API；③ 网络矩阵：默认禁网下 IPv4 外网、IPv6 外网（防漏配 IPv6 egress 规则）、DNS 直连绕过、云 metadata `169.254.169.254`、K8s Service ClusterIP 与 Pod 网段直连全部被拒；egress 模式下白名单域名可达、非白名单域名被 proxy 拒绝且直连 IP 不通；④ CNI 不支持 NetworkPolicy 的模拟集群中 `Probe`/`canary` 明确判失败且不谎报 `NetworkDisabled` 生效。

#### F9 壳池水位配额（F9a）与规模控制面（F9b）

- **F9a（一期必做，属 Track B）**：壳池桶配置与水位 reconciler（`min_idle_shells`、`max_shells_per_bucket`、`max_shells_per_node`、每信任域配额与全局配额、`replenish_concurrency` 与退避、`max_shell_age` 滚动退役、补壳防抖动冷却）；壳 Pod 跨节点打散（`topologySpreadConstraints` 或 `podAntiAffinity` 按节点分散，避免所有空闲壳挤在一个节点、该节点一故障整池 miss）；绑定 `nodeSelector`/`nodeAffinity` + `tolerations` 到打标签的 v1.38 专用节点池，拒绝调度到无 `declaredFeatures` 的节点。落点 `pkg/sandbox/k8sshell/pool.go` 与 `deploy/sandbox/pool-config.yaml` 示例。依赖 F6 壳生命周期接口与 F3 账本。门禁：K-Warm 倾斜桶轨迹命中率 >90%；人为 cordon 一个壳节点后池能自动在其他健康节点补足空闲壳，且不会把壳建到未开门控节点。
- **F9b（后置，Track D，条件触发）**：只有当 F9a 在真实规模测试中出现以下**实测瓶颈之一**并经 ADR 批准才启动：① 单控制面壳控制器在管理壳数超过阈值（首测目标阶梯 100→500→2000 壳，具体阈值以实测 CPU/队列延迟定）时 PUT/reconcile 队列 p99 超预算；② 需要多集群统一入口路由（按集群余量选集群）或多租户独立控制面横向扩展。届时才引入无状态 Runtime API Gateway、Redis 临时壳/槽位目录（短 TTL + 续租，绝不作为租约持久真相源）与 MySQL 元数据异步对账；microVM Node Agent 规模化时复用同一 Gateway 目录接口。**防范围失控**：任何“顺便自研全局调度器替代 K8s Scheduler”的提案默认拒绝，除非 K8s 原生放置已被证明是明确瓶颈且 ADR 专项批准。

#### F10 强隔离轨道：F10a RuntimeClass 对照门 → F10b microVM

- **F10a（先做，投入小，Track C 决策门）**：
  - **做什么**：在明确授权的专用测试节点池（绝不碰受保护集群）安装/配置 gVisor（`runsc` RuntimeClass）与/或 Kata（`kata-runtime` RuntimeClass）；用 F5 `k8s-pod`（每任务全新 Pod、独立 netns、挂隔离工作区）作为跨不可信租户候选方案，另用 F6“每个不可信 owner 一个专属新壳（用后销毁整壳）”作为第二对照组；同时跑一组标准共享内核容器基线。
  - **测什么**：① 威胁模型穿透清单：容器逃逸 CVE 常见攻击面缓解差异（内核攻击面：`/proc`、`/sys`、syscall 过滤、io_uring、keyctl 等可触达面对比）、跨租户 side-channel 基本检查、工作区/卷隔离、`NetworkPolicy` 兼容性（gVisor/Kata 下 CNI 行为需实测）；② 性能与冷启动：新建 RuntimeClass Pod ready p99（预拉与冷拉）、relay 通道 Exec 开销、内存放大（每 Pod guest 内核/page cache 额外占用）、镜像层挂载兼容性（某些镜像在 gVisor 下 `mmap`/futex 行为差异导致测试失败率）；③ 运维成本：节点镜像维护、RuntimeClass handler 安装与升级复杂度。
  - **交付与 ADR 判据**：产出 `docs/agent-runtime-f10a-runtimeclass-adr.md`，回答明确二选一问题：**若 RuntimeClass 新 Pod 已满足跨租户威胁模型且 p99 ready 在业务可接受阈值内（建议阈值先定为预拉镜像 p99 <5s，与表 B 对齐，业务确认后写进 ADR）→ 跨不可信强隔离直接由 `k8s-pod` + `RuntimeClass`（可选升级为 `k8s-pod` 专属池）承担，F10b 自研 microVM 不立项或仅作长期研究 spike；只有当 Kata/gVisor 无法达到威胁模型或性能/密度目标（如无法做到 150ms 级本地快照恢复、密度过低）且业务确需该指标时，才批准 F10b。**
  - **依赖与并行**：F10a 只需 F5（以及可选 F6）与专用节点环境，Wave 1–2 即可并行开展测试，不阻塞 Track A/B。
- **F10b（仅 F10a ADR 批准后才启动，Track C 主体）**：
  - **子模块拆分**：M-A 模板构建器与 manifest/兼容性校验（对应 §7.2）；M-B 单节点 Node Agent + Jailed Firecracker 适配（vsock + guest agent 复用 `agentproto` 协议）+ File/mmap restore + `FICLONE` rootfs + netns/tap/cgroup 隔离（目标：先跑通表 C `restore_local` p99<150ms）；M-C 本地干净实例池（从未承载租约、用后销毁）+ 容量水位补货（目标：`pool_acquire_empty` p99<10ms、命中率 >95%）；M-D 远端 L2 缓存与整段/热页预取恢复（`restore_remote_cold` p99<500ms）；M-E 仅在 M-D 实测不达 500ms 且分析证明缺页阻塞是主因时才做 UFFD handler（含看门狗、jail 内 socket、零页/去重与回退 File 开关）。
  - **落点**：新建 `pkg/sandbox/microvm/` 独立模块（Node Agent 二进制 `cmd/sandbox-node-agent/`），通过 F1 `Driver` 接口挂进 `SandboxService`，与 K8s Driver 共用 F3 账本上层契约（但快路径 slot claim 在 Node Agent 本地完成）和 F7 workspace 接口；不修改 `k8s-dynamic-shell` 代码。
  - **顺序铁律**：M-A→M-B→M-C 严格串行验证，M-D 在 M-C 稳定后，M-E 最后；每步独立门禁（表 C 与 §12 正确性项），禁止四个阶段混在一个大分支里一次合并。

#### F11 可观测性、基准平台与灰度治理

- **职责与边界**：落地第 10.1 节指标与标签白名单检查（在 registry 层加 label allowlist 断言，开发期误传 `session_id` label 直接测试失败）；接通 `sandbox_setup_ms`、`sandbox_cleanup_failed_count`；实现 `pkg/sandbox/benchmark/`：manifest 加载与环境指纹校验、K-Warm / microVM 固定随机种子到达轨迹发生器（泊松到达 + 长尾租约 + 桶倾斜）、结果落盘（原始每请求 JSONL + 聚合报告 + bootstrap CI）、自动判定 §3.2/§3.5 门禁并检查“正确性失败时报告标记 INVALID”。管理灰度开关与按 `(OwnerID, Team, TrustDomain)` 的路由表（热加载路由表但**不调用全局 `sandbox.Configure` 重建在途池**）。
- **落点**：`pkg/sandbox/metrics.go`、`pkg/metrics`（按仓内常量模式扩展）、`pkg/sandbox/benchmark/`、灰度配置读取接 `pkg/sandbox/config.go` 的快照结构。
- **依赖与并行**：Wave 0 与 F1 同步定义指标名和 manifest schema（这样 F5/F6 从第一天写代码就有埋点可发）；benchmark 发生器可先用 fake Driver 自测；灰度路由依赖 F1 `Policy` 接口，与 F2 联调。
- **验收门禁**：对任一 Driver 跑一次小规模 benchmark 生成报告，报告内必须包含：环境指纹、镜像 digest、缓存/预拉状态、池命中率与分桶命中率、`acquire_path` 分布、p50/p95/p99/max + CI、失败样本数、对照基线行；label 白名单测试生效；当某请求返回错误且非预期拒绝时总门禁不判 PASS。

### 11.4 四条并行开发轨道与团队分工建议

按最终态功能域自然形成四条轨道（建议人数仅为并行度参考，不是排期承诺；同一工程师可跨轨道做接口对接，但一个功能域同一时刻最好只有一个主责 owner 避免状态机代码冲突）：

| 轨道 | 包含功能域 | 建议并行投入 | 轨道目标与独立性 |
|---|---|---|---|
| **Track A：现有能力止血与基线** | F2、F3，以及 F5 的策略/manifest 部分 | 1–2 人 | **完全不依赖 K8s 1.38 Alpha、不依赖 microVM**。修好现有 `K8SRunner` 缺陷、堵掉 Bash/Coder verify 裸跑、建立账本和统一 reaper，在普通 K8s 集群和本地即可独立上线产生价值 |
| **Track B：K8s Warm 壳主力路线** | F4、F6（F6a 协议先行）、F7（K8s 部分）、F9a | 2–3 人（其中 supervisor/协议 1 人、壳状态机/客户端 1–2 人） | 依托 F1 契约与 F4 客户端，在实验集群先把功能状态机跑扎实，再进 K-R1 候选节点池冲性能门禁。F6a 与 F6b 之间靠 `agentproto` + fake transport 解耦并行 |
| **Track C：强隔离对照与 microVM 决策** | F10a →（条件成立才）F10b | 独立小组（0.5–1 人做 F10a；若批准 F10b 再扩到 2–3 人） | 与 Track A/B 解耦。先做高性价比 RuntimeClass 对照；只有 ADR 证明 RuntimeClass 不满足需求才投入重资产自研 microVM 平台 |
| **Track D：规模控制面与横切治理** | F1/F8/F11 横切协调、F9b（条件触发） | F1/F11 前期 1 人主导契约，F9b 视实测立项 | 守住接口与口径一致性（F1）、安全准入底线（F8）、指标与发布门禁（F11）；防止过早建设分布式控制面 |

**跨轨道协作的四个解耦点**（提前冻结这些，后面就不用开会同步进度）：
1. F1 `contract.go`/`capability.go` 与 `FailureKind`：Wave 0 评审冻结，后续只加可选字段。
2. F6a `pkg/sandbox/agentproto` 消息定义与状态码：Wave 1 冻结，让 supervisor 开发者、relay 开发者、Driver 开发者三方并行。
3. F3 `Ledger` Go 接口（`Claim`/`BindSlot`/`Fence`/`MarkRecyclable`/`RecordOrphan`）：Wave 0 定义接口与内存 fake 实现，F6b 用 fake 先行，F3 再补 SQLite 持久实现。
4. F7 `WorkspacePlanner` 接口（输入 `AcquireSpec.Workspace` + Driver Capabilities，输出 `K8sWorkspaceMount` / `ShellHook` / `PostCollect`）：Wave 1 冻结，让 F5/F6 在 F7 具体实现完成前先对 fake Plan 编程。

### 11.5 交付波次（Wave 0–4）与退出标准

波次是**可发布价值的交付切片**，不是固定日历承诺；每个波次退出标准都同时包含正确性/安全门禁与相应性能门禁，未达标就不放量（代码可在功能开关关闭状态下合并主干，遵循主干开发习惯）。

| 波次 | 主要交付的功能域 | 可交付价值（本波次结束用户能看到什么） | 退出标准（必须全部满足） |
|---|---|---|---|
| **Wave 0：契约与工具链地基** | F1 冻结；F3 `Ledger` 接口 + 内存 fake；F4 ADR（客户端选型）+ 骨架；F11 指标 schema、benchmark manifest 与 fake Driver 报告生成；F10a 实验环境与威胁模型清单准备 | 架构接口定稿，CI 具备 Contract Test 与 benchmark 报告骨架，客户端技术路线有实测数据支撑决策 | 契约评审通过；Contract Test 骨架与 label 白名单测试在 CI 通过；F4 ADR 合入；不碰任何受保护集群 |
| **Wave 1：Track A 先出价值 + Track B 并行备好零件** | **Track A**：F5 完整交付、F3 SQLite 账本 + reaper 与 CLI dry-run、F2 Bash/Team/Verify 灰度接线、F7a（PVC/git 基础复用）、F11 `k8s-pod` 指标；**Track B 并行**：F4 完整客户端 + fake/实验集群单测、F6a supervisor/relay 二进制 + 本地 pipe 测试、F6b 状态机 + fake K8s 单测、F7 `plan.go`；**Track C 并行**：启动 F10a RuntimeClass 测试 | 在**现有普通 K8s 集群**（非受保护生产集群，先内部灰度集群/候选 namespace）上，Team 验证与开启灰度的 Bash 能跑在真正修复了 Cwd/Env/网络/退出码/namespace 清理的 `k8s-pod` 沙箱里；后台有账本与 reaper 防孤儿 | Track A 发布门：① F5 在普通 K8s 的 Contract Test 与网络/PIDs/超时/退出码/namespace 清理 smoke 全过；② F2 四入口注入测试全过且 `pkg/sandbox` 无反向依赖；③ F3 kill -9 恢复与非标签资源零误删测试全过；④ `ondemand_k8s_pod_ready` 基线报告产出（对照表 B）；⑤ F6a/fake F6b 单测与 race detector（`go test -race`）全绿；⑥ F10a 测试环境就绪 |
| **Wave 2：K8s Warm 壳真实打通与灰度** | **Track B**：F6b 接真实 F4/F3/F7，完成图 7 全流程；F9a 壳池水位与分桶；F8 K8s VAP/RBAC/NetworkPolicy 清单与 canary 自检；F11 K-Warm benchmark 完整接入；**Track C**：完成 F10a 对照测试与 ADR | 在 v1.38 实验集群（功能验证可用 `kind-dbk8s-net-exp`）与专用 K-R1 候选节点池（性能验收）上，`k8s-dynamic-shell` 跑通可信 Team 构建/测试会话：亚秒到 1 秒级领壳、会话内多次毫秒级开销 `Exec`、释放后壳安全回收 | Track B 发布门：① §6.2 十条硬规则对应测试全过（含 20 次 churn 零未归档淘汰、跨信任域零共壳、Ready 抖动零断流）；② F8 集群侧直接 API 绕过拒绝矩阵与网络矩阵 100% 通过；③ K-R1 上表 A 全部性能门禁达标（≥1000 样本含 CI，附 `k8s-pod` 同环境对照）；④ 可信内部 Team 小流量灰度 7 天无 `P1` 级跨租约/孤儿事故；⑤ **F10a ADR 评审完成并做出 F10b 立项/不立项决定** |
| **Wave 3：扩面与（条件触发的）规模化 / microVM 一期** | Track B：扩大 Bash 按信任域灰度（team-trusted → 更大范围）；F7 的 emptyDir 基座/delta 性能优化；**条件分支 a**：F9a 实测触发瓶颈 → 立项 F9b；**条件分支 b**：F10a ADR 批准 → 启动 F10b 的 M-A/M-B/M-C | 可信团队开发负载主力切到 warm 壳；若跨不可信需求强烈且 RuntimeClass 不够，单节点 microVM 跑通 File 恢复与本地干净池 | Bash 扩大灰度门：shell pool hit >90%、池 miss 回退 `k8s-pod` 比例和原因分布符合预期、无静默降级到 process；若 F10b 立项：M-B 本地恢复 `restore_local` p99<150ms（c=1）与恢复屏障正确性测试全过，M-C 本地干净池 `pool_acquire_empty` p99<10ms 达成 |
| **Wave 4：全平台成熟与生产门禁** | Track C 后续（若 F10b 立项）：M-D 远端 L2 恢复 → 条件性 M-E UFFD，跨不可信租户池；Track D：按需的 F9b 多控制面/多集群路由；全平台联合混沌、红队与 7×24h 长稳 | 三后端完整分层终态就位：可信快速容器走 warm 壳、通用与回退走普通/RuntimeClass Pod、极致强隔离与快照恢复走 microVM（如立项） | 第 12 节完整验收矩阵对应行全过（按各 Driver 声明的 Capabilities 裁剪不适用项，但**跨租户隔离、防静默降级、资源泄漏、7×24h 长稳是任何上线 Driver 的必过项**）；对应表 A / 表 C 性能目标在标准环境持续复测达标 |

### 11.6 与 v1.1 M0–M6 及原笔记 W1–W9 的映射

v1.1 的 M0–M6 基本是一条 microVM 单线路线（M2 单机 microVM → M3 microVM 池 → M4 分布式控制面 → M5 UFFD）。v2.0 改为 F1–F11 功能域为主键，旧里程碑仅作追溯对照，不再作为执行主键：

| v1.1 里程碑 | v1.1 内容焦点 | v2.0 对应功能域与波次 | 变化说明 |
|---|---|---|---|
| M0 基线、ADR 与可证伪原型 | Firecracker 原型与契约 | **Wave 0**：F1、F11、F4 ADR；microVM 原型推迟到 F10b（且先过 F10a ADR） | 契约/SLO/客户端 ADR 保留；不再默认先烧 microVM 原型成本 |
| M1 claude-go 会话化、所有权与后端补齐 | 契约、所有权、reaper、现有后端 | **Wave 1 Track A**：F1、F2、F3、F5、F7a、F8 基础网络 | 目标不变，现在提前作为第一交付波次，且落在不依赖 Alpha 的 `k8s-pod` 上 |
| M2 单节点 microVM 生产形状闭环 | Firecracker File 恢复、reflink、jailer | **Wave 3 条件分支**：F10b 的 M-A/M-B（前提是 F10a ADR 批准立项） | 从“默认主线必做”改为“RuntimeClass 不满足才做”；K8s 侧不再需要等它 |
| M3 干净预热池与毫秒领取 | microVM 10ms 本地池 | F10b 的 M-C（`pool_acquire_empty` 10ms 只属此类）；K8s 侧池化改由 F6+F9a 在 **Wave 2** 提前交付 | K8s 壳池目标改定为 p99 <2.0s（诚实匹配 kubelet/CRI 速度） |
| M4 分布式控制面与冷节点恢复 | 多节点控制面、L2 恢复 500ms | K8s 侧控制面用 F9a（一期）与条件性 F9b；microVM 远端恢复在 F10b 的 M-D | 把“分布式控制面”从必做里程碑改为“实测规模触发” |
| M5 UFFD、热页与密度优化 | UFFD 远端按需加载 | F10b 的 M-E（仅 M-D 证明需要时） | 保留严格的“最后可选”位置 |
| M6 生产上线门禁 | 红队、混沌、长稳、灰度 | **Wave 2 / Wave 3 / Wave 4 各自的分阶段发布门禁** + 第 12 节验收矩阵 | 门禁前移到每个波次（按 Driver 裁剪），不把所有安全验证压到最后 |

原笔记 W1–W9 与功能域对应关系：

| 原工作流 | 对应 v2.0 功能域 | 说明 |
|---|---|---|
| W1 隔离运行时 | F5（普通容器）、F6（同信任域壳）、F10a/F10b（强隔离） | 不再单押一种隔离原语 |
| W2 模板构建 | F6 壳模板与工具镜像预拉（§7.1）、F10b 模板构建 M-A（§7.2） | K8s 模板=Pod 模板+预拉 digest 镜像，比 microVM 快照制品轻得多 |
| W3 快照与恢复 | F10b M-B/M-D/M-E | K8s 后端不假装有 VM 内存快照；跨会话状态靠 F7 工作区而非内存快照 |
| W4 节点代理 | F6 supervisor/relay（K8s 壳内代理）、F10b Node Agent | K8s 模式下节点级 kubelet 已由平台提供，只需 Pod 内 supervisor，不需在每台节点再跑自研 Node Agent |
| W5 控制面 | F1 契约、F3 账本与 Reaper、F9a 池水位、F9b（条件触发） | 早期直接嵌入 claude-go 实例，规模证明后再拆服务 |
| W6 池化供给 | F6 `pool.go` + F9a（K8s 壳池）、F10b M-C（microVM 干净池） | 两类池分开计量命中率，绝不混算 |
| W7 释放回收 | F1 `release_ack` 语义、F3 reaper、F6 `CleaningSlot`、F10b 两段释放 | 强调“快响应”与“真可回收”分离 |
| W8 网络安全与凭证 | F8（三态网络、egress proxy、Secret Broker、VAP/RBAC）+ §9.2（microVM 专属加固） | K8s 准入覆盖 `pods/dynamic` 提到一级门禁 |
| W9 观测与基准 | F11（Wave 0 起步贯穿）+ 各 Driver 的阶段指标 | 所有 SLO 与无池对照基线自动出报告 |

## 12. 验收矩阵

“适用 Driver”列指明该测试强制要求哪些后端通过；后端声明不支持某可选能力（如 `Pause`）时对应测试标 N/A，但**不允许把安全/隔离测试声明成 N/A 后上线接不可信流量**。

| 类别 | 必测场景 | 适用 Driver | 通过标准 |
|---|---|---|---|
| 契约与降级 | 全 Driver 跑 Contract Test；请求 `MinIsolation` 高于后端能力；池耗尽 | 全部（含 Legacy） | 不支持能力返回 `ErrCapabilityMissing`；隔离不足绝不静默降级；`RequireIsolation` 下零 process 落点；`acquire_path`/`fallback_from` 标注 100% 真实 |
| 入口防旁路 | 开启 `RequireIsolation`/沙箱策略后调用 Bash、EDG 工具循环、Team verify、Hook、Coder verify | 接入 F2 的全部入口 | 四主路径全部经 `SandboxService`；配置禁止裸 hook 时裸 hook 被拒；coder verify 不继承宿主敏感 env、不裸 `exec` |
| 幂等与 fencing | acquire/exec/files/release 超时重试、同幂等键并发、旧 epoch 重放、重启恢复 | 全部 | 同幂等键不重复建实例/重复执行命令；epoch 过期请求 100% 被拒；进程重启后账本可对账 |
| K8s 准入防绕过 | 绕过 Driver 直接对 apiserver `PUT pods/dynamic` 提交特权/hostPort/白名单外镜像/超限资源；未授权 SA 调 `/dynamic` | K8s 全部 | **集群准入/RBAC 拒绝（403/422）**，Pod `spec` 与 `generation` 不变；自检脚本在配置被删/篡改时启动即报警拒绝服务 |
| K8s 信任域隔离 | 两个不同 `TrustDomain`（含两个不同外部不可信 owner）高并发同时请求 warm 壳 | `k8s-dynamic-shell` | 分配的 `shell_uid` / Pod IP 集合严格不相交；跨信任域零共享 netns/IPC；`per-tenant` 模式下不同外部用户亦不共壳 |
| 槽位清洗硬门槛 | 上一租约容器持续写临时文件/监听 localhost 端口/不响应 SIGTERM 时连续释放领取 | `k8s-dynamic-shell` | 旧容器未确认 Terminated 或卷未清完时壳绝不进 `IdleClean`；回池后新租约进程看不到旧容器进程（PID ns 隔离）与旧会话目录内容，localhost 残留端口只在同信任域受控范围内由超时/retire 兜底清理 |
| 10 状态日志与命名 | 单壳连续 20+ 次增删 churn，频繁增删卷 | `k8s-dynamic-shell` | 单调命名 0 次名字复用 422；原始 `/log` 归档或流式归档成功率 100%；`removed` 未归档即被淘汰计数 **=0** |
| 动态卷异常 | ConfigMap/Secret 缺失、卷 `Unmounting` 滞后、删除卷时仍有引用 | `k8s-dynamic-shell` | 缺依赖在超时内返回 `sandbox_volume_not_ready` 并清尾；卡 `Unmounting` 超阈值壳自动进 `Retiring` 不硬回池；非法删卷 PUT 被本地预校验拦截（0 次无谓 422） |
| 资源与容量拒绝 | 请求超节点 allocatable 容量触发 403 NodeCapacity；超池配额请求 | `k8s-dynamic-shell`、`k8s-pod` | 403 原子拒绝时原壳 spec/generation 不变，Driver 不原地死循环重试，按冷却换壳/回退/报 `FailureNodeCapacity`；配额超限快速返回明确错误 |
| Ready 抖动与路由 | 高频 warm 领取/释放与滚动退役期间持续 `Exec` 与流式输出 | `k8s-dynamic-shell` | 观察到预期 Pod `Ready=False` 窗口，但 supervisor 长连断开 = 0、在途 Exec 流非预期中断 = 0 |
| 快照正确性 | 10,000 克隆，校验随机数/boot identity/hostname/token/网络/时钟 | `microvm`（若立项） | 无固定身份冲突、无旧凭证与旧连接重放，时钟与 RNG 符合策略 |
| 文件系统与路径 | reflink（microVM）/PVC 隔离、`../`、绝对路径逃逸、symlink 链、quota、半写保护 | 全部支持文件 API 的 Driver | 无母版/跨租约改写、无路径逃逸、写入原子、超限明确报错 |
| 资源限制真实性 | OOM、fork bomb/PIDs、CPU 打满、无限 stdout 洪泛、磁盘写满 | 按各 Driver `Capabilities` 声明（声明支持就必须过） | 只影响目标实例，控制面与节点稳定；`FailureKind`（OOM/PidsLimit/OutputLimit）准确；不支持 PIDs 的后端 `CanPids=false` 时拒接硬要求 PIDs 的任务 |
| 网络与凭证 | 直连、DNS 绕过、IPv6、metadata、内网 ClusterIP、egress 凭证重放、Secret 挂载权限 | 声明 `NetworkDisabled` 或 `egress-proxy` 的全部 Driver | 声明禁网时必须全拒（canary 验证）；允许项可审计；释放后短期 token 立即失效 |
| 故障与 reconcile | `kill -9` Driver/控制面、kubelet 重启、apiserver 短暂 503、watch 410 Gone、删壳 Pod、节点 cordon/drain | K8s Driver 及账本/reaper（microVM 另测 VMM/Node Agent/handler 故障） | 有界失败、自动重连/重 list 收敛、无孤儿 Pod/Job/卷/VMM、无双重租约、不删非标签资源 |
| 性能门禁 | 第 10.2 节矩阵与第 3.2/3.5 节目标 | 每个申请放量的 Driver 独立执行 | 在对应参考环境（K-R1 / R1）≥1,000 样本含 CI 达标；失败样本纳入统计；同时报告无池对照；正确性失败则报告整体 INVALID |
| 长稳 | 7×24h 混合负载、滚动退役、缓存/账本回收、故障注入 | 每个申请放量的 Driver | 资源回到基线水位、无持续增长、无孤儿壳/容器/卷/VMM、审计与账本最终追平 |
| 供应链与安全 | 恶意仓库脚本、prompt injection 诱导执行、容器/guest 逃逸测试（授权范围内）、镜像 digest/SBOM 核验 | 按上线范围 | 无跨边界读写与逃逸；镜像固定 digest 与签名/SBOM 核验通过；高危事件自动销毁实例并告警 |

## 13. 灰度、回滚与兼容策略

### 13.1 功能开关与路由表

所有开关放在 `SandboxService` 的**实例配置快照**中（支持通过内部管理接口或配置中心热更新路由表和灰度百分比；修改配置生成新 `ConfigSnapshot` 原子替换指针，**绝不调用旧 `sandbox.Configure` 去重建全局默认 Manager 并打断在途池**）。

| 开关 / 配置键 | 默认值（安全起步） | 作用与灰度粒度 |
|---|---|---|
| `sandbox.service.enabled` | `false`（未开时旧路径不变，用于平滑合入） | 总开关：关闭时 Engine 不往 `ToolContext` 注入 `ToolSandbox`，旧 Runner 路径保持可用 |
| `sandbox.bash.via_service` | `false` → 按灰度开 | `BashTool` 是否走注入的 `ToolSandbox`；开启后在 `sandbox.service.enabled=true` 下生效 |
| `sandbox.coder_verify.via_service` | 建议首个灰度即开（test/verify 天然适合） | Coder 验证命令走沙箱，脱离 `os.Environ()` |
| `sandbox.team_verification.driver` | `"legacy"` → `"k8s-pod"` → `"k8s-dynamic-shell"` | Team 验证按 Team 白名单/百分比路由；映射到 `AcquireSpec` 的策略路由 |
| `sandbox.driver.k8s-pod.enabled` | 灰度环境 `true` | 允许路由到 `k8s-pod`（全集群可用基线） |
| `sandbox.driver.k8s-dynamic-shell.enabled` | `false` | 允许路由到 `k8s-dynamic-shell`；需 Probe 与 F8 准入自检通过才允许置 `true` |
| `sandbox.driver.microvm.enabled` | `false` | F10b 未立项或未过门禁时恒为 `false`，配置解析直接拒绝在 enabled=true 时启动 |
| `sandbox.allow_unsafe_fallback` | `false`（与 `RequireIsolation` 联动） | 显式声明才允许跨隔离等级回退；生产租户策略里锁死 `false` |
| `sandbox.routing.by_trust_domain` | 默认 `trusted-internal → k8s-pod（先）/k8s-dynamic-shell（后）`，`untrusted → k8s-pod`（配 RuntimeClass 时加 runtimeClass） | 按信任域配置后端优先级列表，不在代码里写死 if-else 租户名单 |

### 13.2 灰度推进与回滚步骤

1. **先灰度“无共享壳”场景**：第一批真实流量走 `k8s-pod`（F5）或 `k8s-dynamic-shell` 的 `shell-provision` 新建壳/专属壳，且只选幂等的 build/test/team-verification 任务（可重放，失败换个实例重跑无外部副作用）。
2. **跨隔离等级的回退与“同隔离等级回退”分开**：`k8s-dynamic-shell`（`IsolationClass=container`）在池 miss 或 Alpha 异常时回退到 `k8s-pod`（同为 `container`，且独立 Pod netns 通常更干净）是**安全等价或更强**的回退，可自动进行并打 `fallback_from` 标签；回退到 Docker/process/native 则属于**降低隔离等级**，只有 `AllowUnsafeFallback` 显式开启且任务信任域允许时才发生，否则宁可报错。
3. **关掉 `k8s-dynamic-shell` 的完整顺序**（回滚 Runbook）：
   ① 路由表把该桶新领取权重调 0（停止新 claim）；② 壳池停止补货新壳；③ 对在途租约按策略等待自然结束（有界 drain 窗口）或主动 `Release`（先 fence epoch 保证不再接新 exec）→ 超时未退的强杀并标 `interrupted` 让上层重试；④ 把剩余空闲 `IdleClean` 壳与 `Retiring` 壳批量删除（K8s 删除整 Pod，随 Pod 清理 sandbox/网络/卷），reaper 对账残留动态卷与 NetworkPolicy/ConfigMap；⑤ 保留指标、trace、原始归档日志和账本审计记录供复盘。
4. **兼容性承诺**：未开启灰度的部署继续走原 `DefaultManager()` 与 `K8SRunner` 兼容包装（但 F5 的 namespace 清理 bug 等纯缺陷修复向后兼容地生效）；`worker.k8s-job` 和常驻 worker 完全不受命令沙箱上线影响；旧 `sandbox` CLI 行为保留。

## 14. 关键风险与决策门

| 风险 / 未验证假设 | 后果 | 规划内防线 / 决策门（对应功能域） |
|---|---|---|
| K8s Dynamic Containers 与动态卷仍是 Alpha，API/字段语义可能变 | 升级 K8s 后校验行为改变或字段废弃 | 专用 v1.38 节点池版本 pinning；升级前跑 F6/F8 smoke 回归套件；`pods/dynamic` 客户端 DTO 集中在 F4 一处维护；随时可回退 `k8s-pod` |
| `DynamicREST.Update` 通用 fail-closed 准入覆盖仍是上游 TODO（PR #142810） | 自定义准入规则若漏写 `pods/dynamic` 子资源则形同虚设 | F8 必须显式声明子资源 + **直接 API PUT 绕过 Driver 的拒绝 canary** 作为上线硬门禁；PSA restricted + 最小 RBAC + 无 token 挂载多层兜底 |
| 同壳共享 netns/IPC 导致跨会话窥探、残留端口或状态污染 | 同信任域会话间数据泄漏或串扰 | 壳绝不跨信任域（甚至外部不可信 owner 按 per-tenant 拆）；同壳默认同时只跑一个外部用户租约；`CleaningSlot` 未确认旧容器退出和卷清理完绝不回池；高风险场景直接用 `k8s-pod` 独立 Pod |
| 原子替换诱惑（想一步 PUT 换内容） | 耗时变 2.36s 级且新旧容器重叠抢资源/端口冲突 | 架构与代码审查明确默认热路径禁用原子替换（仅同会话内部明确编排的 drain 切换且非跨信任域时允许），指标监控 `atomic_swap` 使用次数 |
| 移除/卷卸载慢导致 `slot_recyclable` 超 4s、壳大量卡 `CleaningSlot` 进而命中率跌破 90% | warm 池名存实亡，流量退回 `new-pod` | 容器宽限期与优雅 SIGTERM 匹配（KS-T1 标定）；动态卷只用 emptyDir/configmap 等轻卷、禁 image 卷；清理并发上限与 `Retiring` 快速弃壳重建机制；`CleaningSlot` 数量单列告警（F6/F9a/F11） |
| 动态卷规则限制（PVC 不能动态加、已有容器 mounts 不可改、5 类限制、image 卷 2m3s 风险） | 实现时踩 422 或挂载架构返工 | 壳创建时预声明 PVC；所有动态挂载在新容器上声明；禁 image 卷进热路径；缺 ConfigMap 预检；卷 `hostPhase` watch 确认（§7.1、§8.2） |
| 自研窄 K8s REST 客户端维护成本 vs 引 `client-go` 依赖膨胀 | F4 进度拖延或引入巨型依赖树 | F4 Wave 0 ADR 用真实数据决策；默认模式 A + relay 方案避开 SPDY exec 自研；若必须支持复杂 exec 转发且自研成本超阈值，直接锁版本引 client-go 而不反复造轮子（F4） |
| 镜像冷拉 / 预拉失效吃掉 warm 收益 | warm p99 从 0.5–1s 飙到十几秒 | digest 白名单 + 预拉 DaemonSet/Job 覆盖确认 + 节点预拉 canary；冷拉单独指标与 SLO 报告，绝不混算；节点未预拉对应工具镜像桶不给调度/不给 ready（F6/F9a） |
| 高并发下 K8s apiserver/etcd/kubelet p99 退化 | 影响同集群其他业务，warm SLO 崩盘 | 专用节点池（节点池隔离 kubelet 压力）+ 沙箱 namespace 独立限流保护；PUT 与 watch 合并优化、per-shell 单写者消 409 风暴、状态等待禁高频轮询；K-R1 压测监控 apiserver/kubelet CPU 增量预算（§3.5）；性能压测绝不在共享生产控制面执行 |
| 自研 microVM 投入后才发现 Kata/gVisor 已够用 | 数月重资产投入沉没 | **F10a 硬决策门**：RuntimeClass 对照测试与 ADR 前置到 Wave 1–2，未拿到“Kata/gVisor 不满足威胁模型或延迟密度目标”的实证结论前，F10b 一行自研 VMM 平台代码都不写 |
| 过早自研全局调度器/CRD/多集群控制面 | 范围失控，核心路径迟迟不能上线 | 壳放置用 K8s Scheduler、第一期不引 CRD；F9b 必须达到 F9a 实测规模瓶颈阈值并经 ADR 触发才立项（F9） |
| 全局 `Configure`/`DefaultManager` 被热更新重置导致在途池/账本分裂 | 双重领取、租约丢失或误清理 | 新 `SandboxService` 为实例级对象 + 不可变 `ConfigSnapshot`；运行中实例持创建时的快照引用；改路由只换策略表指针不重建底层池（F1/F11） |
| 工作区真实跨机同步成为隐藏尾延迟 | 壳领得快但代码没同步完，用户体感并未变快 | `WorkspacePlan` 显式拆分“容器 Ready”和“工作区就绪”并分别上报；PVC 预挂+握手、git 基座缓存、delta 限额；WS-D-K8S / WS-F-K8S 独立 SLO 进验收门禁（F7/F11） |
| microVM 快照兼容与 UFFD handler 故障（若 F10b 立项） | 节点升级后恢复失败、vCPU 无限等页 | 节点等级 pinning 与恢复前 manifest 逐项校验；UFFD 仅 M-E 最后阶段、每实例 handler 看门狗与 File 回退开关；7×24h 与 10k 克隆门禁（F10b） |

## 15. 立即执行清单（第一批可独立合并的 PR 切片）

以下切片按依赖顺序排列，但 Wave 1 开始后很多可并行提 PR。本轮仅更新规划文档，**未执行下述任何代码修改**。每个 PR 都保持小步可审、默认开关兼容现状，合并前跑对应包测试与 `-race`。

1. **PR-01（F1 契约骨架）**：新增 `pkg/sandbox/contract.go`、`capability.go`、`policy.go` 与 `types.go` 的 `NetworkMode` 三态兼容字段及扩展 `FailureKind`；新增 `pkg/sandbox/contracttest/` 骨架与 Legacy Runner 的 `LegacyRunnerDriver` 适配原型。不改任何现有调用点行为。门禁：`go test -race ./pkg/sandbox/...` 全绿，三态网络真值表与策略硬过滤单测通过。
2. **PR-02（F11 埋点骨架与 benchmark schema）**：在 `pkg/sandbox/metrics.go` 定义指标名与低基数 label 集合，接线发出 `sandbox_setup_ms` 与 `sandbox_cleanup_failed_count`（在现有代码已具备对应阶段的位置补齐），新增 `pkg/sandbox/benchmark` 的 manifest 结构与 bootstrap CI 计算单测。门禁：Prom label 白名单测试通过，benchmark 数学单测（含已知分布校验分位数/CI）通过。
3. **PR-03（F4 ADR + 窄客户端最小闭环）**：先提交 `docs/` 下 K8s 客户端选型 ADR（含 `net/http` 窄 DTO vs 引锁版本 `client-go` 的依赖树/二进制体积实测数据与模式 B 是否需要 `pods/exec` 的结论）；按 ADR 落 `pkg/sandbox/k8sclient` 的认证（in-cluster + kubeconfig）、GET Pod、watch（RV 续传/410 relist）、`pods/dynamic` PUT（409 单次封装边界清晰，重试策略在 F6 状态机/客户端单层实现）与原始 `/log` 流接口，配 `httptest` fake 单测。门禁：fake 测试覆盖 409/watch 断线/410/token 不入日志；代码中零 `os/exec` 调 `kubectl`。
4. **PR-04（F5 `k8s-pod` 修复与 Driver 化）**：基于 F4 客户端实现 `pkg/sandbox/k8spod/driver.go`（或先分阶段重构 `k8s_runner.go`，保留 `K8SRunner` 类型与现有测试兼容）：修 namespace 删除不一致、去每次 Run 未缓存 Probe（统一走 TTL Probe）、补 `Cwd`/`Env`（经 allowlist）/NetworkPolicy/真实退出码/有界 context 日志读取与双流消费，接入 ActiveDeadline + TTL + defer 清理。门禁：单测断言 manifest 字段、退出码解析（0/42/OOM）与 namespace 一致性；在授权非受保护普通 K8s 集群跑 smoke 清单全过并记录 `ondemand_k8s_pod_ready` 初始数据。
5. **PR-05（F3 账本与统一 dry-run Reaper）**：选定并引入仓内一致的 SQLite 方案，落 `ledger.go`/`lease.go`/`reaper.go`（跨 Docker 标签、K8s 沙箱标签 Job/Pod、过期租约），扩展 `sandbox cleanup` 子命令为默认 dry-run + `--force` 才执行。门禁：`kill -9` 重启恢复测试、并发幂等 claim 测试、非标签资源零误删测试通过。
6. **PR-06（F2 双 `ToolContext` 注入与入口灰度收口）**：`pkg/tool/tool.go` 定义窄 `ToolSandbox` 接口，`pkg/engine` Config/QueryEngine 持有 `SandboxService` 并在 `runner.go:1172` 与 `edg.go:931` 同步注入 adapter；改造 `bash.go:172`、`workflow.go:2965`、`hooks.go:803`、`coder/verify.go:50` 按灰度开关走 `SandboxService`（默认配置行为兼容旧模式，开启 `sandbox.coder_verify.via_service` 后 verify 强制走沙箱与 env 过滤）。门禁：四入口 mock 注入测试、`go list` 验证 `pkg/sandbox` 零反向依赖、旧测试全绿。
7. **PR-07（F6a supervisor/relay 与 `agentproto`）**：定义 `pkg/sandbox/agentproto` 帧与状态码，实现 `cmd/sandbox-supervisor` 与 relay 启动模式（静态编译 Dockerfile 放 `deploy/sandbox/supervisor/`），用本地 pipe/TCP 测试多路复用、request_id 去重、epoch fencing、SIGTERM 转发、真实退出码与背压输出限制。门禁：`go test -race` 协议与并发测试全过，supervisor 二进制体积与 RSS 达到 §7.1 目标。
8. **PR-08（F8 策略模型、准入 YAML 与自检器骨架）**：实现 `netpolicy.go` 三态求值矩阵单测；编写 `deploy/sandbox/policy/` 下的 namespace（PSA restricted）、VAP/Webhook 规则（显式 `pods/dynamic`）、两个最小 RBAC 角色与 NetworkPolicy 模板；在 `pkg/sandbox/k8spolicy` 实现自检接口骨架与 fake 测试（真实直接 API PUT 拒绝矩阵在 Wave 2 对授权实验集群跑）。门禁：求值真值表单测 100%、清单 YAML schema 校验通过。

**可并行的非代码事项（Wave 0–1 同步推进）**：
- 确认可用于 v1.38 联调的非生产授权范围，以及专用 K-R1 候选节点池的硬件/门控/VAP 改造排期（严格避开 `kind-hakit`、`kind-dbk8s-e2e` 及 claude-go/logdb/memd 所在集群）。
- 启动 **F10a RuntimeClass（gVisor/Kata）节点准备与威胁模型清单评审**，Wave 1 具备测试条件后开跑对照，Wave 2 出立项 ADR。
- 明确 `k8s-pod` 阶段 CNI 的 NetworkPolicy 支持现状（哪个非生产集群用 Calico/Cilium，哪个 CNI 不支持策略，自检 canary 提前建立基线认知）。

## 参考资料

### 知识与既有设计来源

- 知识库「agent runtime」：DocServe item `4172197f-af20-4300-bf4b-aeb3b74da45e`；[原始 ima 笔记](https://ima.qq.com/note/7537797082644634)。
- 既有现状与容器方案：`review/agent-sandbox-design-analysis.md`、`review/sandbox-container-complete-design.md`。
- 本规划 v1.0 / v1.1 版本（2026-12-13）：单线 Firecracker microVM + L2/L3/UFFD 方案与 M0–M6 里程碑，本轮作为对照基线保留其 microVM 原理图与 SLO（第 3.7–3.9、表 C、图 6 等）。

### claude-go 源码核查基线（核查日期 2026-12-23）

- 仓库：`/home/victor/base/git/temp/ruflo/claude-go`，HEAD `5261fb549`（分支 `vdocs`）；核查方式：codeintel 符号/引用查询 + `go list` 依赖方向 + 精确行号读取；`go test ./pkg/sandbox` 通过。
- 关键锚点汇总：
  - 沙箱契约与分发：`pkg/sandbox/types.go:13-144`、`manager.go:26-59,218,252`、`config.go:112`、`output_limiter.go`、`k8s_runner.go:16,23-61,102-110,129-163,188-238`。
  - 执行入口：`pkg/tool/builtin/bash.go:141,172`；`pkg/agent/workflow.go:2960-3142`；`pkg/hooks/hooks.go:803,1022`；`pkg/coder/verify.go:50`；`pkg/tool/builtin/editguard.go:77`、`gitinspect.go:245`、`grep.go:221`。
  - 上下文与引擎：`pkg/tool/tool.go:169-200`（`ToolContext` 的 SessionID/OwnerID/Team/Role）；`pkg/engine/engine.go:63,274`、`runner.go:1172-1180`、`edg.go:931`；全局装配 `cmd/claude-go/main.go:4199-4211`、`pkg/feishu/bot.go:632`；CLI `cmd/claude-go/main.go:578`。
  - Worker 与工作区：`pkg/worker/protocol.go:78-149`（`ModelAlias` 在 `:95`）、`workspace.go:54-169`、`gitws.go`、`k8sjob.go:3-176`；`pkg/agent/runtime.go:95-185`（`memRuntimeRegistry` 在 `:177`）。
  - 指标与依赖：`pkg/metrics/prom_registry.go:578-620`、`pkg/metrics/module_metrics.go:584-598`；`go.mod`（`go 1.26`，无 `k8s.io/client-go` / `k8s.io/api` / `k8s.io/apimachinery`）。

### Kubernetes v1.38 机制与实测材料

- 上游源码：`/home/victor/base/git/others/kubernetes`，commit `5a0d3e2fd9a437f38c0243f8f8c0dc8c726d3086`（master，v1.38 开发线）。核查的关键锚点：
  - `pods/dynamic` 注册与 Update：`pkg/registry/core/pod/storage/storage.go:119-131,495-497`（禁止 create-on-update；fail-closed 准入通用覆盖 TODO，关联上游 PR #142810）。
  - 策略/日志/exec/状态：`pkg/registry/core/pod/strategy.go:495-535,692,841`（`LogLocation` 允许 removed 读日志，`streamLocation` 对 exec `allowRemoved=false`）；日志位置 `pkg/apis/core/...` 对应容器状态校验。
  - 校验与动态卷：`pkg/apis/core/validation/validation.go:6852-7011,7072-7148`；动态卷五类限定 `pkg/api/pod/util.go:891`；`volumeStatuses.hostPhase`（`Pending`/`HostMounted`/`Unmounting`）`staging/src/k8s.io/api/core/v1/types.go:5884`；特征门控默认关 `pkg/features/kube_features.go:1616` 附近（Alpha 项）。
  - kubelet 与调度：`pkg/kubelet/kubelet_pods.go:2280-2310`（`Unallocated`）、`pkg/kubelet/kuberuntime_manager.go:2112-2145`（移除杀容器）、`pkg/kubelet/allocation/allocation_manager.go:618-744`（allocation/resize 与 `PodResizePending`）；Scheduler 更新只刷 cache `pkg/scheduler/eventhandlers.go:144-211`；默认聚合 RBAC `pkg/bootstrappolicy/policy.go`。
  - 官方 E2E 蓝本：`test/e2e/common/node/dynamic_containers.go`、`test/e2e/common/node/dynamic_volumes.go`；KEP-5972（Dynamic Containers）、KEP-6395（Dynamic Node Local Ephemeral Volumes）、KEP-6313（Network Isolated Pods）、KEP-6063（Per Pod PID Limit）、KEP-6061（Security Profile OCI）、KEP-2837/5419（Pod 级资源与原地调整）、KEP-5474/5714（相关准入/exec 权限演进）。
- 官方文档入口（实施时按目标集群具体小版本核对最新页面）：[Kubernetes Pods](https://kubernetes.io/docs/concepts/workloads/pods/)、[Runtime Classes](https://kubernetes.io/docs/concepts/containers/runtime-class/)、[Validating Admission Policy](https://kubernetes.io/docs/reference/access-authn-authz/validating-admission-policy/)、[Pod Security Standards](https://kubernetes.io/docs/concepts/security/pod-security-standards/)、[RBAC](https://kubernetes.io/docs/reference/access-authn-authz/rbac/) 与 K8s 1.38 release notes / feature gates 文档。
- 本机三份研究与实测报告（只读参考，未修改）：
  - `/home/victor/base/gateway/opencode/k8s-v1.38-dynamic-containers-upgrade-report.html`（升级与 Dynamic Containers 实测报告，2026-12-23）；
  - `/home/victor/base/gateway/opencode/k8s-agent-v1.38-practices-report.html`（源码核验与工程实践综述）；
  - `/home/victor/base/gateway/opencode/k8s-pod-reusable-shell-explainer.html`（可复用执行壳图解）。
- 实测原始证据目录：`/tmp/k8s-upgrade/dynct/`（`run_tests.py`、`results.json`、`results-run1.json`、`final-health.json`）；实验集群 `kind-dbk8s-net-exp`（v1.38.0、containerd 2.3.1，`DynamicContainers` 与 `DynamicNodeLocalEphemeralVolumes` 门控有意保留开启，kubeconfig `/tmp/k8s-upgrade/dynct/kubeconfig` 指向 `https://127.0.0.1:42333`）；升级前备份 `/home/victor/.k8s-forge/backups/kind-dbk8s-net-exp-pre-upgrade-20261223/`。测试命名空间与测试镜像已由原任务清理。

### microVM / Linux 参考（F10b 若立项时生效）

- [Firecracker snapshot support](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md)：`MAP_PRIVATE`、File/Uffd/SharedMemfd、快照版本与软硬件兼容要求。
- [Firecracker snapshot memory loading / UFFD](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/handling-page-faults-on-snapshot-resume.md)：handler 职责、socket、缺页与崩溃 caveat。
- [Firecracker entropy for clones](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/random-for-clones.md)：VMGenID、内核与用户态随机状态边界。
- [Firecracker network connectivity for clones](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/network-for-clones.md)：netns、NAT、network overrides。
- [Linux userfaultfd](https://www.kernel.org/doc/html/latest/admin-guide/mm/userfaultfd.html)：missing-page 注册与 `UFFDIO_COPY` / `UFFDIO_ZEROPAGE`。
- [Linux `FICLONE`](https://man7.org/linux/man-pages/man2/ioctl_ficlone.2.html)：reflink 克隆接口与文件系统依赖。

> **口径与责任声明**：① 文中所有表 A / 表 B / 表 C 与 §3.5 的数字都是**待实现的工程目标**，不是 claude-go 当前实测性能；② 图 4 及正文中 K8s warm 新增 525.5ms、原子替换 2362.3ms、移除 2154.7ms、普通 Pod 创建 1186.6ms、删除+新建 5982.3ms 等数字来自 `kind-dbk8s-net-exp` 在预拉极小 BusyBox/Alpine 镜像、单节点、n=5（PUT n=15）、15ms 轮询+watch、无并发压力条件下的原语验证，**只能作为量级参考，不构成生产压测结论**；③ 外部 Firecracker 机制按 2026-12-13 官方 main 文档核对，若 F10b 立项实施时必须钉到具体 Firecracker 版本与源码 commit 重新验证；④ 本文档仅作目标态规划与开发拆分，当前未修改 claude-go 任何 Go 源码、未部署任何服务、未对任何 K8s 集群执行写操作。（注：④ 为规划评审时点 2026-12-23 状态；2026-12-23 至 2026-12-24 已按批准方案实施、部署并实测，见下方实施附录，原规划未承诺的数字仍以实测与附录口径为准。）

---

## 附录 Z：v2.0 方案并行实施、真实部署测试与 webapp 运行质量上线记录（2026-12-24）

> **环境红线与门控声明（本次实施全程遵守）**
> - 未执行任何 git 写操作（无 commit/push/checkout/reset/stash/worktree），未改 `claude-go/go.mod` 与 `go.sum`、未跑 `go mod tidy`。
> - 受保护集群 `kind-hakit`（生产）、`kind-dbk8s-e2e`、`kind-dbk8s-net-dev`（默认 current-context）及 logdb/memd/AgentDB 集群**未做任何沙箱写入**。所有 K8s 沙箱写测试只在 `kind-dbk8s-net-exp`（v1.38.0）的 `claude-go-sandbox` namespace 执行，CLI 与 `k8sclient.Config.Context` 均显式指定 context，不回退 current-context。测试后实测 `claude-go-sandbox` 中 Pod / Job / 壳 NetworkPolicy 残留均为 **0**（仅剩 2 条基线 NP `claude-go-sandbox-baseline-allow`、`claude-go-sandbox-default-deny`）；对 `kind-dbk8s-net-dev` 只读复核 `No resources found`、`claude-go-sandbox` ns 不存在。
> - **内建门控遵守**：F10b microVM 受 F10a RuntimeClass 对照 ADR 决策门约束，**未立项、未写任何自研 VMM/快照平台代码**，webapp 如实显示「未立项」、指标全 `—`、不判达标也不判失败；F9b 分布式壳池控制面未实测到触发瓶颈，未提前建设。

### Z.1 交付结构与文件清单（claude-go）

- 统一沙箱契约与能力声明：`pkg/sandbox/contract.go`、`capability.go`、`types.go`（`FailureKind` 三分：`process_failed` / `sandbox_timeout` / 其余沙箱故障；OOM 归 `sandbox_oom` exit 137）。
- 服务层与跨驱动回退：`pkg/sandbox/service.go`、`ledger/`、`policy.go`、`quality_metrics.go`、`metrics.go`（白名单指标 + `sandbox.jsonl` 落盘，标签含 `runtime`/`driver`/`acquire_path`/`failure_kind`/`purpose` 等）。
- 后端实现：
  - K8s 动态壳池 `pkg/sandbox/k8sshell/`（5 状态机 `preparing`/`idle_clean`/`active`/`cleaning_slot`/`retiring`、回收 `recycle.go`、池领取 `acquire.go`、Pod `pod.go`、supervisor 协议 `agentproto/`）；
  - K8s 新 Pod 独立后端 `pkg/sandbox/k8spod/`（按实例建独立 worker Pod，不复用壳）；
  - 自包含零 `client-go` 依赖 K8s REST 客户端 `pkg/sandbox/k8sclient/`（显式 kubeconfig/context/namespace，`transport.go` 提供 `Client.ContextName()`）；
  - K8s 准入与策略 `pkg/sandbox/k8spolicy/`（PSA baseline + VAP 准入、基线禁网/放通 NP）；
  - 既有后端增强：`docker_runner.go`、`native_cgroupv2.go`、`process_runner.go`、`legacy_driver.go`（`k8s` 即原 `legacy:k8s` Job 后端）。
- CLI 子命令：`cmd/claude-go/sandbox_v2_cmd.go`（`sandbox run`）、`sandbox_v2_smoke.go`（`sandbox smoke`）、`sandbox_v2_bench.go`（`sandbox bench`）。
- 契约测试与单测：`pkg/sandbox/contracttest/`、`service_test.go` 及各子包测试。最终验证 `CGO_ENABLED=0 go build ./...` 通过，`go test -count=1 ./pkg/sandbox/...`（10 个包）与 `-race`（`sandbox`/`k8sclient`/`k8sshell`/`k8spod`/`agentproto`）全过。注：`go vet ./cmd/claude-go` 有预存在的无关报错 `midrun_inject_test.go:86`（`InjectedMessage.Type` 不存在），未改动该无关测试。

### Z.2 部署落点与 supervisor 镜像

- supervisor 最新镜像：`claude-go/sandbox-supervisor:v2-oom2`（含 cgroup v2 `memory.events` 的 `oom_kill` 计数检测 + 子进程 `oom_score_adj=1000` 包装），已 load 进 `kind-dbk8s-net-exp` 全部 3 节点；节点上另有 `alpine:3.20`。
- claude-go 本地二进制通过 webapp 部署接口 `POST /api/claudego/local {"gateway": false}` 发布（job `cg-20261224-002903` status=done，`localgw` 跳过，未改 `config.json`、未重启 `anthropic-gateway`）：
  - `/home/victor/.local/bin/claude-go-real`（webapp/deck 执行体，自动 `.bak` 备份）；
  - `/home/victor/.claude-go/bin/claude-go`（dashboard 执行体，已更新并自动重启 dashboard）；
  - `/mnt/data/claude-go/bin/claude-go`（校验 sha 相同无需变更）。

### Z.3 实施与实测中修复的真实缺陷（含根因与教训）

1. **K8s `memory.oom.group=1` 连坐杀 supervisor（OOM 归因根因）**
   - 现象：worker 触发 64MiB 内存限额时，因动态容器设了 `memory.oom.group=1`，内核 OOM killer 连坐杀掉 PID 1 supervisor（即便 supervisor `oom_score_adj=-997` 无效），容器 `OOMKilled` exit 137 重启、exec 流直接断开，调用方最初只拿到断流错误。
   - 双层方案：① supervisor 包装执行子进程 `oom_score_adj=1000`（对 `oom.group=0` 配置生效，优先杀命令子进程）；② `agentproto` + `k8sshell.Instance.Exec` 在 exec 流异常断开时查询容器 `State.Terminated` / `LastTerminationState.Terminated` 的 `Reason=="OOMKilled"`（`detectWorkerOOMKilled`），将断流归因为 `sandbox_oom`（exit 137）而非基础设施断连。修复后 `k8s-dynamic-shell` 与 `k8s-pod` 的 `oom-memory-64m` 用例均真实命中 `sandbox_oom` exit 137 并 PASS；`legacy:k8s` Job 原生 OOM 137 直接通过。

2. **K8s `Initialized` condition 类型名写错**
   - K8s 真实 condition type 是 `Initialized`，代码原写成 `PodInitialized` 导致就绪判断漏条件；已修 `k8sshell/pod.go` 及 2 处 fake 测试。

3. **壳 NetworkPolicy 标签与清理（防误删基线 NP）**
   - 壳 NP 名为 `cg-shell-np-<hex>`，label 是 `claude-go.sandbox-shell-id=<id>`，**不是** `claude-go.sandbox=true`（后者只属于两条基线 NP）。早期清理脚本按 `claude-go.sandbox=true` 设想漏删了 15 个孤儿壳 NP，已按 `cg-shell-np-` 名字前缀清干净。
   - `k8sclient/resources.go` 新增 `Client.ListNetworkPolicies`（支持 `labelSelector`/分页）；`collectSandboxResiduals` 输出 `shellNetworkPolicyCount`，`cleanupSmokeCreatedPods` 在清理本次时间窗（`smokeStart - 5s`）的 `claude-go.sandbox=true` Pod 同时，按前缀清理窗口内新建的壳 NP 并最多等待 10s 确认消失（返回值以 `networkpolicy/<name>` 标记）。所有 smoke/bench 最终核对 `labelledPodCount=0`、`shellNetworkPolicyCount=0`。

4. **`mergeConfig` 漏合并新字段致 `legacy:k8s` 回退 current-context 险情（重大教训）**
   - `K8SConfig` 新增 `Context`/`Kubeconfig` 字段后，`config.go` 的逐字段 `mergeConfig` 漏拷这两个字段，导致 `legacy:k8s` 建 client 时 `ctxName` 为空、kubeconfig 回退到默认 `current-context`（`kind-dbk8s-net-dev`），在创建第一条禁网 NP 时即报 `namespaces "claude-go-sandbox" not found`（404）并中止退出。
   - 处置：立即只读核实 `kind-dbk8s-net-dev` 全命名空间无任何 `claude-go.sandbox=true` Pod/Job/NP（事后再次复核 `No resources found`，确认零写入）；补 `mergeConfig` 两字段合并；`k8sclient` 解析 context 后写入 `res.Context` 并暴露 `Client.ContextName()`；`k8s_runner.go` `clientFor` 缓存键加入 `kubeconfig + context` 并新增**受保护集群拒绝护栏**（context 命中 `kind-hakit`/`kind-dbk8s-e2e`/`kind-dbk8s-net-dev` 直接报错拒绝）。
   - **通用教训**：Go 结构体加配置字段后，必须全局搜索所有手写逐字段 merge/copy 点同步补齐；涉及集群 context 必须显式传递 + 客户端侧拒绝受保护 context 双保险。

5. **`networkDisabledDefault` 把 `--network inherit` 误判为禁网**
   - 原实现 `net != "allow"` 导致 `inherit` 时默认禁网标志为 true，与 `inherit` 能力冲突报 `effective network=none unsupported`。改为仅 `"none"`/`"disabled"` 返回 true。

6. **`native-cgroupv2` rootless cgroup v2 委派与 EACCES 三层问题**
   - 默认基目录 `/sys/fs/cgroup/claude-go-1000` 因根 cgroupfs 只读报 mkdir EACCES → 需由调用方通过 `CLAUDE_GO_CGROUP_BASE` 指定自己创建的子 cgroup。
   - `Probe` 会直接对**基目录本身**写 `cgroup.freeze`（1 再 0）做冻结探针，因此 `CLAUDE_GO_CGROUP_BASE` **绝不能直接指向 `user@1000.service` 根 slice**（会导致整 slice 冻结或 EACCES），本次使用其下自建的 `app.slice/claude-go-sbx-base`（测完删除）。
   - 父层 `app.slice` 的 `cgroup.subtree_control` 只委派了 `memory pids`（未委派 `cpu`）时，cgroupfs 对子目录 `cpu.max` 的打开返回 **EACCES（而非 ENOENT）**。修复：`Probe` 在 `.claude-go-probe-sub` 测试中补 `cpu.max` 真实试写校准 `canCPU`；`configureCgroup` 写 `cpu.max` 遇权限或不存在错误时跳过（保持 cgroup 内存/进程限制仍生效，CPU 配额按未委派降级处理，如实反映在 `Capability` 中）。

7. **`k8s-pod` 跨信任域用例误报与临时工作目录泄漏**
   - `runSingleAcquireExec(..., keepOpen=false)` 返回的 `instA` 为 nil 且返回的 `container` 是 Exec 前采到的 `"sbx"` 占位名，导致比较两个 `"sbx"` 不相等失败。改为 `execOutcome` 记录 `instanceID`、Exec 完成后重采容器名，判据改为优先比真实容器名、否则比 `instanceID`。修后 `k8s-pod` cross-trust 全部判据为 true。
   - `resolveSandboxExecCwd` 每次调用 `os.MkdirTemp` 无人删除，宿主 `/tmp` 累积数十个空目录（本次清理了 55 个空目录）。修复：给 `sandboxCLIFlags` 增加 `autoWorkdir` 缓存复用并在 run/smoke/bench 中 `defer cleanupAutoWorkdir` 清理。

8. **壳池 `PoolAuto` 满员腾位漏算 `ShellPreparing` 导致偶发误报 pool exhausted**
   - 首轮 bench 30 次出现 1 次 `pool exhausted ... without in-flight reclaim`（29/30）。根因：`acquire.go` `waitReclaimAndProvision` 的 `inFlight` 判断只认 `cleaning_slot`/`retiring`，漏了无主的 `preparing` 预热壳；当池内壳正在预热（尚未转 idle_clean）时误判无在途供给而立即失败。修复把 `sh.state == ShellPreparing` 纳入 `inFlight`，保留 10s 上限 + 200ms 退避；全是 `active` 硬占用时仍立即返回 `ErrPoolExhausted` 不空等。修后第二轮 bench **30/30 成功**。

9. **槽位回收超时退役与低池命中率的真相（重要运行质量发现，非造假）**
   - 实测 `k8s-dynamic-shell` 的 `slot_recyclable p50 = 30.1s`、`p95/p99 ≈ 30.2s`（远高于方案参考 `p99 < 4s`），并伴随 82 条 `sandbox_cleanup_failed_count{reason="terminate_timeout"}`。
   - 读 `k8sshell/recycle.go:145-166` 确认根因：从 ephemeral 容器 spec 移除 worker 后，驱动轮询等待 K8s Pod `containerStatuses` 中旧容器状态消失，超时（约 30s 清理窗口）仍未收敛时，驱动遵循「绝不带残留旧 status 当 idle_clean 复用」的安全不变量执行 `cleanupFailedMetric("terminate_timeout")` 并**退役销毁整壳、重新冷开壳**。
   - 因此**集群零 Pod/NP 残留**（旧壳整壳删掉了）与**槽位未回池而退役**同时成立——它直接解释了 bench 中壳池命中率只有 ~42–50%（一半请求落到 `shell-provision` 冷开）。在 kind + GCN 环境下，容器状态收敛慢（叠加下条 GCN 问题导致的网络路径异常）是主要瓶颈；正式 SLO 必须在专用 K-R1 节点池（无 GCN 异常、正常 CNI）上复测判定，不能据此判生产不达标，也不能把参考目标涂绿。

10. **GCN `identityMap` 被误删导致的网络层干扰（旁路根因，未改 GCN）**
    - `DBK8SNet`（`/home/victor/base/git/gitee/DBK8SNet`）：`internal/agent/state.go:388` 调 `UpsertEndpoint` 漏传 `IdentityID` → `internal/datapath/loader.go:798-804` `ep.IdentityID == 0` 分支执行 `identityMap.Delete` → `internal/datapath/policy_apply.go:307-308` `SyncIdentities` 因 Go 内存缓存 `policyIdentities[ip]` 未变而短路跳过 Put → eBPF 中身份映射缺失、`src_id=0` 入站 fail-closed 丢包，而 `gcnctl policy trace` 读用户态内存显示假 ALLOW。该问题会干扰壳/沙箱网络策略表现，已单独记入长期记忆待 GCN 负责人修复。

11. **smoke 报告字段与 skip 语义修正**
    - 跨后端 skip（如 `process-unsafe` 不支持内存限额的 OOM 用例、`native-cgroupv2` 等）显式写 `Skipped: true, Pass: true`（summary 本优先统计 `Skipped`，避免 JSON 阅读者把 `pass:false` 误读为失败）。
    - `collectSandboxResiduals` 对非 K8s 后端返回空 map 而非 nil map，修复后续写入 `driverCloseLeftoverPodCount` 时 nil map panic 隐患。
    - CLI JSON 输出注意：`sandbox run` 输出 Go `CommandResult` 是**大驼峰字段**（`ExitCode`/`FailureKind`/`RuntimeDetail`），顶层失败另附 `execError`/`ok`/`phase`；smoke/bench 报告是 `summary`/`cases`/`residuals` 结构。

### Z.4 六后端真实 smoke 与 bench 实测结果（非 K-R1 SLO 承诺）

> 环境：K8s 三后端在 `kind-dbk8s-net-exp`（3 节点 kind、K8s v1.38.0、GCN 网络）的 `claude-go-sandbox`；宿主三后端在宿主机执行。K8s 测试显式 `--context kind-dbk8s-net-exp --namespace claude-go-sandbox --network none`；宿主 `native-cgroupv2` 与 `process-unsafe` 用 `--network inherit`（`docker` 用 `--network none`）。`process-unsafe`/`native-cgroupv2` 用 `--network inherit` 是因为宿主机不做网络命名空间隔离，若指定 `none` 会与能力声明冲突。
> 指标落盘路径：`/home/victor/.claude-go/metrics/sandbox.jsonl`（软链至 `/mnt/data/claude-go/metrics/sandbox.jsonl`，与 webapp 读取同源）。

**smoke（`purpose=sandbox-smoke`；跨信任域用例会额外产生 A/B 两次 `sandbox_run_count`，故每个活跃后端 runCount = 单命令用例数 + 2）**

| 后端 | 用例结果 | OOM 64m | stderr 独立 | 跨信任域隔离 | 说明与边界 |
|---|---|---|---|---|---|
| `k8s-dynamic-shell` | 8/8 PASS | `sandbox_oom` 137 PASS | 平台合流（`stderr_separate=false`） | PASS | 额外含 `pool-require-warm-hit` PASS、`session-instance-reuse`（setup2=0ms）PASS；末轮零残留 |
| `k8s-pod` | 6/6 PASS | `sandbox_oom` exit 137 PASS | 平台合流 | PASS（容器 ID/实例 ID 均不同） | `exit42` 归 `process_failed`、2s 超时归 `sandbox_timeout`、64KiB 输出超限归 `sandbox_output_limit`；末轮 21 条 run 样本（多轮） |
| `k8s`（旧 Job） | 6/6 PASS | `sandbox_oom` 137 PASS | 平台合流 | PASS | 在 PSA baseline + VAP 下 Job 正常准入运行；零 Job/Pod/NP 残留 |
| `docker` | 6/6 PASS | `sandbox_oom` PASS | `stderr_separate=true` | PASS | `runCount=7`（5 单命令 + A/B 2） |
| `native-cgroupv2` | 5 PASS / 1 FAIL | OOM PASS（cgroup 内存限额生效） | — | **FAIL**（`beta_cannot_see_alpha_canary=false`） | `IsolationClass="cgroup"`，只做 cgroup 资源隔离、**无 mount 命名空间文件隔离**，B 可见 A 工作目录属预期能力边界；如实记 FAIL 不粉饰 |
| `process-unsafe` | 4 PASS / 1 SKIP / 1 FAIL | **SKIP**（`CanMemory=false`） | — | **FAIL**（无文件系统隔离） | 如实暴露弱隔离定位；面板对该后端给出 `process-unsafe` 隔离警示横幅 |
| `microvm` | 未执行 | — | — | — | 未立项，无样本 |

**bench（`purpose=sandbox-bench`，全为真实运行样本；`耗时` = 命令 `sandbox_duration_ms`，`setup` = acquire+setup）**

| 后端 | iters / 成功 | acquire 路径分布 | acquire P50（含路径细分） | 命令耗时 P50 / E2E P50 | 残留 |
|---|---|---|---|---|---|
| `k8s-dynamic-shell`（修前首轮） | 29/30（1 次池耗尽失败） | pool-hit 14 / shell-provision 15（另 none 4 来自预热探索） | — | — | 0 |
| `k8s-dynamic-shell`（修后） | **30/30** | pool-hit 15 / shell-provision 15（`poolHitRate` 0.5；两轮合计 59 次成功、24h 窗口 acquire 41/97≈42%） | pool-hit P50 1444.7ms；shell-provision P50 5985.6ms；总 acquire P50 3966.7ms | 命令 E2E P50 3978.9ms（热壳内 exec 本身 P50 仅 ~1ms，瓶颈在领取与回收） | Pod 0 / 壳 NP 0 |
| `k8s-pod` | 20/20 | new-pod 20 | P50 6.45ms（提交开销） | 命令 E2E P50 1497.6ms（P95 1813.4ms） | 0 |
| `k8s`（旧 Job） | 12/12 | legacy 12 | P50 2.52ms | E2E P50 3308.3ms（Pod 调度+镜像+Job 状态收敛） | 0 |
| `docker` | 20/20 | legacy 20 | P50 4.28ms | E2E P50 456.3ms（`docker run` 分阶段 P50 ~345ms） | 0 |
| `native-cgroupv2` | 20/20 | legacy 20 | — | E2E P50 9.52ms | cgroup 目录 0 残留 |
| `process-unsafe` | 20/20 | legacy 20 | — | E2E P50 4.63ms | 0 |

### Z.5 webapp 沙箱运行质量页上线与验收

- 功能位置：`/claudego?tab=sandbox` → `ClaudeGo.tsx` → `<SandboxPanel />` → `<SandboxComparePanel />`（卡片标题「沙箱后端横向对比」）。API：`GET /api/claudego/sandbox/stats?days=0|1|7|30&refresh=1&purpose=...`（`preHandler: [authenticate]`），在旧 `stats` 之上附加 `quality` 字段，与 `buildSandboxStats` 共用 20s 缓存。
- 共同指标横向对比列（共 11 列含后端名列）：后端/隔离徽标（含网络模式）、运行次数、命令失败率（`process_failed`）、沙箱故障率（OOM/setup/pool 等基础设施故障）、超时率（`sandbox_timeout`）、耗时 P50/P95（点击看 P99）、setup P50/P95、池命中率、清理失败、回退率、专属指标摘要。
- 各后端专属指标分组卡（展开行渲染）：
  - 通用组「释放与执行开销」（`release_ack`、`slot_recyclable`、exec 传输开销）与「热路径异常基线」（`removed_unarchived`、`atomic_swap` 要求恒 0，非 0 触发高危红横幅告警）；
  - `k8s-dynamic-shell`：壳池五态实时水位（跨 pool 桶取最新快照求和）、动态壳就绪与通道（PUT 添加/移除动态容器、Running 就绪、心跳 RTT）、领取与池命中、清理失败原因分布；
  - `k8s-pod`：Pod 就绪与调度、镜像拉取（冷拉/温拉占比与 P50）、退出码 0 占比；
  - `k8s`：Job 退出码 0 占比与 setup 等；
  - `docker`：Docker CLI 分阶段耗时（run/inspect/rm）与本地镜像命中率；
  - `native-cgroupv2`：cgroup 迁入耗时、峰值内存均值/最大值；
  - `process-unsafe`：进程 spawn/reap 耗时 + 弱隔离警示；
  - `microvm`：表 C 预留对照 schema（restore_local/restore_remote P50/P95/P99、干净池命中率等）全部 `—` + `未立项` 徽标 + F10a 决策门说明卡。
- 部署拓扑（关键运维事实）：
  - `webapp-service.service` 的 WorkingDirectory 被 drop-in `~/.config/systemd/user/webapp-service.service.d/60-rc-release.conf` 覆盖为 `/home/victor/rc-worktrees/webapp-release/backend`（非 git 私有发布快照，`backend/public` 由 vite 直接输出，数据/依赖软链主仓）。只改主仓或 build 主仓不会上线。
  - 该 release 目录同时被另一 Super Desk 会话用作发布目录。本次采用「sha/mtime 护栏 + 备份 + 只复制 G 的 5 个目标文件」方式合并（首次合并备份 `/tmp/webapp-release-g-backup-20261224-002950`，后续修正备份 `/tmp/webapp-release-g-fix-backup-*`），release 后端 `pnpm build`（tsc）、前端 `tsc --noEmit` + `vite build` 全部 rc=0。后端改动重启 `webapp-service` 均 2.4–2.5s 恢复 ready（`KillMode=process`）；纯前端修正直接 `vite build` 生效无需重启。
  - 线上当前 bundle 为 `index-CGyC-5Z4.js`（后续另一会话若发布，需从主仓同步本次改过的 `SandboxComparePanel.tsx` 等文件，否则可能覆盖回旧版；主仓代码完整保留）。
- 验收数据与口径修正（上线后实测发现并闭环）：
  - `poolHitRate` 恒为 `15/33 = 0.4545` 的核查结论：不是算术 bug。`days=1` 在代码中定义为**本地零点（今日 00:00）起**而非滚动 24h；`sandbox_acquire_count` 由 Acquire 时发出、**不带 `purpose` 标签**，故 `poolHitRate = poolHitCount / acquireTotal` 分子分母同为运行时级未过滤事件（自洽，与 `acquirePathBreakdown` 分母一致），按 purpose 过滤时保留是文档化设计；非池后端 `poolHitCount=0` 返回 `null`（UI `—`）。
  - **修复 1（清理失败跨口径比值）**：`sandbox_cleanup_failed_count` 同样无 `purpose` 标签，原 `cleanupFailureRate = 未过滤的 cleanupFailedSum / 已过滤的 runCount` 在 `purpose=sandbox-bench` 下算出 `82/59 = 139%` 并标红，与 bench 0 沙箱故障自相矛盾。改为：`purpose` 过滤激活时 `cleanupFailureRate = null`（不跨口径算比值），前端该列显示琥珀色 `82 次*`（tooltip 说明其为运行时级未过滤计数、含槽位超时退役而非集群残留），不按目的过滤时正常计算（如 7 天 `82/96 = 85.4%`）。
  - **修复 2（`runtime="unavailable"` 额外行可读性）**：Acquire 阶段失败（未拿到实例即失败，如 `sandbox_runtime_unavailable` / `sandbox_pool_exhausted`）的 `sandbox_run_count` 标签为 `runtime="unavailable"`，按 `extraNames` 契约追加在第 8 行。保留该行不静默丢失败样本，但在 `RUNTIME_META` 补标题 `未绑定运行时（领取前失败）`，避免误读成某个未知后端。
  - **修复 3（窄屏展开详情与 microVM 空态文案）**：展开 `<td colSpan={11}>` 原本撑满宽表（`min-w-[1220px]`），手机 390px 下说明文字被裁到屏幕外。改为详情内层 `sticky left-0` + ResizeObserver 实测滚动容器 `clientWidth` 限宽（SSR 下 `maxWidthPx` 为 undefined 不改变测试 HTML），手机端详情宽实测 326px == 可视滚动宽；microVM 的「失败原因分布/回退来源/降级计数」空态从「没有失败记录 / 0」改为「未立项，无运行样本 / —」。
  - 测试：主仓 `backend/tests/claudegoSandboxQuality.test.ts` **13/13 PASS**（含新增 purpose 过滤清理比值与 `unavailable` 标题用例）、`frontend/src/components/__tests__/sandboxCompare.test.tsx` **4/4 PASS**。
- Playwright 真实浏览器验收（全局 playwright + `/usr/bin/google-chrome`，桌面 1440×1050 与手机 390×844，JWT 经 `localStorage` `token`/`user` 注入）：
  - 网络：`/api/claudego/sandbox/stats` 全部 HTTP 200 且含 `quality`；切换 `purpose=sandbox-bench` 触发对应带 purpose 请求并正常刷新。
  - 桌面与手机 `document.documentElement.scrollWidth == window.innerWidth`（1440 / 390），页面级横向溢出为 0（宽表只在卡片内 `overflow-x-auto` 局部滚动）；无不可见容器外的越界元素。
  - 目视核对：共同指标横向对齐；命令失败率（琥珀）与沙箱故障率（红）/超时率分列区分；`process-unsafe` 红色「进程级（弱隔离）」徽标与展开隔离警示横幅可见；`microvm` 行全 `—` + `未立项` 徽标、展开卡明示「未过门前不建设自研 VMM，不判达标也不判失败」；专属指标分组卡展示真实测量值。
  - 截图留档（`/tmp/`）：`/tmp/sbx2-desktop-table-left.png`、`/tmp/sbx2-desktop-bench.png`（展开壳池详情）、`/tmp/sbx2-mobile-table.png`、`/tmp/sbx3-mobile-microvm-detail.png`、`/tmp/sbx3-desktop-microvm-detail.png`（后两张为修正后详情限宽效果）。

## 附录 AA：GCN 身份 map 修复、壳池 30s 回收根因修复、microVM 后端落地与面板最小注意力改版（2026-12-24）

> 本轮范围：主动修复发现的 bug、实现 `microvm` 后端（决策者解除 F10b 门控限制，要求真实 KVM 虚拟化）、把 webapp 沙箱页收敛为「最小注意力」视图。全程零 git 写操作（未 commit/checkout/clean/stash/worktree），`claude-go` 与 `DBK8SNet` 的 `go.mod`/`go.sum` 未改（microVM 纯 stdlib，`-mod=readonly` 构建），未篡改历史 `sandbox.jsonl` 流水，所有 SLO `targetStatus` 保持 `'unknown'` 不冒称达标。K8s 写操作**仅**在实验集群 `kind-dbk8s-net-exp`，未触碰 `kind-hakit`、`kind-dbk8s-e2e`、`kind-dbk8s-net-dev`。

### AA.1 GCN `identityMap` 误删根因：比丢包更严重的入站 default-deny fail-open

- **触发链**：
  1. `internal/agent/state.go:388` CNI `Commit` → `UpsertEndpoint` 漏传数值 `IdentityID`（`Identity` 字段为 bool、`al.IdentityID` 为 string lease 名，数值身份须取 `a.policyIdentityForIP(ip)`）；`agent.go:689` `syncRemoteEndpoints`（每 2s）在身份解析为 0 时也传 `IdentityID=0`。
  2. `internal/datapath/loader.go` `UpsertEndpoint` 原先对 `IdentityID==0` 直接 `identityMap.Delete`；而 `SyncIdentities`（`policy_apply.go:307`）内存缓存 `policyIdentities[ip]` 命中 `old==id` 时短路跳过 Put → 内核 BPF map 条目被删后**永不重写**。`RemoveEndpoint` 也不清 `policyIdentities` 缓存（同 IP 复用时短路漏写）。
  3. **真实危害不是单纯丢包而是安全策略 fail-open**：BPF 入向同时查 `src_id` 和 `dst_id`（`bpf/gcn.bpf.c:558-559`），目的 IP 的 `identity_map` 条目丢失使 `dst_id=0`，`if (selected && selected_id)` 不成立而落入 `NO_POLICY_ALLOW` → **入站 default-deny 被绕过，未授权流量被放行**；同时 `gcnctl policy trace` 读用户态快照仍显示 DENY（假 DENY）。修复前已在实验集群用真实流量复现：未授权 `client-bad` 由 BLOCKED 变 ALLOWED 而 trace 显示 DENY。
- **修复（最小所有权语义，持 `m.mu` 不自死锁）**：
  - `UpsertEndpoint`：`IdentityID==0` 且 `policyIdentities[ip]` 有非零策略身份时不再 Delete，而是确保 Put 该缓存 id（带外删除可自愈）；`IdentityID!=0` 显式写入若命中已跟踪策略键同步刷新缓存（下次策略同步收敛回策略期望值）。
  - `RemoveEndpoint` 同时 `delete(m.policyIdentities, ip)`；`state.go` Commit 传 `IdentityID: a.policyIdentityForIP(ip)`。
  - `endpointMap`/`identityMap` 抽最小接口（避免 `*ebpf.Map` typed-nil 装入接口导致 `==nil` 失效），新增 `internal/datapath/identity_map_test.go` 6 个单测（含 `-race` 并发用例；临时还原旧逻辑验证其中 3 个必失败，测后恢复修复）。
- **部署与验证（仅 `kind-dbk8s-net-exp`）**：镜像 `dbk8snet/gcn:dev-sbxfix` 部署到 `gcn-system` DaemonSet `gcn-agent` 的 `agent` 容器（`install-cni` 仍 `:dev`），3 节点 load 后 3 个 agent Pod `1/1 Running`、0 重启。真实内核 pinned map `/sys/fs/bpf/gcn/dev2/identity_map` + 跨节点流量验证：5 次 Commit、label 触发策略同步、32s 周期 reconcile、Pod 删建同 IP 复用、agent 重启重放后身份保持，`ok` 通 `bad` 断且 `trace` 与实际一致。回滚命令（备查）：`kubectl --context kind-dbk8s-net-exp -n gcn-system set image daemonset/gcn-agent agent=dbk8snet/gcn:dev`。
- **未覆盖面（重要）**：`kind-hakit`（生产）、`kind-dbk8s-net-dev`（当前默认 context）等其他集群仍运行旧 GCN 代码，存在同一 fail-open 隐患，本次按边界未改动；如需全面收口须逐集群评审后升级镜像。

### AA.2 `k8s-dynamic-shell` 回收卡 ~30s 根因：kubelet 按设计保留随机名 Terminated 容器状态

- **现象与误判排除**：worker 进程在移除后 **0.31~0.98s 内已终止**（`state.terminated, exitCode=0, ready=false`，grace 取 Pod `terminationGracePeriodSeconds=5`）。kubelet 日志里 +30.5s 的 `RemoveContainer` 其实是我们自己 30s 超时后 `DeletePod` 退役整壳触发的，不是慢杀容器；Pod JSON 与 `k8sclient` 字段映射均无误。
- **根因（K8s v1.38 kubelet 设计行为）**：kubelet 按名字保留最近 `maxRemovedContainers=10` 个已移除容器的 `Terminated` status（`kuberuntime_manager.go:2231,2242-2253`），PLEG deletor 按名字过滤且每组保留 1，`containerGC` 按 `(uid,name)` 分组每组至少留 1。壳池每个新 worker 用全新随机名 `w-<10hex>`（`driver.go:389` `usedContainerNames` 全局去重），刚移除的名字永远在前 10 个不同名字内 → status **永不消失** → `findContainerStatus == nil` 每次必等满 30s `cleanTimeout` → `terminate_timeout` 误杀健康壳重建，池命中率被打到 ~42%。
- **修复**：`pkg/sandbox/k8sshell/pod.go` 新增 `removedContainerCleaned`，`recycle.go` 第 5 步改为等待「status 消失 **或** 处于纯 `Terminated` 终态（`State.Terminated!=nil && Running==nil && Waiting==nil && !Ready`）」（保留 30s `cleanTimeout` 上限和超时退役兜底）。新 worker 名与残留旧名不同，不触发 `validateAddedContainerName` 的 422；PID1 退出独立 PID namespace 自动清光残留子进程。测试：`recycle_clean_test.go` 覆盖终态判定、残留 Terminated 下正常复用壳、旧 worker 仍 Running 时绝不放行。
- **实测对照（`kind-dbk8s-net-exp`）**：`sandbox_slot_recyclable_ms` P50 从修复前 **30107ms** 降到 **240ms**；合并二进制上线后补跑 100 次 bench（`purpose=sandbox-bench`，落线上 stateDir）：**100/100 成功、`poolHitRate=0.99`**（`pool-hit 99 / shell-provision 1`），acquire P50 505.8ms、setup P50 497.5ms、E2E P50 517.4ms、execWall P50 4.29ms、release P50 10.6ms。`Close()` 时池内 5 个温壳已由显式清理全部删除，事后集群 `cg-shell` Pod 0、壳 NP 0（仅 2 条基线 NP 保留）。历史修复前的 73/82 次 `cleanup_failed` 记录未删改，通过新样本自然稀释。

### AA.3 `microvm` 后端真实 KVM 落地（纯 stdlib，`//go:build linux`）

- **代码结构**（`pkg/sandbox/microvm/`，单文件均 <500 行）：`config.go`/`assets.go`/`cpio.go`/`qmp.go`/`qemu.go`/`template.go`/`pool.go`/`acquire.go`/`instance.go`/`driver.go`/`util.go`/`metrics.go` + `guestinit/main.go`（静态 Go PID1，`//go:embed` 按源码 sha 自动静态重编）+ 单测 `cpio_test.go`/`qmp_test.go`/`driver_test.go`（假 QMP/假 supervisor 全流程温池单测）。共享接入：`quality_metrics.go` `IsolationClassForRuntime` 增 `microvm`、`drivers/build.go` 装配（`WithMicroVMConfig` / env / 默认资产路径）、`sandbox_v2_cmd.go`（`microvm` 无需 kubeconfig，默认 cwd `/tmp`）、`sandbox_v2_smoke.go`/`sandbox_v2_bench.go`（case 7 池/会话复用纳入 microvm，残留检查扫真实 microvm QEMU 进程与 run 目录）。通用 run/duration 指标由 `managedInstance.Exec` 统一记录，驱动内只发自有指标避免双计。
- **虚拟化与快照池机制**：
  - QEMU `-machine microvm -accel kvm -cpu host` + `virtio-blk-device`（每槽独立 qcow2）+ `virtio-net-device`（slirp user net）+ QMP Unix socket，宿主经 `hostfwd=tcp:127.0.0.1:<port>-:17643` 用现有 `agentproto`（TCP+token）连 supervisor；token 仅 env/0600 文件传递，不进 cmdline/QEMU argv/metrics。
  - 模板冷启动 Ping 就绪（发 `sandbox_microvm_cold_boot_ms`）→ QMP `stop` → `savevm sbx-clean-v1` → `quit`；每槽复制模板盘起独立 QEMU → `stop` → `loadvm sbx-clean-v1` → `cont` → Dial+Ping 就绪（发 `sandbox_microvm_restore_ms{mode="restore_local"}`），温池领取记 `sandbox_microvm_pool_acquire_ms{result=hit|pool_acquire_empty}`。
  - **干净重置**：`Release` 立即 fence（`ErrLeaseFenced`）+ 关 TCP + 记 release_ack，后台对该温槽重新 `loadvm` 把 RAM/tmpfs/文件系统整体回滚到干净快照点再置 `idle_clean`（记 `sandbox_slot_recyclable_ms`）。池按 `{BucketKey, netRestrict}` 分桶，跨信任域/跨网络策略绝不共享槽位。
  - **网络隔离**：slirp `restrict=on`（`network none`）只放行 hostfwd 控制通道、拒绝 guest 外连（`loadvm` 不改宿主 netdev restrict），`restrict=off` 允许外连；实测 `nc 10.0.2.2` 在 `none` 拒、`allow` 通。
  - **guest cgroup 限额**：PID1 `finit_module` 加载 virtio 模块、挂 cgroup2 并开 `+memory +cpu +pids` 子树委派给 supervisor cgroup；Exec 由 guest wrapper 建 `ex-*` 子 cgroup 设 `memory.max`/`pids.max`/`cpu.max`（fd3 门闩先入组再 exec），OOM 读父级 `memory.events` `oom_kill` 差值判 `sandbox_oom`。
  - **能力声明（诚实边界）**：`IsolationClass=microvm`、`CleanInstancePool=true`、`PooledShells=false`、`SessionReuse=true`、`CanMemory/CanCPU/CanPids=true`、`FileAPI=false`（Read/WriteFile 返回 `ErrCapabilityMissing`）。支持 `PoolAuto`/`PoolRequireWarm`（空池 `ErrPoolExhausted`）/`PoolOnDemandOnly`（纯冷启动）。`Driver.Close` 幂等杀全部 QEMU 进程组收尸并删 run 目录。
- **资产与二进制落点**：持久资产在 `~/.claude-go/microvm/`（161MB，Alpine v3.20 `vmlinuz-virt` + initramfs + 模板盘快照 `sbx-clean-v1` + 静态 supervisor/guestinit + 0600 token；下载逻辑 `http.Transport{Proxy: nil}` 直连 `dl-cdn.alpinelinux.org` 绕开过期代理；可用 `CLAUDE_GO_MICROVM_DIR`/`_KERNEL`/`_INITRAMFS`/`_QEMU`/`_SUPERVISOR` 覆盖）。合并二进制已原子安装到 **`~/.local/bin/claude-go-real`**（`~/.local/bin/claude-go` wrapper 指向它，webapp/deck 默认执行体；旧文件备份 `claude-go-real.bak-20261224-0916-pre-microvm`）。`~/.claude-go/bin/claude-go`（dashboard trim 副本）与 `claude-go-dashboard.service` 未动未重启。
  - **stateDir 关键事实**：webapp `stateDir()` 读 `/mnt/data/claude-go/config/config.json` 顶层 `stateDir` = `/home/victor/.claude-go`；`/home/victor/.claude-go/metrics/sandbox.jsonl` 与 `/mnt/data/claude-go/metrics/sandbox.jsonl` 是同一 inode（`90702678`）硬链接，写入任一即同源。
- **真机 smoke 与 bench 结果（本机 `/dev/kvm`，非 K-R1 SLO 承诺）**：
  - smoke：`network none` 与 `network allow` 各 **8/8 PASS**（exit0/stdout/stderr、exit42 透传、2s 超时 wall 2001.6ms 归 `sandbox_timeout`、64KiB 输出超限、64m OOM exit137 归 `sandbox_oom`、跨信任域文件/实例隔离、`pool-require-warm-hit`、会话内实例复用）。smoke 运行后 `microvmQemuProcessCount=0`、`microvmRunDirsLeft=[]`。
  - bench（`PoolAuto` 温池，`purpose=sandbox-bench`）：**60/60 成功**，`poolHitRate=0.933`（`pool-hit` 56 / `restore-local` 4），acquire P50 11.14ms（纯温池 `hit` 领取 P99 实测 ~4.6ms）、setup P50 1.42ms、命令耗时 P50 45.5ms、E2E P50 70.78ms、release P50 6.54ms，QEMU/runDir 残留 0。
  - bench（`PoolOnDemandOnly` 纯冷启动对照）：**15/15 成功**，`poolHitRate=0`（符合预期），acquire P50 2614.8ms（完整冷启动到 guest TCP 就绪 ~2.6s），E2E P50 2673.9ms，残留 0。
  - 线上入口实测：`~/.local/bin/claude-go sandbox run --driver microvm` 返回 `ok=true`、`exitCode=0`、`stdoutPreview="sbx-live-ok\n"`、`isolationClass="microvm"`、`acquireMs≈589`、`acquirePath="restore-local"`。

### AA.4 webapp 沙箱页「最小注意力」改版与验收

- **后端 `claudegoSandboxQuality.ts`**：纳入 3 个 microVM 指标名与 `RuntimeAcc` 分发聚合；删除 `MICROVM_NOTE`、`not_provisioned` 硬编码、`F10a`/`未立项` 文案与 `microvmSpecial()`；`microvm` 改走通用 `active`/`no_samples`（无样本显示 `—`），专属分组为 `microVM 快照恢复`、`microVM 冷启动与池领取`、`microVM 池水位`（有池事件时）+ 通用 `释放与执行开销`/`热路径异常基线`。口径精准拆分：`pool_acquire_empty` 是「池空现场拉起新 VM」（~0.6–2.6s，不设 10ms 目标），`result=hit` 才是「温池内存领取」（`microvmPoolAcquireHitP50/P99` 挂 `<10ms` 参考线）。
- **前端 `SandboxComparePanel.tsx`**：11 列收敛为 **9 列**（后端（健康灯+短名+短隔离 pill）/ 运行并发 / 命令失败 / 沙箱故障 / 超时 / 耗时 P50 / 池命中 / 问题清理 / 关键专属），`min-w` 从 1220px 降到 960px；`TargetBadge` 只在 `met`/`missed` 时显示，`unknown` 的目标、note、`n=`、`targetDisclaimer` 全部收进 `title` tip。行展开详情核心组默认展开（microVM 默认展开快照恢复与冷启动池领取两组，其余后端同理取核心组），非核心组（释放开销/池水位/热路径异常/分布维度）与 `口径说明` 默认折叠不挂载。microVM 隔离 pill 用短文案 `KVM` 避免与标题 `microVM` 重复。
- **窄屏 `< sm` 免横滑卡行**：手机 390px 下 9 列宽表原本要反复左右滑才能看到故障和耗时，改为 `<table>` 窄屏 `min-w-0`、第 2~9 列 `hidden sm:table-cell`，第 1 列内嵌 `data-mobile-summary` 紧凑块（运行 N·池命中 + 清理/降级徽章 + `沙箱故障`/`耗时 P50`/关键专属三格），手机完全不用横滑一屏纵览全部后端；桌面保持 9 列完整表格。详情 `.sticky.left-0` 限宽在两端均精确贴合可视滚动宽。
- **外层 `SandboxPanel.tsx`**：首屏只保留 4 个 KPI + 横向对比表 +（有异常时的）`问题与建议`；「趋势与隔离分布」「运行时与隔离原理」「最近运行与指标源」三块收进默认折叠懒挂载区（`aria-controls` = `sandbox-trend-fold`/`sandbox-principle-fold`/`sandbox-detail-fold`，默认 `aria-expanded="false"` 不挂载内容）。
- **测试与发布**：主仓 `backend/tests/claudegoSandboxQuality.test.ts` **17/17 PASS**、`sandboxCompare.test.tsx` **7/7 PASS**、后端 `tsc` 0 错。经 sha 护栏 + 备份合并到 `webapp-release`（本次 3 个源文件：`claudegoSandboxQuality.ts`、`SandboxComparePanel.tsx`、`SandboxPanel.tsx`），`vite build` 后经 **`systemctl --user restart webapp-service`**（**必须 `--user`**：它是 `~/.config/systemd/user/` 用户级 unit；不带 `--user` 操作会报「连接超时」且 `systemctl status` 显示 unit 不存在，而真实进程完全不受影响）重启，MainPID `696667`，线上 bundle `assets/index-VYHhzVFd.js`（若其他会话后续用旧主仓文件覆盖 release 需重新同步这 3 个文件）。
- **Playwright 线上实测（桌面 1440×1050 / 手机 390×844）**：表头 `th=9`；`docScrollWidth == innerWidth`（1440/390）；手机 `tableScrollWidth=326 == clientWidth=326`（零横滚），窄屏摘要可见而桌面隐藏；microVM 行显示真实值（`KVM` pill、`恢复 152ms`）；展开后 `microVM 快照恢复` 与 `microVM 冷启动与池领取` `aria-expanded=true`，`释放与执行开销`/`分布与原始标签维度`/`口径说明` 为 `false`（点击 `口径说明` 正常变 `true`）；首屏可见正文无 `F10a`/`未立项`/`方案参考目标（非当前环境 SLO 承诺）`，`参考目标` 徽章正文计数为 0；详情内层宽桌面 `960==960`、手机 `326==326`。截图留档：`/tmp/sbx-v4-desktop-table.png`、`/tmp/sbx-v4-desktop-microvm-detail.png`、`/tmp/sbx-v4-mobile-card-top.png`、`/tmp/sbx-v4-mobile-table.png`、`/tmp/sbx-v4-mobile-microvm-detail.png`（DOM 结果 `/tmp/sbx-ui-v4-results.json`）。
- **数据口径与遗留说明**：本机 KVM 与 kind 数据仅作功能与量级参考，正式门禁须在专用 K-R1 节点池；microVM `restore_local` P50 在本机 QEMU `microvm` 机型含 loadvm+TCP 就绪实测 ~147–152ms，高于方案表 C `<60ms` 参考线，面板如实显示（`targetStatus` 保持 `unknown` 不冒称达标），而温池 `hit` 领取 P99 仅 ~4.6ms。面板近 7 天窗口混有修复前历史失败/清理样本（如壳池 `沙箱故障 3.6%`、`清理 82`），属真实历史保留，切「今天」或随时间推进可见修复后增量改善（新 100 次壳池 bench 100/100 成功）。
