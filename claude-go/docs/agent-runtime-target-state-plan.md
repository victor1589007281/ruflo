# claude-go Agent Runtime 目标状态与沙箱扩展规划

> 版本：v1.1  
> 日期：2026-12-13  
> 状态：**目标态规划，尚未实施**  
> 依据：知识库「agent runtime」、现有 `pkg/sandbox` 源码与既有容器沙箱设计  
> 规划方式：**先定义目标态与验收口径，再反向推导能力、依赖和里程碑**

## 1. 结论与目标边界

claude-go 下一阶段不应只是新增一个 `MicroVMRunner.Run()`。现有接口解决的是“隔离执行一条命令”，目标态解决的是“为 Agent 会话提供可领取、可反复执行、可读写工作区、可暂停、可释放的隔离环境”。两者中间隔着会话契约、节点所有权、模板供应链、工作区传输、预热池和崩溃恢复。

目标态确定为：

1. **自研平台层**：自研 Sandbox Service、API 网关、调度器、节点代理、模板流水线、快照缓存、预热池、恢复钩子、工作区与审计。
2. **复用硬件与 VMM 原语**：首版以 Linux KVM + Firecracker 为推荐底座，不自写 VMM，不采用 E2B、OpenSandbox、agent-sandbox 等平台作为基座。VMM 通过适配器隔离，版本必须钉死。
3. **统一会话级契约**：保留现有一次性 `Runner`，新增会话级 `SandboxService` / `Instance`；旧后端通过适配器接入，避免一次性破坏所有调用方。
4. **先本地恢复，再远端按需加载**：本地 NVMe 上采用不可变 memfile + `MAP_PRIVATE` + CoW 作为性能基线；UFFD 只解决远端快照和缓存未命中，不抢占本地快路径。
5. **一个运行实例只服务一个租户租约**：预热的是从未承载租户数据的干净实例；实例被领取、使用后即销毁，不清洗后跨租户复用。
6. **K8s 管低频资源，不管高频热路径**：节点池、系统组件、模板任务可由 K8s 管理；领取、恢复、执行、释放不经过 kubelet、K8s 调度或 K8s etcd。
7. **正确性先于延迟**：快照兼容、身份刷新、时钟/RNG、旧连接失效、租约 fencing、幂等与回收都是上线门禁，不是后续补丁。
8. **现有后端继续服务本地场景**：`process-unsafe`、`native-cgroupv2`、`docker`、`k8s Job` 按能力保留；高风险任务不得静默降级到低隔离后端。

### 1.1 目标范围

- Agent/Team 的 Shell、build、test、verification、hook 与文件操作。
- 单会话内多次执行、持久工作区、文件上传下载、产物回收。
- microVM 模板构建、快照恢复、预热领取、TTL、暂停/恢复、两段式释放。
- 单节点与多节点调度、缓存、幂等、故障恢复、审计和性能基准。
- 不可信仓库、互联网输入和长期在线 Bot 的强隔离执行。

### 1.2 非目标

- 不从零实现 CPU/设备虚拟化，不重写 KVM 或 Firecracker。
- 不在首版承诺完整 E2B API 兼容；只保持 `create/exec/files/pause/resume/delete` 的语义易映射。
- 不承诺任意 CPU、宿主内核、VMM 版本之间恢复快照；采用兼容性指纹和节点池 pinning。
- 不把“单机数千实例”设成脱离模板内存与工作集的通用承诺。
- 不在首版做跨宿主在线迁移；暂停后的离线 checkpoint 恢复与在线迁移分开验收。
- 不让旧 K8s Job 后端承担毫秒级热路径，也不为了新平台删除本地后端。

## 2. 现状基线与真正的差距

### 2.1 已有能力

| 现有组件 | 源码锚点 | 已具备的能力 | 目标态中的位置 |
|---|---|---|---|
| 一次性执行契约 | `pkg/sandbox/types.go:36`、`pkg/sandbox/types.go:104` | `CommandSpec`、`CommandResult`、资源/输出限制、统一 `Runner.Run` | 保留为 `Exec` 的兼容模型 |
| 统一分派与隔离防降级 | `pkg/sandbox/manager.go:59`、`pkg/sandbox/manager.go:132` | `auto` 选择、显式 runtime、`RequireIsolation`、禁止默认落到裸进程 | 演化为 capability-based registry 与兼容门面 |
| 输出保护 | `pkg/sandbox/process_runner.go:44`、`pkg/sandbox/output_limiter.go` | 流式复制、预览/日志限额、超限杀进程树 | 继续复用于宿主侧日志与 guest agent 流 |
| Native 后端 | `pkg/sandbox/native_cgroupv2.go:41`、`pkg/sandbox/native_cgroupv2.go:175` | cgroup v2 真探测、memory/CPU/PIDs、OOM/PIDs 事件归因 | 本地可信任务后端 |
| Docker 后端 | `pkg/sandbox/docker_runner.go:50`、`pkg/sandbox/docker_runner.go:188` | 一次性容器、网络禁用、资源限制、cap drop、OOM 识别 | 本地通用与开发后端 |
| K8s 后端 | `pkg/sandbox/k8s_runner.go:61`、`pkg/sandbox/k8s_runner.go:189` | 一次性 Job、PVC 工作区、日志限流、基础安全上下文 | 兼容/批处理后端，不进目标热路径 |
| 配置与指标 | `pkg/sandbox/config.go:79`、`pkg/sandbox/metrics.go:66` | 默认禁网、团队强制隔离、运行/失败/耗时指标 | 扩展为分阶段耗时、池和快照指标 |

当前基线验证：

```text
go -C /home/victor/base/git/temp/ruflo/claude-go test ./pkg/sandbox
ok github.com/anthropic/claude-go/pkg/sandbox
```

这只证明当前包测试通过，**不代表 Linux native、Docker、K8s、microVM 的真实环境验收全部通过**。

### 2.2 真实调用链与隔离边界

静态调用链核查还发现以下边界；“已接线”不等于已在真实环境验收：

| 调用链 | 真实现状 | 对规划的影响 |
|---|---|---|
| 通用 Bash | `BashTool` 固定调用 `RunProcessGuarded`，直接创建 `ProcessRunner`，绕过 Manager；实际始终是 `process-unsafe`（`pkg/tool/builtin/bash.go:141`、`pkg/sandbox/manager.go:248`） | M1 必须迁移通用 Shell，不能只接 team 验证命令 |
| Team build/test/E2E | `runLimitedCommandWithNetwork` 使用 `Purpose:"team-verification"` 和 `DefaultManager().Run`，是对话式隔离后端的主要生产入口（`pkg/agent/workflow.go:2907`、`pkg/agent/workflow_adversarial_dev.go:1545`） | 首批兼容与灰度入口 |
| Command hook | 虽调用 Manager，但显式 `Runtime:"process"` 且允许 unsafe fallback（`pkg/hooks/hooks.go:789`） | 不能把 hook 算作已隔离；按风险分级迁移 |
| `worker.k8s-job` | 一个 Agent 图节点启动一个完整 worker Job，不是 `K8SRunner` 的包装；冷启动是十几秒到分钟级（`pkg/worker/k8sjob.go:3`、`pkg/worker/k8sjob.go:29`） | 复用其 workspace/协议/并发闸，但与沙箱热池分平面 |
| 常驻 worker | 毫秒级的是任务分发，不是每任务创建隔离沙箱 | 不把 worker 常驻进程冒充 microVM 预热池 |
| 会话身份 | `ToolContext` 已有 Session/Owner/Team/Role，但 Bash 未把它们传入沙箱（`pkg/engine/runner.go:1131`） | AcquireSpec 必须承接这些身份，而非另建平行归属模型 |

另有三项容易误判的细节：

