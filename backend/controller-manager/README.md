# Controller Manager

Go Controller Manager 提供 Kubernetes 风格的 Controller 公共运行框架，包括共享事件源、限速工作队列、错误重试、健康检查和优雅退出。业务 Controller 通过 initializer 注册。

当前只有 `Job` 和 `Runner` 使用 List/Watch；`Build`、`Snapshot`、`BuildInfo` 和 `RpmRepo` 使用 PollingSource，其中 `Build`、`Snapshot` 和 `RpmRepo` 的列表带状态过滤条件。入口已注册这六个 Controller。Snapshot Controller 固化代码仓库 commit，并通过 git-server 驱动仓库同步和 ref 解析。

Job Watch 仅缓存非终态对象。历史 Job 清理在启动时执行一次，之后每轮结束等待 24 小时再分页扫描，每页 500 个摘要对象；默认处理自 `status.endTime` 起已满 7 天的 Job，失败对象留待下一轮扫描。

两种策略均先归档至 ES `ebs-oldjobs` 再移除源 Job。默认 `--job-history-action=delete` 继续清理 OldJob、产物和日志；`archive` 保留归档和数据。历史查询使用 `/apis/ebs/v1/projects/{project}/oldjobs`，不参与 Job Watch。

Project 可设置注解 `ebs.io/job-retention-period: "12h"` 或 `"30d"`，新 Job 与 OldJob 仅保留同名标签。工程期限从原始 `status.endTime` 起算，到期后在每日扫描中确认构建和仓库操作已结束，再发起删除。工程期限可缩短全局保留期，不能延长全局 `delete` 期限；无标签的 OldJob 不自动过期。

## 构建与测试

```bash
go test ./...
go test -race ./...
go vet ./...
CGO_ENABLED=0 go build -o controller-manager ./cmd/controller-manager
```

从仓库根目录构建镜像：

```bash
docker build -f backend/controller-manager/Dockerfile -t eulermaker/controller-manager:dev .
```

## 运行

开发环境可以显式关闭服务端 TLS 校验：

```bash
./controller-manager \
  --apiserver=https://localhost:8443 \
  --insecure-skip-verify=true \
  --runner-heartbeat-timeout=2m \
  --runner-startup-grace-period=5m \
  --job-runner-lost-grace-period=5m \
  --job-history-gc-enabled=true \
  --job-history-retention=168h
```

生产环境应通过 `--apiserver-ca` 校验 ebs-apiserver 服务端证书。启用 apiserver 内部证书认证时，还需设置 `--apiserver-client-cert` 和 `--apiserver-client-key`，证书的 URI SAN 为 `spiffe://eulermaker/internal/controller-manager`。进程默认在 `:8080` 提供 `/healthz`、`/readyz` 和 `/metrics`。

BuildInfo Controller 固定使用 `rpmspec -P` 展开 spec，解析失败不会回退到文本解析。运行镜像基于 openEuler 24.03 LTS SP4，显式安装 `rpm-build`、`openEuler-rpm-config`、`python3` 和 `python3-unversioned-command`，支持通过 Python 3 及 `/usr/bin/python` 计算 ABI；`openEuler-rpm-config` 提供 Python RPM 宏以及 `macros.semver` 中的版本拆分和 `installed_version_of` 宏。本地运行时也需准备这些解析依赖。`installed_version_of` 查询解析环境中已安装包的版本；该环境不是目标发行版的完整构建环境，不提供 Python 2，也不会自动安装 spec 的全部 `BuildRequires`。RPM 宏可执行 shell/Lua 代码，当前解析未隔离，包仓库来源必须可信。

默认 `--leader-elect=false`，仅运行一个实例，不需要 Kubernetes 凭据。[Kubernetes 模板](../../deploy/kubernetes/controller-manager.yaml) 启用双副本单主模式，使用独立 ServiceAccount 竞争 Pod 所在命名空间的 `controller-manager` Lease。备用实例不启动调谐；按 Pod 检查 `ebs_controller_manager_leader` 和 `/readyz` 判断活动实例及同步状态。首次从单机模式升级、更换 Lease 名称或回滚到单机模式时先停旧实例，详见[部署说明](../../deploy/kubernetes/README.md#9-部署-controller-manager)。

默认 `--controllers=*` 会选择全部六个 Controller；可用 `--controllers=-<名称>` 单独关闭。

Snapshot、BuildInfo 和 RpmRepo Controller 通过公共服务配置提供者读取 `Config/services`：`gitServer.internalURL` 提供 Git Server 管理地址，`artifactManagers` 提供各 Artifact Manager 实例的内部地址。每轮 reconcile 按需读取一次并固定本轮配置，下一轮读取最新值；启动时不依赖配置读取成功。配置读取失败交由框架重试或记录永久错误，不计入包级失败预算，也不写业务失败终态。Git Server 的请求超时、重试和缓存时长仍由命令行参数配置。

RpmRepo 根据 Project 的 `ebs.io/artifacts` annotation（缺省 `default`）选择实例；BuildInfo 按 `artifact://{instance}/repositories/.../` 选择内部地址下载元数据。Job `repo` 保留逻辑地址，由 Runner 根据其网络模式解析。Git Server 客户端将服务返回的 `clone_path` 补成 `git-server:///git/...`，存入 Snapshot `cloneURL` 并原样传入 Job `clone_url`。Runner 根据 Gateway `service-endpoints` 返回的 Git Server 地址和网络模式解析该逻辑地址，再交给构建脚本。

Snapshot 解析并发数、单轮总预算、同步重入延迟及仓库失败上限分别由 `--snapshot-resolve-workers`、`--snapshot-resolve-budget`、`--snapshot-sync-requeue-delay` 和 `--snapshot-failure-retry-limit` 配置。Build Controller 复用全局 `--poll-period` 与 `--workers`；它的指标包括 `build_controller_status_update_conflicts_total`、`build_controller_status_update_unknown_total`、`build_controller_ensure_conflicts_total` 和 `build_controller_ensure_terminating_total`。

BuildInfo Controller 从 `Project.spec.buildPayload` 固化到 BuildInfo 的 `rpmbuild_script` 选择脚本；未配置时使用全局 `rpmbuild` 脚本。同一轮首次创建 Job 前读取 Script，并将观察到的 name、UID、resourceVersion 写入本轮新 Job 的单元素 `spec.scriptRefs`；Runner 拉取并执行该脚本。
