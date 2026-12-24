package agentproto

/*
线协议与状态机规范（F6a 冻结约定，供 k8sshell / Agent D 直接依赖）：

一、传输与帧格式
  - TCP 长连接，默认端口 DefaultPort=17643，协议版本 ProtocolVersion=1。
  - 行分隔 JSON：每帧为 json.Marshal(Frame) 后紧跟单个 '\n'。Frame.Data 为 []byte，
    encoding/json 自动 base64 编解码，适合任意二进制 stdout/stderr 块（分块 <=32KiB）。
  - 同一连接可全双工并发多路复用多个 Exec 流 + Ping + SetLease：
    客户端单 reader goroutine 按 RequestID 路由流帧；写端按连接互斥串行化整帧写入。
  - 不要在共享长连上设置全局 ReadDeadline（会误伤在飞流）；超时一律靠 ctx 与 Cancel/关闭连接控制。

二、握手
  1. 客户端 TCP 连上后立即发 Frame{Type:"hello", Version:1, Role:"client", Token:token}。
  2. 服务端校验：
     - Version != 1 -> 回 TypeError{Code:"bad_version"} 后关闭连接；
     - 服务端 Token != "" 且与客户端不匹配 -> 回 TypeError{Code:"unauthorized", Message:"unauthorized"} 后关闭连接
       （错误码与消息绝不回显 token）；
     - 通过 -> 回 Frame{Type:"hello_ack", Version:1, Role:cfg.Role}（默认 "exec-agent"）。
  3. Dial(ctx, addr, token) 只做一次连接尝试 + 一次握手（默认握手超时 10s，若 ctx 更早到期以 ctx 为准），
     绝不内部循环重试。监听器就绪等待与有界重试由上层 k8sshell 负责。
     握手失败返回 *Error（Code 保留服务端错误码）。

三、心跳 Ping/Pong
  - 客户端发 Frame{Type:"ping", PingID:id}，服务端随时回 Frame{Type:"pong", PingID:id}。
  - Client.Ping(ctx) 按 PingID 配对往返时延，exec 大输出期间亦可穿插测量。
  - 若收到对端发来的 ping，本端也会自动回 pong。

四、租约 SetLease 与 fencing
  - Frame{Type:"set_lease", ContainerName, LeaseID, Epoch}：
    * 首次绑定（未设置且 epoch==0 且无 leaseID）、epoch 严格递增、或同 epoch 同 leaseID 幂等重设 -> 接受：
      更新 containerName/leaseID/epoch，内部版本 +1，回 Frame{Type:"ack", ContainerName, LeaseID, Epoch}。
    * 已绑定租约且 (Epoch < curEpoch) 或 (Epoch == curEpoch 且 LeaseID != curLeaseID)
      -> 拒绝：回 Frame{Type:"error", Code:"lease_fenced", Message:"stale lease epoch"}，当前租约不变。
    * 切换 leaseID（或 epoch 增大）时，服务端取消并 SIGKILL 旧 lease / 旧 epoch 的全部在飞 exec 进程组，
      这些 exec 各自以唯一终止帧 TypeExit(FailureKind="canceled") 收尾。
  - Client.SetLease(ctx, ...) 同步等待 ack（nil）或 error（返回 *Error，Code 可判 lease_fenced），
    并记录最近一次成功 lease 供后续 Exec 自动填充缺省 LeaseID/Epoch/ContainerName。

五、执行 Exec 与去重、取消
  - Client.Exec(ctx, req)：
    * 本地校验 Command 非空且 Command[0] != ""，否则立即返回 (nil, error)，不发网络请求；
    * RequestID 为空自动生成随机 hex；Epoch==0 / LeaseID=="" / ContainerName=="" 用最近成功 SetLease 的值补齐；
    * 立即返回 <-chan ExecEvent（缓冲 256），后台 pump 按序投递该 RequestID 的帧，绝不跨流串数据。
  - 服务端收到 TypeExecStart（带 RequestID 与 Exec）：
    1. Command 为空 -> TypeError{RequestID, Code:"empty_command", Message:"empty command"}（不记去重）；
    2. 租约 fence：若 req.Epoch > 0 且服务端已绑定 epoch>0 的租约，且 req.Epoch != curEpoch 或
       (req.LeaseID != "" && curLeaseID != "" && req.LeaseID != curLeaseID)
       -> TypeError{RequestID, Code:"lease_fenced", Message:"exec lease mismatch"}，不启动子进程（不记去重）；
    3. RequestID 去重：进程级有界 LRU（容量 4096），重复 RequestID 回
       TypeError{RequestID, Code:"duplicate_request", Message:"duplicate request_id"}，绝不二次执行命令；
    4. 直接 execve（不经 shell）执行 req.Command[0] 与 args，Setpgid=true 独立进程组：
       - Cwd：req.Cwd != "" 时作为工作目录（并同步子进程 PWD 环境变量）；
       - Env：父环境剔除 SBX_TOKEN（防泄漏 supervisor 凭证），req.Env 中 KEY=VALUE 覆盖同名父变量；
       - Stdin：req.Stdin 非空则写入 stdin 后关闭 EOF，空则关闭 stdin；
       - TimeoutMs > 0 时以 context.WithTimeout 限时；
       - OutputMaxBytes <= 0 默认 4MiB，限制 stdout+stderr 合计字节：一旦超限，超出部分截断不发送
         （客户端累计收到的 stdout+stderr 字节严格 <= 上限），立即 SIGKILL 整个进程组并收尾。
  - 每个被接受的 exec_start 恰好收到一个终止事件，随后客户端关闭对应事件 channel：
    * 正常启动过子进程 -> TypeExit（映射 ExecEvent{Type:ExecEventExit, ExitCode, FailureKind, DurationMs}）：
      ExitCode 取 ProcessState.ExitCode()（被信号杀死时为 -1），DurationMs 为子进程真实执行毫秒数。
      FailureKind 归因优先级：
        "sandbox_output_limit"（输出超限）
        > "sandbox_timeout"（TimeoutMs 超时）
        > "canceled"（外部 ctx 取消 / 收到 TypeCancel / 租约切换或断连清理——注意 k8sshell 只对 sandbox_timeout 映射 FailureTimeout）
        > "process_failed"（退出码非 0）
        > ""（成功）。
    * 子进程 Start() 失败或参数错误 -> TypeError{RequestID, Code:"spawn_failed", Message}（映射最后一个
      ExecEvent{Type:ExecEventError, Code, Message} 后关闭 channel，不再发 TypeExit）。
  - 客户端取消：调用方取消传给 Exec 的 ctx 时，客户端立即向服务端发 Frame{Type:"cancel", RequestID} 并关闭本地流 channel；
    服务端收到 TypeCancel 后 cancel 该 exec ctx 并 SIGKILL 其进程组，以 TypeExit(FailureKind="canceled") 收尾一次。
  - 连接断开：服务端检测到 TCP 断开/关闭时，取消并 SIGKILL 该连接启动的所有在飞 exec 进程组并回收子进程，不留孤儿。

六、Close 语义
  - Client.Close() 幂等：关闭底层 conn、终止 reader，关闭所有未关闭的流 channel，唤醒所有阻塞的 Ping/SetLease。
  - 关闭后调用 Ping / Exec / SetLease 均返回非 nil 错误（net.ErrClosed），不 panic。
  - Serve(ctx, ln, cfg) 在 ctx 取消时关闭 ln、关闭所有活动连接并等待在飞子进程回收后返回 nil；ln 被外部关闭返回 nil。
*/