- `RequiredForTeam=true` 只保护经过 team-verification 入口的命令，**不等于团队内所有工具都已隔离**。
- 默认 `NetworkDisabled=true` 是单向守卫；当前只有 Docker 明确映射为 `--network none`，process/native 不做网络隔离，generic K8s manifest 也未消费该字段（`pkg/sandbox/types.go:110`、`pkg/sandbox/docker_runner.go:223`、`pkg/sandbox/k8s_runner.go:215`）。
- generic K8s 还未完整消费 `spec.Env`、未忠实映射 `spec.Cwd`、无 PIDs 限制；setup/cleanup 指标已注册但当前 `pkg/sandbox` 未实际发出（`pkg/metrics/prom_registry.go:573`）。这些属于 M1 的兼容债务，不得带入新契约。

### 2.3 不能靠新增一个后端解决的缺口

| 缺口 | 当前约束 | 目标态必须补齐 |
|---|---|---|
| 会话生命周期 | `Runner` 只有 `Probe/Run`，没有 acquire、持久实例、pause/resume、lease | 新增 `SandboxService` 与 `Instance`，旧 `Runner` 走适配器 |
| 所有权与崩溃恢复 | 当前主要是单次调用内清理和 CLI cleanup | registry、lease epoch、fencing token、幂等键、startup/periodic reconcile |
| 预热领取 | auto 每次探测并启动一次性运行环境 | 节点级干净实例池、单实例原子领取、池耗尽显式行为 |
| 工作区语义 | 本地 bind mount 或 K8s PVC，模型不一致 | 会话级 workspace、CoW 基座、delta 传输、产物回收与配额 |
| 模板与快照 | 无不可变制品、兼容性描述、版本化恢复流程 | 模板 DSL、制品 manifest、签名、灰度、回滚、节点兼容指纹 |
| 快照后正确性 | 无 guest 内恢复屏障 | 时钟、RNG、身份、网络、连接池、缓存与请求 ID 的恢复钩子 |
| 网络与凭证 | 默认配置禁网，但只有 Docker 真正映射；process/native 继承宿主网络与完整环境，generic K8s 未消费 env/network | 三态网络策略、双栈默认拒绝、egress 代理、Secret Broker、按租约审计 |
| 分布式快路径 | 进程级 Manager 与单机 runner | 节点本地快路径、调度目录、异步元数据，不让中心数据库卡住每次操作 |
| SLO 口径 | `CommandResult.Duration` 是命令总耗时 | 领取、工作区就绪、恢复、guest ready、释放、清尾分别计量 |

### 2.4 对原笔记四处口径的修正

1. **“独立内核”不等于没有共享攻击面**：每个 microVM 有独立 guest kernel，但仍共享宿主 Linux/KVM、节点代理与 VMM 供应链；jailer、seccomp、cgroup、最小权限和补丁治理不可省略。
2. **“VMM 开销 <5 MiB”不能写成整沙箱内存**：该指标若采用，只能表示 VMM 自身开销，不含 guest 私有脏页、共享 page cache、rootfs、网络与缓存。
3. **“池内 10ms”不能掩盖工作区同步**：空环境领取、缓存工作区就绪、完整仓库传输是三个不同指标。
4. **“杀 VMM 即释放成功”不够严谨**：快速释放必须先 fence 新请求，并确认执行面已停止；磁盘、元数据、计费才可异步清尾。

## 3. 目标态验收口径

### 3.1 标准测量环境

M0 必须冻结一份 `benchmark-env.json`，至少包含：宿主 CPU 型号、NUMA、宿主内核、VMM 版本与 digest、guest kernel、模板内存、rootfs 大小、NVMe 型号、文件系统、网络 RTT、节点负载、cgroup 配置、并发数和预热状态。未标注这些条件的毫秒数字不进入发布说明。

首个生产节点等级建议收敛为：**x86_64 + KVM + cgroup v2 + 本地 NVMe + XFS/Btrfs reflink + 同一宿主内核/CPU 节点池**。ARM 与其他宿主组合另建兼容等级，不混用快照。

### 3.2 最终 SLO

下表是目标，不是当前实测。`c=1/50` 是单节点请求并发；所有端到端指标从 API 网关收请求计到指定就绪条件，不用节点内部片段代替。**除特别标注外，延迟目标使用第 3.4 节的 R1 节点和 T1 模板**。

| 指标 | 就绪定义与前提 | 最终目标 |
|---|---|---|
| `pool_acquire_empty` | 干净 microVM 已恢复；guest agent RPC 可用；空工作区；池有余量；同 AZ | p99 < 10ms，c=50 |
| `pool_acquire_workspace` | T1 + WS-D；节点已有 workspace 基座，增量 ≤4MiB，CoW 克隆和 guest 挂载均完成 | p99 < 50ms，c=50 |
| `restore_local` | L1 memfile/vmstate/rootfs 全命中；恢复钩子完成；执行 `true` 成功 | p50 < 60ms / p99 < 150ms，c=1；p99 < 300ms，c=50 |
| `restore_remote_cold` | T1；节点无 L1，L2 在同 AZ，热工作集 ≤128MiB；走热页预取/UFFD，guest ready 且 `true` 成功 | p99 < 500ms，c=1 |
| `pool_replenish` | T1；补货请求到新的干净实例进入 Ready，L1 命中，最多 10 个并发补货 | p99 < 1s，且在线实例 SLO 不回归 |
| `release_fast` | 新 exec 已被 fencing；VMM 退出已确认；容量记账已释放 | p99 < 50ms，c=50 |
| `template_build` | 冷启动、依赖安装、探针、快照、fsync、manifest 上传 | p95 ≤10min，不在在线关键路径 |
| `pool_hit_ratio` | 第 3.4 节固定到达轨迹、模板集合和容量配置 | >95%；空环境与 WS-D 分开报告 |
| 正确性 | 同模板批量克隆的身份、随机标识、网络与旧连接检查 | 10,000 次克隆无重复身份、无跨租约数据、无旧连接复用 |
| 长稳 | 混合领取/执行/暂停/释放、故障注入、缓存回收 | 7×24h 无无主 VMM、网络、卷、cgroup 泄漏 |

原笔记的本地恢复目标保留在 c=1；c=50 的 300ms 是新增的明确并发目标，不能拿 c=1 数据替代。M0 可以依据实测提出一次 ADR 修订，但进入 M3 后不得通过换口径“达标”。

### 3.3 容量口径

节点可运行数量按下式测量，而不是按 VMM 进程数估算：

```text
节点可用内存
  = 共享 memfile page cache 工作集
  + Σ(每实例私有脏页 + VMM/guest agent/网络开销)
  + rootfs/workspace 缓存
  + 节点代理与系统安全余量
```

每个模板必须发布 `shared_working_set`、`private_dirty_p50/p99`、`restore_private_growth_5min` 和实测密度。只有空载 VM 的“千实例”不算 Agent 工作负载容量。

### 3.4 性能目标的标准负载

仅有“10ms/150ms”还不足以验收。以下 R1/T0/T1/T2 是**建议的基准配置与发布目标**，不是当前机器或现有后端的实测结果。M0 可以依据真实硬件调整 R1，但必须通过 ADR 固定后重跑完整矩阵，不能每个里程碑换一套参考条件。

**R1 参考节点**

| 项目 | 基准要求 |
|---|---|
| 计算 | x86_64、32 个物理核、128GiB RAM、KVM；SMT/NUMA 策略固定并记录 |
| 存储 | 本地 NVMe；4KiB 随机读 p99 ≤200µs，顺序读 ≥3GiB/s；XFS 或 Btrfs，真实 reflink canary 通过 |
| 网络 | 节点到同 AZ L2 可用带宽 ≥10Gbps，RTT p99 ≤0.5ms；L3 只用于 L2 未命中场景 |
| 软件 | 宿主内核、CPU 模型/模板、Firecracker digest、guest kernel、文件系统和 cgroup 配置全部钉入 benchmark manifest |
| 测试边界 | 宿主非测试负载 <10%；c=50 只运行 T0/T1；节点内存水位 <75%，保留 ≥20% 安全余量，禁止 swap 掩盖容量不足 |

