# sandbox-supervisor 多阶段镜像（支持在仓库根目录上下文直接构建）：
#   docker build -f deploy/sandbox/supervisor/Dockerfile -t claude-go-sandbox-supervisor:latest .
#
# 产物位置（两个路径内容完全一致，均为 CGO_ENABLED=0 纯静态二进制）：
#   - /opt/sbx/sandbox-supervisor   （规范取件路径，Agent D 壳 Pod initContainer 从这里拷贝）
#   - /sandbox-supervisor           （兼容根目录取件路径）
#
# 壳 Pod initContainer 拷贝到共享 emptyDir 的方式（K8s command 会覆盖镜像 ENTRYPOINT）：
#   initContainers:
#     - name: inject-sandbox-supervisor
#       image: <supervisor-image>
#       command: ["/bin/sh", "-c"]
#       args: ["cp /opt/sbx/sandbox-supervisor /sbxbin/sandbox-supervisor && chmod 0755 /sbxbin/sandbox-supervisor"]
#       volumeMounts:
#         - {name: sbx-bin, mountPath: /sbxbin}
#   （业务动态容器 / 目标容器再把共享卷挂载到 /sbxbin 或 /run/claude-relay 后执行二进制；
#     supervisor 常驻容器则可直接使用 ENTRYPOINT，无需先拷贝。）
#
# 注意：基础镜像参数可通过 --build-arg GO_IMAGE=... / RUNTIME_IMAGE=... 覆盖。
# 当前 claude-go 仓库 go.mod 声明 go 1.26，故默认 GO_IMAGE=golang:1.26（Go 1.24 镜像无法直接编译 go 1.26 模块）。

ARG GO_IMAGE=golang:1.26
ARG RUNTIME_IMAGE=alpine:3.20

FROM ${GO_IMAGE} AS build

ENV CGO_ENABLED=0 \
    GOTOOLCHAIN=local \
    GOPROXY=off \
    GOFLAGS=-mod=readonly

WORKDIR /src

# agentproto 与 cmd/sandbox-supervisor 只依赖标准库与本地代码；无需 go mod download 外部依赖，
# 也避免 go.mod 中本地 replace 路径在容器内不存在导致的问题（Go 懒加载只解析实际 import 的包）。
COPY go.mod go.sum ./
COPY pkg/sandbox/agentproto/ ./pkg/sandbox/agentproto/
COPY cmd/sandbox-supervisor/ ./cmd/sandbox-supervisor/

RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/sandbox-supervisor ./cmd/sandbox-supervisor

FROM ${RUNTIME_IMAGE} AS runtime

COPY --from=build /out/sandbox-supervisor /opt/sbx/sandbox-supervisor
COPY --from=build /out/sandbox-supervisor /sandbox-supervisor

# 默认直接运行 supervisor；initContainer 场景由 K8s spec 的 command 覆盖本 ENTRYPOINT 执行 cp。
ENTRYPOINT ["/opt/sbx/sandbox-supervisor"]
