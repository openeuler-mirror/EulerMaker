# ebs-runner

`ebs-runner` 是 EulerMaker 的任务执行代理。它通过 `ebs-gateway` 注册执行机、接收已分配的 Job，并将日志和产物上传到 Artifact Manager。

CT Job 的 `spec.scriptRefs` 非空时，Runner 按顺序经 Gateway 拉取所有 Script，写入 `/workspace/scripts/{name}`，并将第一项作为容器 ENTRYPOINT。Runner 进程内按 Script 名称、UID、resourceVersion 缓存正文；Job 指定的 UID 或 resourceVersion 变化时重新拉取。数组为空时使用镜像入口。

多源码 Job 的 `source_plan` 由 Snapshot 固定提交。Runner 仅转换本地 payload 中各源的访问地址：internal 使用 Git Server 内网入口，external 使用各源自己的 origin_url；默认 rpmbuild 脚本负责固定提交检出及目录、归档导出。启用时需同步更新 Script/rpmbuild，已有 Script 不会被 apiserver 启动自动覆盖。详见[多源码协议](../../docs/zh/design/data-models~script.md#8-多源码清单与脚本消费)。

## 代码结构

```text
cmd/runner/     命令入口
pkg/options/    顶层配置装配、默认值、命令行解析和校验
pkg/runner/     Agent 装配、注册心跳、Job 生命周期和工作目录清理
pkg/gateway/    Gateway 客户端、资源传输类型、机器凭据与 Token 刷新
pkg/executor/   执行器、脚本缓存、payload 落盘和日志时间戳
pkg/container/ 容器运行时接口、Docker 与 containerd 原生 Go Client 后端
pkg/service/   服务地址快照、Job 选址、Artifact 与 Git 逻辑地址解析
pkg/artifact/  产物与日志上传、上传回执和保留期清理
```

测试随所属模块放置。`runner` 装配各模块；底层包不反向依赖 `runner`。CT 后端默认使用 Docker，也可选择 containerd。

Go 配置按 `Gateway`、`Container.Containerd`、`Artifact.Log` 和 `Artifact.Upload` 分组，业务配置类型分别定义在 `pkg/gateway`、`pkg/container`、`pkg/artifact` 的 `config.go` 中，由 `pkg/options` 组合；命令行参数保持扁平命名。

## 构建与测试

在当前目录执行：

```bash
go test ./...
CGO_ENABLED=0 go build -ldflags="-X ebs-runner/pkg/runner.agentVersion=$(git rev-parse HEAD)" -o ebs-runner ./cmd/runner
```

构建容器镜像：

```bash
docker build --build-arg GIT_COMMIT="$(git rev-parse HEAD)" -t eulermaker/ebs-runner:dev .
```

`Runner.status.info.agentVersion` 上报构建时注入的完整 Git commit；未注入时为 `unknown`。

## 本地运行

Runner 在日志封账前将执行完成记录保存到 `rootDir/executions/{project}/{jobName}/{jobUID}.json`。PostRun 或终态回写失败时保留该记录，重连、重启及每 30 秒的恢复检查会继续收尾，不重新执行已经记录完成的脚本。恢复校验 Job 身份、归属和终态；已中止的任务不会被旧状态覆盖。请保留 Runner 的 rootDir 持久卷；旧版本未记录的执行结果不能仅凭已封账日志自动恢复。详细流程见 [Runner 设计](../../docs/zh/design/runner.md)。

Runner 启动前需要可访问的 Gateway，以及包含 MachineAccount 凭据的 JSON 文件。Artifact Manager 和 Git Server 地址通过 Gateway 的 `GET /apis/ebs/v1/service-endpoints` 获取：

```json
{
  "clientID": "runner-site-a",
  "clientSecret": "base64url-encoded-random-secret"
}
```

启动 Runner：

```bash
go run ./cmd/runner \
  --gateway=http://localhost:8080 \
  --machine-credential-file=./runner-machine-credential.json \
  --name=runner-ct-x86-01 \
  --type=ct \
  --insecure-skip-verify
```

`--insecure-skip-verify` 仅用于本地测试。生产环境应使用 HTTPS，并通过 `--gateway-ca` 和 `--artifact-manager-ca` 配置信任的 CA。

可选 `--build-uid-range=20000-29999`：为并发容器 Job 分配独立构建 UID，默认关闭。同一宿主机上为每个 Runner 预留互不重叠、未被其他账号使用的区间；容量需覆盖运行、上传和失败保留中的任务。持久化 `rootDir`，不要手动删除 `build-uids/`。

Runner 和 `Script/rpmbuild` 可独立升级。`EBS_BUILD_UID` 缺失或为空时，脚本复用已有用户或由系统自动分配 UID，不保证并发 Job 的 UID 不同。确认 Runner 和集群中的脚本均已更新后再启用区间。修改区间或关闭前先排空占用。详见[构建 UID 分配和回收](../../docs/zh/design/runner.md#build-uid)。

使用 `--labels=ebs.io/runner-capability.kvm=true,ebs.io/runner-capability.network=internal` 注册能力标签，
参数可重复传入，只接受 `ebs.io/runner-capability.*`，仅首次创建 Runner 时写入。
已存在对象重新注册时不新增、修改或删除能力标签；修改参数、未传参数或传空值均不影响已有标签。
类型、架构标签继续随自身声明更新，能力标签在前端保持只读；
资源池等自定义标签可由 Ops/Admin 在运维页面编辑。心跳不会修改标签，
这些标签属于 EulerMaker Runner 对象，不会从 Kubernetes Node/Pod 自动同步。

使用 `--taints=ebs.io/dedicated=gating:NoSchedule` 设置首次注册污点，支持逗号分隔或重复传参，
格式为 `key[=value]:effect`，effect 可选 `NoSchedule`、`PreferNoSchedule`、`NoExecute`。
未传或传空值表示不设置初始污点。仅新建 Runner 时写入；已存在对象的重新注册（包括创建冲突后的恢复）和心跳均不覆盖污点，
后续由 Ops/Admin 在详情页管理。修改启动参数不会同步到已注册对象，也不会恢复被运维删除的污点。

Runner 启动时读取服务地址，此后每 600 秒加 ±30 秒抖动刷新，刷新失败继续使用最后一次成功的地址表。`--service-access-mode=internal`（默认）使用两类服务的 `runnerInternalURL`；`external` 使用 Artifact Manager 的 `runnerExternalURL`，源码直接访问 Job payload 的 `origin_url`，不依赖 Git Server 外网地址。配置来自 `Config/services`，Gateway 仅投影 Runner 地址，不返回管理面 `internalURL`。

Runner 写入本地 `payload.json` 前，按访问模式解析 `repo[].url` 中的 `artifact://{instance}/repositories/...`。源码处理规则如下：

- `internal`：将 `clone_url` 中的 `git-server:///git/...` 转换为 Git Server 内网 HTTP(S) 地址；普通克隆 URL 保持不变。服务基础地址不附加 `/git`，可以包含代理前缀；地址缺失或逻辑路径非法时明确报错。
- `external`：存在 `clone_url` 时，用 `origin_url` 替换它，包括原值为普通 URL 的情况；`origin_url` 必须为非空字符串，否则不启动构建容器。没有 `clone_url` 的自定义任务不受影响。

两种模式均保留 `origin_url`、`commit_id`，只修改本地 payload，不修改 Job 对象。上传与 Git 服务地址在 Job 启动时固定，刷新只影响新 Job。脚本仍检出固定提交；上游不可达、私有仓库认证缺失或 PR 提交无法获取时明确失败，不回退到 Git Server、默认分支或其他提交。Git 克隆及 HTTPS 信任由构建镜像负责。默认脚本在检出固定提交后逐仓识别 LFS 文件，按 `.lfsconfig` 或该仓库的 `origin_url` 下载对象。

Runner 在启动时读取一次凭据文件；替换凭据后需要重启。凭据和签发的 Token 不应写入日志或 Runner 状态。

完整参数请执行：

```bash
go run ./cmd/runner --help
```

也可以在仓库根目录先启动控制面，再独立启动 Runner。Compose Runner 使用宿主机网络，同机部署可使用初始化配置中的回环地址。异机部署时设置可达的 `RUNNER_GATEWAY_URL` 和唯一的 `RUNNER_NAME`，并在 `Config/services` 中填写 Runner 与 Job 容器可访问的服务地址。`RUNNER_SERVICE_ACCESS_MODE` 映射到 `--service-access-mode`，默认 `internal`；设为 `external` 时配置制品实例的 `runnerExternalURL`，并确保构建容器可以访问上游源码仓库。

```bash
docker compose -f hacks/docker-compose.yml up -d --build
DOCKER_GID="$(stat -c %g /var/run/docker.sock)" \
  GIT_COMMIT="$(git rev-parse HEAD)" \
  docker compose -p eulermaker-runner -f hacks/docker-compose.runner.yml up -d --build
```

## Docker 后端

默认通过 Docker Engine Go SDK 连接 `/var/run/docker.sock`，支持 `DOCKER_HOST`、`DOCKER_TLS_VERIFY`、`DOCKER_CERT_PATH` 等 SDK 环境变量，自动协商 API 版本（最低 1.40）。不读取 Docker CLI 的 context 配置；非默认端点请显式设置 `DOCKER_HOST`。

Runner 无需安装或挂载 `docker` 可执行文件；容器化运行仍需挂载 Docker socket 和同路径的 Runner 工作目录，并保证 socket 访问权限。拉取私有镜像时读取 Runner 用户的 Docker 登录配置（`DOCKER_CONFIG` 或 `~/.docker/config.json`）；若配置了 credential helper，需单独提供对应 helper 可执行文件。

## containerd 后端

在 Linux 构建节点上安装并启动 containerd、`containerd-shim-runc-v2` 和 runc，然后以有权访问 socket、快照及挂载的用户运行 Runner（建议直接在宿主机以 root 运行）：

```bash
./ebs-runner \
  --gateway=https://gateway.example:8443 \
  --gateway-ca=/etc/ebs/gateway-ca.crt \
  --machine-credential-file=/etc/ebs/runner-machine-credential.json \
  --name=runner-containerd-01 \
  --container-runtime=containerd
```

| 参数 | 默认值 |
|---|---|
| `--container-runtime` | `docker` |
| `--containerd-address` | `/run/containerd/containerd.sock` |
| `--containerd-namespace` | `eulermaker` |
| `--containerd-snapshotter` | `overlayfs` |

containerd 后端直接调用 Go Client，不依赖 Docker、ctr、nerdctl 或 CRI。使用独立 namespace，不使用 kubelet 的 `k8s.io`；namespace 只用于对象分组，不是安全边界。

Runner 为新建 containerd 构建容器显式设置 `RLIMIT_NOFILE` 软、硬限制均为 `65536`，覆盖 OCI 默认的 `1024`，满足 Go 等软件包测试打开大量文件的需求。该设置由 Runner 生成的 OCI spec 控制，不读取 CRI 的限制配置；更新 Runner 后对新建容器生效。

当前只支持 `runtimeSpec.networkMode=host`，BuildInfo Controller 生成的 Job 已使用该值；其他网络模式会明确报错。镜像入口、命令、环境变量、绑定挂载和 privileged 配置沿用 CT Job 契约。镜像通过原生 resolver 拉取，当前支持公开仓库，不读取 Docker 登录凭据，也不自动继承 containerd CRI 插件的镜像认证或 mirror 配置。

日志由 shim 写入 `${rootDir}/containerd/{namespace}/{containerID}.log`，Runner 实时读取并上传；退出后删除 task、排空日志，再清理容器元数据、可写快照及运行时日志。镜像缓存保留。Runner 重启后按容器标签核对归属并停止、移除旧任务，再处理服务端分配的 Job。切换运行时或 namespace 前应先排空原后端的任务。

收到进程退出事件后，删除 task 每次最多等待 30 秒，超时后间隔 1 秒重试，总共最多 3 次；任务已不存在视为清理成功。清理失败单独记录到 Runner 日志和构建日志，不覆盖已确认的进程退出码，也不单独将成功构建标记为失败。此时构建日志会提示末尾输出可能不完整，执行器仍继续尝试移除容器。真实的非零退出码、退出状态获取失败、日志读写或产物上传错误仍按失败处理。

容器化部署时，除 containerd socket 外，`${rootDir}` 与 containerd 存储目录（通常 `/var/lib/containerd`）都必须以相同绝对路径挂载，保证宿主机 shim 的日志路径、Job bind mount 和镜像用户解析能访问同一文件；Runner 还需要相应的宿主机文件访问和挂载权限，不能直接沿用仅挂载 Docker socket 的 Compose 配置。运行时日志文件不做轮转，需监控构建节点磁盘空间。

可在独立测试节点验证真实运行时（测试会拉取 BusyBox，并在独立测试 namespace 中创建、删除容器）：

```bash
EBS_TEST_CONTAINERD_ADDRESS=/run/containerd/containerd.sock \
  go test ./pkg/container -run TestContainerdIntegration -v
```

## 构建阶段文件签名

CT 执行器为每次 Docker/containerd 构建挂载只读目录 `/run/ebs-signing`，仅包含当前 Job 专属的 Unix Socket `sign.sock`。构建容器不持有 Runner Token 或 Signatrust 配置；Runner 仅向该 Job 已固定的 Artifact Manager 地址流式转发。无需增加 Runner 启用参数，服务端需启用文件签名，且 Job 必须满足社区工程和 Runner 归属校验。

构建环境使用内嵌 Python 3 客户端的 `brp-ebs-sign`。默认构建脚本优先使用 `openEuler-rpm-config` 提供的新版文件，并为旧包提供临时兼容。以下示例对未压缩的内核模块签名。

```sh
sh /usr/lib/rpm/brp-ebs-sign --module /workspace/example.ko
```

脚本支持 `--efi`、`--kernel`、`--module` 和 `--ima-digestlist`。成功后生成原文件旁的 `.sig`，保留原文件不变；调用脚本确认退出码为 0 后再使用返回文件。客户端负责流式传输、摘要检查和有界重试，不重试明确的签名拒绝或完整性错误；Runner 不在磁盘上缓存正文，也不自动重放流式请求。

Runner 不设置签名并发上限、准入数量限制或本地等待队列，仅完成身份注入和流式转发；容量控制和有界等待由 Artifact Manager 负责，上游 429 及重试提示仍会透传。Artifact Manager 默认并发为 8。保留单请求大小、超时、Job 隔离及中止取消，不落盘正文；部署须关注大量在途请求对连接数、文件描述符和内存的占用。

构建镜像需要 Python 3 标准库；root/非 root 均使用上述固定路径，不依赖 `runuser` 保留环境变量。不要覆盖 `/run/ebs-signing` 或它的父路径。容器化 Runner 和宿主机运行时必须看到同一绝对路径的 Runner 根目录。容器退出或 Job 中止时关闭本地代理，重启先停止旧容器再清理遗留 Socket。

升级 Runner 前，先更新已有的 `Script/rpmbuild`，将直接调用 `/run/ebs-signing/client.py` 的自定义脚本迁移到 `brp-ebs-sign`，并等待依赖旧挂载的任务结束。未使用默认构建脚本的环境需自行提供支持 Socket 的 `brp-ebs-sign`。详细契约见 [Runner 设计](../../docs/zh/design/runner.md#十三构建阶段文件签名代理)。

### Job 内存统计

Runner 通过 Docker Stats/Inspect 和 containerd Task.Metrics 采集内存摘要，使用现有运行时连接。每 2 秒采集一次，单次读取期限为 3 秒。状态写入 `Job.status.resourceUsage.memory`，本地检查点位于 `${rootDir}/memory/{project}/{jobName}/{jobUID}.json`。更新服务端 API 和 Gateway 后再升级 Runner，以接受新增状态字段。

`peakSource=kernel` 表示后端提供的内核峰值，`sampled` 表示观测到的最大样本。Docker OOM 次数留空，Inspect 或退出时可用的历史事件提供正向 `oomObserved` 信号。containerd v1 无法确认零计数的支持能力时也留空。详情见 [Runner 设计](../../docs/zh/design/runner.md)。

清理前保存最终摘要，写入失败时保留已停止容器供恢复重试。已有快照按容器 ID 恢复，新执行重置摘要。检查点包含故障诊断，可随已归档 Job 的本地数据维护清理。真实运行时峰值和 OOM 计数需在目标节点通过受控负载验收。