**标准模板与工作区**

| 负载 | Guest 规格 | rootfs | Ready 前热工作集 | 用途 |
|---|---|---|---|---|
| T0 | 1 vCPU / 512MiB | 512MiB | ≤32MiB | 轻量命令、密度上限 |
| **T1（默认）** | 2 vCPU / 2GiB | 2GiB | ≤128MiB | 默认 coding/test 模板，所有未另注 SLO 使用它 |
| T2 | 4 vCPU / 8GiB | 8GiB | ≤512MiB | 大构建模板，单列性能目标，不与 T1 混算 |

“热工作集”指模板在 quiesce 前的启动探针和语言运行时预热实际触碰、且恢复后 Ready 探针仍需要的页，不等于 guest 最大内存。工作区另分两种：`WS-D` 为已命中仓库基座 + 4MiB delta，`WS-F` 为 1GiB 完整仓库 hydration；前者进 50ms 目标，后者绝不计入 10ms 空环境领取。

**固定到达轨迹**

- 命中率测试：单节点平均 1 acquire/s，租约时长均值 30s，最多 5 个 T0/T1 模板 revision，峰值并发 50，持续 30min。
- 并发测试：c=1/10/20/50 同时进行 acquire/restore/release，补货保持开启；不能只测串行恢复后宣称支持 c=50。
- 冷缓存测试：主动清理测试实例自己的 L1；是否同时清宿主 page cache 必须单列，不能用 `echo 3 > drop_caches` 干扰同机其他负载。
- 每次运行至少 1,000 次有效样本；p99 同时给 bootstrap 置信区间，失败请求计入尾延迟，不得只统计成功请求。

### 3.5 可执行的性能发布门禁

下表补齐大模板、文件 API、checkpoint、吞吐和资源目标。它和第 3.2 节共同构成性能验收；**任一正确性门禁失败时，性能结果无效**。

| 类别 | 条件 | 发布目标 |
|---|---|---|
| T2 本地恢复 | L1 全命中，恢复钩子与 `true` 完成 | p50 <100ms / p99 <250ms，c=1 |
| T2 冷节点恢复 | 同 AZ L2 命中，热工作集 ≤512MiB | p99 <2s，c=1；不与 T1 的 500ms 混算 |
| rootfs reflink | T1，母版和 clone 都在本地 NVMe | p99 <10ms，c=1；p99 <25ms，c=50 |
| 后续 Exec 开销 | 已领取 T1，`Exec("true")`，无大输出 | 端到端 p99 <5ms，c=50；另记录 guest 内真实 exec 时间 |
| 文件 API | 同节点、已领取 T1 | 1MiB 读/写 p99 <50ms；64MiB 读/写 p99 <1s |
| WS-F 工作区 | 1GiB 仓库从同 AZ L2 拉取、解包并校验 | p99 <5s；同时报告有效吞吐和失败率 |
| Pause checkpoint | T1，待写脏数据 ≤256MiB，本地 NVMe | 应用屏障到 checkpoint 可恢复 p99 <1s |
| Resume checkpoint | 持久 checkpoint 已在 L1，新 epoch | p99 <500ms，c=1；恢复正确性门禁同时通过 |
| 补货 | T1，L1 命中，最多 10 个并发补货 | 每个新 Ready 实例 p99 <1s，且不挤爆在线实例 |
| 控制面爆发 | 10 acquire/s + 10 release/s，持续 60s，T1 | 对应路径 p99 仍达标，成功率 ≥99.9%，无重复 claim |
| 池命中率 | 第 3.4 节固定到达轨迹 | >95%；分别报告空环境和 WS-D，不合并掩盖工作区 miss |
| VMM 自身开销 | Ready 后稳定 5min，不含 guest RAM/page cache/rootfs | 每实例 VMM RSS 增量 p99 <5MiB |
| Guest agent 开销 | Ready 后稳定 5min | 每实例 RSS p99 <10MiB |
| T1 私有脏页 | restore + Ready + 空闲 5min，无业务负载 | p99 <128MiB；超过即停止承诺该密度 |
| 节点安全余量 | 所有性能测试期间 | 内存水位 <75%，安全余量 ≥20%，宿主 OOM=0 |
| 数据面正确性 | 全部性能运行 | 双重租约、跨租约数据、孤儿 VMM/卷/netns 均为 0 |

“成功率 ≥99.9%”不包括测试前明确拒绝的策略请求，但包括超时、UFFD 失败、重复 claim、恢复钩子失败和客户端重试后仍失败。任何错误预算消耗必须附原因分布。

### 3.6 四个核心指标的延迟预算

预算是给实现团队定位回归用的工程分配，**不是实测，也不要求各阶段简单串行**。允许并行，但最终端到端 SLO 不变；每个阶段超预算必须能在 trace 中定位。

| 路径 | 阶段预算（p99） | 合计与说明 |
|---|---|---|
| 空环境池领取 | Gateway 认证/幂等 1.5ms；调度与 RPC 2ms；Node 原子 claim 1.5ms；guest 绑租约/readiness 2ms；空 workspace 0.5ms；余量 2.5ms | **10ms**。不包含恢复快照、仓库同步和业务命令 |
| 本地恢复 | rootfs/netns 准备 25ms；VMM + vmstate 25ms；mmap/resume 15ms；guest 恢复钩子/readiness 55ms；首次 `true` 15ms；余量 15ms | **150ms**。rootfs clone 与 netns 可并行，不能把并行时间重复相加 |
| 冷节点远端恢复 | manifest/缓存计划 25ms；128MiB 热集传输 250ms；rootfs/VMM 50ms；resume/hooks 100ms；首次 `true` 25ms；余量 50ms | **500ms**。L2 同 AZ、≥10Gbps；L3 未命中另出报告，不暗用此目标 |
| 快速释放 | Gateway + lease fence 5ms；Node 停止新 exec 5ms；终止并等待 VMM 退出 25ms；容量释放与响应 5ms；余量 10ms | **50ms**。磁盘、审计、计费清尾异步，但必须最终完成 |

如果实测证明某一阶段长期超出预算，优先改实现或明确修订 ADR；不得把耗时移到一个未计时的“准备阶段”里让总数字看起来达标。

### 3.7 原理一：为什么有三条速度完全不同的路径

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

## 4. 目标架构

<figure>
<svg viewBox="0 0 1060 780" width="100%" role="img" aria-label="claude-go Agent Runtime 目标架构" style="font-family:-apple-system,BlinkMacSystemFont,'Segoe UI','Noto Sans CJK SC','PingFang SC','Microsoft YaHei',sans-serif">
  <defs>
    <marker id="runtimeArrow" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse"><path d="M0,0 L10,5 L0,10 z" fill="#64748b"/></marker>
    <linearGradient id="runtimeEntry" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#eff6ff"/><stop offset="1" stop-color="#dbeafe"/></linearGradient>
    <linearGradient id="runtimeControl" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#f5f3ff"/><stop offset="1" stop-color="#ede9fe"/></linearGradient>
    <linearGradient id="runtimeExec" x1="0" y1="0" x2="1" y2="0"><stop offset="0" stop-color="#ecfdf5"/><stop offset="1" stop-color="#d1fae5"/></linearGradient>
  </defs>
  <rect x="20" y="40" width="800" height="175" rx="12" fill="url(#runtimeEntry)" stroke="#93c5fd"/>
  <text x="36" y="64" font-size="14" font-weight="700" fill="#1e3a8a">会话入口 / Access</text>
  <rect x="20" y="230" width="800" height="160" rx="12" fill="url(#runtimeControl)" stroke="#c4b5fd"/>
  <text x="36" y="254" font-size="14" font-weight="700" fill="#4c1d95">控制面 / Control</text>
  <rect x="20" y="405" width="800" height="350" rx="12" fill="url(#runtimeExec)" stroke="#6ee7b7"/>
  <text x="36" y="429" font-size="14" font-weight="700" fill="#064e3b">节点执行面与制品供给 / Data plane</text>

  <rect x="320" y="78" width="240" height="48" rx="8" fill="#dbeafe" stroke="#2563eb" stroke-width="2"/>
  <text x="440" y="98" text-anchor="middle" font-size="14" font-weight="700" fill="#1e3a8a">claude-go Agent / Team</text>
  <text x="440" y="116" text-anchor="middle" font-size="11.5" fill="#1e3a8a">现有调用入口</text>
  <rect x="320" y="150" width="240" height="52" rx="8" fill="#ede9fe" stroke="#7c3aed" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="440" y="171" text-anchor="middle" font-size="14" font-weight="700" fill="#4c1d95">Sandbox Service</text>
  <text x="440" y="190" text-anchor="middle" font-size="11.5" fill="#4c1d95">Acquire · Exec · Files · Release</text>
  <rect x="40" y="150" width="220" height="52" rx="8" fill="#f3f4f6" stroke="#6b7280" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="150" y="171" text-anchor="middle" font-size="13.5" font-weight="700" fill="#374151">Legacy Runner Adapter</text>
  <text x="150" y="190" text-anchor="middle" font-size="11" fill="#374151">规划适配器 / 现有四类后端</text>

  <rect x="320" y="270" width="240" height="48" rx="8" fill="#dbeafe" stroke="#2563eb" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="440" y="290" text-anchor="middle" font-size="14" font-weight="700" fill="#1e3a8a">Runtime API Gateway</text>
  <text x="440" y="308" text-anchor="middle" font-size="11.5" fill="#1e3a8a">认证 · 幂等 · 配额</text>
  <rect x="320" y="334" width="240" height="44" rx="8" fill="#ede9fe" stroke="#7c3aed" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="440" y="352" text-anchor="middle" font-size="13.5" font-weight="700" fill="#4c1d95">Scheduler + Pool Directory</text>
  <text x="440" y="369" text-anchor="middle" font-size="11" fill="#4c1d95">Redis 临时索引 · 非最终账本</text>
  <rect x="600" y="270" width="200" height="48" rx="8" fill="#e0f2fe" stroke="#0284c7" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="700" y="290" text-anchor="middle" font-size="13.5" font-weight="700" fill="#075985">Metadata DB + Audit</text>
  <text x="700" y="308" text-anchor="middle" font-size="11" fill="#075985">异步落账 · 对账</text>

  <rect x="320" y="442" width="240" height="48" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="440" y="462" text-anchor="middle" font-size="14" font-weight="700" fill="#064e3b">Node Agent</text>
  <text x="440" y="480" text-anchor="middle" font-size="11.5" fill="#064e3b">本地所有权 · 容量 · 预热池</text>
  <rect x="320" y="518" width="240" height="48" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="440" y="538" text-anchor="middle" font-size="14" font-weight="700" fill="#064e3b">Restore Engine</text>
  <text x="440" y="556" text-anchor="middle" font-size="11.5" fill="#064e3b">File mmap / UFFD handler</text>
  <rect x="320" y="594" width="240" height="52" rx="8" fill="#d1fae5" stroke="#059669" stroke-width="2.5" stroke-dasharray="6 4"/>
  <text x="440" y="615" text-anchor="middle" font-size="14" font-weight="700" fill="#064e3b">Jailed VMM + KVM</text>
  <text x="440" y="634" text-anchor="middle" font-size="11.5" fill="#064e3b">guest agent · 独立 guest kernel</text>

  <rect x="40" y="442" width="220" height="44" rx="8" fill="#fef3c7" stroke="#d97706" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="150" y="460" text-anchor="middle" font-size="13.5" font-weight="700" fill="#78350f">Template Builder</text>
  <text x="150" y="477" text-anchor="middle" font-size="11" fill="#78350f">依赖 · 探针 · 快照钩子</text>
  <rect x="40" y="518" width="220" height="48" rx="8" fill="#e0f2fe" stroke="#0284c7" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="150" y="537" text-anchor="middle" font-size="12.5" font-weight="700" fill="#075985">Immutable Artifact Store</text>
  <text x="150" y="555" text-anchor="middle" font-size="10.5" fill="#075985">manifest · vmstate · memfile · rootfs</text>
  <rect x="40" y="594" width="220" height="52" rx="8" fill="#e0f2fe" stroke="#0284c7" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="150" y="614" text-anchor="middle" font-size="13" font-weight="700" fill="#075985">L1 NVMe + L2 AZ Cache</text>
  <text x="150" y="633" text-anchor="middle" font-size="11" fill="#075985">内容寻址 · 引用计数 · LRU</text>
  <rect x="600" y="594" width="200" height="52" rx="8" fill="#e0f2fe" stroke="#0284c7" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="700" y="614" text-anchor="middle" font-size="12.5" font-weight="700" fill="#075985">Workspace / Artifacts</text>
  <text x="700" y="633" text-anchor="middle" font-size="11" fill="#075985">CoW 基座 · delta · 产物</text>
  <rect x="600" y="682" width="200" height="52" rx="8" fill="#ffe4e6" stroke="#e11d48" stroke-width="2" stroke-dasharray="6 4"/>
  <text x="700" y="701" text-anchor="middle" font-size="12.5" font-weight="700" fill="#881337">Egress + Secret Broker</text>
  <text x="700" y="720" text-anchor="middle" font-size="11" fill="#881337">默认拒绝 · 短期授权</text>

  <g fill="none" stroke="#64748b" stroke-width="1.7" marker-end="url(#runtimeArrow)">
    <path d="M440 126 V150"/><path d="M320 176 H260"/>
    <path d="M440 202 V270"/><path d="M440 318 V334"/><path d="M440 378 V442"/>
    <path d="M440 490 V518"/><path d="M440 566 V594"/>
    <path d="M150 486 V518"/><path d="M150 566 V594"/>
    <path d="M260 620 H294 V542 H320"/>
    <path d="M600 620 H560"/><path d="M560 646 H580 V708 H600"/>
  </g>
  <g fill="none" stroke="#0284c7" stroke-width="1.5" stroke-dasharray="5 4" marker-end="url(#runtimeArrow)">
    <path d="M560 294 H600"/><path d="M560 454 H580 V318 H600"/>
  </g>

  <rect x="850" y="40" width="190" height="715" rx="12" fill="#f8fafc" stroke="#94a3b8"/>
  <text x="870" y="70" font-size="14" font-weight="700" fill="#334155">图例与不变量</text>
  <rect x="870" y="92" width="28" height="18" rx="4" fill="#dbeafe" stroke="#2563eb" stroke-width="2"/>
  <text x="910" y="106" font-size="11.5" fill="#334155">实线：现有入口</text>
  <rect x="870" y="124" width="28" height="18" rx="4" fill="#ede9fe" stroke="#7c3aed" stroke-width="2" stroke-dasharray="5 3"/>
  <text x="910" y="138" font-size="11.5" fill="#334155">彩色虚线：规划</text>
  <rect x="870" y="156" width="28" height="18" rx="4" fill="#f3f4f6" stroke="#6b7280" stroke-dasharray="5 3"/>
  <text x="910" y="170" font-size="11.5" fill="#334155">灰色：兼容边界</text>
  <text x="870" y="210" font-size="12" font-weight="700" fill="#475569">语义配色</text>
  <circle cx="880" cy="234" r="6" fill="#7c3aed"/><text x="896" y="238" font-size="11.5" fill="#475569">编排 / 调度</text>
  <circle cx="880" cy="260" r="6" fill="#059669"/><text x="896" y="264" font-size="11.5" fill="#475569">执行 / 运行时</text>
  <circle cx="880" cy="286" r="6" fill="#0284c7"/><text x="896" y="290" font-size="11.5" fill="#475569">数据 / 存储</text>
  <circle cx="880" cy="312" r="6" fill="#d97706"/><text x="896" y="316" font-size="11.5" fill="#475569">模板 / 构建</text>
  <circle cx="880" cy="338" r="6" fill="#e11d48"/><text x="896" y="342" font-size="11.5" fill="#475569">安全 / 门禁</text>
  <line x1="870" y1="370" x2="1020" y2="370" stroke="#cbd5e1"/>
  <text x="870" y="398" font-size="12" font-weight="700" fill="#475569">热路径约束</text>
  <text x="870" y="426" font-size="11.5" fill="#475569">① Node Agent 是本地</text>
  <text x="882" y="445" font-size="11.5" fill="#475569">slot / lease 单写者</text>
  <text x="870" y="477" font-size="11.5" fill="#475569">② Redis 仅作可重建</text>
  <text x="882" y="496" font-size="11.5" fill="#475569">临时池目录</text>
  <text x="870" y="528" font-size="11.5" fill="#475569">③ MySQL 与审计异步</text>
  <text x="882" y="547" font-size="11.5" fill="#475569">不卡领取/释放</text>
  <text x="870" y="579" font-size="11.5" fill="#475569">④ Ready 只放干净实例</text>
  <text x="882" y="598" font-size="11.5" fill="#475569">用后销毁，不洗白复用</text>
  <text x="870" y="630" font-size="11.5" fill="#475569">⑤ K8s 不管毫秒级</text>
  <text x="882" y="649" font-size="11.5" fill="#475569">claim / exec / release</text>
  <text x="870" y="694" font-size="11" fill="#64748b">蓝色虚线箭头：异步事件</text>
  <text x="870" y="714" font-size="11" fill="#64748b">灰色实线箭头：同步调用</text>
</svg>
<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 4：目标态控制与执行链路。唯一实线节点是现有 Agent/Team 入口；灰色虚线是规划适配器与现有后端的兼容边界，其余彩色虚线均为待建设组件。关键决策是 Node Agent 成为本地资源与租约的权威，中心数据库不进入毫秒级快路径。</figcaption>
</figure>

### 4.1 三条平面，三种一致性要求

| 平面 | 组件 | 一致性要求 | 不在快路径做什么 |
|---|---|---|---|
| 会话 API 面 | Sandbox Service、Gateway、SDK | 同一幂等键最终指向同一租约；每次操作校验 epoch | 不扫描全量节点，不同步写大对象存储 |
| 节点执行面 | Node Agent、VMM、restore、workspace、pool | 节点是本地 slot 与 lease 的单写者；旧 epoch 必须失败 | 不访问 K8s API，不等待中心 MySQL 事务 |
| 元数据与治理面 | MySQL、审计、模板仓库、配额、Dashboard | 异步可追平、可重放、可对账 | 不阻塞 pool claim、exec 返回和 release fast path |

Redis 只保存可重建的 slot/claim 目录，不保存 GB 级快照，也不是最终所有权来源。Node Agent 的 slot generation 与一次性 claim token 用于拒绝 Redis 故障切换后出现的重复或过期领取。MySQL 保存模板、租户策略、持久 checkpoint、审计和异步生命周期记录。

## 5. 先扩展 claude-go：统一会话沙箱契约

### 5.1 兼容策略

现有 `Runner` 不直接增加六七个生命周期方法，否则所有后端会同时断裂。新增两层：

```go
// 面向 Agent/Team 的会话门面。
type SandboxService interface {
    Acquire(ctx context.Context, spec AcquireSpec) (Instance, error)
    Get(ctx context.Context, id string, lease Lease) (Instance, error)
    Release(ctx context.Context, id string, lease Lease) error
}

// 同一租约内可重复执行；文件与工作区属于实例，不属于单次命令。
type Instance interface {
    ID() string
    Exec(ctx context.Context, spec CommandSpec) (*CommandResult, error)
    ReadFile(ctx context.Context, path string, w io.Writer) error
    WriteFile(ctx context.Context, path string, r io.Reader) error
    Pause(ctx context.Context) (CheckpointRef, error)
    Release(ctx context.Context) error
}

// microVM、remote、legacy 各自实现驱动；不支持的能力必须显式返回。
type Driver interface {
    Name() string
    Probe(ctx context.Context) ProbeResult
    Capabilities(ctx context.Context) Capabilities
    Create(ctx context.Context, spec CreateSpec) (Instance, error)
    Restore(ctx context.Context, spec RestoreSpec) (Instance, error)
    Resume(ctx context.Context, ref CheckpointRef) (Instance, error)
    Inspect(ctx context.Context, id string) (InstanceStatus, error)
}
```

`Capabilities` 至少声明：会话复用、暂停/恢复、快照、预热池、远端执行、工作区传输、文件 API、网络策略、隔离等级和各资源限制。选择器先按硬要求过滤，再按延迟/本地性/成本打分；不允许“Probe OK”被误当成“所有能力都具备”。

### 5.2 旧后端如何接入

- `LegacyRunnerDriver` 复用当前 `Manager` 和 `Runner`。
- `Acquire` 返回一个逻辑实例；`Exec` 可继续一次性执行，工作区由既有 mount/PVC 维持。
- 不支持 pause、warm pool 或持久 guest 状态时返回 `sandbox_capability_missing`。
- `process-unsafe` 只能由人工显式策略选择；不得用于不可信任务或 team 自动验证。
- 新 `Manager` 改为注册表驱动，probe 增加 TTL 和失败刷新，避免当前进程内永久缓存掩盖运行时恢复。
- `CommandResult` 保留现有失败分类，并增加 `sandbox_pool_exhausted`、`sandbox_snapshot_incompatible`、`sandbox_restore_hook_failed`、`sandbox_lease_fenced`、`sandbox_workspace_stale`、`sandbox_interrupted_by_restart`。

### 5.3 对外 API 与幂等

| 操作 | 语义 | 必须携带 |
|---|---|---|
| `POST /v1/sandboxes` | acquire/create；返回 sandbox、lease epoch、expires_at、能力 | Idempotency-Key、tenant、template、workspace、policy |
| `POST /v1/sandboxes/{id}/exec` | 在同一实例执行；流式输出并受 OutputLimiter 保护 | lease epoch、request_id、超时/输出限额 |
| `GET/PUT /v1/sandboxes/{id}/files/*` | 受限路径文件读写；大文件走分块/内容寻址 | lease epoch、路径策略、大小/digest |
| `POST /v1/sandboxes/{id}/pause` | 应用屏障后 checkpoint；暂停期间旧 lease 失效 | lease epoch、checkpoint 策略 |
| `POST /v1/sandboxes/{id}/resume` | 从兼容 checkpoint 恢复并生成新 epoch | checkpoint ref、目标节点等级、幂等键 |
| `DELETE /v1/sandboxes/{id}` | 幂等释放；快速返回后异步清尾 | lease epoch、释放原因 |

每次状态变更递增 epoch。gateway、scheduler、Node Agent 和 guest agent 都拒绝旧 epoch；仅检查 sandbox ID 不足以防止网络重试和控制器重启后的重复操作。

## 6. 生命周期与节点所有权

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

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 5：实例状态机。Ready 是未承载租户的干净池实例；Released 只表示执行面已停止，Collected 才表示清尾完成。Running 实例不会回到 Ready，从机制上阻断跨租户复用。</figcaption>
</figure>

### 6.1 节点本地快路径

Node Agent 预先维护：

- 资源**记账额度**：CPU、内存安全余量、磁盘、每模板池水位；不是提前把所有 guest 内存 touch 进 RAM。
- 可并行准备的 netns/tap、vsock CID、cgroup、jail 目录和 rootfs reflink。
- 每模板 `Restoring/Ready/Leased` slot 表，所有 slot 带 generation。
- 本地 TTL、lease 看门狗、UFFD handler 看门狗和 VMM 退出状态。
- 节点启动时的反向发现：VMM 进程、jail、tap/netns、卷、cgroup、UFFD socket 都带 sandbox ID。

`Acquire` 的池命中路径：

```text
Gateway 校验幂等/配额
  → Scheduler 从临时目录选择候选 slot
  → Node Agent 校验 slot generation + 一次性 token
  → Ready→Leased、绑定 tenant/epoch、挂接已缓存 workspace
  → guest 会话屏障与 readiness RPC
  → 返回；元数据异步落账
```

请求丢失时，reservation 超时回池；Node Agent 同时按幂等键保留已提交 claim 的去重信息。节点重启后，旧 VMM 不再接受新租约；未确认状态的实例按 `interrupted_by_restart` 回收，而不是猜测其仍健康。

### 6.2 过载与降级

- 池耗尽时进入有界队列，返回明确 `queue_position/deadline`，或返回 `sandbox_pool_exhausted + Retry-After`。
- 可同步走 `restore_local`，但响应必须标 `acquire_path=restore`，不能伪装成 pool hit。
- 只有策略明确允许时才可跨 runtime 降级，并发出 `sandbox_degraded`；不可信任务绝不降级到 process/native/docker。
- 补货有每节点并发上限、内存高水位和模板抢占保护，避免补货本身挤垮在线实例。

## 7. 模板、快照与恢复引擎

### 7.1 模板不是三个文件，而是兼容制品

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

### 7.2 本地 File/mmap 是基线快路径

- memfile 不可变，以 `MAP_PRIVATE` 映射；未访问页由宿主按需读入。
- 同节点同 revision 的未修改页可共享 page cache；guest 写入进入私有匿名 CoW 页。
- 恢复期间不得改写共享 memfile；所有内容以 digest 寻址并只读打开。
- vmstate 恢复、rootfs clone、netns/tap 准备并行执行；`resume` 后必须经过 restore hook 和 guest readiness 才算 Ready。
- 热页列表用于补货时预取，不把完整 memfile 预读当成默认行为。

rootfs 采用 `FICLONE`/reflink。节点 probe 必须真实创建并校验 clone；不支持 reflink 的文件系统不能进入标准节点等级。禁止在快路径静默退化为全量复制。

### 7.3 UFFD 是远端缓存路径，不是本地性能装饰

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

### 7.4 恢复正确性屏障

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

### 8.1 rootfs 与 workspace 分离

- **rootfs**：模板所有、不可变、可跨实例共享 reflink 母版。
- **workspace**：租约所有、可写、带 quota 和 generation；不得从一个租约直接挂到另一个租约。
- **cache**：按语言/项目/信任域隔离，内容寻址、TTL、quota；凭证不得进入 cache。
- **artifact**：显式收集 diff、日志、测试结果和用户声明产物，按保留策略存储。

目标默认使用每会话 CoW workspace volume + guest 文件 API。对可信本地单租户场景可提供 virtiofs/共享目录优化，但它是独立 capability，不能成为不可信 microVM 的默认宿主文件直通。

### 8.2 工作区快速就绪

1. 节点缓存常用仓库基座，按 `repo_digest + toolchain + trust_domain` 隔离。
2. 领取时 reflink/CoW 克隆基座，只应用任务 delta。
3. 未提交文件、忽略文件、子模块、LFS、文件模式和 symlink 由确定性的打包契约处理。
4. `workspace_ready` 必须等挂载和校验完成；大仓库全量传输另计 `workspace_hydration`，不混入 10ms 空环境指标。
5. 执行结束后按声明收集 diff/artifacts；失败时保留现场由策略决定，不把失败容器默认变成长期磁盘泄漏。

### 8.3 Exec 与文件安全

- 所有 exec 带 `request_id`；同租约重试可去重，跨 epoch 一律拒绝。
- stdout/stderr 从 guest agent 流式回传，宿主继续复用 OutputLimiter；远端代理不得先完整缓冲。
- 文件路径在 guest 内按 canonical root 校验，防 `../`、绝对根逃逸和 symlink 逃逸；宿主侧再做一层校验。
- 默认 env allowlist，而不是继承宿主环境；模型 provider、飞书、SSH、云凭证不进入 guest。
- 超时、OOM、PIDs、输出、磁盘、网络拒绝和恢复失败保持结构化 FailureKind，供 Agent 修复而不是盲目重试。

## 9. 网络、凭证与隔离基线

### 9.1 VMM 与节点加固

- VMM 以独立 UID、jail、mount/pid/net namespace、cgroup、seccomp-bpf 运行，禁 new privileges，文件描述符最小化。
- Node Agent 的特权操作收敛到窄接口；API 解析、租户输入和调度逻辑不直接获得无约束 root shell。
- `/dev/kvm`、`/dev/userfaultfd`、TAP 和卷操作按最小权限授权；不向 guest 暴露宿主 socket。
- guest 内是否拥有 `NET_ADMIN` 只影响 guest 网络；宿主 tap、netns、NAT、防火墙始终由 Node Agent 控制。
- 所有运行时二进制、guest kernel、模板和 hook 都有签名、SBOM、版本和回滚记录。

### 9.2 默认拒绝的网络与凭证代理

- IPv4/IPv6 双栈默认拒绝，不仅靠“禁用 IPv6”堵漏。
- 默认阻断 metadata、link-local、宿主管理面、未授权 RFC1918/集群服务和直接 DNS。
- 需要出网时，流量只能到 per-tenant egress proxy；DNS 解析、CONNECT/SNI/HTTP 审计与目的策略保持一致。
- Secret Broker 按 tenant、task、domain、方法和时效签发/代用短期凭证；guest 最多持有无法直接访问上游的租约 token。
- 快照构建和 checkpoint 前不得包含真实凭证；恢复后由 broker 重新授权，旧租约 token 不可重放。
- 依赖下载与测试分阶段：dependency-sync 可访问包代理，build/test 默认无网并复用受控 cache。

## 10. 可观测性与基准体系

### 10.1 必须拆分的指标

| 阶段 | 指标示例 |
|---|---|
| API/调度 | `sandbox_acquire_duration_ms{path=pool|restore}`、幂等命中、排队、调度拒绝原因 |
| 恢复 | VMM spawn、rootfs clone、vmstate load、resume、restore hook、guest ready 各阶段耗时 |
| 池 | Ready/Leased 数、hit ratio、补货并发、pool miss reason、缩容丢弃、每模板水位 |
| 内存/缓存 | shared working set、private dirty pages、page cache/L1/L2 hit、UFFD fault rate/RTT/超时 |
| 执行 | 现有 run/duration/exit/failure 指标，增加 workspace bytes、artifact bytes、guest RPC 耗时 |
| 释放 | fence、VMM exit、capacity release、async cleanup 各阶段耗时与失败 |
| 可靠性 | stale lease、orphan VMM/netns/volume/cgroup、reconcile 差异、重复 claim 拒绝 |
| 安全 | network deny、secret broker deny、path deny、旧 epoch 拒绝、模板兼容失败 |

一次 `trace_id` 贯穿 Gateway → Scheduler → Node Agent → VMM → guest agent。高基数 sandbox ID 进 trace/日志，不直接作为 Prometheus 无界 label。

### 10.2 性能矩阵

每个模板至少覆盖：

- 并发：1、10、20、50；补货与领取同时进行。
- 缓存：L1 热、L1 冷/L2 热、L3 冷；page cache 冷/热分别记录。
- 模板：第 3.4 节 T0/T1/T2 及其热工作集，不再用“512MiB 模板”代替真实工作集描述。
- 工作区：空、WS-D（命中基座 + 4MiB delta）、WS-F（1GiB 完整 hydration）。
- 后端：本地 File、UFFD；不得只报告最优后端。
- 操作：acquire、首次 exec、后续 exec、pause/resume、release、cleanup。
- 故障：对象存储慢、UFFD handler 退出、Redis 切换、Node Agent 重启、VMM 异常退出。

报告 p50/p95/p99、失败率和资源曲线；每项至少 1,000 个有效样本并给 p99 置信区间。对外 SLO 必须引用固定 benchmark revision，按第 3.2/3.5 节判定；L3 冷缓存和 T2 单列，不得只报告最优后端或 T1 热缓存结果。任何“更快”都要给同环境对照。

## 11. 从目标态反向推导的里程碑

<figure>

```mermaid
flowchart TB
  M0["M0 基线与原型门禁<br/>契约 · 节点等级 · 本地恢复实测"]:::orchP
  M1["M1 claude-go 会话化与生命周期<br/>旧后端兼容 · registry · lease"]:::entryP
  M2["M2 单节点 microVM 闭环<br/>模板 · 恢复 · workspace · 安全"]:::execP
  M3["M3 干净预热池与毫秒领取<br/>原子 claim · 补货 · 过载"]:::execP
  M4["M4 分布式控制面与冷节点恢复<br/>幂等 · fencing · L2/L3"]:::orchP
  M5["M5 UFFD 与密度优化<br/>热页 · 工作集 · 并发调优"]:::learnP
  M6["M6 生产门禁<br/>HA · 红队 · 混沌 · 长稳 · 灰度"]:::gateP

  M0 --> M1
  M0 --> M2
  M1 --> M3
  M2 --> M3
  M3 --> M4
  M4 --> M5
  M5 --> M6

  classDef entryP fill:#dbeafe,stroke:#2563eb,stroke-width:2px,color:#1e3a8a,stroke-dasharray:5 3
  classDef orchP fill:#ede9fe,stroke:#7c3aed,stroke-width:2px,color:#4c1d95,stroke-dasharray:5 3
  classDef execP fill:#d1fae5,stroke:#059669,stroke-width:2px,color:#064e3b,stroke-dasharray:5 3
  classDef learnP fill:#fef3c7,stroke:#d97706,stroke-width:2px,color:#78350f,stroke-dasharray:5 3
  classDef gateP fill:#ffe4e6,stroke:#e11d48,stroke-width:2px,color:#881337,stroke-dasharray:5 3
```

<figcaption style="font-size:12px;color:#64748b;margin-top:6px">图 6：目标态倒排路线。M1 与 M2 可在 M0 契约冻结后并行，但预热池必须等会话所有权和单节点恢复都正确后再做；UFFD 优化不能倒插到本地恢复基线之前。</figcaption>
</figure>

### M0 — 基线、ADR 与可证伪原型

**交付**

- 冻结 API 草案、SLO 测量定义、威胁模型、R1 参考节点、T0/T1/T2 标准模板、WS-D/WS-F 工作区和 benchmark 环境。
- 建立当前 process/native/docker/K8s 的延迟、资源与失败基线。
- 钉住一个 Firecracker 版本，跑通 full snapshot → File backend restore → guest RPC。
- 验证 reflink rootfs、10/100 个同模板克隆、网络隔离、VMGenID/时钟/用户态身份钩子。
- 制作最小 UFFD spike，但不以它替代 File 基线。

**退出门禁**

- 本地恢复有 c=1 实测分布，且能看到各阶段成本。
- 批量克隆无重复网络身份、无旧连接、无用户态固定 ID；失败可被看门狗回收。
- 明确快照兼容矩阵；若标准硬件上无法接近 SLO，先修订架构/目标，不进入大规模开发。

### M1 — claude-go 会话化、所有权与现有后端补齐

**交付**

- 新增 SandboxService、Instance、Driver、Capabilities 和 LegacyRunnerDriver；AcquireSpec 承接 ToolContext 的 Session/Owner/Team/Role。
- team build/test/E2E 首批迁到会话门面；通用 Bash 从固定 `RunProcessGuarded` 改为按策略选择，command hook 按风险显式选择，保留一次性兼容入口。
- SQLite/事务型 registry、lease epoch、幂等键、startup/periodic reconcile。
- env scrub、路径策略、三态网络策略、凭证 capability、工作区 generation 和失败分类扩展。
- 现有 Shell 与文件工具按 profile 接入同一策略，不只保护 build/test；worker `k8s-job` 复用会话身份与审计，但继续作为独立 Agent 放置平面。
- 修补 generic K8s 的 Cwd/Env/NetworkDisabled/PIDs 语义，接通已注册但未发出的 setup/cleanup 指标；真实 cgroup、Docker daemon 和 K8s 集群分别验收。

**退出门禁**

- 旧后端 contract tests 全通过，现有 team 流程无行为回归。
- kill -9、进程重启、重复 acquire/release/exec 均无重复所有权和孤儿资源。
- 不支持的能力显式报错；没有“测试存在但生产路径仍裸跑”的暗通道。

### M2 — 单节点 microVM 生产形状闭环

**交付**

- Node Agent、Jailed VMM Driver、guest agent、模板构建 v1、不可变 manifest。
- 本地 File/mmap 恢复、rootfs reflink、netns/tap/vsock、cgroup 与看门狗。
- CoW workspace、Exec/Files/Artifacts、默认禁网、egress/Secret Broker 最小闭环。
- 两段式释放和本地资源反向发现。

**退出门禁**

- 一个真实 claude-go coding/team 任务全在 microVM 内完成，文件与产物一致。
- T1 `restore_local` 达到 c=1 的 p50/p99 目标，`release_fast`、rootfs reflink、后续 Exec 和 VMM/guest-agent 开销达到第 3.2/3.5 节门禁；T2 给出独立基线。未达标不得靠预热池隐藏。
- 恶意仓库无法读取宿主凭证、访问默认禁止网络或挂载其他租约工作区。
- 宿主内核/VMM/模板不兼容时在创建前失败，原因明确。

### M3 — 干净预热池与毫秒领取

**交付**

- 每节点/每模板 min/max 水位、预测补货、容量高水位、池缩容。
- slot generation、一次性 claim token、幂等领取、有界排队和显式 pool miss。
- workspace 基座池与空环境池分开计量。

**退出门禁**

- `pool_acquire_empty`、`pool_acquire_workspace` 分别在约定负载下达标；固定到达轨迹命中率 >95%，10+10 ops/s 爆发测试成功率 ≥99.9%。
- c=50 下无重复 slot、无跨租约复用；补货不挤垮在线执行。
- 池耗尽、恢复路径和任何允许的策略降级都在结果与指标中可见。

### M4 — 分布式控制面与冷节点恢复

**交付**

- Gateway、无状态调度实例、Redis 临时目录、MySQL 异步元数据与对账。
- 节点心跳、容量视图、claim-time 索引、故障切换和租约 fencing。
- L1/L2/L3 内容寻址缓存、签名验证、引用计数/LRU、完整快照预取。
- 持久 checkpoint 的跨节点恢复；节点丢失后的任务重试语义。

**退出门禁**

- Scheduler/Gateway/Redis/Node Agent 故障注入下无双重活跃租约。
- 中心 MySQL 短暂不可用不影响已建立实例的 exec 和 release fast path，审计可追平。
- T1 `restore_remote_cold` p99 <500ms、WS-F 1GiB hydration p99 <5s；节点丢失不会把旧实例误报为可继续执行。

### M5 — UFFD、热页与密度优化

**交付**

- 生产级 page-fault handler、chunk cache、热页画像、预取与故障看门狗。
- 工作集/私有脏页观测、池水位成本模型、NUMA/IO/并发调优。
- c=50 恢复与长跑容量优化。

**退出门禁**

- UFFD 相对“先下载完整/热工作集再 File restore”有明确净收益，否则不启用。
- handler 崩溃、远端超时、数据损坏均有有界失败，不出现无限等待 VMM。
- c=50 SLO、T2 本地/远端恢复、私有脏页、内存安全余量和缓存命中目标同时满足，不能用延迟换泄漏或用共享率换错误数据。

### M6 — 生产上线门禁

**交付**

- 安全红队、供应链验证、混沌测试、7×24h 长稳、运维手册和 Dashboard。
- 按租户/模板灰度、回滚开关、容量预案、SLO 告警与审计保留策略。

**退出门禁**

- 第 12 节验收矩阵全部通过；性能、故障和安全证据可复现。
- 回滚不会遗留运行中的无主 microVM、旧网络规则或不可识别卷。
- 发布后连续观察窗口内无双重租约、跨租户数据、孤儿资源和口径缺失的 SLO 回退。

### 11.1 与原 W1–W9 的对应

| 原工作流 | 主要落点 |
|---|---|
| W1 隔离运行时 | M0、M2、M6 |
| W2 模板构建 | M0、M2；持续版本化 |
| W3 快照与恢复 | M0/M2 本地 File，M4 远端缓存，M5 UFFD |
| W4 节点代理 | M2 单机闭环，M3 池化，M4 分布式 |
| W5 控制面 | M1 所有权契约，M4 多节点控制面 |
| W6 池化供给 | M3；M5 做成本优化 |
| W7 释放回收 | M1 registry/reaper，M2 microVM 两段释放，M6 长稳 |
| W8 网络安全 | M1 策略统一，M2 最小闭环，M6 红队 |
| W9 观测与基准 | M0 开始并贯穿所有退出门禁 |
| 新增：会话与 workspace | M1 契约，M2 microVM 实现，M3 快速就绪 |

## 12. 验收矩阵

| 类别 | 必测场景 | 通过标准 |
|---|---|---|
| 契约 | 所有 Driver 的 capability 与不支持操作 | 无静默降级；错误分类稳定；旧 Runner 兼容 |
| 幂等 | acquire/exec/files/pause/release 重试、超时后重试 | 同幂等键不重复创建/执行；旧 epoch 全拒绝 |
| 快照正确性 | 10,000 克隆，随机数、boot identity、hostname、token、网络、时间 | 无固定身份冲突，无旧凭证/连接，时钟符合策略 |
| 文件系统 | reflink、稀疏 memfile、workspace delta、symlink、quota | 无母版改写、无路径逃逸、无跨租约挂载 |
| 资源 | OOM、fork/PIDs、CPU、无限输出、磁盘写满 | 只影响对应实例，主进程/节点稳定，FailureKind 正确 |
| 网络/凭证 | 直连、DNS 绕过、IPv6、metadata、内网、代理凭证重放 | 默认全拒绝；允许项可审计；旧 token 无效 |
| 故障 | VMM/UFFD/Node Agent/Gateway/Scheduler/Redis/存储故障 | 有界失败、可 reconcile、无孤儿和双主 |
| 性能 | 第 10.2 节完整矩阵 | 达到第 3.2/3.5 节对应条件；至少 1,000 样本，不用空载、T1 或单一片段代替 T2/冷缓存 |
| 长稳 | 7×24h 混合负载与缓存回收 | 资源回到基线，无持续增长，审计可追平 |
| 安全 | 恶意仓库、prompt injection、guest 逃逸、VMM 供应链 | 无跨边界读取/写入；高危事件销毁并告警 |

任何“性能通过但 correctness/故障项跳过”的结果都不算里程碑完成。

## 13. 灰度、回滚与兼容策略

1. 新功能独立开关：`sandbox.remote.enabled`、`sandbox.microvm.enabled`、`sandbox.pool.enabled`、`sandbox.uffd.enabled`、`sandbox.workspace.mode`。
2. 先只路由可信内部、幂等测试任务；任意有副作用命令不做双跑。若需 shadow，只能在隔离的相同 workspace 快照中执行并丢弃结果。
3. 按 `tenant + template revision + node class` 灰度；模板本身可回滚到上一 immutable revision。
4. microVM 故障只允许回退到满足同一隔离要求的 runtime；默认显式失败，不回退 process/native/docker。
5. 回滚新路由时停止新领取、排空或释放已有租约、清空干净池、回收网络与卷；保留日志、manifest 和审计。
6. 旧 K8s Job 与本地 Docker/native 不因平台上线立即删除，避免失去开发环境和灾难回退能力。

## 14. 关键风险与决策门

| 风险 | 后果 | 规划内防线 / 决策 |
|---|---|---|
| 快照软硬件兼容过窄 | 节点升级后大面积不可恢复 | 节点等级 pinning、模板重建、升级前 canary；M0 冻结矩阵 |
| 恢复后用户态状态复制 | 重复 token/ID、旧连接重放、数据串租约 | 恢复屏障、批量克隆测试；任一失败不得 Ready |
| UFFD handler 故障 | vCPU/VMM 无限等待 | 每实例看门狗、超时销毁、File 回退；M5 才生产化 |
| 预热池吞内存 | 节点抖动、在线实例被挤压 | 私有脏页计量、高水位、模板限额、池缩容；不预 touch 全内存 |
| 工作区成为真正尾延迟 | 空池 10ms 但任务数秒才可用 | 独立 workspace SLO、基座缓存、delta 配额与分阶段就绪 |
| 中心状态与节点状态分裂 | 双重租约、误清、孤儿 | 节点单写者、generation/epoch/token、幂等与对账 |
| reflink/KVM/UFFD 权限不符 | 快路径临时复制或运行时失败 | 节点准入真实 canary；不合格节点不承接标准模板 |
| 自研范围失控 | 同时写 VMM、平台、网络与存储，长期无闭环 | 坚持 Firecracker 适配器；M0/M2/M3 分门禁，不并行自写 VMM |
| 指标口径漂移 | 用局部/空载数字宣称毫秒级 | benchmark revision、统一就绪定义、发布附并发与缓存条件 |

## 15. 立即执行清单

按顺序启动，不等待整个平台设计一次性写完：

1. **ADR-001**：确认 Firecracker 版本、标准节点等级、快照兼容策略与“不自写 VMM”边界。
2. **ADR-002**：冻结 SandboxService/Instance/Capabilities、状态机、epoch/幂等语义和 SLO 计时点。
3. **基线仓库**：落地 benchmark manifest、统一计时埋点、现有后端 contract tests 与性能报告模板。
4. **单节点原型**：完成最小 guest agent、full snapshot、File restore、reflink rootfs 和恢复钩子。
5. **正确性原型**：批量克隆身份/RNG/时间/网络测试，VMM/handler 看门狗与资源反向发现。
6. **M0 评审**：用实测决定是否进入 M1+M2；UFFD 仅保留 spike，不提前承诺生产路径。

## 参考资料

- 知识库「agent runtime」：DocServe item `4172197f-af20-4300-bf4b-aeb3b74da45e`；[原始 ima 笔记](https://ima.qq.com/note/7537797082644634)。
- 既有现状与容器方案：`review/agent-sandbox-design-analysis.md`、`review/sandbox-container-complete-design.md`。
- [Firecracker snapshot support](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/snapshot-support.md)：`MAP_PRIVATE`、File/Uffd/SharedMemfd、快照版本与软硬件兼容要求。
- [Firecracker snapshot memory loading / UFFD](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/handling-page-faults-on-snapshot-resume.md)：handler 职责、socket、缺页与崩溃 caveat。
- [Firecracker entropy for clones](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/random-for-clones.md)：VMGenID、内核与用户态随机状态边界。
- [Firecracker network connectivity for clones](https://github.com/firecracker-microvm/firecracker/blob/main/docs/snapshotting/network-for-clones.md)：netns、NAT、network overrides。
- [Linux userfaultfd](https://www.kernel.org/doc/html/latest/admin-guide/mm/userfaultfd.html)：missing-page 注册与 `UFFDIO_COPY` / `UFFDIO_ZEROPAGE`。
- [Linux `FICLONE`](https://man7.org/linux/man-pages/man2/ioctl_ficlone.2.html)：reflink 克隆接口与文件系统依赖。

> 外部项目性能数字只作为背景，不进入本方案验收。本文引用的 Firecracker 机制按 2026-12-13 官方 main 文档核对；实施时必须转为具体 VMM 版本和源码 revision 的验证结论。
